package queue

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
	itrace "github.com/inngest/inngest/pkg/telemetry/trace"
	"go.opentelemetry.io/otel/attribute"
)

func partitionRequeueExtensionWithJitter() time.Duration {
	maxJitterMS := PartitionRequeueMaxJitter.Milliseconds()
	if maxJitterMS <= 0 {
		return PartitionRequeueExtension
	}

	jitter := time.Duration(rnd.Uint64n(uint64(maxJitterMS))+1) * time.Millisecond
	return PartitionRequeueExtension + jitter
}

// ProcessPartition processes a given partition, peeking jobs from the partition to run.
//
// It accepts a uint continuationCount which represents the number of times that the partition
// has been continued;  this occurs when a job enqueues another job to the same partition and
// hints that we have more work to do, which lowers inter-step latency on job-per-step execution
// models.
//
// randomOffset allows us to peek jobs out-of-order, and occurs when we hit concurrency key issues
// such that we can attempt to work on other jobs not blocked by heading concurrency key issues.
func (q *queueProcessor) ProcessPartition(ctx context.Context, p *QueuePartition, continuationCount uint, randomOffset bool, dispatch DispatchFunc) error {
	if continuationCount > 0 && q.capacityLeaseRepairRetryAt(p.ID).After(q.Clock().Now()) {
		q.removeContinue(ctx, p, false)
		return nil
	}
	l := logger.StdlibLogger(ctx)
	shard := q.Shard()

	partitionIdentifier := p.Identifier()
	scope := itrace.Scope(itrace.UserScope{
		AccountID: partitionIdentifier.AccountID,
		EnvID:     partitionIdentifier.EnvID,
		FnID:      partitionIdentifier.FunctionID,
	})
	if partitionIdentifier.SystemQueueName != nil {
		scope = itrace.SystemScope{
			QueueName:      partitionIdentifier.SystemQueueName,
			QueueShardName: shard.Name(),
		}
	}
	ctx, span := q.ConditionalTracer.NewSpan(ctx, "queue.processPartition", scope)
	defer span.End()
	span.SetAttributes(attribute.String("queue_shard", shard.Name()))

	// Attempt to lease items
	//
	// For optimization, because this is the only thread that can be leasing
	// jobs for this partition, we store the partition limit and current count
	// as a variable and iterate in the loop without loading keys from the state
	// store.
	//
	// There's no way to know when queue items finish processing;  we don't
	// store average runtimes for queue items (and we don't know because
	// items are dynamic generators).  This means that we have to delay
	// processing the partition by N seconds, meaning the latency is increased by
	// up to this period for scheduled items behind the concurrency limits.
	timing, _ := ctx.Value(partitionTimingKey{}).(*partitionTiming)
	_, err := Duration(ctx, shard.Name(), "partition_lease", q.Clock().Now(), func(ctx context.Context) (any, error) {
		start := time.Now()
		l, err := shard.PartitionLease(ctx, p, PartitionLeaseDuration)
		if timing != nil {
			timing.lease += time.Since(start)
		}
		p.LeaseID = l
		return nil, err
	})
	if errors.Is(err, ErrPartitionAlreadyLeased) {
		metrics.IncrQueuePartitionLeaseContentionCounter(ctx, metrics.CounterOpt{PkgName: pkgName, Tags: map[string]any{"queue_shard": shard.Name()}})
		// If this is a continuation, remove it from the continuation counter.
		// This prevents us from keeping partitions as continuations forever until
		// we hit the max limit.
		q.removeContinue(ctx, p, false)
		span.SetAttributes(attribute.String("status", "already_leased"))
		return nil
	}
	if errors.Is(err, ErrPartitionNotFound) || errors.Is(err, ErrPartitionGarbageCollected) {
		// Another worker must have processed this partition between
		// this worker's peek and process.  Increase partition
		// contention metric and continue.  This is unsolvable.

		// If this is a continuation, remove it from the continuation counter.
		// This prevents us from keeping partitions as continuations forever until
		// we hit the max limit.
		q.removeContinue(ctx, p, false)

		metrics.IncrPartitionGoneCounter(ctx, metrics.CounterOpt{PkgName: pkgName, Tags: map[string]any{"queue_shard": shard.Name()}})
		span.SetAttributes(attribute.String("status", "partition_gone"))
		return nil
	}
	if errors.Is(err, ErrPartitionPaused) {
		// Don't return an error and remove continuations;  this isn't workable.
		q.removeContinue(ctx, p, false)
		span.SetAttributes(attribute.String("status", "partition_paused"))
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("error leasing partition: %w", err)
	}

	if p.CapacityReleased {
		// Capacity was released before this lease, so exhaustion cached before
		// now may be stale. Ask the Constraint API instead, but keep honoring
		// exhaustion this scan caches once it refills a constraint.
		ctx = constraintapi.WithoutLimitingConstraintCacheBefore(ctx, q.Clock().Now())
		span.SetAttributes(attribute.Bool("capacity_released", true))
	}

	if !p.IsSystem() {
		accountExists, err := q.accountExists(ctx, p.AccountID)
		if err != nil {
			metrics.IncrQueueDeletedAccountPartitionCounter(ctx, metrics.CounterOpt{
				PkgName: pkgName,
				Tags: map[string]any{
					"queue_shard": shard.Name(),
					"action":      deletedAccountPartitionActionCheckError,
				},
			})
			l.Warn("error checking account existence for partition", "error", err, "account_id", p.AccountID.String(), "partition_id", p.ID)
		} else if !accountExists {
			metrics.IncrQueueDeletedAccountPartitionCounter(ctx, metrics.CounterOpt{
				PkgName: pkgName,
				Tags: map[string]any{
					"queue_shard": shard.Name(),
					"action":      deletedAccountPartitionActionFound,
				},
			})
			span.SetAttributes(attribute.String("status", "deleted_account"))
			start := time.Now()
			err := q.requeueDeletedAccountPartition(ctx, shard, p)
			if timing != nil {
				timing.requeue += time.Since(start)
			}
			return err
		}
	}

	begin := q.Clock().Now()
	defer func() {
		metrics.HistogramProcessPartitionDuration(ctx, q.Clock().Since(begin).Milliseconds(), metrics.HistogramOpt{
			PkgName: pkgName,
			Tags: map[string]any{
				"queue_shard":     shard.Name(),
				"is_continuation": continuationCount > 0,
			},
		})
	}()

	// Ensure that peek doesn't take longer than the partition lease, to
	// reduce contention.
	peekCtx, cancel := context.WithTimeout(ctx, PartitionLeaseDuration)
	defer cancel()

	// We need to round ourselves up to the nearest second, then add another second
	// to peek for jobs in the next <= 1999 milliseconds.
	//
	// There's a really subtle issue:  if two jobs contend for a pause and are scheduled
	// within 5ms of each other, we fetch them in order but we may process them out of
	// order, depending on how long it takes for the item to pass through the channel
	// to the worker, how long Redis takes to lease the item, etc.
	fetch := q.Clock().Now().Truncate(time.Second).Add(PartitionLookahead)

	peek, _ := Duration(peekCtx, shard.Name(), "peek-size", q.Clock().Now(), func(ctx context.Context) (int64, error) {
		peek := q.peekSize(ctx, p)
		return peek, nil
	})

	peekStart := time.Now()
	queue, err := Duration(peekCtx, shard.Name(), "peek", q.Clock().Now(), func(ctx context.Context) ([]*QueueItem, error) {
		// NOTE: would love to instrument this value to see it over time per function but
		// it's likely too high of a cardinality
		go metrics.HistogramQueuePeekEWMA(ctx, peek, metrics.HistogramOpt{PkgName: pkgName, Tags: map[string]any{"queue_shard": shard.Name()}})

		l.Optional(p.AccountID, "queue").Debug(
			"peeking",
			"limit", peek,
			"randomize", randomOffset,
			"until", fetch,
		)

		if randomOffset {
			return shard.PeekRandom(peekCtx, p, fetch, peek)
		}
		return shard.Peek(peekCtx, p, fetch, peek)
	})
	if timing != nil {
		timing.peek += time.Since(peekStart)
		timing.peeked += len(queue)
	}
	if err != nil {
		span.RecordError(err)
		return err
	}

	queue, capacityRepair, err := q.requeueExpiredCapacityLeases(ctx, p, queue)
	if err != nil {
		span.RecordError(err)
		return err
	}
	if !capacityRepair.retryAt.IsZero() {
		q.repairRetry.Store(p.ID, capacityRepair.retryAt)
		q.removeContinue(ctx, p, false)
	}

	l.Optional(p.AccountID, "queue").Debug(
		"peeked",
		"limit", peek,
		"randomize", randomOffset,
		"until", fetch,
		"results", len(queue),
	)

	metrics.HistogramQueuePeekSize(ctx, int64(len(queue)), metrics.HistogramOpt{
		PkgName: pkgName,
		Tags: map[string]any{
			"queue_shard":     shard.Name(),
			"is_continuation": continuationCount > 0,
		},
	})

	// Record the number of partitions we're leasing.
	metrics.IncrQueuePartitionLeasedCounter(ctx, metrics.CounterOpt{
		PkgName: pkgName,
		Tags: map[string]any{
			"queue_shard":     shard.Name(),
			"is_continuation": continuationCount > 0,
		},
	})

	if len(queue) > 0 && rand.Float64() < 0.05 {
		// Group items by backlogs
		backlogs := make(map[string][]*QueueItem)

		var (
			lastBacklogID          string
			successiveBacklogCount int
		)

		start := q.Clock().Now()
		for _, qi := range queue {
			b := ItemBacklog(ctx, *qi)

			// Append to grouped items
			backlogs[b.BacklogID] = append(backlogs[b.BacklogID], qi)

			// If backlog is different than previous item, emit and reset counter
			if b.BacklogID != lastBacklogID {
				if successiveBacklogCount > 0 {
					metrics.HistogramQueueSuccessivePeekedItems(ctx, int64(successiveBacklogCount), metrics.HistogramOpt{
						PkgName: pkgName,
						Tags: map[string]any{
							"queue_shard": shard.Name(),
						},
					})
				}
				successiveBacklogCount = 0
				lastBacklogID = b.BacklogID
				continue
			}

			successiveBacklogCount++
		}

		// Emit the final successive run
		if successiveBacklogCount > 0 {
			metrics.HistogramQueueSuccessivePeekedItems(ctx, int64(successiveBacklogCount), metrics.HistogramOpt{
				PkgName: pkgName,
				Tags: map[string]any{
					"queue_shard": shard.Name(),
				},
			})
		}

		// Measure time it took to group by backlog
		metrics.HistogramQueueBacklogGroupingDuration(ctx, q.Clock().Since(start).Milliseconds(), metrics.HistogramOpt{
			PkgName: pkgName,
			Tags: map[string]any{
				"queue_shard": shard.Name(),
			},
		})

		ratioBacklogsToPeeked := (float64(len(backlogs)) / float64(len(queue))) * 100
		metrics.HistogramQueueRatioBacklogsToPeekedItems(ctx, int64(ratioBacklogsToPeeked), metrics.HistogramOpt{
			PkgName: pkgName,
			Tags: map[string]any{
				"queue_shard": shard.Name(),
			},
		})
	}

	// parallel all system queues and queue names with internal mappings.
	// XXX: Allow parallel partitions for all functions except for fns opting into FIFO
	_, isSystemFn := q.queueKindMapping[p.Queue()]
	if p.IsSystem() {
		isSystemFn = true
	}
	_, parallelFn := q.disableFifoForFunctions[p.Queue()]
	_, parallelAccount := q.disableFifoForAccounts[p.AccountID.String()]

	parallel := parallelFn || parallelAccount || isSystemFn

	dispatchForIterator := dispatch
	if q.runMode.Continuations {
		dispatchForIterator = func(ctx context.Context, item ProcessItem) (DispatchedItem, error) {
			dispatched, err := dispatch(ctx, item)
			if err != nil {
				return dispatched, err
			}
			q.watchDispatchedPartitionItem(ctx, dispatched, p, continuationCount)
			return dispatched, nil
		}
	}

	iter := ProcessorIterator{
		Partition:            p,
		Items:                queue,
		PartitionContinueCtr: continuationCount,
		Queue:                q,
		Leaser:               q,
		Dispatch:             dispatchForIterator,
		StaticTime:           q.Clock().Now(),
		Parallel:             parallel,
	}

	iterateStart := time.Now()
	err = iter.Iterate(ctx)
	if timing != nil {
		timing.iterate += time.Since(iterateStart)
	}
	if err != nil {
		// Report the eerror.
		l.Error("error iterating queue items", "error", err, "partition", p)
		span.RecordError(err)
		return err
	}

	if q.usePeekEWMA {
		if err := shard.SetPeekEWMA(ctx, p.FunctionID, int64(iter.CtrConcurrency.Load()+iter.CtrRateLimit.Load())); err != nil {
			l.Warn("error recording concurrency limit for EWMA", "error", err)
		}
	}

	requeuePartition := func(ctx context.Context, at time.Time, force bool) error {
		start := time.Now()
		err := shard.PartitionRequeue(ctx, p, at, force)
		if timing != nil {
			timing.requeue += time.Since(start)
		}
		return err
	}

	if iter.IsRequeuable() && iter.IsCustomKeyLimitOnly.Load() && !randomOffset && parallel {
		// We hit custom concurrency key issues.  Re-process this partition at a random offset, as long
		// as random offset is currently false (so we don't loop forever)

		// Note: we must requeue the partition to remove the lease.
		err := requeuePartition(ctx, q.Clock().Now().Truncate(time.Second).Add(PartitionConcurrencyLimitRequeueExtension), true)
		if err != nil {
			l.Warn("error requeuieng partition for random peek", "error", err)
		}

		return q.ProcessPartition(ctx, p, continuationCount, true, dispatch)
	}

	// If we've hit concurrency issues OR we've only hit rate limit issues, re-enqueue the partition
	// with a force:  ensure that we won't re-scan it until 2 seconds in the future.
	if iter.IsRequeuable() {
		requeue := PartitionConcurrencyLimitRequeueExtension
		if iter.CtrConcurrency.Load() == 0 {
			// This has been throttled only.  Don't requeue so far ahead, otherwise we'll be waiting longer
			// than the minimum throttle.
			//
			// TODO: When we create throttle queues, requeue this appropriately depending on the throttle
			//       period.
			requeue = PartitionThrottleLimitRequeueExtension
		} else if iter.IsSemaphoreLimitOnly.Load() {
			// Semaphore-blocked items stay in the ready queue and can be picked up
			// quickly once capacity is freed. Use a shorter requeue to reduce latency
			// between run completion and the next run starting.
			requeue = q.SemaphoreRequeueExtension()
		}

		if iter.CtrSuccess.Load() == 0 {
			// nothing was dispatched, so no completion will re-add this partition as
			// a continuation.  drop any existing continuation, otherwise the next tick
			// re-processes the partition and ignores the forced requeue below.
			q.removeContinue(ctx, p, false)
		}

		// Requeue this partition as we hit concurrency limits.
		metrics.IncrQueuePartitionConcurrencyLimitCounter(ctx, metrics.CounterOpt{PkgName: pkgName, Tags: map[string]any{"queue_shard": shard.Name()}})
		err = requeuePartition(ctx, q.Clock().Now().Truncate(time.Second).Add(requeue), true)
		if errors.Is(err, ErrPartitionGarbageCollected) {
			q.removeContinue(ctx, p, false)
		}
		if err != nil {
			span.RecordError(err)
			return err
		}

		span.SetAttributes(attribute.String("status", "requeue_constrained"))
		span.SetAttributes(attribute.Int64("requeue_ms", requeue.Milliseconds()))
		return nil
	}

	noPeek := len(queue) == 0

	// XXX: If we haven't been able to lease a single item, ensure we enqueue this
	// for a minimum of 5 seconds.

	// Requeue the partition, which reads the next unleased job or sets a fallback
	// time with jitter. This is why we have to lease items above, else this may
	// return an item that is about to be leased and processed by the worker.
	requeueExtension := partitionRequeueExtensionWithJitter()
	forceRepairRequeue := capacityRepair.attempts > 0 || !capacityRepair.retryAt.IsZero()
	if !capacityRepair.retryAt.IsZero() {
		requeueExtension = max(0, capacityRepair.retryAt.Sub(q.Clock().Now()))
	} else if capacityRepair.attempts > 0 {
		// Continue bounded repair promptly, including when reservation owners
		// were beyond this peek. The shard still garbage-collects empty queues.
		requeueExtension = 0
	}
	_, err = DurationWithTags(ctx, shard.Name(), "partition_requeue", q.Clock().Now(), func(ctx context.Context) (any, error) {
		return nil, requeuePartition(ctx, q.Clock().Now().Add(requeueExtension), forceRepairRequeue)
	}, map[string]any{"no_peek": noPeek})
	if err == ErrPartitionGarbageCollected {
		q.removeContinue(ctx, p, false)
		// Safe;  we're preventing this from wasting cycles in the future.
		return nil
	}
	if err != nil {
		span.RecordError(err)
		return err
	}
	span.SetAttributes(attribute.String("status", "requeue_default"))
	span.SetAttributes(attribute.Bool("no_peek", noPeek))
	span.SetAttributes(attribute.Int64("requeue_ms", requeueExtension.Milliseconds()))
	return nil
}
