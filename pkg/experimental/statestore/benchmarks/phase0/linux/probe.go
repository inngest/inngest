package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// one worker owns each probe queue.  a different consumer would make the
// elapsed time between this enqueue and its delivery ambiguous.
func checkIsolation(ctx context.Context, clients []*cluster.Client, duration time.Duration, stop string, keepGoing, extend bool) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	start := time.Now()
	errors := make(chan error, 8)
	var wg sync.WaitGroup
	var rejected atomic.Int64
	for worker := range 8 {
		wg.Go(func() {
			cl := clients[worker]
			tag := uint64(start.UnixNano()) + uint64(worker)
			ptr := pointer(tag, worker)
			body := make([]byte, 1229)
			period := 40 * time.Millisecond
			if extend {
				period = 5 * time.Millisecond
			}
			timer := time.NewTicker(period)
			defer timer.Stop()
			for seq := 1; time.Since(start) < duration; seq++ {
				select {
				case <-ctx.Done():
					return
				case <-timer.C:
				}
				if stop != "" {
					if _, err := os.Stat(stop); err == nil {
						return
					}
				}
				key := id(tag, uint64(seq))
				makePayload(body, tag, seq)
				beg := time.Now()
				_, err := cl.QueueEnqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: key[:], GroupID: id(uint64(beg.UnixMilli())<<16|tag&0xffff, uint64(seq)), AtMS: beg.UnixMilli(), Payload: body})
				if err != nil {
					if keepGoing && (strings.Contains(err.Error(), "arena_memory") || strings.Contains(err.Error(), "arena capacity exhausted")) {
						rejected.Add(1)
						fmt.Printf("reject_ms=%d worker=%d seq=%d stage=enqueue elapsed_us=%d err=%q\n", beg.UnixMilli(), worker, seq, time.Since(beg).Microseconds(), err)
						continue
					}
					errors <- err
					cancel()
					return
				}
				enqueue := time.Since(beg)
				resp, err := cl.QueueClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 30000})
				delivery := time.Since(beg)
				if err != nil || len(resp.Items) != 1 || !bytes.Equal(resp.Items[0].Payload, body) {
					errors <- fmt.Errorf("probe %d/%d claimed %d: %v", worker, seq, len(resp.Items), err)
					cancel()
					return
				}
				item := resp.Items[0]
				if extend {
					if _, err = cl.QueueExtendLease(ctx, queue.ExtendLeaseReq{ItemIDHash: item.ItemIDHash, LeaseToken: item.LeaseToken, NewLeaseTTLMS: 60000}); err != nil {
						errors <- err
						cancel()
						return
					}
				}
				err = cl.QueueAckLease(ctx, queue.AckLeaseReq{ItemIDHash: item.ItemIDHash, LeaseToken: item.LeaseToken})
				if err != nil {
					errors <- err
					cancel()
					return
				}
				fmt.Printf("probe_ms=%d worker=%d seq=%d enqueue_us=%d delivery_us=%d cycle_us=%d\n", beg.UnixMilli(), worker, seq, enqueue.Microseconds(), delivery.Microseconds(), time.Since(beg).Microseconds())
			}
		})
	}
	wg.Wait()
	close(errors)
	if e := <-errors; e != nil {
		return e
	}
	fmt.Printf("Errors=%d VIOL=0\n", rejected.Load())
	if rejected.Load() != 0 {
		return fmt.Errorf("%d probe enqueues rejected", rejected.Load())
	}
	return ctx.Err()
}
