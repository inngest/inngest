package ssqueue

import (
	"context"
	"errors"
	"math"
	"sort"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/execution/queue"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/oklog/ulid/v2"
)

// WaitReason is a structured, deterministic explanation of why a queued item
// has not started executing yet (designed for UI badges and debugging agents).
type WaitReason string

const (
	WaitReasonRunning                WaitReason = "running"
	WaitReasonScheduledFuture        WaitReason = "scheduled_future"
	WaitReasonScopePaused            WaitReason = "scope_paused"
	WaitReasonBucketParked           WaitReason = "bucket_parked"
	WaitReasonBucketBacklog          WaitReason = "bucket_backlog"
	WaitReasonSharedBucketContention WaitReason = "shared_bucket_contention"
	WaitReasonStalledNoCompletions   WaitReason = "stalled_no_completions"
)

const (
	defaultOverviewTopN  = 16
	defaultPeekBucketLim = 64
)

// DiagnosticsClient is the 5-RPC point-in-time diagnostic API designed for
// operator UIs, debugging agents / MCP tools, and cluster.Client wire
// RPCs. All request and response structs are pure JSON-serializable values.
type DiagnosticsClient interface {
	GetQueueOverview(ctx context.Context, req QueueOverviewReq) (QueueOverviewResp, error)
	InspectBucket(ctx context.Context, req InspectBucketReq) (InspectBucketResp, error)
	InspectItem(ctx context.Context, req InspectItemReq) (InspectItemResp, error)
	InspectRun(ctx context.Context, runID ulid.ULID) (InspectRunResp, error)
	PeekBucket(ctx context.Context, req PeekBucketReq) (PeekBucketResp, error)
}

var _ DiagnosticsClient = (*Shard)(nil)

// BucketKeyStat is a JSON-friendly projection of a Space-Saving Top-K raw key
// entry inside a bucket or L4 group, including its estimated share of traffic.
type BucketKeyStat struct {
	KeyHash   uint64  `json:"key_hash"`
	KeySample string  `json:"key_sample,omitempty"`
	Count     uint64  `json:"count"`
	Error     uint64  `json:"error,omitempty"`
	Share     float64 `json:"share"`
}

// BucketOverview is a JSON-friendly diagnostic projection of a queue bucket
// (pointer), combining depth, per-bucket cardinality/heavy-hitter telemetry,
// burndown/throughput estimates, pause/park state, and configured bucket count.
type BucketOverview struct {
	AccountID         string             `json:"account_id,omitempty"`
	EnvID             string             `json:"env_id,omitempty"`
	AppID             string             `json:"app_id,omitempty"`
	FunctionID        string             `json:"function_id,omitempty"`
	BucketVer         uint32             `json:"bucket_ver"`
	BucketID          uint64             `json:"bucket_id"`
	KeyHash           uint64             `json:"key_hash"`
	Pointer           stqueue.PointerKey `json:"pointer"`
	Depth             int64              `json:"depth"`
	HotCount          int64              `json:"hot_count"`
	L0Count           int64              `json:"l0_count"`
	ColdCount         int64              `json:"cold_count"`
	InProgCount       int64              `json:"in_prog_count"`
	Parked            bool               `json:"parked"`
	ParkWakeAtMS      int64              `json:"park_wake_at_ms,omitempty"`
	NextAtMS          int64              `json:"next_at_ms,omitempty"`
	Priority          uint16             `json:"priority,omitempty"`
	Paused            bool               `json:"paused"`
	EstCardinality    float64            `json:"est_cardinality"`
	TopKeys           []BucketKeyStat    `json:"top_keys,omitempty"`
	MeanExecTimeMS    float64            `json:"mean_exec_time_ms,omitempty"`
	CompletionRate    float64            `json:"completion_rate,omitempty"`
	EstBurndownSec    float64            `json:"est_burndown_sec,omitempty"`
	BurndownKnown     bool               `json:"burndown_known"`
	BurndownSource    string             `json:"burndown_source,omitempty"`
	ConfiguredBuckets uint32             `json:"configured_buckets,omitempty"`
}

// GroupCardinalitySummary summarizes function/group-level (L4) cardinality,
// heavy-hitter raw keys, and bucket-depth distribution.
type GroupCardinalitySummary struct {
	GroupScope          string                        `json:"group_scope"`
	EstimatedUniqueKeys float64                       `json:"estimated_unique_keys"`
	BacklogSize         int64                         `json:"backlog_size"`
	TopKeys             []BucketKeyStat               `json:"top_keys,omitempty"`
	DepthHistogram      [stqueue.DepthHistBins]uint64 `json:"depth_histogram"`
}

// OverviewHistograms exposes the 16-bin log-scale depth, cardinality, and
// latency histograms from the shard telemetry snapshot.
type OverviewHistograms struct {
	BucketDepthBins      [16]int64 `json:"bucket_depth_bins"`
	KeysPerFunctionBins  [16]int64 `json:"keys_per_function_bins"`
	MaxFunctionKeys      int64     `json:"max_function_keys"`
	SystemLatencyBinsMS  [16]int64 `json:"system_latency_bins_ms"`
	SojournLatencyBinsMS [16]int64 `json:"sojourn_latency_bins_ms"`
	ExecDurationBinsMS   [16]int64 `json:"exec_duration_bins_ms"`
}

// QueueOverviewReq configures GetQueueOverview.
type QueueOverviewReq struct {
	Scope             *stqueue.ScopePath `json:"scope,omitempty"`
	ScopeLevel        uint8              `json:"scope_level,omitempty"`
	TopN              int                `json:"top_n,omitempty"`
	IncludeHistograms bool               `json:"include_histograms,omitempty"`
	IncludeLatency    bool               `json:"include_latency,omitempty"`
	IncludeLittlesLaw bool               `json:"include_littles_law,omitempty"`
}

// QueueOverviewResp is returned by GetQueueOverview.
type QueueOverviewResp struct {
	SampledAtMS             int64                        `json:"sampled_at_ms"`
	ShardName               string                       `json:"shard_name"`
	WindowSeconds           float64                      `json:"window_seconds"`
	Stats                   stqueue.QueueStats           `json:"stats"`
	ScopeStats              *stqueue.ScopeStatsResp      `json:"scope_stats,omitempty"`
	Latency                 []stqueue.ScopeLatency       `json:"latency,omitempty"`
	LatencyPartial          bool                         `json:"latency_partial,omitempty"`
	RollingUniqueKeys       uint64                       `json:"rolling_unique_keys"`
	GroupCardinality        *GroupCardinalitySummary     `json:"group_cardinality,omitempty"`
	TopBucketsByDepth       []BucketOverview             `json:"top_buckets_by_depth,omitempty"`
	TopBucketsByCardinality []BucketOverview             `json:"top_buckets_by_cardinality,omitempty"`
	TopBucketsByBurndown    []BucketOverview             `json:"top_buckets_by_burndown,omitempty"`
	TopHotKeys              []stqueue.HotKeyEntry        `json:"top_hot_keys,omitempty"`
	TopDeadClients          []stqueue.ClientTrafficEntry `json:"top_dead_clients,omitempty"`
	EnvLittlesLaw           []stqueue.LittlesLawMetrics  `json:"env_littles_law,omitempty"`
	FunctionLittlesLaw      []stqueue.LittlesLawMetrics  `json:"function_littles_law,omitempty"`
	Histograms              *OverviewHistograms          `json:"histograms,omitempty"`
}

// InspectBucketReq configures InspectBucket. Pointer takes precedence when set;
// otherwise Item is resolved through the shard's bucketing rules.
type InspectBucketReq struct {
	Pointer     *stqueue.PointerKey `json:"pointer,omitempty"`
	Item        *queue.QueueItem    `json:"item,omitempty"`
	SampleLimit int                 `json:"sample_limit,omitempty"`
	NowMS       int64               `json:"now_ms,omitempty"`
}

// InspectBucketResp is returned by InspectBucket.
type InspectBucketResp struct {
	SampledAtMS int64              `json:"sampled_at_ms"`
	Found       bool               `json:"found"`
	Bucket      BucketOverview     `json:"bucket"`
	SampleItems []*queue.QueueItem `json:"sample_items,omitempty"`
	Reasons     []WaitReason       `json:"reasons,omitempty"`
}

// InspectItemReq configures InspectItem.
type InspectItemReq struct {
	JobID string `json:"job_id"`
}

// InspectItemResp is returned by InspectItem and as elements of InspectRunResp.
type InspectItemResp struct {
	SampledAtMS     int64            `json:"sampled_at_ms"`
	JobID           string           `json:"job_id"`
	Item            *queue.QueueItem `json:"item,omitempty"`
	Location        string           `json:"location"`
	AtMS            int64            `json:"at_ms"`
	Attempt         uint32           `json:"attempt"`
	InProgress      bool             `json:"in_progress"`
	Position        int64            `json:"position"`
	PositionExact   bool             `json:"position_exact"`
	ScheduledWaitMS int64            `json:"scheduled_wait_ms"`
	EstQueueWaitSec float64          `json:"est_queue_wait_sec"`
	EstStartETASec  float64          `json:"est_start_eta_sec"`
	EstFinishETASec float64          `json:"est_finish_eta_sec"`
	ETAKnown        bool             `json:"eta_known"`
	ETASource       string           `json:"eta_source"`
	Bucket          BucketOverview   `json:"bucket"`
	WaitReasons     []WaitReason     `json:"wait_reasons,omitempty"`
}

// InspectRunResp is returned by InspectRun.
type InspectRunResp struct {
	SampledAtMS int64             `json:"sampled_at_ms"`
	RunID       ulid.ULID         `json:"run_id"`
	Items       []InspectItemResp `json:"items,omitempty"`
}

// PeekBucketReq configures PeekBucket. Pointer takes precedence when set;
// otherwise Item is resolved through the shard's bucketing rules.
type PeekBucketReq struct {
	Pointer *stqueue.PointerKey `json:"pointer,omitempty"`
	Item    *queue.QueueItem    `json:"item,omitempty"`
	FromMS  int64               `json:"from_ms,omitempty"`
	UntilMS int64               `json:"until_ms,omitempty"`
	Limit   int                 `json:"limit,omitempty"`
}

// PeekBucketResp is returned by PeekBucket.
type PeekBucketResp struct {
	SampledAtMS int64              `json:"sampled_at_ms"`
	Pointer     stqueue.PointerKey `json:"pointer"`
	Items       []*queue.QueueItem `json:"items,omitempty"`
}

// GetQueueOverview returns a point-in-time shard or scope-filtered overview
// including exact counts, group cardinality, Top-K bucket rankings (depth,
// cardinality, burndown), hot keys, dead clients, and optional Little's Law
// metrics and histograms.
func (s *Shard) GetQueueOverview(ctx context.Context, req QueueOverviewReq) (QueueOverviewResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return QueueOverviewResp{}, err
	}

	topN := req.TopN
	if topN <= 0 {
		topN = defaultOverviewTopN
	}

	nowMS := s.clock.NowMS()
	topOpts := stqueue.TopKOptions{TopN: topN, IncludeLatency: req.IncludeLatency}

	var scopeLevel uint8
	var zero [16]byte
	if req.ScopeLevel > stqueue.ScopeLevelL4 {
		return QueueOverviewResp{}, stqueue.ErrInvalidArg
	}
	if req.Scope != nil {
		scopeLevel = req.ScopeLevel
		if scopeLevel == 0 {
			scopeLevel = inferScopeLevel(*req.Scope)
		} else if scopeIDAtLevel(*req.Scope, scopeLevel) == zero {
			return QueueOverviewResp{}, stqueue.ErrInvalidArg
		}
		if scopeLevel != 0 {
			sc := *req.Scope
			topOpts.FilterScope = &sc
			topOpts.FilterLevel = scopeLevel
		}
		if req.Scope.L1 != zero {
			acct := req.Scope.L1
			topOpts.FilterAccount = &acct
		}
	}

	stats, err := s.client.Stats(ctx)
	if err != nil {
		return QueueOverviewResp{}, err
	}
	snap, err := s.client.TelemetrySnapshot(ctx, nowMS, topOpts)
	if err != nil {
		return QueueOverviewResp{}, err
	}

	resp := QueueOverviewResp{
		SampledAtMS:             nowMS,
		ShardName:               s.Name(),
		WindowSeconds:           snap.WindowSeconds,
		Stats:                   stats,
		Latency:                 snap.Latency,
		LatencyPartial:          snap.LatencyPartial,
		RollingUniqueKeys:       snap.RollingUniqueKeys,
		TopBucketsByDepth:       s.bucketOverviewsFromRankings(ctx, snap.TopBucketsByDepth),
		TopBucketsByCardinality: s.bucketOverviewsFromRankings(ctx, snap.TopBucketsByCardinality),
		TopBucketsByBurndown:    s.bucketOverviewsFromRankings(ctx, snap.TopBucketsByBurndown),
		TopHotKeys:              snap.TopHotKeys,
		TopDeadClients:          snap.TopDeadClients,
	}

	if req.Scope != nil && scopeLevel != 0 {
		ss, err := s.client.ScopeStats(ctx, *req.Scope, scopeLevel)
		if err != nil {
			return QueueOverviewResp{}, err
		}
		resp.ScopeStats = &ss
		if scopeLevel == stqueue.ScopeLevelL4 && req.Scope.L4 != zero {
			gs, ok, err := s.client.GroupSketches(ctx, req.Scope.L4)
			if err != nil {
				return QueueOverviewResp{}, err
			}
			if ok {
				resp.GroupCardinality = &GroupCardinalitySummary{
					GroupScope:          scopeIDString(gs.GroupScope),
					EstimatedUniqueKeys: gs.EstimatedUniqueKeys,
					BacklogSize:         gs.BacklogSize,
					TopKeys:             projectTopKeys(gs.TopKeys, gs.TotalObserved, gs.BacklogSize),
					DepthHistogram:      gs.DepthHistogram,
				}
				resp.RollingUniqueKeys = uint64(math.Round(gs.EstimatedUniqueKeys))
			} else {
				// Never leak global shard RollingUniqueKeys for an empty/unknown L4 scope.
				resp.RollingUniqueKeys = 0
			}
		}
	}

	if req.IncludeLittlesLaw {
		resp.EnvLittlesLaw = snap.EnvLittlesLaw
		resp.FunctionLittlesLaw = snap.FunctionLittlesLaw
	}

	if req.IncludeHistograms {
		resp.Histograms = &OverviewHistograms{
			BucketDepthBins:      snap.BucketDepthBins,
			KeysPerFunctionBins:  snap.KeysPerFunctionBins,
			MaxFunctionKeys:      snap.MaxFunctionKeys,
			SystemLatencyBinsMS:  snap.SystemLatencyBinsMS,
			SojournLatencyBinsMS: snap.SojournLatencyBinsMS,
			ExecDurationBinsMS:   snap.ExecDurationBinsMS,
		}
	}

	return resp, nil
}

// InspectBucket inspects a single queue bucket (resolved either by exact
// PointerKey or via a real/synthetic QueueItem), optionally peeking up to
// SampleLimit items non-destructively.
func (s *Shard) InspectBucket(ctx context.Context, req InspectBucketReq) (InspectBucketResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return InspectBucketResp{}, err
	}

	if req.SampleLimit < 0 {
		return InspectBucketResp{}, stqueue.ErrInvalidArg
	}
	sampleLimit := req.SampleLimit
	if sampleLimit > int(queue.AbsoluteQueuePeekMax) {
		sampleLimit = int(queue.AbsoluteQueuePeekMax)
	}

	ptr, configuredBuckets, err := s.resolveDiagnosticPointer(ctx, req.Pointer, req.Item)
	if err != nil {
		return InspectBucketResp{}, err
	}

	nowMS := req.NowMS
	if nowMS <= 0 {
		nowMS = s.clock.NowMS()
	}

	insp, found, err := s.client.InspectBucket(ctx, ptr)
	if err != nil {
		return InspectBucketResp{}, err
	}
	if !found {
		return InspectBucketResp{
			SampledAtMS: nowMS,
			Found:       false,
			Bucket:      emptyBucketOverview(ptr, configuredBuckets),
		}, nil
	}

	bucket := bucketOverviewFromInspection(insp, configuredBuckets)
	resp := InspectBucketResp{
		SampledAtMS: nowMS,
		Found:       true,
		Bucket:      bucket,
		Reasons:     deriveBucketWaitReasons(bucket, nowMS),
	}

	if sampleLimit > 0 {
		items, err := s.peekDecodedBucket(ctx, ptr, 0, math.MaxInt64, sampleLimit)
		if err != nil {
			return InspectBucketResp{}, err
		}
		resp.SampleItems = items
	}

	return resp, nil
}

// InspectItem returns a point-in-time diagnostic snapshot of one live queued or
// in-progress item including its decoded QueueItem, tier location, queue
// position, start/finish ETA, owning bucket telemetry, and deterministic
// WaitReasons.
func (s *Shard) InspectItem(ctx context.Context, req InspectItemReq) (InspectItemResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return InspectItemResp{}, err
	}
	if req.JobID == "" {
		return InspectItemResp{}, stqueue.ErrInvalidArg
	}

	var (
		insp stqueue.ItemInspection
		err  = stqueue.ErrNotFound
	)
	if fKey, ok := parseFinalizeJobIDHash(req.JobID); ok {
		insp, err = s.client.InspectItem(ctx, stqueue.InspectItemReq{
			ItemIDHash: fKey,
		})
	}
	if errors.Is(err, stqueue.ErrNotFound) {
		insp, err = s.client.InspectItem(ctx, stqueue.InspectItemReq{
			ItemIDHash: ItemIDHash(req.JobID),
		})
		if errors.Is(err, stqueue.ErrNotFound) {
			if hashed := queue.HashID(ctx, req.JobID); hashed != req.JobID {
				insp, err = s.client.InspectItem(ctx, stqueue.InspectItemReq{
					ItemIDHash: ItemIDHash(hashed),
				})
			}
		}
	}
	if err != nil {
		if errors.Is(err, stqueue.ErrNotFound) {
			return InspectItemResp{}, queue.ErrQueueItemNotFound
		}
		return InspectItemResp{}, err
	}

	return s.buildInspectItemResp(ctx, s.clock.NowMS(), insp)
}

// InspectRun inspects all currently live queue items belonging to runID, sorted
// deterministically by (AtMS, JobID). Concurrently completed/canceled items are
// skipped cleanly.
func (s *Shard) InspectRun(ctx context.Context, runID ulid.ULID) (InspectRunResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return InspectRunResp{}, err
	}

	nowMS := s.clock.NowMS()
	groupResp, err := s.client.ItemsByGroup(ctx, stqueue.ItemsByGroupReq{
		GroupID: runID,
	})
	if err != nil {
		return InspectRunResp{}, err
	}

	items := make([]InspectItemResp, 0, len(groupResp.Items))
	for _, summary := range groupResp.Items {
		if err := ctx.Err(); err != nil {
			return InspectRunResp{}, err
		}
		ptr := summary.Pointer
		insp, err := s.client.InspectItem(ctx, stqueue.InspectItemReq{
			ItemIDHash: summary.ItemIDHash,
			Pointer:    &ptr,
			GroupScope: ptr.Scope.L4,
		})
		if err != nil {
			if errors.Is(err, stqueue.ErrNotFound) {
				continue
			}
			return InspectRunResp{}, err
		}
		itemResp, err := s.buildInspectItemResp(ctx, nowMS, insp)
		if err != nil {
			return InspectRunResp{}, err
		}
		items = append(items, itemResp)
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].AtMS != items[j].AtMS {
			return items[i].AtMS < items[j].AtMS
		}
		return items[i].JobID < items[j].JobID
	})

	return InspectRunResp{
		SampledAtMS: nowMS,
		RunID:       runID,
		Items:       items,
	}, nil
}

// PeekBucket non-destructively reads up to Limit queued items from a bucket
// (resolved by exact Pointer or synthetic QueueItem) across Hot, L0, and Cold
// tiers and decodes them into []*queue.QueueItem.
func (s *Shard) PeekBucket(ctx context.Context, req PeekBucketReq) (PeekBucketResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return PeekBucketResp{}, err
	}

	if req.Limit < 0 {
		return PeekBucketResp{}, stqueue.ErrInvalidArg
	}

	ptr, _, err := s.resolveDiagnosticPointer(ctx, req.Pointer, req.Item)
	if err != nil {
		return PeekBucketResp{}, err
	}

	untilMS := req.UntilMS
	if untilMS == 0 {
		untilMS = math.MaxInt64
	}
	limit := req.Limit
	if limit == 0 {
		limit = defaultPeekBucketLim
	}
	if limit > int(queue.AbsoluteQueuePeekMax) {
		limit = int(queue.AbsoluteQueuePeekMax)
	}

	items, err := s.peekDecodedBucket(ctx, ptr, req.FromMS, untilMS, limit)
	if err != nil {
		return PeekBucketResp{}, err
	}

	return PeekBucketResp{
		SampledAtMS: s.clock.NowMS(),
		Pointer:     ptr,
		Items:       items,
	}, nil
}

// -----------------------------------------------------------------------------
// Diagnostic helpers
// -----------------------------------------------------------------------------

func (s *Shard) resolveDiagnosticPointer(ctx context.Context, ptr *stqueue.PointerKey, item *queue.QueueItem) (stqueue.PointerKey, uint32, error) {
	if ptr != nil {
		return *ptr, s.configuredBucketsForScope(ctx, ptr.Scope, item), nil
	}
	if item != nil {
		resolved, _, _, configured := s.bucketInfoForItem(ctx, *item)
		return resolved, configured, nil
	}
	return stqueue.PointerKey{}, 0, stqueue.ErrInvalidArg
}

func (s *Shard) configuredBucketsForScope(ctx context.Context, scope stqueue.ScopePath, item *queue.QueueItem) uint32 {
	if s.opts.bucketCountFn == nil {
		return 0
	}
	if item != nil {
		return s.opts.bucketCountFn(ctx, scope, *item)
	}
	var synthetic queue.QueueItem
	synthetic.WorkspaceID = uuid.UUID(scope.L2)
	synthetic.FunctionID = uuid.UUID(scope.L4)
	synthetic.Data.Identifier.AccountID = uuid.UUID(scope.L1)
	synthetic.Data.Identifier.WorkspaceID = uuid.UUID(scope.L2)
	synthetic.Data.Identifier.AppID = uuid.UUID(scope.L3)
	synthetic.Data.Identifier.WorkflowID = uuid.UUID(scope.L4)
	return s.opts.bucketCountFn(ctx, scope, synthetic)
}

func (s *Shard) peekDecodedBucket(ctx context.Context, ptr stqueue.PointerKey, fromMS, untilMS int64, limit int) ([]*queue.QueueItem, error) {
	var out []*queue.QueueItem
	var decErr error
	if err := s.forEachPointerStoredItemWithBatch(ctx, ptr, fromMS, untilMS, limit, func(st stqueue.StoredItem) bool {
		if err := ctx.Err(); err != nil {
			decErr = err
			return false
		}
		qi, err := DecodeStoredItem(st)
		if err != nil {
			decErr = err
			return false
		}
		out = append(out, qi)
		return limit <= 0 || len(out) < limit
	}); err != nil {
		return nil, err
	}
	if decErr != nil {
		return nil, decErr
	}
	return out, nil
}

func (s *Shard) buildInspectItemResp(ctx context.Context, nowMS int64, insp stqueue.ItemInspection) (InspectItemResp, error) {
	var qi *queue.QueueItem
	var itemRawKeyHash uint64
	var configuredBuckets uint32

	if len(insp.Item.Payload) > 0 || isFinalizeItem(insp.Item.Flags, insp.Item.Pointer) {
		decoded, err := DecodeStoredItem(insp.Item)
		if err != nil {
			return InspectItemResp{}, err
		}
		qi = decoded
		_, itemRawKeyHash, _, configuredBuckets = s.bucketInfoForItem(ctx, *qi)
	} else {
		configuredBuckets = s.configuredBucketsForScope(ctx, insp.Item.Pointer.Scope, nil)
	}

	jobID := string(insp.Item.ItemID)
	if isFinalizeItem(insp.Item.Flags, insp.Item.Pointer) && qi != nil {
		jobID = qi.ID
	} else if jobID == "" && qi != nil {
		jobID = qi.ID
	}

	bucket := bucketOverviewFromInspection(insp.Bucket, configuredBuckets)
	// Preserve pointer metadata even if bucket inspection was empty (e.g. single
	// in-progress item whose pointer has already drained).
	if bucket.Pointer == (stqueue.PointerKey{}) {
		bucket = emptyBucketOverview(insp.Item.Pointer, configuredBuckets)
		bucket.Priority = insp.Bucket.Priority
		bucket.Paused = insp.Bucket.Paused
	}

	reasons := deriveItemWaitReasons(insp, bucket, itemRawKeyHash, nowMS)

	return InspectItemResp{
		SampledAtMS:     nowMS,
		JobID:           jobID,
		Item:            qi,
		Location:        itemLocationString(insp.Item.Location),
		AtMS:            insp.Item.AtMS,
		Attempt:         insp.Item.Attempt,
		InProgress:      insp.Item.InProgress || insp.Item.Location == stqueue.ItemLocInProg,
		Position:        insp.Position,
		PositionExact:   insp.PositionExact,
		ScheduledWaitMS: insp.ScheduledWaitMS,
		EstQueueWaitSec: insp.EstQueueWaitSec,
		EstStartETASec:  insp.EstStartETASec,
		EstFinishETASec: insp.EstFinishETASec,
		ETAKnown:        insp.ETAKnown,
		ETASource:       insp.ETASource,
		Bucket:          bucket,
		WaitReasons:     reasons,
	}, nil
}

func (s *Shard) bucketOverviewsFromRankings(ctx context.Context, entries []stqueue.BucketRankingEntry) []BucketOverview {
	if len(entries) == 0 {
		return nil
	}
	out := make([]BucketOverview, len(entries))
	for i, e := range entries {
		configured := s.configuredBucketsForScope(ctx, e.Pointer.Scope, nil)
		out[i] = bucketOverviewFromRanking(e, configured)
	}
	return out
}

func emptyBucketOverview(ptr stqueue.PointerKey, configuredBuckets uint32) BucketOverview {
	return BucketOverview{
		AccountID:         scopeIDString(ptr.Scope.L1),
		EnvID:             scopeIDString(ptr.Scope.L2),
		AppID:             scopeIDString(ptr.Scope.L3),
		FunctionID:        scopeIDString(ptr.Scope.L4),
		BucketVer:         ptr.BucketVer,
		BucketID:          ptr.BucketID,
		KeyHash:           ptr.KeyHash,
		Pointer:           ptr,
		ConfiguredBuckets: configuredBuckets,
	}
}

func bucketOverviewFromRanking(e stqueue.BucketRankingEntry, configuredBuckets uint32) BucketOverview {
	return BucketOverview{
		AccountID:         scopeIDString(e.Pointer.Scope.L1),
		EnvID:             scopeIDString(e.Pointer.Scope.L2),
		AppID:             scopeIDString(e.Pointer.Scope.L3),
		FunctionID:        scopeIDString(e.Pointer.Scope.L4),
		BucketVer:         e.Pointer.BucketVer,
		BucketID:          e.Pointer.BucketID,
		KeyHash:           e.Pointer.KeyHash,
		Pointer:           e.Pointer,
		Depth:             e.Depth,
		HotCount:          e.HotCount,
		L0Count:           e.L0Count,
		ColdCount:         e.ColdCount,
		InProgCount:       e.InProgCount,
		Parked:            e.Parked,
		ParkWakeAtMS:      e.ParkWakeAtMS,
		NextAtMS:          e.NextAtMS,
		EstCardinality:    e.EstCardinality,
		TopKeys:           projectTopKeys(e.TopKeys, e.TotalObserved, e.Depth),
		MeanExecTimeMS:    e.MeanExecTimeMS,
		CompletionRate:    e.CompletionRate,
		EstBurndownSec:    e.EstBurndownSec,
		BurndownKnown:     e.BurndownKnown,
		BurndownSource:    e.BurndownSource,
		ConfiguredBuckets: configuredBuckets,
	}
}

func bucketOverviewFromInspection(insp stqueue.BucketInspection, configuredBuckets uint32) BucketOverview {
	ov := bucketOverviewFromRanking(insp.BucketRankingEntry, configuredBuckets)
	ov.Priority = insp.Priority
	ov.Paused = insp.Paused
	return ov
}

func projectTopKeys(entries []stqueue.TopKeyEntry, totalObserved uint64, minTotal int64) []BucketKeyStat {
	if len(entries) == 0 {
		return nil
	}
	var sumEntries uint64
	for _, e := range entries {
		sumEntries += e.Count
	}
	denom := sumEntries
	if minTotal > 0 && uint64(minTotal) > denom {
		denom = uint64(minTotal)
	}
	if totalObserved > denom {
		denom = totalObserved
	}
	out := make([]BucketKeyStat, len(entries))
	for i, e := range entries {
		var share float64
		if denom > 0 {
			share = float64(e.Count) / float64(denom)
			if share > 1.0 {
				share = 1.0
			}
		}
		out[i] = BucketKeyStat{
			KeyHash:   e.KeyHash,
			KeySample: string(e.KeySample),
			Count:     e.Count,
			Error:     e.Error,
			Share:     share,
		}
	}
	return out
}

func bucketHasDueWork(bucket BucketOverview, nowMS int64) bool {
	if bucket.HotCount == 0 && bucket.ColdCount == 0 {
		// All queued items are in the L0 future timer wheel; nothing is due yet.
		return false
	}
	return bucket.NextAtMS > 0 && bucket.NextAtMS <= nowMS
}

func bucketIsActivelyParked(bucket BucketOverview, nowMS int64) bool {
	return bucket.Parked && (bucket.ParkWakeAtMS == 0 || bucket.ParkWakeAtMS > nowMS)
}

func deriveBucketWaitReasons(bucket BucketOverview, nowMS int64) []WaitReason {
	var reasons []WaitReason
	activelyParked := bucketIsActivelyParked(bucket, nowMS)
	if bucket.Paused {
		reasons = append(reasons, WaitReasonScopePaused)
	}
	if activelyParked {
		reasons = append(reasons, WaitReasonBucketParked)
	}
	if bucket.Depth > 0 {
		reasons = append(reasons, WaitReasonBucketBacklog)
	}
	if bucket.EstCardinality > 1.5 && bucket.Depth > 0 {
		reasons = append(reasons, WaitReasonSharedBucketContention)
	}
	if bucket.Depth > 0 && bucket.InProgCount == 0 && bucket.CompletionRate == 0 && !bucket.Paused && !activelyParked && bucketHasDueWork(bucket, nowMS) {
		reasons = append(reasons, WaitReasonStalledNoCompletions)
	}
	return reasons
}

func deriveItemWaitReasons(insp stqueue.ItemInspection, bucket BucketOverview, itemRawKeyHash uint64, nowMS int64) []WaitReason {
	if insp.Item.InProgress || insp.Item.Location == stqueue.ItemLocInProg {
		return []WaitReason{WaitReasonRunning}
	}
	var reasons []WaitReason
	activelyParked := bucketIsActivelyParked(bucket, nowMS)
	if insp.ScheduledWaitMS > 0 {
		reasons = append(reasons, WaitReasonScheduledFuture)
	}
	if bucket.Paused {
		reasons = append(reasons, WaitReasonScopePaused)
	}
	if activelyParked {
		reasons = append(reasons, WaitReasonBucketParked)
	}
	if insp.Position > 0 {
		reasons = append(reasons, WaitReasonBucketBacklog)
	}
	if insp.Position > 0 && isSharedBucketContentionForItem(bucket, itemRawKeyHash) {
		reasons = append(reasons, WaitReasonSharedBucketContention)
	}
	if bucket.Depth > 0 && bucket.InProgCount == 0 && bucket.CompletionRate == 0 && !bucket.Paused && !activelyParked && bucketHasDueWork(bucket, nowMS) {
		reasons = append(reasons, WaitReasonStalledNoCompletions)
	}
	return reasons
}

func isSharedBucketContentionForItem(bucket BucketOverview, itemRawKeyHash uint64) bool {
	if bucket.EstCardinality <= 1.5 {
		return false
	}
	if len(bucket.TopKeys) == 0 {
		return bucket.Depth > 1
	}
	top := bucket.TopKeys[0]
	if itemRawKeyHash != 0 && top.KeyHash != itemRawKeyHash {
		return true
	}
	if itemRawKeyHash == 0 {
		return top.Share >= 0.5
	}
	// Item belongs to the #1 key itself; only report shared contention if other
	// keys still account for a majority of the bucket's traffic.
	return top.Share < 0.5
}

func scopeIDAtLevel(scope stqueue.ScopePath, level uint8) [16]byte {
	switch level {
	case stqueue.ScopeLevelL1:
		return scope.L1
	case stqueue.ScopeLevelL2:
		return scope.L2
	case stqueue.ScopeLevelL3:
		return scope.L3
	case stqueue.ScopeLevelL4:
		return scope.L4
	default:
		return [16]byte{}
	}
}

func inferScopeLevel(scope stqueue.ScopePath) uint8 {
	var zero [16]byte
	switch {
	case scope.L4 != zero:
		return stqueue.ScopeLevelL4
	case scope.L3 != zero:
		return stqueue.ScopeLevelL3
	case scope.L2 != zero:
		return stqueue.ScopeLevelL2
	case scope.L1 != zero:
		return stqueue.ScopeLevelL1
	default:
		return 0
	}
}

func scopeIDString(id [16]byte) string {
	var zero [16]byte
	if id == zero {
		return ""
	}
	return uuid.UUID(id).String()
}

func itemLocationString(loc stqueue.ItemLocation) string {
	switch loc {
	case stqueue.ItemLocInProg:
		return "in_progress"
	case stqueue.ItemLocHot:
		return "hot"
	case stqueue.ItemLocL0:
		return "l0"
	case stqueue.ItemLocCold:
		return "cold"
	default:
		return "unknown"
	}
}
