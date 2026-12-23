package cluster_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// gateSeedCount returns the effective seed count for a multi-seed gate test.
// Explicit CLI flags always win; STATESTORE_CHAOS_SEEDS overrides the default
// chaos seed count; otherwise -short caps the seed count to shortDefault.
func gateSeedCount(flagName string, flagVal int, shortDefault int) int {
	flagSet := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == flagName {
			flagSet = true
		}
	})
	if flagSet {
		return max(1, flagVal)
	}
	if flagName == "statestore.chaos.seeds" {
		if raw := strings.TrimSpace(os.Getenv("STATESTORE_CHAOS_SEEDS")); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n > 0 {
				return n
			}
		}
	}
	if testing.Short() && shortDefault > 0 && shortDefault < flagVal {
		return shortDefault
	}
	return max(1, flagVal)
}

// gateShardStore provides a uniform inspection surface across all four shard
// kinds mounted on a cluster.Node.
type gateShardStore interface {
	IsFenced() bool
	CommittedLSN() uint64
	DurableLSN() uint64
	AppliedLSN() uint64
	WALState() (term, durableLSN, stagedLSN, prefixHash uint64)
}

func gateNodeStore(n *cluster.Node, kind cluster.ShardKind, sid uint32) gateShardStore {
	if n == nil {
		return nil
	}
	switch kind {
	case cluster.ShardKindRun:
		if eng := n.Engine(sid); eng != nil {
			return eng
		}
	case cluster.ShardKindIdem:
		if idem := n.IdemStore(sid); idem != nil {
			return idem
		}
	case cluster.ShardKindKV:
		if kvs := n.KVShard(sid); kvs != nil {
			return kvs
		}
	case cluster.ShardKindQueue:
		if qs := n.QueueGroup(sid); qs != nil {
			return qs
		}
	}
	return nil
}

// gateWriteOutcome classifies the durability outcome of a single client write.
type gateWriteOutcome uint8

const (
	gateWriteAcked gateWriteOutcome = iota
	gateWriteAmbiguous
	gateWriteRejected
)

// gateReadResult represents a uniform point read result across all four kinds.
type gateReadResult struct {
	Present bool
	Deleted bool
	Payload []byte
}

// gateEngineFactory parameterizes cluster gates across all four shard kinds
// (run, idem, kv, queue) with uniform node configuration, write/read/verify
// drivers, and tiny-limit configs.
type gateEngineFactory interface {
	Name() string
	Kind() cluster.ShardKind

	ConfigureNode(opts *gateClusterOpts, numShards int)
	TinyLimitsConfig(opts *gateClusterOpts)
	ApplyTinyLimits(t *testing.T, n *cluster.Node, shardIDs []uint32)
	ShardIDs(tbl *cluster.Table) []uint32
	NewWorkload(t *testing.T, gc *gateCluster, seed uint64) gateWorkload
}

// gateWorkload is a stateful per-cluster workload driver and ground-truth
// durability/linearizability oracle for one shard kind.
type gateWorkload interface {
	Write(ctx context.Context, seq uint64, payloadBytes int) (key string, outcome gateWriteOutcome, err error)
	Update(ctx context.Context, key string, seq uint64, payloadBytes int) (outcome gateWriteOutcome, err error)
	Delete(ctx context.Context, key string) (outcome gateWriteOutcome, err error)
	WriteDirectPrimary(ctx context.Context, primaryNode *cluster.Node, shardID uint32, seq uint64) (key string, err error)
	Read(ctx context.Context, key string) (gateReadResult, error)
	ReadReplica(ctx context.Context, n *cluster.Node, shardID uint32, key string) (gateReadResult, error)
	VerifyState(t *testing.T, ctx context.Context, stage string, runWithClock func(func()))
	VerifyReplicaParity(t *testing.T, ctx context.Context, stage string)
	FlushForReclaim(ctx context.Context, n *cluster.Node, shardID uint32)
	DrainAllReplicas(t *testing.T, ctx context.Context, stage string, runWithClock func(func()))
	ExerciseTinyLimits(t *testing.T, ctx context.Context, runWithClock func(func()))
	StepLinearizableOp(t *testing.T, ctx context.Context, rng *sim.Rand, op int)
	VerifyLinearizabilityQuiescence(t *testing.T, ctx context.Context)
	TrackedLiveKeys() []string
	IsTransientErr(err error) bool
}

func allGateEngineFactories() []gateEngineFactory {
	return []gateEngineFactory{
		&runGateFactory{},
		&idemGateFactory{},
		&kvGateFactory{},
		&queueGateFactory{},
	}
}

func gateDeterministicPayload(seed, seq uint64, size int) []byte {
	if size <= 0 {
		size = 64
	}
	buf := make([]byte, size)
	x := uint64(0x9e3779b97f4a7c15) ^ seed ^ (seq * 0xbf58476d1ce4e5b9)
	for i := range buf {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		buf[i] = 'a' + byte(x%26)
	}
	return buf
}

func isGateTransientErr(err error) bool {
	if err == nil {
		return false
	}
	var notPrim *cluster.NotPrimaryError
	var wrongShard *cluster.WrongShardError
	var notLeader *cluster.NotLeaderError
	return errors.Is(err, cluster.ErrPeerUnavailable) ||
		errors.Is(err, cluster.ErrNotPrimary) ||
		errors.Is(err, engine.ErrFenced) ||
		errors.Is(err, engine.ErrMutationOutcomeUnknown) ||
		errors.Is(err, engine.ErrEngineClosed) ||
		errors.Is(err, cluster.ErrReplicaClosed) ||
		errors.Is(err, wal.ErrWALClosed) ||
		errors.Is(err, wal.ErrWALHalted) ||
		errors.Is(err, kvstore.ErrOverlayFull) ||
		errors.Is(err, stqueue.ErrOverlayFull) ||
		errors.Is(err, stqueue.ErrFenced) ||
		errors.Is(err, stqueue.ErrClosed) ||
		errors.Is(err, stqueue.ErrMutationOutcomeUnknown) ||
		errors.Is(err, cluster.ErrIdemOverlayFull) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled) ||
		errors.As(err, &notPrim) ||
		errors.As(err, &wrongShard) ||
		errors.As(err, &notLeader) ||
		strings.Contains(err.Error(), "shard not mounted") ||
		strings.Contains(err.Error(), "not primary") ||
		strings.Contains(err.Error(), "replica fenced") ||
		strings.Contains(err.Error(), "context deadline exceeded") ||
		strings.Contains(err.Error(), "context canceled")
}

// -----------------------------------------------------------------------------
// 1. Run Engine Factory
// -----------------------------------------------------------------------------

type runGateFactory struct{}

func (*runGateFactory) Name() string                         { return "run" }
func (*runGateFactory) Kind() cluster.ShardKind              { return cluster.ShardKindRun }
func (*runGateFactory) ShardIDs(tbl *cluster.Table) []uint32 { return tbl.RunShardIDs }

func (*runGateFactory) ConfigureNode(opts *gateClusterOpts, numShards int) {
	opts.numRunShards = numShards
	if len(opts.engineOpts) == 0 {
		opts.engineOpts = []engine.Option{
			engine.WithArenaBytes(4 << 20),
			engine.WithMaxOverflowBytes(4 << 20),
			engine.WithMaxRuns(512),
		}
	}
}

func (*runGateFactory) TinyLimitsConfig(opts *gateClusterOpts) {
	opts.numRunShards = 1
	opts.runMaxRuns = 4
	opts.runIndexSprigs = 1
	opts.runArenaBytes = 2 << 20
	opts.runMaintInterval = 50 * time.Millisecond
	opts.engineOpts = []engine.Option{
		engine.WithArenaBytes(2 << 20),
		engine.WithMaxOverflowBytes(2 << 20),
		engine.WithInitialMaxRuns(4),
		engine.WithMaxRuns(4),
		engine.WithNumSprigs(1),
		engine.WithTombstoneTTL(50 * time.Millisecond),
	}
}

func (*runGateFactory) ApplyTinyLimits(_ *testing.T, _ *cluster.Node, _ []uint32) {}

func (*runGateFactory) NewWorkload(t *testing.T, gc *gateCluster, seed uint64) gateWorkload {
	t.Helper()
	return &runGateWorkload{
		gc:      gc,
		seed:    seed,
		entries: make(map[string]*runGateEntry),
		oracle:  make(map[string]*runGateOracleEntry),
	}
}

type runGateEntry struct {
	key             string
	id              ulid.ULID
	metaBody        []byte
	eventBody       []byte
	createdAcked    bool
	ackedSteps      map[string][]byte
	ambiguousSteps  map[string][]byte
	deleteAttempted bool
	deletedAcked    bool
}

type runGateOracleEntry struct {
	id       ulid.ULID
	present  bool
	metaBody []byte
	steps    map[string][]byte
}

type runGateWorkload struct {
	gc   *gateCluster
	seed uint64

	mu      sync.Mutex
	order   []string
	entries map[string]*runGateEntry

	// Linearizability oracle state.
	linSeq  uint64
	linKeys []string
	oracle  map[string]*runGateOracleEntry
}

func (w *runGateWorkload) makeID(seq uint64) ulid.ULID {
	return gateRunID(uint64(w.gc.clk.NowMS()), seq).RunID
}

func (w *runGateWorkload) Write(ctx context.Context, seq uint64, payloadBytes int) (string, gateWriteOutcome, error) {
	id := w.makeID(seq)
	key := id.String()
	metaBody := fmt.Appendf(nil, `{"seed":%d,"seq":%d}`, w.seed, seq)
	evBody := fmt.Appendf(nil, `{"name":"gate","seq":%d,"pad":"%s"}`, seq, string(gateDeterministicPayload(w.seed, seq, payloadBytes)))
	_, err := w.gc.client.CreateRecord(ctx, record.CreateRecordReq{
		ID:     id,
		Meta:   record.RecordMeta{ID: id, Body: metaBody},
		Events: [][]byte{evBody},
	})
	if err != nil {
		if errors.Is(err, statestore.ErrLimitExceeded) || errors.Is(err, engine.ErrIndexFull) || errors.Is(err, engine.ErrIndexBudgetSoftLimit) {
			return key, gateWriteRejected, err
		}
		if w.IsTransientErr(err) {
			return key, gateWriteAmbiguous, err
		}
		return key, gateWriteRejected, err
	}
	ent := &runGateEntry{
		key:            key,
		id:             id,
		metaBody:       metaBody,
		eventBody:      evBody,
		createdAcked:   true,
		ackedSteps:     make(map[string][]byte),
		ambiguousSteps: make(map[string][]byte),
	}
	w.mu.Lock()
	w.order = append(w.order, key)
	w.entries[key] = ent
	w.mu.Unlock()
	return key, gateWriteAcked, nil
}

func (w *runGateWorkload) Update(ctx context.Context, key string, seq uint64, payloadBytes int) (gateWriteOutcome, error) {
	w.mu.Lock()
	ent, ok := w.entries[key]
	w.mu.Unlock()
	if !ok {
		return gateWriteRejected, statestore.ErrNotFound
	}
	stepID := fmt.Sprintf("step-%d", seq)
	body := fmt.Appendf(nil, `{"step":%d,"pad":"%s"}`, seq, string(gateDeterministicPayload(w.seed, seq, payloadBytes)))
	_, err := w.gc.client.AppendItem(ctx, record.AppendItemReq{
		ID:     ent.id,
		ItemID: stepID,
		Data:   body,
	})
	if err != nil && !errors.Is(err, statestore.ErrAlreadyExists) {
		if w.IsTransientErr(err) {
			w.mu.Lock()
			ent.ambiguousSteps[stepID] = body
			w.mu.Unlock()
			return gateWriteAmbiguous, err
		}
		return gateWriteRejected, err
	}
	w.mu.Lock()
	ent.ackedSteps[stepID] = body
	w.mu.Unlock()
	return gateWriteAcked, nil
}

func (w *runGateWorkload) Delete(ctx context.Context, key string) (gateWriteOutcome, error) {
	w.mu.Lock()
	ent, ok := w.entries[key]
	if ok {
		ent.deleteAttempted = true
	}
	w.mu.Unlock()
	if !ok {
		return gateWriteRejected, statestore.ErrNotFound
	}
	err := w.gc.client.DeleteRecord(ctx, record.DeleteRecordReq{ID: ent.id})
	if err != nil && !errors.Is(err, statestore.ErrNotFound) {
		if w.IsTransientErr(err) {
			return gateWriteAmbiguous, err
		}
		return gateWriteRejected, err
	}
	w.mu.Lock()
	ent.deletedAcked = true
	w.mu.Unlock()
	return gateWriteAcked, nil
}

func (w *runGateWorkload) WriteDirectPrimary(ctx context.Context, primaryNode *cluster.Node, shardID uint32, seq uint64) (string, error) {
	id := w.makeID(seq)
	key := id.String()
	metaBody := fmt.Appendf(nil, `{"direct":true,"seq":%d}`, seq)
	evBody := fmt.Appendf(nil, `{"name":"direct","seq":%d}`, seq)
	_, err := primaryNode.Engine(shardID).CreateRecord(ctx, record.CreateRecordReq{
		ID:     id,
		Meta:   record.RecordMeta{ID: id, Body: metaBody},
		Events: [][]byte{evBody},
	})
	return key, err
}

func (w *runGateWorkload) Read(ctx context.Context, key string) (gateReadResult, error) {
	id, err := ulid.Parse(key)
	if err != nil {
		return gateReadResult{}, err
	}
	secs, err := w.gc.client.LoadSections(ctx, id, record.SectionAll)
	if errors.Is(err, statestore.ErrNotFound) {
		return gateReadResult{Present: false}, nil
	}
	if err != nil {
		return gateReadResult{}, err
	}
	return gateReadResult{Present: true, Payload: secs.Meta.Body}, nil
}

func (w *runGateWorkload) ReadReplica(ctx context.Context, n *cluster.Node, shardID uint32, key string) (gateReadResult, error) {
	id, err := ulid.Parse(key)
	if err != nil {
		return gateReadResult{}, err
	}
	eng := n.Engine(shardID)
	ex, err := eng.RecordExists(ctx, id)
	if err != nil || !ex {
		return gateReadResult{Present: false}, err
	}
	secs, err := eng.LoadSections(ctx, id, record.SectionAll)
	if errors.Is(err, statestore.ErrNotFound) {
		return gateReadResult{Present: false}, nil
	}
	if err != nil {
		return gateReadResult{}, err
	}
	return gateReadResult{Present: true, Payload: secs.Meta.Body}, nil
}

func (w *runGateWorkload) VerifyState(t *testing.T, ctx context.Context, stage string, runWithClock func(func())) {
	t.Helper()
	w.mu.Lock()
	keys := slices.Clone(w.order)
	w.mu.Unlock()
	for _, key := range keys {
		w.mu.Lock()
		ent := w.entries[key]
		w.mu.Unlock()
		var secs record.RecordSections
		var err error
		runWithClock(func() {
			opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			secs, err = w.gc.client.LoadSections(opCtx, ent.id, record.SectionAll)
		})
		if ent.deletedAcked {
			require.ErrorIs(t, err, statestore.ErrNotFound, "%s: deleted run %s resurrected", stage, key)
			continue
		}
		if ent.deleteAttempted && errors.Is(err, statestore.ErrNotFound) {
			continue
		}
		require.NoError(t, err, "%s: acked run %s lost", stage, key)
		require.Equal(t, ent.metaBody, secs.Meta.Body, "%s: run %s meta mismatch", stage, key)
		require.Len(t, secs.Events, 1, "%s: run %s event count", stage, key)
		require.Equal(t, ent.eventBody, secs.Events[0], "%s: run %s event mismatch", stage, key)
		for sid, want := range ent.ackedSteps {
			got, ok := secs.Items[sid]
			require.True(t, ok, "%s: run %s missing acked step %s", stage, key, sid)
			require.Equal(t, want, got, "%s: run %s corrupted step %s", stage, key, sid)
		}
	}
}

func (w *runGateWorkload) VerifyReplicaParity(t *testing.T, ctx context.Context, stage string) {
	t.Helper()
	tbl := w.gc.coord.Table()
	w.mu.Lock()
	keys := slices.Clone(w.order)
	w.mu.Unlock()
	for _, key := range keys {
		ent := w.entries[key]
		sr, _, ok := tbl.RouteRun(ent.id)
		require.True(t, ok, "%s: RouteRun(%s)", stage, key)
		primEng := w.gc.nodes[sr.Primary].Engine(sr.ShardID)
		primEx, err := primEng.RecordExists(ctx, ent.id)
		require.NoError(t, err)
		var primSecs record.RecordSections
		if primEx {
			primSecs, err = primEng.LoadSections(ctx, ent.id, record.SectionAll)
			require.NoError(t, err)
		}
		for _, peer := range sr.InSync {
			if peer == sr.Primary {
				continue
			}
			fEng := w.gc.nodes[peer].Engine(sr.ShardID)
			fEx, err := fEng.RecordExists(ctx, ent.id)
			require.NoError(t, err)
			require.Equal(t, primEx, fEx, "%s: parity Exists(%s) peer=%s", stage, key, peer)
			if !primEx {
				continue
			}
			fSecs, err := fEng.LoadSections(ctx, ent.id, record.SectionAll)
			require.NoError(t, err)
			require.Equal(t, primSecs.Meta.Body, fSecs.Meta.Body, "%s: parity meta(%s) peer=%s", stage, key, peer)
			require.Equal(t, primSecs.Items, fSecs.Items, "%s: parity items(%s) peer=%s", stage, key, peer)
		}
	}
}

func (w *runGateWorkload) FlushForReclaim(ctx context.Context, n *cluster.Node, shardID uint32) {
	if eng := n.Engine(shardID); eng != nil {
		_, durLSN, _, _ := eng.WALState()
		if durLSN > 0 {
			_ = eng.FlushDirtyForSnapshot(ctx, durLSN, 0)
			_ = eng.FlushTombstones()
		}
	}
}

func (w *runGateWorkload) DrainAllReplicas(t *testing.T, _ context.Context, stage string, _ func(func())) {
	t.Helper()
	tbl := w.gc.coord.Table()
	for _, sid := range tbl.RunShardIDs {
		sr, _ := tbl.Shard(sid)
		want := w.gc.nodes[sr.Primary].Engine(sid).CommittedLSN()
		waitUntil(t, 5*time.Second, stage+": run replicas apply", func() bool {
			w.gc.advanceClock(2 * time.Millisecond)
			for _, nid := range sr.InSync {
				eng := w.gc.nodes[nid].Engine(sid)
				if eng == nil || eng.AppliedLSN() < want {
					return false
				}
			}
			return true
		})
	}
}

func (w *runGateWorkload) ExerciseTinyLimits(t *testing.T, ctx context.Context, runWithClock func(func())) {
	t.Helper()
	// Fill all 4 slots in the tiny 4-run sprig, verify the 5th create rejects
	// with ErrIndexFull / ErrLimitExceeded, delete one run + advance past
	// TombstoneTTL so the slot releases, then verify a new create succeeds.
	var created []string
	var rejected bool
	var seq uint64 = 1
	for i := range 8 {
		seq++
		var key string
		var outcome gateWriteOutcome
		var err error
		runWithClock(func() {
			opCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			key, outcome, err = w.Write(opCtx, seq, 128)
		})
		if err != nil {
			require.Equal(t, gateWriteRejected, outcome, "run tiny limits expected reject on write %d, err=%v", i, err)
			require.True(t, errors.Is(err, engine.ErrIndexFull) || errors.Is(err, engine.ErrIndexBudgetSoftLimit) || errors.Is(err, statestore.ErrLimitExceeded),
				"run tiny limits unexpected reject err: %v", err)
			rejected = true
			break
		}
		created = append(created, key)
	}
	require.True(t, rejected, "run tiny limits must reject when max runs cap is filled")
	require.NotEmpty(t, created)

	// Delete the first created run to release capacity.
	var delErr error
	runWithClock(func() {
		opCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		_, delErr = w.Delete(opCtx, created[0])
	})
	require.NoError(t, delErr)

	// Advance past TombstoneTTL (50ms) and trigger maintenance so the slot reclaims.
	w.gc.advanceClock(200 * time.Millisecond)
	w.gc.sendAllReports(ctx)

	// Subsequent write must now succeed after budget release.
	seq++
	var afterKey string
	var afterErr error
	runWithClock(func() {
		opCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		afterKey, _, afterErr = w.Write(opCtx, seq, 128)
	})
	require.NoError(t, afterErr, "run tiny limits write after delete+reclaim release must succeed")
	require.NotEmpty(t, afterKey)
}

func (w *runGateWorkload) StepLinearizableOp(t *testing.T, ctx context.Context, rng *sim.Rand, op int) {
	t.Helper()
	roll := rng.IntN(100)
	switch {
	case len(w.linKeys) == 0 || roll < 30:
		w.linSeq++
		id := w.makeID(w.linSeq)
		key := id.String()
		metaBody := fmt.Appendf(nil, `{"op":%d,"seq":%d}`, op, w.linSeq)
		evBody := fmt.Appendf(nil, `{"name":"lin","seq":%d}`, w.linSeq)
		_, err := w.gc.client.CreateRecord(ctx, record.CreateRecordReq{
			ID:     id,
			Meta:   record.RecordMeta{ID: id, Body: metaBody},
			Events: [][]byte{evBody},
		})
		require.NoError(t, err, "op %d CreateRecord", op)
		w.linKeys = append(w.linKeys, key)
		w.oracle[key] = &runGateOracleEntry{
			id:       id,
			present:  true,
			metaBody: metaBody,
			steps:    make(map[string][]byte),
		}
	case roll < 60:
		key := w.linKeys[rng.IntN(len(w.linKeys))]
		o := w.oracle[key]
		stepID := fmt.Sprintf("st-%d", rng.IntN(6))
		data := fmt.Appendf(nil, `{"op":%d}`, op)
		_, err := w.gc.client.AppendItem(ctx, record.AppendItemReq{
			ID:     o.id,
			ItemID: stepID,
			Data:   data,
		})
		if !o.present {
			require.ErrorIs(t, err, statestore.ErrNotFound, "op %d AppendItem on deleted run", op)
		} else if existing, exists := o.steps[stepID]; exists {
			if bytes.Equal(existing, data) {
				require.ErrorIs(t, err, statestore.ErrAlreadyExists)
			} else {
				require.ErrorIs(t, err, statestore.ErrAlreadyExists)
			}
		} else {
			require.NoError(t, err, "op %d AppendItem", op)
			o.steps[stepID] = data
		}
	case roll < 88:
		key := w.linKeys[rng.IntN(len(w.linKeys))]
		o := w.oracle[key]
		secs, err := w.gc.client.LoadSections(ctx, o.id, record.SectionAll)
		if !o.present {
			require.ErrorIs(t, err, statestore.ErrNotFound, "op %d LoadSections deleted", op)
		} else {
			require.NoError(t, err, "op %d LoadSections live", op)
			require.Equal(t, o.metaBody, secs.Meta.Body)
			require.Equal(t, o.steps, secs.Items)
		}
	default:
		key := w.linKeys[rng.IntN(len(w.linKeys))]
		o := w.oracle[key]
		err := w.gc.client.DeleteRecord(ctx, record.DeleteRecordReq{ID: o.id})
		if !o.present {
			require.True(t, err == nil || errors.Is(err, statestore.ErrNotFound))
		} else {
			require.NoError(t, err, "op %d DeleteRecord", op)
			o.present = false
		}
	}
}

func (w *runGateWorkload) VerifyLinearizabilityQuiescence(t *testing.T, ctx context.Context) {
	t.Helper()
	tbl := w.gc.coord.Table()
	for _, key := range w.linKeys {
		o := w.oracle[key]
		sr, _, ok := tbl.RouteRun(o.id)
		require.True(t, ok)
		for _, nid := range sr.InSync {
			eng := w.gc.nodes[nid].Engine(sr.ShardID)
			ex, err := eng.RecordExists(ctx, o.id)
			require.NoError(t, err)
			require.Equal(t, o.present, ex, "run %s node %s Exists mismatch", key, nid)
			if o.present {
				secs, err := eng.LoadSections(ctx, o.id, record.SectionAll)
				require.NoError(t, err)
				require.Equal(t, o.metaBody, secs.Meta.Body)
				require.Equal(t, o.steps, secs.Items)
			}
		}
	}
}

func (w *runGateWorkload) TrackedLiveKeys() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]string, 0, len(w.order))
	for _, k := range w.order {
		ent := w.entries[k]
		if ent.createdAcked && !ent.deleteAttempted && !ent.deletedAcked {
			out = append(out, k)
		}
	}
	return out
}

func (*runGateWorkload) IsTransientErr(err error) bool { return isGateTransientErr(err) }

// -----------------------------------------------------------------------------
// 2. Idem Engine Factory
// -----------------------------------------------------------------------------

type idemGateFactory struct{}

func (*idemGateFactory) Name() string                         { return "idem" }
func (*idemGateFactory) Kind() cluster.ShardKind              { return cluster.ShardKindIdem }
func (*idemGateFactory) ShardIDs(tbl *cluster.Table) []uint32 { return tbl.IdemShardIDs }

func (*idemGateFactory) ConfigureNode(opts *gateClusterOpts, numShards int) {
	opts.numIdemShards = numShards
	opts.idemPebble = true
	opts.idemPebbleCacheBytes = 128 << 20
}

func (*idemGateFactory) TinyLimitsConfig(opts *gateClusterOpts) {
	opts.numIdemShards = 1
	opts.idemPebble = true
	opts.idemPebbleCacheBytes = 128 << 20
}

// applyIdemTinyOverlay lowers an IdemStore's Pebble overlay hard cap to a few
// records (4) while keeping the background flush trigger above it so foreground
// writes deterministically exercise ErrIdemOverlayFull -> PersistCommitted()
// release.
func applyIdemTinyOverlay(t *testing.T, idem *cluster.IdemStore, overlayMax, hardMax int) {
	t.Helper()
	if idem == nil {
		return
	}
	idem.SetOverlayLimitsForTest(overlayMax, hardMax)
}

func (*idemGateFactory) ApplyTinyLimits(t *testing.T, n *cluster.Node, shardIDs []uint32) {
	t.Helper()
	if n == nil {
		return
	}
	for _, sid := range shardIDs {
		applyIdemTinyOverlay(t, n.IdemStore(sid), 100, 4)
	}
}

func (*idemGateFactory) NewWorkload(t *testing.T, gc *gateCluster, seed uint64) gateWorkload {
	t.Helper()
	return &idemGateWorkload{
		gc:        gc,
		seed:      seed,
		accountID: fmt.Sprintf("idem-acct-%d", seed),
		rpcClient: gc.mt.Client(fmt.Sprintf("idem-gate-client-%d", seed)),
		entries:   make(map[string]*idemGateEntry),
		oracle:    make(map[string]*idemGateOracleEntry),
	}
}

type idemGateEntry struct {
	key             string
	runID           ulid.ULID
	claimedAcked    bool
	tombAttempted   bool
	tombstonedAcked bool
}

type idemGateOracleEntry struct {
	status cluster.IdemClaimStatus
	runID  ulid.ULID
}

type idemGateWorkload struct {
	gc        *gateCluster
	seed      uint64
	accountID string
	rpcClient cluster.RPCTransport

	mu      sync.Mutex
	order   []string
	entries map[string]*idemGateEntry

	linSeq  uint64
	linKeys []string
	oracle  map[string]*idemGateOracleEntry
}

func (w *idemGateWorkload) callIdemClaim(ctx context.Context, key string, runID ulid.ULID, maxRetries int) (ulid.ULID, cluster.IdemClaimStatus, error) {
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		tbl := w.gc.coord.Table()
		sr, ok := tbl.RouteIdem(w.accountID, key)
		if !ok || sr.Primary == "" {
			lastErr = cluster.ErrPeerUnavailable
		} else {
			spec, ok := w.gc.nodeSpecs[sr.Primary]
			if !ok {
				lastErr = cluster.ErrPeerUnavailable
			} else {
				reqBytes := cluster.EncodeIdemClaimReq(cluster.IdemClaimReq{
					Header: cluster.ClientHeader{
						ShardID:      sr.ShardID,
						Epoch:        sr.Epoch,
						TableVersion: tbl.Version,
					},
					AccountID: w.accountID,
					IdemKey:   key,
					RunID:     runID,
				})
				_, respBytes, err := w.rpcClient.Call(ctx, spec.Addr, cluster.MsgIdemClaim, reqBytes)
				if err != nil {
					lastErr = err
				} else {
					resp, decErr := cluster.DecodeIdemClaimResp(respBytes)
					if decErr != nil {
						return ulid.ULID{}, cluster.IdemClaimNotFound, decErr
					}
					wErr := cluster.DecodeWireError(resp.Err)
					if wErr == nil {
						return resp.RunID, resp.Status, nil
					}
					lastErr = wErr
					if errors.Is(wErr, cluster.ErrIdemOverlayFull) || errors.Is(wErr, statestore.ErrLimitExceeded) {
						return ulid.ULID{}, cluster.IdemClaimNotFound, wErr
					}
					if !isGateTransientErr(wErr) {
						return ulid.ULID{}, cluster.IdemClaimNotFound, wErr
					}
				}
			}
		}
		if attempt < maxRetries {
			select {
			case <-ctx.Done():
				return ulid.ULID{}, cluster.IdemClaimNotFound, ctx.Err()
			case <-time.After(2 * time.Millisecond):
			}
		}
	}
	return ulid.ULID{}, cluster.IdemClaimNotFound, lastErr
}

func (w *idemGateWorkload) callIdemTombstone(ctx context.Context, key string, runID ulid.ULID, maxRetries int) error {
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		tbl := w.gc.coord.Table()
		sr, ok := tbl.RouteIdem(w.accountID, key)
		if !ok || sr.Primary == "" {
			lastErr = cluster.ErrPeerUnavailable
		} else {
			spec, ok := w.gc.nodeSpecs[sr.Primary]
			if !ok {
				lastErr = cluster.ErrPeerUnavailable
			} else {
				reqBytes := cluster.EncodeIdemTombstoneReq(cluster.IdemTombstoneReqMsg{
					ShardID:       sr.ShardID,
					AccountID:     w.accountID,
					IdemKey:       key,
					RunID:         runID,
					OrigExpiresMS: w.gc.clk.NowMS() + int64((24*time.Hour)/time.Millisecond),
				})
				_, respBytes, err := w.rpcClient.Call(ctx, spec.Addr, cluster.MsgIdemTombstoneReq, reqBytes)
				if err != nil {
					lastErr = err
				} else {
					resp, decErr := cluster.DecodeIdemTombstoneResp(respBytes)
					if decErr != nil {
						return decErr
					}
					if resp.OK {
						return nil
					}
					lastErr = fmt.Errorf("idem tombstone rejected: %s", resp.ErrMsg)
				}
			}
		}
		if attempt < maxRetries {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(2 * time.Millisecond):
			}
		}
	}
	return lastErr
}

func (w *idemGateWorkload) makeKey(seq uint64, payloadBytes int) string {
	padLen := min(max(payloadBytes, 16), 256)
	return fmt.Sprintf("ik-%d-%d-%s", w.seed, seq, string(gateDeterministicPayload(w.seed, seq, padLen)))
}

func (w *idemGateWorkload) Write(ctx context.Context, seq uint64, payloadBytes int) (string, gateWriteOutcome, error) {
	key := w.makeKey(seq, payloadBytes)
	runID := gateRunID(uint64(w.gc.clk.NowMS()), seq).RunID
	gotID, status, err := w.callIdemClaim(ctx, key, runID, 6)
	if err != nil {
		if errors.Is(err, cluster.ErrIdemOverlayFull) || errors.Is(err, statestore.ErrLimitExceeded) {
			return key, gateWriteRejected, err
		}
		if w.IsTransientErr(err) {
			return key, gateWriteAmbiguous, err
		}
		return key, gateWriteRejected, err
	}
	if status != cluster.IdemClaimCreated && (status != cluster.IdemClaimExists || gotID != runID) {
		return key, gateWriteRejected, fmt.Errorf("unexpected idem claim status=%d gotID=%s want=%s", status, gotID, runID)
	}
	ent := &idemGateEntry{
		key:          key,
		runID:        runID,
		claimedAcked: true,
	}
	w.mu.Lock()
	w.order = append(w.order, key)
	w.entries[key] = ent
	w.mu.Unlock()
	return key, gateWriteAcked, nil
}

func (w *idemGateWorkload) Update(ctx context.Context, key string, seq uint64, _ int) (gateWriteOutcome, error) {
	// Verify idempotent collision check on an already-claimed key returns IdemClaimExists with exact original runID.
	w.mu.Lock()
	ent, ok := w.entries[key]
	w.mu.Unlock()
	if !ok {
		return gateWriteRejected, statestore.ErrNotFound
	}
	dupID := gateRunID(uint64(w.gc.clk.NowMS()), seq+500_000).RunID
	gotID, status, err := w.callIdemClaim(ctx, key, dupID, 4)
	if err != nil {
		if w.IsTransientErr(err) {
			return gateWriteAmbiguous, err
		}
		return gateWriteRejected, err
	}
	if ent.tombstonedAcked {
		if status != cluster.IdemClaimTombstone {
			return gateWriteRejected, fmt.Errorf("expected tombstone on %q, got status=%d", key, status)
		}
		return gateWriteAcked, nil
	}
	if status != cluster.IdemClaimExists || gotID != ent.runID {
		return gateWriteRejected, fmt.Errorf("expected existing claim %s on %q, got (%d, %s)", ent.runID, key, status, gotID)
	}
	return gateWriteAcked, nil
}

func (w *idemGateWorkload) Delete(ctx context.Context, key string) (gateWriteOutcome, error) {
	w.mu.Lock()
	ent, ok := w.entries[key]
	if ok {
		ent.tombAttempted = true
	}
	w.mu.Unlock()
	if !ok {
		return gateWriteRejected, statestore.ErrNotFound
	}
	if err := w.callIdemTombstone(ctx, key, ent.runID, 6); err != nil {
		return gateWriteAmbiguous, err
	}
	w.mu.Lock()
	ent.tombstonedAcked = true
	w.mu.Unlock()
	return gateWriteAcked, nil
}

func (w *idemGateWorkload) WriteDirectPrimary(ctx context.Context, primaryNode *cluster.Node, shardID uint32, seq uint64) (string, error) {
	key := fmt.Sprintf("ik-direct-%d-%d", w.seed, seq)
	runID := gateRunID(uint64(w.gc.clk.NowMS()), seq).RunID
	_, _, err := primaryNode.IdemStore(shardID).Claim(ctx, w.accountID, key, runID, 24*time.Hour)
	return key, err
}

func (w *idemGateWorkload) Read(ctx context.Context, key string) (gateReadResult, error) {
	res, err := w.gc.client.LookupKey(ctx, record.GlobalKeyRef{Namespace: w.accountID, Key: key}, nil)
	if err != nil {
		return gateReadResult{}, err
	}
	switch res.Status {
	case record.TTLKeyExists:
		return gateReadResult{Present: true, Payload: res.Value[:]}, nil
	case record.TTLKeyTombstone:
		return gateReadResult{Present: false, Deleted: true, Payload: res.Value[:]}, nil
	default:
		return gateReadResult{Present: false}, nil
	}
}

func (w *idemGateWorkload) ReadReplica(_ context.Context, n *cluster.Node, shardID uint32, key string) (gateReadResult, error) {
	runID, st := n.IdemStore(shardID).Lookup(w.accountID, key)
	switch st {
	case cluster.IdemClaimExists:
		return gateReadResult{Present: true, Payload: runID[:]}, nil
	case cluster.IdemClaimTombstone:
		return gateReadResult{Present: false, Deleted: true, Payload: runID[:]}, nil
	default:
		return gateReadResult{Present: false}, nil
	}
}

func (w *idemGateWorkload) VerifyState(t *testing.T, ctx context.Context, stage string, runWithClock func(func())) {
	t.Helper()
	w.mu.Lock()
	keys := slices.Clone(w.order)
	w.mu.Unlock()
	for _, key := range keys {
		w.mu.Lock()
		ent := w.entries[key]
		w.mu.Unlock()
		var res gateReadResult
		var err error
		runWithClock(func() {
			opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			res, err = w.Read(opCtx, key)
		})
		require.NoError(t, err, "%s: LookupKey(%s)", stage, key)
		if ent.tombstonedAcked {
			require.True(t, res.Deleted, "%s: tombstoned idem key %s resurrected/lost", stage, key)
			require.Equal(t, ent.runID[:], res.Payload, "%s: tombstoned idem key %s runID mismatch", stage, key)
			continue
		}
		if ent.claimedAcked && !ent.tombAttempted {
			require.True(t, res.Present, "%s: acked idem key %s lost", stage, key)
			require.Equal(t, ent.runID[:], res.Payload, "%s: acked idem key %s runID mismatch", stage, key)
		}
	}
}

func (w *idemGateWorkload) VerifyReplicaParity(t *testing.T, _ context.Context, stage string) {
	t.Helper()
	tbl := w.gc.coord.Table()
	w.mu.Lock()
	keys := slices.Clone(w.order)
	w.mu.Unlock()
	for _, key := range keys {
		sr, ok := tbl.RouteIdem(w.accountID, key)
		require.True(t, ok, "%s: RouteIdem(%s)", stage, key)
		primID, primSt := w.gc.nodes[sr.Primary].IdemStore(sr.ShardID).Lookup(w.accountID, key)
		for _, peer := range sr.InSync {
			if peer == sr.Primary {
				continue
			}
			fID, fSt := w.gc.nodes[peer].IdemStore(sr.ShardID).Lookup(w.accountID, key)
			require.Equal(t, primSt, fSt, "%s: parity idem status(%s) peer=%s", stage, key, peer)
			require.Equal(t, primID, fID, "%s: parity idem runID(%s) peer=%s", stage, key, peer)
		}
	}
}

func (w *idemGateWorkload) FlushForReclaim(_ context.Context, n *cluster.Node, shardID uint32) {
	if idem := n.IdemStore(shardID); idem != nil {
		_ = idem.PersistCommitted()
	}
}

func (w *idemGateWorkload) DrainAllReplicas(t *testing.T, _ context.Context, stage string, _ func(func())) {
	t.Helper()
	tbl := w.gc.coord.Table()
	for _, sid := range tbl.IdemShardIDs {
		sr, _ := tbl.Shard(sid)
		want := w.gc.nodes[sr.Primary].IdemStore(sid).CommittedLSN()
		waitUntil(t, 5*time.Second, stage+": idem replicas apply", func() bool {
			w.gc.advanceClock(2 * time.Millisecond)
			for _, nid := range sr.InSync {
				st := w.gc.nodes[nid].IdemStore(sid)
				if st == nil || st.AppliedLSN() < want {
					return false
				}
			}
			return true
		})
	}
}

func (w *idemGateWorkload) ExerciseTinyLimits(t *testing.T, ctx context.Context, runWithClock func(func())) {
	t.Helper()
	// With hardOverlayMaxItems=4 and overlayMaxItems=100, 4 distinct claims fill
	// the Pebble overlay; the 5th rejects with ErrIdemOverlayFull. Calling
	// PersistCommitted() flushes and evicts overlay entries, releasing capacity.
	var seq uint64 = 1
	var rejected bool
	for i := range 8 {
		seq++
		key := fmt.Sprintf("idem-tiny-%d", seq)
		runID := gateRunID(uint64(w.gc.clk.NowMS()), seq).RunID
		var st cluster.IdemClaimStatus
		var err error
		runWithClock(func() {
			opCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			_, st, err = w.callIdemClaim(opCtx, key, runID, 0)
		})
		if err != nil {
			require.True(t, errors.Is(err, cluster.ErrIdemOverlayFull) || errors.Is(err, statestore.ErrLimitExceeded),
				"idem tiny limits write %d expected ErrIdemOverlayFull / ErrLimitExceeded, got %v", i, err)
			require.Contains(t, err.Error(), "idem overlay full",
				"idem tiny limits write %d expected overlay-full rejection, got %v", i, err)
			rejected = true
			break
		}
		require.Equal(t, cluster.IdemClaimCreated, st)
		w.mu.Lock()
		w.order = append(w.order, key)
		w.entries[key] = &idemGateEntry{key: key, runID: runID, claimedAcked: true}
		w.mu.Unlock()
	}
	require.True(t, rejected, "idem tiny limits must hit ErrIdemOverlayFull at hard cap")

	// Flush committed overlay entries to Pebble on all nodes to release budget.
	tbl := w.gc.coord.Table()
	for _, sid := range tbl.IdemShardIDs {
		for _, nid := range w.gc.nodeOrder {
			if n := w.gc.nodes[nid]; n != nil {
				if idem := n.IdemStore(sid); idem != nil {
					require.NoError(t, idem.PersistCommitted())
				}
			}
		}
	}

	// Subsequent claim must succeed cleanly after release.
	seq++
	var afterKey string
	var afterErr error
	runWithClock(func() {
		opCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		afterKey, _, afterErr = w.Write(opCtx, seq, 32)
	})
	require.NoError(t, afterErr, "idem tiny limits claim after PersistCommitted release must succeed")
	require.NotEmpty(t, afterKey)
}

func (w *idemGateWorkload) StepLinearizableOp(t *testing.T, ctx context.Context, rng *sim.Rand, op int) {
	t.Helper()
	roll := rng.IntN(100)
	switch {
	case len(w.linKeys) == 0 || roll < 38:
		// Claim fresh key or collide with an existing key.
		var key string
		if len(w.linKeys) > 0 && rng.IntN(4) == 0 {
			key = w.linKeys[rng.IntN(len(w.linKeys))]
		} else {
			w.linSeq++
			key = fmt.Sprintf("lin-ik-%d-%d", w.seed, w.linSeq)
		}
		w.linSeq++
		runID := gateRunID(uint64(w.gc.clk.NowMS()), w.linSeq).RunID
		gotID, gotSt, err := w.callIdemClaim(ctx, key, runID, 8)
		require.NoError(t, err, "op %d IdemClaim(%s)", op, key)
		o, exists := w.oracle[key]
		if !exists {
			require.Equal(t, cluster.IdemClaimCreated, gotSt, "op %d fresh claim status", op)
			w.linKeys = append(w.linKeys, key)
			w.oracle[key] = &idemGateOracleEntry{status: cluster.IdemClaimExists, runID: runID}
		} else {
			require.Equal(t, o.status, gotSt, "op %d duplicate/tombstone claim status", op)
			require.Equal(t, o.runID, gotID, "op %d duplicate/tombstone runID", op)
		}
	case roll < 78:
		// LookupKey linearizability check.
		key := w.linKeys[rng.IntN(len(w.linKeys))]
		o := w.oracle[key]
		res, err := w.gc.client.LookupKey(ctx, record.GlobalKeyRef{Namespace: w.accountID, Key: key}, nil)
		require.NoError(t, err, "op %d LookupKey(%s)", op, key)
		switch o.status {
		case cluster.IdemClaimExists:
			require.Equal(t, record.TTLKeyExists, res.Status)
			require.Equal(t, o.runID, res.Value)
		case cluster.IdemClaimTombstone:
			require.Equal(t, record.TTLKeyTombstone, res.Status)
			require.Equal(t, o.runID, res.Value)
		default:
			require.Equal(t, record.TTLKeyNotFound, res.Status)
		}
	default:
		// Tombstone a key.
		key := w.linKeys[rng.IntN(len(w.linKeys))]
		o := w.oracle[key]
		err := w.callIdemTombstone(ctx, key, o.runID, 8)
		require.NoError(t, err, "op %d IdemTombstone(%s)", op, key)
		o.status = cluster.IdemClaimTombstone
	}
}

func (w *idemGateWorkload) VerifyLinearizabilityQuiescence(t *testing.T, _ context.Context) {
	t.Helper()
	tbl := w.gc.coord.Table()
	for _, key := range w.linKeys {
		o := w.oracle[key]
		sr, ok := tbl.RouteIdem(w.accountID, key)
		require.True(t, ok)
		for _, nid := range sr.InSync {
			gotID, gotSt := w.gc.nodes[nid].IdemStore(sr.ShardID).Lookup(w.accountID, key)
			require.Equal(t, o.status, gotSt, "idem %s node %s status mismatch", key, nid)
			require.Equal(t, o.runID, gotID, "idem %s node %s runID mismatch", key, nid)
		}
	}
}

func (w *idemGateWorkload) TrackedLiveKeys() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]string, 0, len(w.order))
	for _, k := range w.order {
		ent := w.entries[k]
		if ent.claimedAcked && !ent.tombAttempted && !ent.tombstonedAcked {
			out = append(out, k)
		}
	}
	return out
}

func (*idemGateWorkload) IsTransientErr(err error) bool { return isGateTransientErr(err) }

// -----------------------------------------------------------------------------
// 3. KV Engine Factory
// -----------------------------------------------------------------------------

type kvGateFactory struct{}

func (*kvGateFactory) Name() string                         { return "kv" }
func (*kvGateFactory) Kind() cluster.ShardKind              { return cluster.ShardKindKV }
func (*kvGateFactory) ShardIDs(tbl *cluster.Table) []uint32 { return tbl.KVShardIDs }

func (*kvGateFactory) ConfigureNode(opts *gateClusterOpts, numShards int) {
	opts.numKVShards = numShards
	opts.kvPebble = true
	opts.kvCacheBytes = 32 << 20
	opts.kvMinBlockCacheBytes = 4 << 20
	opts.kvMemTableBytes = 1 << 20
	opts.kvCommitPersistInterval = 30 * time.Millisecond
	opts.kvCommitPersistMinInterval = 5 * time.Millisecond
	opts.kvSweepInterval = 10 * time.Minute
}

func (*kvGateFactory) TinyLimitsConfig(opts *gateClusterOpts) {
	opts.numKVShards = 1
	opts.kvPebble = true
	opts.kvCacheBytes = 32 << 20
	opts.kvMinBlockCacheBytes = 4 << 20
	opts.kvMemTableBytes = 1 << 20
	opts.kvOverlayBytes = 6 << 10
	opts.kvOverlayPressureBytes = 3 << 10
	opts.kvCommitPersistInterval = 10 * time.Minute
	opts.kvCommitPersistMinInterval = 10 * time.Minute
	opts.kvSweepInterval = 10 * time.Minute
}

func (*kvGateFactory) ApplyTinyLimits(_ *testing.T, _ *cluster.Node, _ []uint32) {}

func (*kvGateFactory) NewWorkload(t *testing.T, gc *gateCluster, seed uint64) gateWorkload {
	t.Helper()
	var tenant [32]byte
	copy(tenant[:], fmt.Sprintf("kv-gate-tenant-%d", seed))
	return &kvGateWorkload{
		gc:      gc,
		seed:    seed,
		tenant:  tenant,
		entries: make(map[string]*kvGateEntry),
		oracle:  make(map[string]*kvGateOracleEntry),
	}
}

type kvGateEntry struct {
	name            string
	key             kvstore.Key
	kind            kvstore.Kind
	ackedPresent    bool
	ackedVal        []byte
	ackedVer        uint64
	ackedExp        int64
	ambiguous       []kvGateWrite
	deleteAttempted bool
	deletedAcked    bool
	// KindList state (used when kind == kvstore.KindList):
	listOrder       []string
	listAcked       map[string][]byte
	listAmbiguous   map[string][]byte
	listRemoved     map[string]bool
	listRemoveTried map[string]bool
	// listPushes lists every push and remove in the order the writer sent
	// it, acked or not.  the list expiry comes from the last one that
	// committed.
	listPushes []kvGateWrite
}

// kvGateWrite is one KVSet, KVListPush or KVListRemove.  id is empty for a
// KVSet.  a KVListRemove sends no expiry, which clears the list expiry.
type kvGateWrite struct {
	id     string
	val    []byte
	exp    int64
	remove bool
}

type kvGateOracleEntry struct {
	key       kvstore.Key
	kind      kvstore.Kind
	present   bool
	val       []byte
	ver       uint64
	maxVer    uint64
	listOrder []string
	listItems map[string][]byte
}

type kvGateWorkload struct {
	gc     *gateCluster
	seed   uint64
	tenant [32]byte

	mu      sync.Mutex
	order   []string
	entries map[string]*kvGateEntry
	baseExp int64

	linSeq  uint64
	linKeys []string
	oracle  map[string]*kvGateOracleEntry
}

// expAt returns a distinct absolute expiry for the write with sequence seq.
// the expiry is one day past the cluster clock when the workload starts, so
// no entry expires during a gate.
func (w *kvGateWorkload) expAt(seq uint64) int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.baseExp == 0 {
		w.baseExp = w.gc.clk.NowMS() + (24 * time.Hour).Milliseconds()
	}
	return w.baseExp + int64(seq)*100
}

// checkSetMeta fails the write when the reply does not describe the value and
// expiry that the writer sent.
func checkSetMeta(meta kvstore.Meta, val []byte, exp int64) error {
	if meta.ValueLen != uint32(len(val)) || meta.ExpiresAtMS != exp {
		return fmt.Errorf("kv set reply meta=%+v, want len=%d exp=%d", meta, len(val), exp)
	}
	return nil
}

func (w *kvGateWorkload) makeKVKey(name string) kvstore.Key {
	k, err := kvstore.NewKey(w.tenant, kvstore.KindValue, "gate", name)
	if err != nil {
		panic(err)
	}
	return k
}

func (w *kvGateWorkload) makeKVListKey(name string) kvstore.Key {
	k, err := kvstore.NewKey(w.tenant, kvstore.KindList, "gate", name)
	if err != nil {
		panic(err)
	}
	return k
}

func (w *kvGateWorkload) keyAndKind(name string) (kvstore.Key, kvstore.Kind) {
	if strings.HasPrefix(name, "l-") {
		return w.makeKVListKey(name), kvstore.KindList
	}
	return w.makeKVKey(name), kvstore.KindValue
}

// mixedPayloadSize selects small (64B), medium (4 KiB), or larger (32 KiB)
// payloads across both KindValue and KindList unless tiny-limits mode pins
// KVOverlayBytes to a small cap.
func (w *kvGateWorkload) mixedPayloadSize(seq uint64, requestedBytes int) int {
	if w.gc != nil && w.gc.opts.kvOverlayBytes > 0 {
		return requestedBytes
	}
	// Modulus 5 is coprime to the KindList selector (seq%3 == 0), so both
	// KindValue and KindList deterministically exercise 64B, 4 KiB, and 32 KiB.
	switch seq % 5 {
	case 0, 3:
		return 64
	case 1, 4:
		return 4 << 10
	default:
		return 32 << 10
	}
}

func (w *kvGateWorkload) peekAllKVList(ctx context.Context, k kvstore.Key) ([]kvstore.Item, error) {
	var all []kvstore.Item
	var minSeq uint64
	for {
		page, truncated, err := w.gc.client.KVListPeekPage(ctx, k, 256, minSeq, kvstore.NoMaxSeq)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if !truncated || len(page) == 0 {
			return all, nil
		}
		minSeq = page[len(page)-1].Seq + 1
	}
}

func (w *kvGateWorkload) Write(ctx context.Context, seq uint64, payloadBytes int) (string, gateWriteOutcome, error) {
	sz := w.mixedPayloadSize(seq, payloadBytes)
	if seq%3 == 0 && (w.gc == nil || w.gc.opts.kvOverlayBytes == 0) {
		name := fmt.Sprintf("l-%d-%d", w.seed, seq)
		k := w.makeKVListKey(name)
		itemID := fmt.Sprintf("it-%d", seq)
		val := gateDeterministicPayload(w.seed, seq, sz)
		exp := w.expAt(seq)
		_, err := w.gc.client.KVListPush(ctx, kvstore.PushReq{
			Key:         k,
			Item:        kvstore.Item{ID: itemID, Value: val},
			ExpiresAtMS: exp,
		})
		if err != nil {
			if errors.Is(err, kvstore.ErrOverlayFull) {
				return name, gateWriteRejected, err
			}
			if w.IsTransientErr(err) {
				return name, gateWriteAmbiguous, err
			}
			return name, gateWriteRejected, err
		}
		ent := &kvGateEntry{
			name:            name,
			key:             k,
			kind:            kvstore.KindList,
			ackedPresent:    true,
			listOrder:       []string{itemID},
			listAcked:       map[string][]byte{itemID: val},
			listAmbiguous:   make(map[string][]byte),
			listRemoved:     make(map[string]bool),
			listRemoveTried: make(map[string]bool),
			listPushes: []kvGateWrite{{
				id:  itemID,
				val: val,
				exp: exp,
			}},
		}
		w.mu.Lock()
		w.order = append(w.order, name)
		w.entries[name] = ent
		w.mu.Unlock()
		return name, gateWriteAcked, nil
	}

	name := fmt.Sprintf("k-%d-%d", w.seed, seq)
	k := w.makeKVKey(name)
	val := gateDeterministicPayload(w.seed, seq, sz)
	exp := w.expAt(seq)
	meta, err := w.gc.client.KVSet(ctx, kvstore.SetReq{
		Key:         k,
		Value:       val,
		ExpiresAtMS: exp,
	})
	if err != nil {
		if errors.Is(err, kvstore.ErrOverlayFull) {
			return name, gateWriteRejected, err
		}
		if w.IsTransientErr(err) {
			return name, gateWriteAmbiguous, err
		}
		return name, gateWriteRejected, err
	}
	if err := checkSetMeta(meta, val, exp); err != nil {
		return name, gateWriteRejected, err
	}
	ent := &kvGateEntry{
		name:         name,
		key:          k,
		kind:         kvstore.KindValue,
		ackedPresent: true,
		ackedVal:     val,
		ackedVer:     meta.Version,
		ackedExp:     exp,
	}
	w.mu.Lock()
	w.order = append(w.order, name)
	w.entries[name] = ent
	w.mu.Unlock()
	return name, gateWriteAcked, nil
}

func (w *kvGateWorkload) Update(ctx context.Context, key string, seq uint64, payloadBytes int) (gateWriteOutcome, error) {
	w.mu.Lock()
	ent, ok := w.entries[key]
	w.mu.Unlock()
	if !ok {
		return gateWriteRejected, kvstore.ErrNotFound
	}
	sz := w.mixedPayloadSize(seq+100_000, payloadBytes)
	val := gateDeterministicPayload(w.seed, seq+100_000, sz)
	exp := w.expAt(seq + 100_000)
	if ent.kind == kvstore.KindList {
		itemID := fmt.Sprintf("it-%d", seq+100_000)
		w.mu.Lock()
		ent.listPushes = append(ent.listPushes, kvGateWrite{
			id:  itemID,
			val: val,
			exp: exp,
		})
		w.mu.Unlock()
		_, err := w.gc.client.KVListPush(ctx, kvstore.PushReq{
			Key:         ent.key,
			Item:        kvstore.Item{ID: itemID, Value: val},
			ExpiresAtMS: exp,
		})
		if err != nil {
			if w.IsTransientErr(err) {
				w.mu.Lock()
				ent.listAmbiguous[itemID] = val
				w.mu.Unlock()
				return gateWriteAmbiguous, err
			}
			return gateWriteRejected, err
		}
		w.mu.Lock()
		ent.ackedPresent = true
		if _, exists := ent.listAcked[itemID]; !exists {
			ent.listOrder = append(ent.listOrder, itemID)
		}
		ent.listAcked[itemID] = val
		delete(ent.listAmbiguous, itemID)
		delete(ent.listRemoved, itemID)
		delete(ent.listRemoveTried, itemID)
		w.mu.Unlock()
		return gateWriteAcked, nil
	}
	meta, err := w.gc.client.KVSet(ctx, kvstore.SetReq{
		Key:         ent.key,
		Value:       val,
		ExpiresAtMS: exp,
	})
	if err != nil {
		if w.IsTransientErr(err) {
			w.mu.Lock()
			ent.ambiguous = append(ent.ambiguous, kvGateWrite{
				val: val,
				exp: exp,
			})
			w.mu.Unlock()
			return gateWriteAmbiguous, err
		}
		return gateWriteRejected, err
	}
	if err := checkSetMeta(meta, val, exp); err != nil {
		return gateWriteRejected, err
	}
	w.mu.Lock()
	ent.ackedPresent = true
	ent.ackedVal = val
	ent.ackedVer = meta.Version
	ent.ackedExp = exp
	ent.ambiguous = nil
	w.mu.Unlock()
	return gateWriteAcked, nil
}

func (w *kvGateWorkload) Delete(ctx context.Context, key string) (gateWriteOutcome, error) {
	w.mu.Lock()
	ent, ok := w.entries[key]
	if !ok {
		w.mu.Unlock()
		return gateWriteRejected, kvstore.ErrNotFound
	}
	if ent.kind == kvstore.KindList {
		var targetID string
		remaining := 0
		for _, id := range ent.listOrder {
			if _, acked := ent.listAcked[id]; acked && !ent.listRemoveTried[id] {
				if targetID == "" {
					targetID = id
				} else {
					remaining++
				}
			}
		}
		if targetID == "" {
			ent.deleteAttempted = true
			w.mu.Unlock()
			return gateWriteRejected, kvstore.ErrNotFound
		}
		ent.listRemoveTried[targetID] = true
		ent.listPushes = append(ent.listPushes, kvGateWrite{
			id:     targetID,
			remove: true,
		})
		if remaining == 0 {
			ent.deleteAttempted = true
		}
		k := ent.key
		w.mu.Unlock()

		err := w.gc.client.KVListRemove(ctx, kvstore.RemoveReq{
			Key: k,
			IDs: []string{targetID},
		})
		if err != nil {
			if w.IsTransientErr(err) {
				return gateWriteAmbiguous, err
			}
			return gateWriteRejected, err
		}
		w.mu.Lock()
		delete(ent.listAcked, targetID)
		ent.listRemoved[targetID] = true
		if len(ent.listAcked) == 0 && len(ent.listAmbiguous) == 0 {
			ent.deletedAcked = true
			ent.ackedPresent = false
		}
		w.mu.Unlock()
		return gateWriteAcked, nil
	}
	ent.deleteAttempted = true
	k := ent.key
	w.mu.Unlock()

	err := w.gc.client.KVDelete(ctx, kvstore.DeleteReq{Key: k})
	if err != nil {
		if w.IsTransientErr(err) {
			return gateWriteAmbiguous, err
		}
		return gateWriteRejected, err
	}
	w.mu.Lock()
	ent.deletedAcked = true
	ent.ackedPresent = false
	w.mu.Unlock()
	return gateWriteAcked, nil
}

func (w *kvGateWorkload) WriteDirectPrimary(ctx context.Context, primaryNode *cluster.Node, shardID uint32, seq uint64) (string, error) {
	name := fmt.Sprintf("k-direct-%d-%d", w.seed, seq)
	k := w.makeKVKey(name)
	val := gateDeterministicPayload(w.seed, seq, 128)
	kvTbl := primaryNode.KVGroup(shardID).TableForKey(w.gc.coord.Table(), k)
	if kvTbl == nil {
		return name, fmt.Errorf("kv shard %d missing partition table for key %s", shardID, name)
	}
	_, err := kvTbl.Set(ctx, kvstore.SetReq{
		Key:   k,
		Value: val,
		TTL:   24 * time.Hour,
	})
	return name, err
}

func (w *kvGateWorkload) Read(ctx context.Context, key string) (gateReadResult, error) {
	k, kind := w.keyAndKind(key)
	if kind == kvstore.KindList {
		items, err := w.peekAllKVList(ctx, k)
		if err != nil {
			return gateReadResult{}, err
		}
		var prevSeq uint64
		for _, it := range items {
			if it.Seq <= prevSeq {
				return gateReadResult{}, fmt.Errorf("kv list %s non-monotonic seq %d <= %d", key, it.Seq, prevSeq)
			}
			prevSeq = it.Seq
		}
		if len(items) == 0 {
			return gateReadResult{Present: false}, nil
		}
		return gateReadResult{Present: true, Payload: items[0].Value}, nil
	}
	_, val, err := w.gc.client.KVGet(ctx, k)
	if errors.Is(err, kvstore.ErrNotFound) {
		return gateReadResult{Present: false}, nil
	}
	if err != nil {
		return gateReadResult{}, err
	}
	return gateReadResult{Present: true, Payload: val}, nil
}

func (w *kvGateWorkload) ReadReplica(ctx context.Context, n *cluster.Node, shardID uint32, key string) (gateReadResult, error) {
	k, kind := w.keyAndKind(key)
	// Require a completed read after quiescence: never mask a blocked read
	// timeout (e.g. from a leaked uncommitted overlay) as successful absence.
	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	kvTbl := n.KVGroup(shardID).TableForKey(w.gc.coord.Table(), k)
	if kvTbl == nil {
		return gateReadResult{}, fmt.Errorf("kv shard %d missing partition table for key %s", shardID, key)
	}
	if kind == kvstore.KindList {
		items, err := kvTbl.Peek(readCtx, k, 256, kvstore.NoMaxSeq)
		if err != nil {
			return gateReadResult{}, err
		}
		if len(items) == 0 {
			return gateReadResult{Present: false}, nil
		}
		return gateReadResult{Present: true, Payload: items[0].Value}, nil
	}
	_, val, err := kvTbl.Get(readCtx, k, nil)
	if errors.Is(err, kvstore.ErrNotFound) {
		return gateReadResult{Present: false}, nil
	}
	if err != nil {
		return gateReadResult{}, err
	}
	return gateReadResult{Present: true, Payload: val}, nil
}

func (w *kvGateWorkload) VerifyState(t *testing.T, ctx context.Context, stage string, runWithClock func(func())) {
	t.Helper()
	w.mu.Lock()
	keys := slices.Clone(w.order)
	w.mu.Unlock()
	for _, name := range keys {
		w.mu.Lock()
		ent := w.entries[name]
		kind := ent.kind
		key := ent.key
		deletedAcked := ent.deletedAcked
		deleteAttempted := ent.deleteAttempted
		ackedVal := ent.ackedVal
		ackedVer := ent.ackedVer
		ackedExp := ent.ackedExp
		ambiguous := slices.Clone(ent.ambiguous)
		listPushes := slices.Clone(ent.listPushes)
		var listAcked, listAmbiguous map[string][]byte
		var listRemoved, listRemoveTried map[string]bool
		if kind == kvstore.KindList {
			listAcked = make(map[string][]byte, len(ent.listAcked))
			for id, v := range ent.listAcked {
				listAcked[id] = v
			}
			listAmbiguous = make(map[string][]byte, len(ent.listAmbiguous))
			for id, v := range ent.listAmbiguous {
				listAmbiguous[id] = v
			}
			listRemoved = make(map[string]bool, len(ent.listRemoved))
			for id, v := range ent.listRemoved {
				listRemoved[id] = v
			}
			listRemoveTried = make(map[string]bool, len(ent.listRemoveTried))
			for id, v := range ent.listRemoveTried {
				listRemoveTried[id] = v
			}
		}
		w.mu.Unlock()

		if kind == kvstore.KindList {
			var items []kvstore.Item
			var err error
			runWithClock(func() {
				opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				items, err = w.peekAllKVList(opCtx, key)
			})
			require.NoError(t, err, "%s: KVListPeek(%s)", stage, name)
			var prevSeq uint64
			gotByID := make(map[string][]byte, len(items))
			for _, it := range items {
				require.Greater(t, it.Seq, prevSeq, "%s: kv list %s seq not strictly ascending", stage, name)
				prevSeq = it.Seq
				_, dup := gotByID[it.ID]
				require.False(t, dup, "%s: kv list %s duplicate item %s", stage, name, it.ID)
				gotByID[it.ID] = it.Value
			}
			if deletedAcked {
				require.Empty(t, items, "%s: removed kv list %s resurrected", stage, name)
				continue
			}
			for id, wantVal := range listAcked {
				if listRemoveTried[id] {
					continue
				}
				gotVal, ok := gotByID[id]
				require.True(t, ok, "%s: acked kv list item %s/%s lost", stage, name, id)
				require.Equal(t, wantVal, gotVal, "%s: acked kv list item %s/%s value mismatch", stage, name, id)
			}
			for id := range listRemoved {
				_, ok := gotByID[id]
				require.False(t, ok, "%s: removed kv list item %s/%s resurrected", stage, name, id)
			}
			for _, it := range items {
				if wantVal, ok := listAcked[it.ID]; ok {
					require.Equal(t, wantVal, it.Value, "%s: kv list item %s/%s payload mismatch", stage, name, it.ID)
					continue
				}
				if wantVal, ok := listAmbiguous[it.ID]; ok {
					require.Equal(t, wantVal, it.Value, "%s: ambiguous kv list item %s/%s payload mismatch", stage, name, it.ID)
					continue
				}
				t.Fatalf("%s: kv list %s returned unexpected phantom item %s", stage, name, it.ID)
			}
			w.verifyListStat(t, ctx, stage, name, key, items, listPushes, listAcked, listRemoved, runWithClock)
			continue
		}

		var meta kvstore.Meta
		var val []byte
		var err error
		runWithClock(func() {
			opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			meta, val, err = w.gc.client.KVGet(opCtx, key)
		})
		if deletedAcked {
			require.ErrorIs(t, err, kvstore.ErrNotFound, "%s: deleted kv key %s resurrected", stage, name)
			continue
		}
		if deleteAttempted && errors.Is(err, kvstore.ErrNotFound) {
			continue
		}
		require.NoError(t, err, "%s: acked kv key %s lost", stage, name)
		require.Equal(t, uint32(len(val)), meta.ValueLen, "%s: kv key %s ValueLen", stage, name)
		if bytes.Equal(val, ackedVal) {
			require.Equal(t, ackedVer, meta.Version, "%s: kv key %s version", stage, name)
			require.Equal(t, ackedExp, meta.ExpiresAtMS, "%s: kv key %s expiry", stage, name)
			continue
		}
		j := slices.IndexFunc(ambiguous, func(u kvGateWrite) bool { return bytes.Equal(u.val, val) })
		require.GreaterOrEqual(t, j, 0, "%s: kv key %s value matches no acked or unacked write", stage, name)
		// each committed overwrite raises the version by one.  any unacked
		// write before index j can be missing from the WAL.
		require.Greater(t, meta.Version, ackedVer, "%s: kv key %s version", stage, name)
		require.LessOrEqual(t, meta.Version, ackedVer+uint64(j)+1, "%s: kv key %s version", stage, name)
		require.Equal(t, ambiguous[j].exp, meta.ExpiresAtMS, "%s: kv key %s expiry", stage, name)
	}
}

// verifyListStat checks KVListStat against the items a peek returned.  the
// list expiry must come from the last push or remove that committed.  a push
// committed if it was acked or if its item is in the list, because the writer
// removes only acked items and never reuses an item ID.  a remove committed if
// its item is not in the list.
func (w *kvGateWorkload) verifyListStat(t *testing.T, ctx context.Context, stage, name string, key kvstore.Key,
	items []kvstore.Item, pushes []kvGateWrite, acked map[string][]byte, removed map[string]bool, runWithClock func(func()),
) {
	t.Helper()
	if len(items) == 0 {
		return
	}
	var st kvstore.ListStat
	var err error
	runWithClock(func() {
		opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		st, err = w.gc.client.KVListStat(opCtx, key)
	})
	require.NoError(t, err, "%s: KVListStat(%s)", stage, name)
	var totalBytes uint64
	present := make(map[string]bool, len(items))
	for _, it := range items {
		totalBytes += uint64(len(it.Value))
		present[it.ID] = true
	}
	require.Equal(t, uint32(len(items)), st.Count, "%s: kv list %s stat count", stage, name)
	require.Equal(t, totalBytes, st.Bytes, "%s: kv list %s stat bytes", stage, name)
	require.GreaterOrEqual(t, st.LastSeq, items[len(items)-1].Seq, "%s: kv list %s stat last seq", stage, name)
	wantExp := int64(-1)
	for _, p := range pushes {
		_, ok := acked[p.id]
		switch {
		case p.remove && !present[p.id]:
			wantExp = 0
		case !p.remove && (ok || removed[p.id] || present[p.id]):
			wantExp = p.exp
		}
	}
	require.Equal(t, wantExp, st.ExpiresAtMS, "%s: kv list %s stat expiry", stage, name)
}

func (w *kvGateWorkload) VerifyReplicaParity(t *testing.T, ctx context.Context, stage string) {
	t.Helper()
	tbl := w.gc.coord.Table()
	w.mu.Lock()
	keys := slices.Clone(w.order)
	w.mu.Unlock()
	for _, name := range keys {
		w.mu.Lock()
		ent := w.entries[name]
		w.mu.Unlock()
		sr, ok := tbl.RouteKVKey(ent.key)
		require.True(t, ok, "%s: RouteKV(%s)", stage, name)
		pTbl := w.gc.nodes[sr.Primary].KVGroup(sr.ShardID).TableForKey(tbl, ent.key)
		require.NotNil(t, pTbl, "%s: primary partition table missing(%s)", stage, name)
		if ent.kind == kvstore.KindList {
			pItems, pErr := pTbl.Peek(ctx, ent.key, 0, kvstore.NoMaxSeq)
			require.NoError(t, pErr, "%s: parity KVListPeek primary(%s)", stage, name)
			for _, peer := range sr.InSync {
				if peer == sr.Primary {
					continue
				}
				fTbl := w.gc.nodes[peer].KVGroup(sr.ShardID).TableForKey(tbl, ent.key)
				require.NotNil(t, fTbl, "%s: peer %s partition table missing(%s)", stage, peer, name)
				fItems, fErr := fTbl.Peek(ctx, ent.key, 0, kvstore.NoMaxSeq)
				require.NoError(t, fErr, "%s: parity KVListPeek(%s) peer=%s", stage, name, peer)
				require.Equal(t, pItems, fItems, "%s: parity KV list items(%s) peer=%s", stage, name, peer)
			}
			continue
		}
		pMeta, pVal, pErr := pTbl.Get(ctx, ent.key, nil)
		for _, peer := range sr.InSync {
			if peer == sr.Primary {
				continue
			}
			fTbl := w.gc.nodes[peer].KVGroup(sr.ShardID).TableForKey(tbl, ent.key)
			require.NotNil(t, fTbl, "%s: peer %s partition table missing(%s)", stage, peer, name)
			fMeta, fVal, fErr := fTbl.Get(ctx, ent.key, nil)
			if errors.Is(pErr, kvstore.ErrNotFound) {
				require.ErrorIs(t, fErr, kvstore.ErrNotFound, "%s: parity KVGet(%s) peer=%s", stage, name, peer)
				continue
			}
			require.NoError(t, pErr)
			require.NoError(t, fErr, "%s: parity KVGet(%s) peer=%s", stage, name, peer)
			require.Equal(t, pMeta.Version, fMeta.Version, "%s: parity KV version(%s) peer=%s", stage, name, peer)
			require.Equal(t, pVal, fVal, "%s: parity KV value(%s) peer=%s", stage, name, peer)
		}
	}
}

func (w *kvGateWorkload) FlushForReclaim(_ context.Context, n *cluster.Node, _ uint32) {
	_ = n.PersistKVCommitsNow()
}

func (w *kvGateWorkload) DrainAllReplicas(t *testing.T, _ context.Context, stage string, _ func(func())) {
	t.Helper()
	tbl := w.gc.coord.Table()
	for _, sid := range tbl.KVShardIDs {
		sr, _ := tbl.Shard(sid)
		want := w.gc.nodes[sr.Primary].KVShard(sid).CommittedLSN()
		waitUntil(t, 5*time.Second, stage+": kv replicas persist+apply", func() bool {
			w.gc.advanceClock(2 * time.Millisecond)
			for _, nid := range sr.InSync {
				n := w.gc.nodes[nid]
				if n == nil {
					return false
				}
				_ = n.PersistKVCommitsNow()
				kvs := n.KVShard(sid)
				if kvs == nil || kvs.CommittedLSN() < want || kvs.EngineAppliedLSN() < want || kvs.HasPendingApply() {
					return false
				}
			}
			return true
		})
	}
}

func (w *kvGateWorkload) ExerciseTinyLimits(t *testing.T, ctx context.Context, runWithClock func(func())) {
	t.Helper()
	// Use a 0-retry client so ErrOverlayFull surfaces immediately without
	// client retry masking backpressure.
	seeds := make([]string, 0, len(w.gc.nodeOrder))
	for _, id := range w.gc.nodeOrder {
		seeds = append(seeds, w.gc.nodeSpecs[id].Addr)
	}
	noRetryClient, err := cluster.NewClient(cluster.ClientConfig{
		Transport:    w.gc.mt.Client("kv-tiny-noretry"),
		Seeds:        seeds,
		Clock:        w.gc.clk,
		MaxRetries:   0,
		RetryBackoff: time.Millisecond,
	})
	require.NoError(t, err)

	// With KVOverlayBytes=6 KiB and 2 KiB payloads (and background persist
	// paused at 10m), 2-3 writes fill the overlay and the next rejects with
	// ErrOverlayFull.
	var seq uint64 = 1
	var rejected bool
	for i := range 8 {
		seq++
		name := fmt.Sprintf("kv-tiny-%d", seq)
		k := w.makeKVKey(name)
		val := gateDeterministicPayload(w.seed, seq, 2<<10)
		exp := w.expAt(seq)
		var meta kvstore.Meta
		var setErr error
		runWithClock(func() {
			opCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			meta, setErr = noRetryClient.KVSet(opCtx, kvstore.SetReq{
				Key:         k,
				Value:       val,
				ExpiresAtMS: exp,
			})
		})
		if setErr != nil {
			require.ErrorIs(t, setErr, kvstore.ErrOverlayFull, "kv tiny limits write %d expected ErrOverlayFull, got %v", i, setErr)
			rejected = true
			break
		}
		require.NoError(t, checkSetMeta(meta, val, exp), "kv tiny limits write %d", i)
		w.mu.Lock()
		w.order = append(w.order, name)
		w.entries[name] = &kvGateEntry{
			name:         name,
			key:          k,
			ackedPresent: true,
			ackedVal:     val,
			ackedVer:     meta.Version,
			ackedExp:     exp,
		}
		w.mu.Unlock()
	}
	require.True(t, rejected, "kv tiny limits must reject with ErrOverlayFull when overlay fills")

	// Release: persist commits + drain engine apply across all nodes.
	w.DrainAllReplicas(t, ctx, "kv tiny limits release", runWithClock)

	// Verify overlay dropped to 0 and subsequent write succeeds cleanly.
	sid := w.gc.coord.Table().KVShardIDs[0]
	sr, _ := w.gc.coord.Table().Shard(sid)
	require.Zero(t, w.gc.nodes[sr.Primary].KVGroup(sid).OverlayBytes(), "kv overlay must drain to 0 after persist+apply")

	seq++
	var afterKey string
	var afterErr error
	runWithClock(func() {
		opCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		afterKey, _, afterErr = w.Write(opCtx, seq, 2<<10)
	})
	require.NoError(t, afterErr, "kv tiny limits write after overlay release must succeed")
	require.NotEmpty(t, afterKey)
}

func (w *kvGateWorkload) StepLinearizableOp(t *testing.T, ctx context.Context, rng *sim.Rand, op int) {
	t.Helper()
	roll := rng.IntN(100)
	switch {
	case len(w.linKeys) == 0 || roll < 30:
		w.linSeq++
		sz := w.mixedPayloadSize(w.linSeq, 96)
		val := gateDeterministicPayload(w.seed, w.linSeq, sz)
		if w.linSeq%3 == 0 {
			name := fmt.Sprintf("lin-l-%d-%d", w.seed, w.linSeq)
			k := w.makeKVListKey(name)
			itemID := fmt.Sprintf("it-%d", w.linSeq)
			pushed, err := w.gc.client.KVListPush(ctx, kvstore.PushReq{
				Key:  k,
				Item: kvstore.Item{ID: itemID, Value: val},
				TTL:  24 * time.Hour,
			})
			require.NoError(t, err, "op %d KVListPush create", op)
			require.True(t, pushed, "op %d KVListPush create pushed", op)
			w.linKeys = append(w.linKeys, name)
			w.oracle[name] = &kvGateOracleEntry{
				key:       k,
				kind:      kvstore.KindList,
				present:   true,
				listOrder: []string{itemID},
				listItems: map[string][]byte{itemID: val},
			}
			return
		}
		name := fmt.Sprintf("lin-kv-%d-%d", w.seed, w.linSeq)
		k := w.makeKVKey(name)
		meta, err := w.gc.client.KVSet(ctx, kvstore.SetReq{
			Key:      k,
			Value:    val,
			Expected: new(uint64(0)),
			TTL:      24 * time.Hour,
		})
		require.NoError(t, err, "op %d KVSet create", op)
		require.NotZero(t, meta.Version)
		w.linKeys = append(w.linKeys, name)
		w.oracle[name] = &kvGateOracleEntry{key: k, kind: kvstore.KindValue, present: true, val: val, ver: meta.Version, maxVer: meta.Version}
	case roll < 60:
		name := w.linKeys[rng.IntN(len(w.linKeys))]
		o := w.oracle[name]
		w.linSeq++
		sz := w.mixedPayloadSize(w.linSeq, 96)
		val := gateDeterministicPayload(w.seed, w.linSeq, sz)
		if o.kind == kvstore.KindList {
			itemID := fmt.Sprintf("it-%d", w.linSeq)
			pushed, err := w.gc.client.KVListPush(ctx, kvstore.PushReq{
				Key:  o.key,
				Item: kvstore.Item{ID: itemID, Value: val},
				TTL:  24 * time.Hour,
			})
			require.NoError(t, err, "op %d KVListPush append", op)
			require.True(t, pushed, "op %d KVListPush append pushed", op)
			o.present = true
			o.listOrder = append(o.listOrder, itemID)
			o.listItems[itemID] = val
			return
		}
		expected := uint64(0)
		if o.present {
			expected = o.ver
		}
		meta, err := w.gc.client.KVSet(ctx, kvstore.SetReq{
			Key:      o.key,
			Value:    val,
			Expected: new(expected),
			TTL:      24 * time.Hour,
		})
		require.NoError(t, err, "op %d KVSet CAS", op)
		require.Greater(t, meta.Version, o.maxVer, "op %d version must strictly advance", op)
		o.present = true
		o.val = val
		o.ver = meta.Version
		o.maxVer = meta.Version
	case roll < 86:
		name := w.linKeys[rng.IntN(len(w.linKeys))]
		o := w.oracle[name]
		if o.kind == kvstore.KindList {
			items, err := w.peekAllKVList(ctx, o.key)
			require.NoError(t, err, "op %d KVListPeek", op)
			require.Len(t, items, len(o.listOrder), "op %d KVListPeek count", op)
			var prevSeq uint64
			for i, it := range items {
				require.Greater(t, it.Seq, prevSeq, "op %d KVListPeek monotonic seq", op)
				prevSeq = it.Seq
				wantID := o.listOrder[i]
				require.Equal(t, wantID, it.ID, "op %d KVListPeek item[%d] ID", op, i)
				require.Equal(t, o.listItems[wantID], it.Value, "op %d KVListPeek item[%d] value", op, i)
			}
			return
		}
		meta, val, err := w.gc.client.KVGet(ctx, o.key)
		if !o.present {
			require.ErrorIs(t, err, kvstore.ErrNotFound, "op %d KVGet deleted", op)
		} else {
			require.NoError(t, err, "op %d KVGet live", op)
			require.Equal(t, o.ver, meta.Version)
			require.Equal(t, o.val, val)
		}
	default:
		name := w.linKeys[rng.IntN(len(w.linKeys))]
		o := w.oracle[name]
		if o.kind == kvstore.KindList {
			if len(o.listOrder) == 0 {
				return
			}
			rmID := o.listOrder[0]
			err := w.gc.client.KVListRemove(ctx, kvstore.RemoveReq{
				Key: o.key,
				IDs: []string{rmID},
			})
			require.NoError(t, err, "op %d KVListRemove", op)
			o.listOrder = o.listOrder[1:]
			delete(o.listItems, rmID)
			o.present = len(o.listOrder) > 0
			return
		}
		err := w.gc.client.KVDelete(ctx, kvstore.DeleteReq{Key: o.key})
		require.NoError(t, err, "op %d KVDelete", op)
		o.present = false
		o.val = nil
		o.ver = 0
	}
}

func (w *kvGateWorkload) VerifyLinearizabilityQuiescence(t *testing.T, ctx context.Context) {
	t.Helper()
	w.DrainAllReplicas(t, ctx, "kv lin quiescence", func(fn func()) { fn() })
	tbl := w.gc.coord.Table()
	for _, name := range w.linKeys {
		o := w.oracle[name]
		sr, ok := tbl.RouteKVKey(o.key)
		require.True(t, ok)
		for _, nid := range sr.InSync {
			kvTbl := w.gc.nodes[nid].KVGroup(sr.ShardID).TableForKey(tbl, o.key)
			require.NotNil(t, kvTbl, "kv %s node %s partition table missing", name, nid)
			if o.kind == kvstore.KindList {
				items, err := kvTbl.Peek(ctx, o.key, 0, kvstore.NoMaxSeq)
				require.NoError(t, err, "kv list %s node %s Peek", name, nid)
				require.Len(t, items, len(o.listOrder), "kv list %s node %s count", name, nid)
				for i, it := range items {
					wantID := o.listOrder[i]
					require.Equal(t, wantID, it.ID, "kv list %s node %s item[%d] ID", name, nid, i)
					require.Equal(t, o.listItems[wantID], it.Value, "kv list %s node %s item[%d] val", name, nid, i)
				}
				continue
			}
			meta, val, err := kvTbl.Get(ctx, o.key, nil)
			if !o.present {
				require.ErrorIs(t, err, kvstore.ErrNotFound, "kv %s node %s expected absent", name, nid)
			} else {
				require.NoError(t, err, "kv %s node %s expected present", name, nid)
				require.Equal(t, o.ver, meta.Version)
				require.Equal(t, o.val, val)
			}
		}
	}
}

func (w *kvGateWorkload) TrackedLiveKeys() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]string, 0, len(w.order))
	for _, k := range w.order {
		ent := w.entries[k]
		if ent.deleteAttempted || ent.deletedAcked {
			continue
		}
		if ent.kind == kvstore.KindList {
			hasLiveItem := false
			for id := range ent.listAcked {
				if !ent.listRemoveTried[id] {
					hasLiveItem = true
					break
				}
			}
			if hasLiveItem {
				out = append(out, k)
			}
			continue
		}
		if ent.ackedPresent {
			out = append(out, k)
		}
	}
	return out
}

func (*kvGateWorkload) IsTransientErr(err error) bool { return isGateTransientErr(err) }

// -----------------------------------------------------------------------------
// 4. Queue Engine Factory
// -----------------------------------------------------------------------------

type queueGateFactory struct{}

func (*queueGateFactory) Name() string                         { return "queue" }
func (*queueGateFactory) Kind() cluster.ShardKind              { return cluster.ShardKindQueue }
func (*queueGateFactory) ShardIDs(tbl *cluster.Table) []uint32 { return tbl.QueueShardIDs }

func (*queueGateFactory) ConfigureNode(opts *gateClusterOpts, numShards int) {
	opts.numQueueShards = numShards
	opts.queuePebble = true
	opts.kvCacheBytes = 32 << 20
	opts.kvMinBlockCacheBytes = 4 << 20
	opts.queueColdIndexMemTable = 1 << 20
	opts.kvCommitPersistInterval = 30 * time.Millisecond
	opts.kvCommitPersistMinInterval = 5 * time.Millisecond
	opts.queueMaintInterval = 500 * time.Millisecond
}

func (*queueGateFactory) TinyLimitsConfig(opts *gateClusterOpts) {
	opts.numQueueShards = 1
	opts.queuePebble = true
	opts.kvCacheBytes = 32 << 20
	opts.kvMinBlockCacheBytes = 4 << 20
	opts.queueColdIndexMemTable = 1 << 20
	opts.queueOverlayBytes = 10 << 10
	opts.queueOverlayPressureBytes = 5 << 10
	opts.kvCommitPersistInterval = 30 * time.Millisecond
	opts.kvCommitPersistMinInterval = 5 * time.Millisecond
	opts.queueMaintInterval = 500 * time.Millisecond
}

func (*queueGateFactory) ApplyTinyLimits(_ *testing.T, _ *cluster.Node, _ []uint32) {}

func (*queueGateFactory) NewWorkload(t *testing.T, gc *gateCluster, seed uint64) gateWorkload {
	t.Helper()
	return &queueGateWorkload{
		gc:        gc,
		seed:      seed,
		entries:   make(map[string]*queueGateEntry),
		oracle:    make(map[string]*queueGateOracleEntry),
		byItemKey: make(map[stqueue.ItemKey]*queueGateOracleEntry),
		linTombs:  make(map[uint32][]stqueue.ItemKey),
	}
}

// linShard returns the queue shard that owns the scope of ptr.
func (w *queueGateWorkload) linShard(t *testing.T, ptr stqueue.PointerKey) uint32 {
	t.Helper()
	sr, ok := w.gc.coord.Table().RouteQueueGroup(ptr.Scope.L4)
	require.True(t, ok, "queue scope has no shard")
	return sr.ShardID
}

func (w *queueGateWorkload) dropLinTomb(sid uint32, key stqueue.ItemKey) {
	w.linTombs[sid] = slices.DeleteFunc(w.linTombs[sid], func(k stqueue.ItemKey) bool { return k == key })
}

// addLinTomb moves the item to the newest position because a second cancel
// raises the LSN of the existing item tombstone.
func (w *queueGateWorkload) addLinTomb(t *testing.T, o *queueGateOracleEntry) {
	t.Helper()
	sid := w.linShard(t, o.ptr)
	w.dropLinTomb(sid, o.itemKey)
	w.linTombs[sid] = append(w.linTombs[sid], o.itemKey)
}

// tombGCd reports whether tombstone GC on the current primary removed the
// item tombstone of o.  the primary accepts a re-enqueue of a canceled item
// only in that case.
func (w *queueGateWorkload) tombGCd(t *testing.T, o *queueGateOracleEntry) bool {
	t.Helper()
	sr, ok := w.gc.coord.Table().RouteQueueGroup(o.ptr.Scope.L4)
	require.True(t, ok, "queue scope has no shard")
	tombs := w.linTombs[sr.ShardID]
	got := w.gc.nodes[sr.Primary].QueueGroup(sr.ShardID).GroupStats().CanceledItems
	require.LessOrEqual(t, got, int64(len(tombs)),
		"shard %d primary %s has item tombstones that no cancel created", sr.ShardID, sr.Primary)
	idx := slices.Index(tombs, o.itemKey)
	require.GreaterOrEqual(t, idx, 0, "canceled item %s has no expected tombstone", o.key)
	return idx < len(tombs)-int(got)
}

type queueGateEntry struct {
	key             string
	itemKey         stqueue.ItemKey
	ptr             stqueue.PointerKey
	groupID         [16]byte
	payload         []byte
	ackedEnqueued   bool
	cancelAttempted bool
	canceledAcked   bool
}

type queueGateOracleEntry struct {
	key        string
	itemKey    stqueue.ItemKey
	ptr        stqueue.PointerKey
	groupID    [16]byte
	payload    []byte
	present    bool
	claimed    bool
	leaseToken uint64
	clientID   string
	canceled   bool
	acked      bool
}

type queueGateWorkload struct {
	gc   *gateCluster
	seed uint64

	mu      sync.Mutex
	order   []string
	entries map[string]*queueGateEntry

	linSeq    uint64
	linKeys   []string
	oracle    map[string]*queueGateOracleEntry
	byItemKey map[stqueue.ItemKey]*queueGateOracleEntry
	// linTombs lists, oldest cancel first, the item tombstones that the
	// linearizable phase expects on each queue shard.  only this phase writes
	// to its cluster.  tombstone GC drops every item tombstone below an LSN, so
	// a primary that reports d fewer CanceledItems has lost the d oldest.
	linTombs    map[uint32][]stqueue.ItemKey
	claimCount  int
	ackCount    int
	tombGCSeen  int
	tombGCRace  int
	cancelReEnq int
}

func (w *queueGateWorkload) makePointer(seq uint64) (stqueue.PointerKey, [16]byte) {
	var scope stqueue.ScopePath
	binary.LittleEndian.PutUint64(scope.L1[0:8], w.seed)
	binary.LittleEndian.PutUint64(scope.L2[0:8], 1)
	binary.LittleEndian.PutUint64(scope.L3[0:8], 1)
	binary.LittleEndian.PutUint64(scope.L4[0:8], seq%16+1)
	binary.LittleEndian.PutUint64(scope.L4[8:16], w.seed)
	var groupID [16]byte
	binary.LittleEndian.PutUint64(groupID[0:8], w.seed)
	binary.LittleEndian.PutUint64(groupID[8:16], seq)
	ptr := stqueue.PointerKey{
		Scope:     scope,
		BucketVer: 1,
		BucketID:  1,
		KeyHash:   seq%32 + 1,
	}
	return ptr, groupID
}

func (w *queueGateWorkload) Write(ctx context.Context, seq uint64, payloadBytes int) (string, gateWriteOutcome, error) {
	key := fmt.Sprintf("qi-%d-%d", w.seed, seq)
	ptr, groupID := w.makePointer(seq)
	payload := gateDeterministicPayload(w.seed, seq, payloadBytes)
	req := stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte(key),
		GroupID: groupID,
		AtMS:    w.gc.clk.NowMS() + 60_000,
		Payload: payload,
	}
	resp, err := w.gc.client.QueueEnqueue(ctx, req)
	if err != nil {
		if errors.Is(err, stqueue.ErrOverlayFull) || errors.Is(err, stqueue.ErrArenaFull) {
			return key, gateWriteRejected, err
		}
		if w.IsTransientErr(err) {
			return key, gateWriteAmbiguous, err
		}
		return key, gateWriteRejected, err
	}
	ent := &queueGateEntry{
		key:           key,
		itemKey:       resp.ItemIDHash,
		ptr:           ptr,
		groupID:       groupID,
		payload:       payload,
		ackedEnqueued: true,
	}
	w.mu.Lock()
	w.order = append(w.order, key)
	w.entries[key] = ent
	w.mu.Unlock()
	return key, gateWriteAcked, nil
}

func (w *queueGateWorkload) Update(ctx context.Context, key string, seq uint64, payloadBytes int) (gateWriteOutcome, error) {
	// Alternate between duplicate-enqueue deduplication checks and full
	// Enqueue -> QueueClaimBatch -> QueueAckLease lifecycle roundtrips so
	// lease claim/ack durability and non-resurrection are exercised across
	// every chaos and power-loss gate.
	if seq%2 == 0 {
		if payloadBytes <= 0 {
			payloadBytes = 128
		}
		claimKey := fmt.Sprintf("qi-claim-%d-%d", w.seed, seq)
		ptr, groupID := w.makePointer(seq)
		// Dedicated KeyHash ensures QueueClaimBatch only claims this item.
		ptr.KeyHash = (uint64(1) << 62) | seq
		payload := gateDeterministicPayload(w.seed, seq+500_000, payloadBytes)
		enqResp, err := w.gc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(claimKey),
			GroupID: groupID,
			AtMS:    w.gc.clk.NowMS() - 1_000,
			Payload: payload,
		})
		if err != nil {
			if errors.Is(err, stqueue.ErrOverlayFull) || errors.Is(err, stqueue.ErrArenaFull) {
				return gateWriteRejected, err
			}
			if w.IsTransientErr(err) {
				return gateWriteAmbiguous, err
			}
			return gateWriteRejected, err
		}
		ent := &queueGateEntry{
			key:             claimKey,
			itemKey:         enqResp.ItemIDHash,
			ptr:             ptr,
			groupID:         groupID,
			payload:         payload,
			ackedEnqueued:   true,
			cancelAttempted: true, // item is immediately being claimed+acked
		}
		w.mu.Lock()
		w.order = append(w.order, claimKey)
		w.entries[claimKey] = ent
		w.mu.Unlock()

		clResp, clErr := w.gc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   1,
			LeaseTTLMS: 3_600_000,
			ClientID:   "gate-claim-worker",
		})
		if clErr != nil {
			if w.IsTransientErr(clErr) {
				return gateWriteAmbiguous, clErr
			}
			return gateWriteRejected, clErr
		}
		if len(clResp.Items) != 1 || clResp.Items[0].ItemIDHash != enqResp.ItemIDHash {
			return gateWriteRejected, fmt.Errorf("QueueClaimBatch(%s) returned %d items (want 1 matching %x)",
				claimKey, len(clResp.Items), enqResp.ItemIDHash)
		}
		if !bytes.Equal(clResp.Items[0].Payload, payload) {
			return gateWriteRejected, fmt.Errorf("QueueClaimBatch(%s) payload mismatch", claimKey)
		}
		ackErr := w.gc.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
			ItemIDHash: clResp.Items[0].ItemIDHash,
			LeaseToken: clResp.Items[0].LeaseToken,
			ClientID:   "gate-claim-worker",
		})
		if ackErr != nil {
			if w.IsTransientErr(ackErr) {
				return gateWriteAmbiguous, ackErr
			}
			return gateWriteRejected, ackErr
		}
		w.mu.Lock()
		ent.canceledAcked = true
		w.mu.Unlock()
		return gateWriteAcked, nil
	}

	// Re-enqueuing an existing live queue item must deduplicate cleanly with ErrDuplicateItem.
	w.mu.Lock()
	ent, ok := w.entries[key]
	w.mu.Unlock()
	if !ok {
		return gateWriteRejected, stqueue.ErrNotFound
	}
	_, err := w.gc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ent.ptr,
		ItemID:  []byte(ent.key),
		GroupID: ent.groupID,
		AtMS:    w.gc.clk.NowMS() + 60_000,
		Payload: ent.payload,
	})
	if errors.Is(err, stqueue.ErrDuplicateItem) || errors.Is(err, stqueue.ErrIdempotentDuplicate) {
		return gateWriteAcked, nil
	}
	if err != nil {
		if w.IsTransientErr(err) {
			return gateWriteAmbiguous, err
		}
		return gateWriteRejected, err
	}
	return gateWriteAcked, nil
}

func (w *queueGateWorkload) Delete(ctx context.Context, key string) (gateWriteOutcome, error) {
	w.mu.Lock()
	ent, ok := w.entries[key]
	if ok {
		ent.cancelAttempted = true
	}
	w.mu.Unlock()
	if !ok {
		return gateWriteRejected, stqueue.ErrNotFound
	}
	err := w.gc.client.QueueCancelItem(ctx, stqueue.CancelItemReq{
		Pointer:    ent.ptr,
		ItemIDHash: ent.itemKey,
		GroupID:    ent.groupID,
	})
	if err != nil && !errors.Is(err, stqueue.ErrNotFound) {
		if w.IsTransientErr(err) {
			return gateWriteAmbiguous, err
		}
		return gateWriteRejected, err
	}
	w.mu.Lock()
	ent.canceledAcked = true
	w.mu.Unlock()
	return gateWriteAcked, nil
}

func (w *queueGateWorkload) WriteDirectPrimary(ctx context.Context, primaryNode *cluster.Node, shardID uint32, seq uint64) (string, error) {
	key := fmt.Sprintf("qi-direct-%d-%d", w.seed, seq)
	ptr, groupID := w.makePointer(seq)
	payload := gateDeterministicPayload(w.seed, seq, 128)
	pr, _, ok := w.gc.coord.Table().RouteQueueGroupPartition(ptr.Scope.L4)
	if !ok {
		return "", fmt.Errorf("route queue partition for %x failed", ptr.Scope.L4)
	}
	_, err := primaryNode.QueueGroup(shardID).Enqueue(ctx, pr.PartitionID, pr.OwnershipEpoch, stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte(key),
		GroupID: groupID,
		AtMS:    w.gc.clk.NowMS() + 60_000,
		Payload: payload,
	})
	return key, err
}

func (w *queueGateWorkload) Read(ctx context.Context, key string) (gateReadResult, error) {
	w.mu.Lock()
	ent := w.entries[key]
	w.mu.Unlock()
	req := stqueue.GetItemReq{ItemIDHash: stqueue.HashItemID([]byte(key))}
	if ent != nil {
		p := ent.ptr
		req.Pointer = &p
		req.GroupScope = ent.ptr.Scope.L4
	}
	it, err := w.gc.client.QueueGetItem(ctx, req)
	if errors.Is(err, stqueue.ErrNotFound) {
		return gateReadResult{Present: false}, nil
	}
	if err != nil {
		return gateReadResult{}, err
	}
	return gateReadResult{Present: true, Payload: it.Payload}, nil
}

func (w *queueGateWorkload) ReadReplica(ctx context.Context, n *cluster.Node, shardID uint32, key string) (gateReadResult, error) {
	qg := n.QueueGroup(shardID)
	if qg == nil {
		return gateReadResult{}, fmt.Errorf("queue group %d not mounted", shardID)
	}
	itemKey := stqueue.HashItemID([]byte(key))
	for pid := range qg.PartitionCountersSnapshot() {
		snap, err := qg.SnapshotLogicalState(ctx, pid, queueengine.LogicalSnapshotOpts{})
		if err != nil {
			return gateReadResult{}, err
		}
		for i := range snap.Items {
			if snap.Items[i].ItemKey == itemKey {
				return gateReadResult{Present: true}, nil
			}
		}
		for i := range snap.Leases {
			if snap.Leases[i].ItemKey == itemKey {
				return gateReadResult{Present: true}, nil
			}
		}
	}
	return gateReadResult{Present: false}, nil
}

func (w *queueGateWorkload) VerifyState(t *testing.T, ctx context.Context, stage string, runWithClock func(func())) {
	t.Helper()
	w.mu.Lock()
	keys := slices.Clone(w.order)
	w.mu.Unlock()
	for _, key := range keys {
		w.mu.Lock()
		ent := w.entries[key]
		w.mu.Unlock()
		var res gateReadResult
		var err error
		runWithClock(func() {
			opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			res, err = w.Read(opCtx, key)
		})
		require.NoError(t, err, "%s: QueueGetItem(%s)", stage, key)
		if ent.canceledAcked {
			require.False(t, res.Present, "%s: canceled queue item %s resurrected", stage, key)
			continue
		}
		if ent.ackedEnqueued && !ent.cancelAttempted {
			require.True(t, res.Present, "%s: acked queue item %s lost", stage, key)
			require.Equal(t, ent.payload, res.Payload, "%s: acked queue item %s payload mismatch", stage, key)
		}
	}
}

func (w *queueGateWorkload) VerifyReplicaParity(t *testing.T, ctx context.Context, stage string) {
	t.Helper()
	tbl := w.gc.coord.Table()
	for _, sid := range tbl.QueueShardIDs {
		sr, ok := tbl.Shard(sid)
		require.True(t, ok, "%s: shard %d missing", stage, sid)
		primQG := w.gc.nodes[sr.Primary].QueueGroup(sid)
		require.NotNil(t, primQG)
		for pid := range primQG.PartitionCountersSnapshot() {
			pSnap, pErr := primQG.SnapshotLogicalState(ctx, pid, queueengine.LogicalSnapshotOpts{IncludePayloads: true})
			require.NoError(t, pErr, "%s: primary SnapshotLogicalState(shard=%d part=%d)", stage, sid, pid)
			for _, peer := range sr.InSync {
				if peer == sr.Primary {
					continue
				}
				fSnap, fErr := w.gc.nodes[peer].QueueGroup(sid).SnapshotLogicalState(ctx, pid, queueengine.LogicalSnapshotOpts{IncludePayloads: true})
				require.NoError(t, fErr, "%s: follower SnapshotLogicalState(shard=%d part=%d peer=%s)", stage, sid, pid, peer)
				require.Equal(t, pSnap, fSnap, "%s: parity Queue LogicalStateSnapshot(shard=%d part=%d peer=%s)", stage, sid, pid, peer)
			}
		}
	}
}

func (w *queueGateWorkload) FlushForReclaim(ctx context.Context, n *cluster.Node, shardID uint32) {
	_ = n.PersistKVCommitsNow()
	if qs := n.QueueGroup(shardID); qs != nil {
		_, durLSN, _, _ := qs.WALState()
		if durLSN > 0 {
			_ = qs.FlushForSnapshot(ctx, durLSN, 0)
		}
	}
}

func (w *queueGateWorkload) DrainAllReplicas(t *testing.T, _ context.Context, stage string, _ func(func())) {
	t.Helper()
	tbl := w.gc.coord.Table()
	for _, sid := range tbl.QueueShardIDs {
		sr, _ := tbl.Shard(sid)
		want := w.gc.nodes[sr.Primary].QueueGroup(sid).CommittedLSN()
		waitUntil(t, 5*time.Second, stage+": queue replicas persist+apply", func() bool {
			w.gc.advanceClock(2 * time.Millisecond)
			for _, nid := range sr.InSync {
				n := w.gc.nodes[nid]
				if n == nil {
					return false
				}
				_ = n.PersistKVCommitsNow()
				qs := n.QueueGroup(sid)
				if qs == nil || qs.CommittedLSN() < want || qs.AppliedLSN() < want || qs.HasPendingApply() {
					return false
				}
			}
			return true
		})
	}
}

func (w *queueGateWorkload) ExerciseTinyLimits(t *testing.T, ctx context.Context, runWithClock func(func())) {
	t.Helper()
	// With QueueOverlayBytes=6 KiB, briefly partition one follower so 2
	// concurrent 2.5 KiB enqueues occupy the staged overlay while awaiting
	// quorum ack; a 3rd enqueue must reject immediately with ErrOverlayFull.
	// Healing the follower lets the staged writes commit/apply and release the
	// overlay budget, after which a subsequent enqueue succeeds.
	tbl := w.gc.coord.Table()
	sid := tbl.QueueShardIDs[0]
	sr, ok := tbl.Shard(sid)
	require.True(t, ok)
	prim := sr.Primary
	var foll string
	for _, nid := range sr.InSync {
		if nid != prim {
			foll = nid
			break
		}
	}
	require.NotEmpty(t, foll)

	primAddr := w.gc.nodeSpecs[prim].Addr
	follAddr := w.gc.nodeSpecs[foll].Addr
	w.gc.mt.Partition(primAddr, follAddr)

	primQ := w.gc.nodes[prim].QueueGroup(sid)
	inFlightCtx, cancelInFlight := context.WithCancel(ctx)
	defer cancelInFlight()

	var (
		inFlightWG sync.WaitGroup
		inFlight   = make([]error, 2)
		inKeys     = make([]string, 2)
	)
	for i := range 2 {
		seq := uint64(i + 1)
		key := fmt.Sprintf("q-tiny-lease-%d", seq)
		inKeys[i] = key
		ptr, gid := w.makePointer(seq)
		pr, _, ok := tbl.RouteQueueGroupPartition(ptr.Scope.L4)
		require.True(t, ok)
		payload := gateDeterministicPayload(w.seed, seq, 2200)
		inFlightWG.Add(1)
		go func(idx int, pid partition.PartitionID, ep partition.OwnershipEpoch) {
			defer inFlightWG.Done()
			_, inFlight[idx] = primQ.Enqueue(inFlightCtx, pid, ep, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(key),
				GroupID: gid,
				AtMS:    w.gc.clk.NowMS() + 60_000,
				Payload: payload,
			})
		}(i, pr.PartitionID, pr.OwnershipEpoch)
	}

	// Wait until both staged writes occupy the tiny overlay (leaving < 4 KiB free).
	waitUntil(t, 3*time.Second, "queue staged writes fill tiny overlay", func() bool {
		return primQ.OverlayBytes() >= 4<<10
	})

	// Next enqueue exceeding the remaining tiny overlay budget must reject with ErrOverlayFull!
	const overKey = "q-tiny-overflow"
	ptrOver, gidOver := w.makePointer(99)
	prOver, _, ok := tbl.RouteQueueGroupPartition(ptrOver.Scope.L4)
	require.True(t, ok)
	overPayload := gateDeterministicPayload(w.seed, 99, 7500)
	_, rejectErr := primQ.Enqueue(ctx, prOver.PartitionID, prOver.OwnershipEpoch, stqueue.EnqueueReq{
		Pointer: ptrOver,
		ItemID:  []byte(overKey),
		GroupID: gidOver,
		AtMS:    w.gc.clk.NowMS() + 60_000,
		Payload: overPayload,
	})
	require.ErrorIs(t, rejectErr, stqueue.ErrOverlayFull, "queue tiny overlay must reject overflow with ErrOverlayFull")

	// Heal the partition so the in-flight staged writes commit, apply, and release the overlay.
	w.gc.mt.Heal(primAddr, follAddr)
	runWithClock(func() {
		inFlightWG.Wait()
	})
	for i, err := range inFlight {
		require.NoError(t, err, "in-flight queue write %d should commit after heal", i)
		ptr, gid := w.makePointer(uint64(i + 1))
		w.mu.Lock()
		w.order = append(w.order, inKeys[i])
		w.entries[inKeys[i]] = &queueGateEntry{
			key:           inKeys[i],
			itemKey:       stqueue.HashItemID([]byte(inKeys[i])),
			ptr:           ptr,
			groupID:       gid,
			payload:       gateDeterministicPayload(w.seed, uint64(i+1), 2200),
			ackedEnqueued: true,
		}
		w.mu.Unlock()
	}

	w.DrainAllReplicas(t, ctx, "queue tiny limits release", runWithClock)
	require.Zero(t, primQ.OverlayBytes(), "queue overlay must release to 0 after commit+apply")

	// Rejected item q-tiny-overflow MUST NOT have leaked onto any replica.
	for _, nid := range sr.InSync {
		res, rErr := w.ReadReplica(ctx, w.gc.nodes[nid], sid, overKey)
		require.NoError(t, rErr)
		require.False(t, res.Present,
			"rejected overflow item %s must be absent on replica %s before retry", overKey, nid)
	}

	// Retry the EXACT SAME rejected item ID (q-tiny-overflow, pointer/group 99)
	// now that the overlay budget has been released.
	var retryResp stqueue.EnqueueResp
	var afterErr error
	runWithClock(func() {
		opCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		retryResp, afterErr = w.gc.client.QueueEnqueue(opCtx, stqueue.EnqueueReq{
			Pointer: ptrOver,
			ItemID:  []byte(overKey),
			GroupID: gidOver,
			AtMS:    w.gc.clk.NowMS() + 60_000,
			Payload: overPayload,
		})
	})
	require.NoError(t, afterErr, "retrying exact rejected item %s after overlay release must succeed", overKey)
	w.mu.Lock()
	w.order = append(w.order, overKey)
	w.entries[overKey] = &queueGateEntry{
		key:           overKey,
		itemKey:       retryResp.ItemIDHash,
		ptr:           ptrOver,
		groupID:       gidOver,
		payload:       overPayload,
		ackedEnqueued: true,
	}
	w.mu.Unlock()
}

func (w *queueGateWorkload) StepLinearizableOp(t *testing.T, ctx context.Context, rng *sim.Rand, op int) {
	t.Helper()
	roll := rng.IntN(100)
	switch {
	case len(w.linKeys) == 0 || roll < 38:
		var key string
		var ptr stqueue.PointerKey
		var gid [16]byte
		var payload []byte
		isDup := len(w.linKeys) > 0 && rng.IntN(5) == 0
		if isDup {
			key = w.linKeys[rng.IntN(len(w.linKeys))]
			o := w.oracle[key]
			ptr, gid = o.ptr, o.groupID
			if o.present {
				payload = o.payload
			} else {
				// Distinct replacement payload so any tombstone-GC re-enqueue is
				// verified for exact payload visibility across replicas & failover.
				w.linSeq++
				payload = gateDeterministicPayload(w.seed, w.linSeq+1_000_000, 96)
			}
		} else {
			w.linSeq++
			key = fmt.Sprintf("lin-q-%d-%d", w.seed, w.linSeq)
			ptr, gid = w.makePointer(w.linSeq)
			payload = gateDeterministicPayload(w.seed, w.linSeq, 96)
		}
		o, exists := w.oracle[key]
		// a cancel always installs an item tombstone and is applied on the
		// primary before it is acknowledged.  the primary refuses the
		// re-enqueue while that tombstone exists.  only tombstone GC on the
		// primary, which the CanceledItems count shows, lets it succeed.
		canceled := exists && !o.present && o.canceled
		gcBefore := canceled && w.tombGCd(t, o)
		resp, err := w.gc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(key),
			GroupID: gid,
			AtMS:    w.gc.clk.NowMS() - 1_000,
			Payload: payload,
		})
		// maintenance runs tombstone GC on its own timer.  if GC ran during
		// the request, both answers are correct.
		gcAfter := canceled && w.tombGCd(t, o)
		if gcBefore != gcAfter {
			w.tombGCRace++
			if errors.Is(err, stqueue.ErrCanceled) {
				gcAfter = false
			} else {
				gcAfter = true
			}
		}
		if exists && o.present {
			require.ErrorIs(t, err, stqueue.ErrDuplicateItem, "op %d duplicate QueueEnqueue(%s)", op, key)
		} else if canceled && !gcAfter {
			w.cancelReEnq++
			require.ErrorIs(t, err, stqueue.ErrCanceled,
				"op %d re-enqueue of canceled item(%s) with its tombstone on the primary", op, key)
		} else if canceled {
			w.tombGCSeen++
			require.NoError(t, err, "op %d re-enqueue of canceled item(%s) after tombstone GC", op, key)
			w.dropLinTomb(w.linShard(t, o.ptr), o.itemKey)
			o.itemKey = resp.ItemIDHash
			o.payload = payload
			o.present = true
			o.claimed = false
			o.leaseToken = 0
			o.clientID = ""
			o.canceled = false
			o.acked = false
			w.byItemKey[resp.ItemIDHash] = o
		} else if exists && !o.present {
			// Previously acked item (no seenRing TTL): re-enqueue succeeds and revives with replacement payload.
			require.NoError(t, err, "op %d re-enqueue acked item(%s)", op, key)
			o.itemKey = resp.ItemIDHash
			o.payload = payload
			o.present = true
			o.claimed = false
			o.leaseToken = 0
			o.clientID = ""
			o.canceled = false
			o.acked = false
			w.byItemKey[resp.ItemIDHash] = o
		} else {
			require.NoError(t, err, "op %d QueueEnqueue(%s)", op, key)
			ent := &queueGateOracleEntry{
				key:     key,
				itemKey: resp.ItemIDHash,
				ptr:     ptr,
				groupID: gid,
				payload: payload,
				present: true,
			}
			w.linKeys = append(w.linKeys, key)
			w.oracle[key] = ent
			w.byItemKey[resp.ItemIDHash] = ent
		}
	case roll < 62:
		key := w.linKeys[rng.IntN(len(w.linKeys))]
		o := w.oracle[key]
		p := o.ptr
		it, err := w.gc.client.QueueGetItem(ctx, stqueue.GetItemReq{
			ItemIDHash: o.itemKey,
			Pointer:    &p,
			GroupScope: o.ptr.Scope.L4,
		})
		if !o.present {
			require.ErrorIs(t, err, stqueue.ErrNotFound, "op %d QueueGetItem absent(%s)", op, key)
		} else {
			require.NoError(t, err, "op %d QueueGetItem live(%s)", op, key)
			require.Equal(t, o.payload, it.Payload)
			require.Equal(t, o.claimed, it.InProgress, "op %d QueueGetItem(%s) InProgress mismatch", op, key)
			if o.claimed {
				require.Equal(t, o.leaseToken, it.LeaseToken, "op %d QueueGetItem(%s) LeaseToken mismatch", op, key)
			}
		}
	case roll < 76:
		// Exercise QueueClaimBatch on a live unclaimed item.
		var claimable []*queueGateOracleEntry
		for _, k := range w.linKeys {
			if ent := w.oracle[k]; ent.present && !ent.claimed {
				claimable = append(claimable, ent)
			}
		}
		if len(claimable) == 0 {
			return
		}
		target := claimable[rng.IntN(len(claimable))]
		clResp, err := w.gc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:    target.ptr,
			MaxItems:   1,
			LeaseTTLMS: 3_600_000,
			ClientID:   "lin-worker",
		})
		require.NoError(t, err, "op %d QueueClaimBatch(%s)", op, target.key)
		require.Len(t, clResp.Items, 1, "op %d QueueClaimBatch(%s) expected 1 due item", op, target.key)
		claimedItem := clResp.Items[0]
		ent, ok := w.byItemKey[claimedItem.ItemIDHash]
		require.True(t, ok, "op %d QueueClaimBatch returned unknown item %x", op, claimedItem.ItemIDHash)
		require.True(t, ent.present && !ent.claimed,
			"op %d QueueClaimBatch returned non-claimable item %s (present=%v claimed=%v)", op, ent.key, ent.present, ent.claimed)
		require.Equal(t, ent.payload, claimedItem.Payload, "op %d QueueClaimBatch(%s) payload mismatch", op, ent.key)
		require.NotZero(t, claimedItem.LeaseToken, "op %d QueueClaimBatch(%s) zero lease token", op, ent.key)
		ent.claimed = true
		ent.leaseToken = claimedItem.LeaseToken
		ent.clientID = "lin-worker"
		w.claimCount++
	case roll < 88:
		// Exercise QueueAckLease on a live claimed item.
		var ackable []*queueGateOracleEntry
		for _, k := range w.linKeys {
			if ent := w.oracle[k]; ent.present && ent.claimed {
				ackable = append(ackable, ent)
			}
		}
		if len(ackable) == 0 {
			return
		}
		target := ackable[rng.IntN(len(ackable))]
		err := w.gc.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
			ItemIDHash: target.itemKey,
			LeaseToken: target.leaseToken,
			ClientID:   target.clientID,
		})
		require.NoError(t, err, "op %d QueueAckLease(%s)", op, target.key)
		target.present = false
		target.claimed = false
		target.leaseToken = 0
		target.clientID = ""
		target.acked = true
		target.canceled = false
		w.ackCount++
	default:
		key := w.linKeys[rng.IntN(len(w.linKeys))]
		o := w.oracle[key]
		err := w.gc.client.QueueCancelItem(ctx, stqueue.CancelItemReq{
			Pointer:    o.ptr,
			ItemIDHash: o.itemKey,
			GroupID:    o.groupID,
		})
		// QueueCancelItem installs an item tombstone even when the item is
		// absent, so a later re-enqueue of the same ID gets ErrCanceled.
		require.NoError(t, err, "op %d QueueCancelItem(%s) present=%v", op, key, o.present)
		w.addLinTomb(t, o)
		if !o.present {
			o.canceled = true
			o.acked = false
		} else {
			o.present = false
			o.claimed = false
			o.leaseToken = 0
			o.clientID = ""
			o.canceled = true
			o.acked = false
		}
	}
}

func (w *queueGateWorkload) VerifyLinearizabilityQuiescence(t *testing.T, ctx context.Context) {
	t.Helper()
	w.DrainAllReplicas(t, ctx, "queue lin quiescence", func(fn func()) { fn() })
	require.Positive(t, w.claimCount, "queue linearizability must exercise QueueClaimBatch")
	require.Positive(t, w.ackCount, "queue linearizability must exercise QueueAckLease")
	t.Logf("queue lin canceled re-enqueues refused=%d accepted after tombstone GC=%d GC during request=%d",
		w.cancelReEnq, w.tombGCSeen, w.tombGCRace)
	tbl := w.gc.coord.Table()
	// a replica can lag the primary on tombstone GC.  it cannot keep an item
	// tombstone that a committed re-enqueue replaced.
	for _, sid := range w.gc.coord.Table().QueueShardIDs {
		sr, _ := tbl.Shard(sid)
		for _, nid := range sr.InSync {
			got := w.gc.nodes[nid].QueueGroup(sid).GroupStats().CanceledItems
			require.LessOrEqual(t, got, int64(len(w.linTombs[sid])),
				"queue shard %d replica %s keeps item tombstones that no cancel created", sid, nid)
		}
	}
	for _, key := range w.linKeys {
		o := w.oracle[key]
		pr, sr, ok := tbl.RouteQueueGroupPartition(o.ptr.Scope.L4)
		require.True(t, ok)
		it, err := w.gc.nodes[sr.Primary].QueueGroup(sr.ShardID).GetItem(ctx, pr.PartitionID, pr.OwnershipEpoch, o.itemKey)
		if !o.present {
			require.ErrorIs(t, err, stqueue.ErrNotFound, "queue %s primary %s expected absent", key, sr.Primary)
		} else {
			require.NoError(t, err, "queue %s primary %s expected present", key, sr.Primary)
			require.Equal(t, o.payload, it.Payload)
			require.Equal(t, o.claimed, it.InProgress, "queue %s primary %s InProgress mismatch", key, sr.Primary)
			if o.claimed {
				require.Equal(t, o.leaseToken, it.LeaseToken, "queue %s primary %s LeaseToken mismatch", key, sr.Primary)
			}
		}
	}
	w.VerifyReplicaParity(t, ctx, "queue lin quiescence")
}

func (w *queueGateWorkload) TrackedLiveKeys() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]string, 0, len(w.order))
	for _, k := range w.order {
		ent := w.entries[k]
		if ent.ackedEnqueued && !ent.cancelAttempted && !ent.canceledAcked {
			out = append(out, k)
		}
	}
	return out
}

func (*queueGateWorkload) IsTransientErr(err error) bool { return isGateTransientErr(err) }

// =============================================================================
// Parameterized Cluster Gate Runners (run across all four engine kinds)
// =============================================================================

func gateRunWithClock(t *testing.T, gc *gateCluster, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	deadline := time.Now().Add(15 * time.Second)
	for {
		select {
		case <-done:
			return
		default:
			if time.Now().After(deadline) {
				t.Fatalf("client op timed out")
			}
			gc.advanceClock(2 * time.Millisecond)
			time.Sleep(100 * time.Microsecond)
		}
	}
}

// runGateAcknowledgedWriteDurabilityChaosForFactory runs the multi-seed
// acknowledged-write durability chaos gate for any non-run gateEngineFactory
// (idem, kv, queue), exercising RF=2, RF=3, RF2_PROD, RF3_PROD across all 10
// fault kinds, structural invariants, client durability verification, and
// bit-for-bit replica parity.
func runGateAcknowledgedWriteDurabilityChaosForFactory(t *testing.T, f gateEngineFactory, numSeeds int) {
	type chaosProfile struct {
		name         string
		rf           int
		prodTopology bool
	}
	profiles := []chaosProfile{
		{name: "RF2", rf: 2},
		{name: "RF3", rf: 3},
		{name: "RF2_PROD", rf: 2, prodTopology: true},
		{name: "RF3_PROD", rf: 3, prodTopology: true},
	}

	for seedIdx := range numSeeds {
		prof := profiles[seedIdx%len(profiles)]
		seed := uint64(seedIdx + 1)
		t.Run(fmt.Sprintf("seed_%04d_%s", seed, prof.name), func(t *testing.T) {
			ctx := context.Background()
			rng := sim.NewRand(seed*7919 + 13 + uint64(f.Kind())*131)

			specs := make([]gateNodeSpec, prof.rf)
			azs := []string{"az-a", "az-b", "az-c"}
			for i := range prof.rf {
				specs[i] = gateNodeSpec{
					ID: fmt.Sprintf("n%d", i+1),
					AZ: azs[i%len(azs)],
				}
			}

			opts := gateClusterOpts{
				baseMS:         1_760_000_000_000 + int64(seed)*100_000,
				nodes:          specs,
				rf:             prof.rf,
				reportInterval: 300 * time.Millisecond,
				prodTopology:   prof.prodTopology,
				// each kind has one shard, so the default RF=1 circuit breaker
				// blocks every shrink to one copy.  the partition rounds need
				// the primary to drop the follower it cannot reach.
				controllerCfg: &cluster.ControllerConfig{
					RF1CircuitBreakerRatio: 1,
				},
			}
			f.ConfigureNode(&opts, 1)
			gc := newGateCluster(t, opts)

			allShardIDs := f.ShardIDs(gc.coord.Table())
			require.Len(t, allShardIDs, 1)
			shardID := allShardIDs[0]
			wl := f.NewWorkload(t, gc, seed)

			bootGen := make(map[string]int, prof.rf)
			for _, id := range gc.nodeOrder {
				bootGen[id] = 1
			}
			nextBootID := func(nodeID string) string {
				bootGen[nodeID]++
				return fmt.Sprintf("%s-boot-%d", nodeID, bootGen[nodeID])
			}

			maxCommittedByBoot := make(map[string]uint64)
			checkInvariants := func(stage string, quiesced bool) {
				t.Helper()
				tbl := gc.coord.Table()
				require.NoError(t, tbl.ValidateInvariants(), "%s: table invariants", stage)
				openCount := 0
				for _, nid := range gc.nodeOrder {
					n := gc.nodes[nid]
					if n == nil {
						continue
					}
					rep := n.Replica(shardID)
					if rep == nil {
						continue
					}
					st := gateNodeStore(n, f.Kind(), shardID)
					require.NotNil(t, st)
					if rep.IsOpen() {
						openCount++
						require.Equal(t, cluster.ModePrimary, rep.Mode(), "%s: open while non-primary on %s", stage, nid)
						require.False(t, st.IsFenced(), "%s: open while fenced on %s", stage, nid)
					}
					bootKey := fmt.Sprintf("%d:%s:%d", shardID, nid, bootGen[nid])
					commLSN := st.CommittedLSN()
					if prev, seen := maxCommittedByBoot[bootKey]; seen {
						require.GreaterOrEqual(t, commLSN, prev, "%s: CommittedLSN regressed on %s", stage, nid)
					}
					maxCommittedByBoot[bootKey] = commLSN
					if quiesced {
						require.Zero(t, rep.ActiveCatchupSessions(), "%s: leaked catchup session on %s", stage, nid)
					}
				}
				require.LessOrEqual(t, openCount, 1, "%s: split-brain open primaries", stage)
			}

			reclaimAllLiveWALs := func() {
				for _, nid := range gc.nodeOrder {
					if n := gc.nodes[nid]; n != nil {
						wl.FlushForReclaim(ctx, n, shardID)
						_, _ = n.ReclaimSharedWAL()
					}
				}
			}

			waitPrimaryOpen := func(desc string) {
				t.Helper()
				ticks := 0
				waitUntil(t, 10*time.Second, desc, func() bool {
					gc.advanceClock(20 * time.Millisecond)
					ticks++
					if ticks%5 == 0 {
						gc.sendAllReports(ctx)
						_ = gc.ctrl.Step(ctx)
						checkInvariants(desc, false)
					}
					sr, ok := gc.coord.Table().Shard(shardID)
					if !ok || sr.Primary == "" || sr.MinCommittedTerm < sr.Term {
						return false
					}
					n := gc.nodes[sr.Primary]
					return n != nil && n.Replica(shardID) != nil && n.Replica(shardID).IsOpen()
				})
				gc.sendAllReports(ctx)
				_, _ = gc.client.RefreshTable(ctx)
			}

			waitFullISR := func(desc string) {
				t.Helper()
				ticks := 0
				waitUntil(t, 10*time.Second, desc, func() bool {
					gc.advanceClock(20 * time.Millisecond)
					ticks++
					if ticks%5 == 0 {
						gc.sendAllReports(ctx)
						_ = gc.ctrl.Step(ctx)
						checkInvariants(desc, false)
					}
					sr, ok := gc.coord.Table().Shard(shardID)
					if !ok || sr.Primary == "" || len(sr.InSync) != prof.rf || sr.MinCommittedTerm < sr.Term {
						return false
					}
					n := gc.nodes[sr.Primary]
					return n != nil && n.Replica(shardID) != nil && n.Replica(shardID).IsOpen()
				})
				gc.sendAllReports(ctx)
				_, _ = gc.client.RefreshTable(ctx)
			}

			runWithClock := func(fn func()) { gateRunWithClock(t, gc, fn) }

			var seq uint64
			runWriteBurst := func(phase string, count int, requireAcked int) {
				t.Helper()
				acked := 0
				for range count {
					seq++
					var (
						key     string
						outcome gateWriteOutcome
						wErr    error
					)
					runWithClock(func() {
						opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
						defer cancel()
						key, outcome, wErr = wl.Write(opCtx, seq, 128)
					})
					if wErr != nil {
						if outcome == gateWriteRejected || !wl.IsTransientErr(wErr) {
							t.Fatalf("%s: unexpected foreground Write(seq=%d) error (outcome=%v): %v", phase, seq, outcome, wErr)
						}
					} else if outcome != gateWriteAcked {
						t.Fatalf("%s: foreground Write(seq=%d) returned non-acked outcome=%v with nil error", phase, seq, outcome)
					} else {
						acked++
						seq++
						var (
							uOutcome gateWriteOutcome
							uErr     error
						)
						runWithClock(func() {
							opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
							defer cancel()
							uOutcome, uErr = wl.Update(opCtx, key, seq, 128)
						})
						if uErr != nil && (uOutcome == gateWriteRejected || !wl.IsTransientErr(uErr)) {
							t.Fatalf("%s: unexpected foreground Update(%s) error (outcome=%v): %v", phase, key, uOutcome, uErr)
						}
					}
				}
				require.GreaterOrEqual(t, acked, requireAcked,
					"%s: acknowledged foreground writes (%d) below required minimum (%d)", phase, acked, requireAcked)
				live := wl.TrackedLiveKeys()
				if len(live) >= 2 && rng.IntN(2) == 0 {
					var (
						dOutcome gateWriteOutcome
						dErr     error
					)
					runWithClock(func() {
						opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
						defer cancel()
						dOutcome, dErr = wl.Delete(opCtx, live[0])
					})
					if dErr != nil && (dOutcome == gateWriteRejected || !wl.IsTransientErr(dErr)) {
						t.Fatalf("%s: unexpected foreground Delete(%s) error (outcome=%v): %v", phase, live[0], dOutcome, dErr)
					}
				}
			}

			runWriteBurst("pre_fault", 3, 3)
			require.NotEmpty(t, wl.TrackedLiveKeys(), "pre_fault must produce non-empty verified effects")

			for round := range 3 {
				waitFullISR(fmt.Sprintf("round %d pre-fault full ISR", round))
				sr, _ := gc.coord.Table().Shard(shardID)
				prim := sr.Primary
				var followers []string
				for _, id := range sr.InSync {
					if id != prim {
						followers = append(followers, id)
					}
				}
				foll := followers[rng.IntN(len(followers))]
				faultKind := rng.IntN(10)

				switch faultKind {
				case 0:
					gc.crashNode(prim, sim.PowerLossDropAll)
					gc.clk.Advance(10 * time.Millisecond)
					gc.restartNode(prim, nextBootID(prim))
					gc.sendAllReports(ctx)
					_ = gc.ctrl.Step(ctx)
					waitPrimaryOpen(fmt.Sprintf("round %d quick primary reboot open", round))
					waitFullISR(fmt.Sprintf("round %d quick primary reboot full ISR", round))
				case 1:
					gc.crashNode(prim, sim.PowerLossDropAll)
					for range 8 {
						gc.clk.Advance(300 * time.Millisecond)
						gc.sendAllReports(ctx)
					}
					_ = gc.ctrl.Step(ctx)
					waitPrimaryOpen(fmt.Sprintf("round %d slow primary failover open", round))
					runWriteBurst(fmt.Sprintf("round_%d_fault_1_post_failover", round), 2, 1)
					gc.restartNode(prim, nextBootID(prim))
					waitFullISR(fmt.Sprintf("round %d slow primary restart full ISR", round))
				case 2:
					gc.crashNode(foll, sim.PowerLossDropAll)
					gc.clk.Advance(10 * time.Millisecond)
					gc.restartNode(foll, nextBootID(foll))
					gc.sendAllReports(ctx)
					_ = gc.ctrl.Step(ctx)
					runWriteBurst(fmt.Sprintf("round_%d_fault_2_follower_reboot", round), 2, 0)
					waitFullISR(fmt.Sprintf("round %d follower quick reboot full ISR", round))
					curSR, _ := gc.coord.Table().Shard(shardID)
					gc.crashNode(curSR.Primary, sim.PowerLossDropAll)
					gc.clk.Advance(10 * time.Millisecond)
					gc.restartNode(curSR.Primary, nextBootID(curSR.Primary))
					gc.sendAllReports(ctx)
					_ = gc.ctrl.Step(ctx)
					waitPrimaryOpen(fmt.Sprintf("round %d post-follower-reboot primary crash open", round))
					waitFullISR(fmt.Sprintf("round %d post-follower-reboot full ISR", round))
				case 3:
					pAddr := gc.nodeSpecs[prim].Addr
					fAddr := gc.nodeSpecs[foll].Addr
					gc.mt.Partition(pAddr, fAddr)
					var partBgErr atomic.Pointer[error]
					var partBgWG sync.WaitGroup
					partBgWG.Add(1)
					go func() {
						defer partBgWG.Done()
						opCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
						defer cancel()
						_, out, wErr := wl.Write(opCtx, 900_000+uint64(round), 64)
						if wErr != nil && (out == gateWriteRejected || !wl.IsTransientErr(wErr)) {
							err := fmt.Errorf("round %d fault 3 partition write (outcome=%v): %w", round, out, wErr)
							partBgErr.CompareAndSwap(nil, &err)
						}
					}()
					waitUntil(t, 5*time.Second, fmt.Sprintf("round %d partitioned follower shrunk", round), func() bool {
						gc.advanceClock(10 * time.Millisecond)
						s, _ := gc.coord.Table().Shard(shardID)
						return !slices.Contains(s.InSync, foll)
					})
					runWithClock(func() { partBgWG.Wait() })
					if ep := partBgErr.Load(); ep != nil {
						t.Fatal(*ep)
					}
					runWriteBurst(fmt.Sprintf("round_%d_fault_3_post_shrink", round), 2, 1)
					gc.mt.Heal(pAddr, fAddr)
					waitFullISR(fmt.Sprintf("round %d healed partition delta rejoin full ISR", round))
				case 4:
					var txErr error
					runWithClock(func() {
						opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
						defer cancel()
						txErr = gc.client.TransferPrimary(opCtx, shardID, foll)
					})
					require.NoError(t, txErr, "round %d TransferPrimary", round)
					waitPrimaryOpen(fmt.Sprintf("round %d post-transfer open", round))
					waitFullISR(fmt.Sprintf("round %d post-transfer full ISR", round))
				case 5:
					gc.crashNode(foll, sim.PowerLossDropAll)
					gc.clk.Advance(10 * time.Millisecond)
					gc.restartNode(foll, nextBootID(foll))
					for range 20 {
						gc.advanceClock(300 * time.Millisecond)
						gc.sendAllReports(ctx)
						_ = gc.ctrl.Step(ctx)
						time.Sleep(time.Millisecond)
					}
					curSR, _ := gc.coord.Table().Shard(shardID)
					if curSR.Primary != "" && gc.nodes[curSR.Primary] != nil {
						gc.crashNode(curSR.Primary, sim.PowerLossDropAll)
						gc.clk.Advance(10 * time.Millisecond)
						gc.restartNode(curSR.Primary, nextBootID(curSR.Primary))
					}
					gc.sendAllReports(ctx)
					_ = gc.ctrl.Step(ctx)
					waitPrimaryOpen(fmt.Sprintf("round %d idle-reboot open", round))
					waitFullISR(fmt.Sprintf("round %d idle-reboot full ISR", round))
				case 6:
					pAddr := gc.nodeSpecs[prim].Addr
					for _, nid := range followers {
						gc.mt.SetLatency(pAddr, gc.nodeSpecs[nid].Addr, 20*time.Millisecond)
					}
					var opWG sync.WaitGroup
					var inflightBgErr atomic.Pointer[error]
					seq++
					inFlightSeq := seq
					opWG.Add(1)
					go func() {
						defer opWG.Done()
						opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
						defer cancel()
						_, out, wErr := wl.Write(opCtx, inFlightSeq, 128)
						if wErr != nil && (out == gateWriteRejected || !wl.IsTransientErr(wErr)) {
							err := fmt.Errorf("round %d fault 6 inflight write (outcome=%v): %w", round, out, wErr)
							inflightBgErr.CompareAndSwap(nil, &err)
						}
					}()
					for range 5 {
						gc.advanceClock(2 * time.Millisecond)
						time.Sleep(200 * time.Microsecond)
					}
					runWithClock(func() {
						opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
						defer cancel()
						_ = gc.client.TransferPrimary(opCtx, shardID, foll)
					})
					for _, nid := range followers {
						gc.mt.SetLatency(pAddr, gc.nodeSpecs[nid].Addr, 0)
					}
					runWithClock(func() { opWG.Wait() })
					if ep := inflightBgErr.Load(); ep != nil {
						t.Fatal(*ep)
					}
					waitPrimaryOpen(fmt.Sprintf("round %d inflight-transfer open", round))
					waitFullISR(fmt.Sprintf("round %d inflight-transfer full ISR", round))
				case 7:
					if gc.nodes[prim] != nil {
						_ = gc.nodes[prim].WALCoordinator().WAL().Flush()
					}
					toCrash := slices.Clone(sr.InSync)
					for _, nid := range toCrash {
						gc.crashNode(nid, sim.PowerLossDropAll)
					}
					gc.clk.Advance(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + 100*time.Millisecond)
					if rng.IntN(2) == 0 {
						slices.Reverse(toCrash)
					}
					for _, nid := range toCrash {
						gc.restartNode(nid, nextBootID(nid))
					}
					gc.sendAllReports(ctx)
					_ = gc.ctrl.Step(ctx)
					waitPrimaryOpen(fmt.Sprintf("round %d dual-crash open", round))
					waitFullISR(fmt.Sprintf("round %d dual-crash full ISR", round))
				case 8:
					reclaimAllLiveWALs()
					for _, nid := range followers {
						gc.crashNode(nid, sim.PowerLossDropAll)
					}
					gc.clk.Advance(10 * time.Millisecond)
					for _, nid := range followers {
						gc.restartNode(nid, nextBootID(nid))
					}
					gc.sendAllReports(ctx)
					_ = gc.ctrl.Step(ctx)
					waitPrimaryOpen(fmt.Sprintf("round %d post-multi-follower-reboot open", round))
					runWriteBurst(fmt.Sprintf("round_%d_fault_8_post_multi_reboot", round), 2, 1)
					waitFullISR(fmt.Sprintf("round %d post-multi-follower-reboot full ISR", round))
					curSR, _ := gc.coord.Table().Shard(shardID)
					gc.crashNode(curSR.Primary, sim.PowerLossDropAll)
					gc.clk.Advance(10 * time.Millisecond)
					gc.restartNode(curSR.Primary, nextBootID(curSR.Primary))
					gc.sendAllReports(ctx)
					_ = gc.ctrl.Step(ctx)
					waitPrimaryOpen(fmt.Sprintf("round %d post-multi-follower-primary-crash open", round))
					waitFullISR(fmt.Sprintf("round %d post-multi-follower-primary-crash full ISR", round))
				case 9:
					reclaimAllLiveWALs()
					prevPrim := prim
					gc.coord.SetLeader(false)
					gc.coord.SetLeader(true)
					gc.advanceClock(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + 100*time.Millisecond)
					for _, nid := range gc.nodeOrder {
						if nid == prevPrim || gc.nodes[nid] == nil {
							continue
						}
						_, _ = gc.nodes[nid].SendReport(ctx)
					}
					_ = gc.ctrl.Step(ctx)
					afterGraceSR, _ := gc.coord.Table().Shard(shardID)
					require.Equal(t, prevPrim, afterGraceSR.Primary, "round %d: leader turnover deposed unreported primary before NodeDeadAfter", round)
					gc.sendAllReports(ctx)
					_ = gc.ctrl.Step(ctx)
					reclaimAllLiveWALs()
					waitFullISR(fmt.Sprintf("round %d post-leader-turnover full ISR", round))
				}

				if round%2 == 1 {
					reclaimAllLiveWALs()
				}
				checkInvariants(fmt.Sprintf("round_%d_fault_%d_pre_burst", round, faultKind), false)
				runWriteBurst(fmt.Sprintf("round_%d_fault_%d_post_recovery", round, faultKind), 2, 2)
				require.NotEmpty(t, wl.TrackedLiveKeys(), "round_%d_fault_%d must have non-empty verified effects", round, faultKind)
				wl.VerifyState(t, ctx, fmt.Sprintf("round_%d_fault_%d", round, faultKind), runWithClock)
				checkInvariants(fmt.Sprintf("round_%d_fault_%d_post_burst", round, faultKind), false)
			}

			waitFullISR("final quiescence full ISR")
			reclaimAllLiveWALs()
			sr, _ := gc.coord.Table().Shard(shardID)
			if rep := gc.nodes[sr.Primary].Replica(shardID).Replicator(); rep != nil {
				runWithClock(func() {
					fCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
					defer cancel()
					if _, err := rep.FlushPeers(fCtx); err != nil {
						t.Errorf("final FlushPeers shard %d: %v", shardID, err)
					}
				})
			}
			wl.DrainAllReplicas(t, ctx, "final_quiescence", runWithClock)
			checkInvariants("final_quiescence", true)
			wl.VerifyState(t, ctx, "final_quiescence", runWithClock)
			wl.VerifyReplicaParity(t, ctx, "final_quiescence")
		})
	}
}

// gateLinWaitFullRF waits until every shard has two in-sync replicas and a
// primary that committed in its term.
func gateLinWaitFullRF(t *testing.T, gc *gateCluster, ctx context.Context) {
	t.Helper()
	var rfTicks int
	waitUntilSim(t, gc.clk, 40*time.Second, "every shard back at RF=2 before fault", func() bool {
		gc.advanceClock(10 * time.Millisecond)
		rfTicks++
		if rfTicks%10 == 0 {
			gc.sendAllReports(ctx)
		}
		for _, row := range gc.coord.Table().Shards {
			if len(row.InSync) != 2 || row.MinCommittedTerm != row.Term {
				return false
			}
		}
		return true
	}, gc.shardDiag)
}

// gateLinPartitionAndHeal isolates one replica of a random shard, waits for
// every shard to have an open primary on another node, then heals the
// partition and waits for the node to rejoin each in-sync set.  with failover
// set the victim is the primary.  it returns false when it injected no fault.
func gateLinPartitionAndHeal(t *testing.T, gc *gateCluster, ctx context.Context, rng *sim.Rand, shardIDs []uint32, failover bool) bool {
	t.Helper()
	gateLinWaitFullRF(t, gc, ctx)

	tbl := gc.coord.Table()
	targetShard := shardIDs[rng.IntN(len(shardIDs))]
	sr, _ := tbl.Shard(targetShard)
	if len(sr.InSync) < 2 {
		return false
	}
	var victim string
	if failover {
		victim = sr.Primary
	} else {
		for _, p := range sr.InSync {
			if p != sr.Primary {
				victim = p
				break
			}
		}
	}
	if victim == "" {
		return false
	}
	victimAddr := gc.nodeSpecs[victim].Addr
	for _, row := range tbl.Shards {
		if pNode := gc.nodes[row.Primary]; pNode != nil {
			if pRep := pNode.Replica(row.ShardID); pRep != nil {
				if r := pRep.Replicator(); r != nil {
					fCtx, fCancel := context.WithTimeout(ctx, time.Second)
					_, _ = r.FlushPeers(fCtx)
					fCancel()
				}
			}
		}
	}
	gc.nodePart[victim].Store(true)
	gc.mt.Isolate(victimAddr)

	for range 8 {
		gc.advanceClock(300 * time.Millisecond)
		gc.sendAllReports(ctx)
	}
	require.NoError(t, gc.ctrl.Step(ctx))

	var openTicks int
	waitUntilSim(t, gc.clk, 60*time.Second, "healthy primaries open during partition", func() bool {
		gc.advanceClock(25 * time.Millisecond)
		openTicks++
		if openTicks%10 == 0 {
			gc.sendAllReports(ctx)
		}
		for _, row := range gc.coord.Table().Shards {
			if row.Primary == "" || row.Primary == victim || row.MinCommittedTerm < row.Term {
				return false
			}
			rep := gc.nodes[row.Primary].Replica(row.ShardID)
			if rep == nil || !rep.IsOpen() || rep.BuildReport().Epoch < row.Epoch {
				return false
			}
		}
		return true
	}, gc.shardDiag)
	gc.sendAllReports(ctx)
	_, err := gc.client.RefreshTable(ctx)
	require.NoError(t, err)

	// Heal partitioned node and wait for full RF=2 rejoin.
	gc.nodePart[victim].Store(false)
	gc.mt.Unisolate(victimAddr)
	require.NoError(t, gc.nodes[victim].ReconcileTable(ctx, gc.coord.Table()))
	gc.sendAllReports(ctx)

	var healTicks int
	waitUntilSim(t, gc.clk, 40*time.Second, fmt.Sprintf("healed %s rejoins all InSync sets", victim), func() bool {
		gc.advanceClock(10 * time.Millisecond)
		healTicks++
		if healTicks%10 == 0 {
			gc.sendAllReports(ctx)
		}
		for _, row := range gc.coord.Table().Shards {
			if slices.Contains(row.Replicas, victim) && !slices.Contains(row.InSync, victim) {
				return false
			}
		}
		return true
	}, gc.shardDiag)
	for range 150 {
		gc.advanceClock(1 * time.Millisecond)
	}
	gc.sendAllReports(ctx)
	_, err = gc.client.RefreshTable(ctx)
	require.NoError(t, err)
	return true
}

// gateLinTransferPrimary moves the primary of a random shard to an in-sync
// follower.
func gateLinTransferPrimary(t *testing.T, gc *gateCluster, ctx context.Context, rng *sim.Rand, shardIDs []uint32) {
	t.Helper()
	tbl := gc.coord.Table()
	targetShard := shardIDs[rng.IntN(len(shardIDs))]
	sr, _ := tbl.Shard(targetShard)
	var toNode string
	for _, p := range sr.InSync {
		if p != sr.Primary {
			toNode = p
			break
		}
	}
	require.NotEmpty(t, toNode, "transfer requires an in-sync follower")
	require.NoError(t, gc.client.TransferPrimary(ctx, targetShard, toNode))
	gc.sendAllReports(ctx)
}

// runGateClusterLinearizabilityMultiSeedForFactory runs the deterministic
// multi-seed linearizability fuzz suite for any gateEngineFactory against a
// 3-node RF=2 multi-shard cluster with injected TransferPrimary, partitions,
// and failovers.
func runGateClusterLinearizabilityMultiSeedForFactory(t *testing.T, f gateEngineFactory, numSeeds int) {
	const (
		opsPerRun = 120
		baseMS    = int64(1_750_000_000_000)
	)
	for seedIdx := range numSeeds {
		seed := uint64(700_000 + seedIdx*1009 + int(f.Kind())*31)
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			opts := gateClusterOpts{
				baseMS: baseMS,
				nodes: []gateNodeSpec{
					{ID: "n1", AZ: "az-a"},
					{ID: "n2", AZ: "az-b"},
					{ID: "n3", AZ: "az-c"},
				},
				rf:            2,
				partitionable: true,
			}
			f.ConfigureNode(&opts, 3)
			gc := newGateCluster(t, opts)
			ctx := context.Background()
			rng := sim.NewRand(seed)
			wl := f.NewWorkload(t, gc, seed)
			shardIDs := f.ShardIDs(gc.coord.Table())
			require.Len(t, shardIDs, 3)

			faultCount := 0

			injectPartitionAndHeal := func(failover bool) {
				if gateLinPartitionAndHeal(t, gc, ctx, rng, shardIDs, failover) {
					faultCount++
				}
			}

			injectTransferPrimary := func() {
				gateLinTransferPrimary(t, gc, ctx, rng, shardIDs)
				faultCount++
			}

			step := func(op int, transferring bool) {
				t.Helper()
				opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()

				// the first request can wait for the new primary.  keep the
				// simulation clock running so its retry timer can fire.
				if transferring {
					done := make(chan struct{})
					go func() {
						defer close(done)
						timer := time.NewTicker(time.Millisecond)
						defer timer.Stop()
						for {
							select {
							case <-opCtx.Done():
								return
							case <-timer.C:
								gc.advanceClock(time.Millisecond)
							}
						}
					}()
					defer func() { cancel(); <-done }()
				}
				wl.StepLinearizableOp(t, opCtx, rng, op)
			}

			for op := range opsPerRun {
				transferring := false
				if op > 10 && op%25 == 0 {
					switch (op / 25) % 3 {
					case 0:
						injectTransferPrimary()
						transferring = true
					case 1:
						injectPartitionAndHeal(false)
					case 2:
						injectPartitionAndHeal(true)
					}
				}
				gc.clk.Advance(1 * time.Millisecond)
				if op%20 == 0 {
					gc.sendAllReports(ctx)
				}
				step(op, transferring)
			}
			require.GreaterOrEqual(t, faultCount, 3, "expected >= 3 injected faults")

			tbl := gc.coord.Table()
			for _, sid := range shardIDs {
				sr, _ := tbl.Shard(sid)
				require.Len(t, sr.InSync, 2, "shard %d expected RF=2 at quiescence", sid)
				if rep := gc.nodes[sr.Primary].Replica(sid).Replicator(); rep != nil {
					fCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
					_, err := rep.FlushPeers(fCtx)
					cancel()
					require.NoError(t, err)
				}
			}
			wl.VerifyLinearizabilityQuiescence(t, ctx)
		})
	}
}

// newPartitionGateCluster constructs a gateCluster identical to newGateCluster
// while configuring NodeConfig.QueueLeaderInterval explicitly before node Start
// so background queue leader passes (such as ReconcileRunTrackerTick staging
// OpTrackerDigest records) cannot fire asynchronously during exact-LSN
// partition divergence assertions.
func newPartitionGateCluster(t *testing.T, opts gateClusterOpts, queueLeaderInterval time.Duration) *gateCluster {
	t.Helper()
	if opts.baseMS == 0 {
		opts.baseMS = 1_750_000_000_000
	}
	if opts.rf == 0 {
		opts.rf = 2
	}
	if opts.reportInterval <= 0 {
		opts.reportInterval = 300 * time.Millisecond
	}
	if len(opts.engineOpts) == 0 {
		opts.engineOpts = []engine.Option{
			engine.WithArenaBytes(4 << 20),
			engine.WithMaxOverflowBytes(8 << 20),
			engine.WithMaxRuns(512),
		}
	}

	clk := sim.NewSimClock(time.UnixMilli(opts.baseMS).UTC())
	mt := cluster.NewMemTransport(clk)
	coord := cluster.NewMemCoordinator(clk)
	ctx, cancel := context.WithCancel(context.Background())

	gc := &gateCluster{
		t:            t,
		opts:         opts,
		clk:          clk,
		mt:           mt,
		coord:        coord,
		disks:        make(map[string]*gateNodeDisk, len(opts.nodes)),
		nodes:        make(map[string]*cluster.Node, len(opts.nodes)),
		remoteCoords: make(map[string]*cluster.RemoteCoordinator, len(opts.nodes)),
		nodeSpecs:    make(map[string]gateNodeSpec, len(opts.nodes)),
		nodePart:     make(map[string]*atomic.Bool, len(opts.nodes)),
		nodeCancels:  make(map[string]context.CancelFunc, len(opts.nodes)),
		ctx:          ctx,
		cancel:       cancel,
	}

	var cc cluster.ControllerConfig
	if opts.controllerCfg != nil {
		cc = *opts.controllerCfg
	}
	cc.Clock = clk
	if cc.TransferPrimaryFunc == nil {
		cc.TransferPrimaryFunc = gc.sendTransferPrimary
	}
	if cc.PrimaryShrinkFunc == nil {
		cc.PrimaryShrinkFunc = gc.sendPrimaryShrink
	}
	gc.ctrl = cluster.NewController(coord, cc)

	initRows := make([]cluster.NodeRow, len(opts.nodes))
	for i, spec := range opts.nodes {
		if spec.Addr == "" {
			spec.Addr = spec.ID + ":9000"
		}
		gc.nodeOrder = append(gc.nodeOrder, spec.ID)
		gc.nodeSpecs[spec.ID] = spec
		gc.disks[spec.ID] = gc.newNodeDisk(uint64((i + 1) * 10_000))
		gc.nodePart[spec.ID] = &atomic.Bool{}
		initRows[i] = cluster.NodeRow{
			ID:     spec.ID,
			Addr:   spec.Addr,
			AZ:     spec.AZ,
			BootID: spec.ID + "-boot-1",
			Voter:  true,
		}
	}

	for _, id := range gc.nodeOrder {
		spec := gc.nodeSpecs[id]
		disk := gc.disks[id]
		node, err := cluster.NewNode(cluster.NodeConfig{
			NodeID:                      spec.ID,
			Addr:                        spec.Addr,
			AZ:                          spec.AZ,
			BootID:                      id + "-boot-1",
			WALFS:                       disk.walFS,
			ShardFSFactory:              disk.shardFactory(),
			Clock:                       gc.clk,
			Coordinator:                 gc.coordForNode(id),
			Controller:                  gc.ctrlForNode(id),
			Transport:                   gc.mt.Client(spec.Addr),
			WALSegmentBytes:             gc.opts.walSegmentBytes,
			DisableLZ4WAL:               gc.opts.disableLZ4WAL,
			ReportInterval:              gc.opts.reportInterval,
			EngineOpts:                  gc.opts.engineOpts,
			IdemPebbleFS:                disk.currentIdemPebbleFS(),
			IdemPebbleCacheBytes:        gc.opts.idemPebbleCacheBytes,
			KVUseMemEngine:              gc.opts.kvUseMemEngine,
			KVPebbleFS:                  disk.currentPebbleFS(),
			KVCacheBytes:                gc.opts.kvCacheBytes,
			KVMemTableBytes:             gc.opts.kvMemTableBytes,
			KVMinBlockCacheBytes:        gc.opts.kvMinBlockCacheBytes,
			KVOverlayBytes:              gc.opts.kvOverlayBytes,
			KVOverlayPressureBytes:      gc.opts.kvOverlayPressureBytes,
			KVCommitPersistInterval:     gc.opts.kvCommitPersistInterval,
			KVCommitPersistMinInterval:  gc.opts.kvCommitPersistMinInterval,
			KVSweepInterval:             gc.opts.kvSweepInterval,
			QueuePebbleFS:               disk.currentQueuePebbleFS(),
			QueueUseMemCold:             gc.opts.queueUseMemCold,
			QueueUseMemColdIndex:        gc.opts.queueUseMemColdIndex,
			QueueColdIndexMemTableBytes: gc.opts.queueColdIndexMemTable,
			QueueOverlayBytes:           gc.opts.queueOverlayBytes,
			QueueOverlayPressureBytes:   gc.opts.queueOverlayPressureBytes,
			QueueLeaderInterval:         queueLeaderInterval,
			QueueMaintInterval:          gc.opts.queueMaintInterval,
			KeyTTL:                      24 * time.Hour,
			ClaimTTL:                    24 * time.Hour,
		})
		if err != nil {
			cancel()
			t.Fatalf("NewNode %s: %v", id, err)
		}
		gc.nodes[id] = node
		gc.mt.Register(spec.Addr, func(rpcCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if msgID == cluster.MsgReplBatch {
				defer gc.replClock.enter(node, payload)()
			}
			return node.HandleRPC(rpcCtx, msgID, payload)
		})
	}

	if _, err := coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdInit,
		Nodes:          initRows,
		RF:             opts.rf,
		NumRunShards:   opts.numRunShards,
		NumIdemShards:  opts.numIdemShards,
		NumKVShards:    opts.numKVShards,
		NumQueueShards: opts.numQueueShards,
	}); err != nil {
		gc.close()
		t.Fatalf("CmdInit: %v", err)
	}

	for _, id := range gc.nodeOrder {
		nodeCtx, nodeCancel := context.WithCancel(ctx)
		gc.nodeCancels[id] = nodeCancel
		if err := gc.nodes[id].Start(nodeCtx); err != nil {
			gc.close()
			t.Fatalf("Start %s: %v", id, err)
		}
	}

	gc.waitAllShardsOpen(10 * time.Second)
	gc.sendAllReports(ctx)

	seeds := make([]string, 0, len(gc.nodeOrder))
	for _, id := range gc.nodeOrder {
		seeds = append(seeds, gc.nodeSpecs[id].Addr)
	}
	client, err := cluster.NewClient(cluster.ClientConfig{
		Transport:    mt.Client("client"),
		Seeds:        seeds,
		Clock:        clk,
		MaxRetries:   8,
		RetryBackoff: 10 * time.Millisecond,
	})
	if err != nil {
		gc.close()
		t.Fatalf("NewClient: %v", err)
	}
	gc.client = client
	gc.svc = extSvc(client)
	t.Cleanup(gc.close)
	return gc
}

// runGateUncommittedSuffixDivergenceUnderPartitionForFactory verifies end-to-end
// RF=3 uncommitted suffix divergence, in-band follower WAL-only truncation
// without full snapshot catchup, divergent Term 2 commits, and healed old-primary
// convergence across any gateEngineFactory.
func runGateUncommittedSuffixDivergenceUnderPartitionForFactory(t *testing.T, f gateEngineFactory) {
	ctx := context.Background()
	opts := gateClusterOpts{
		baseMS: 1_761_000_000_000 + int64(f.Kind())*100_000,
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
			{ID: "n3", AZ: "az-c"},
		},
		rf:             3,
		reportInterval: 300 * time.Millisecond,
		partitionable:  true,
	}
	f.ConfigureNode(&opts, 1)
	// Raise QueueLeaderInterval to 1h so background queue ReconcileRunTrackerTick
	// passes do not asynchronously stage OpTrackerDigest WAL records during the
	// exact-LSN partition divergence phase.
	gc := newPartitionGateCluster(t, opts, 1*time.Hour)
	runWithClock := func(fn func()) { gateRunWithClock(t, gc, fn) }

	initTbl := gc.coord.Table()
	shardIDs := f.ShardIDs(initTbl)
	require.Len(t, shardIDs, 1)
	shardID := shardIDs[0]
	sr1, ok := initTbl.Shard(shardID)
	require.True(t, ok)
	require.Len(t, sr1.InSync, 3)

	prim := sr1.Primary
	var followers []string
	for _, nid := range sr1.InSync {
		if nid != prim {
			followers = append(followers, nid)
		}
	}
	require.Len(t, followers, 2)
	f1, f2 := followers[0], followers[1]

	wl := f.NewWorkload(t, gc, 41_000+uint64(f.Kind()))

	// 1. Commit 3 baseline writes in Term 1 across all 3 replicas.
	var seq uint64
	var baselineKeys []string
	for range 3 {
		seq++
		var key string
		var err error
		runWithClock(func() {
			opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			key, _, err = wl.Write(opCtx, seq, 128)
		})
		require.NoError(t, err)
		baselineKeys = append(baselineKeys, key)
	}

	primStore := gateNodeStore(gc.nodes[prim], f.Kind(), shardID)
	f1Store := gateNodeStore(gc.nodes[f1], f.Kind(), shardID)
	f2Store := gateNodeStore(gc.nodes[f2], f.Kind(), shardID)
	require.Greater(t, primStore.CommittedLSN(), uint64(1))
	wl.DrainAllReplicas(t, ctx, "baseline Term 1", runWithClock)
	gc.sendAllReports(ctx)

	// Re-sample baselineLSN right after DrainAllReplicas immediately before
	// partitioning so exact LSN+1 / LSN+2 assertions reflect the settled tip.
	baselineLSN := primStore.DurableLSN()
	require.Greater(t, baselineLSN, uint64(1))
	require.Equal(t, baselineLSN, primStore.CommittedLSN())
	require.Equal(t, baselineLSN, f1Store.AppliedLSN())
	require.Equal(t, baselineLSN, f1Store.DurableLSN())
	require.Equal(t, baselineLSN, f2Store.AppliedLSN())
	require.Equal(t, baselineLSN, f2Store.DurableLSN())

	// 2. Spy on MsgCatchupStartReq arriving at f2 to prove f1 truncates in-band.
	var catchupStartsBeforeHeal atomic.Int32
	var primHealed atomic.Bool
	f2Node := gc.nodes[f2]
	f2Addr := gc.nodeSpecs[f2].Addr
	gc.mt.Register(f2Addr, func(c context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == cluster.MsgCatchupStartReq && !primHealed.Load() {
			catchupStartsBeforeHeal.Add(1)
		}
		if msgID == cluster.MsgReplBatch {
			defer gc.replClock.enter(f2Node, payload)()
		}
		return f2Node.HandleRPC(c, msgID, payload)
	})

	// 3.  Partition prim <-> f2 while keeping prim <-> f1 connected.  stage two
	// uncommitted writes directly on prim so they replicate durably into f1's
	// WAL only while blocking on f2.
	primAddr := gc.nodeSpecs[prim].Addr
	f1Addr := gc.nodeSpecs[f1].Addr
	gc.mt.Partition(primAddr, f2Addr)

	uncommCtx, cancelUncomm := context.WithCancel(ctx)
	defer cancelUncomm()
	uncommErr1 := make(chan error, 1)
	uncommErr2 := make(chan error, 1)
	uncommKey1Ch := make(chan string, 1)
	uncommKey2Ch := make(chan string, 1)

	seq++
	uSeq1 := seq
	go func() {
		k, err := wl.WriteDirectPrimary(uncommCtx, gc.nodes[prim], shardID, uSeq1)
		uncommKey1Ch <- k
		uncommErr1 <- err
	}()
	waitUntil(t, 3*time.Second, "f1 durably persists uncommitted LSN+1", func() bool {
		return f1Store.DurableLSN() >= baselineLSN+1
	})

	seq++
	uSeq2 := seq
	go func() {
		k, err := wl.WriteDirectPrimary(uncommCtx, gc.nodes[prim], shardID, uSeq2)
		uncommKey2Ch <- k
		uncommErr2 <- err
	}()
	waitUntil(t, 3*time.Second, "f1 durably persists uncommitted LSN+2", func() bool {
		return f1Store.DurableLSN() >= baselineLSN+2
	})

	require.Equal(t, baselineLSN+2, f1Store.DurableLSN())
	require.Equal(t, baselineLSN, f1Store.AppliedLSN())
	require.Equal(t, baselineLSN, f2Store.DurableLSN())

	// 4. Isolate old primary completely, expire its lease, cancel blocked writes,
	// and elect f2 at Term 2 with non-shrinking NewInSync = [f2, f1].
	gc.nodePart[prim].Store(true)
	gc.mt.Partition(primAddr, f1Addr)

	gc.advanceClock(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + 100*time.Millisecond)
	cancelUncomm()
	uncommKey1 := <-uncommKey1Ch
	require.Error(t, <-uncommErr1)
	uncommKey2 := <-uncommKey2Ch
	require.Error(t, <-uncommErr2)

	curSR, ok := gc.coord.Table().Shard(shardID)
	require.True(t, ok)
	f2Row, ok := gc.coord.Table().Node(f2)
	require.True(t, ok)
	_, err := gc.coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         shardID,
		ExpectedEpoch:   curSR.Epoch,
		ExpectedTerm:    curSR.Term,
		NodeID:          f2,
		CandidateBootID: f2Row.BootID,
		CandidateTerm:   1,
		NewInSync:       []string{f2, f1},
	})
	require.NoError(t, err)

	waitUntil(t, 10*time.Second, "f2 opens at Term 2 with f1 truncated in-band", func() bool {
		gc.advanceClock(50 * time.Millisecond)
		gc.sendAllReports(ctx)
		_ = gc.ctrl.Step(ctx)
		sr, ok := gc.coord.Table().Shard(shardID)
		return ok && sr.Primary == f2 && sr.Term == 2 && sr.MinCommittedTerm == 2 && f2Node.Replica(shardID).IsOpen()
	})
	_, err = gc.client.RefreshTable(ctx)
	require.NoError(t, err)

	srTerm2, _ := gc.coord.Table().Shard(shardID)
	require.Equal(t, []string{f2, f1}, srTerm2.InSync, "InSync must stay [f2, f1] without shrinking")
	require.Zero(t, catchupStartsBeforeHeal.Load(), "f1 must truncate stale Term 1 suffix in-band without full snapshot catchup")
	require.False(t, gc.nodes[f1].Replica(shardID).NeedsCatchup(), "f1 must not latch NeedsCatchup")

	// 5. Commit 2 divergent Term 2 writes through cluster.Client.
	var term2Keys []string
	for range 2 {
		seq++
		var key string
		var wErr error
		runWithClock(func() {
			opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			key, _, wErr = wl.Write(opCtx, seq, 128)
		})
		require.NoError(t, wErr)
		term2Keys = append(term2Keys, key)
	}
	wl.DrainAllReplicas(t, ctx, "Term 2 on f2+f1", runWithClock)

	for _, uk := range []string{uncommKey1, uncommKey2} {
		res, rErr := wl.ReadReplica(ctx, gc.nodes[f1], shardID, uk)
		require.NoError(t, rErr)
		require.False(t, res.Present, "truncated uncommitted write %s must stay absent on f1", uk)
	}

	// 6. Heal old primary and verify full 3-way convergence + zero leaked writes.
	primHealed.Store(true)
	gc.nodePart[prim].Store(false)
	gc.mt.Heal(primAddr, f1Addr)
	gc.mt.Heal(primAddr, f2Addr)

	ticks := 0
	waitUntil(t, 10*time.Second, "healed old primary truncates/catches up and rejoins RF=3 InSync", func() bool {
		gc.advanceClock(25 * time.Millisecond)
		ticks++
		if ticks%4 == 0 {
			gc.sendAllReports(ctx)
			_ = gc.ctrl.Step(ctx)
		}
		sr, ok := gc.coord.Table().Shard(shardID)
		return ok && len(sr.InSync) == 3 && sr.MinCommittedTerm == sr.Term && f2Node.Replica(shardID).IsOpen()
	})

	if rep := f2Node.Replica(shardID).Replicator(); rep != nil {
		runWithClock(func() {
			fCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			_, err = rep.FlushPeers(fCtx)
		})
		require.NoError(t, err)
	}
	wl.DrainAllReplicas(t, ctx, "final RF=3 convergence", runWithClock)

	f2Term, f2Dur, _, f2Hash := f2Store.WALState()
	require.Equal(t, uint64(2), f2Term)
	for _, peerID := range []string{f1, prim} {
		pTerm, pDur, _, pHash := gateNodeStore(gc.nodes[peerID], f.Kind(), shardID).WALState()
		require.Equal(t, f2Term, pTerm, "replica %s WAL term mismatch", peerID)
		require.Equal(t, f2Dur, pDur, "replica %s WAL durableLSN mismatch", peerID)
		require.Equal(t, f2Hash, pHash, "replica %s WAL prefixHash mismatch", peerID)
	}

	allCommitted := append(slices.Clone(baselineKeys), term2Keys...)
	for _, nid := range []string{f2, f1, prim} {
		for _, ck := range allCommitted {
			res, rErr := wl.ReadReplica(ctx, gc.nodes[nid], shardID, ck)
			require.NoError(t, rErr)
			require.True(t, res.Present, "replica %s missing committed key %s", nid, ck)
		}
		for _, uk := range []string{uncommKey1, uncommKey2} {
			res, rErr := wl.ReadReplica(ctx, gc.nodes[nid], shardID, uk)
			require.NoError(t, rErr)
			require.False(t, res.Present, "replica %s leaked uncommitted key %s", nid, uk)
		}
	}
	wl.VerifyReplicaParity(t, ctx, "final_partition_convergence")
}

// runGatePowerLossTornPageAndReorderSubsetDurabilityForFactory runs multi-round
// RF=2 and RF=3 TornPage + ReorderSubset crash-recovery chaos under live traffic
// for any gateEngineFactory.
func runGatePowerLossTornPageAndReorderSubsetDurabilityForFactory(t *testing.T, f gateEngineFactory) {
	profiles := []struct {
		name string
		rf   int
	}{
		{name: "RF2", rf: 2},
		{name: "RF3", rf: 3},
	}

	for profIdx, prof := range profiles {
		t.Run(prof.name, func(t *testing.T) {
			ctx := context.Background()
			rng := sim.NewRand(uint64(profIdx+1)*424242 + 17 + uint64(f.Kind())*97)

			specs := make([]gateNodeSpec, prof.rf)
			azs := []string{"az-a", "az-b", "az-c"}
			for i := range prof.rf {
				specs[i] = gateNodeSpec{
					ID: fmt.Sprintf("n%d", i+1),
					AZ: azs[i%len(azs)],
				}
			}

			opts := gateClusterOpts{
				baseMS:          1_762_000_000_000 + int64(profIdx)*100_000 + int64(f.Kind())*10_000,
				nodes:           specs,
				rf:              prof.rf,
				walSegmentBytes: 64 << 10,
				reportInterval:  300 * time.Millisecond,
			}
			f.ConfigureNode(&opts, 1)
			gc := newGateCluster(t, opts)

			shardIDs := f.ShardIDs(gc.coord.Table())
			require.Len(t, shardIDs, 1)
			shardID := shardIDs[0]
			wl := f.NewWorkload(t, gc, uint64(profIdx+1)*1000+uint64(f.Kind()))

			bootGen := make(map[string]int, prof.rf)
			for _, id := range gc.nodeOrder {
				bootGen[id] = 1
			}
			nextBootID := func(nodeID string) string {
				bootGen[nodeID]++
				return fmt.Sprintf("%s-boot-%d", nodeID, bootGen[nodeID])
			}
			runWithClock := func(fn func()) { gateRunWithClock(t, gc, fn) }

			waitPrimaryOpen := func(desc string) {
				t.Helper()
				ticks := 0
				waitUntil(t, 10*time.Second, desc, func() bool {
					gc.advanceClock(20 * time.Millisecond)
					ticks++
					if ticks%5 == 0 {
						gc.sendAllReports(ctx)
						_ = gc.ctrl.Step(ctx)
					}
					sr, ok := gc.coord.Table().Shard(shardID)
					if !ok || sr.Primary == "" || sr.MinCommittedTerm < sr.Term {
						return false
					}
					n := gc.nodes[sr.Primary]
					return n != nil && n.Replica(shardID) != nil && n.Replica(shardID).IsOpen()
				})
				gc.sendAllReports(ctx)
				_, _ = gc.client.RefreshTable(ctx)
			}

			waitFullISR := func(desc string) {
				t.Helper()
				ticks := 0
				waitUntil(t, 10*time.Second, desc, func() bool {
					gc.advanceClock(20 * time.Millisecond)
					ticks++
					if ticks%5 == 0 {
						gc.sendAllReports(ctx)
						_ = gc.ctrl.Step(ctx)
					}
					sr, ok := gc.coord.Table().Shard(shardID)
					if !ok || sr.Primary == "" || len(sr.InSync) != prof.rf || sr.MinCommittedTerm < sr.Term {
						return false
					}
					n := gc.nodes[sr.Primary]
					return n != nil && n.Replica(shardID) != nil && n.Replica(shardID).IsOpen()
				})
				gc.sendAllReports(ctx)
				_, _ = gc.client.RefreshTable(ctx)
			}

			var seq atomic.Uint64
			writeOne := func(opTimeout time.Duration, allowTransient bool) (bool, error) {
				s := seq.Add(1)
				opCtx, cancel := context.WithTimeout(ctx, opTimeout)
				defer cancel()
				key, outcome, wErr := wl.Write(opCtx, s, 2048)
				if wErr != nil {
					if outcome == gateWriteRejected || !allowTransient || !wl.IsTransientErr(wErr) {
						return false, fmt.Errorf("Write(seq=%d, outcome=%v): %w", s, outcome, wErr)
					}
					return false, nil
				}
				if outcome != gateWriteAcked {
					return false, fmt.Errorf("Write(seq=%d) returned non-acked outcome=%v with nil err", s, outcome)
				}
				uOutcome, uErr := wl.Update(opCtx, key, seq.Add(1), 512)
				if uErr != nil && (uOutcome == gateWriteRejected || !allowTransient || !wl.IsTransientErr(uErr)) {
					return true, fmt.Errorf("Update(%s, outcome=%v): %w", key, uOutcome, uErr)
				}
				return true, nil
			}

			runSyncBurst := func(phase string, count int, deleteOne bool, requireAcked int) {
				t.Helper()
				acked := 0
				for range count {
					var (
						ok  bool
						err error
					)
					runWithClock(func() { ok, err = writeOne(3*time.Second, true) })
					require.NoError(t, err, "%s: unexpected foreground write error", phase)
					if ok {
						acked++
					}
				}
				require.GreaterOrEqual(t, acked, requireAcked,
					"%s: acknowledged foreground writes (%d) below required minimum (%d)", phase, acked, requireAcked)
				if deleteOne {
					live := wl.TrackedLiveKeys()
					if len(live) > 0 {
						var (
							dOutcome gateWriteOutcome
							dErr     error
						)
						runWithClock(func() {
							opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
							defer cancel()
							dOutcome, dErr = wl.Delete(opCtx, live[0])
						})
						if dErr != nil && (dOutcome == gateWriteRejected || !wl.IsTransientErr(dErr)) {
							t.Fatalf("%s: unexpected foreground Delete(%s) error (outcome=%v): %v", phase, live[0], dOutcome, dErr)
						}
					}
				}
			}

			crashWithLiveTraffic := func(targets []string, modes []sim.PowerLossMode) {
				stopWrites := make(chan struct{})
				writerDone := make(chan struct{})
				var bgErr atomic.Pointer[error]
				go func() {
					defer close(writerDone)
					for {
						select {
						case <-stopWrites:
							return
						default:
							if _, err := writeOne(400*time.Millisecond, true); err != nil {
								bgErr.CompareAndSwap(nil, &err)
								return
							}
						}
					}
				}()
				for range 4 {
					gc.advanceClock(2 * time.Millisecond)
					time.Sleep(1 * time.Millisecond)
				}
				for i, nid := range targets {
					gc.crashNode(nid, modes[i])
				}
				close(stopWrites)
				runWithClock(func() { <-writerDone })
				if ep := bgErr.Load(); ep != nil {
					t.Fatalf("unexpected non-transient write error during live-traffic crash: %v", *ep)
				}
			}

			runSyncBurst("pre_fault", 4, true, 4)
			require.NotEmpty(t, wl.TrackedLiveKeys(), "pre_fault must produce non-empty verified effects")

			var tornCount, reorderCount int
			for round := range 6 {
				waitFullISR(fmt.Sprintf("round %d pre-crash full ISR", round))
				sr, _ := gc.coord.Table().Shard(shardID)
				prim := sr.Primary
				var followers []string
				for _, nid := range sr.InSync {
					if nid != prim {
						followers = append(followers, nid)
					}
				}
				foll := followers[rng.IntN(len(followers))]

				switch round {
				case 0:
					tornCount++
					crashWithLiveTraffic([]string{prim}, []sim.PowerLossMode{sim.PowerLossTornPage})
					gc.advanceClock(10 * time.Millisecond)
					gc.restartNode(prim, nextBootID(prim))
					gc.sendAllReports(ctx)
					_ = gc.ctrl.Step(ctx)
					waitPrimaryOpen("round 0 torn-page primary reboot open")
					waitFullISR("round 0 torn-page primary reboot full ISR")
				case 1:
					reorderCount++
					crashWithLiveTraffic([]string{foll}, []sim.PowerLossMode{sim.PowerLossReorderSubset})
					for range 8 {
						gc.advanceClock(300 * time.Millisecond)
						gc.sendAllReports(ctx)
					}
					_ = gc.ctrl.Step(ctx)
					waitPrimaryOpen("round 1 reorder follower down open")
					runSyncBurst("round_1_follower_down", 3, true, 2)
					gc.restartNode(foll, nextBootID(foll))
					waitFullISR("round 1 reorder follower rejoin full ISR")
				case 2:
					reorderCount++
					crashWithLiveTraffic([]string{prim}, []sim.PowerLossMode{sim.PowerLossReorderSubset})
					for range 8 {
						gc.advanceClock(300 * time.Millisecond)
						gc.sendAllReports(ctx)
					}
					_ = gc.ctrl.Step(ctx)
					waitPrimaryOpen("round 2 reorder primary failover open")
					runSyncBurst("round_2_primary_failover", 3, false, 2)
					gc.restartNode(prim, nextBootID(prim))
					waitFullISR("round 2 reorder primary rejoin full ISR")
				case 3:
					tornCount++
					for _, nid := range gc.nodeOrder {
						if n := gc.nodes[nid]; n != nil {
							wl.FlushForReclaim(ctx, n, shardID)
							_, _ = n.ReclaimSharedWAL()
						}
					}
					crashWithLiveTraffic([]string{foll}, []sim.PowerLossMode{sim.PowerLossTornPage})
					gc.advanceClock(15 * time.Millisecond)
					gc.restartNode(foll, nextBootID(foll))
					gc.sendAllReports(ctx)
					_ = gc.ctrl.Step(ctx)
					waitFullISR("round 3 torn-page follower rejoin full ISR")
				case 4:
					tornCount++
					reorderCount++
					targets := append([]string{prim}, followers...)
					modes := make([]sim.PowerLossMode, len(targets))
					modes[0] = sim.PowerLossTornPage
					for i := 1; i < len(modes); i++ {
						modes[i] = sim.PowerLossReorderSubset
					}
					crashWithLiveTraffic(targets, modes)
					gc.advanceClock(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + 100*time.Millisecond)
					slices.Reverse(targets)
					for _, nid := range targets {
						gc.restartNode(nid, nextBootID(nid))
					}
					gc.sendAllReports(ctx)
					_ = gc.ctrl.Step(ctx)
					waitPrimaryOpen("round 4 simultaneous mixed power-loss open")
					waitFullISR("round 4 simultaneous mixed power-loss full ISR")
				case 5:
					tornCount++
					reorderCount++
					crashWithLiveTraffic([]string{foll}, []sim.PowerLossMode{sim.PowerLossReorderSubset})
					gc.advanceClock(10 * time.Millisecond)
					gc.restartNode(foll, nextBootID(foll))
					waitFullISR("round 5 pre-primary-torn full ISR")
					curSR, _ := gc.coord.Table().Shard(shardID)
					crashWithLiveTraffic([]string{curSR.Primary}, []sim.PowerLossMode{sim.PowerLossTornPage})
					gc.advanceClock(10 * time.Millisecond)
					gc.restartNode(curSR.Primary, nextBootID(curSR.Primary))
					gc.sendAllReports(ctx)
					_ = gc.ctrl.Step(ctx)
					waitPrimaryOpen("round 5 post-torn primary open")
					waitFullISR("round 5 post-torn full ISR")
				}

				require.NoError(t, gc.coord.Table().ValidateInvariants())
				runSyncBurst(fmt.Sprintf("round_%d_post_recovery", round), 2, round%2 == 0, 2)
				require.NotEmpty(t, wl.TrackedLiveKeys(), "round_%d must have non-empty verified effects", round)
				wl.VerifyState(t, ctx, fmt.Sprintf("round_%d", round), runWithClock)
			}

			require.GreaterOrEqual(t, tornCount, 3)
			require.GreaterOrEqual(t, reorderCount, 3)

			waitFullISR("final quiescence full ISR")
			sr, _ := gc.coord.Table().Shard(shardID)
			if rep := gc.nodes[sr.Primary].Replica(shardID).Replicator(); rep != nil {
				var fErr error
				runWithClock(func() {
					fCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
					defer cancel()
					_, fErr = rep.FlushPeers(fCtx)
				})
				require.NoError(t, fErr)
			}
			wl.DrainAllReplicas(t, ctx, "final_quiescence", runWithClock)
			wl.VerifyState(t, ctx, "final_quiescence", runWithClock)
			wl.VerifyReplicaParity(t, ctx, "final_quiescence")
		})
	}
}

// runGateAcceptanceTinyLimitsForFactory configures a 3-node RF=3 cluster with
// a tiny overlay / staged-queue / capacity budget of a few records for f,
// exercises full -> reject -> backpressure -> release, then verifies crash +
// disk wipe + full catchup recovery and 100% durability/parity across all 3
// replicas.
func runGateAcceptanceTinyLimitsForFactory(t *testing.T, f gateEngineFactory) {
	ctx := context.Background()
	opts := gateClusterOpts{
		baseMS: 1_771_000_000_000 + int64(f.Kind())*100_000,
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
			{ID: "n3", AZ: "az-c"},
		},
		rf:                 3,
		walSegmentBytes:    32 << 10,
		disableLZ4WAL:      true,
		reportInterval:     200 * time.Millisecond,
		tailMaxRecords:     16,
		tailMaxBytes:       32 << 10,
		catchupLiveBufSize: 4,
		partitionable:      true,
	}
	f.TinyLimitsConfig(&opts)
	gc := newGateCluster(t, opts)

	shardIDs := f.ShardIDs(gc.coord.Table())
	require.Len(t, shardIDs, 1)
	shardID := shardIDs[0]

	for _, id := range gc.nodeOrder {
		gc.applyReplicaLimits(gc.nodes[id], shardIDs)
		f.ApplyTinyLimits(t, gc.nodes[id], shardIDs)
	}

	wl := f.NewWorkload(t, gc, 88_000+uint64(f.Kind()))
	runWithClock := func(fn func()) { gateRunWithClock(t, gc, fn) }

	// 1. Exercise full -> reject -> backpressure -> release on this engine kind.
	wl.ExerciseTinyLimits(t, ctx, runWithClock)
	wl.VerifyState(t, ctx, "after_tiny_budget_release", runWithClock)

	// 2. Crash a follower, wipe its disk, restart under tiny limits, and verify
	// full catchup + RF=3 convergence + zero data loss + replica parity.
	sr, ok := gc.coord.Table().Shard(shardID)
	require.True(t, ok)
	var victim string
	for _, nid := range sr.InSync {
		if nid != sr.Primary {
			victim = nid
			break
		}
	}
	require.NotEmpty(t, victim)

	gc.crashNode(victim, sim.PowerLossDropAll)
	for range 8 {
		gc.advanceClock(300 * time.Millisecond)
		gc.sendAllReports(ctx)
	}
	_ = gc.ctrl.Step(ctx)

	// Reclaim WAL on surviving nodes and replace victim disk with a fresh empty disk.
	for _, nid := range gc.nodeOrder {
		if n := gc.nodes[nid]; n != nil {
			wl.FlushForReclaim(ctx, n, shardID)
			_, _ = n.ReclaimSharedWAL()
		}
	}
	gc.disks[victim] = gc.newNodeDisk(99_000 + uint64(f.Kind()))
	// Keep the restarted victim isolated from peer RPCs while applying tiny
	// limits so background replication/catchup cannot race with limit overrides.
	victimAddr := gc.nodeSpecs[victim].Addr
	gc.mt.Isolate(victimAddr)
	restarted := gc.restartNode(victim, victim+"-boot-2")
	gc.applyReplicaLimits(restarted, shardIDs)
	f.ApplyTinyLimits(t, restarted, shardIDs)
	gc.mt.Unisolate(victimAddr)

	ticks := 0
	waitUntil(t, 15*time.Second, "wiped follower catches up under tiny limits and rejoins RF=3", func() bool {
		gc.advanceClock(25 * time.Millisecond)
		ticks++
		if ticks%4 == 0 {
			gc.sendAllReports(ctx)
			_ = gc.ctrl.Step(ctx)
		}
		cur, ok := gc.coord.Table().Shard(shardID)
		return ok && len(cur.InSync) == 3 && cur.MinCommittedTerm == cur.Term &&
			gc.nodes[cur.Primary] != nil && gc.nodes[cur.Primary].Replica(shardID).IsOpen()
	})
	gc.sendAllReports(ctx)
	_, err := gc.client.RefreshTable(ctx)
	require.NoError(t, err)

	finalSR, _ := gc.coord.Table().Shard(shardID)
	if rep := gc.nodes[finalSR.Primary].Replica(shardID).Replicator(); rep != nil {
		runWithClock(func() {
			fCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			_, err = rep.FlushPeers(fCtx)
		})
		require.NoError(t, err)
	}
	wl.DrainAllReplicas(t, ctx, "tiny_limits_final", runWithClock)
	wl.VerifyState(t, ctx, "tiny_limits_final", runWithClock)
	wl.VerifyReplicaParity(t, ctx, "tiny_limits_final")
}

// =============================================================================
// Real-Clock Continuous-Writer Chaos Catchup Runner (for idem, kv, queue)
// =============================================================================

type factoryContinuousDisk struct {
	mu            sync.Mutex
	seed          uint64
	walFS         *sim.SimFS
	shards        map[uint32]*gateShardFS
	idemPebbleFS  *vfs.MemFS
	kvPebbleFS    *vfs.MemFS
	queuePebbleFS *vfs.MemFS
}

func newFactoryContinuousDisk(seed uint64, kind cluster.ShardKind) *factoryContinuousDisk {
	d := &factoryContinuousDisk{
		seed:   seed,
		walFS:  sim.NewSimFS(sim.NewRand(seed)),
		shards: make(map[uint32]*gateShardFS),
	}
	switch kind {
	case cluster.ShardKindIdem:
		d.idemPebbleFS = vfs.NewCrashableMem()
	case cluster.ShardKindKV:
		d.kvPebbleFS = vfs.NewCrashableMem()
	case cluster.ShardKindQueue:
		d.queuePebbleFS = vfs.NewCrashableMem()
	}
	return d
}

func (d *factoryContinuousDisk) shardFactory() cluster.ShardFSFactory {
	return func(shardID uint32, kind cluster.ShardKind) (sys.FileStore, sys.FileStore, sys.FileStore, error) {
		d.mu.Lock()
		defer d.mu.Unlock()
		sfs, ok := d.shards[shardID]
		if !ok {
			base := d.seed + uint64(shardID)*97
			sfs = &gateShardFS{
				cold:    sim.NewSimFS(sim.NewRand(base + 1)),
				catchup: sim.NewSimFS(sim.NewRand(base + 3)),
			}
			if kind != cluster.ShardKindIdem {
				sfs.aux = sim.NewSimFS(sim.NewRand(base + 2))
			}
			d.shards[shardID] = sfs
		}
		if kind == cluster.ShardKindIdem {
			return sfs.cold, nil, sfs.catchup, nil
		}
		return sfs.cold, sfs.aux, sfs.catchup, nil
	}
}

func (d *factoryContinuousDisk) crashAll(mode sim.PowerLossMode) {
	d.walFS.Crash(mode)
	d.mu.Lock()
	if d.idemPebbleFS != nil {
		d.idemPebbleFS = d.idemPebbleFS.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
	}
	if d.kvPebbleFS != nil {
		d.kvPebbleFS = d.kvPebbleFS.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
	}
	if d.queuePebbleFS != nil {
		d.queuePebbleFS = d.queuePebbleFS.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
	}
	shards := make([]*gateShardFS, 0, len(d.shards))
	for _, s := range d.shards {
		shards = append(shards, s)
	}
	d.mu.Unlock()
	for _, s := range shards {
		if s.cold != nil {
			s.cold.Crash(mode)
		}
		if s.aux != nil {
			s.aux.Crash(mode)
		}
		if s.catchup != nil {
			s.catchup.Crash(mode)
		}
	}
}

// runGateContinuousWriterChaosCatchupForFactory runs the continuous-writer
// chaos catchup gate (primary crash, follower disk wipe + paced chunked
// snapshot catchup, follower partition + tail-evicted rejoin catchup, shared
// WAL reclaim, primary transfer to wiped follower, linearizability & zero
// tail-overflow checks) for idem, kv, and queue engine factories.
func runGateContinuousWriterChaosCatchupForFactory(t *testing.T, f gateEngineFactory) {
	ctx := context.Background()
	tailMaxRecords := 128
	if testing.Short() {
		tailMaxRecords = 64
	}
	const catchupLiveBufSize = 16
	seed := uint64(9001 + int(f.Kind())*100)

	clk := sys.NewRealClock()
	leaseTTL := 350 * time.Millisecond
	maxDrift := 15 * time.Millisecond
	reportInterval := 40 * time.Millisecond

	nodeOrder := []string{"n1", "n2", "n3"}
	addrs := map[string]string{"n1": "n1:9200", "n2": "n2:9200", "n3": "n3:9200"}
	azs := map[string]string{"n1": "az-a", "n2": "az-b", "n3": "az-c"}

	mt := cluster.NewMemTransport(clk)
	coord := cluster.NewMemCoordinatorWithConfig(cluster.MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "n1",
		LeaderAddr: addrs["n1"],
		LeaseTTL:   leaseTTL,
		MaxDrift:   maxDrift,
	})

	initNodes := make([]cluster.NodeRow, len(nodeOrder))
	for i, id := range nodeOrder {
		initNodes[i] = cluster.NodeRow{
			ID:     id,
			Addr:   addrs[id],
			AZ:     azs[id],
			BootID: id + "-boot-1",
			Voter:  true,
		}
	}
	initCmd := cluster.Command{
		Type:       cluster.CmdInit,
		Nodes:      initNodes,
		RF:         3,
		LeaseTTLMS: leaseTTL.Milliseconds(),
		MaxDriftMS: maxDrift.Milliseconds(),
	}
	switch f.Kind() {
	case cluster.ShardKindIdem:
		initCmd.NumIdemShards = 1
	case cluster.ShardKindKV:
		initCmd.NumKVShards = 1
	case cluster.ShardKindQueue:
		initCmd.NumQueueShards = 1
	default:
		t.Fatalf("unexpected shard kind %d", f.Kind())
	}
	_, err := coord.Propose(ctx, initCmd)
	require.NoError(t, err)

	cCtx, cCancel := context.WithCancel(ctx)
	var (
		mu                 sync.RWMutex
		nodes              = make(map[string]*cluster.Node, 3)
		nodeCancels        = make(map[string]context.CancelFunc, 3)
		bootSeq            = make(map[string]int, 3)
		disks              = make(map[string]*factoryContinuousDisk, 3)
		nodePart           = make(map[string]*atomic.Bool, 3)
		catchupStarts      atomic.Int64
		catchupDoneRejects atomic.Int64
		catchupLiveErrors  atomic.Int64
		catchupChunks      atomic.Int64
		chunkDelayNS       atomic.Int64
		chunkDelayBudget   atomic.Int64
	)

	getNode := func(id string) *cluster.Node {
		mu.RLock()
		defer mu.RUnlock()
		return nodes[id]
	}
	pickLiveNode := func() *cluster.Node {
		mu.RLock()
		defer mu.RUnlock()
		for _, id := range nodeOrder {
			if n := nodes[id]; n != nil && !nodePart[id].Load() {
				return n
			}
		}
		return nil
	}

	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:         clk,
		LeaseTTL:      leaseTTL,
		MaxDrift:      maxDrift,
		NodeDeadAfter: 350 * time.Millisecond,
		StepInterval:  25 * time.Millisecond,
		ReplaceAfter:  5 * time.Minute,
		TransferPrimaryFunc: func(callCtx context.Context, fromNodeID string, shardID uint32, toNodeID string, expectedTerm uint64) error {
			n := pickLiveNode()
			if n == nil {
				return cluster.ErrPeerUnavailable
			}
			return n.SendTransferPrimary(callCtx, fromNodeID, shardID, toNodeID, expectedTerm)
		},
		PrimaryShrinkFunc: func(callCtx context.Context, primaryNodeID string, shardID uint32, targetNodeID string, expectedTerm, expectedEpoch uint64) error {
			n := pickLiveNode()
			if n == nil {
				return cluster.ErrPeerUnavailable
			}
			return n.SendPrimaryShrink(callCtx, primaryNodeID, shardID, targetNodeID, expectedTerm, expectedEpoch)
		},
	})

	applyLimits := func(n *cluster.Node) {
		if n == nil {
			return
		}
		for _, sr := range coord.Table().Shards {
			rep := n.Replica(sr.ShardID)
			if rep == nil {
				continue
			}
			rep.SetTailAndCatchupLimitsForTest(tailMaxRecords, catchupLiveBufSize)
		}
	}

	createAndStart := func(id, bootID string) error {
		d := disks[id]
		d.mu.Lock()
		var idemFS, kvFS, qFS vfs.FS
		if d.idemPebbleFS != nil {
			idemFS = d.idemPebbleFS
		}
		if d.kvPebbleFS != nil {
			kvFS = d.kvPebbleFS
		}
		if d.queuePebbleFS != nil {
			qFS = d.queuePebbleFS
		}
		d.mu.Unlock()

		ncfg := cluster.NodeConfig{
			NodeID:                      id,
			Addr:                        addrs[id],
			AZ:                          azs[id],
			BootID:                      bootID,
			Voter:                       true,
			RF:                          3,
			Clock:                       clk,
			Coordinator:                 &gatePartitionableCoord{inner: coord, nodeID: id, partitioned: nodePart[id]},
			Controller:                  ctrl,
			Transport:                   mt.Client(addrs[id]),
			WALFS:                       d.walFS,
			ShardFSFactory:              d.shardFactory(),
			WALSegmentBytes:             32 << 10,
			DisableLZ4WAL:               true,
			ReportInterval:              reportInterval,
			AckTimeout:                  250 * time.Millisecond,
			KeyTTL:                      24 * time.Hour,
			IdemPebbleCacheBytes:        32 << 20,
			IdemPebbleMemTableBytes:     2 << 20,
			IdemMinBlockCacheBytes:      4 << 20,
			IdemPebbleFS:                idemFS,
			KVPebbleFS:                  kvFS,
			KVCacheBytes:                32 << 20,
			KVMinBlockCacheBytes:        4 << 20,
			KVMemTableBytes:             1 << 20,
			KVCommitPersistInterval:     25 * time.Millisecond,
			KVCommitPersistMinInterval:  5 * time.Millisecond,
			KVSweepInterval:             10 * time.Minute,
			QueuePebbleFS:               qFS,
			QueueColdIndexMemTableBytes: 1 << 20,
			QueueMaintInterval:          200 * time.Millisecond,
		}
		n, err := cluster.NewNode(ncfg)
		if err != nil {
			return err
		}
		nCtx, nCancel := context.WithCancel(cCtx)
		mt.Register(addrs[id], func(rpcCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			switch msgID {
			case cluster.MsgCatchupStartReq:
				catchupStarts.Add(1)
			case cluster.MsgCatchupBlockChunkReq, cluster.MsgCatchupAuxChunkReq:
				if req, decErr := cluster.DecodeCatchupChunkReq(payload); decErr == nil && req.Filename != "" && req.Length > 0 {
					catchupChunks.Add(1)
					if delay := chunkDelayNS.Load(); delay > 0 && chunkDelayBudget.Add(-1) >= 0 {
						select {
						case <-rpcCtx.Done():
							return 0, nil, rpcCtx.Err()
						case <-time.After(time.Duration(delay)):
						}
					}
				}
			}
			respID, respPayload, rpcErr := n.HandleRPC(rpcCtx, msgID, payload)
			if rpcErr == nil {
				switch respID {
				case cluster.MsgCatchupDoneResp:
					if resp, decErr := cluster.DecodeCatchupDoneResp(respPayload); decErr == nil && !resp.OK {
						catchupDoneRejects.Add(1)
					}
				case cluster.MsgCatchupLiveAck:
					if ack, decErr := cluster.DecodeCatchupLiveAck(respPayload); decErr == nil && !ack.OK && ack.ErrMsg != "catchup receiver closing" {
						catchupLiveErrors.Add(1)
					}
				}
			}
			return respID, respPayload, rpcErr
		})
		if err := n.Start(nCtx); err != nil {
			nCancel()
			mt.Unregister(addrs[id])
			_ = n.Close()
			return err
		}
		mu.Lock()
		nodes[id] = n
		nodeCancels[id] = nCancel
		mu.Unlock()
		return nil
	}

	cleanup := func() {
		ctrl.Stop()
		cCancel()
		mu.Lock()
		cancels := nodeCancels
		nodeCancels = map[string]context.CancelFunc{}
		ns := nodes
		nodes = map[string]*cluster.Node{}
		mu.Unlock()
		for _, cfn := range cancels {
			if cfn != nil {
				cfn()
			}
		}
		for _, id := range nodeOrder {
			mt.Unregister(addrs[id])
			if n := ns[id]; n != nil {
				_ = n.Close()
			}
		}
		_ = coord.Close()
	}
	t.Cleanup(cleanup)

	for i, id := range nodeOrder {
		disks[id] = newFactoryContinuousDisk(seed+uint64((i+1)*1000), f.Kind())
		nodePart[id] = &atomic.Bool{}
		bootSeq[id] = 1
		require.NoError(t, createAndStart(id, fmt.Sprintf("%s-boot-1", id)))
	}

	waitAllOpenAndInSync := func(timeout time.Duration, wantInSync int, desc string) {
		t.Helper()
		waitUntil(t, timeout, desc, func() bool {
			tbl := coord.Table()
			if tbl == nil || len(tbl.Shards) == 0 {
				return false
			}
			for _, sr := range tbl.Shards {
				if sr.Primary == "" || sr.MinCommittedTerm < sr.Term || len(sr.InSync) < wantInSync {
					return false
				}
				pNode := getNode(sr.Primary)
				if pNode == nil {
					return false
				}
				rep := pNode.Replica(sr.ShardID)
				if rep == nil || !rep.IsOpen() || rep.Mode() != cluster.ModePrimary {
					return false
				}
				for _, peer := range sr.InSync {
					if peer == sr.Primary {
						continue
					}
					pn := getNode(peer)
					if pn == nil || pn.Replica(sr.ShardID) == nil || pn.Replica(sr.ShardID).NeedsCatchup() {
						return false
					}
				}
			}
			return true
		})
	}

	waitAllOpenAndInSync(10*time.Second, 3, "initial RF=3 open")
	for _, id := range nodeOrder {
		applyLimits(getNode(id))
		_, err := getNode(id).SendReport(ctx)
		require.NoError(t, err)
	}
	ctrl.Start(cCtx)

	client, err := cluster.NewClient(cluster.ClientConfig{
		Transport:    mt.Client("cont-factory-client"),
		Seeds:        []string{addrs["n1"], addrs["n2"], addrs["n3"]},
		Clock:        clk,
		MaxRetries:   6,
		RetryBackoff: 10 * time.Millisecond,
	})
	require.NoError(t, err)

	// Build a minimal gateCluster adapter so f.NewWorkload works seamlessly.
	specsMap := map[string]gateNodeSpec{
		"n1": {ID: "n1", Addr: addrs["n1"], AZ: azs["n1"]},
		"n2": {ID: "n2", Addr: addrs["n2"], AZ: azs["n2"]},
		"n3": {ID: "n3", Addr: addrs["n3"], AZ: azs["n3"]},
	}
	gcAdapter := &gateCluster{
		t:         t,
		clk:       sim.NewSimClock(time.Now().UTC()),
		mt:        mt,
		coord:     coord,
		ctrl:      ctrl,
		nodeOrder: nodeOrder,
		nodeSpecs: specsMap,
		client:    client,
	}
	wl := f.NewWorkload(t, gcAdapter, seed)
	shardIDs := f.ShardIDs(coord.Table())
	require.Len(t, shardIDs, 1)
	shardID := shardIDs[0]

	// Keep gcAdapter.clk aligned near real wall time for ULID clock-skew checks.
	syncAdapterClock := func() {
		nowMS := clk.NowMS()
		if diff := nowMS - gcAdapter.clk.NowMS(); diff > 0 {
			gcAdapter.clk.Advance(time.Duration(diff) * time.Millisecond)
		}
	}

	crashNode := func(id string) {
		nodePart[id].Store(true)
		mt.Isolate(addrs[id])
		mt.Unregister(addrs[id])
		mu.Lock()
		cfn := nodeCancels[id]
		delete(nodeCancels, id)
		n := nodes[id]
		delete(nodes, id)
		mu.Unlock()
		if cfn != nil {
			cfn()
		}
		disks[id].crashAll(sim.PowerLossDropAll)
		if n != nil {
			_ = n.Close()
		}
	}
	wipeDisk := func(id string) {
		idx := slices.Index(nodeOrder, id)
		mu.Lock()
		bSeq := bootSeq[id] + 1
		mu.Unlock()
		disks[id] = newFactoryContinuousDisk(seed+uint64(bSeq*7919)+uint64((idx+1)*1000), f.Kind())
	}
	restartNode := func(id string) {
		mu.Lock()
		bootSeq[id]++
		bid := fmt.Sprintf("%s-boot-%d", id, bootSeq[id])
		mu.Unlock()
		// Keep the restarted node isolated on MemTransport until tail/catchup
		// limits are applied so no HandleCatchupStart RPC can race with
		// SetTailAndCatchupLimitsForTest.
		nodePart[id].Store(false)
		mt.Isolate(addrs[id])
		require.NoError(t, createAndStart(id, bid))
		applyLimits(getNode(id))
		mt.Unisolate(addrs[id])
	}
	assertZeroTailOverflows := func() {
		t.Helper()
		for _, id := range nodeOrder {
			if n := getNode(id); n != nil {
				if rep := n.Replica(shardID); rep != nil && rep.Tail() != nil {
					require.Zero(t, rep.Tail().OverflowedSubscribers(), "node %s tail overflow", id)
				}
			}
		}
	}
	flushAndReclaimSurviving := func() int {
		total := 0
		for _, id := range nodeOrder {
			n := getNode(id)
			if n == nil || nodePart[id].Load() {
				continue
			}
			wl.FlushForReclaim(ctx, n, shardID)
			if wc := n.WALCoordinator(); wc != nil && wc.WAL() != nil {
				_ = wc.WAL().SealActiveSegment()
			}
			if r, rErr := n.ReclaimSharedWAL(); rErr == nil {
				total += r
			}
		}
		return total
	}

	// Seed initial records (large enough to spill/checkpoint real multi-chunk data).
	seedCount := 24
	if testing.Short() {
		seedCount = 12
	}
	var seq atomic.Uint64
	for range seedCount {
		syncAdapterClock()
		s := seq.Add(1)
		_, outcome, wErr := wl.Write(ctx, s, 4<<10)
		require.NoError(t, wErr)
		require.Equal(t, gateWriteAcked, outcome)
	}
	flushAndReclaimSurviving()

	// Start continuous background writer goroutine.
	var (
		inFaultWindow       atomic.Bool
		inCatchupWindow     atomic.Bool
		pauseMu             sync.RWMutex
		totalWrites         atomic.Int64
		ackedWrites         atomic.Int64
		readOps             atomic.Int64
		writesDuringCatchup atomic.Int64
		ackedDuringCatchup  atomic.Int64
		fatalMu             sync.Mutex
		fatalErrs           []error
	)
	recordFatal := func(format string, args ...any) {
		fatalMu.Lock()
		fatalErrs = append(fatalErrs, fmt.Errorf(format, args...))
		fatalMu.Unlock()
	}

	stopCh := make(chan struct{})
	var writerWG sync.WaitGroup
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		rng := rand.New(rand.NewPCG(seed*17389+3, seed+4099))
		ticker := time.NewTicker(1 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
			}
			pauseMu.RLock()
			syncAdapterClock()
			inCatchup := inCatchupWindow.Load()
			opCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			s := seq.Add(1)
			switch s % 10 {
			case 2:
				live := wl.TrackedLiveKeys()
				if len(live) > 0 {
					key := live[rng.IntN(len(live))]
					res, rErr := wl.Read(opCtx, key)
					if rErr != nil && !wl.IsTransientErr(rErr) {
						recordFatal("Read(%s) err: %v", key, rErr)
					} else if rErr == nil {
						if !res.Present {
							recordFatal("Read(%s) lost live acked record", key)
						}
						readOps.Add(1)
					}
				}
			case 5:
				live := wl.TrackedLiveKeys()
				if len(live) > 0 {
					key := live[rng.IntN(len(live))]
					totalWrites.Add(1)
					if inCatchup {
						writesDuringCatchup.Add(1)
					}
					outcome, uErr := wl.Update(opCtx, key, s, 512)
					if outcome == gateWriteAcked {
						ackedWrites.Add(1)
						if inCatchup || inCatchupWindow.Load() {
							ackedDuringCatchup.Add(1)
						}
					} else if uErr != nil && !wl.IsTransientErr(uErr) {
						recordFatal("Update(%s) err: %v", key, uErr)
					}
				}
			case 9:
				live := wl.TrackedLiveKeys()
				if len(live) > 16 {
					totalWrites.Add(1)
					if inCatchup {
						writesDuringCatchup.Add(1)
					}
					outcome, dErr := wl.Delete(opCtx, live[0])
					if outcome == gateWriteAcked {
						ackedWrites.Add(1)
						if inCatchup || inCatchupWindow.Load() {
							ackedDuringCatchup.Add(1)
						}
					} else if dErr != nil && !wl.IsTransientErr(dErr) {
						recordFatal("Delete(%s) err: %v", live[0], dErr)
					}
				}
			default:
				totalWrites.Add(1)
				if inCatchup {
					writesDuringCatchup.Add(1)
				}
				_, outcome, wErr := wl.Write(opCtx, s, 512)
				if outcome == gateWriteAcked {
					ackedWrites.Add(1)
					if inCatchup || inCatchupWindow.Load() {
						ackedDuringCatchup.Add(1)
					}
				} else if wErr != nil && !wl.IsTransientErr(wErr) {
					recordFatal("Write(%d) err: %v", s, wErr)
				}
			}
			cancel()
			pauseMu.RUnlock()
		}
	}()

	waitAllDurableCommittedApplied := func(phase string) {
		t.Helper()
		waitUntil(t, 8*time.Second, phase+": all replicas converge durable/committed/applied", func() bool {
			cur, _ := coord.Table().Shard(shardID)
			pNode := getNode(cur.Primary)
			if pNode == nil {
				return false
			}
			// WALState returns (term, durableLSN, stagedLSN, prefixHash).
			pStore := gateNodeStore(pNode, f.Kind(), shardID)
			_, wantDurLSN, _, _ := pStore.WALState()
			if wantDurLSN == 0 {
				return false
			}
			for _, id := range nodeOrder {
				n := getNode(id)
				if n == nil {
					return false
				}
				st := gateNodeStore(n, f.Kind(), shardID)
				_, gotDurLSN, _, _ := st.WALState()
				if gotDurLSN < wantDurLSN || st.CommittedLSN() < wantDurLSN || st.AppliedLSN() < wantDurLSN {
					return false
				}
			}
			return true
		})
	}

	syncAdapterNodes := func() {
		mu.Lock()
		cp := make(map[string]*cluster.Node, len(nodes))
		for k, v := range nodes {
			cp[k] = v
		}
		mu.Unlock()
		gcAdapter.nodes = cp
	}

	verifySettled := func(phase string) {
		t.Helper()
		pauseMu.Lock()
		defer pauseMu.Unlock()
		waitAllDurableCommittedApplied(phase)
		syncAdapterNodes()
		wl.DrainAllReplicas(t, ctx, phase, func(fn func()) { fn() })
		wl.VerifyState(t, ctx, phase, func(fn func()) { fn() })
		wl.VerifyReplicaParity(t, ctx, phase)
	}

	waitUntil(t, 5*time.Second, "continuous writer warm up", func() bool {
		return ackedWrites.Load() >= 25
	})

	// Fault 1: Primary crash + failover + restart.
	{
		sr, _ := coord.Table().Shard(shardID)
		crashedPrimary := sr.Primary
		assertZeroTailOverflows()
		ackedBeforeFault1 := ackedWrites.Load()
		inFaultWindow.Store(true)
		crashNode(crashedPrimary)
		waitUntil(t, 8*time.Second, "failover away from crashed primary", func() bool {
			cur, ok := coord.Table().Shard(shardID)
			if !ok || cur.Primary == "" || cur.Primary == crashedPrimary || cur.MinCommittedTerm < cur.Term {
				return false
			}
			n := getNode(cur.Primary)
			return n != nil && n.Replica(shardID) != nil && n.Replica(shardID).IsOpen()
		})
		waitUntil(t, 5*time.Second, "writes acknowledged on new primary during fault 1", func() bool {
			return ackedWrites.Load() > ackedBeforeFault1+5
		})
		doneRejectsBefore := catchupDoneRejects.Load()
		inCatchupWindow.Store(true)
		restartNode(crashedPrimary)
		waitAllOpenAndInSync(12*time.Second, 3, "crashed primary rejoins RF=3")
		inCatchupWindow.Store(false)
		inFaultWindow.Store(false)
		require.Equal(t, doneRejectsBefore, catchupDoneRejects.Load())
		require.Greater(t, ackedWrites.Load(), ackedBeforeFault1+5, "fault 1 window must have acknowledged traffic")
		assertZeroTailOverflows()
		verifySettled("after_fault1_primary_crash")
	}

	// Fault 2: Follower disk wipe + full snapshot catchup under continuous writes.
	sr2, _ := coord.Table().Shard(shardID)
	var wipeNode string
	for _, id := range nodeOrder {
		if id != sr2.Primary {
			wipeNode = id
			break
		}
	}
	{
		assertZeroTailOverflows()
		inFaultWindow.Store(true)
		crashNode(wipeNode)
		waitUntil(t, 8*time.Second, "wiped follower shrunk out of InSync", func() bool {
			cur, _ := coord.Table().Shard(shardID)
			return !slices.Contains(cur.InSync, wipeNode) && cur.Primary != "" && cur.Primary != wipeNode && cur.MinCommittedTerm >= cur.Term
		})
		flushAndReclaimSurviving()
		wipeDisk(wipeNode)

		doneRejectsBefore := catchupDoneRejects.Load()
		chunksBefore := catchupChunks.Load()
		writesWinBefore := writesDuringCatchup.Load()
		ackedWinBefore := ackedDuringCatchup.Load()
		chunkDelayBudget.Store(16)
		chunkDelayNS.Store(int64(15 * time.Millisecond))
		inCatchupWindow.Store(true)
		restartNode(wipeNode)
		waitAllOpenAndInSync(15*time.Second, 3, "wiped follower completes full catchup and rejoins RF=3")
		inCatchupWindow.Store(false)
		chunkDelayNS.Store(0)
		inFaultWindow.Store(false)

		require.Equal(t, doneRejectsBefore, catchupDoneRejects.Load())
		require.Zero(t, catchupLiveErrors.Load())
		require.Greater(t, catchupChunks.Load(), chunksBefore, "fault 2 wiped follower catchup must stream snapshot chunks")
		require.Greater(t, writesDuringCatchup.Load(), writesWinBefore, "fault 2 catchup window must see continuous writes")
		require.Greater(t, ackedDuringCatchup.Load(), ackedWinBefore, "fault 2 catchup window must see acked writes")
		assertZeroTailOverflows()
		verifySettled("after_fault2_follower_wipe")
	}

	// Fault 3: Follower network partition + guaranteed tail-evicted rejoin catchup.
	{
		sr3, _ := coord.Table().Shard(shardID)
		var partNode string
		for _, id := range nodeOrder {
			if id != sr3.Primary && id != wipeNode {
				partNode = id
				break
			}
		}
		if partNode == "" {
			partNode = wipeNode
		}
		assertZeroTailOverflows()
		inFaultWindow.Store(true)
		nodePart[partNode].Store(true)
		mt.Isolate(addrs[partNode])
		_, partDurLSN, _, _ := gateNodeStore(getNode(partNode), f.Kind(), shardID).WALState()

		// Wait until the partitioned follower is shrunk out of InSync AND both
		// the primary's in-memory tail AND on-disk WAL have genuinely evicted
		// past partDurLSN+1 so healing MUST execute snapshot catch-up rather
		// than delta WAL/tail replay.
		waitUntil(t, 15*time.Second, "partitioned follower shrunk and tail+WAL evicted past follower durable LSN", func() bool {
			cur, ok := coord.Table().Shard(shardID)
			if !ok || slices.Contains(cur.InSync, partNode) || cur.Primary == "" || cur.Primary == partNode {
				return false
			}
			pNode := getNode(cur.Primary)
			if pNode == nil {
				return false
			}
			pRep := pNode.Replica(shardID)
			if pRep == nil || pRep.Tail() == nil {
				return false
			}
			if pRep.Tail().MinLSN() <= partDurLSN+1 {
				return false
			}
			flushAndReclaimSurviving()
			walMin := pNode.WALCoordinator().WAL().ShardMinRetainedLSN(shardID)
			return walMin > partDurLSN+1
		})

		curBeforeHeal, _ := coord.Table().Shard(shardID)
		pRepBeforeHeal := getNode(curBeforeHeal.Primary).Replica(shardID)
		require.NotNil(t, pRepBeforeHeal.Tail())
		primaryTailFirst := pRepBeforeHeal.Tail().MinLSN()
		_, followerDurBeforeHeal, _, _ := gateNodeStore(getNode(partNode), f.Kind(), shardID).WALState()
		require.Less(t, followerDurBeforeHeal, primaryTailFirst,
			"follower durable LSN (%d) must be strictly less than primary retained tail first LSN (%d)",
			followerDurBeforeHeal, primaryTailFirst)

		doneRejectsBefore := catchupDoneRejects.Load()
		chunksBefore := catchupChunks.Load()
		writesWinBefore := writesDuringCatchup.Load()
		ackedWinBefore := ackedDuringCatchup.Load()
		chunkDelayBudget.Store(12)
		chunkDelayNS.Store(int64(12 * time.Millisecond))
		inCatchupWindow.Store(true)
		nodePart[partNode].Store(false)
		mt.Unisolate(addrs[partNode])
		waitAllOpenAndInSync(15*time.Second, 3, "healed follower completes catchup and rejoins RF=3")
		inCatchupWindow.Store(false)
		chunkDelayNS.Store(0)
		inFaultWindow.Store(false)

		require.Equal(t, doneRejectsBefore, catchupDoneRejects.Load())
		require.Zero(t, catchupLiveErrors.Load())
		require.Greater(t, catchupChunks.Load(), chunksBefore,
			"fault 3 tail-evicted follower catchup must stream snapshot chunks (chunks > 0)")
		require.Greater(t, writesDuringCatchup.Load(), writesWinBefore, "fault 3 catchup window must see continuous writes")
		require.Greater(t, ackedDuringCatchup.Load(), ackedWinBefore, "fault 3 catchup window must see acked writes")
		assertZeroTailOverflows()
		verifySettled("after_fault3_follower_partition")
	}

	close(stopCh)
	writerWG.Wait()
	fatalMu.Lock()
	errs := slices.Clone(fatalErrs)
	fatalMu.Unlock()
	require.Empty(t, errs, "continuous writer fatal errors: %v", errs)
	require.Positive(t, writesDuringCatchup.Load(), "expected continuous writes during catchup windows")
	require.Positive(t, ackedDuringCatchup.Load(), "expected acked continuous writes during catchup windows")
	require.Positive(t, readOps.Load(), "expected concurrent reads")

	// convergence (durableLSN, CommittedLSN, AppliedLSN) + shared WAL reclaim
	// + transfer primary to wiped follower.
	waitAllDurableCommittedApplied("before_reclaim")

	for _, id := range nodeOrder {
		n := getNode(id)
		wl.FlushForReclaim(ctx, n, shardID)
		_, err := n.ReclaimSharedWAL()
		require.NoError(t, err)
		require.False(t, n.WALCoordinator().WAL().IsShardForgotten(shardID))
	}

	curSR, _ := coord.Table().Shard(shardID)
	if curSR.Primary != wipeNode {
		trCtx, trCancel := context.WithTimeout(ctx, 5*time.Second)
		require.NoError(t, client.TransferPrimary(trCtx, shardID, wipeNode))
		trCancel()
	}

	// Verify final linearizability directly on the wiped-and-caught-up follower.
	verifySettled("final_on_wiped_follower")
	assertZeroTailOverflows()
	for _, id := range nodeOrder {
		rep := getNode(id).Replica(shardID)
		require.Zero(t, rep.ActiveCatchupSessions())
	}
	require.Zero(t, catchupDoneRejects.Load())
	require.Zero(t, catchupLiveErrors.Load())

	t.Logf("continuous chaos catchup [%s] PASSED: totalWrites=%d acked=%d reads=%d catchupWrites=%d catchupAcked=%d catchupStarts=%d chunks=%d",
		f.Name(), totalWrites.Load(), ackedWrites.Load(), readOps.Load(),
		writesDuringCatchup.Load(), ackedDuringCatchup.Load(), catchupStarts.Load(), catchupChunks.Load())
}
