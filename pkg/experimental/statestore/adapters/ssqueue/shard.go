package ssqueue

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"errors"
	"fmt"
	"iter"
	"math/rand/v2"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/queue"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/oklog/ulid/v2"
)

// InspectOptions configures Shard.Inspect.
type InspectOptions struct {
	TopN           int
	IncludeLatency bool
	FilterAccount  *uuid.UUID
	GroupScope     *uuid.UUID
}

// InspectSnapshot aggregates first-class statestore queue observability for
// debugapi, telemetry, and tests.
type InspectSnapshot struct {
	Stats        stqueue.QueueStats
	Telemetry    stqueue.TopKSnapshot
	ClientDeaths stqueue.ClientDeathSnapshot
	GroupSketch  *stqueue.GroupSketchesSnapshot
}

// Shard implements queue.QueueShard, queue.QueueScanner,
// queue.QueueScannerRoleProvider, and queue.CapacityReleaseNotifier over a
// statestore QueueClient and KVBackend.
//
// Shard is a thin, stateless adapter with zero per-item Go heap maps: all item,
// lease, pointer, and idempotency state lives authoritatively in QueueClient
// (with LeaseToken, Slot, and ExpiresAtMS packed inside LeaseID).
type Shard struct {
	queue.ShadowNoop

	opts          options
	qopts         *queue.QueueOptions
	clock         sys.Clock
	client        QueueClient
	ackBatcher    *ackBatcher
	wakeCoalescer wakeCoalescer
	local         *LocalBackend // non-nil for NewEmbedded
	kv            KVBackend
	ownsKV        bool
	ownsCli       bool
	ownerID       [16]byte
	claimSeq      atomic.Uint64

	ewmaMu   sync.RWMutex
	ewma     map[uuid.UUID]int64
	ewmaRing []uuid.UUID
	ewmaHead int

	// Immutable per-shard static run-scoped system queue L4 scopes: built-in
	// scopes ("job-promote", queue.KindPause) unioned with any custom queue names
	// configured via WithQueueOptions(queue.WithKindToQueueMapping(...)).
	staticRunSysScopes [][16]byte

	// Bounded dynamic set of non-standard system queue L4 scopes observed on
	// enqueued items carrying a non-zero RunID. Empty on the normal path since
	// known and kind-mapped run-scoped system queues are derived statically.
	dynRunSysMu        sync.RWMutex
	dynRunSysScopes    [][16]byte
	hasDynRunSysScopes atomic.Bool
	dynRunSysOverflow  atomic.Bool
}

const (
	maxEWMAEntries         = 16384
	jobPromoteQueueName    = "job-promote"
	jobPromoteQueuePrefix  = "job-promote:"
	maxDynamicRunSysScopes = 16
)

// staticRunSystemQueueScopes lists global system queue L4 scopes that can carry
// items belonging to a user run's RunID (GroupID):
//   - "job-promote": shared/legacy job-promotion queue name
//   - queue.KindPause ("pause"): pause timeout jobs when mapped via WithKindToQueueMapping
//
// Per-function promotion queues ("job-promote:<fnID>", pkg/execution/queue/enqueue.go)
// are added dynamically per FunctionID in cancelGroupReq.
var staticRunSystemQueueScopes = [][16]byte{
	SystemScopeID(jobPromoteQueueName),
	SystemScopeID(queue.KindPause),
}

var (
	_ queue.QueueShard               = (*Shard)(nil)
	_ queue.QueueScanner             = (*Shard)(nil)
	_ queue.QueueScannerRoleProvider = (*Shard)(nil)
	_ queue.CapacityReleaseNotifier  = (*Shard)(nil)
	_ queue.QueueRunInspector        = (*Shard)(nil)
)

// NewEmbedded creates a self-contained ssqueue.Shard.
//
// Pass dir == "" for a zero-disk in-memory shard ideal for unit tests.
// Pass a directory path for a durable shard backed by WAL + coldlog/coldstore +
// file-backed KV state that recovers cleanly across restarts.
func NewEmbedded(dir string, opts ...Option) (*Shard, error) {
	o := applyOptions(opts)

	var kv KVBackend
	ownsKV := false
	if o.kv != nil {
		kv = o.kv
	} else if dir == "" {
		kv = NewMemKV(o.clock)
		ownsKV = true
	} else {
		var err error
		kv, err = OpenFileMemKV(filepath.Join(dir, "kv"), o.clock)
		if err != nil {
			return nil, err
		}
		ownsKV = true
	}

	lb, err := newLocalBackendWithOptions(context.Background(), dir, o)
	if err != nil {
		if ownsKV {
			_ = kv.Close()
		}
		return nil, err
	}

	s := newShard(lb, kv, o)
	s.local = lb
	s.ownsCli = true
	s.ownsKV = ownsKV
	return s, nil
}

// NewCluster creates an ssqueue.Shard over a replicated QueueClient
// and KVBackend. Both a queue client and a KV backend (either passed directly
// or via WithKV) are required; NewCluster never falls back to a local MemKV.
func NewCluster(qClient QueueClient, kvBackend KVBackend, opts ...Option) (*Shard, error) {
	if qClient == nil {
		return nil, fmt.Errorf("ssqueue: queue client is required")
	}
	o := applyOptions(opts)
	kv := kvBackend
	if kv == nil {
		kv = o.kv
	}
	if kv == nil {
		return nil, fmt.Errorf("ssqueue: kv backend is required for cluster shard")
	}
	return newShard(qClient, kv, o), nil
}

func newShard(qClient QueueClient, kv KVBackend, o options) *Shard {
	var ownerID [16]byte
	_, _ = crand.Read(ownerID[:])
	qopts := queue.NewQueueOptions(o.queueOpts...)
	s := &Shard{
		opts:               o,
		qopts:              qopts,
		clock:              o.clock,
		client:             qClient,
		kv:                 kv,
		ownerID:            ownerID,
		ewma:               make(map[uuid.UUID]int64),
		staticRunSysScopes: buildStaticRunSystemScopes(qopts),
	}
	if o.ackBatchSize > 1 && o.ackBatchWindow > 0 {
		s.ackBatcher = newAckBatcher(qClient, o.ackBatchSize, o.ackBatchWindow)
	}
	return s
}

// Close shuts down background maintenance loops and releases owned storage
// resources.
func (s *Shard) Close() error {
	s.wakeCoalescer.Close()
	var firstErr error
	if s.ownsCli && s.client != nil {
		if err := s.client.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.ownsKV && s.kv != nil {
		if err := s.kv.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Name implements queue.QueueShard.
func (s *Shard) Name() string { return s.opts.name }

// Kind implements queue.QueueShard.
func (s *Shard) Kind() enums.QueueShardKind { return KindQueueShard }

// ShardAssignmentConfig implements queue.QueueShard.
func (s *Shard) ShardAssignmentConfig() queue.ShardAssignmentConfig {
	return s.opts.shardAssignmentConfig
}

// Client returns the underlying QueueClient.
func (s *Shard) Client() QueueClient { return s.client }

// LocalBackend returns the embedded LocalBackend when created via NewEmbedded,
// or nil for cluster shards.
func (s *Shard) LocalBackend() *LocalBackend { return s.local }

// SetScopePriority updates the out-of-band scheduling weight for a scope or
// pointer without altering routing.
func (s *Shard) SetScopePriority(ctx context.Context, req SetScopePriorityReq) error {
	stReq, err := req.toStoreReq()
	if err != nil {
		return err
	}
	return s.client.SetScopePriority(ctx, stReq)
}

// PriorityProfile returns the shard's effective (normalized) L1/L2 priority profile.
func (s *Shard) PriorityProfile() PriorityProfile {
	return s.opts.priorityProfile
}

// SetAccountPriority sets an explicit L1 billing-tier dispatch weight for an
// account (e.g., PriorityAccountFree, PriorityAccountPro, PriorityAccountEnterprise).
func (s *Shard) SetAccountPriority(ctx context.Context, accountID [16]byte, priority uint16, version uint64) error {
	return s.SetScopePriority(ctx, SetAccountPriorityReq(accountID, priority, version))
}

// SetFreeAccountPriority assigns the shard PriorityProfile's AccountFree weight
// (default PriorityAccountFree = 150) at L1.
func (s *Shard) SetFreeAccountPriority(ctx context.Context, accountID [16]byte, version uint64) error {
	return s.SetAccountPriority(ctx, accountID, s.opts.priorityProfile.AccountFree, version)
}

// SetProAccountPriority assigns the shard PriorityProfile's AccountPro weight
// (default PriorityAccountPro = 350) at L1.
func (s *Shard) SetProAccountPriority(ctx context.Context, accountID [16]byte, version uint64) error {
	return s.SetAccountPriority(ctx, accountID, s.opts.priorityProfile.AccountPro, version)
}

// SetEnterpriseAccountPriority assigns the shard PriorityProfile's
// AccountEnterprise weight (default PriorityAccountEnterprise = 500) at L1.
func (s *Shard) SetEnterpriseAccountPriority(ctx context.Context, accountID [16]byte, version uint64) error {
	return s.SetAccountPriority(ctx, accountID, s.opts.priorityProfile.AccountEnterprise, version)
}

// SetProductionEnvPriority assigns the shard PriorityProfile's EnvProduction
// weight (default PriorityEnvProduction = 400) at L2 so a production
// environment beats non-production (preview/branch) environments 4:1 within its
// account without affecting cross-account L1 fairness.
func (s *Shard) SetProductionEnvPriority(ctx context.Context, envID [16]byte, version uint64) error {
	return s.SetScopePriority(ctx, SetScopePriorityReq{
		Level:    ScopePriorityL2,
		ScopeID:  envID,
		Priority: s.opts.priorityProfile.EnvProduction,
		Version:  version,
		Explicit: true,
	})
}

// SetPreviewEnvPriority assigns the shard PriorityProfile's EnvPreview weight
// (default PriorityEnvPreview = 100) at L2 for a non-production (preview or
// branch) environment.
func (s *Shard) SetPreviewEnvPriority(ctx context.Context, envID [16]byte, version uint64) error {
	return s.SetScopePriority(ctx, SetScopePriorityReq{
		Level:    ScopePriorityL2,
		ScopeID:  envID,
		Priority: s.opts.priorityProfile.EnvPreview,
		Version:  version,
		Explicit: true,
	})
}

// PauseScope pauses dispatch for all pointers under (req.Level, req.ScopeID)
// via the replicated scope control table.
func (s *Shard) PauseScope(ctx context.Context, req stqueue.PauseScopeReq) error {
	return s.client.PauseScope(ctx, req)
}

// UnpauseScope resumes dispatch for pointers under (req.Level, req.ScopeID).
func (s *Shard) UnpauseScope(ctx context.Context, req stqueue.PauseScopeReq) error {
	return s.client.UnpauseScope(ctx, req)
}

// IsScopePaused reports whether (level, scopeID) is currently paused.
func (s *Shard) IsScopePaused(ctx context.Context, level uint8, scopeID [16]byte) (bool, error) {
	return s.client.IsScopePaused(ctx, level, scopeID)
}

// PauseFunction pauses dispatch for all pointers belonging to scope.FunctionID.
func (s *Shard) PauseFunction(ctx context.Context, scope queue.Scope) error {
	if scope.FunctionID == uuid.Nil {
		return stqueue.ErrInvalidArg
	}
	if s.opts.bucketFn == nil {
		return s.client.PauseScope(ctx, stqueue.PauseScopeReq{
			Level:   stqueue.ScopeLevelL4,
			ScopeID: scope.FunctionID,
		})
	}
	l4s, err := s.functionL4Scopes(ctx, scope)
	if err != nil {
		return err
	}
	for _, l4 := range l4s {
		if err := s.client.PauseScope(ctx, stqueue.PauseScopeReq{
			Level:   stqueue.ScopeLevelL4,
			ScopeID: l4,
		}); err != nil {
			return err
		}
	}
	return nil
}

func syntheticItemForScope(scope queue.Scope, partitionID string) queue.QueueItem {
	var synthetic queue.QueueItem
	synthetic.WorkspaceID = scope.EnvID
	synthetic.FunctionID = scope.FunctionID
	synthetic.Data.WorkspaceID = scope.EnvID
	synthetic.Data.Identifier.AccountID = scope.AccountID
	synthetic.Data.Identifier.WorkspaceID = scope.EnvID
	synthetic.Data.Identifier.WorkflowID = scope.FunctionID
	if scope.IsSystem && partitionID != "" {
		qn := partitionID
		synthetic.QueueName = &qn
		synthetic.Data.QueueName = &qn
	}
	return synthetic
}

func (s *Shard) functionL4Scopes(ctx context.Context, scope queue.Scope) ([][16]byte, error) {
	var zero [16]byte
	seen := make(map[[16]byte]struct{}, 2)
	add := func(id [16]byte) {
		if id != zero {
			seen[id] = struct{}{}
		}
	}
	add([16]byte(scope.FunctionID))
	probe, _ := s.pointerKeyForItem(ctx, syntheticItemForScope(scope, ""))
	add(probe.Scope.L4)

	ptrs, err := s.pointersForPartition(ctx, scope, "")
	if err != nil {
		return nil, err
	}
	for _, ptr := range ptrs {
		add(ptr.Scope.L4)
	}
	out := make([][16]byte, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	return out, nil
}

// ScopeStats returns exact per-scope queue counts across Hot, L0, Cold, and InProg.
func (s *Shard) ScopeStats(ctx context.Context, scope stqueue.ScopePath, level uint8) (stqueue.ScopeStatsResp, error) {
	return s.client.ScopeStats(ctx, scope, level)
}

// PeekPointer non-destructively reads queued items for a single PointerKey
// across Hot, L0, and Cold tiers.
func (s *Shard) PeekPointer(ctx context.Context, req stqueue.PeekPointerReq) (stqueue.PeekPointerResp, error) {
	return s.client.PeekPointer(ctx, req)
}

// bucketInfoForItem computes the key-queue PointerKey, un-modulo'd raw key
// hash (before WithBucketCountFunc applies % N, so group/per-bucket cardinality
// and heavy-hitter sketches observe true distinct raw keys), optional
// KeySample, and configured bucket count (0 when unbounded) for item.
func (s *Shard) bucketInfoForItem(ctx context.Context, item queue.QueueItem) (ptr stqueue.PointerKey, rawKeyHash uint64, keySample []byte, configuredBuckets uint32) {
	bk := DefaultBucketKeyForItem(item)
	rawKeyHash = bk.KeyHash
	if s.opts.bucketCountFn != nil && bk.KeyHash != 0 {
		if n := s.opts.bucketCountFn(ctx, bk.Scope, item); n > 0 {
			configuredBuckets = n
			bk.KeyHash = bk.KeyHash % uint64(n)
			bk.BucketID = mixBucketCount(bk.BucketID, n)
		}
	}
	if s.opts.bucketFn != nil {
		beforeFnKeyHash := bk.KeyHash
		bk = s.opts.bucketFn(ctx, item, bk)
		if bk.KeyHash != beforeFnKeyHash {
			if bk.KeyHash != 0 {
				rawKeyHash = bk.KeyHash
			} else if len(bk.KeySample) > 0 {
				rawKeyHash = xxhash.Sum64(bk.KeySample)
			} else {
				rawKeyHash = 0
			}
		}
	}
	// pin queue-generated finalize jobs to FinalizeBucketID even when a custom
	// bucketFn is installed so F can never be routed into a normal bucket.
	if item.Data.Kind == queue.KindFinalize {
		bk.BucketID = stqueue.FinalizeBucketID
		bk.BucketVer = 0
		bk.KeyHash = 0
		bk.KeySample = nil
		rawKeyHash = 0
		configuredBuckets = 0
	}
	return bk.PointerKey(), rawKeyHash, bk.KeySample, configuredBuckets
}

// pointerKeyForItem computes the key-queue PointerKey and KeySample for item,
// applying WithBucketCountFunc (for tenant-tier bucket folding) and
// WithBucketFunc (for custom overrides) when configured.
func (s *Shard) pointerKeyForItem(ctx context.Context, item queue.QueueItem) (stqueue.PointerKey, []byte) {
	ptr, _, keySample, _ := s.bucketInfoForItem(ctx, item)
	return ptr, keySample
}

func (s *Shard) groupScopeForItem(ctx context.Context, item queue.QueueItem) [16]byte {
	if s.opts.bucketFn != nil {
		ptr, _ := s.pointerKeyForItem(ctx, item)
		return ptr.Scope.L4
	}
	return ScopePathForItem(item).L4
}

// groupScopeForScope derives a safe L4 routing hint from a queue.Scope (and
// optional partitionID / system queue name). When a custom bucketFn is
// configured, items under the same Scope may be routed to custom L4 scopes, so
// it returns zero to ensure safe scatter-gather / fan-out. For system scopes,
// it never falls back to scope.FunctionID.
func (s *Shard) groupScopeForScope(scope queue.Scope, partitionID string) [16]byte {
	if s.opts.bucketFn != nil {
		return [16]byte{}
	}
	if scope.IsSystem {
		if partitionID != "" {
			return SystemScopeID(partitionID)
		}
		return [16]byte{}
	}
	if scope.FunctionID != uuid.Nil {
		return [16]byte(scope.FunctionID)
	}
	if partitionID != "" {
		if fnID, err := uuid.Parse(partitionID); err == nil && fnID != uuid.Nil {
			return [16]byte(fnID)
		}
		return SystemScopeID(partitionID)
	}
	return [16]byte{}
}

// CancelItem cancels a single queued or in-progress item by its stored job ID
// across Hot, L0, Cold, and InProg tiers.
func (s *Shard) CancelItem(ctx context.Context, itemID string) error {
	err := s.client.MutateItemByID(ctx, stqueue.MutateItemByIDReq{
		ItemIDHash: ItemIDHash(itemID),
		Delete:     true,
	})
	if err != nil && !errors.Is(err, stqueue.ErrNotFound) {
		return err
	}
	return nil
}

// CancelGroup cancels all live items belonging to runID and installs a lazy
// tombstone for cold skipping. When bucketFn is nil and non-system FunctionID
// scope(s) are provided, it populates GroupScope + ExtraGroupScopes (covering
// the function scope and all run-scoped system queues) so cluster mode routes
// in O(1) across deduplicated shards instead of fanning out to every shard.
// Scopeless calls, system-only scopes, and custom bucketFn shards fall back to
// zero-scope full-cluster fan-out.
func (s *Shard) CancelGroup(ctx context.Context, runID ulid.ULID, scopes ...queue.Scope) error {
	return s.client.CancelGroup(ctx, s.cancelGroupReq(runID, scopes))
}

func buildStaticRunSystemScopes(qopts *queue.QueueOptions) [][16]byte {
	mapping := qopts.KindToQueueMapping()
	scopes := make([][16]byte, 0, len(staticRunSystemQueueScopes)+len(mapping))
	appendUnique := func(sc [16]byte) {
		if sc == ([16]byte{}) {
			return
		}
		for _, existing := range scopes {
			if existing == sc {
				return
			}
		}
		scopes = append(scopes, sc)
	}
	for _, sc := range staticRunSystemQueueScopes {
		appendUnique(sc)
	}
	if len(mapping) > 0 {
		names := make([]string, 0, len(mapping))
		for _, qName := range mapping {
			if qName != "" {
				names = append(names, qName)
			}
		}
		sort.Strings(names)
		for _, qName := range names {
			appendUnique(SystemScopeID(qName))
		}
	}
	return scopes
}

func (s *Shard) recordRunSystemQueueName(qname string, i queue.QueueItem, groupID [16]byte) {
	if s.opts.bucketFn != nil || qname == "" || groupID == ([16]byte{}) || s.dynRunSysOverflow.Load() {
		return
	}
	if qname == jobPromoteQueueName || qname == queue.KindPause {
		return
	}
	fnID := i.FunctionID
	if fnID == uuid.Nil {
		fnID = i.Data.Identifier.WorkflowID
	}
	if fnID != uuid.Nil && qname == jobPromoteQueuePrefix+fnID.String() {
		return
	}
	scopeL4 := SystemScopeID(qname)
	for _, staticScope := range s.staticRunSysScopes {
		if staticScope == scopeL4 {
			return
		}
	}
	s.dynRunSysMu.Lock()
	defer s.dynRunSysMu.Unlock()
	if s.dynRunSysOverflow.Load() {
		return
	}
	for _, existing := range s.dynRunSysScopes {
		if existing == scopeL4 {
			return
		}
	}
	if len(s.dynRunSysScopes) >= maxDynamicRunSysScopes {
		s.dynRunSysOverflow.Store(true)
		return
	}
	s.dynRunSysScopes = append(s.dynRunSysScopes, scopeL4)
	s.hasDynRunSysScopes.Store(true)
}

func (s *Shard) cancelGroupReq(runID ulid.ULID, scopes []queue.Scope) stqueue.CancelGroupReq {
	req := stqueue.CancelGroupReq{GroupID: runID}
	if s.opts.bucketFn != nil || len(scopes) == 0 || s.dynRunSysOverflow.Load() {
		return req
	}

	for _, sc := range scopes {
		if sc.IsSystem || sc.FunctionID == uuid.Nil {
			return req
		}
	}

	primary := [16]byte(scopes[0].FunctionID)
	extra := make([][16]byte, 0, len(scopes)*2+len(s.staticRunSysScopes))
	appendUnique := func(sc [16]byte) {
		if sc == ([16]byte{}) || sc == primary {
			return
		}
		for _, existing := range extra {
			if existing == sc {
				return
			}
		}
		extra = append(extra, sc)
	}

	for _, sc := range scopes {
		appendUnique([16]byte(sc.FunctionID))
		appendUnique(SystemScopeID(jobPromoteQueuePrefix + sc.FunctionID.String()))
	}
	for _, sc := range s.staticRunSysScopes {
		appendUnique(sc)
	}

	if s.hasDynRunSysScopes.Load() {
		s.dynRunSysMu.RLock()
		overflow := s.dynRunSysOverflow.Load()
		if !overflow {
			for _, sc := range s.dynRunSysScopes {
				appendUnique(sc)
			}
		}
		s.dynRunSysMu.RUnlock()
		if overflow {
			return stqueue.CancelGroupReq{GroupID: runID}
		}
	}

	req.GroupScope = primary
	if len(extra) > 0 {
		req.ExtraGroupScopes = extra
	}
	return req
}

// BulkCancel cancels all items under fnID whose RunID ULID timestamp falls in
// [startAt, endAt] inclusive.
func (s *Shard) BulkCancel(ctx context.Context, fnID uuid.UUID, startAt, endAt time.Time) error {
	startMS := startAt.UnixMilli()
	endMS := endAt.UnixMilli()
	if endMS < startMS {
		return stqueue.ErrInvalidArg
	}
	if s.opts.bucketFn == nil {
		return s.client.BulkCancel(ctx, stqueue.BulkCancelReq{
			GroupScope: fnID,
			StartMS:    startMS,
			EndMS:      endMS,
		})
	}

	// Custom bucketFn can remap Scope.L4 arbitrarily (including sharing one L4
	// across multiple functions). Fan out across all queue shards via level-0
	// ListPointers and filter items strictly by FunctionID and RunID timestamp
	// so remapped pointers are never missed and sibling functions sharing a
	// custom L4 are never falsely canceled.
	var zero [16]byte
	summaries, err := s.client.ListPointers(ctx, stqueue.ScopePath{}, 0)
	if err != nil {
		return err
	}
	canceledGroups := make(map[[16]byte]struct{})
	for _, sum := range summaries {
		if sum.HotCount+sum.L0Count+sum.ColdCount == 0 {
			continue
		}
		var iterErr error
		if err := s.forEachPointerStoredItem(ctx, sum.Pointer, 0, 0, func(si stqueue.StoredItem) bool {
			qi, derr := DecodeStoredItem(si)
			if derr != nil {
				iterErr = derr
				return false
			}
			if qi.FunctionID != fnID {
				return true
			}
			gid := si.GroupID
			if gid == zero {
				gid = [16]byte(qi.Data.Identifier.RunID)
			}
			ts := int64(ulid.ULID(gid).Time())
			if ts < startMS || ts > endMS {
				return true
			}
			if gid != zero {
				if _, already := canceledGroups[gid]; already {
					return true
				}
				if cerr := s.client.CancelGroup(ctx, stqueue.CancelGroupReq{GroupID: gid}); cerr != nil {
					iterErr = cerr
					return false
				}
				canceledGroups[gid] = struct{}{}
			} else {
				if merr := s.client.MutateItemByID(ctx, stqueue.MutateItemByIDReq{
					ItemIDHash: si.ItemIDHash,
					GroupScope: sum.Pointer.Scope.L4,
					Delete:     true,
				}); merr != nil && !errors.Is(merr, stqueue.ErrNotFound) {
					iterErr = merr
					return false
				}
			}
			return true
		}); err != nil {
			return err
		}
		if iterErr != nil {
			return iterErr
		}
	}
	return nil
}

// PromoteDue immediately promotes due timer-wheel items on embedded shards.
func (s *Shard) PromoteDue(ctx context.Context) (int, error) {
	if s.local == nil {
		return 0, nil
	}
	return s.local.PromoteDue(ctx)
}

// UnparkExpired immediately unparks expired pointers on embedded shards.
func (s *Shard) UnparkExpired(ctx context.Context) (int, error) {
	if s.local == nil {
		return 0, nil
	}
	return s.local.UnparkExpired(ctx)
}

// FlushAndCheckpoint flushes WAL commits and writes a 0x13 checkpoint on
// durable embedded shards.
func (s *Shard) FlushAndCheckpoint(ctx context.Context) (uint64, error) {
	if s.local == nil {
		return 0, nil
	}
	return s.local.FlushAndCheckpoint(ctx)
}

// Inspect returns a snapshot of QueueStats, TelemetrySnapshot,
// ClientDeathStats, and optional GroupSketches for debugging and debugapi.
func (s *Shard) Inspect(ctx context.Context, opts InspectOptions) (InspectSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	topOpts := stqueue.TopKOptions{TopN: opts.TopN, IncludeLatency: opts.IncludeLatency}
	if opts.FilterAccount != nil {
		a := [16]byte(*opts.FilterAccount)
		topOpts.FilterAccount = &a
	}
	stats, err := s.client.Stats(ctx)
	if err != nil {
		return InspectSnapshot{}, err
	}
	telemetry, err := s.client.TelemetrySnapshot(ctx, s.clock.NowMS(), topOpts)
	if err != nil {
		return InspectSnapshot{}, err
	}
	clientDeaths, err := s.client.ClientDeathStats(ctx)
	if err != nil {
		return InspectSnapshot{}, err
	}
	snap := InspectSnapshot{
		Stats:        stats,
		Telemetry:    telemetry,
		ClientDeaths: clientDeaths,
	}
	if opts.GroupScope != nil {
		gs, ok, err := s.client.GroupSketches(ctx, *opts.GroupScope)
		if err != nil {
			return InspectSnapshot{}, err
		}
		if ok {
			snap.GroupSketch = &gs
		}
	}
	return snap, nil
}

// -----------------------------------------------------------------------------
// Core ShardOperations
// -----------------------------------------------------------------------------

func (s *Shard) EnqueueItem(ctx context.Context, i queue.QueueItem, at time.Time, opts queue.EnqueueOpts) (queue.QueueItem, error) {
	singleton := i.Data.Singleton
	if opts.SingletonMigrationKey != "" {
		if !opts.PassthroughJobId || opts.NormalizeFromBacklogID != "" {
			return i, fmt.Errorf("singleton migration requires a preserved job ID and no normalization")
		}
		singleton = &queue.Singleton{Key: opts.SingletonMigrationKey}
	}

	now := s.clock.Now()
	if len(i.ID) == 0 {
		i.SetID(ctx, ulid.MustNew(ulid.Timestamp(now), crand.Reader).String())
	} else if !opts.PassthroughJobId {
		i.SetID(ctx, i.ID)
	}

	scheduleAtMS := i.AtMS
	if !at.IsZero() {
		scheduleAtMS = at.UnixMilli()
	}
	if i.WallTimeMS == 0 {
		if !at.IsZero() {
			i.WallTimeMS = at.UnixMilli()
		} else {
			i.WallTimeMS = now.UnixMilli()
		}
	}
	if !at.IsZero() && at.Before(now) {
		i.WallTimeMS = now.UnixMilli()
	}
	i.AtMS = scheduleAtMS
	if i.EnqueuedAt == 0 {
		i.EnqueuedAt = now.UnixMilli()
	}
	idCopy := i.ID
	i.Data.JobID = &idCopy
	if i.GenerationID == 0 {
		i.GenerationID = 1
	}
	if opts.IdempotencyPeriod != nil {
		i.IdempotencyPeriod = opts.IdempotencyPeriod
	}

	payload, err := EncodeQueueItem(i)
	if err != nil {
		return i, err
	}

	ptr, rawKeyHash, keySample, _ := s.bucketInfoForItem(ctx, i)
	var prioHint uint16
	if s.opts.priorityWeightFn != nil {
		prioHint = s.opts.priorityWeightFn(ctx, i)
	}
	fifo := false
	if s.opts.fifoFn != nil {
		fifo = s.opts.fifoFn(i)
	}
	var attempt uint32
	if i.Data.Attempt > 0 {
		attempt = uint32(i.Data.Attempt)
	}

	qname := queueNameForItem(i)
	groupID := GroupIDForItem(i)
	s.recordRunSystemQueueName(qname, i, groupID)

	enqReq := stqueue.EnqueueReq{
		Pointer:         ptr,
		ItemID:          []byte(i.ID),
		GroupID:         groupID,
		AtMS:            scheduleAtMS,
		Attempt:         attempt,
		Sequential:      fifo,
		ConstraintKeys:  EncodeConstraintKeys(i),
		Payload:         payload,
		RawKeyHash:      rawKeyHash,
		KeySample:       keySample,
		TrackSingleton:  qname == "",
		FinalizeOnEmpty: opts.FinalizeOnEmpty,
	}
	if singleton != nil && singleton.Key != "" {
		enqReq.HasSingletonKey = true
		enqReq.SingletonKeyHash = stqueue.HashSingletonKey(singleton.Key)
	}
	if prioHint > 0 {
		enqReq.PriorityHint = prioHint
		enqReq.PriorityScopeLevel = stqueue.ScopeLevelL4
	}

	resp, err := s.client.Enqueue(ctx, enqReq)
	if err != nil {
		if errors.Is(err, stqueue.ErrSingletonExists) {
			return i, queue.ErrQueueItemSingletonExists
		}
		if errors.Is(err, stqueue.ErrDuplicateItem) {
			var zero [16]byte
			if resp.ExistingGroupID != zero {
				runID := ulid.ULID(resp.ExistingGroupID)
				return i, queue.QueueItemExists(i.ID, &runID)
			}
			return i, queue.QueueItemExists(i.ID, nil)
		}
		if errors.Is(err, stqueue.ErrIdempotentDuplicate) {
			return i, queue.QueueItemExists(i.ID, nil)
		}
		return i, err
	}

	return i, nil
}

func (s *Shard) SetEarliestPeekTime(_ context.Context, item queue.QueueItem, at time.Time) (time.Time, error) {
	if item.EarliestPeekTime > 0 {
		return time.UnixMilli(item.EarliestPeekTime), nil
	}
	return at, nil
}

func (s *Shard) Lease(ctx context.Context, item queue.QueueItem, leaseDuration time.Duration, now time.Time, _ ...queue.LeaseOptionFn) (*ulid.ULID, error) {
	if now.IsZero() {
		now = s.clock.Now()
	}
	if leaseDuration <= 0 {
		leaseDuration = s.opts.leaseTTL
	}

	targetHash := itemIDHashForItem(item)
	ptrHint, _ := s.pointerKeyForItem(ctx, item)
	getReq := stqueue.GetItemReq{
		ItemIDHash: targetHash,
		GroupScope: ptrHint.Scope.L4,
	}
	var zeroScope [16]byte
	if ptrHint.Scope.L4 != zeroScope {
		getReq.Pointer = &ptrHint
	}
	stored, err := s.client.GetItem(ctx, getReq)
	if err != nil {
		if errors.Is(err, stqueue.ErrNotFound) {
			return nil, queue.ErrQueueItemNotFound
		}
		return nil, err
	}
	if stored.InProgress {
		return nil, queue.ErrQueueItemAlreadyLeased
	}
	ptr := stored.Pointer

	// Claim batches on ptr until targetHash is matched, keeping bystanders
	// temporarily leased so subsequent iterations advance past them, then
	// always returning all bystanders without parking. Always include a
	// generous minimum lookahead margin so forward executor clock skew relative
	// to the primary clock never collapses lookaheadMS to 0 and spuriously
	// misses an item that is due (or slightly future) on the primary.
	const minLeaseLookaheadMS = int64(60_000)
	lookaheadMS := minLeaseLookaheadMS
	atMS := stored.AtMS
	if atMS == 0 {
		atMS = item.AtMS
	}
	nowMS := s.clock.NowMS()
	if atMS > nowMS {
		if delta := atMS - nowMS + minLeaseLookaheadMS; delta > lookaheadMS {
			lookaheadMS = delta
		}
	}

	var matched *stqueue.ClaimedItem
	var bystanders []stqueue.AckLeaseReq
	defer func() {
		if len(bystanders) > 0 {
			s.unclaimItemsBestEffort(context.WithoutCancel(ctx), ptr, bystanders, 0, 0)
		}
	}()

	provTTLMS := s.opts.provisionalLeaseTTL.Milliseconds()
	if provTTLMS <= 0 {
		provTTLMS = leaseDuration.Milliseconds()
	}

	const (
		leaseScanBatch       = 32
		leaseScanCap         = int(queue.AbsoluteQueuePeekMax)
		maxEmptyLeaseRetries = 8
	)
	emptyRetries := 0
	for scanned := 0; scanned < leaseScanCap && matched == nil; {
		resp, err := s.client.ClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:     ptr,
			MaxItems:    leaseScanBatch,
			LookaheadMS: lookaheadMS,
			LeaseTTLMS:  provTTLMS,
			Provisional: true,
			OwnerID:     s.ownerID,
			ClientID:    s.opts.ClientID(),
		})
		if err != nil {
			return nil, err
		}
		if resp.Parked {
			break
		}
		if len(resp.Items) == 0 {
			// Only retry empty batches when the store explicitly signals
			// RetrySelection (head candidates dropped by cancel, cold-read
			// collision, or sequential-mode flip), avoiding false-positive
			// retries on FIFO-blocked pointers or bystander-exhausted scans.
			if !resp.RetrySelection || emptyRetries >= maxEmptyLeaseRetries {
				break
			}
			emptyRetries++
			timer := time.NewTimer(time.Duration(emptyRetries) * 2 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
			continue
		}
		emptyRetries = 0
		scanned += len(resp.Items)
		for idx := range resp.Items {
			ci := &resp.Items[idx]
			if ci.ItemIDHash == targetHash && matched == nil {
				cp := *ci
				matched = &cp
			} else {
				bystanders = append(bystanders, stqueue.AckLeaseReq{
					ItemIDHash:   ci.ItemIDHash,
					LeaseToken:   ci.LeaseToken,
					LogicalToken: ci.LogicalToken,
					ClientID:     s.opts.ClientID(),
				})
			}
		}
	}

	if matched == nil {
		return nil, queue.ErrQueueItemNotFound
	}

	confirmedExpiryMS, err := s.client.ConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash:   matched.ItemIDHash,
		LeaseToken:   matched.LeaseToken,
		LogicalToken: matched.LogicalToken,
		LeaseTTLMS:   leaseDuration.Milliseconds(),
		ClientID:     s.opts.ClientID(),
	})
	if err != nil {
		if errors.Is(err, stqueue.ErrInvalidLease) {
			return nil, queue.ErrQueueItemAlreadyLeased
		}
		if errors.Is(err, stqueue.ErrNotFound) || errors.Is(err, stqueue.ErrCanceled) {
			return nil, queue.ErrQueueItemNotFound
		}
		// Ambiguous / transport error: ConfirmLease may have committed with the
		// long leaseDuration. Best-effort unclaim matched without parking so the
		// confirmed lease is not left orphaned.
		unclaimCtx, cancelUnclaim := freshCheckCtx(ctx)
		s.unclaimItemsBestEffort(unclaimCtx, ptr, []stqueue.AckLeaseReq{{
			ItemIDHash:   matched.ItemIDHash,
			LeaseToken:   matched.LeaseToken,
			LogicalToken: matched.LogicalToken,
			ClientID:     s.opts.ClientID(),
		}}, 0, 0)
		cancelUnclaim()
		return nil, err
	}

	leaseID := encodeLease(confirmedExpiryMS, ptr.Slot(), matched.LeaseToken, matched.LogicalToken)
	return &leaseID, nil
}

func isMutationOutcomeUnknown(err error) bool {
	return errors.Is(err, stqueue.ErrMutationOutcomeUnknown) || errors.Is(err, engine.ErrMutationOutcomeUnknown)
}

// unclaimItemsBestEffort returns leased items to ptr (and optionally parks ptr).
// Because batch UnclaimAndPark is atomic and fails with ErrInvalidLease if any
// single item was concurrently canceled or scavenged, this falls back to
// per-item UnclaimAndPark (ignoring individual ErrInvalidLease) followed by
// ParkBucket so healthy sibling leases never leak. On ErrMutationOutcomeUnknown
// it stops immediately and lets the 2s provisional lease TTL clean up.
func (s *Shard) unclaimItemsBestEffort(ctx context.Context, ptr stqueue.PointerKey, items []stqueue.AckLeaseReq, parkWakeAtMS, parkTTLMS int64) {
	if len(items) == 0 {
		if parkWakeAtMS > 0 || parkTTLMS > 0 {
			_ = s.client.ParkBucket(ctx, stqueue.ParkBucketReq{
				Pointer:  ptr,
				WakeAtMS: parkWakeAtMS,
				TTLMS:    parkTTLMS,
			})
		}
		return
	}
	err := s.client.UnclaimAndPark(ctx, stqueue.UnclaimAndParkReq{
		Pointer:      ptr,
		Items:        items,
		ParkWakeAtMS: parkWakeAtMS,
		ParkTTLMS:    parkTTLMS,
		ClientID:     s.opts.clientID,
	})
	if isMutationOutcomeUnknown(err) {
		return
	}
	if !errors.Is(err, stqueue.ErrInvalidLease) {
		return
	}
	for _, item := range items {
		itemErr := s.client.UnclaimAndPark(ctx, stqueue.UnclaimAndParkReq{
			Pointer:  ptr,
			Items:    []stqueue.AckLeaseReq{item},
			ClientID: s.opts.clientID,
		})
		if isMutationOutcomeUnknown(itemErr) {
			return
		}
	}
	if parkWakeAtMS > 0 || parkTTLMS > 0 {
		_ = s.client.ParkBucket(ctx, stqueue.ParkBucketReq{
			Pointer:  ptr,
			WakeAtMS: parkWakeAtMS,
			TTLMS:    parkTTLMS,
		})
	}
}

func (o options) ClientID() string {
	return o.clientID
}

func (s *Shard) ExtendLease(ctx context.Context, i queue.QueueItem, leaseID ulid.ULID, duration time.Duration, _ ...queue.ExtendLeaseOptionFn) (*ulid.ULID, error) {
	leaseToken, logicalToken := decodeLease(leaseID)
	if leaseToken == 0 {
		return nil, queue.ErrQueueItemLeaseMismatch
	}
	itemHash := itemIDHashForItem(i)

	newExpiryMS, err := s.client.ExtendLease(ctx, stqueue.ExtendLeaseReq{
		ItemIDHash:    itemHash,
		LeaseToken:    leaseToken,
		LogicalToken:  logicalToken,
		NewLeaseTTLMS: duration.Milliseconds(),
		ClientID:      s.opts.clientID,
	})
	if err != nil {
		if errors.Is(err, stqueue.ErrInvalidLease) {
			return nil, queue.ErrQueueItemLeaseMismatch
		}
		if errors.Is(err, stqueue.ErrCanceled) || errors.Is(err, stqueue.ErrNotFound) {
			return nil, queue.ErrQueueItemNotFound
		}
		return nil, err
	}

	nextLease := leaseID
	if err := nextLease.SetTime(uint64(max(newExpiryMS, 0))); err != nil {
		return nil, err
	}
	return &nextLease, nil
}

func (s *Shard) Requeue(ctx context.Context, i queue.QueueItem, at time.Time, opts ...queue.RequeueOptionFn) error {
	var o queue.RequeueOptions
	for _, fn := range opts {
		if fn != nil {
			fn(&o)
		}
	}
	if o.ExpiredCapacityLeasePartition != nil {
		return queue.ErrConditionalRequeueUnsupported
	}

	origLease := i.LeaseID
	i.AtMS = at.UnixMilli()
	i.WallTimeMS = at.UnixMilli()
	i.GenerationID++
	i.LeaseID = nil
	idCopy := i.ID
	i.Data.JobID = &idCopy

	itemHash := itemIDHashForItem(i)
	if origLease != nil {
		leaseToken, logicalToken := decodeLease(*origLease)
		if leaseToken == 0 {
			if o.MatchItemLease {
				return queue.ErrQueueItemLeaseMismatch
			}
			return queue.ErrQueueItemNotFound
		}
		var (
			payload        []byte
			replacePayload bool
		)
		// Queue-generated KindFinalize jobs stay payload-free in the arena;
		// requeue only updates schedule time and attempt count.
		if i.Data.Kind != queue.KindFinalize {
			var err error
			payload, err = EncodeQueueItem(i)
			if err != nil {
				return err
			}
			replacePayload = true
		}
		var att uint32
		if i.Data.Attempt > 0 {
			att = uint32(i.Data.Attempt)
		}
		// Keep NewPointer nil on leased requeue so legacy buckets drain cleanly
		// and preserve sequential mode and per-bucket telemetry.
		err := s.client.Requeue(ctx, stqueue.RequeueReq{
			ItemIDHash:     itemHash,
			LeaseToken:     leaseToken,
			LogicalToken:   logicalToken,
			NewAtMS:        at.UnixMilli(),
			NewPointer:     nil,
			Attempt:        &att,
			Payload:        payload,
			ReplacePayload: replacePayload,
			ClientID:       s.opts.clientID,
		})
		if err != nil {
			if errors.Is(err, stqueue.ErrInvalidLease) {
				if o.MatchItemLease {
					return queue.ErrQueueItemLeaseMismatch
				}
				return queue.ErrQueueItemNotFound
			}
			return err
		}
		return nil
	}

	// Unleased requeue via pure metadata MutateItemByID across Hot, L0, and Cold.
	// UnleasedOnly ensures an actively leased item is never revoked out from under
	// its lease owner.
	if err := s.client.MutateItemByID(ctx, stqueue.MutateItemByIDReq{
		ItemIDHash:   itemHash,
		GroupScope:   s.groupScopeForItem(ctx, i),
		HasAtMS:      true,
		NewAtMS:      at.UnixMilli(),
		UnleasedOnly: true,
	}); err != nil {
		if errors.Is(err, stqueue.ErrItemLeased) {
			if o.MatchItemLease {
				return queue.ErrQueueItemLeaseMismatch
			}
			return queue.ErrQueueItemAlreadyLeased
		}
		if errors.Is(err, stqueue.ErrNotFound) {
			return queue.ErrQueueItemNotFound
		}
		return err
	}
	return nil
}

func (s *Shard) RequeueByJobID(ctx context.Context, jobID string, at time.Time) error {
	now := s.clock.Now()
	if at.Before(now) {
		at = now
	}

	err := stqueue.ErrNotFound
	if fKey, ok := parseFinalizeJobIDHash(jobID); ok {
		err = s.client.MutateItemByID(ctx, stqueue.MutateItemByIDReq{
			ItemIDHash:   fKey,
			HasAtMS:      true,
			NewAtMS:      at.UnixMilli(),
			UnleasedOnly: true,
		})
	}
	if errors.Is(err, stqueue.ErrNotFound) {
		hashed := queue.HashID(ctx, jobID)
		err = s.client.MutateItemByID(ctx, stqueue.MutateItemByIDReq{
			ItemIDHash:   ItemIDHash(hashed),
			HasAtMS:      true,
			NewAtMS:      at.UnixMilli(),
			UnleasedOnly: true,
		})
		if errors.Is(err, stqueue.ErrNotFound) && jobID != hashed {
			// also accept an already-hashed / passthrough stored job ID.
			err = s.client.MutateItemByID(ctx, stqueue.MutateItemByIDReq{
				ItemIDHash:   ItemIDHash(jobID),
				HasAtMS:      true,
				NewAtMS:      at.UnixMilli(),
				UnleasedOnly: true,
			})
		}
	}
	if err != nil {
		if errors.Is(err, stqueue.ErrItemLeased) {
			return queue.ErrQueueItemAlreadyLeased
		}
		if errors.Is(err, stqueue.ErrNotFound) {
			return queue.ErrQueueItemNotFound
		}
		return err
	}
	return nil
}

func (s *Shard) ResetAttemptsByJobID(ctx context.Context, scope queue.Scope, jobID string) error {
	groupScope := s.groupScopeForScope(scope, "")
	err := stqueue.ErrNotFound
	if fKey, ok := parseFinalizeJobIDHash(jobID); ok {
		err = s.client.MutateItemByID(ctx, stqueue.MutateItemByIDReq{
			ItemIDHash:   fKey,
			GroupScope:   groupScope,
			ResetAttempt: true,
		})
	}
	if errors.Is(err, stqueue.ErrNotFound) {
		err = s.client.MutateItemByID(ctx, stqueue.MutateItemByIDReq{
			ItemIDHash:   ItemIDHash(jobID),
			GroupScope:   groupScope,
			ResetAttempt: true,
		})
		if errors.Is(err, stqueue.ErrNotFound) {
			if hashed := queue.HashID(ctx, jobID); hashed != jobID {
				err = s.client.MutateItemByID(ctx, stqueue.MutateItemByIDReq{
					ItemIDHash:   ItemIDHash(hashed),
					GroupScope:   groupScope,
					ResetAttempt: true,
				})
			}
		}
	}
	if err != nil {
		if errors.Is(err, stqueue.ErrNotFound) {
			return queue.ErrQueueItemNotFound
		}
		return err
	}
	return nil
}

func (s *Shard) Dequeue(ctx context.Context, i queue.QueueItem, opts ...queue.DequeueOptionFn) error {
	var o queue.DequeueOptions
	for _, fn := range opts {
		if fn != nil {
			fn(&o)
		}
	}

	var (
		leaseToken   uint64
		logicalToken stqueue.LogicalLeaseToken
	)
	if i.LeaseID != nil {
		// Never short-circuit on executor-clock IsLeased(s.clock.Now()): let
		// AckLease validate (itemHash, leaseToken) authoritatively on the primary.
		leaseToken, logicalToken = decodeLease(*i.LeaseID)
		if leaseToken == 0 {
			// A caller that supplied a LeaseID is acknowledging a specific lease
			// incarnation; never fall through to an unleased delete by ID.
			return queue.ErrQueueItemLeaseMismatch
		}
	} else if o.MatchItemLease {
		return queue.ErrQueueItemLeaseMismatch
	}

	seenTTLMS := s.idempotencyTTLMSForItem(ctx, i)
	itemHash := itemIDHashForItem(i)

	if leaseToken != 0 {
		ackReq := stqueue.AckLeaseReq{
			ItemIDHash:       itemHash,
			LeaseToken:       leaseToken,
			LogicalToken:     logicalToken,
			ClientID:         s.opts.clientID,
			IdempotencyTTLMS: seenTTLMS,
		}
		var err error
		if s.ackBatcher != nil {
			err = s.ackBatcher.Ack(ctx, ackReq)
		} else {
			err = s.client.AckLease(ctx, ackReq)
		}
		if errors.Is(err, stqueue.ErrInvalidLease) {
			if o.MatchItemLease {
				return queue.ErrQueueItemLeaseMismatch
			}
			// Never fall back to unleased MutateItemByID(Delete: true): a late
			// ack with a stale LeaseID must never delete a newer job re-enqueued
			// with the same ID (e.g., cron/loop iterations) or a scavenged/re-leased
			// item. Do a read-only existence check solely to distinguish an already-
			// dequeued item (ErrQueueItemNotFound, safe on retries / process.go) from
			// a live item owned by another lease or newer generation (ErrQueueItemLeaseMismatch).
			_, gerr := s.client.GetItem(ctx, stqueue.GetItemReq{
				ItemIDHash: itemHash,
				GroupScope: s.groupScopeForItem(ctx, i),
			})
			if errors.Is(gerr, stqueue.ErrNotFound) {
				return queue.ErrQueueItemNotFound
			}
			if gerr != nil {
				return gerr
			}
			return queue.ErrQueueItemLeaseMismatch
		} else if err != nil {
			return err
		}
	} else {
		merr := s.client.MutateItemByID(ctx, stqueue.MutateItemByIDReq{
			ItemIDHash:       itemHash,
			GroupScope:       s.groupScopeForItem(ctx, i),
			Delete:           true,
			IdempotencyTTLMS: seenTTLMS,
		})
		if merr != nil && !errors.Is(merr, stqueue.ErrNotFound) {
			return merr
		}
	}

	return nil
}

func (s *Shard) DequeueByJobID(ctx context.Context, jobID string) error {
	item, err := s.LoadQueueItem(ctx, jobID)
	if errors.Is(err, queue.ErrQueueItemNotFound) {
		if hashed := queue.HashID(ctx, jobID); hashed != jobID {
			item, err = s.LoadQueueItem(ctx, hashed)
		}
	}
	if err != nil {
		if errors.Is(err, queue.ErrQueueItemNotFound) {
			return nil
		}
		return err
	}
	// DequeueByJobID is an administrative/unconditional delete by job ID, not a
	// worker lease acknowledgment; clear LeaseID so it deletes via MutateItemByID
	// even if a concurrent lease expires between LoadQueueItem and Dequeue.
	item.LeaseID = nil
	if err := s.Dequeue(ctx, *item); err != nil && !errors.Is(err, queue.ErrQueueItemNotFound) {
		return err
	}
	return nil
}

func (s *Shard) RemoveQueueItem(ctx context.Context, scope queue.Scope, partitionID string, itemID string) error {
	groupScope := s.groupScopeForScope(scope, partitionID)
	err := s.client.MutateItemByID(ctx, stqueue.MutateItemByIDReq{
		ItemIDHash: ItemIDHash(itemID),
		GroupScope: groupScope,
		Delete:     true,
	})
	if err != nil && !errors.Is(err, stqueue.ErrNotFound) {
		return err
	}
	return nil
}

func (s *Shard) Scavenge(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = queue.ScavengePeekSize
	}
	resp, err := s.client.Scavenge(ctx, stqueue.ScavengeReq{MaxItems: limit})
	if err != nil {
		return 0, err
	}
	return resp.Requeued, nil
}

func (s *Shard) UnpauseFunction(ctx context.Context, scope queue.Scope) error {
	if scope.FunctionID == uuid.Nil {
		return stqueue.ErrInvalidArg
	}
	if s.opts.bucketFn == nil {
		if err := s.client.UnpauseScope(ctx, stqueue.PauseScopeReq{
			Level:   stqueue.ScopeLevelL4,
			ScopeID: scope.FunctionID,
		}); err != nil {
			return err
		}
		return s.client.WakeGroup(ctx, stqueue.WakeGroupReq{
			GroupScope: scope.FunctionID,
		})
	}
	l4s, err := s.functionL4Scopes(ctx, scope)
	if err != nil {
		return err
	}
	for _, l4 := range l4s {
		if err := s.client.UnpauseScope(ctx, stqueue.PauseScopeReq{
			Level:   stqueue.ScopeLevelL4,
			ScopeID: l4,
		}); err != nil {
			return err
		}
		if err := s.client.WakeGroup(ctx, stqueue.WakeGroupReq{
			GroupScope: l4,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Shard) PartitionLease(_ context.Context, _ *queue.QueuePartition, duration time.Duration, _ ...queue.PartitionLeaseOpt) (*ulid.ULID, error) {
	id, err := ulid.New(ulid.Timestamp(s.clock.Now().Add(duration)), crand.Reader)
	if err != nil {
		return nil, err
	}
	return &id, nil
}

func (s *Shard) PartitionRequeue(ctx context.Context, p *queue.QueuePartition, at time.Time, forceAt bool) error {
	if !forceAt || p == nil {
		return nil
	}
	nowMS := s.clock.NowMS()
	if at.UnixMilli() <= nowMS {
		return nil
	}
	var scope queue.Scope
	scope.AccountID = p.AccountID
	if p.EnvID != nil {
		scope.EnvID = *p.EnvID
	}
	if p.FunctionID != nil {
		scope.FunctionID = *p.FunctionID
	}
	if p.QueueName != nil && *p.QueueName != "" {
		scope.IsSystem = true
	}
	// Park known + ready pointers for this partition.
	ptrs, err := s.pointersForPartition(ctx, scope, p.Queue())
	if err != nil {
		return err
	}
	for _, ptr := range ptrs {
		if stqueue.IsFinalizePointer(ptr) {
			continue
		}
		if err := s.client.ParkBucket(ctx, stqueue.ParkBucketReq{
			Pointer:  ptr,
			WakeAtMS: at.UnixMilli(),
		}); err != nil {
			return err
		}
	}
	return nil
}

func scopeForPartitionID(scope queue.Scope, partitionID string) (stqueue.ScopePath, uint8) {
	if scope.IsSystem {
		sp := ScopePathForScope(scope, partitionID)
		return sp, stqueue.ScopeLevelL4
	}
	if partitionID != "" {
		if fnID, err := uuid.Parse(partitionID); err == nil && fnID != uuid.Nil {
			sp := ScopePathForScope(scope, "")
			sp.L4 = fnID
			return sp, stqueue.ScopeLevelL4
		}
		sp := ScopePathForScope(scope, partitionID)
		sp.L4 = SystemScopeID(partitionID)
		return sp, stqueue.ScopeLevelL4
	}
	if scope.FunctionID != uuid.Nil {
		return ScopePathForScope(scope, ""), stqueue.ScopeLevelL4
	}
	if scope.EnvID != uuid.Nil {
		return ScopePathForScope(scope, ""), stqueue.ScopeLevelL2
	}
	if scope.AccountID != uuid.Nil {
		return ScopePathForScope(scope, ""), stqueue.ScopeLevelL1
	}
	return stqueue.ScopePath{}, 0
}

func (s *Shard) pointersForPartition(ctx context.Context, scope queue.Scope, partitionID string) ([]stqueue.PointerKey, error) {
	sp, level := scopeForPartitionID(scope, partitionID)
	if level == 0 {
		return nil, nil
	}
	if s.opts.bucketFn == nil {
		summaries, err := s.client.ListPointers(ctx, sp, level)
		if err != nil {
			return nil, err
		}
		out := make([]stqueue.PointerKey, 0, len(summaries))
		for _, sum := range summaries {
			out = append(out, sum.Pointer)
		}
		return out, nil
	}

	// Custom bucketFn can remap Scope.L4 (and potentially ancestor scope fields).
	// Probe a synthetic item to determine the narrowest safe fan-out scope
	// (L2 / L1 / 0) instead of routing solely to ScopeLevelL4 = fnID.
	probe, _ := s.pointerKeyForItem(ctx, syntheticItemForScope(scope, partitionID))
	var listSP stqueue.ScopePath
	var listLevel uint8
	if scope.EnvID != uuid.Nil && probe.Scope.L2 == [16]byte(scope.EnvID) {
		listSP = stqueue.ScopePath{L1: scope.AccountID, L2: scope.EnvID}
		listLevel = stqueue.ScopeLevelL2
	} else if scope.AccountID != uuid.Nil && probe.Scope.L1 == [16]byte(scope.AccountID) {
		listSP = stqueue.ScopePath{L1: scope.AccountID}
		listLevel = stqueue.ScopeLevelL1
	} else {
		listLevel = 0
	}

	summaries, err := s.client.ListPointers(ctx, listSP, listLevel)
	if err != nil {
		return nil, err
	}
	if scope.FunctionID == uuid.Nil && partitionID == "" {
		out := make([]stqueue.PointerKey, 0, len(summaries))
		for _, sum := range summaries {
			out = append(out, sum.Pointer)
		}
		return out, nil
	}

	var zero [16]byte
	out := make([]stqueue.PointerKey, 0, len(summaries))
	for _, sum := range summaries {
		if sp.L4 != zero && sum.Pointer.Scope.L4 == sp.L4 {
			out = append(out, sum.Pointer)
			continue
		}
		if sum.HotCount+sum.L0Count+sum.ColdCount == 0 {
			if probe.Scope.L4 != zero && sum.Pointer.Scope.L4 == probe.Scope.L4 {
				out = append(out, sum.Pointer)
			}
			continue
		}
		matched := false
		var decErr error
		if err := s.forEachPointerStoredItemWithBatch(ctx, sum.Pointer, 0, 0, 16, func(si stqueue.StoredItem) bool {
			qi, derr := DecodeStoredItem(si)
			if derr != nil {
				decErr = derr
				return false
			}
			if itemMatchesPartition(ctx, *qi, scope, partitionID) {
				matched = true
				return false
			}
			return true
		}); err != nil {
			return nil, err
		}
		if decErr != nil {
			return nil, decErr
		}
		if matched {
			out = append(out, sum.Pointer)
		}
	}
	return out, nil
}

func itemMatchesPartition(ctx context.Context, qi queue.QueueItem, scope queue.Scope, partitionID string) bool {
	if qi.QueueName == nil && qi.Data.QueueName != nil {
		qi.QueueName = qi.Data.QueueName
	}
	if partitionID != "" {
		part := queue.ItemPartition(ctx, qi)
		if part.Queue() != partitionID {
			return false
		}
		if !scope.IsSystem && scope.FunctionID != uuid.Nil && qi.FunctionID != scope.FunctionID {
			return false
		}
		return true
	}
	if scope.IsSystem {
		if queueNameForItem(qi) == "" {
			return false
		}
		if scope.FunctionID != uuid.Nil && qi.FunctionID != scope.FunctionID {
			return false
		}
		return true
	}
	if scope.FunctionID != uuid.Nil {
		return qi.FunctionID == scope.FunctionID && queueNameForItem(qi) == ""
	}
	if scope.EnvID != uuid.Nil {
		return qi.WorkspaceID == scope.EnvID || qi.Data.Identifier.WorkspaceID == scope.EnvID
	}
	if scope.AccountID != uuid.Nil {
		return qi.Data.Identifier.AccountID == scope.AccountID
	}
	return true
}

// -----------------------------------------------------------------------------
// Readers & InsightsOperations
// -----------------------------------------------------------------------------

// InspectTrackedRun implements queue.QueueRunInspector.  it returns the exact
// WAL-tracked finalization state for runID, routing to a single queue shard
// when scope yields a deterministic L4 and fanning out safely otherwise.
func (s *Shard) InspectTrackedRun(ctx context.Context, scope queue.Scope, runID ulid.ULID) (queue.RunFinalizationStatus, error) {
	scopeL4 := s.groupScopeForScope(scope, "")
	resp, err := s.client.InspectRun(ctx, scopeL4, [16]byte(runID))
	if err != nil {
		return queue.RunFinalizationStatus{}, err
	}
	return queue.RunFinalizationStatus{
		NormalJobs: resp.NormalJobs,
		Finalizing: resp.Finalizing,
		Tracked:    resp.Tracked,
	}, nil
}

func (s *Shard) LoadQueueItem(ctx context.Context, itemID string) (*queue.QueueItem, error) {
	var (
		stored stqueue.StoredItem
		err    error
	)
	if fKey, ok := parseFinalizeJobIDHash(itemID); ok {
		stored, err = s.client.GetItem(ctx, stqueue.GetItemReq{ItemIDHash: fKey})
		if errors.Is(err, stqueue.ErrNotFound) {
			stored, err = s.client.GetItem(ctx, stqueue.GetItemReq{ItemIDHash: ItemIDHash(itemID)})
		}
	} else {
		stored, err = s.client.GetItem(ctx, stqueue.GetItemReq{ItemIDHash: ItemIDHash(itemID)})
	}
	if err != nil {
		if errors.Is(err, stqueue.ErrNotFound) {
			return nil, queue.ErrQueueItemNotFound
		}
		return nil, err
	}
	return DecodeStoredItem(stored)
}

func (s *Shard) ItemExists(ctx context.Context, scope queue.Scope, jobID string) (bool, error) {
	// groupScopeForScope returns zero when scope.IsSystem is true (without a
	// queue name, e.g. cron checks) or when bucketFn != nil, avoiding a
	// guaranteed-wrong 1st hop before scatter-gather.
	groupScope := s.groupScopeForScope(scope, "")
	var err error
	if fKey, ok := parseFinalizeJobIDHash(jobID); ok {
		_, err = s.client.GetItem(ctx, stqueue.GetItemReq{
			ItemIDHash: fKey,
			GroupScope: groupScope,
		})
		if errors.Is(err, stqueue.ErrNotFound) {
			_, err = s.client.GetItem(ctx, stqueue.GetItemReq{
				ItemIDHash: ItemIDHash(jobID),
				GroupScope: groupScope,
			})
		}
	} else {
		_, err = s.client.GetItem(ctx, stqueue.GetItemReq{
			ItemIDHash: ItemIDHash(jobID),
			GroupScope: groupScope,
		})
	}
	if err != nil {
		if errors.Is(err, stqueue.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (s *Shard) OutstandingJobCount(ctx context.Context, _ queue.Scope, runID ulid.ULID) (int, error) {
	// Always fan out across all queue shards (GroupScope: zero) so system-queue
	// items (e.g. job-promote) belonging to runID on other shards are never missed.
	resp, err := s.client.ItemsByGroup(ctx, stqueue.ItemsByGroupReq{
		GroupID: runID,
	})
	if err != nil {
		return 0, err
	}
	return len(resp.Items), nil
}

func (s *Shard) ItemsByRunID(ctx context.Context, _ queue.Scope, runID ulid.ULID) ([]*queue.QueueItem, error) {
	// Always fan out across all queue shards (GroupScope: zero) so system-queue
	// items belonging to runID on other shards are included alongside regular items.
	resp, err := s.client.ItemsByGroup(ctx, stqueue.ItemsByGroupReq{
		GroupID: runID,
	})
	if err != nil {
		return nil, err
	}
	out := make([]*queue.QueueItem, 0, len(resp.Items))
	for _, summary := range resp.Items {
		ptr := summary.Pointer
		stored, err := s.client.GetItem(ctx, stqueue.GetItemReq{
			ItemIDHash: summary.ItemIDHash,
			Pointer:    &ptr,
			GroupScope: ptr.Scope.L4,
		})
		if err != nil {
			if errors.Is(err, stqueue.ErrNotFound) {
				continue
			}
			return nil, err
		}
		qi, err := DecodeStoredItem(stored)
		if err != nil {
			return nil, err
		}
		out = append(out, qi)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AtMS < out[j].AtMS })
	return out, nil
}

func (s *Shard) RunJobs(ctx context.Context, scope queue.Scope, runID ulid.ULID, limit, offset int64) ([]queue.JobResponse, error) {
	items, err := s.ItemsByRunID(ctx, scope, runID)
	if err != nil {
		return nil, err
	}
	if offset < 0 {
		offset = 0
	}
	if int(offset) >= len(items) {
		return nil, nil
	}
	end := len(items)
	if limit > 0 && int(offset+limit) < end {
		end = int(offset + limit)
	}
	slice := items[offset:end]
	out := make([]queue.JobResponse, 0, len(slice))
	for idx, it := range slice {
		out = append(out, queue.JobResponse{
			JobID:    it.ID,
			At:       time.UnixMilli(it.AtMS),
			Position: offset + int64(idx),
			Kind:     it.Data.Kind,
			Attempt:  it.Data.Attempt,
			Raw:      it,
		})
	}
	return out, nil
}

func (s *Shard) RunningCount(ctx context.Context, scope queue.Scope) (int64, error) {
	sp, level := scopeForPartitionID(scope, "")
	if level == 0 {
		st, err := s.client.Stats(ctx)
		if err != nil {
			return 0, err
		}
		return st.InProgCount, nil
	}
	st, err := s.client.ScopeStats(ctx, sp, level)
	if err != nil {
		return 0, err
	}
	return st.InProgCount, nil
}

func (s *Shard) StatusCount(ctx context.Context, scope queue.Scope, status string) (int64, error) {
	sp, level := scopeForPartitionID(scope, "")
	if status == "start" {
		summaries, err := s.client.ListPointers(ctx, sp, level)
		if err != nil {
			return 0, err
		}
		var n int64
		for _, sum := range summaries {
			if sum.HotCount+sum.L0Count+sum.ColdCount == 0 {
				continue
			}
			var decErr error
			if err := s.forEachPointerStoredItem(ctx, sum.Pointer, 0, 0, func(si stqueue.StoredItem) bool {
				qi, derr := DecodeStoredItem(si)
				if derr != nil {
					decErr = derr
					return false
				}
				if qi.Data.Kind == queue.KindStart {
					n++
				}
				return true
			}); err != nil {
				return 0, err
			}
			if decErr != nil {
				return 0, decErr
			}
		}
		return n, nil
	}

	if level == 0 {
		st, err := s.client.Stats(ctx)
		if err != nil {
			return 0, err
		}
		switch status {
		case "in-progress":
			return st.InProgCount, nil
		case "ready":
			return st.HotItemCount + st.ColdItemCount, nil
		case "future":
			return st.L0ItemCount, nil
		default:
			return st.BacklogSize + st.InProgCount, nil
		}
	}

	st, err := s.client.ScopeStats(ctx, sp, level)
	if err != nil {
		return 0, err
	}
	switch status {
	case "in-progress":
		return st.InProgCount, nil
	case "ready":
		return st.ReadyCount + st.ColdCount, nil
	case "future":
		return st.FutureCount, nil
	default:
		return st.ReadyCount + st.FutureCount + st.ColdCount + st.InProgCount, nil
	}
}

func (s *Shard) PartitionSize(ctx context.Context, scope queue.Scope, partitionID string, until time.Time) (int64, error) {
	if s.opts.bucketFn == nil {
		sp, level := scopeForPartitionID(scope, partitionID)
		if level == 0 {
			return 0, nil
		}
		st, err := s.client.ScopeStats(ctx, sp, level)
		if err != nil {
			return 0, err
		}
		if until.IsZero() {
			return st.ReadyCount + st.FutureCount + st.ColdCount, nil
		}
		if until.UnixMilli() >= s.clock.NowMS() && st.FutureCount == 0 && st.ColdCount == 0 {
			return st.ReadyCount, nil
		}
	}
	ptrs, err := s.pointersForPartition(ctx, scope, partitionID)
	if err != nil {
		return 0, err
	}
	var untilMS int64
	if !until.IsZero() {
		untilMS = until.UnixMilli()
	}
	var count int64
	for _, ptr := range ptrs {
		var decErr error
		if err := s.forEachPointerStoredItem(ctx, ptr, 0, untilMS, func(si stqueue.StoredItem) bool {
			if s.opts.bucketFn != nil {
				qi, derr := DecodeStoredItem(si)
				if derr != nil {
					decErr = derr
					return false
				}
				if !itemMatchesPartition(ctx, *qi, scope, partitionID) {
					return true
				}
			}
			count++
			return true
		}); err != nil {
			return 0, err
		}
		if decErr != nil {
			return 0, decErr
		}
	}
	return count, nil
}

func (s *Shard) PartitionByID(ctx context.Context, scope queue.Scope, partitionID string) (*queue.PartitionInspectionResult, error) {
	now := s.clock.Now()
	res := &queue.PartitionInspectionResult{
		QueuePartition: &queue.QueuePartition{
			ID:        partitionID,
			AccountID: scope.AccountID,
		},
	}
	if scope.FunctionID != uuid.Nil {
		fnID := scope.FunctionID
		res.QueuePartition.FunctionID = &fnID
	}
	if scope.EnvID != uuid.Nil {
		envID := scope.EnvID
		res.QueuePartition.EnvID = &envID
	}

	sp, level := scopeForPartitionID(scope, partitionID)
	if level == stqueue.ScopeLevelL4 {
		paused, err := s.client.IsScopePaused(ctx, stqueue.ScopeLevelL4, sp.L4)
		if err != nil {
			return nil, err
		}
		if paused {
			res.Paused = true
		}
		if !res.Paused && s.opts.bucketFn != nil {
			probe, _ := s.pointerKeyForItem(ctx, syntheticItemForScope(scope, partitionID))
			var zero [16]byte
			if probe.Scope.L4 != zero && probe.Scope.L4 != sp.L4 {
				paused, err := s.client.IsScopePaused(ctx, stqueue.ScopeLevelL4, probe.Scope.L4)
				if err != nil {
					return nil, err
				}
				if paused {
					res.Paused = true
				}
			}
		}
	}
	if !res.Paused && scope.EnvID != uuid.Nil {
		paused, err := s.client.IsScopePaused(ctx, stqueue.ScopeLevelL2, scope.EnvID)
		if err != nil {
			return nil, err
		}
		if paused {
			res.Paused = true
		}
	}
	if !res.Paused && scope.AccountID != uuid.Nil {
		paused, err := s.client.IsScopePaused(ctx, stqueue.ScopeLevelL1, scope.AccountID)
		if err != nil {
			return nil, err
		}
		if paused {
			res.Paused = true
		}
	}
	if !res.Paused && s.qopts != nil && s.qopts.PartitionPausedGetter != nil && scope.FunctionID != uuid.Nil {
		res.Paused = s.qopts.PartitionPausedGetter(ctx, scope.FunctionID).Paused
	}
	locked, err := s.IsMigrationLocked(ctx, scope)
	if err != nil {
		return nil, err
	}
	if locked != nil && locked.After(now) {
		res.Migrate = true
	}

	if level != 0 {
		st, err := s.client.ScopeStats(ctx, sp, level)
		if err != nil {
			return nil, err
		}
		res.InProgress = int(st.InProgCount)
		res.Ready = int(st.ReadyCount + st.ColdCount)
		res.Future = int(st.FutureCount)
	}
	if scope.AccountID != uuid.Nil {
		acctSt, err := s.client.ScopeStats(ctx, stqueue.ScopePath{L1: scope.AccountID}, stqueue.ScopeLevelL1)
		if err != nil {
			return nil, err
		}
		res.AccountInProgress = int(acctSt.InProgCount)
	}
	return res, nil
}

func (s *Shard) TotalSystemQueueDepth(ctx context.Context) (int64, error) {
	st, err := s.client.Stats(ctx)
	if err != nil {
		return 0, err
	}
	return st.BacklogSize + st.InProgCount, nil
}

func (s *Shard) Instrument(_ context.Context) error { return nil }

func (s *Shard) peekPartitionItems(ctx context.Context, scope queue.Scope, partitionID string, fromMS, untilMS int64, limit int) ([]*queue.QueueItem, error) {
	ptrs, err := s.pointersForPartition(ctx, scope, partitionID)
	if err != nil {
		return nil, err
	}
	if len(ptrs) == 0 {
		return nil, nil
	}
	perPtrLimit := limit
	if perPtrLimit <= 0 {
		perPtrLimit = int(queue.AbsoluteQueuePeekMax)
	}

	seen := make(map[stqueue.ItemKey]struct{})
	var out []*queue.QueueItem
	for _, ptr := range ptrs {
		var ptrCount int
		var decErr error
		if err := s.forEachPointerStoredItemWithBatch(ctx, ptr, fromMS, untilMS, perPtrLimit, func(si stqueue.StoredItem) bool {
			if _, dup := seen[si.ItemIDHash]; dup {
				return true
			}
			qi, derr := DecodeStoredItem(si)
			if derr != nil {
				decErr = derr
				return false
			}
			if s.opts.bucketFn != nil && !itemMatchesPartition(ctx, *qi, scope, partitionID) {
				return true
			}
			seen[si.ItemIDHash] = struct{}{}
			out = append(out, qi)
			ptrCount++
			return ptrCount < perPtrLimit
		}); err != nil {
			return nil, err
		}
		if decErr != nil {
			return nil, decErr
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].AtMS != out[j].AtMS {
			return out[i].AtMS < out[j].AtMS
		}
		return out[i].ID < out[j].ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// forEachPointerStoredItem reads every item on ptr within [fromMS, untilMS].
// AbsoluteQueuePeekMax and the wire response cap of less than 32 MiB limit
// each page.  the PeekPointer cursor uses AfterAtMS and AfterItemIDHash to
// keep O(1) cursor state even when many items have the same timestamp.
func (s *Shard) forEachPointerStoredItem(
	ctx context.Context,
	ptr stqueue.PointerKey,
	fromMS, untilMS int64,
	yield func(stqueue.StoredItem) bool,
) error {
	return s.forEachPointerStoredItemWithBatch(ctx, ptr, fromMS, untilMS, int(queue.AbsoluteQueuePeekMax), yield)
}

func (s *Shard) forEachPointerStoredItemWithBatch(
	ctx context.Context,
	ptr stqueue.PointerKey,
	fromMS, untilMS int64,
	batchLimit int,
	yield func(stqueue.StoredItem) bool,
) error {
	if batchLimit <= 0 {
		batchLimit = int(queue.AbsoluteQueuePeekMax)
	}
	curFromMS := fromMS
	hasAfterCursor := false
	var afterAtMS int64
	var afterItemIDHash stqueue.ItemKey

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		resp, err := s.client.PeekPointer(ctx, stqueue.PeekPointerReq{
			Pointer:         ptr,
			FromMS:          curFromMS,
			UntilMS:         untilMS,
			MaxItems:        batchLimit,
			HasAfterCursor:  hasAfterCursor,
			AfterAtMS:       afterAtMS,
			AfterItemIDHash: afterItemIDHash,
		})
		if err != nil {
			return err
		}
		raw := resp.Items
		if len(raw) == 0 {
			// Guard against infinite loop if a backend ever reports Truncated
			// with an empty item slice.
			return nil
		}
		for _, si := range raw {
			if hasAfterCursor {
				if si.AtMS < afterAtMS || (si.AtMS == afterAtMS && bytes.Compare(si.ItemIDHash[:], afterItemIDHash[:]) <= 0) {
					continue
				}
			}
			if !yield(si) {
				return nil
			}
		}
		if !resp.Truncated && len(raw) < batchLimit {
			return nil
		}

		last := raw[len(raw)-1]
		if hasAfterCursor && (last.AtMS < afterAtMS || (last.AtMS == afterAtMS && bytes.Compare(last.ItemIDHash[:], afterItemIDHash[:]) <= 0)) {
			// Guard against non-advancing cursor from a misbehaving backend.
			return nil
		}
		hasAfterCursor = true
		afterAtMS = last.AtMS
		afterItemIDHash = last.ItemIDHash
		curFromMS = last.AtMS
	}
}

func (s *Shard) ItemsByPartition(ctx context.Context, scope queue.Scope, partitionID string, from time.Time, until time.Time, _ ...queue.QueueIterOpt) (iter.Seq[*queue.QueueItem], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var fromMS, untilMS int64
	if !from.IsZero() {
		fromMS = from.UnixMilli()
	}
	if !until.IsZero() {
		untilMS = until.UnixMilli()
	}
	ptrs, err := s.pointersForPartition(ctx, scope, partitionID)
	if err != nil {
		return nil, err
	}
	return func(yield func(*queue.QueueItem) bool) {
		for _, ptr := range ptrs {
			stopped := false
			err := s.forEachPointerStoredItem(ctx, ptr, fromMS, untilMS, func(si stqueue.StoredItem) bool {
				qi, derr := DecodeStoredItem(si)
				if derr != nil {
					stopped = true
					return false
				}
				if s.opts.bucketFn != nil && !itemMatchesPartition(ctx, *qi, scope, partitionID) {
					return true
				}
				if !yield(qi) {
					stopped = true
					return false
				}
				return true
			})
			if err != nil || stopped {
				return
			}
		}
	}, nil
}

// -----------------------------------------------------------------------------
// PeekOperations
// -----------------------------------------------------------------------------

func (s *Shard) Peek(ctx context.Context, partition *queue.QueuePartition, until time.Time, limit int64) ([]*queue.QueueItem, error) {
	if limit > queue.AbsoluteQueuePeekMax {
		return nil, queue.ErrQueuePeekMaxExceedsLimits
	}
	if partition == nil {
		return nil, nil
	}
	var scope queue.Scope
	scope.AccountID = partition.AccountID
	if partition.EnvID != nil {
		scope.EnvID = *partition.EnvID
	}
	if partition.FunctionID != nil {
		scope.FunctionID = *partition.FunctionID
	}
	if partition.QueueName != nil && *partition.QueueName != "" {
		scope.IsSystem = true
	}
	var untilMS int64
	if !until.IsZero() {
		untilMS = until.UnixMilli()
	}
	return s.peekPartitionItems(ctx, scope, partition.Queue(), 0, untilMS, int(limit))
}

func (s *Shard) PeekRandom(ctx context.Context, partition *queue.QueuePartition, until time.Time, limit int64) ([]*queue.QueueItem, error) {
	items, err := s.Peek(ctx, partition, until, limit)
	if err != nil {
		return nil, err
	}
	rand.Shuffle(len(items), func(i, j int) { items[i], items[j] = items[j], items[i] })
	return items, nil
}

func (s *Shard) PartitionPeek(ctx context.Context, _ bool, until time.Time, limit int64) ([]*queue.QueuePartition, error) {
	if limit > queue.PartitionPeekMax {
		return nil, queue.ErrPartitionPeekMaxExceedsLimits
	}
	untilMS := until.UnixMilli()
	seen := make(map[string]*queue.QueuePartition)
	earliest := make(map[string]int64)
	var zero [16]byte

	summaries, err := s.client.ListPointers(ctx, stqueue.ScopePath{}, 0)
	if err != nil {
		return nil, err
	}
	for _, sum := range summaries {
		if sum.HotCount+sum.L0Count+sum.ColdCount == 0 {
			continue
		}
		if !until.IsZero() && sum.MinAtMS > untilMS {
			continue
		}
		var p *queue.QueuePartition
		var pid string
		if sum.Pointer.Scope.L1 == zero && sum.Pointer.Scope.L2 == zero {
			if resp, err := s.client.PeekPointer(ctx, stqueue.PeekPointerReq{
				Pointer:  sum.Pointer,
				MaxItems: 1,
			}); err == nil && len(resp.Items) > 0 {
				if qi, derr := DecodeStoredItem(resp.Items[0]); derr == nil {
					if qi.QueueName == nil && qi.Data.QueueName != nil {
						qi.QueueName = qi.Data.QueueName
					}
					qp := queue.ItemPartition(ctx, *qi)
					p = &qp
					pid = p.Queue()
				}
			}
		}
		if p == nil {
			fnID := uuid.UUID(sum.Pointer.Scope.L4)
			envID := uuid.UUID(sum.Pointer.Scope.L2)
			pid = fnID.String()
			p = &queue.QueuePartition{
				ID:         pid,
				AccountID:  uuid.UUID(sum.Pointer.Scope.L1),
				FunctionID: &fnID,
			}
			if envID != uuid.Nil {
				p.EnvID = &envID
			}
		}
		if prev, ok := earliest[pid]; !ok || sum.MinAtMS < prev {
			earliest[pid] = sum.MinAtMS
			seen[pid] = p
		}
	}

	out := make([]*queue.QueuePartition, 0, len(seen))
	for _, p := range seen {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return earliest[out[i].Queue()] < earliest[out[j].Queue()] })
	if limit > 0 && int64(len(out)) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *Shard) PeekEWMA(_ context.Context, fnID uuid.UUID) (int64, error) {
	s.ewmaMu.RLock()
	defer s.ewmaMu.RUnlock()
	return s.ewma[fnID], nil
}

func (s *Shard) SetPeekEWMA(_ context.Context, fnID *uuid.UUID, val int64) error {
	if fnID == nil {
		return nil
	}
	s.ewmaMu.Lock()
	defer s.ewmaMu.Unlock()
	if _, exists := s.ewma[*fnID]; !exists {
		if len(s.ewmaRing) < maxEWMAEntries {
			s.ewmaRing = append(s.ewmaRing, *fnID)
		} else {
			delete(s.ewma, s.ewmaRing[s.ewmaHead])
			s.ewmaRing[s.ewmaHead] = *fnID
			s.ewmaHead = (s.ewmaHead + 1) % maxEWMAEntries
		}
	}
	s.ewma[*fnID] = val
	return nil
}

func (s *Shard) AccountPeek(ctx context.Context, _ bool, until time.Time, limit int64) ([]uuid.UUID, error) {
	if limit > queue.AccountPeekMax {
		return nil, queue.ErrAccountPeekMaxExceedsLimits
	}
	untilMS := until.UnixMilli()
	seen := make(map[uuid.UUID]int64)

	summaries, err := s.client.ListPointers(ctx, stqueue.ScopePath{}, 0)
	if err != nil {
		return nil, err
	}
	for _, sum := range summaries {
		if sum.HotCount+sum.L0Count+sum.ColdCount == 0 {
			continue
		}
		if !until.IsZero() && sum.MinAtMS > untilMS {
			continue
		}
		aid := uuid.UUID(sum.Pointer.Scope.L1)
		if aid == uuid.Nil {
			continue
		}
		if prev, ok := seen[aid]; !ok || sum.MinAtMS < prev {
			seen[aid] = sum.MinAtMS
		}
	}

	out := make([]uuid.UUID, 0, len(seen))
	for aid := range seen {
		out = append(out, aid)
	}
	sort.Slice(out, func(i, j int) bool { return seen[out[i]] < seen[out[j]] })
	if limit > 0 && int64(len(out)) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *Shard) PeekAccountPartitions(ctx context.Context, accountID uuid.UUID, peekLimit int64, peekUntil time.Time, _ bool) ([]*queue.QueuePartition, error) {
	untilMS := peekUntil.UnixMilli()
	seen := make(map[string]*queue.QueuePartition)
	earliest := make(map[string]int64)

	summaries, err := s.client.ListPointers(ctx, stqueue.ScopePath{L1: accountID}, stqueue.ScopeLevelL1)
	if err != nil {
		return nil, err
	}
	for _, sum := range summaries {
		if sum.HotCount+sum.L0Count+sum.ColdCount == 0 {
			continue
		}
		if !peekUntil.IsZero() && sum.MinAtMS > untilMS {
			continue
		}
		fnID := uuid.UUID(sum.Pointer.Scope.L4)
		envID := uuid.UUID(sum.Pointer.Scope.L2)
		pid := fnID.String()
		if prev, ok := earliest[pid]; !ok || sum.MinAtMS < prev {
			earliest[pid] = sum.MinAtMS
			p := &queue.QueuePartition{
				ID:         pid,
				AccountID:  accountID,
				FunctionID: &fnID,
			}
			if envID != uuid.Nil {
				p.EnvID = &envID
			}
			seen[pid] = p
		}
	}

	out := make([]*queue.QueuePartition, 0, len(seen))
	for _, p := range seen {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return earliest[out[i].Queue()] < earliest[out[j].Queue()] })
	if peekLimit > 0 && int64(len(out)) > peekLimit {
		out = out[:peekLimit]
	}
	return out, nil
}
