package engine_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/cold"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/oklog/ulid/v2"
)

const (
	repSubStatusAfterRun  uint8 = 1
	repSubStatusScheduled uint8 = 2
	repSubStatusAborted   uint8 = 3
	repSubStatusRejected  uint8 = 4

	repMetaFlagForcePlan uint8 = 1 << 0
	repMetaFlagHasAI     uint8 = 1 << 1
)

type repID struct {
	RunID      ulid.ULID
	FunctionID uuid.UUID
	AccountID  uuid.UUID
}

type repClaimSpec struct {
	ID  repID
	Key string
}

type repLease struct {
	acquired bool
	token    uint64
	release  func(context.Context) error
}

func (l repLease) Claimed() bool { return l.acquired }

func (l repLease) Release(ctx context.Context) error {
	if l.release == nil {
		return nil
	}
	return l.release(ctx)
}

func repDigestExplicit(domain byte, acct uuid.UUID, key string) statestore.Key128 {
	buf := make([]byte, 1+16+len(key))
	buf[0] = domain
	copy(buf[1:17], acct[:])
	copy(buf[17:], key)
	sum := sha256.Sum256(buf)
	var out statestore.Key128
	copy(out[:], sum[:16])
	out[0] &= 0xFC
	return out
}

func repDigestImplicit(domain byte, acct, fn uuid.UUID, id ulid.ULID) statestore.Key128 {
	var buf [1 + 16 + 16 + 16]byte
	buf[0] = domain
	copy(buf[1:17], acct[:])
	copy(buf[17:33], fn[:])
	copy(buf[33:49], id[:])
	h1 := xxhash.Sum64(buf[:])
	buf[0] = domain ^ 0x80
	h2 := xxhash.Sum64(buf[:])
	var out statestore.Key128
	binary.LittleEndian.PutUint64(out[0:8], h1)
	binary.LittleEndian.PutUint64(out[8:16], h2)
	out[0] = (out[0] & 0xFC) | 0x01
	return out
}

func repClaimKey(spec repClaimSpec) statestore.Key128 {
	if spec.Key != "" {
		return repDigestExplicit(0x03, spec.ID.AccountID, spec.Key)
	}
	return repDigestImplicit(0x04, spec.ID.AccountID, spec.ID.FunctionID, spec.ID.RunID)
}

func repRecordKeys(id repID, idemKey string) statestore.RecordKeys {
	if idemKey != "" {
		return statestore.RecordKeys{
			LocalKeys: []statestore.Key128{repDigestExplicit(0x01, id.AccountID, idemKey)},
			GlobalKey: &statestore.GlobalKeyRef{
				Namespace: id.AccountID.String(),
				Key:       idemKey,
			},
		}
	}
	return statestore.RecordKeys{
		LocalKeys: []statestore.Key128{repDigestImplicit(0x02, id.AccountID, id.FunctionID, id.RunID)},
	}
}

func makeRepRunID(seed uint64) repID {
	runID := ulid.MustNew(1_700_000_000_000+seed, nil)
	return repID{
		RunID:      runID,
		FunctionID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fn-rep")),
		AccountID:  uuid.NewSHA1(uuid.NameSpaceOID, []byte("acct-rep")),
	}
}

func makeRepCreateState(id repID, idemKey string) statestore.CreateRecordReq {
	return statestore.CreateRecordReq{
		ID: id.RunID,
		Meta: statestore.RecordMeta{
			ID:           id.RunID,
			Body:         []byte(fmt.Sprintf(`{"v":1,"k":%q}`, idemKey)),
			AuxVersion:   2,
			StartedAtSet: true,
			StartedAtMS:  time.Unix(1_700_000_000, 0).UTC().UnixMilli(),
		},
		Events: [][]byte{[]byte(`{"name":"rep/event","data":{"n":1}}`)},
		Keys:   repRecordKeys(id, idemKey),
	}
}

func extCreate(ctx context.Context, eng *engine.Engine, req statestore.CreateRecordReq) (statestore.RecordSections, error) {
	return eng.CreateRecord(ctx, req)
}

func extMigrate(ctx context.Context, eng *engine.Engine, req statestore.CreateRecordReq) error {
	req.ReplaceIfExists = true
	_, err := eng.CreateRecord(ctx, req)
	return err
}

func extAppendItem(ctx context.Context, eng *engine.Engine, id repID, itemID string, data []byte, delta int64) (bool, error) {
	res, err := eng.AppendItem(ctx, statestore.AppendItemReq{
		ID:            id.RunID,
		ItemID:        itemID,
		Data:          data,
		MetaSizeDelta: delta,
	})
	return res.HasPending, err
}

func extDelete(ctx context.Context, eng *engine.Engine, id repID) error {
	return eng.DeleteRecord(ctx, statestore.DeleteRecordReq{ID: id.RunID})
}

func extExists(ctx context.Context, eng *engine.Engine, id repID) (bool, error) {
	return eng.RecordExists(ctx, id.RunID)
}

func extLoadAll(ctx context.Context, eng *engine.Engine, id repID) (statestore.RecordSections, error) {
	return eng.LoadSections(ctx, id.RunID, statestore.SectionMeta|statestore.SectionEvents|statestore.SectionItems|statestore.SectionOrder)
}

func extLoadMeta(ctx context.Context, eng *engine.Engine, id repID) (statestore.RecordMeta, error) {
	sec, err := eng.LoadSections(ctx, id.RunID, statestore.SectionMeta|statestore.SectionOrder)
	if err != nil {
		return statestore.RecordMeta{}, err
	}
	return sec.Meta, nil
}

func extLoadItems(ctx context.Context, eng *engine.Engine, id repID) (map[string][]byte, error) {
	sec, err := eng.LoadSections(ctx, id.RunID, statestore.SectionItems)
	if errors.Is(err, statestore.ErrNotFound) {
		return map[string][]byte{}, nil
	}
	if err != nil {
		return nil, err
	}
	if sec.Items == nil {
		return map[string][]byte{}, nil
	}
	return sec.Items, nil
}

func extLoadPending(ctx context.Context, eng *engine.Engine, id repID) ([]string, error) {
	sec, err := eng.LoadSections(ctx, id.RunID, statestore.SectionPending)
	if errors.Is(err, statestore.ErrNotFound) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	if sec.Pending == nil {
		return []string{}, nil
	}
	return sec.Pending, nil
}

func extLookupIdem(ctx context.Context, eng *engine.Engine, id repID, key string) (statestore.TTLKeyResult, error) {
	return eng.LookupLocalKey(ctx, repDigestExplicit(0x01, id.AccountID, key))
}

func extAcquireClaim(ctx context.Context, eng *engine.Engine, spec repClaimSpec) (repLease, uint64, error) {
	ck := repClaimKey(spec)
	lease, err := eng.AcquireLease(ctx, ck)
	if err != nil {
		return repLease{}, 0, err
	}
	if !lease.Acquired {
		return repLease{}, 0, nil
	}
	tok := lease.Token
	return repLease{
		acquired: true,
		token:    tok,
		release: func(relCtx context.Context) error {
			return eng.ReleaseLease(relCtx, ck, tok)
		},
	}, tok, nil
}

func extClaim(ctx context.Context, eng *engine.Engine, spec repClaimSpec) (repLease, error) {
	c, _, err := extAcquireClaim(ctx, eng, spec)
	return c, err
}

func extReleaseClaim(ctx context.Context, eng *engine.Engine, spec repClaimSpec, token uint64) error {
	return eng.ReleaseLease(ctx, repClaimKey(spec), token)
}

func repMetaPatch(auxVer *int64, forcePlan, hasAI bool) statestore.MetaPatch {
	p := statestore.MetaPatch{
		AuxVersion:    auxVer,
		UserFlagsMask: repMetaFlagForcePlan,
	}
	if forcePlan {
		p.UserFlagsVal |= repMetaFlagForcePlan
	}
	if hasAI {
		p.UserFlagsMask |= repMetaFlagHasAI
		p.UserFlagsVal |= repMetaFlagHasAI
	}
	return p
}

func TestSharedWAL_EightEnginesConcurrentCrashAndReclaim(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9001))

	sharedW, err := wal.Open(walFS,
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(8192),
	)
	if err != nil {
		t.Fatalf("open shared wal: %v", err)
	}
	coord := wal.NewNodeWALCoordinator(sharedW, clk)

	const (
		numShards    = 8
		runsPerShard = 15
	)
	coldFSs := make([]*sim.SimFS, numShards)
	engines := make([]*engine.Engine, numShards)
	expected := make(map[uint32][]repID, numShards)

	for i := 0; i < numShards; i++ {
		shardID := uint32(i + 1)
		coldFSs[i] = sim.NewSimFS(sim.NewRand(uint64(9100 + i)))
		eng, err := engine.New(
			engine.WithClock(clk),
			engine.WithShardID(shardID),
			engine.WithArenaBytes(4<<20),
			engine.WithMaxRuns(1024),
			engine.WithAuxMaxEntries(2048),
			engine.WithColdStore(coldFSs[i], cold.WithSyncIO(true)),
			engine.WithSharedWAL(coord),

			engine.WithKeyTTL(24*time.Hour),
			engine.WithClaimTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("new engine shard %d: %v", shardID, err)
		}
		engines[i] = eng
	}

	// Concurrent writes, partial flushes, and checkpoint updates across all 8 shards.
	var wg sync.WaitGroup
	errs := make(chan error, numShards)
	var expMu sync.Mutex
	for i := 0; i < numShards; i++ {
		idx := i
		shardID := uint32(i + 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			eng := engines[idx]
			ids := make([]repID, 0, runsPerShard)
			for r := 0; r < runsPerShard; r++ {
				id := makeRepRunID(uint64(shardID*1000 + uint32(r)))
				if _, err := extCreate(ctx, eng, makeRepCreateState(id, fmt.Sprintf("k-%d-%d", shardID, r))); err != nil {
					errs <- fmt.Errorf("shard %d create %d: %w", shardID, r, err)
					return
				}
				if _, err := extAppendItem(ctx, eng, id, "s1", []byte(fmt.Sprintf(`{"v":%d}`, r)), 0); err != nil {
					errs <- fmt.Errorf("shard %d step %d: %w", shardID, r, err)
					return
				}
				ids = append(ids, id)
				// Flush the first half of runs to cold to exercise mixed cold + hot WAL recovery.
				if r == runsPerShard/2 {
					for _, fid := range ids {
						if err := eng.FlushRun(fid.RunID); err != nil {
							errs <- fmt.Errorf("shard %d flush: %w", shardID, err)
							return
						}
					}
					if _, err := eng.ReclaimWAL(0); err != nil {
						errs <- fmt.Errorf("shard %d reclaimWAL: %w", shardID, err)
						return
					}
				}
			}
			expMu.Lock()
			expected[shardID] = ids
			expMu.Unlock()
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// Run coordinator reclaim while some shards still have unflushed hot runs (must not drop needed data).
	for _, eng := range engines {
		if _, err := eng.ReclaimWAL(0); err != nil {
			t.Fatalf("ReclaimWAL: %v", err)
		}
	}
	if _, err := coord.Reclaim(0); err != nil {
		t.Fatalf("coord.Reclaim: %v", err)
	}

	// Simulate an ungraceful crash snapshot of the node BEFORE closing engines or WAL.
	cloneDurableFS := func(src *sim.SimFS, seed uint64) *sim.SimFS {
		dst := sim.NewSimFS(sim.NewRand(seed))
		for name, data := range src.DurableSnapshot() {
			f, err := dst.Open(name)
			if err != nil {
				t.Fatalf("clone open %s: %v", name, err)
			}
			if len(data) > 0 {
				if _, err := f.Pwrite(data, 0); err != nil {
					t.Fatalf("clone pwrite %s: %v", name, err)
				}
			}
			if err := f.Fdatasync(); err != nil {
				t.Fatalf("clone fdatasync %s: %v", name, err)
			}
			_ = f.Close()
		}
		if err := dst.SyncDir(); err != nil {
			t.Fatalf("clone syncdir: %v", err)
		}
		return dst
	}
	crashedWALFS := cloneDurableFS(walFS, 9200)
	crashedColdFSs := make([]*sim.SimFS, numShards)
	for i := 0; i < numShards; i++ {
		crashedColdFSs[i] = cloneDurableFS(coldFSs[i], uint64(9300+i))
	}

	// Close original engines — closing engines must NOT close the shared WAL.
	for i, eng := range engines {
		if err := eng.Close(); err != nil {
			t.Fatalf("close engine %d: %v", i, err)
		}
	}
	if sharedW.Halted() {
		t.Fatalf("shared WAL should not be halted")
	}
	// Verify shared WAL is still open until coord.Close().
	if _, err := sharedW.Append(wal.Record{Type: wal.RecCreateRun, ShardID: 99, Term: 1, Payload: []byte("alive")}); err != nil {
		t.Fatalf("shared WAL was closed by Engine.Close(): %v", err)
	}
	_ = coord.Close()

	// Restart node from crashed disks and verify ZERO lost runs across all 8 shards!
	recWAL, err := wal.Open(crashedWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(8192))
	if err != nil {
		t.Fatalf("reopen crashed wal: %v", err)
	}
	recCoord := wal.NewNodeWALCoordinator(recWAL, clk)
	defer func() { _ = recCoord.Close() }()

	for i := 0; i < numShards; i++ {
		shardID := uint32(i + 1)
		eng, err := engine.New(
			engine.WithClock(clk),
			engine.WithShardID(shardID),
			engine.WithArenaBytes(4<<20),
			engine.WithMaxRuns(1024),
			engine.WithAuxMaxEntries(2048),
			engine.WithColdStore(crashedColdFSs[i], cold.WithSyncIO(true)),
			engine.WithSharedWAL(recCoord),

			engine.WithKeyTTL(24*time.Hour),
			engine.WithClaimTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("restart shard %d: %v", shardID, err)
		}
		for r, id := range expected[shardID] {
			st, err := extLoadAll(ctx, eng, id)
			if err != nil {
				t.Fatalf("shard %d run %d LoadState after crash: %v", shardID, r, err)
			}
			wantStep := fmt.Sprintf(`{"v":%d}`, r)
			if string(st.Items["s1"]) != wantStep {
				t.Fatalf("shard %d run %d step mismatch: got %q want %q", shardID, r, string(st.Items["s1"]), wantStep)
			}
		}
		// Flush everything and confirm all sealed segments can be reclaimed cleanly.
		for _, id := range expected[shardID] {
			if err := eng.FlushRun(id.RunID); err != nil {
				t.Fatalf("shard %d flush: %v", shardID, err)
			}
		}
		if _, err := eng.ReclaimWAL(0); err != nil {
			t.Fatalf("shard %d ReclaimWAL: %v", shardID, err)
		}
		_ = eng.Close()
	}
}

func TestFenceUnfence_RejectsAllMutationsAndReturnsWALState(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9002))

	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(7),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(walFS, wal.WithPerShardLSN(true)),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	eng.SetTerm(3)
	if eng.Term() != 3 {
		t.Fatalf("Term()=%d, want 3", eng.Term())
	}

	id := makeRepRunID(1)
	if _, err := extCreate(ctx, eng, makeRepCreateState(id, "k1")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := extAppendItem(ctx, eng, id, "s1", []byte(`"ok"`), 0); err != nil {
		t.Fatalf("SaveStep: %v", err)
	}
	claim, err := extClaim(ctx, eng, repClaimSpec{ID: id})
	if err != nil || !claim.Claimed() {
		t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
	}

	term, lastLSN, prefixHash, err := eng.Fence()
	if err != nil {
		t.Fatalf("Fence: %v", err)
	}
	if !eng.IsFenced() {
		t.Fatalf("expected IsFenced() == true")
	}
	wTerm, wDur, wStaged, wHash := eng.WALState()
	if term != 3 || lastLSN != 3 || prefixHash == 0 {
		t.Fatalf("unexpected Fence return: term=%d lastLSN=%d hash=0x%x", term, lastLSN, prefixHash)
	}
	if wTerm != term || wDur != lastLSN || wStaged != lastLSN || wHash != prefixHash {
		t.Fatalf("WALState mismatch: (%d,%d,%d,0x%x) vs Fence (%d,%d,0x%x)", wTerm, wDur, wStaged, wHash, term, lastLSN, prefixHash)
	}

	// Reads must still succeed while fenced.
	if ok, err := extExists(ctx, eng, id); err != nil || !ok {
		t.Fatalf("Exists while fenced: ok=%v err=%v", ok, err)
	}

	// Every mutating operation must fail with ErrFenced.
	id2 := makeRepRunID(2)
	if _, err := extCreate(ctx, eng, makeRepCreateState(id2, "k2")); !errors.Is(err, engine.ErrFenced) {
		t.Fatalf("Create expected ErrFenced, got %v", err)
	}
	if _, err := extAppendItem(ctx, eng, id, "s2", []byte(`1`), 0); !errors.Is(err, engine.ErrFenced) {
		t.Fatalf("SaveStep expected ErrFenced, got %v", err)
	}
	if err := eng.UpdateRecordMeta(ctx, id.RunID, repMetaPatch(nil, false, true)); !errors.Is(err, engine.ErrFenced) {
		t.Fatalf("UpdateMetadata expected ErrFenced, got %v", err)
	}
	if err := eng.IncrementMetaSize(ctx, id.RunID, 10); !errors.Is(err, engine.ErrFenced) {
		t.Fatalf("IncrementMetadataSize expected ErrFenced, got %v", err)
	}
	if err := eng.SetPending(ctx, id.RunID, []string{"p1"}); !errors.Is(err, engine.ErrFenced) {
		t.Fatalf("SavePending expected ErrFenced, got %v", err)
	}
	if err := extDelete(ctx, eng, id); !errors.Is(err, engine.ErrFenced) {
		t.Fatalf("Delete expected ErrFenced, got %v", err)
	}
	if err := extMigrate(ctx, eng, makeRepCreateState(id2, "")); !errors.Is(err, engine.ErrFenced) {
		t.Fatalf("Migrate expected ErrFenced, got %v", err)
	}
	if err := eng.PutSubRecord(ctx, id.RunID, statestore.PutSubRecordReq{Record: statestore.SubRecord{Label: "fn", Key: "h1"}, MaxCount: 20}); !errors.Is(err, engine.ErrFenced) {
		t.Fatalf("PutSubRecord expected ErrFenced, got %v", err)
	}
	if err := eng.SetSubRecordStatus(ctx, id.RunID, "h1", repSubStatusScheduled, false); !errors.Is(err, engine.ErrFenced) {
		t.Fatalf("SetSubRecordStatus expected ErrFenced, got %v", err)
	}
	if err := eng.PutSubRecord(ctx, id.RunID, statestore.PutSubRecordReq{Record: statestore.SubRecord{Label: "fn", Key: "h2", Status: repSubStatusRejected}, MaxCount: 20}); !errors.Is(err, engine.ErrFenced) {
		t.Fatalf("PutSubRecord rejected expected ErrFenced, got %v", err)
	}
	if _, err := eng.SaveMailboxItem(ctx, id.RunID, statestore.MailboxAppendReq{Mailbox: "i", ItemID: "m1", Value: []byte(`1`)}); !errors.Is(err, engine.ErrFenced) {
		t.Fatalf("SaveMailboxItem expected ErrFenced, got %v", err)
	}
	if _, err := eng.RecordMailboxWait(ctx, id.RunID, statestore.MailboxWait{Mailbox: "i", WaitID: "w1"}); !errors.Is(err, engine.ErrFenced) {
		t.Fatalf("RecordMailboxWait expected ErrFenced, got %v", err)
	}
	if _, err := eng.TimeoutMailboxWait(ctx, id.RunID, "i", "w1", []byte(`null`)); !errors.Is(err, engine.ErrFenced) {
		t.Fatalf("TimeoutMailboxWait expected ErrFenced, got %v", err)
	}
	if _, _, err := eng.CloseMailbox(ctx, id.RunID, statestore.MailboxClose{Mailbox: "i", ItemID: "c1"}); !errors.Is(err, engine.ErrFenced) {
		t.Fatalf("CloseMailbox expected ErrFenced, got %v", err)
	}
	if err := eng.DeleteMailboxWait(ctx, id.RunID, "i", "w1"); !errors.Is(err, engine.ErrFenced) {
		t.Fatalf("DeleteMailboxWait expected ErrFenced, got %v", err)
	}
	if _, err := extClaim(ctx, eng, repClaimSpec{ID: id2}); !errors.Is(err, engine.ErrFenced) {
		t.Fatalf("ClaimFinalization expected ErrFenced, got %v", err)
	}
	if err := claim.Release(ctx); !errors.Is(err, engine.ErrFenced) {
		t.Fatalf("Release expected ErrFenced, got %v", err)
	}

	// Unfence at term 4 and verify mutations succeed and stamp term 4.
	eng.Unfence(4)
	if eng.IsFenced() || eng.Term() != 4 {
		t.Fatalf("after Unfence(4): fenced=%v term=%d", eng.IsFenced(), eng.Term())
	}
	if _, err := extAppendItem(ctx, eng, id, "s2", []byte(`"resumed"`), 0); err != nil {
		t.Fatalf("SaveStep after Unfence: %v", err)
	}
	wTerm, wDur, _, _ = eng.WALState()
	if wTerm != 4 || wDur != 4 {
		t.Fatalf("WALState after Unfence write: term=%d dur=%d, want 4,4", wTerm, wDur)
	}
}

func TestApplyReplicated_FullMutationParityUnderRace(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	var (
		capMu    sync.Mutex
		captured []wal.Record
	)
	primWALFS := sim.NewSimFS(sim.NewRand(9010))
	primColdFS := sim.NewSimFS(sim.NewRand(9011))
	prim, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(512),
		engine.WithAuxMaxEntries(1024),
		engine.WithWALStore(primWALFS, wal.WithPerShardLSN(true)),
		engine.WithColdStore(primColdFS, cold.WithSyncIO(true)),
		engine.WithMutationObserver(func(rec wal.Record, waitWAL func() error) error {
			if err := waitWAL(); err != nil {
				return err
			}
			cp := rec
			cp.Payload = append([]byte(nil), rec.Payload...)
			capMu.Lock()
			captured = append(captured, cp)
			capMu.Unlock()
			return nil
		}),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new primary: %v", err)
	}
	defer func() { _ = prim.Close() }()
	prim.SetTerm(2)

	follWALFS := sim.NewSimFS(sim.NewRand(9012))
	follColdFS := sim.NewSimFS(sim.NewRand(9013))
	foll, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(512),
		engine.WithAuxMaxEntries(1024),
		engine.WithWALStore(follWALFS, wal.WithPerShardLSN(true)),
		engine.WithColdStore(follColdFS, cold.WithSyncIO(true)),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new follower: %v", err)
	}
	defer func() { _ = foll.Close() }()
	// Follower can be fenced against direct primary writes while still applying replicated records.
	if _, _, _, err := foll.Fence(); err != nil {
		t.Fatalf("foll.Fence: %v", err)
	}

	// Drive every logical mutation type on Primary.
	id1 := makeRepRunID(101)
	id2 := makeRepRunID(102)
	id3 := makeRepRunID(103)

	if _, err := extCreate(ctx, prim, makeRepCreateState(id1, "idem-1")); err != nil {
		t.Fatalf("Create id1: %v", err)
	}
	if _, err := extAppendItem(ctx, prim, id1, "step-a", []byte(`{"a":1}`), 0); err != nil {
		t.Fatalf("SaveStep: %v", err)
	}
	auxVer5 := int64(5)
	if err := prim.UpdateRecordMeta(ctx, id1.RunID, repMetaPatch(&auxVer5, true, true)); err != nil {
		t.Fatalf("UpdateMetadata: %v", err)
	}
	if err := prim.IncrementMetaSize(ctx, id1.RunID, 42); err != nil {
		t.Fatalf("IncrementMetadataSize: %v", err)
	}
	if err := prim.SetPending(ctx, id1.RunID, []string{"p1", "p2"}); err != nil {
		t.Fatalf("SavePending: %v", err)
	}
	if err := prim.PutSubRecord(ctx, id1.RunID, statestore.PutSubRecordReq{Record: statestore.SubRecord{Label: "fn-d", Key: "dh1", Status: repSubStatusScheduled, Payload: []byte(`{"x":1}`), Meta: []byte(`{"m":1}`)}, MaxCount: 20, MaxAggPayload: 4 << 20, OverflowStatus: repSubStatusRejected, RejectOnOverflow: true}); err != nil {
		t.Fatalf("PutSubRecord: %v", err)
	}
	if err := prim.SetSubRecordStatus(ctx, id1.RunID, "dh1", repSubStatusAborted, true); err != nil {
		t.Fatalf("SetSubRecordStatus: %v", err)
	}
	if err := prim.PutSubRecord(ctx, id1.RunID, statestore.PutSubRecordReq{Record: statestore.SubRecord{Label: "fn-r", Key: "dh2", Status: repSubStatusRejected}, MaxCount: 20}); err != nil {
		t.Fatalf("PutSubRecord rejected: %v", err)
	}
	if _, err := prim.RecordMailboxWait(ctx, id1.RunID, statestore.MailboxWait{Mailbox: "in1", WaitID: "w1"}); err != nil {
		t.Fatalf("RecordMailboxWait: %v", err)
	}
	if _, err := prim.SaveMailboxItem(ctx, id1.RunID, statestore.MailboxAppendReq{Mailbox: "in1", ItemID: "m1", Value: []byte(`"hi"`)}); err != nil {
		t.Fatalf("SaveMailboxItem: %v", err)
	}
	if _, err := prim.RecordMailboxWait(ctx, id1.RunID, statestore.MailboxWait{Mailbox: "in2", WaitID: "w2"}); err != nil {
		t.Fatalf("RecordMailboxWait 2: %v", err)
	}
	if _, err := prim.TimeoutMailboxWait(ctx, id1.RunID, "in2", "w2", []byte(`"to"`)); err != nil {
		t.Fatalf("TimeoutMailboxWait: %v", err)
	}
	if err := prim.DeleteMailboxWait(ctx, id1.RunID, "in2", "w2"); err != nil {
		t.Fatalf("DeleteMailboxWait: %v", err)
	}
	if _, _, err := prim.CloseMailbox(ctx, id1.RunID, statestore.MailboxClose{Mailbox: "in1", ItemID: "close-1"}); err != nil {
		t.Fatalf("CloseMailbox: %v", err)
	}

	// Create + Delete id2 (populates recent deleted tombstones).
	if _, err := extCreate(ctx, prim, makeRepCreateState(id2, "idem-2")); err != nil {
		t.Fatalf("Create id2: %v", err)
	}
	if err := extDelete(ctx, prim, id2); err != nil {
		t.Fatalf("Delete id2: %v", err)
	}

	// Migrate id3.
	migReq3 := makeRepCreateState(id3, "idem-3")
	migReq3.Meta.AuxVersion = 1
	migReq3.Events = [][]byte{[]byte(`{"name":"mig"}`)}
	migReq3.Items = []statestore.KeyedBlob{{ID: "ms1", Data: []byte(`{"mig":true}`)}}
	if err := extMigrate(ctx, prim, migReq3); err != nil {
		t.Fatalf("Migrate id3: %v", err)
	}

	// ClaimFinalization + Release on id3, and active claim on id1.
	c1, err := extClaim(ctx, prim, repClaimSpec{ID: id1})
	if err != nil || !c1.Claimed() {
		t.Fatalf("ClaimFinalization id1: %v", err)
	}
	c3, err := extClaim(ctx, prim, repClaimSpec{ID: id3})
	if err != nil || !c3.Claimed() {
		t.Fatalf("ClaimFinalization id3: %v", err)
	}
	if err := c3.Release(ctx); err != nil {
		t.Fatalf("Release id3: %v", err)
	}

	// Advance committedLSN on primary so primary reads work.
	capMu.Lock()
	recs := append([]wal.Record(nil), captured...)
	capMu.Unlock()
	prim.SetCommittedLSN(recs[len(recs)-1].LSN)

	// Concurrently read from follower while applying replicated records in small batches under -race.
	stopReaders := make(chan struct{})
	var readerWG sync.WaitGroup
	for r := 0; r < 4; r++ {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
					_, _ = extLoadAll(ctx, foll, id1)
					_, _ = foll.LoadSections(ctx, id1.RunID, statestore.SectionSubRecords|statestore.SectionMailboxWaits)
					_, _ = extExists(ctx, foll, id2)
					_, _ = extLoadAll(ctx, foll, id3)
				}
			}
		}()
	}

	for i := 0; i < len(recs); i += 3 {
		end := i + 3
		if end > len(recs) {
			end = len(recs)
		}
		if err := foll.ApplyReplicated(recs[i:end]); err != nil {
			close(stopReaders)
			readerWG.Wait()
			t.Fatalf("ApplyReplicated[%d:%d]: %v", i, end, err)
		}
	}
	close(stopReaders)
	readerWG.Wait()

	// Assert byte/field-level parity between Primary and Follower!
	for _, id := range []repID{id1, id3} {
		ps, err := extLoadAll(ctx, prim, id)
		if err != nil {
			t.Fatalf("prim.LoadState(%s): %v", id.RunID, err)
		}
		fs, err := extLoadAll(ctx, foll, id)
		if err != nil {
			t.Fatalf("foll.LoadState(%s): %v", id.RunID, err)
		}
		if !reflect.DeepEqual(ps, fs) {
			t.Fatalf("state mismatch for %s:\nprimary:  %+v\nfollower: %+v", id.RunID, ps, fs)
		}
		pSec, _ := prim.LoadSections(ctx, id.RunID, statestore.SectionSubRecords|statestore.SectionMailboxWaits)
		fSec, _ := foll.LoadSections(ctx, id.RunID, statestore.SectionSubRecords|statestore.SectionMailboxWaits)
		if !reflect.DeepEqual(pSec.SubRecords, fSec.SubRecords) {
			t.Fatalf("sub-records mismatch for %s:\nprimary:  %+v\nfollower: %+v", id.RunID, pSec.SubRecords, fSec.SubRecords)
		}
		if !reflect.DeepEqual(pSec.MailboxWaits, fSec.MailboxWaits) {
			t.Fatalf("mailbox waits mismatch for %s:\nprimary:  %+v\nfollower: %+v", id.RunID, pSec.MailboxWaits, fSec.MailboxWaits)
		}
		pp, _ := extLoadPending(ctx, prim, id)
		fp, _ := extLoadPending(ctx, foll, id)
		if !reflect.DeepEqual(pp, fp) {
			t.Fatalf("pending mismatch for %s: %v vs %v", id.RunID, pp, fp)
		}
	}
	if ok, err := extExists(ctx, foll, id2); err != nil || ok {
		t.Fatalf("expected deleted id2 to be absent on follower, got ok=%v err=%v", ok, err)
	}

	// Verify WAL prefix hash parity!
	pt, pd, _, ph := prim.WALState()
	ft, fd, _, fh := foll.WALState()
	if pt != ft || pd != fd || ph != fh {
		t.Fatalf("WALState mismatch: primary=(%d,%d,0x%x) follower=(%d,%d,0x%x)", pt, pd, ph, ft, fd, fh)
	}

	// Verify ScanRecentDeletedTombstones captured id2 on both primary and follower.
	since := clk.Now().Add(-5 * time.Minute)
	pDel := prim.ScanRecentDeletedTombstones(since)
	fDel := foll.ScanRecentDeletedTombstones(since)
	if len(pDel) != 1 || len(fDel) != 1 {
		t.Fatalf("expected 1 recent delete on both, got prim=%d foll=%d", len(pDel), len(fDel))
	}
	if pDel[0].RunID != id2.RunID || fDel[0].RunID != id2.RunID || pDel[0].GlobalKey.Key != "idem-2" || fDel[0].GlobalKey.Key != "idem-2" {
		t.Fatalf("recent delete mismatch: prim=%+v foll=%+v", pDel[0], fDel[0])
	}

	// Unfence follower and verify claim state parity (id1 still claimed, id3 released).
	foll.Unfence(2)
	fc1, err := extClaim(ctx, foll, repClaimSpec{ID: id1})
	if err != nil || fc1.Claimed() {
		t.Fatalf("expected id1 to remain claimed on follower, claimed=%v err=%v", fc1.Claimed(), err)
	}
	fc3, err := extClaim(ctx, foll, repClaimSpec{ID: id3})
	if err != nil || !fc3.Claimed() {
		t.Fatalf("expected released id3 to be claimable on follower, claimed=%v err=%v", fc3.Claimed(), err)
	}
}

func TestCommittedOnlyReadVisibilityAndHooks(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9020))
	coldFS := sim.NewSimFS(sim.NewRand(9021))

	var (
		reclaimMu    sync.Mutex
		reclaimLSNs  []uint64
		reclaimFns   []func()
		lastStagedCh = make(chan uint64, 16)
	)

	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(walFS, wal.WithPerShardLSN(true)),
		engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
		engine.WithMutationObserver(func(rec wal.Record, waitWAL func() error) error {
			if err := waitWAL(); err != nil {
				return err
			}
			lastStagedCh <- rec.LSN
			return nil
		}),
		engine.WithReclaimHookWithLSN(func(runID ulid.ULID, gen uint32, walLSN uint64, release func()) {
			reclaimMu.Lock()
			reclaimLSNs = append(reclaimLSNs, walLSN)
			reclaimFns = append(reclaimFns, release)
			reclaimMu.Unlock()
		}),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// 1. Create a run without advancing committedLSN.
	id := makeRepRunID(201)
	if _, err := extCreate(ctx, eng, makeRepCreateState(id, "vis-1")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	createLSN := <-lastStagedCh

	// Launch concurrent readers; they MUST block until SetCommittedLSN(createLSN)!
	var unblocked atomic.Int32
	readerErrs := make(chan error, 3)
	go func() {
		_, err := extLoadMeta(ctx, eng, id)
		unblocked.Add(1)
		readerErrs <- err
	}()
	go func() {
		_, err := extLoadAll(ctx, eng, id)
		unblocked.Add(1)
		readerErrs <- err
	}()
	go func() {
		ok, err := extExists(ctx, eng, id)
		unblocked.Add(1)
		if err == nil && !ok {
			err = errors.New("expected Exists == true")
		}
		readerErrs <- err
	}()

	time.Sleep(25 * time.Millisecond)
	if got := unblocked.Load(); got != 0 {
		t.Fatalf("readers returned uncommitted data before committedLSN advanced (unblocked=%d)", got)
	}

	// Advancing committedLSN unblocks all waiting readers immediately.
	eng.SetCommittedLSN(createLSN)
	for i := 0; i < 3; i++ {
		if err := <-readerErrs; err != nil {
			t.Fatalf("reader %d error: %v", i, err)
		}
	}

	// 2. Test custom WithReadCommitWaiter cancellation path on an uncommitted SaveStep.
	var waiterCalled atomic.Uint64
	eng.SetReadCommitWaiter(func(wctx context.Context, lsn uint64) error {
		waiterCalled.Store(lsn)
		<-wctx.Done()
		return wctx.Err()
	})
	if _, err := extAppendItem(ctx, eng, id, "s1", []byte(`"uncommitted"`), 0); err != nil {
		t.Fatalf("SaveStep: %v", err)
	}
	stepLSN := <-lastStagedCh
	shortCtx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if _, err := extLoadItems(shortCtx, eng, id); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded from custom ReadCommitWaiter, got %v", err)
	}
	if waiterCalled.Load() != stepLSN {
		t.Fatalf("ReadCommitWaiter received lsn=%d, want %d", waiterCalled.Load(), stepLSN)
	}
	eng.SetReadCommitWaiter(nil)
	eng.SetCommittedLSN(stepLSN)

	// 3. Test cold tombstone clamping to committedLSN and ReclaimHookWithLSN!
	// Flush id to cold, then SaveStep (making it TierColdWithHotDelta so it has both hot chunks and ColdLoc),
	// then Delete WITHOUT advancing committedLSN.
	if err := eng.FlushRun(id.RunID); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}
	if _, err := extAppendItem(ctx, eng, id, "s2", []byte(`"delta"`), 0); err != nil {
		t.Fatalf("SaveStep delta: %v", err)
	}
	deltaLSN := <-lastStagedCh
	eng.SetCommittedLSN(deltaLSN)

	if err := extDelete(ctx, eng, id); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	delLSN := <-lastStagedCh

	// Verify ReclaimHookWithLSN received exact delLSN and chunks remain allocated until release().
	reclaimMu.Lock()
	if len(reclaimLSNs) != 1 || reclaimLSNs[0] != delLSN {
		reclaimMu.Unlock()
		t.Fatalf("expected ReclaimHookWithLSN called with delLSN=%d, got %v", delLSN, reclaimLSNs)
	}
	relFn := reclaimFns[0]
	reclaimMu.Unlock()
	if eng.ResourceStats().AllocatedHotChunks == 0 {
		t.Fatalf("expected hot chunks to remain allocated until deferred release() is called")
	}

	// Flushing cold tombstones while committedLSN < delLSN MUST NOT persist the uncommitted tombstone!
	if err := eng.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones before commit: %v", err)
	}
	// Verify uncommitted cold delete is still pending (reopen cold store would still see the run).
	if eng.CheckpointLSN() > delLSN {
		t.Fatalf("expected CheckpointLSN (%d) <= delLSN (%d) while delete is uncommitted", eng.CheckpointLSN(), delLSN)
	}

	// Commit delLSN and invoke release(); now cold tombstones flush and hot chunks drop to 0.
	eng.SetCommittedLSN(delLSN)
	relFn()
	if err := eng.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones after commit: %v", err)
	}
	if got := eng.ResourceStats().AllocatedHotChunks; got != 0 {
		t.Fatalf("expected 0 allocated hot chunks after release(), got %d", got)
	}
}

func TestCatchupSnapshot_ThreePhaseTransferAndPostSnapshotReplay(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	var (
		capMu    sync.Mutex
		captured []wal.Record
	)
	primWALFS := sim.NewSimFS(sim.NewRand(9030))
	primColdFS := sim.NewSimFS(sim.NewRand(9031))
	prim, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(5),
		engine.WithArenaBytes(8<<20),
		engine.WithMaxRuns(512),
		engine.WithAuxMaxEntries(1024),
		engine.WithWALStore(primWALFS, wal.WithPerShardLSN(true)),
		engine.WithColdStore(primColdFS, cold.WithSyncIO(true)),
		engine.WithMutationObserver(func(rec wal.Record, waitWAL func() error) error {
			if err := waitWAL(); err != nil {
				return err
			}
			cp := rec
			cp.Payload = append([]byte(nil), rec.Payload...)
			capMu.Lock()
			captured = append(captured, cp)
			capMu.Unlock()
			return nil
		}),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new primary: %v", err)
	}
	defer func() { _ = prim.Close() }()
	prim.SetTerm(2)

	// Populate primary with hot runs, jumbo run, defers, inbox, claims, and a deleted run.
	ids := make([]repID, 6)
	for i := range ids {
		ids[i] = makeRepRunID(uint64(300 + i))
		if _, err := extCreate(ctx, prim, makeRepCreateState(ids[i], fmt.Sprintf("snap-k-%d", i))); err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
		stepSize := 1024
		if i == 0 {
			stepSize = 300 << 10 // triggers Jumbo block when flushed to cold
		}
		stepVal := fmt.Sprintf(`{"s":%q}`, bytes.Repeat([]byte("A"), stepSize))
		if _, err := extAppendItem(ctx, prim, ids[i], "s1", []byte(stepVal), 0); err != nil {
			t.Fatalf("SaveStep %d: %v", i, err)
		}
	}
	if err := prim.PutSubRecord(ctx, ids[1].RunID, statestore.PutSubRecordReq{Record: statestore.SubRecord{Label: "fn", Key: "d1", Status: repSubStatusScheduled}, MaxCount: 20}); err != nil {
		t.Fatalf("PutSubRecord: %v", err)
	}
	if _, err := prim.RecordMailboxWait(ctx, ids[2].RunID, statestore.MailboxWait{Mailbox: "in", WaitID: "w1"}); err != nil {
		t.Fatalf("RecordMailboxWait: %v", err)
	}
	if _, err := extClaim(ctx, prim, repClaimSpec{ID: ids[3]}); err != nil {
		t.Fatalf("ClaimFinalization: %v", err)
	}
	if err := extDelete(ctx, prim, ids[5]); err != nil {
		t.Fatalf("Delete ids[5]: %v", err)
	}

	snapTerm, snapLSN, _, snapHash := prim.WALState()
	prim.SetCommittedLSN(snapLSN)

	// Flush dirty runs & aux up to snapLSN into cold blocks + auxSpill.
	if err := prim.FlushDirtyForSnapshot(ctx, snapLSN, 0); err != nil {
		t.Fatalf("FlushDirtyForSnapshot: %v", err)
	}
	snap, err := prim.PinCatchupSnapshot()
	if err != nil {
		t.Fatalf("PinCatchupSnapshot: %v", err)
	}
	defer snap.Unpin()
	if len(snap.ColdBlocks) == 0 {
		t.Fatalf("expected pinned cold blocks in CatchupSnapshot")
	}

	// Primary continues accepting post-snapshot mutations while raw block streaming runs.
	postID := makeRepRunID(399)
	if _, err := extCreate(ctx, prim, makeRepCreateState(postID, "post-snap-key")); err != nil {
		t.Fatalf("post-snap Create: %v", err)
	}
	if _, err := extAppendItem(ctx, prim, ids[1], "s-post", []byte(`"after-snap"`), 0); err != nil {
		t.Fatalf("post-snap SaveStep: %v", err)
	}
	_, finalLSN, _, _ := prim.WALState()
	prim.SetCommittedLSN(finalLSN)

	// Follower starts with stale state on disk that must be wiped and replaced.
	follWALFS := sim.NewSimFS(sim.NewRand(9032))
	follColdFS := sim.NewSimFS(sim.NewRand(9033))
	foll, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(5),
		engine.WithArenaBytes(8<<20),
		engine.WithMaxRuns(512),
		engine.WithAuxMaxEntries(1024),
		engine.WithWALStore(follWALFS, wal.WithPerShardLSN(true)),
		engine.WithColdStore(follColdFS, cold.WithSyncIO(true)),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new follower: %v", err)
	}
	defer func() { _ = foll.Close() }()
	staleID := makeRepRunID(999)
	if _, err := extCreate(ctx, foll, makeRepCreateState(staleID, "stale-k")); err != nil {
		t.Fatalf("stale follower Create: %v", err)
	}

	// Wipe follower cold/aux, stream cold blocks + aux segments in chunks, and ResetFromColdSnapshot.
	if err := foll.WipeColdAndAuxForInstall(); err != nil {
		t.Fatalf("WipeColdAndAuxForInstall: %v", err)
	}
	buf := make([]byte, 64<<10)
	for _, blk := range snap.ColdBlocks {
		var off int64
		for off < blk.Size {
			want := min(int64(len(buf)), blk.Size-off)
			n, rErr := prim.ReadColdBlockChunk(blk.Filename, off, buf[:want])
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				t.Fatalf("ReadColdBlockChunk %s: %v", blk.Filename, rErr)
			}
			if n == 0 {
				break
			}
			if err := foll.WriteColdBlockChunk(blk.Filename, off, buf[:n]); err != nil {
				t.Fatalf("WriteColdBlockChunk %s: %v", blk.Filename, err)
			}
			off += int64(n)
		}
		if err := foll.FinalizeColdBlock(blk.Filename); err != nil {
			t.Fatalf("FinalizeColdBlock %s: %v", blk.Filename, err)
		}
	}
	for _, seg := range snap.AuxSegments {
		var off int64
		for off < seg.Size {
			want := min(int64(len(buf)), seg.Size-off)
			n, rErr := prim.ReadAuxSegmentChunk(seg.Filename, off, buf[:want])
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				t.Fatalf("ReadAuxSegmentChunk %s: %v", seg.Filename, rErr)
			}
			if n == 0 {
				break
			}
			if err := foll.WriteAuxSegmentChunk(seg.Filename, off, buf[:n]); err != nil {
				t.Fatalf("WriteAuxSegmentChunk %s: %v", seg.Filename, err)
			}
			off += int64(n)
		}
		if err := foll.FinalizeAuxSegment(seg.Filename); err != nil {
			t.Fatalf("FinalizeAuxSegment %s: %v", seg.Filename, err)
		}
	}
	snap.Unpin()

	if err := foll.ResetFromColdSnapshot(snapTerm, snapLSN, snapHash); err != nil {
		t.Fatalf("ResetFromColdSnapshot: %v", err)
	}

	// Replay post-snapshot WAL records (> snapLSN) onto follower.
	capMu.Lock()
	var tail []wal.Record
	for _, r := range captured {
		if r.LSN > snapLSN {
			tail = append(tail, r)
		}
	}
	capMu.Unlock()
	if len(tail) == 0 {
		t.Fatalf("expected post-snapshot WAL tail records")
	}
	if err := foll.ApplyReplicated(tail); err != nil {
		t.Fatalf("ApplyReplicated tail: %v", err)
	}

	// Verify stale run is gone, deleted run is tombstoned, claims & idempotency preserved,
	// and all live + post-snapshot runs match primary byte-for-byte!
	if ok, err := extExists(ctx, foll, staleID); err != nil || ok {
		t.Fatalf("stale run should be gone after ResetFromColdSnapshot: ok=%v err=%v", ok, err)
	}
	if ok, err := extExists(ctx, foll, ids[5]); err != nil || ok {
		t.Fatalf("deleted run ids[5] should not exist on follower: ok=%v err=%v", ok, err)
	}
	for _, id := range []repID{ids[0], ids[1], ids[2], ids[3], ids[4], postID} {
		ps, err := extLoadAll(ctx, prim, id)
		if err != nil {
			t.Fatalf("prim.LoadState(%s): %v", id.RunID, err)
		}
		fs, err := extLoadAll(ctx, foll, id)
		if err != nil {
			t.Fatalf("foll.LoadState(%s): %v", id.RunID, err)
		}
		if !reflect.DeepEqual(ps, fs) {
			t.Fatalf("state mismatch for %s", id.RunID)
		}
	}
	// Verify deleted run's idempotency tombstone transferred via auxSpill!
	idemEnt, err := extLookupIdem(ctx, foll, ids[5], "snap-k-5")
	if err != nil || idemEnt.Status != statestore.TTLKeyTombstone {
		t.Fatalf("expected deleted idempotency tombstone for snap-k-5 on follower, got %+v err=%v", idemEnt, err)
	}
	// Verify finalization claim transferred via auxSpill!
	fc, err := extClaim(ctx, foll, repClaimSpec{ID: ids[3]})
	if err != nil || fc.Claimed() {
		t.Fatalf("expected ids[3] finalization claim to remain held on follower: claimed=%v err=%v", fc.Claimed(), err)
	}
}

func TestRebuildFromWAL_DropsUncommittedWrites(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9040))
	coldFS := sim.NewSimFS(sim.NewRand(9041))

	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(2),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(walFS, wal.WithPerShardLSN(true)),
		engine.WithColdStore(coldFS, cold.WithSyncIO(true)),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Committed writes: id1 (flushed to cold) + id2 (hot in WAL).
	id1 := makeRepRunID(401)
	id2 := makeRepRunID(402)
	idUncommitted := makeRepRunID(403)

	if _, err := extCreate(ctx, eng, makeRepCreateState(id1, "c1")); err != nil {
		t.Fatalf("Create id1: %v", err)
	}
	if err := eng.FlushRun(id1.RunID); err != nil {
		t.Fatalf("FlushRun id1: %v", err)
	}
	if _, err := extCreate(ctx, eng, makeRepCreateState(id2, "c2")); err != nil {
		t.Fatalf("Create id2: %v", err)
	}
	if _, err := extAppendItem(ctx, eng, id2, "committed-step", []byte(`"yes"`), 0); err != nil {
		t.Fatalf("SaveStep committed: %v", err)
	}
	_, committedLSN, _, _ := eng.WALState()

	// Uncommitted writes (written before primary was deposed).
	if _, err := extAppendItem(ctx, eng, id2, "uncommitted-step", []byte(`"no"`), 0); err != nil {
		t.Fatalf("SaveStep uncommitted: %v", err)
	}
	if _, err := extCreate(ctx, eng, makeRepCreateState(idUncommitted, "u3")); err != nil {
		t.Fatalf("Create uncommitted: %v", err)
	}

	if _, _, _, err := eng.Fence(); err != nil {
		t.Fatalf("Fence: %v", err)
	}
	if err := eng.RebuildFromWAL(committedLSN); err != nil {
		t.Fatalf("RebuildFromWAL: %v", err)
	}

	if eng.CommittedLSN() != committedLSN {
		t.Fatalf("CommittedLSN=%d, want %d", eng.CommittedLSN(), committedLSN)
	}
	if ok, err := extExists(ctx, eng, id1); err != nil || !ok {
		t.Fatalf("expected cold run id1 preserved: ok=%v err=%v", ok, err)
	}
	steps, err := extLoadItems(ctx, eng, id2)
	if err != nil {
		t.Fatalf("LoadSteps id2: %v", err)
	}
	if string(steps["committed-step"]) != `"yes"` {
		t.Fatalf("expected committed-step, got %v", steps)
	}
	if _, hasUncomm := steps["uncommitted-step"]; hasUncomm {
		t.Fatalf("uncommitted-step should have been dropped by RebuildFromWAL")
	}
	if ok, err := extExists(ctx, eng, idUncommitted); err != nil || ok {
		t.Fatalf("uncommitted run should have been dropped: ok=%v err=%v", ok, err)
	}
}

func TestDrainBufferedHotRuns_WithDrainLimiter(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9050))
	coldFS := sim.NewSimFS(sim.NewRand(9051))

	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(3),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(walFS, wal.WithPerShardLSN(true), wal.WithWALDelay(time.Second)),
		engine.WithColdStore(coldFS, cold.WithSyncIO(true)),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	ids := make([]repID, 12)
	for i := range ids {
		ids[i] = makeRepRunID(uint64(500 + i))
		if _, err := extCreate(ctx, eng, makeRepCreateState(ids[i], fmt.Sprintf("drain-%d", i))); err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
	}

	limiter := wal.NewDrainLimiter(200<<20, clk)
	flushed, err := eng.DrainBufferedHotRuns(ctx, limiter)
	if err != nil {
		t.Fatalf("DrainBufferedHotRuns: %v", err)
	}
	if flushed != len(ids) {
		t.Fatalf("DrainBufferedHotRuns flushed=%d, want %d", flushed, len(ids))
	}
	for _, id := range ids {
		ent, ok := eng.IndexLookup(id.RunID)
		if !ok || ent.TierState != engine.TierCold {
			t.Fatalf("expected run %s to be TierCold after drain, ok=%v tier=%d", id.RunID, ok, ent.TierState)
		}
	}
}

type repHookFunc func(context.Context, wal.Record) error

func (f repHookFunc) OnMutation(ctx context.Context, rec wal.Record) error {
	return f(ctx, rec)
}

func TestRebuildFromWAL_DeleteAndMigrateWithReclaimHookNoDeadlock(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9101))

	var hookCalls atomic.Int32
	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(walFS, wal.WithPerShardLSN(true)),
		// Synchronously invoke release() (which acquires lifecycleMu.RLock) to
		// catch any re-entrant RLock self-deadlock during RebuildFromWAL.
		engine.WithReclaimHookWithLSN(func(_ ulid.ULID, _ uint32, _ uint64, release func()) {
			hookCalls.Add(1)
			release()
		}),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	idDel := makeRepRunID(601)
	idMig := makeRepRunID(602)
	if _, err := extCreate(ctx, eng, makeRepCreateState(idDel, "k-del")); err != nil {
		t.Fatalf("Create idDel: %v", err)
	}
	if _, err := extCreate(ctx, eng, makeRepCreateState(idMig, "k-mig-1")); err != nil {
		t.Fatalf("Create idMig: %v", err)
	}
	if err := extDelete(ctx, eng, idDel); err != nil {
		t.Fatalf("Delete idDel: %v", err)
	}
	migReq := makeRepCreateState(idMig, "k-mig-2")
	migReq.Events = [][]byte{[]byte(`{"name":"migrated"}`)}
	migReq.Items = []statestore.KeyedBlob{{ID: "s1", Data: []byte(`"ok"`)}}
	migReq.Order = []string{"s1"}
	if err := extMigrate(ctx, eng, migReq); err != nil {
		t.Fatalf("Migrate idMig: %v", err)
	}
	if hookCalls.Load() < 2 {
		t.Fatalf("expected reclaim hook to run for live Delete+Migrate, got %d", hookCalls.Load())
	}

	_, lastLSN, _, _ := eng.WALState()
	beforeRebuildHooks := hookCalls.Load()

	// RebuildFromWAL replays RecDeleteRun and RecMigrateRun while holding
	// lifecycleMu.LockAll(); it MUST NOT invoke the reclaim hook or deadlock.
	if err := eng.RebuildFromWAL(lastLSN); err != nil {
		t.Fatalf("RebuildFromWAL: %v", err)
	}
	if hookCalls.Load() != beforeRebuildHooks {
		t.Fatalf("reclaim hook must not run during RebuildFromWAL: before=%d after=%d", beforeRebuildHooks, hookCalls.Load())
	}
	if exists, err := extExists(ctx, eng, idDel); err != nil || exists {
		t.Fatalf("idDel should be deleted after rebuild: exists=%v err=%v", exists, err)
	}
	steps, err := extLoadItems(ctx, eng, idMig)
	if err != nil || string(steps["s1"]) != `"ok"` {
		t.Fatalf("idMig steps after rebuild: steps=%v err=%v", steps, err)
	}
}

func TestRebuildFromWAL_ZeroDropsAllUncommittedWrites(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9102))

	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(walFS, wal.WithPerShardLSN(true)),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	ids := make([]repID, 5)
	for i := range ids {
		ids[i] = makeRepRunID(uint64(610 + i))
		if _, err := extCreate(ctx, eng, makeRepCreateState(ids[i], fmt.Sprintf("u-%d", i))); err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
	}

	if _, _, _, err := eng.Fence(); err != nil {
		t.Fatalf("Fence: %v", err)
	}
	// RebuildFromWAL(0) MUST replay zero WAL records and leave committedLSN == 0.
	if err := eng.RebuildFromWAL(0); err != nil {
		t.Fatalf("RebuildFromWAL(0): %v", err)
	}
	if eng.CommittedLSN() != 0 {
		t.Fatalf("CommittedLSN=%d, want 0", eng.CommittedLSN())
	}
	for i, id := range ids {
		if exists, err := extExists(ctx, eng, id); err != nil || exists {
			t.Fatalf("uncommitted run %d should be dropped by RebuildFromWAL(0): exists=%v err=%v", i, exists, err)
		}
	}

	// RebuildFromWALAll() replays all retained records without an upper LSN cap.
	if err := eng.RebuildFromWALAll(); err != nil {
		t.Fatalf("RebuildFromWALAll: %v", err)
	}
	if eng.CommittedLSN() != 5 {
		t.Fatalf("CommittedLSN after RebuildFromWALAll=%d, want 5", eng.CommittedLSN())
	}
	for i, id := range ids {
		if exists, err := extExists(ctx, eng, id); err != nil || !exists {
			t.Fatalf("run %d missing after RebuildFromWALAll: exists=%v err=%v", i, exists, err)
		}
	}
}

func TestFence_BlocksReclaimWALCheckpointAndReadsWhenCommitTrackingEnabled(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9103))
	coldFS := sim.NewSimFS(sim.NewRand(9104))

	noopHook := repHookFunc(func(_ context.Context, _ wal.Record) error { return nil })
	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(walFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(512)),
		engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
		engine.WithReplicationHook(noopHook),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Create a run, commit it, flush it to cold, and acquire a finalization claim
	// so ReclaimWAL has an unexpired aux entry requiring RecCheckpoint.
	id1 := makeRepRunID(620)
	if _, err := extCreate(ctx, eng, makeRepCreateState(id1, "fence-k1")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := extClaim(ctx, eng, repClaimSpec{ID: id1}); err != nil {
		t.Fatalf("ClaimFinalization: %v", err)
	}
	_, curDur, _, _ := eng.WALState()
	eng.SetCommittedLSN(curDur)
	if err := eng.FlushRun(id1.RunID); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}
	// Write another run (committed) and flush so a sealed WAL segment exists.
	id2 := makeRepRunID(621)
	if _, err := extCreate(ctx, eng, makeRepCreateState(id2, "fence-k2")); err != nil {
		t.Fatalf("Create id2: %v", err)
	}
	for i := 0; i < 6; i++ {
		if _, err := extAppendItem(ctx, eng, id2, fmt.Sprintf("s%d", i), bytes.Repeat([]byte(`"x"`), 60), 0); err != nil {
			t.Fatalf("SaveStep: %v", err)
		}
	}
	_, curDur, _, _ = eng.WALState()
	eng.SetCommittedLSN(curDur)
	if err := eng.FlushRun(id2.RunID); err != nil {
		t.Fatalf("FlushRun id2: %v", err)
	}

	// Stage an uncommitted Delete of cold run id1 (LSN > committedLSN).
	if err := extDelete(ctx, eng, id1); err != nil {
		t.Fatalf("Delete id1: %v", err)
	}

	// Simulate deposition: clear replication hook and Fence().
	eng.SetReplicationHook(nil)
	_, fencedLSN, fencedHash, err := eng.Fence()
	if err != nil {
		t.Fatalf("Fence: %v", err)
	}

	// 1. ReclaimWAL must NOT advance WAL LSN or PrefixHash with RecCheckpoint while fenced.
	if _, err := eng.ReclaimWAL(0); err != nil && !errors.Is(err, engine.ErrFenced) {
		t.Fatalf("ReclaimWAL while fenced: unexpected err=%v", err)
	}
	_, afterLSN, _, afterHash := eng.WALState()
	if afterLSN != fencedLSN || afterHash != fencedHash {
		t.Fatalf("WAL mutated after Fence(): before=(%d,0x%x) after=(%d,0x%x)", fencedLSN, fencedHash, afterLSN, afterHash)
	}

	// 2. Reads must return ErrFenced while commit tracking is active and fenced
	// (even after SetReplicationHook(nil)).
	if _, err := extExists(ctx, eng, id2); !errors.Is(err, engine.ErrFenced) {
		t.Fatalf("Exists while fenced err=%v, want ErrFenced", err)
	}
	if _, err := extLookupIdem(ctx, eng, id2, "fence-k2"); !errors.Is(err, engine.ErrFenced) {
		t.Fatalf("LookupIdempotency while fenced err=%v, want ErrFenced", err)
	}
	if _, err := eng.LoadSections(ctx, id2.RunID, statestore.SectionMeta); !errors.Is(err, engine.ErrFenced) {
		t.Fatalf("LoadSections while fenced err=%v, want ErrFenced", err)
	}

	// 3. FlushTombstones must remain clamped to CommittedLSN so uncommitted
	// delete of id1 does NOT flush its cold tombstone to disk.
	if err := eng.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}

	// 4. RebuildFromWAL(curDur) drops the uncommitted Delete of id1, recovers
	// id1 intact from cold, and preserves commitTrackingEnabled so fenced reads
	// remain blocked until unfenced or commit tracking is explicitly disabled.
	if err := eng.RebuildFromWAL(curDur); err != nil {
		t.Fatalf("RebuildFromWAL: %v", err)
	}
	if _, err := extExists(ctx, eng, id1); !errors.Is(err, engine.ErrFenced) {
		t.Fatalf("Exists while still fenced after RebuildFromWAL err=%v, want ErrFenced", err)
	}
	eng.Unfence(1)
	if exists, err := extExists(ctx, eng, id1); err != nil || !exists {
		t.Fatalf("id1 cold run must survive uncommitted Delete after RebuildFromWAL: exists=%v err=%v", exists, err)
	}
}

func TestLookupIdempotency_CommittedOnlyVisibility(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9105))

	staged := make(chan uint64, 1)
	release := make(chan struct{})
	hook := repHookFunc(func(_ context.Context, rec wal.Record) error {
		staged <- rec.LSN
		<-release
		return nil
	})

	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(walFS, wal.WithPerShardLSN(true)),
		engine.WithReplicationHook(hook),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	id1 := makeRepRunID(630)
	createDone := make(chan error, 1)
	go func() {
		_, cErr := extCreate(ctx, eng, makeRepCreateState(id1, "comm-idem-k1"))
		createDone <- cErr
	}()

	lsn := <-staged

	// LookupIdempotency must block while lsn > CommittedLSN.
	lookupDone := make(chan statestore.TTLKeyResult, 1)
	lookupErr := make(chan error, 1)
	go func() {
		ent, lErr := extLookupIdem(ctx, eng, id1, "comm-idem-k1")
		lookupErr <- lErr
		lookupDone <- ent
	}()

	select {
	case <-lookupDone:
		t.Fatal("LookupIdempotency returned before Create committed")
	case <-time.After(25 * time.Millisecond):
	}

	eng.SetCommittedLSN(lsn)
	close(release)

	if err := <-createDone; err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := <-lookupErr; err != nil {
		t.Fatalf("LookupIdempotency err: %v", err)
	}
	ent := <-lookupDone
	if ent.Status != statestore.TTLKeyExists || ent.Value != id1.RunID {
		t.Fatalf("unexpected LookupIdempotency result: %+v", ent)
	}
}

func TestFlushDirtyForSnapshot_ZeroNoopAndCatchupDedup(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	primWALFS := sim.NewSimFS(sim.NewRand(9106))
	primColdFS := sim.NewSimFS(sim.NewRand(9107))
	primWAL, err := wal.Open(primWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("open prim wal: %v", err)
	}
	primCoord := wal.NewNodeWALCoordinator(primWAL, clk)
	defer func() { _ = primCoord.Close() }()

	prim, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithSharedWAL(primCoord),
		engine.WithColdStore(primColdFS, cold.WithSyncIO(true)),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new primary: %v", err)
	}
	defer func() { _ = prim.Close() }()

	id1 := makeRepRunID(640)
	if _, err := extCreate(ctx, prim, makeRepCreateState(id1, "snap-k1")); err != nil {
		t.Fatalf("Create id1: %v", err)
	}

	// FlushDirtyForSnapshot(snapLSN=0) MUST return immediately without flushing hot runs.
	if err := prim.FlushDirtyForSnapshot(ctx, 0, 0); err != nil {
		t.Fatalf("FlushDirtyForSnapshot(0): %v", err)
	}
	if ent, ok := prim.IndexLookup(id1.RunID); !ok || ent.TierState != engine.TierHot {
		t.Fatalf("run id1 should remain TierHot after FlushDirtyForSnapshot(0): ok=%v tier=%d", ok, ent.TierState)
	}

	// Capture snapLSN after Create, then perform IncrementMetadataSize(+50) AFTER snapLSN
	// and flush id1 to cold BEFORE pinning snapshot so cold contains LSN snapLSN+1.
	_, snapLSN, _, snapHash := prim.WALState()
	if err := prim.IncrementMetaSize(ctx, id1.RunID, 50); err != nil {
		t.Fatalf("IncrementMetadataSize: %v", err)
	}
	// Also test SavePending on a run that will be deleted before snapshot.
	idDel := makeRepRunID(641)
	if _, err := extCreate(ctx, prim, makeRepCreateState(idDel, "snap-del")); err != nil {
		t.Fatalf("Create idDel: %v", err)
	}
	if err := prim.SetPending(ctx, idDel.RunID, []string{"p1"}); err != nil {
		t.Fatalf("SavePending idDel: %v", err)
	}
	if err := extDelete(ctx, prim, idDel); err != nil {
		t.Fatalf("Delete idDel: %v", err)
	}

	if err := prim.FlushRun(id1.RunID); err != nil {
		t.Fatalf("FlushRun id1: %v", err)
	}
	snap, err := prim.PinCatchupSnapshotUpTo(snapLSN)
	if err != nil {
		t.Fatalf("PinCatchupSnapshotUpTo: %v", err)
	}
	defer snap.Unpin()

	// Transfer cold snapshot to a fresh follower and call ResetFromColdSnapshot(term, snapLSN, snapHash).
	follWALFS := sim.NewSimFS(sim.NewRand(9108))
	follColdFS := sim.NewSimFS(sim.NewRand(9109))
	foll, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(follWALFS, wal.WithPerShardLSN(true)),
		engine.WithColdStore(follColdFS, cold.WithSyncIO(true)),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new follower: %v", err)
	}
	defer func() { _ = foll.Close() }()

	if err := foll.WipeColdAndAuxForInstall(); err != nil {
		t.Fatalf("WipeColdAndAuxForInstall: %v", err)
	}
	buf := make([]byte, 64<<10)
	for _, b := range snap.ColdBlocks {
		var off int64
		for off < b.Size {
			want := min(int64(len(buf)), b.Size-off)
			n, rErr := prim.ReadColdBlockChunk(b.Filename, off, buf[:want])
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				t.Fatalf("ReadColdBlockChunk: %v", rErr)
			}
			if n == 0 {
				break
			}
			if err := foll.WriteColdBlockChunk(b.Filename, off, buf[:n]); err != nil {
				t.Fatalf("WriteColdBlockChunk: %v", err)
			}
			off += int64(n)
		}
		if err := foll.FinalizeColdBlock(b.Filename); err != nil {
			t.Fatalf("FinalizeColdBlock: %v", err)
		}
	}

	if err := foll.ResetFromColdSnapshot(0, snapLSN, snapHash); err != nil {
		t.Fatalf("ResetFromColdSnapshot: %v", err)
	}

	// Collect post-snapLSN WAL records from primary (includes IncrementMetadataSize(+50)
	// which is ALREADY in id1's cold block, plus SavePending for idDel).
	var postRecs []wal.Record
	if err := primWAL.ReplayShard(1, snapLSN+1, func(r wal.Record) error {
		cp := r
		cp.Payload = append([]byte(nil), r.Payload...)
		postRecs = append(postRecs, cp)
		return nil
	}); err != nil {
		t.Fatalf("ReplayShard: %v", err)
	}
	if err := foll.ApplyReplicated(postRecs); err != nil {
		t.Fatalf("ApplyReplicated post-snapshot: %v", err)
	}

	// Verify MetadataSize on follower matches primary (NOT double-incremented by +50!).
	primMD, err := extLoadMeta(ctx, prim, id1)
	if err != nil {
		t.Fatalf("prim.LoadMetadata: %v", err)
	}
	follMD, err := extLoadMeta(ctx, foll, id1)
	if err != nil {
		t.Fatalf("foll.LoadMetadata: %v", err)
	}
	if follMD.MetaSize != primMD.MetaSize {
		t.Fatalf("MetadataSize double-applied during catchup: foll=%d prim=%d", follMD.MetaSize, primMD.MetaSize)
	}
}

func TestLoadExecutionStateRaw_AtomicAllTiersAndMissingRun(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9110))
	coldFS := sim.NewSimFS(sim.NewRand(9111))

	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(walFS, wal.WithPerShardLSN(true)),
		engine.WithColdStore(coldFS, cold.WithSyncIO(true)),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Missing run must ALWAYS return ErrNotFound regardless of mask bits.
	missingID := makeRepRunID(650)
	for _, mask := range []statestore.SectionMask{0, statestore.SectionItems, statestore.SectionPending, statestore.SectionAll} {
		if _, err := eng.LoadSections(ctx, missingID.RunID, mask); !errors.Is(err, statestore.ErrNotFound) {
			t.Fatalf("missing run mask=0x%x err=%v, want ErrNotFound", mask, err)
		}
	}

	id := makeRepRunID(651)
	cs := makeRepCreateState(id, "exec-raw-k1")
	cs.ItemInputs = []statestore.KeyedBlob{{ID: "in1", Data: []byte(`{"a":1}`)}}
	if _, err := extCreate(ctx, eng, cs); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := extAppendItem(ctx, eng, id, "step-1", []byte(`{"r":1}`), 0); err != nil {
		t.Fatalf("SaveStep 1: %v", err)
	}
	if err := eng.SetPending(ctx, id.RunID, []string{"pend-1"}); err != nil {
		t.Fatalf("SavePending: %v", err)
	}
	if err := eng.PutSubRecord(ctx, id.RunID, statestore.PutSubRecordReq{Record: statestore.SubRecord{Label: "fn", Key: "dh1", Status: repSubStatusScheduled, Meta: []byte(`{"m":1}`)}, MaxCount: 20}); err != nil {
		t.Fatalf("PutSubRecord: %v", err)
	}
	if _, err := eng.RecordMailboxWait(ctx, id.RunID, statestore.MailboxWait{Mailbox: "ib1", WaitID: "w1"}); err != nil {
		t.Fatalf("RecordMailboxWait: %v", err)
	}

	verify := func(label string, wantSteps int) {
		t.Helper()
		snap, err := eng.LoadSections(ctx, id.RunID, statestore.SectionAll)
		if err != nil {
			t.Fatalf("%s LoadSections: %v", label, err)
		}
		if snap.RunLSN == 0 {
			t.Fatalf("%s expected non-zero RunLSN", label)
		}
		if snap.Meta.ID != id.RunID {
			t.Fatalf("%s metadata mismatch", label)
		}
		if len(snap.Events) != 1 {
			t.Fatalf("%s events=%d, want 1", label, len(snap.Events))
		}
		if len(snap.Order) != wantSteps {
			t.Fatalf("%s order=%v, want len %d", label, snap.Order, wantSteps)
		}
		if _, ok := snap.Items["step-1"]; !ok {
			t.Fatalf("%s missing step-1 in items %v", label, snap.Items)
		}
		if _, ok := snap.ItemInputs["in1"]; !ok {
			t.Fatalf("%s missing in1 in ItemInputs %v", label, snap.ItemInputs)
		}
		if len(snap.Pending) != 1 || snap.Pending[0] != "pend-1" {
			t.Fatalf("%s pending=%v, want [pend-1]", label, snap.Pending)
		}
		foundDH1 := false
		for _, sm := range snap.SubRecordsMeta {
			if sm.Key == "dh1" {
				foundDH1 = true
				break
			}
		}
		if !foundDH1 {
			t.Fatalf("%s missing dh1 in SubRecordsMeta", label)
		}
		if len(snap.MailboxWaits.Waits) != 1 || snap.MailboxWaits.Waits[0].Mailbox != "ib1" {
			t.Fatalf("%s mailbox waits mismatch: %+v", label, snap.MailboxWaits)
		}
	}

	// 1. TierHot
	verify("hot", 1)

	// 2. TierCold
	if err := eng.FlushRun(id.RunID); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}
	verify("cold", 1)

	// 3. TierColdWithHotDelta
	if _, err := extAppendItem(ctx, eng, id, "step-2", []byte(`{"r":2}`), 0); err != nil {
		t.Fatalf("SaveStep 2: %v", err)
	}
	verify("cold+delta", 2)
}

func TestFinalizationClaim_FailoverReleaseByID(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	primWALFS := sim.NewSimFS(sim.NewRand(9112))
	follWALFS := sim.NewSimFS(sim.NewRand(9113))
	primWAL, err := wal.Open(primWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("open prim wal: %v", err)
	}
	primCoord := wal.NewNodeWALCoordinator(primWAL, clk)
	defer func() { _ = primCoord.Close() }()

	prim, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithClaimTTL(10*time.Minute),
		engine.WithSharedWAL(primCoord),

		engine.WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new primary: %v", err)
	}
	defer func() { _ = prim.Close() }()

	foll, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithClaimTTL(10*time.Minute),
		engine.WithWALStore(follWALFS, wal.WithPerShardLSN(true)),

		engine.WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new follower: %v", err)
	}
	defer func() { _ = foll.Close() }()

	md := repClaimSpec{ID: makeRepRunID(660), Key: "claim-failover-k"}
	claim, token, err := extAcquireClaim(ctx, prim, md)
	if err != nil || !claim.Claimed() || token == 0 {
		t.Fatalf("ClaimFinalizationWithToken: claimed=%v token=%d err=%v", claim.Claimed(), token, err)
	}

	// Replicate WAL records from primary to follower.
	var recs []wal.Record
	if err := primWAL.ReplayShard(1, 1, func(r wal.Record) error {
		cp := r
		cp.Payload = append([]byte(nil), r.Payload...)
		recs = append(recs, cp)
		return nil
	}); err != nil {
		t.Fatalf("ReplayShard: %v", err)
	}
	if err := foll.ApplyReplicated(recs); err != nil {
		t.Fatalf("ApplyReplicated: %v", err)
	}

	// Failover: follower becomes new primary. Wrong token must NOT release.
	if err := extReleaseClaim(ctx, foll, md, token+999); err != nil {
		t.Fatalf("ReleaseFinalizationByID wrong token: %v", err)
	}
	if dup, err := extClaim(ctx, foll, md); err != nil || dup.Claimed() {
		t.Fatalf("claim should still be held after a release with the wrong token: claimed=%v err=%v", dup.Claimed(), err)
	}

	// Release on new primary by (md, token) without any local handle map!
	if err := extReleaseClaim(ctx, foll, md, token); err != nil {
		t.Fatalf("ReleaseFinalizationByID valid token: %v", err)
	}
	reacq, newTok, err := extAcquireClaim(ctx, foll, md)
	if err != nil || !reacq.Claimed() || newTok <= token {
		t.Fatalf("expected re-acquire after failover release: claimed=%v newTok=%d oldTok=%d err=%v", reacq.Claimed(), newTok, token, err)
	}
}

func TestDeleteWithInfo_CapturesPrimaryAndPrevIdemKeys(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	primWALFS := sim.NewSimFS(sim.NewRand(9114))
	follWALFS := sim.NewSimFS(sim.NewRand(9115))
	primWAL, err := wal.Open(primWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("open prim wal: %v", err)
	}
	primCoord := wal.NewNodeWALCoordinator(primWAL, clk)
	defer func() { _ = primCoord.Close() }()

	prim, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithSharedWAL(primCoord),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new primary: %v", err)
	}
	defer func() { _ = prim.Close() }()

	foll, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(follWALFS, wal.WithPerShardLSN(true)),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new follower: %v", err)
	}
	defer func() { _ = foll.Close() }()

	id := makeRepRunID(670)
	if _, err := extCreate(ctx, prim, makeRepCreateState(id, "primary-k1")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	// Migrate run to a new idempotency key so "primary-k1" becomes a PrevIdemKey.
	migK2 := makeRepCreateState(id, "primary-k2")
	migK2.Events = [][]byte{[]byte(`{"name":"e"}`)}
	if err := extMigrate(ctx, prim, migK2); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	infos, err := prim.DeleteRecordWithInfo(ctx, statestore.DeleteRecordReq{ID: id.RunID})
	if err != nil {
		t.Fatalf("DeleteWithInfo: %v", err)
	}
	if len(infos) != 1 {
		t.Fatalf("DeleteWithInfo len=%d, want 1", len(infos))
	}
	if infos[0].RunID != id.RunID || infos[0].GlobalKey.Key != "primary-k2" {
		t.Fatalf("unexpected DeleteWithInfo primary: %+v", infos[0])
	}
	wantPrev := []statestore.GlobalKeyRef{{Namespace: id.AccountID.String(), Key: "primary-k1"}}
	if !reflect.DeepEqual(infos[0].PrevGlobalKeys, wantPrev) {
		t.Fatalf("DeleteWithInfo PrevGlobalKeys=%v, want %v", infos[0].PrevGlobalKeys, wantPrev)
	}

	// Replicate WAL to follower and verify PrevGlobalKeys survives WAL encoding into ScanRecentDeletedTombstones.
	var recs []wal.Record
	if err := primWAL.ReplayShard(1, 1, func(r wal.Record) error {
		cp := r
		cp.Payload = append([]byte(nil), r.Payload...)
		recs = append(recs, cp)
		return nil
	}); err != nil {
		t.Fatalf("ReplayShard: %v", err)
	}
	if err := foll.ApplyReplicated(recs); err != nil {
		t.Fatalf("ApplyReplicated: %v", err)
	}
	recent := foll.ScanRecentDeletedTombstones(clk.Now().Add(-time.Minute))
	if len(recent) != 1 || recent[0].GlobalKey.Key != "primary-k2" || !reflect.DeepEqual(recent[0].PrevGlobalKeys, wantPrev) {
		t.Fatalf("follower ScanRecentDeletedTombstones=%+v, want GlobalKey.Key=primary-k2 PrevGlobalKeys=%v", recent, wantPrev)
	}
}

func TestDelete_CallerCtxCancelStillQueuesFencedColdTombstone(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9116))
	coldFS := sim.NewSimFS(sim.NewRand(9117))

	var cancelDelete atomic.Bool
	hook := repHookFunc(func(callCtx context.Context, rec wal.Record) error {
		if rec.Type == wal.RecDeleteRun && cancelDelete.Load() {
			return context.Canceled
		}
		return nil
	})

	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(walFS, wal.WithPerShardLSN(true)),
		engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
		engine.WithReplicationHook(hook),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	id := makeRepRunID(680)
	if _, err := extCreate(ctx, eng, makeRepCreateState(id, "cancel-k1")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	_, createLSN, _, _ := eng.WALState()
	eng.SetCommittedLSN(createLSN)
	if err := eng.FlushRun(id.RunID); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}

	cancelDelete.Store(true)
	if err := extDelete(ctx, eng, id); !errors.Is(err, context.Canceled) {
		t.Fatalf("Delete err=%v, want context.Canceled", err)
	}

	// While delete LSN is NOT yet committed, FlushTombstones must NOT persist it.
	if err := eng.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones uncommitted: %v", err)
	}
	_, delLSN, _, _ := eng.WALState()

	// Once committed, cold tombstone flushes cleanly and checkpoint advances past delLSN
	// (no permanent coldTombPending WAL pin!).
	eng.SetCommittedLSN(delLSN)
	if err := eng.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones committed: %v", err)
	}
	if cp := eng.CheckpointLSN(); cp <= delLSN {
		t.Fatalf("CheckpointLSN=%d still pinned at/below delLSN=%d after commit + FlushTombstones", cp, delLSN)
	}
}

func TestFinishWALFailsClosedWhenCommitTrackingActiveWithoutHook(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9201))

	var eng *engine.Engine
	hook := repHookFunc(func(_ context.Context, rec wal.Record) error {
		eng.SetCommittedLSN(rec.LSN)
		return nil
	})

	var err error
	eng, err = engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(walFS, wal.WithPerShardLSN(true)),
		engine.WithReplicationHook(hook),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	id := makeRepRunID(700)
	if _, err := extCreate(ctx, eng, makeRepCreateState(id, "fc-k1")); err != nil {
		t.Fatalf("Create with hook: %v", err)
	}
	committedBefore := eng.CommittedLSN()
	if committedBefore == 0 {
		t.Fatalf("expected non-zero CommittedLSN after Create")
	}

	// Clear replication hook while commit tracking remains enabled (simulating
	// demotion or leadership transfer). Subsequent mutations must fail closed
	// with ErrFenced and must never locally advance CommittedLSN.
	eng.SetReplicationHook(nil)
	if _, err := extAppendItem(ctx, eng, id, "s1", []byte(`"unreplicated"`), 0); !errors.Is(err, engine.ErrFenced) {
		t.Fatalf("SaveStep without hook err=%v, want ErrFenced", err)
	}
	if got := eng.CommittedLSN(); got != committedBefore {
		t.Fatalf("CommittedLSN advanced without hook: got %d, want %d", got, committedBefore)
	}

	// Explicitly disabling commit tracking restores standalone single-node commits.
	eng.EnableCommitTracking(false)
	if _, err := extAppendItem(ctx, eng, id, "s2", []byte(`"standalone"`), 0); err != nil {
		t.Fatalf("SaveStep in standalone mode: %v", err)
	}
	if got := eng.CommittedLSN(); got <= committedBefore {
		t.Fatalf("CommittedLSN did not advance in standalone mode: got %d, want > %d", got, committedBefore)
	}
}

func TestColdFlushStampsPerRunLastMutLSNAndSkipsUncommitted(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9202))
	coldFS := sim.NewSimFS(sim.NewRand(9203))

	hook := repHookFunc(func(_ context.Context, _ wal.Record) error { return nil })
	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(walFS, wal.WithPerShardLSN(true)),
		engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
		engine.WithReplicationHook(hook),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}

	// 1. Create idA (LSN 1) and commit it. Create idB (LSN 2) and leave it uncommitted.
	idA := makeRepRunID(710)
	if _, err := extCreate(ctx, eng, makeRepCreateState(idA, "flush-kA")); err != nil {
		t.Fatalf("Create idA: %v", err)
	}
	_, lsnA, _, _ := eng.WALState()
	eng.SetCommittedLSN(lsnA)

	idB := makeRepRunID(711)
	if _, err := extCreate(ctx, eng, makeRepCreateState(idB, "flush-kB")); err != nil {
		t.Fatalf("Create idB: %v", err)
	}
	_, lsnB, _, _ := eng.WALState()
	if lsnB <= lsnA {
		t.Fatalf("expected lsnB (%d) > lsnA (%d)", lsnB, lsnA)
	}

	// Uncommitted idB must NOT be flushed to cold.
	if err := eng.FlushRun(idB.RunID); err != nil {
		t.Fatalf("FlushRun uncommitted idB: %v", err)
	}
	if entB, ok := eng.IndexLookup(idB.RunID); !ok || entB.TierState != engine.TierHot {
		t.Fatalf("uncommitted idB should remain TierHot, got ok=%v tier=%d", ok, entB.TierState)
	}

	// Committed idA flushes to cold and stamps its own LastMutLSN (lsnA), NOT shard StagedLSN (lsnB).
	if err := eng.FlushRun(idA.RunID); err != nil {
		t.Fatalf("FlushRun committed idA: %v", err)
	}
	if entA, ok := eng.IndexLookup(idA.RunID); !ok || entA.TierState != engine.TierCold {
		t.Fatalf("committed idA should be TierCold, got ok=%v tier=%d", ok, entA.TierState)
	}

	// Deposition + RebuildFromWAL(lsnA) must drop uncommitted idB while keeping committed idA.
	if err := eng.RebuildFromWAL(lsnA); err != nil {
		t.Fatalf("RebuildFromWAL(lsnA): %v", err)
	}
	if exists, err := extExists(ctx, eng, idA); err != nil || !exists {
		t.Fatalf("idA should survive RebuildFromWAL: exists=%v err=%v", exists, err)
	}
	if exists, err := extExists(ctx, eng, idB); err != nil || exists {
		t.Fatalf("uncommitted idB should be dropped by RebuildFromWAL: exists=%v err=%v", exists, err)
	}
	if err := eng.Close(); err != nil {
		t.Fatalf("close primary: %v", err)
	}

	// Inspect raw cold block summary to verify idA's FlushedLSN == lsnA (not lsnB).
	cs, err := cold.Open(coldFS, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("open cold store: %v", err)
	}
	rec, err := cs.Recover()
	_ = cs.Close()
	if err != nil {
		t.Fatalf("cold.Recover: %v", err)
	}
	var foundA bool
	for _, rr := range rec.LiveRuns {
		if rr.RunID == idA.RunID {
			foundA = true
			gotFlushedLSN := binary.LittleEndian.Uint64(rr.Summary[24:32])
			if gotFlushedLSN != lsnA {
				t.Fatalf("cold summary FlushedLSN for idA = %d, want per-run LastMutLSN %d (shard StagedLSN was %d)", gotFlushedLSN, lsnA, lsnB)
			}
		}
		if rr.RunID == idB.RunID {
			t.Fatalf("uncommitted idB must not appear in cold blocks")
		}
	}
	if !foundA {
		t.Fatalf("idA missing from cold recovery")
	}

	// 2. Concurrent follower ApplyReplicated batch + aggressive cold flushing must
	// never drop later records in the batch across crash recovery.
	primWALFS := sim.NewSimFS(sim.NewRand(9204))
	primWAL, err := wal.Open(primWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("open primWAL: %v", err)
	}
	primCoord := wal.NewNodeWALCoordinator(primWAL, clk)
	prim, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithSharedWAL(primCoord),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new prim: %v", err)
	}

	const numRuns = 4
	const stepsPerRun = 15
	runIDs := make([]repID, numRuns)
	for r := 0; r < numRuns; r++ {
		rid := makeRepRunID(uint64(720 + r))
		runIDs[r] = rid
		if _, err := extCreate(ctx, prim, makeRepCreateState(rid, fmt.Sprintf("batch-k-%d", r))); err != nil {
			t.Fatalf("prim Create %d: %v", r, err)
		}
		for s := 0; s < stepsPerRun; s++ {
			if _, err := extAppendItem(ctx, prim, rid, fmt.Sprintf("step-%d", s), []byte(fmt.Sprintf(`{"v":%d}`, s)), 0); err != nil {
				t.Fatalf("prim SaveStep %d/%d: %v", r, s, err)
			}
		}
	}
	var allRecs []wal.Record
	if err := primWAL.ReplayShard(1, 1, func(r wal.Record) error {
		cp := r
		cp.Payload = append([]byte(nil), r.Payload...)
		allRecs = append(allRecs, cp)
		return nil
	}); err != nil {
		t.Fatalf("ReplayShard: %v", err)
	}
	_ = prim.Close()
	_ = primWAL.Close()

	follWALFS := sim.NewSimFS(sim.NewRand(9205))
	follColdFS := sim.NewSimFS(sim.NewRand(9206))
	foll, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(follWALFS, wal.WithPerShardLSN(true)),
		engine.WithColdStore(follColdFS, cold.WithSyncIO(true)),
		engine.WithFlushAge(time.Second),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new follower: %v", err)
	}

	stopFlush := make(chan struct{})
	var flushWG sync.WaitGroup
	flushWG.Add(1)
	go func() {
		defer flushWG.Done()
		for {
			select {
			case <-stopFlush:
				return
			default:
				for _, rid := range runIDs {
					_ = foll.FlushRun(rid.RunID)
				}
				_, _ = foll.FlushAgedRuns()
			}
		}
	}()

	// Apply in multi-record batches while concurrent flushes hammer the follower.
	for i := 0; i < len(allRecs); i += 16 {
		end := i + 16
		if end > len(allRecs) {
			end = len(allRecs)
		}
		if err := foll.ApplyReplicated(allRecs[i:end]); err != nil {
			close(stopFlush)
			flushWG.Wait()
			t.Fatalf("ApplyReplicated[%d:%d]: %v", i, end, err)
		}
	}
	close(stopFlush)
	flushWG.Wait()

	// Reopen follower from disk (WAL + Cold) and verify every step of every run survived.
	if err := foll.Close(); err != nil {
		t.Fatalf("close follower: %v", err)
	}
	reopened, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(follWALFS, wal.WithPerShardLSN(true)),
		engine.WithColdStore(follColdFS, cold.WithSyncIO(true)),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("reopen follower: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	for r, rid := range runIDs {
		steps, err := extLoadItems(ctx, reopened, rid)
		if err != nil {
			t.Fatalf("reopened LoadSteps run %d: %v", r, err)
		}
		if len(steps) != stepsPerRun {
			t.Fatalf("reopened run %d has %d steps, want %d", r, len(steps), stepsPerRun)
		}
		for s := 0; s < stepsPerRun; s++ {
			want := fmt.Sprintf(`{"v":%d}`, s)
			if got := string(steps[fmt.Sprintf("step-%d", s)]); got != want {
				t.Fatalf("reopened run %d step-%d = %q, want %q", r, s, got, want)
			}
		}
	}
}

func TestFlushDirtyForSnapshotWaitsForInFlightColdDelete(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	primWALFS := sim.NewSimFS(sim.NewRand(9210))
	primColdFS := sim.NewSimFS(sim.NewRand(9211))

	delInHook := make(chan uint64, 1)
	releaseDel := make(chan struct{})
	hook := repHookFunc(func(_ context.Context, rec wal.Record) error {
		if rec.Type == wal.RecDeleteRun {
			delInHook <- rec.LSN
			<-releaseDel
		}
		return nil
	})

	prim, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(primWALFS, wal.WithPerShardLSN(true)),
		engine.WithColdStore(primColdFS, cold.WithSyncIO(true)),
		engine.WithReplicationHook(hook),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new primary: %v", err)
	}
	defer func() { _ = prim.Close() }()

	id := makeRepRunID(730)
	if _, err := extCreate(ctx, prim, makeRepCreateState(id, "del-snap-k1")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	_, createLSN, _, _ := prim.WALState()
	prim.SetCommittedLSN(createLSN)
	if err := prim.FlushRun(id.RunID); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}

	// Start Delete on the cold run and pause inside finishWAL BEFORE cold.DeleteRunWithLSN runs.
	delErrCh := make(chan error, 1)
	go func() {
		delErrCh <- extDelete(ctx, prim, id)
	}()
	delLSN := <-delInHook

	// Start FlushDirtyForSnapshot(delLSN) while the cold delete is uncommitted and in flight.
	snapDone := make(chan error, 1)
	go func() {
		snapDone <- prim.FlushDirtyForSnapshot(ctx, delLSN, 0)
	}()

	select {
	case err := <-snapDone:
		t.Fatalf("FlushDirtyForSnapshot returned early before commit/cold-delete: %v", err)
	case <-time.After(15 * time.Millisecond):
	}

	// Even after CommittedLSN advances to delLSN, FlushDirtyForSnapshot must STILL
	// wait for deleteInternal to finish calling cold.DeleteRunWithLSN.
	prim.SetCommittedLSN(delLSN)
	select {
	case err := <-snapDone:
		t.Fatalf("FlushDirtyForSnapshot returned early before cold.DeleteRunWithLSN completed: %v", err)
	case <-time.After(15 * time.Millisecond):
	}

	// Unblock Delete -> registers cold tombstone -> FlushDirtyForSnapshot completes.
	close(releaseDel)
	if err := <-delErrCh; err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := <-snapDone; err != nil {
		t.Fatalf("FlushDirtyForSnapshot: %v", err)
	}

	// Pin and transfer snapshot to a fresh follower; deleted run must NOT resurrect.
	snap, err := prim.PinCatchupSnapshotUpTo(delLSN)
	if err != nil {
		t.Fatalf("PinCatchupSnapshotUpTo: %v", err)
	}
	defer snap.Unpin()

	follWALFS := sim.NewSimFS(sim.NewRand(9212))
	follColdFS := sim.NewSimFS(sim.NewRand(9213))
	foll, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(follWALFS, wal.WithPerShardLSN(true)),
		engine.WithColdStore(follColdFS, cold.WithSyncIO(true)),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new follower: %v", err)
	}
	defer func() { _ = foll.Close() }()

	if err := foll.WipeColdAndAuxForInstall(); err != nil {
		t.Fatalf("WipeColdAndAuxForInstall: %v", err)
	}
	buf := make([]byte, 64<<10)
	for _, blk := range snap.ColdBlocks {
		var off int64
		for off < blk.Size {
			n, rErr := prim.ReadColdBlockChunk(blk.Filename, off, buf)
			if n > 0 {
				if wErr := foll.WriteColdBlockChunk(blk.Filename, off, buf[:n]); wErr != nil {
					t.Fatalf("WriteColdBlockChunk: %v", wErr)
				}
				off += int64(n)
			}
			if errors.Is(rErr, io.EOF) {
				break
			}
			if rErr != nil {
				t.Fatalf("ReadColdBlockChunk: %v", rErr)
			}
		}
		if err := foll.FinalizeColdBlock(blk.Filename); err != nil {
			t.Fatalf("FinalizeColdBlock: %v", err)
		}
	}
	for _, seg := range snap.AuxSegments {
		var off int64
		for off < seg.Size {
			n, rErr := prim.ReadAuxSegmentChunk(seg.Filename, off, buf)
			if n > 0 {
				if wErr := foll.WriteAuxSegmentChunk(seg.Filename, off, buf[:n]); wErr != nil {
					t.Fatalf("WriteAuxSegmentChunk: %v", wErr)
				}
				off += int64(n)
			}
			if errors.Is(rErr, io.EOF) {
				break
			}
			if rErr != nil {
				t.Fatalf("ReadAuxSegmentChunk: %v", rErr)
			}
		}
		if err := foll.FinalizeAuxSegment(seg.Filename); err != nil {
			t.Fatalf("FinalizeAuxSegment: %v", err)
		}
	}

	term, _, _, ph := prim.WALState()
	if err := foll.ResetFromColdSnapshot(term, delLSN, ph); err != nil {
		t.Fatalf("ResetFromColdSnapshot: %v", err)
	}
	if exists, err := extExists(ctx, foll, id); err != nil || exists {
		t.Fatalf("deleted run resurrected on follower after catchup snapshot: exists=%v err=%v", exists, err)
	}
}

func TestSnapshotInstallPausesBackgroundMaintenanceAndTombstoneFlush(t *testing.T) {
	ctx := context.Background()
	clk := sys.NewRealClock()

	// Build a primary snapshot containing blk-000001.dat with a known run.
	primWALFS := sim.NewSimFS(sim.NewRand(9220))
	primColdFS := sim.NewSimFS(sim.NewRand(9221))
	prim, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(primWALFS, wal.WithPerShardLSN(true)),
		engine.WithColdStore(primColdFS, cold.WithSyncIO(true)),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new primary: %v", err)
	}
	defer func() { _ = prim.Close() }()

	snapID := makeRepRunID(740)
	if _, err := extCreate(ctx, prim, makeRepCreateState(snapID, "snap-install-k1")); err != nil {
		t.Fatalf("prim Create: %v", err)
	}
	if _, err := extAppendItem(ctx, prim, snapID, "s1", []byte(`"from-primary"`), 0); err != nil {
		t.Fatalf("prim SaveStep: %v", err)
	}
	term, snapLSN, _, ph := prim.WALState()
	if err := prim.FlushDirtyForSnapshot(ctx, snapLSN, 0); err != nil {
		t.Fatalf("prim FlushDirtyForSnapshot: %v", err)
	}
	snap, err := prim.PinCatchupSnapshotUpTo(snapLSN)
	if err != nil {
		t.Fatalf("prim PinCatchupSnapshotUpTo: %v", err)
	}
	defer snap.Unpin()
	if len(snap.ColdBlocks) == 0 {
		t.Fatalf("expected at least 1 cold block in primary snapshot")
	}

	// Read full expected bytes of every primary snapshot cold block.
	expectedBlocks := make(map[string][]byte, len(snap.ColdBlocks))
	for _, blk := range snap.ColdBlocks {
		data := make([]byte, blk.Size)
		var off int64
		for off < blk.Size {
			n, rErr := prim.ReadColdBlockChunk(blk.Filename, off, data[off:])
			off += int64(n)
			if errors.Is(rErr, io.EOF) {
				break
			}
			if rErr != nil {
				t.Fatalf("ReadColdBlockChunk %s: %v", blk.Filename, rErr)
			}
		}
		expectedBlocks[blk.Filename] = data
	}

	// Start follower with aggressive 1ms background maintenance + flushAge=1s + tombFlushLoop.
	follWALFS := sim.NewSimFS(sim.NewRand(9222))
	follColdFS := sim.NewSimFS(sim.NewRand(9223))
	foll, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(follWALFS, wal.WithPerShardLSN(true)),
		engine.WithColdStore(follColdFS, cold.WithSyncIO(true)),
		engine.WithFlushAge(time.Second),
		engine.WithBackgroundMaintenance(time.Millisecond),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new follower: %v", err)
	}
	defer func() { _ = foll.Close() }()

	// Populate local follower hot runs and a deleted cold run so background loops have active work.
	for i := 0; i < 4; i++ {
		lid := makeRepRunID(uint64(750 + i))
		if _, err := extCreate(ctx, foll, makeRepCreateState(lid, fmt.Sprintf("foll-k-%d", i))); err != nil {
			t.Fatalf("foll Create %d: %v", i, err)
		}
		if i == 0 {
			if err := foll.FlushRun(lid.RunID); err != nil {
				t.Fatalf("foll FlushRun: %v", err)
			}
			if err := extDelete(ctx, foll, lid); err != nil {
				t.Fatalf("foll Delete: %v", err)
			}
		}
	}

	// Begin snapshot install: pauses background maintenance and tombstone flushes.
	if err := foll.WipeColdAndAuxForInstall(); err != nil {
		t.Fatalf("WipeColdAndAuxForInstall: %v", err)
	}

	// Write snapshot cold blocks while aggressive 1ms maintenance and explicit
	// flush/defrag/spill calls execute concurrently.
	for _, blk := range snap.ColdBlocks {
		raw := expectedBlocks[blk.Filename]
		half := len(raw) / 2
		if err := foll.WriteColdBlockChunk(blk.Filename, 0, raw[:half]); err != nil {
			t.Fatalf("WriteColdBlockChunk part 1: %v", err)
		}
		// Give background loops plenty of ticks while file is partially written.
		time.Sleep(25 * time.Millisecond)
		if n, err := foll.FlushAgedRuns(); err != nil || n != 0 {
			t.Fatalf("FlushAgedRuns during install = (%d, %v), want (0, nil)", n, err)
		}
		if n, err := foll.FlushForPressure(); err != nil || n != 0 {
			t.Fatalf("FlushForPressure during install = (%d, %v), want (0, nil)", n, err)
		}
		if n, err := foll.FlushForWALBudget(); err != nil || n != 0 {
			t.Fatalf("FlushForWALBudget during install = (%d, %v), want (0, nil)", n, err)
		}
		if err := foll.FlushTombstones(); err != nil {
			t.Fatalf("FlushTombstones during install: %v", err)
		}
		if res, err := foll.DefragStep(); err != nil || res.BlockID != 0 || res.RecordsRelocated != 0 {
			t.Fatalf("DefragStep during install = (%+v, %v), want zero/nil", res, err)
		}
		if ni, nc, err := foll.SpillAux(); err != nil || ni != 0 || nc != 0 {
			t.Fatalf("SpillAux during install = (%d, %d, %v), want (0, 0, nil)", ni, nc, err)
		}
		if err := foll.WriteColdBlockChunk(blk.Filename, int64(half), raw[half:]); err != nil {
			t.Fatalf("WriteColdBlockChunk part 2: %v", err)
		}
		if err := foll.FinalizeColdBlock(blk.Filename); err != nil {
			t.Fatalf("FinalizeColdBlock: %v", err)
		}
	}

	// Verify blk-000001.dat (and every transferred block) was NOT overwritten on disk.
	for name, want := range expectedBlocks {
		f, err := follColdFS.Open(name)
		if err != nil {
			t.Fatalf("open %s on follower fs: %v", name, err)
		}
		sz, err := f.Size()
		if err != nil {
			_ = f.Close()
			t.Fatalf("size %s: %v", name, err)
		}
		got := make([]byte, sz)
		_, _ = f.Pread(got, 0)
		_ = f.Close()
		if !bytes.Equal(got, want) {
			t.Fatalf("transferred block %s corrupted/overwritten during install (got %dB, want %dB)", name, len(got), len(want))
		}
	}

	if err := foll.ResetFromColdSnapshot(term, snapLSN, ph); err != nil {
		t.Fatalf("ResetFromColdSnapshot: %v", err)
	}
	steps, err := extLoadItems(ctx, foll, snapID)
	if err != nil || string(steps["s1"]) != `"from-primary"` {
		t.Fatalf("follower LoadSteps after snapshot install = (%v, %v), want s1=\"from-primary\"", steps, err)
	}

	// Verify AbortSnapshotInstall resumes maintenance after a failed install.
	if err := foll.WipeColdAndAuxForInstall(); err != nil {
		t.Fatalf("second WipeColdAndAuxForInstall: %v", err)
	}
	foll.AbortSnapshotInstall()
	// After abort, calling SpillAux/FlushTombstones must execute without error.
	if err := foll.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones after AbortSnapshotInstall: %v", err)
	}
}

func TestFinalizationClaimTokenNoReuseAfterFullReclaimAndSpillReleaseTOCTOU(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9230))
	coldFS := sim.NewSimFS(sim.NewRand(9231))

	// Part A: Claim token must never reset to 1 or repeat across restart after
	// full WAL reclamation and claim expiry/pruning.
	eng1, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(walFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(4096)),
		engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
		engine.WithClaimTTL(time.Hour),
		engine.WithAuxSpillAge(time.Minute),

		engine.WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new eng1: %v", err)
	}

	id1 := makeRepRunID(760)
	md1 := repClaimSpec{ID: id1}
	c1, tok1, err := extAcquireClaim(ctx, eng1, md1)
	if err != nil || !c1.Claimed() || tok1 == 0 {
		t.Fatalf("ClaimFinalizationWithToken 1: claimed=%v tok=%d err=%v", c1.Claimed(), tok1, err)
	}
	// Advance past claim TTL, spill/prune aux, rotate and reclaim WAL completely.
	clk.Advance(2 * time.Hour)
	if _, _, err := eng1.SpillAux(); err != nil {
		t.Fatalf("SpillAux: %v", err)
	}
	for i := 0; i < 16; i++ {
		rid := makeRepRunID(uint64(770 + i))
		if _, err := extCreate(ctx, eng1, makeRepCreateState(rid, fmt.Sprintf("pad-%d", i))); err != nil {
			t.Fatalf("Create pad %d: %v", i, err)
		}
		if err := eng1.FlushRun(rid.RunID); err != nil {
			t.Fatalf("FlushRun pad %d: %v", i, err)
		}
	}
	if _, err := eng1.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL: %v", err)
	}
	if err := eng1.Close(); err != nil {
		t.Fatalf("close eng1: %v", err)
	}

	// Reopen on the same FS after full reclaim + expiry.
	clk.Advance(time.Second)
	eng2, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(walFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(4096)),
		engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
		engine.WithClaimTTL(time.Hour),
		engine.WithAuxSpillAge(time.Minute),

		engine.WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("reopen eng2: %v", err)
	}
	c2, tok2, err := extAcquireClaim(ctx, eng2, md1)
	if err != nil || !c2.Claimed() {
		t.Fatalf("ClaimFinalizationWithToken 2: claimed=%v tok=%d err=%v", c2.Claimed(), tok2, err)
	}
	if tok2 <= tok1 || tok2 == 1 {
		t.Fatalf("claim token reused or regressed across restart: tok1=%d tok2=%d", tok1, tok2)
	}
	if err := eng2.Close(); err != nil {
		t.Fatalf("close eng2: %v", err)
	}

	// Part B: Stale ReleaseFinalizationByID paused in finishWAL must not
	// invalidate a newer claim in hot RAM or auxSpill.
	walFS2 := sim.NewSimFS(sim.NewRand(9232))
	coldFS2 := sim.NewSimFS(sim.NewRand(9233))
	relEntered := make(chan struct{}, 1)
	relUnblock := make(chan struct{})
	var pauseRelease atomic.Bool

	var eng3 *engine.Engine
	hook := repHookFunc(func(_ context.Context, rec wal.Record) error {
		if rec.Type == wal.RecReleaseFinalization && pauseRelease.Load() {
			relEntered <- struct{}{}
			<-relUnblock
		}
		eng3.SetCommittedLSN(rec.LSN)
		return nil
	})
	eng3, err = engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(walFS2, wal.WithPerShardLSN(true)),
		engine.WithColdStore(coldFS2, cold.WithSyncIO(true)),
		engine.WithClaimTTL(time.Hour),
		engine.WithAuxSpillAge(time.Minute),
		engine.WithReplicationHook(hook),

		engine.WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new eng3: %v", err)
	}
	defer func() { _ = eng3.Close() }()

	mdT := repClaimSpec{ID: makeRepRunID(790)}
	firstClaim, firstTok, err := extAcquireClaim(ctx, eng3, mdT)
	if err != nil || !firstClaim.Claimed() {
		t.Fatalf("initial ClaimFinalizationWithToken: claimed=%v err=%v", firstClaim.Claimed(), err)
	}
	// Age past auxSpillAge (1m) but stay well within claimTTL (1h), then spill to auxSpill.
	clk.Advance(2 * time.Minute)
	if _, nClaims, err := eng3.SpillAux(); err != nil || nClaims != 1 {
		t.Fatalf("SpillAux expected 1 claim spilled, got (%d, %v)", nClaims, err)
	}

	// Start ReleaseFinalizationByID(firstTok) and pause it inside finishWAL.
	pauseRelease.Store(true)
	relErrCh := make(chan error, 1)
	go func() {
		relErrCh <- extReleaseClaim(ctx, eng3, mdT, firstTok)
	}()
	<-relEntered
	pauseRelease.Store(false)

	// While Release(firstTok) is paused, firstTok expires and a new caller
	// acquires secondTok and spills it to auxSpill.
	clk.Advance(2 * time.Hour)
	secondClaim, secondTok, err := extAcquireClaim(ctx, eng3, mdT)
	if err != nil || !secondClaim.Claimed() || secondTok <= firstTok {
		t.Fatalf("re-claim after expiry: claimed=%v secondTok=%d firstTok=%d err=%v", secondClaim.Claimed(), secondTok, firstTok, err)
	}
	clk.Advance(2 * time.Minute)
	if _, nClaims, err := eng3.SpillAux(); err != nil || nClaims != 1 {
		t.Fatalf("second SpillAux expected 1 claim spilled, got (%d, %v)", nClaims, err)
	}

	// Now unblock the stale Release(firstTok).
	close(relUnblock)
	if err := <-relErrCh; err != nil {
		t.Fatalf("stale ReleaseFinalizationByID: %v", err)
	}

	// The newer claim (secondTok) MUST still be held!
	contender, err := extClaim(ctx, eng3, mdT)
	if err != nil {
		t.Fatalf("contender ClaimFinalization: %v", err)
	}
	if contender.Claimed() {
		t.Fatalf("stale ReleaseFinalizationByID(%d) invalidated newer spilled claim (%d)", firstTok, secondTok)
	}
}

type slowColdReadFS struct {
	sys.FileStore
	clk   *sim.SimClock
	delay time.Duration
}

func (s *slowColdReadFS) Open(name string) (sys.File, error) {
	f, err := s.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(name, "blk-") {
		return &slowColdReadFile{File: f, clk: s.clk, delay: s.delay}, nil
	}
	return f, nil
}

type slowColdReadFile struct {
	sys.File
	clk   *sim.SimClock
	delay time.Duration
}

func (f *slowColdReadFile) Pread(p []byte, off int64) (int, error) {
	if f.delay > 0 {
		f.clk.Advance(f.delay)
	}
	return f.File.Pread(p, off)
}

func TestEngineTelemetryTracksApplyAndColdReadLatency(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9240))
	rawColdFS := sim.NewSimFS(sim.NewRand(9241))
	coldFS := &slowColdReadFS{FileStore: rawColdFS, clk: clk, delay: 5 * time.Millisecond}

	var (
		eng            *engine.Engine
		seenQueueDepth atomic.Uint32
	)
	hook := repHookFunc(func(_ context.Context, rec wal.Record) error {
		if d := eng.Telemetry().QueueDepth; d > seenQueueDepth.Load() {
			seenQueueDepth.Store(d)
		}
		clk.Advance(3 * time.Millisecond)
		eng.SetCommittedLSN(rec.LSN)
		return nil
	})

	var err error
	eng, err = engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(walFS, wal.WithPerShardLSN(true)),
		engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
		engine.WithReplicationHook(hook),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if tel := eng.Telemetry(); tel.LocalApplyP99US != 0 || tel.DiskReadP99US != 0 || tel.QueueDepth != 0 {
		t.Fatalf("initial Telemetry = %+v, want all zeroes", tel)
	}

	id := makeRepRunID(800)
	if _, err := extCreate(ctx, eng, makeRepCreateState(id, "tel-k1")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := extAppendItem(ctx, eng, id, "s1", []byte(`"v1"`), 0); err != nil {
		t.Fatalf("SaveStep: %v", err)
	}

	telAfterWrite := eng.Telemetry()
	if seenQueueDepth.Load() == 0 {
		t.Fatalf("expected non-zero QueueDepth during active mutation")
	}
	if telAfterWrite.QueueDepth != 0 {
		t.Fatalf("expected QueueDepth == 0 at rest, got %d", telAfterWrite.QueueDepth)
	}
	if telAfterWrite.LocalApplyP99US < 3000 {
		t.Fatalf("LocalApplyP99US = %d, want >= 3000 (3ms)", telAfterWrite.LocalApplyP99US)
	}
	if telAfterWrite.DiskReadP99US != 0 {
		t.Fatalf("hot-only workload should have DiskReadP99US == 0, got %d", telAfterWrite.DiskReadP99US)
	}

	// Flush run to cold, then read from cold to populate DiskReadP99US.
	if err := eng.FlushRun(id.RunID); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}
	if _, err := extLoadMeta(ctx, eng, id); err != nil {
		t.Fatalf("LoadMetadata cold: %v", err)
	}
	if _, err := extLoadItems(ctx, eng, id); err != nil {
		t.Fatalf("LoadSteps cold: %v", err)
	}

	telAfterCold := eng.Telemetry()
	if telAfterCold.DiskReadP99US < 5000 {
		t.Fatalf("DiskReadP99US = %d, want >= 5000 (5ms)", telAfterCold.DiskReadP99US)
	}
}

func TestFlushDirtyForSnapshot_ReleaseHotClaimClearsAuxSpill(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9301))
	coldFS := sim.NewSimFS(sim.NewRand(9302))

	var (
		eng          *engine.Engine
		pauseRelease atomic.Bool
	)
	relEntered := make(chan struct{}, 1)
	relUnblock := make(chan struct{})
	hook := repHookFunc(func(_ context.Context, rec wal.Record) error {
		if rec.Type == wal.RecReleaseFinalization && pauseRelease.Load() {
			relEntered <- struct{}{}
			<-relUnblock
		}
		eng.SetCommittedLSN(rec.LSN)
		return nil
	})

	var err error
	eng, err = engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(walFS, wal.WithPerShardLSN(true)),
		engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
		engine.WithClaimTTL(24*time.Hour),
		engine.WithReplicationHook(hook),

		engine.WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Part A: acquire hot claim -> FlushDirtyForSnapshot mirrors it to auxSpill
	// -> ReleaseFinalizationByID must emit IsReleased:true to auxSpill so the
	// next ClaimFinalization succeeds instead of hitting a stale spilled entry.
	md := repClaimSpec{ID: makeRepRunID(810)}
	c1, tok1, err := extAcquireClaim(ctx, eng, md)
	if err != nil || !c1.Claimed() {
		t.Fatalf("initial ClaimFinalizationWithToken: claimed=%v tok=%d err=%v", c1.Claimed(), tok1, err)
	}
	_, snapLSN, _, _ := eng.WALState()
	if err := eng.FlushDirtyForSnapshot(ctx, snapLSN, 0); err != nil {
		t.Fatalf("FlushDirtyForSnapshot: %v", err)
	}

	if err := extReleaseClaim(ctx, eng, md, tok1); err != nil {
		t.Fatalf("ReleaseFinalizationByID: %v", err)
	}

	c2, tok2, err := extAcquireClaim(ctx, eng, md)
	if err != nil || !c2.Claimed() {
		t.Fatalf("ClaimFinalization after snapshot+release failed (stale auxSpill claim): claimed=%v tok=%d err=%v", c2.Claimed(), tok2, err)
	}

	// Part B: with commit tracking enabled, while a release of a
	// snapshot-mirrored hot claim is paused in finishWAL before commit, a
	// concurrent ClaimFinalization must not re-acquire until the release
	// commits.
	_, snapLSN2, _, _ := eng.WALState()
	if err := eng.FlushDirtyForSnapshot(ctx, snapLSN2, 0); err != nil {
		t.Fatalf("FlushDirtyForSnapshot 2: %v", err)
	}
	var unblockOnce sync.Once
	unblock := func() { unblockOnce.Do(func() { close(relUnblock) }) }
	defer unblock()
	pauseRelease.Store(true)
	relErrCh := make(chan error, 1)
	go func() {
		relErrCh <- extReleaseClaim(ctx, eng, md, tok2)
	}()
	<-relEntered
	pauseRelease.Store(false)

	early, _, err := extAcquireClaim(ctx, eng, md)
	if err != nil {
		t.Fatalf("concurrent claim during uncommitted release: %v", err)
	}
	if early.Claimed() {
		t.Fatalf("concurrent ClaimFinalization succeeded before mirrored release (tok=%d) committed", tok2)
	}
	unblock()
	if err := <-relErrCh; err != nil {
		t.Fatalf("paused ReleaseFinalizationByID: %v", err)
	}

	c3, tok3, err := extAcquireClaim(ctx, eng, md)
	if err != nil || !c3.Claimed() || tok3 <= tok2 {
		t.Fatalf("re-claim after committed release: claimed=%v tok3=%d tok2=%d err=%v", c3.Claimed(), tok3, tok2, err)
	}
	contender, err := extClaim(ctx, eng, md)
	if err != nil {
		t.Fatalf("contender ClaimFinalization: %v", err)
	}
	if contender.Claimed() {
		t.Fatalf("older release (tok=%d) invalidated newer claim (tok=%d)", tok2, tok3)
	}
	if err := c3.Release(ctx); err != nil {
		t.Fatalf("release c3: %v", err)
	}
	c4, err := extClaim(ctx, eng, md)
	if err != nil || !c4.Claimed() {
		t.Fatalf("re-claim after releasing c3 failed: claimed=%v err=%v", c4.Claimed(), err)
	}
}

func TestReclaimHookIgnoresStaleAllocAfterRebuildFromWAL(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9310))

	var (
		mu              sync.Mutex
		deferredRelease func()
	)
	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(128),
		engine.WithAuxMaxEntries(256),
		engine.WithPoisonOnFree(true),
		engine.WithWALStore(walFS, wal.WithPerShardLSN(true)),
		engine.WithReclaimHook(func(_ ulid.ULID, _ uint32, release func()) {
			mu.Lock()
			deferredRelease = release
			mu.Unlock()
		}),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	id1 := makeRepRunID(820)
	if _, err := extCreate(ctx, eng, makeRepCreateState(id1, "reclaim-k1")); err != nil {
		t.Fatalf("Create id1: %v", err)
	}
	if err := extDelete(ctx, eng, id1); err != nil {
		t.Fatalf("Delete id1: %v", err)
	}
	mu.Lock()
	rel := deferredRelease
	mu.Unlock()
	if rel == nil {
		t.Fatal("expected deferred reclaim callback from Delete")
	}

	// RebuildFromWAL swaps and closes the old slab allocator before rel() runs.
	if err := eng.RebuildFromWAL(0); err != nil {
		t.Fatalf("RebuildFromWAL(0): %v", err)
	}

	// Allocate a new run in the replacement arena so any stray free into the
	// new allocator would poison its slab handle.
	id2 := makeRepRunID(821)
	if _, err := extCreate(ctx, eng, makeRepCreateState(id2, "reclaim-k2")); err != nil {
		t.Fatalf("Create id2: %v", err)
	}
	if _, err := extAppendItem(ctx, eng, id2, "step-1", []byte(`"ok"`), 0); err != nil {
		t.Fatalf("SaveStep id2: %v", err)
	}

	// Invoking the stale release closure must be a safe no-op.
	rel()

	steps, err := extLoadItems(ctx, eng, id2)
	if err != nil {
		t.Fatalf("LoadSteps id2 after stale reclaim release: %v", err)
	}
	if string(steps["step-1"]) != `"ok"` {
		t.Fatalf("id2 step-1 = %q, want %q", string(steps["step-1"]), `"ok"`)
	}
}

func TestCheckpointLSNCappedByCommittedAndRebuildResetsCoordinator(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9320))
	coldFS := sim.NewSimFS(sim.NewRand(9321))

	sharedWAL, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("open wal: %v", err)
	}
	coord := wal.NewNodeWALCoordinator(sharedWAL, clk)
	defer func() { _ = coord.Close() }()

	var (
		eng       *engine.Engine
		blockHook atomic.Bool
	)
	hook := repHookFunc(func(_ context.Context, rec wal.Record) error {
		if blockHook.Load() {
			return context.Canceled
		}
		eng.SetCommittedLSN(rec.LSN)
		return nil
	})

	eng, err = engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(128),
		engine.WithAuxMaxEntries(256),
		engine.WithSharedWAL(coord),
		engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
		engine.WithReplicationHook(hook),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	id1 := makeRepRunID(830)
	if _, err := extCreate(ctx, eng, makeRepCreateState(id1, "ckpt-k1")); err != nil {
		t.Fatalf("Create id1: %v", err)
	}
	_, committedLSN, _, _ := eng.WALState()
	if err := eng.FlushRun(id1.RunID); err != nil {
		t.Fatalf("FlushRun id1: %v", err)
	}
	if _, err := eng.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL: %v", err)
	}
	safeBefore, ok := coord.EffectiveSafeLSN(1)
	if !ok || safeBefore != committedLSN+1 {
		t.Fatalf("EffectiveSafeLSN before rewind = (%d, %v), want (%d, true)", safeBefore, ok, committedLSN+1)
	}

	// Stage a durable but uncommitted claim release/claim beyond committedLSN;
	// CheckpointLSN must stay capped at committedLSN+1 rather than advancing
	// past committed state.
	blockHook.Store(true)
	mdUncommitted := repClaimSpec{ID: makeRepRunID(831)}
	if _, err := extClaim(ctx, eng, mdUncommitted); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for uncommitted claim, got %v", err)
	}
	if err := eng.FlushWAL(); err != nil {
		t.Fatalf("FlushWAL: %v", err)
	}
	if dur := eng.DurableLSN(); dur <= committedLSN {
		t.Fatalf("expected DurableLSN (%d) > committedLSN (%d)", dur, committedLSN)
	}
	if cp := eng.CheckpointLSN(); cp != committedLSN+1 {
		t.Fatalf("CheckpointLSN = %d, want %d (must not advance past committedLSN)", cp, committedLSN+1)
	}

	// Because id1 was already flushed to cold at committedLSN (> 0), bounded
	// RebuildFromWAL(0) must reject with ErrNeedCatchup instead of silently
	// retaining flushed cold data past the rollback point.
	if err := eng.RebuildFromWAL(0); !errors.Is(err, engine.ErrNeedCatchup) {
		t.Fatalf("RebuildFromWAL(0) with cold flushed at %d = %v, want ErrNeedCatchup", committedLSN, err)
	}

	// On a shard without cold data past 0, RebuildFromWAL(0) rewinds cleanly
	// and lowers NodeWALCoordinator's shard checkpoint back to 0.
	eng2, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(2),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(128),
		engine.WithAuxMaxEntries(256),
		engine.WithSharedWAL(coord),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new engine shard 2: %v", err)
	}
	defer func() { _ = eng2.Close() }()
	md2 := repClaimSpec{ID: makeRepRunID(832)}
	claim2, err := extClaim(ctx, eng2, md2)
	if err != nil {
		t.Fatalf("ClaimFinalization shard 2: %v", err)
	}
	if err := claim2.Release(ctx); err != nil {
		t.Fatalf("Release shard 2: %v", err)
	}
	if _, err := eng2.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL shard 2: %v", err)
	}
	if safe2Before, ok := coord.EffectiveSafeLSN(2); !ok || safe2Before == 0 {
		t.Fatalf("EffectiveSafeLSN(2) before rewind = (%d, %v), want (>0, true)", safe2Before, ok)
	}
	if err := eng2.RebuildFromWAL(0); err != nil {
		t.Fatalf("shard 2 RebuildFromWAL(0): %v", err)
	}
	safeAfter, ok := coord.EffectiveSafeLSN(2)
	if !ok || safeAfter != 0 {
		t.Fatalf("EffectiveSafeLSN(2) after RebuildFromWAL(0) = (%d, %v), want (0, true)", safeAfter, ok)
	}
}

func TestFinishWALWrapsErrorsWithMutationOutcomeUnknown(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9401))

	var (
		eng     *engine.Engine
		hookErr atomic.Pointer[error]
	)
	hook := repHookFunc(func(_ context.Context, rec wal.Record) error {
		if ep := hookErr.Load(); ep != nil {
			return *ep
		}
		eng.SetCommittedLSN(rec.LSN)
		return nil
	})

	var err error
	eng, err = engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(128),
		engine.WithAuxMaxEntries(256),
		engine.WithWALStore(walFS, wal.WithPerShardLSN(true)),
		engine.WithReplicationHook(hook),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	id := makeRepRunID(9401)
	if _, err := extCreate(ctx, eng, makeRepCreateState(id, "ambig-k1")); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// 1. Hook error after WAL staging must wrap both ErrMutationOutcomeUnknown
	// and the underlying hook error.
	depErr := fmt.Errorf("deposed: %w", engine.ErrFenced)
	hookErr.Store(&depErr)
	_, err = extAppendItem(ctx, eng, id, "s-hook", []byte(`"v"`), 0)
	if !errors.Is(err, engine.ErrMutationOutcomeUnknown) || !errors.Is(err, engine.ErrFenced) {
		t.Fatalf("post-stage hook error = %v, want ErrMutationOutcomeUnknown + ErrFenced", err)
	}
	hookErr.Store(nil)

	// 2. Commit tracking active with nil hook must also fail closed with
	// ErrMutationOutcomeUnknown + ErrFenced after staging.
	eng.SetReplicationHook(nil)
	err = eng.IncrementMetaSize(ctx, id.RunID, 10)
	if !errors.Is(err, engine.ErrMutationOutcomeUnknown) || !errors.Is(err, engine.ErrFenced) {
		t.Fatalf("commit-tracking nil hook error = %v, want ErrMutationOutcomeUnknown + ErrFenced", err)
	}

	// 3. Pre-stage rejection on a fenced engine must return plain ErrFenced
	// WITHOUT ErrMutationOutcomeUnknown so callers know nothing was staged.
	if _, _, _, err := eng.Fence(); err != nil {
		t.Fatalf("Fence: %v", err)
	}
	err = eng.IncrementMetaSize(ctx, id.RunID, 10)
	if !errors.Is(err, engine.ErrFenced) {
		t.Fatalf("pre-stage fenced error = %v, want ErrFenced", err)
	}
	if errors.Is(err, engine.ErrMutationOutcomeUnknown) {
		t.Fatalf("pre-stage fenced error %v must NOT wrap ErrMutationOutcomeUnknown", err)
	}

	// 4. Observer error after staging must wrap ErrMutationOutcomeUnknown.
	eng.Unfence(2)
	obsErr := errors.New("observer failure")
	eng.SetMutationObserver(func(rec wal.Record, waitWAL func() error) error {
		if err := waitWAL(); err != nil {
			return err
		}
		return obsErr
	})
	_, err = extAppendItem(ctx, eng, id, "s-obs", []byte(`"v2"`), 0)
	if !errors.Is(err, engine.ErrMutationOutcomeUnknown) || !errors.Is(err, obsErr) {
		t.Fatalf("post-stage observer error = %v, want ErrMutationOutcomeUnknown + obsErr", err)
	}
}

func TestFlushDirtyForSnapshotHandlesConcurrentInFlightLSN(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	var (
		prim  *engine.Engine
		capMu sync.Mutex
		recs  = make(map[uint64]wal.Record)
	)
	hook := repHookFunc(func(_ context.Context, rec wal.Record) error {
		cp := rec
		cp.Payload = append([]byte(nil), rec.Payload...)
		capMu.Lock()
		recs[rec.LSN] = cp
		capMu.Unlock()
		time.Sleep(25 * time.Microsecond)
		prim.SetCommittedLSN(rec.LSN)
		return nil
	})

	var err error
	prim, err = engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(8<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(sim.NewSimFS(sim.NewRand(9410)), wal.WithPerShardLSN(true)),
		engine.WithColdStore(sim.NewSimFS(sim.NewRand(9411)), cold.WithSyncIO(true)),
		engine.WithReplicationHook(hook),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new primary: %v", err)
	}
	defer func() { _ = prim.Close() }()

	id := makeRepRunID(9410)
	if _, err := extCreate(ctx, prim, makeRepCreateState(id, "snap-race-k1")); err != nil {
		t.Fatalf("Create: %v", err)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := extAppendItem(ctx, prim, id, fmt.Sprintf("s%d", i), []byte(`"v"`), 0); err != nil {
				return
			}
		}
	}()

	var (
		snapTerm, snapLSN uint64
		snap              *engine.CatchupSnapshot
	)
	for i := 0; i < 40; i++ {
		snapTerm, snapLSN, _, _ = prim.WALState()
		if err := prim.FlushDirtyForSnapshot(ctx, snapLSN, 0); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("FlushDirtyForSnapshot iter %d: %v", i, err)
		}
		if i == 39 {
			snap, err = prim.PinCatchupSnapshotUpTo(snapLSN)
			if err != nil {
				close(stop)
				wg.Wait()
				t.Fatalf("PinCatchupSnapshotUpTo: %v", err)
			}
		}
	}
	close(stop)
	wg.Wait()
	defer snap.Unpin()

	foll, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(8<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(sim.NewSimFS(sim.NewRand(9412)), wal.WithPerShardLSN(true)),
		engine.WithColdStore(sim.NewSimFS(sim.NewRand(9413)), cold.WithSyncIO(true)),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new follower: %v", err)
	}
	defer func() { _ = foll.Close() }()

	if err := foll.WipeColdAndAuxForInstall(); err != nil {
		t.Fatalf("WipeColdAndAuxForInstall: %v", err)
	}
	buf := make([]byte, 64<<10)
	for _, blk := range snap.ColdBlocks {
		var off int64
		for off < blk.Size {
			want := min(int64(len(buf)), blk.Size-off)
			n, rErr := prim.ReadColdBlockChunk(blk.Filename, off, buf[:want])
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				t.Fatalf("ReadColdBlockChunk: %v", rErr)
			}
			if n == 0 {
				break
			}
			if err := foll.WriteColdBlockChunk(blk.Filename, off, buf[:n]); err != nil {
				t.Fatalf("WriteColdBlockChunk: %v", err)
			}
			off += int64(n)
		}
		if err := foll.FinalizeColdBlock(blk.Filename); err != nil {
			t.Fatalf("FinalizeColdBlock: %v", err)
		}
	}

	capMu.Lock()
	snapHash := recs[snapLSN].PrefixHash
	var maxLSN uint64
	for l := range recs {
		if l > maxLSN {
			maxLSN = l
		}
	}
	var tail []wal.Record
	for l := snapLSN + 1; l <= maxLSN; l++ {
		tail = append(tail, recs[l])
	}
	capMu.Unlock()

	if err := foll.ResetFromColdSnapshot(snapTerm, snapLSN, snapHash); err != nil {
		t.Fatalf("ResetFromColdSnapshot: %v", err)
	}
	if err := foll.ApplyReplicated(tail); err != nil {
		t.Fatalf("ApplyReplicated tail: %v", err)
	}

	primSteps, err := extLoadItems(ctx, prim, id)
	if err != nil {
		t.Fatalf("prim LoadSteps: %v", err)
	}
	follSteps, err := extLoadItems(ctx, foll, id)
	if err != nil {
		t.Fatalf("foll LoadSteps: %v", err)
	}
	if len(follSteps) != len(primSteps) {
		t.Fatalf("follower steps=%d != primary steps=%d", len(follSteps), len(primSteps))
	}
	for k, v := range primSteps {
		if !bytes.Equal(follSteps[k], v) {
			t.Fatalf("step %s mismatch: foll=%q prim=%q", k, follSteps[k], v)
		}
	}
}

func TestFollowerReclaimWALCappedByAppliedLSNAndSkipsDuringInstall(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	// Part A: Follower ReclaimWAL must not advance wal.ckpt past durable WAL
	// records that have not yet been applied to in-memory state.
	var (
		capMu    sync.Mutex
		captured []wal.Record
	)
	prim, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(sim.NewSimFS(sim.NewRand(9420)), wal.WithPerShardLSN(true)),
		engine.WithColdStore(sim.NewSimFS(sim.NewRand(9421)), cold.WithSyncIO(true)),
		engine.WithMutationObserver(func(rec wal.Record, waitWAL func() error) error {
			if err := waitWAL(); err != nil {
				return err
			}
			cp := rec
			cp.Payload = append([]byte(nil), rec.Payload...)
			capMu.Lock()
			captured = append(captured, cp)
			capMu.Unlock()
			return nil
		}),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new primary: %v", err)
	}
	defer func() { _ = prim.Close() }()

	id := makeRepRunID(9420)
	if _, err := extCreate(ctx, prim, makeRepCreateState(id, "foll-ckpt-k1")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := extAppendItem(ctx, prim, id, "s1", []byte(`{"v":1}`), 0); err != nil {
		t.Fatalf("SaveStep: %v", err)
	}

	follWALFS := sim.NewSimFS(sim.NewRand(9422))
	follColdFS := sim.NewSimFS(sim.NewRand(9423))
	fw, err := wal.Open(follWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("open follower wal: %v", err)
	}
	fcoord := wal.NewNodeWALCoordinator(fw, clk)
	fcoord.RegisterShard(1)
	foll, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithColdStore(follColdFS, cold.WithSyncIO(true)),
		engine.WithSharedWAL(fcoord),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new follower: %v", err)
	}
	if err := foll.ApplyReplicated(captured[:1]); err != nil {
		t.Fatalf("ApplyReplicated create: %v", err)
	}
	if err := foll.FlushRun(id.RunID); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}
	// Persist record 2 to WAL without applying it to DRAM yet.
	sa, err := fw.AppendStagedSync(captured[1], false)
	if err != nil {
		t.Fatalf("AppendStagedSync: %v", err)
	}
	if err := fw.WaitDurable(sa); err != nil {
		t.Fatalf("WaitDurable: %v", err)
	}
	if _, err := foll.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL: %v", err)
	}
	if _, err := fcoord.Reclaim(0); err != nil {
		t.Fatalf("coord.Reclaim: %v", err)
	}
	if ckpt := fw.Checkpoint(1); ckpt > captured[1].LSN {
		t.Fatalf("wal.ckpt=%d advanced past unapplied record LSN %d", ckpt, captured[1].LSN)
	}
	_ = foll.Close()
	_ = fcoord.Close()

	fw2, err := wal.Open(follWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("reopen follower wal: %v", err)
	}
	fcoord2 := wal.NewNodeWALCoordinator(fw2, clk)
	defer func() { _ = fcoord2.Close() }()
	foll2, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithColdStore(follColdFS, cold.WithSyncIO(true)),
		engine.WithSharedWAL(fcoord2),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("reopen follower: %v", err)
	}
	defer func() { _ = foll2.Close() }()
	steps, err := extLoadItems(ctx, foll2, id)
	if err != nil {
		t.Fatalf("LoadSteps after restart: %v", err)
	}
	if string(steps["s1"]) != `{"v":1}` {
		t.Fatalf("step s1 lost after restart: got %v", steps)
	}

	// Part B: ReclaimWAL during snapshot install is a no-op and must never
	// spill stale claims into the wiped auxSpill directory.
	auxFS := sim.NewSimFS(sim.NewRand(9424))
	instW, err := wal.Open(sim.NewSimFS(sim.NewRand(9425)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("open install wal: %v", err)
	}
	instCoord := wal.NewNodeWALCoordinator(instW, clk)
	defer func() { _ = instCoord.Close() }()
	instEng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithSharedWAL(instCoord),
		engine.WithColdStore(sim.NewSimFS(sim.NewRand(9426)), cold.WithSyncIO(true)),
		engine.WithAuxSpillStore(auxFS),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new install engine: %v", err)
	}
	defer func() { _ = instEng.Close() }()
	md := repClaimSpec{ID: makeRepRunID(9425)}
	if _, err := extCreate(ctx, instEng, makeRepCreateState(md.ID, "")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if c, err := extClaim(ctx, instEng, md); err != nil || !c.Claimed() {
		t.Fatalf("ClaimFinalization: claimed=%v err=%v", c.Claimed(), err)
	}
	if err := instEng.FlushRun(md.ID.RunID); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}
	if err := instEng.WipeColdAndAuxForInstall(); err != nil {
		t.Fatalf("WipeColdAndAuxForInstall: %v", err)
	}
	beforeFiles, _ := auxFS.List()
	if n, err := instEng.ReclaimWAL(0); err != nil || n != 0 {
		t.Fatalf("ReclaimWAL during install = (%d, %v), want (0, nil)", n, err)
	}
	afterFiles, _ := auxFS.List()
	if !reflect.DeepEqual(beforeFiles, afterFiles) {
		t.Fatalf("ReclaimWAL during install modified aux files: before=%v after=%v", beforeFiles, afterFiles)
	}
	if err := instEng.ResetFromColdSnapshot(0, 0, 0); err != nil {
		t.Fatalf("ResetFromColdSnapshot: %v", err)
	}
	cAfter, err := extClaim(ctx, instEng, md)
	if err != nil || !cAfter.Claimed() {
		t.Fatalf("stale claim survived snapshot install: claimed=%v err=%v", cAfter.Claimed(), err)
	}

	// Part C: Primary with commitTrackingEnabled and no auxSpill must NOT
	// append un-replicated RecCheckpoint records during ReclaimWAL.
	var noAuxEng *engine.Engine
	noAuxHook := repHookFunc(func(_ context.Context, rec wal.Record) error {
		noAuxEng.SetCommittedLSN(rec.LSN)
		return nil
	})
	noAuxWALFS := sim.NewSimFS(sim.NewRand(9427))
	noAuxEng, err = engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(128),
		engine.WithAuxMaxEntries(256),
		engine.WithWALStore(noAuxWALFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(2048)),
		engine.WithReplicationHook(noAuxHook),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new wal-only engine: %v", err)
	}
	defer func() { _ = noAuxEng.Close() }()
	claimMD := repClaimSpec{ID: makeRepRunID(9428)}
	if c, err := extClaim(ctx, noAuxEng, claimMD); err != nil || !c.Claimed() {
		t.Fatalf("ClaimFinalization: claimed=%v err=%v", c.Claimed(), err)
	}
	// Write enough records to rotate a WAL segment, then call ReclaimWAL.
	for i := 0; i < 16; i++ {
		rid := makeRepRunID(uint64(9430 + i))
		if _, err := extCreate(ctx, noAuxEng, makeRepCreateState(rid, fmt.Sprintf("k-%d", i))); err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
		if err := extDelete(ctx, noAuxEng, rid); err != nil {
			t.Fatalf("Delete %d: %v", i, err)
		}
	}
	_, durBefore, _, hashBefore := noAuxEng.WALState()
	if _, err := noAuxEng.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL without auxSpill: %v", err)
	}
	_, durAfter, _, hashAfter := noAuxEng.WALState()
	if durAfter != durBefore || hashAfter != hashBefore {
		t.Fatalf("ReclaimWAL wrote un-replicated RecCheckpoint: before=(%d,%x) after=(%d,%x)", durBefore, hashBefore, durAfter, hashAfter)
	}
}

func TestCatchupColdFlushedLSNDedupPersistsAcrossRestart(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	primWAL, err := wal.Open(sim.NewSimFS(sim.NewRand(9440)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("open prim wal: %v", err)
	}
	primCoord := wal.NewNodeWALCoordinator(primWAL, clk)
	defer func() { _ = primCoord.Close() }()
	prim, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithSharedWAL(primCoord),
		engine.WithColdStore(sim.NewSimFS(sim.NewRand(9441)), cold.WithSyncIO(true)),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new primary: %v", err)
	}
	defer func() { _ = prim.Close() }()

	id1 := makeRepRunID(9440)
	if _, err := extCreate(ctx, prim, makeRepCreateState(id1, "dedup-k1")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	_, snapLSN, _, snapHash := prim.WALState()
	if err := prim.IncrementMetaSize(ctx, id1.RunID, 50); err != nil {
		t.Fatalf("IncrementMetadataSize: %v", err)
	}
	if err := prim.FlushRun(id1.RunID); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}
	snap, err := prim.PinCatchupSnapshotUpTo(snapLSN)
	if err != nil {
		t.Fatalf("PinCatchupSnapshotUpTo: %v", err)
	}
	defer snap.Unpin()

	follWALFS := sim.NewSimFS(sim.NewRand(9442))
	follColdFS := sim.NewSimFS(sim.NewRand(9443))
	openFoll := func() *engine.Engine {
		f, err := engine.New(
			engine.WithClock(clk),
			engine.WithShardID(1),
			engine.WithArenaBytes(4<<20),
			engine.WithMaxRuns(256),
			engine.WithAuxMaxEntries(512),
			engine.WithWALStore(follWALFS, wal.WithPerShardLSN(true)),
			engine.WithColdStore(follColdFS, cold.WithSyncIO(true)),

			engine.WithKeyTTL(24*time.Hour),
			engine.WithClaimTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("open follower: %v", err)
		}
		return f
	}

	foll := openFoll()
	if err := foll.WipeColdAndAuxForInstall(); err != nil {
		t.Fatalf("WipeColdAndAuxForInstall: %v", err)
	}
	buf := make([]byte, 64<<10)
	for _, b := range snap.ColdBlocks {
		var off int64
		for off < b.Size {
			want := min(int64(len(buf)), b.Size-off)
			n, rErr := prim.ReadColdBlockChunk(b.Filename, off, buf[:want])
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				t.Fatalf("ReadColdBlockChunk: %v", rErr)
			}
			if n == 0 {
				break
			}
			if err := foll.WriteColdBlockChunk(b.Filename, off, buf[:n]); err != nil {
				t.Fatalf("WriteColdBlockChunk: %v", err)
			}
			off += int64(n)
		}
		if err := foll.FinalizeColdBlock(b.Filename); err != nil {
			t.Fatalf("FinalizeColdBlock: %v", err)
		}
	}
	if err := foll.ResetFromColdSnapshot(0, snapLSN, snapHash); err != nil {
		t.Fatalf("ResetFromColdSnapshot: %v", err)
	}
	// Restart follower BEFORE replaying post-snapshot WAL records.
	_ = foll.Close()
	foll = openFoll()
	defer func() { _ = foll.Close() }()

	var postRecs []wal.Record
	if err := primWAL.ReplayShard(1, snapLSN+1, func(r wal.Record) error {
		cp := r
		cp.Payload = append([]byte(nil), r.Payload...)
		postRecs = append(postRecs, cp)
		return nil
	}); err != nil {
		t.Fatalf("ReplayShard: %v", err)
	}
	if err := foll.ApplyReplicated(postRecs); err != nil {
		t.Fatalf("ApplyReplicated: %v", err)
	}

	primMD, err := extLoadMeta(ctx, prim, id1)
	if err != nil {
		t.Fatalf("prim LoadMetadata: %v", err)
	}
	follMD, err := extLoadMeta(ctx, foll, id1)
	if err != nil {
		t.Fatalf("foll LoadMetadata: %v", err)
	}
	if follMD.MetaSize != primMD.MetaSize {
		t.Fatalf("MetadataSize double-applied after restart: foll=%d prim=%d", follMD.MetaSize, primMD.MetaSize)
	}
}

func TestCrashMidSnapshotInstallResetsToLSNZeroAndFlagsNeedsCatchup(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9450))
	coldFS := sim.NewSimFS(sim.NewRand(9451))

	openEng := func() *engine.Engine {
		e, err := engine.New(
			engine.WithClock(clk),
			engine.WithShardID(1),
			engine.WithArenaBytes(8<<20),
			engine.WithMaxRuns(256),
			engine.WithAuxMaxEntries(512),
			engine.WithWALStore(walFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(4096)),
			engine.WithColdStore(coldFS, cold.WithSyncIO(true)),

			engine.WithKeyTTL(24*time.Hour),
			engine.WithClaimTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("open engine: %v", err)
		}
		return e
	}

	foll := openEng()
	ids := make([]repID, 20)
	for i := range ids {
		ids[i] = makeRepRunID(uint64(9450 + i))
		if _, err := extCreate(ctx, foll, makeRepCreateState(ids[i], fmt.Sprintf("cm-k%d", i))); err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
		if _, err := extAppendItem(ctx, foll, ids[i], "s", []byte(`"x"`), 0); err != nil {
			t.Fatalf("SaveStep %d: %v", i, err)
		}
	}
	for _, id := range ids {
		if err := foll.FlushRun(id.RunID); err != nil {
			t.Fatalf("FlushRun: %v", err)
		}
	}
	if _, err := foll.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL: %v", err)
	}
	_, durBefore, _, _ := foll.WALState()
	if durBefore == 0 {
		t.Fatalf("expected non-zero durable LSN before wipe")
	}

	// Start snapshot install, write a partial block, then crash before ResetFromColdSnapshot.
	if err := foll.WipeColdAndAuxForInstall(); err != nil {
		t.Fatalf("WipeColdAndAuxForInstall: %v", err)
	}
	if !foll.NeedsCatchup() {
		t.Fatalf("expected NeedsCatchup() == true immediately after WipeColdAndAuxForInstall")
	}
	_ = foll.WriteColdBlockChunk("blk-000001.dat", 0, make([]byte, 4096))
	foll.AbandonAfterCrash()
	walFS.Crash(sim.PowerLossDropAll)
	coldFS.Crash(sim.PowerLossDropAll)

	// Reopen: install.inprogress marker must trigger clean wipe and WAL reset to LSN 0.
	re := openEng()
	defer func() { _ = re.Close() }()
	_, durAfter, _, _ := re.WALState()
	if durAfter != 0 {
		t.Fatalf("durable LSN after crash mid-install = %d, want 0", durAfter)
	}
	if !re.NeedsCatchup() {
		t.Fatalf("expected NeedsCatchup() == true after recovering from crash mid-install")
	}
	re.ClearNeedsCatchup()
	if re.NeedsCatchup() {
		t.Fatalf("expected ClearNeedsCatchup() to clear flag")
	}

	// Completing a full install clears NeedsCatchup and removes install.inprogress.
	if err := re.WipeColdAndAuxForInstall(); err != nil {
		t.Fatalf("second WipeColdAndAuxForInstall: %v", err)
	}
	if err := re.ResetFromColdSnapshot(1, 0, 0); err != nil {
		t.Fatalf("ResetFromColdSnapshot: %v", err)
	}
	if re.NeedsCatchup() {
		t.Fatalf("expected NeedsCatchup() == false after ResetFromColdSnapshot")
	}
}

func TestUncommittedIdempotentResponseWaitsForCommit(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	var (
		eng       *engine.Engine
		blockNext atomic.Bool
	)
	entered := make(chan uint64, 4)
	unblock := make(chan struct{})
	hook := repHookFunc(func(callCtx context.Context, rec wal.Record) error {
		if blockNext.Load() {
			entered <- rec.LSN
			select {
			case <-unblock:
				eng.SetCommittedLSN(rec.LSN)
				return nil
			case <-callCtx.Done():
				return callCtx.Err()
			}
		}
		eng.SetCommittedLSN(rec.LSN)
		return nil
	})

	var err error
	eng, err = engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(128),
		engine.WithAuxMaxEntries(256),
		engine.WithWALStore(sim.NewSimFS(sim.NewRand(9460)), wal.WithPerShardLSN(true)),
		engine.WithReplicationHook(hook),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	id := makeRepRunID(9460)
	if _, err := extCreate(ctx, eng, makeRepCreateState(id, "uncomm-idem-k1")); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Stage SaveStep s1 into DRAM without committing, then cancel the first caller.
	blockNext.Store(true)
	ctxA, cancelA := context.WithCancel(ctx)
	firstErrCh := make(chan error, 1)
	go func() {
		_, err := extAppendItem(ctxA, eng, id, "s1", []byte(`"step-data"`), 0)
		firstErrCh <- err
	}()
	s1LSN := <-entered
	cancelA()
	if err := <-firstErrCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("first SaveStep err = %v, want context.Canceled", err)
	}

	// Retry SaveStep, ConsumePause, and SaveInboxMessage against uncommitted DRAM.
	// None of them may ack as idempotent until s1LSN commits!
	retryStepCh := make(chan error, 1)
	go func() {
		_, err := extAppendItem(ctx, eng, id, "s1", []byte(`"step-data"`), 0)
		retryStepCh <- err
	}()

	retryPauseCh := make(chan error, 1)
	go func() {
		_, err := extAppendItem(ctx, eng, id, "s1", []byte(`"step-data"`), 0)
		retryPauseCh <- err
	}()

	retryInboxCh := make(chan error, 1)
	go func() {
		_, err := eng.SaveMailboxItem(ctx, id.RunID, statestore.MailboxAppendReq{
			Mailbox: "in1",
			ItemID:  "s1",
			Value:   []byte(`"step-data"`),
		})
		retryInboxCh <- err
	}()

	select {
	case err := <-retryStepCh:
		t.Fatalf("retry SaveStep returned early while uncommitted: %v", err)
	case err := <-retryPauseCh:
		t.Fatalf("retry ConsumePause returned early while uncommitted: %v", err)
	case err := <-retryInboxCh:
		t.Fatalf("retry SaveInboxMessage returned early while uncommitted: %v", err)
	case <-time.After(30 * time.Millisecond):
	}

	// Fence the primary before s1LSN commits: all three retries must return
	// plain ErrFenced (not ErrIdempotentResponse and not ErrMutationOutcomeUnknown).
	if _, _, _, err := eng.Fence(); err != nil {
		t.Fatalf("Fence: %v", err)
	}
	for name, ch := range map[string]chan error{
		"SaveStep":         retryStepCh,
		"ConsumePause":     retryPauseCh,
		"SaveInboxMessage": retryInboxCh,
	} {
		select {
		case err := <-ch:
			if !errors.Is(err, engine.ErrFenced) {
				t.Fatalf("retry %s after Fence = %v, want ErrFenced", name, err)
			}
			if errors.Is(err, engine.ErrMutationOutcomeUnknown) {
				t.Fatalf("retry %s after Fence = %v must NOT wrap ErrMutationOutcomeUnknown", name, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("retry %s did not unblock on Fence", name)
		}
	}

	// Now unfence and commit s1LSN: idempotent retry must succeed cleanly.
	eng.Unfence(2)
	eng.SetCommittedLSN(s1LSN)
	if _, err := extAppendItem(ctx, eng, id, "s1", []byte(`"step-data"`), 0); !errors.Is(err, statestore.ErrIdempotentItem) {
		t.Fatalf("SaveStep after commit = %v, want ErrIdempotentResponse", err)
	}
	if _, err := eng.SaveMailboxItem(ctx, id.RunID, statestore.MailboxAppendReq{
		Mailbox: "in1",
		ItemID:  "s1",
		Value:   []byte(`"step-data"`),
	}); err != nil {
		t.Fatalf("SaveMailboxItem after commit = %v, want nil", err)
	}
	close(unblock)
}

type blockingWALFS struct {
	sys.FileStore
	arm   atomic.Bool
	hit   chan struct{}
	allow chan struct{}
}

func (b *blockingWALFS) Open(name string) (sys.File, error) {
	f, err := b.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &blockingWALFile{File: f, parent: b}, nil
}

type blockingWALFile struct {
	sys.File
	parent *blockingWALFS
}

func (f *blockingWALFile) Fdatasync() error {
	if f.parent.arm.CompareAndSwap(true, false) {
		close(f.parent.hit)
		<-f.parent.allow
	}
	return f.File.Fdatasync()
}

func TestPerRunApplyReplicatedFlushExclusionAllowsUnrelatedRunsToFlush(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	var (
		capMu    sync.Mutex
		captured []wal.Record
	)
	prim, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(128),
		engine.WithAuxMaxEntries(256),
		engine.WithWALStore(sim.NewSimFS(sim.NewRand(9470)), wal.WithPerShardLSN(true)),
		engine.WithMutationObserver(func(rec wal.Record, waitWAL func() error) error {
			if err := waitWAL(); err != nil {
				return err
			}
			cp := rec
			cp.Payload = append([]byte(nil), rec.Payload...)
			capMu.Lock()
			captured = append(captured, cp)
			capMu.Unlock()
			return nil
		}),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new primary: %v", err)
	}
	defer func() { _ = prim.Close() }()

	idA := makeRepRunID(9471)
	idB := makeRepRunID(9472)
	if _, err := extCreate(ctx, prim, makeRepCreateState(idA, "per-run-a")); err != nil {
		t.Fatalf("Create A: %v", err)
	}
	if _, err := extCreate(ctx, prim, makeRepCreateState(idB, "per-run-b")); err != nil {
		t.Fatalf("Create B: %v", err)
	}
	if _, err := extAppendItem(ctx, prim, idA, "s1", []byte(`"a1"`), 0); err != nil {
		t.Fatalf("SaveStep A: %v", err)
	}

	bWALFS := &blockingWALFS{
		FileStore: sim.NewSimFS(sim.NewRand(9473)),
		hit:       make(chan struct{}),
		allow:     make(chan struct{}),
	}
	foll, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(128),
		engine.WithAuxMaxEntries(256),
		engine.WithWALStore(bWALFS, wal.WithPerShardLSN(true)),
		engine.WithColdStore(sim.NewSimFS(sim.NewRand(9474)), cold.WithSyncIO(true)),
		engine.WithFlushAge(time.Second),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new follower: %v", err)
	}
	defer func() { _ = foll.Close() }()

	// Apply Create(A) and Create(B).
	if err := foll.ApplyReplicated(captured[:2]); err != nil {
		t.Fatalf("ApplyReplicated creates: %v", err)
	}
	clk.Advance(5 * time.Second)

	// Start ApplyReplicated for SaveStep(A), blocking it inside Step 1 Fdatasync.
	bWALFS.arm.Store(true)
	applyDone := make(chan error, 1)
	go func() {
		applyDone <- foll.ApplyReplicated(captured[2:3])
	}()
	<-bWALFS.hit

	// While run A is in an active ApplyReplicated batch, FlushAgedRuns must
	// still flush unrelated run B to cold while skipping run A!
	flushed, err := foll.FlushAgedRuns()
	if err != nil {
		close(bWALFS.allow)
		t.Fatalf("FlushAgedRuns during ApplyReplicated: %v", err)
	}
	if flushed != 1 {
		close(bWALFS.allow)
		t.Fatalf("FlushAgedRuns flushed %d runs, want 1 (run B flushed, run A skipped)", flushed)
	}

	// Unblock ApplyReplicated for run A and verify both runs have full state.
	close(bWALFS.allow)
	if err := <-applyDone; err != nil {
		t.Fatalf("ApplyReplicated SaveStep A: %v", err)
	}
	stepsA, err := extLoadItems(ctx, foll, idA)
	if err != nil || string(stepsA["s1"]) != `"a1"` {
		t.Fatalf("LoadSteps A = (%v, %v), want s1=\"a1\"", stepsA, err)
	}
	if ok, err := extExists(ctx, foll, idB); err != nil || !ok {
		t.Fatalf("Exists B = (%v, %v), want true", ok, err)
	}
}

func TestResetFromColdSnapshotPreservesDeletedRecentTombstonesAndDropsLive(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	prim, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(128),
		engine.WithAuxMaxEntries(256),
		engine.WithWALStore(sim.NewSimFS(sim.NewRand(9480)), wal.WithPerShardLSN(true)),
		engine.WithColdStore(sim.NewSimFS(sim.NewRand(9481)), cold.WithSyncIO(true)),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new primary: %v", err)
	}
	defer func() { _ = prim.Close() }()

	// Primary has idLive still alive; idDeleted is absent from primary snapshot.
	idDeleted := makeRepRunID(9481)
	idLive := makeRepRunID(9482)
	if _, err := extCreate(ctx, prim, makeRepCreateState(idLive, "live-key")); err != nil {
		t.Fatalf("Create idLive: %v", err)
	}
	term, snapLSN, _, snapHash := prim.WALState()
	if err := prim.FlushDirtyForSnapshot(ctx, snapLSN, 0); err != nil {
		t.Fatalf("FlushDirtyForSnapshot: %v", err)
	}
	snap, err := prim.PinCatchupSnapshotUpTo(snapLSN)
	if err != nil {
		t.Fatalf("PinCatchupSnapshotUpTo: %v", err)
	}
	defer snap.Unpin()

	foll, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(128),
		engine.WithAuxMaxEntries(256),
		engine.WithWALStore(sim.NewSimFS(sim.NewRand(9482)), wal.WithPerShardLSN(true)),
		engine.WithColdStore(sim.NewSimFS(sim.NewRand(9483)), cold.WithSyncIO(true)),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new follower: %v", err)
	}
	defer func() { _ = foll.Close() }()

	since := clk.Now().Add(-time.Minute)
	// Follower locally deleted both idDeleted and idLive before catchup.
	if _, err := extCreate(ctx, foll, makeRepCreateState(idDeleted, "del-key")); err != nil {
		t.Fatalf("foll Create idDeleted: %v", err)
	}
	if err := extDelete(ctx, foll, idDeleted); err != nil {
		t.Fatalf("foll Delete idDeleted: %v", err)
	}
	if _, err := extCreate(ctx, foll, makeRepCreateState(idLive, "live-key")); err != nil {
		t.Fatalf("foll Create idLive: %v", err)
	}
	if err := extDelete(ctx, foll, idLive); err != nil {
		t.Fatalf("foll Delete idLive: %v", err)
	}

	if err := foll.WipeColdAndAuxForInstall(); err != nil {
		t.Fatalf("WipeColdAndAuxForInstall: %v", err)
	}
	buf := make([]byte, 64<<10)
	for _, b := range snap.ColdBlocks {
		var off int64
		for off < b.Size {
			want := min(int64(len(buf)), b.Size-off)
			n, rErr := prim.ReadColdBlockChunk(b.Filename, off, buf[:want])
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				t.Fatalf("ReadColdBlockChunk: %v", rErr)
			}
			if n == 0 {
				break
			}
			if err := foll.WriteColdBlockChunk(b.Filename, off, buf[:n]); err != nil {
				t.Fatalf("WriteColdBlockChunk: %v", err)
			}
			off += int64(n)
		}
		if err := foll.FinalizeColdBlock(b.Filename); err != nil {
			t.Fatalf("FinalizeColdBlock: %v", err)
		}
	}
	if err := foll.ResetFromColdSnapshot(term, snapLSN, snapHash); err != nil {
		t.Fatalf("ResetFromColdSnapshot: %v", err)
	}

	recent := foll.ScanRecentDeletedTombstones(since)
	if len(recent) != 1 || recent[0].RunID != idDeleted.RunID || recent[0].GlobalKey.Key != "del-key" {
		t.Fatalf("ScanRecentDeletedTombstones = %+v, want only idDeleted (%s)", recent, idDeleted.RunID)
	}
}

func TestSetCommittedLSNMonotonicConcurrent(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(1<<20),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	eng.SetCommittedLSN(100)
	if got := eng.CommittedLSN(); got != 100 {
		t.Fatalf("CommittedLSN = %d, want 100", got)
	}
	// Out-of-order lower value must never regress CommittedLSN.
	eng.SetCommittedLSN(42)
	if got := eng.CommittedLSN(); got != 100 {
		t.Fatalf("CommittedLSN regressed to %d after SetCommittedLSN(42)", got)
	}

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 200 {
				v := uint64(50 + ((id*37 + i*13) % 300))
				eng.SetCommittedLSN(v)
				if cur := eng.CommittedLSN(); cur < 100 {
					t.Errorf("CommittedLSN regressed below baseline: %d", cur)
				}
			}
		}(g)
	}
	wg.Wait()
	if got := eng.CommittedLSN(); got < 349 {
		t.Fatalf("CommittedLSN = %d, want >= 349", got)
	}
}

type walSyncObserveFS struct {
	*sim.SimFS

	mu            sync.Mutex
	segFdatasyncs atomic.Int64
	failSegSync   error
}

func (f *walSyncObserveFS) Open(name string) (sys.File, error) {
	inner, err := f.SimFS.Open(name)
	if err != nil {
		return nil, err
	}
	return &walSyncObserveFile{File: inner, fs: f, name: name}, nil
}

func (f *walSyncObserveFS) Lock(name string) (io.Closer, error) {
	return f.SimFS.Lock(name)
}

type walSyncObserveFile struct {
	sys.File
	fs   *walSyncObserveFS
	name string
}

func (wf *walSyncObserveFile) Fdatasync() error {
	isSeg := strings.HasPrefix(wf.name, "wal-") && strings.HasSuffix(wf.name, ".seg")
	if isSeg {
		wf.fs.mu.Lock()
		failErr := wf.fs.failSegSync
		wf.fs.mu.Unlock()
		if failErr != nil {
			return failErr
		}
	}
	if err := wf.File.Fdatasync(); err != nil {
		return err
	}
	if isSeg {
		wf.fs.segFdatasyncs.Add(1)
	}
	return nil
}

type localSyncHookStub struct {
	onMutation              func(ctx context.Context, rec wal.Record) error
	onMutationWithLocalSync func(ctx context.Context, rec wal.Record, waitLocal func() error) error
}

func (h *localSyncHookStub) OnMutation(ctx context.Context, rec wal.Record) error {
	if h.onMutation != nil {
		return h.onMutation(ctx, rec)
	}
	return nil
}

func (h *localSyncHookStub) OnMutationWithLocalSync(ctx context.Context, rec wal.Record, waitLocal func() error) error {
	return h.onMutationWithLocalSync(ctx, rec, waitLocal)
}

func TestApplyReplicated_AlwaysFsyncsRegardlessOfWALDelay(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))

	primFS := sim.NewSimFS(sim.NewRand(9501))
	primWAL, err := wal.Open(primFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("open primary WAL: %v", err)
	}
	primCoord := wal.NewNodeWALCoordinator(primWAL, clk)
	defer func() { _ = primCoord.Close() }()

	prim, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(128),
		engine.WithAuxMaxEntries(256),
		engine.WithSharedWAL(primCoord),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new primary: %v", err)
	}
	defer func() { _ = prim.Close() }()

	id := makeRepRunID(9501)
	if _, err := extCreate(ctx, prim, makeRepCreateState(id, "foll-sync-k1")); err != nil {
		t.Fatalf("primary Create: %v", err)
	}
	if _, err := extAppendItem(ctx, prim, id, "s1", []byte(`"ok"`), 0); err != nil {
		t.Fatalf("primary SaveStep: %v", err)
	}

	var recs []wal.Record
	if err := primWAL.ReplayShard(1, 1, func(r wal.Record) error {
		recs = append(recs, r)
		return nil
	}); err != nil {
		t.Fatalf("ReplayShard: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("replayed primary records = %d, want 2", len(recs))
	}

	// Open follower with a large WALDelay (30s) and NOT in auto-sync mode.
	follFS := sim.NewSimFS(sim.NewRand(9502))
	follWAL, err := wal.Open(follFS,
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithWALDelay(30*time.Second),
	)
	if err != nil {
		t.Fatalf("open follower WAL: %v", err)
	}
	follCoord := wal.NewNodeWALCoordinator(follWAL, clk)
	foll, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(128),
		engine.WithAuxMaxEntries(256),
		engine.WithSharedWAL(follCoord),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new follower: %v", err)
	}

	beforeSyncs := follFS.Stats().FdatasyncCount
	if err := foll.ApplyReplicated(recs); err != nil {
		t.Fatalf("ApplyReplicated: %v", err)
	}
	afterSyncs := follFS.Stats().FdatasyncCount
	if afterSyncs <= beforeSyncs {
		t.Fatalf("ApplyReplicated under 30s WALDelay did not Fdatasync: before=%d after=%d", beforeSyncs, afterSyncs)
	}
	if got := follWAL.ShardDurableLSN(1); got != recs[len(recs)-1].LSN {
		t.Fatalf("follower WAL ShardDurableLSN(1) = %d, want %d immediately after ApplyReplicated", got, recs[len(recs)-1].LSN)
	}

	// Abrupt power loss without advancing the clock or closing must retain the
	// replicated records on disk.
	follFS.Crash(sim.PowerLossDropAll)

	recovered, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(128),
		engine.WithAuxMaxEntries(256),
		engine.WithWALStore(follFS, wal.WithPerShardLSN(true)),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("recover follower after crash: %v", err)
	}
	defer func() { _ = recovered.Close() }()

	steps, err := extLoadItems(ctx, recovered, id)
	if err != nil {
		t.Fatalf("LoadSteps after crash: %v", err)
	}
	if string(steps["s1"]) != `"ok"` {
		t.Fatalf("recovered step s1 = %q, want %q", string(steps["s1"]), `"ok"`)
	}
}

func TestFinishWAL_LocalSyncReplicationHookAndPlainHookOrdering(t *testing.T) {
	t.Run("LocalSyncReplicationHook_OverlapsAndWrapsErrors", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
		fs := &walSyncObserveFS{SimFS: sim.NewSimFS(sim.NewRand(9510))}

		var (
			eng               *engine.Engine
			plainCalled       atomic.Int32
			localSyncCalled   atomic.Int32
			preWaitSyncCount  atomic.Int64
			postWaitSyncCount atomic.Int64
			injectHookErr     atomic.Pointer[error]
		)

		hook := &localSyncHookStub{
			onMutation: func(_ context.Context, _ wal.Record) error {
				plainCalled.Add(1)
				return nil
			},
			onMutationWithLocalSync: func(_ context.Context, rec wal.Record, waitLocal func() error) error {
				localSyncCalled.Add(1)
				preWaitSyncCount.Store(fs.segFdatasyncs.Load())
				if ep := injectHookErr.Load(); ep != nil {
					return *ep
				}
				if err := waitLocal(); err != nil {
					return err
				}
				postWaitSyncCount.Store(fs.segFdatasyncs.Load())
				eng.SetCommittedLSN(rec.LSN)
				return nil
			},
		}

		var err error
		eng, err = engine.New(
			engine.WithClock(clk),
			engine.WithShardID(1),
			engine.WithArenaBytes(4<<20),
			engine.WithMaxRuns(128),
			engine.WithAuxMaxEntries(256),
			engine.WithWALStore(fs, wal.WithPerShardLSN(true)),
			engine.WithReplicationHook(hook),

			engine.WithKeyTTL(24*time.Hour),
			engine.WithClaimTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("new engine: %v", err)
		}
		defer func() { _ = eng.Close() }()

		id := makeRepRunID(9510)
		before := fs.segFdatasyncs.Load()
		if _, err := extCreate(ctx, eng, makeRepCreateState(id, "lsh-k1")); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if plainCalled.Load() != 0 {
			t.Fatalf("plain OnMutation was called %d times, want 0 when LocalSyncReplicationHook is implemented", plainCalled.Load())
		}
		if localSyncCalled.Load() != 1 {
			t.Fatalf("OnMutationWithLocalSync called %d times, want 1", localSyncCalled.Load())
		}
		if preWaitSyncCount.Load() != before {
			t.Fatalf("local Fdatasync ran before OnMutationWithLocalSync entered: before=%d preWait=%d", before, preWaitSyncCount.Load())
		}
		if postWaitSyncCount.Load() <= preWaitSyncCount.Load() {
			t.Fatalf("waitLocal did not execute local Fdatasync: preWait=%d postWait=%d", preWaitSyncCount.Load(), postWaitSyncCount.Load())
		}

		// Hook errors must wrap ErrMutationOutcomeUnknown.
		repErr := errors.New("quorum lost")
		injectHookErr.Store(&repErr)
		if _, err := extAppendItem(ctx, eng, id, "s-err", []byte(`"v"`), 0); !errors.Is(err, engine.ErrMutationOutcomeUnknown) || !errors.Is(err, repErr) {
			t.Fatalf("SaveStep hook error = %v, want ErrMutationOutcomeUnknown + quorum lost", err)
		}
		injectHookErr.Store(nil)

		// Local WaitDurable error inside waitLocal must also wrap ErrMutationOutcomeUnknown + ErrWALHalted.
		fs.mu.Lock()
		fs.failSegSync = errors.New("nvme write error")
		fs.mu.Unlock()
		if _, err := extAppendItem(ctx, eng, id, "s-disk-err", []byte(`"v2"`), 0); !errors.Is(err, engine.ErrMutationOutcomeUnknown) || !errors.Is(err, wal.ErrWALHalted) {
			t.Fatalf("SaveStep local sync error = %v, want ErrMutationOutcomeUnknown + ErrWALHalted", err)
		}
	})

	t.Run("PlainReplicationHook_WaitsDurableBeforeOnMutation", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
		fs := &walSyncObserveFS{SimFS: sim.NewSimFS(sim.NewRand(9511))}

		var (
			eng           *engine.Engine
			beforeOpSyncs atomic.Int64
			entrySyncs    atomic.Int64
			hookCalled    atomic.Bool
		)

		hook := repHookFunc(func(_ context.Context, rec wal.Record) error {
			hookCalled.Store(true)
			entrySyncs.Store(fs.segFdatasyncs.Load())
			eng.SetCommittedLSN(rec.LSN)
			return nil
		})

		var err error
		eng, err = engine.New(
			engine.WithClock(clk),
			engine.WithShardID(1),
			engine.WithArenaBytes(4<<20),
			engine.WithMaxRuns(128),
			engine.WithAuxMaxEntries(256),
			engine.WithWALStore(fs, wal.WithPerShardLSN(true)),
			engine.WithReplicationHook(hook),

			engine.WithKeyTTL(24*time.Hour),
			engine.WithClaimTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("new engine: %v", err)
		}
		defer func() { _ = eng.Close() }()

		id := makeRepRunID(9511)
		beforeOpSyncs.Store(fs.segFdatasyncs.Load())
		if _, err := extCreate(ctx, eng, makeRepCreateState(id, "plain-k1")); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if !hookCalled.Load() {
			t.Fatalf("expected plain OnMutation to be called")
		}
		if entrySyncs.Load() <= beforeOpSyncs.Load() {
			t.Fatalf("plain OnMutation entered before WaitDurable Fdatasync completed: before=%d entry=%d", beforeOpSyncs.Load(), entrySyncs.Load())
		}

		// If local WaitDurable fails, plain OnMutation must NOT be invoked so
		// committedLSN can never advance for an undurable primary write.
		hookCalled.Store(false)
		fs.mu.Lock()
		fs.failSegSync = errors.New("nvme failure")
		fs.mu.Unlock()

		_, err = extAppendItem(ctx, eng, id, "s-fail", []byte(`"v"`), 0)
		if !errors.Is(err, engine.ErrMutationOutcomeUnknown) || !errors.Is(err, wal.ErrWALHalted) {
			t.Fatalf("SaveStep with failed WaitDurable = %v, want ErrMutationOutcomeUnknown + ErrWALHalted", err)
		}
		if hookCalled.Load() {
			t.Fatalf("plain OnMutation was called despite local WaitDurable failure")
		}
	})
}

func TestEngineDeferredFollowerApplyAndWALOnlyTruncation(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_760_000_000, 0))

	// Primary 1 (Term 1) writes LSN 1 (run1), LSN 2 (run2), LSN 3 (run3).
	var term1Recs []wal.Record
	p1, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(sim.NewSimFS(sim.NewRand(9601)), wal.WithPerShardLSN(true)),
		engine.WithMutationObserver(func(rec wal.Record, waitWAL func() error) error {
			if err := waitWAL(); err != nil {
				return err
			}
			term1Recs = append(term1Recs, rec)
			return nil
		}),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new p1: %v", err)
	}
	defer func() { _ = p1.Close() }()
	p1.SetTerm(1)

	run1 := makeRepRunID(9601)
	run2 := makeRepRunID(9602)
	run3 := makeRepRunID(9603)
	for i, tc := range []struct {
		id  repID
		key string
	}{
		{run1, "idem-r1"},
		{run2, "idem-r2"},
		{run3, "idem-r3"},
	} {
		if _, err := extCreate(ctx, p1, makeRepCreateState(tc.id, tc.key)); err != nil {
			t.Fatalf("p1 Create %d: %v", i, err)
		}
		p1.SetCommittedLSN(uint64(i + 1))
	}
	if len(term1Recs) != 3 {
		t.Fatalf("term1Recs = %d, want 3", len(term1Recs))
	}

	// Follower with cold store + auxSpill + WAL.
	folWALFS := sim.NewSimFS(sim.NewRand(9602))
	folColdFS := sim.NewSimFS(sim.NewRand(9603))
	fol, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(folWALFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(4096)),
		engine.WithColdStore(folColdFS, cold.WithSyncIO(true)),
		engine.WithAuxSpillAge(time.Second),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new fol: %v", err)
	}
	defer func() { _ = fol.Close() }()

	// Replicate LSN 1..3 with leaderCommittedLSN=1: LSN 2..3 must be durable in
	// WAL yet completely invisible in memory, cold blocks, and auxSpill.
	if err := fol.ApplyReplicatedWithCommit(term1Recs, 1); err != nil {
		t.Fatalf("ApplyReplicatedWithCommit(1..3, commit=1): %v", err)
	}
	if got := fol.DurableLSN(); got != 3 {
		t.Fatalf("fol.DurableLSN() = %d, want 3", got)
	}
	if got := fol.AppliedLSN(); got != 1 {
		t.Fatalf("fol.AppliedLSN() = %d, want 1", got)
	}
	if got := fol.CommittedLSN(); got != 1 {
		t.Fatalf("fol.CommittedLSN() = %d, want 1", got)
	}
	if ex, err := extExists(ctx, fol, run1); err != nil || !ex {
		t.Fatalf("Exists(run1) = (%v, %v), want (true, nil)", ex, err)
	}
	if ex, err := extExists(ctx, fol, run2); err != nil || ex {
		t.Fatalf("Exists(run2) = (%v, %v), want (false, nil)", ex, err)
	}
	if ex, err := extExists(ctx, fol, run3); err != nil || ex {
		t.Fatalf("Exists(run3) = (%v, %v), want (false, nil)", ex, err)
	}

	// CheckpointLSN and ReclaimWAL must never advance past AppliedLSN (1), and
	// SpillAux must never touch uncommitted run2/run3.
	if cp := fol.CheckpointLSN(); cp > 2 {
		t.Fatalf("fol.CheckpointLSN() = %d, must be <= 2 while AppliedLSN==1", cp)
	}
	clk.Advance(5 * time.Second)
	if _, _, err := fol.SpillAux(); err != nil {
		t.Fatalf("fol.SpillAux: %v", err)
	}
	if _, err := fol.ReclaimWAL(0); err != nil {
		t.Fatalf("fol.ReclaimWAL: %v", err)
	}
	if got := fol.AppliedLSN(); got != 1 {
		t.Fatalf("fol.AppliedLSN() after maintenance = %d, want 1", got)
	}

	// Truncating below AppliedLSN (0 < 1) must fail with ErrSuffixAlreadyApplied.
	if err := fol.TruncateUnappliedSuffix(0, 0, 0); !errors.Is(err, engine.ErrSuffixAlreadyApplied) {
		t.Fatalf("TruncateUnappliedSuffix(0) = %v, want ErrSuffixAlreadyApplied", err)
	}

	// Truncate unapplied suffix 2..3 back to anchor LSN 1 via WAL-only path.
	anchor := term1Recs[0]
	if err := fol.TruncateUnappliedSuffix(anchor.LSN, anchor.Term, anchor.PrefixHash); err != nil {
		t.Fatalf("TruncateUnappliedSuffix(1): %v", err)
	}
	gotTerm, gotDur, gotStaged, gotHash := fol.WALState()
	if gotTerm != anchor.Term || gotDur != anchor.LSN || gotStaged != anchor.LSN || gotHash != anchor.PrefixHash {
		t.Fatalf("WALState after truncate = (%d,%d,%d,0x%x), want (%d,%d,%d,0x%x)",
			gotTerm, gotDur, gotStaged, gotHash, anchor.Term, anchor.LSN, anchor.LSN, anchor.PrefixHash)
	}

	// Primary 2 (Term 2) forks cleanly from anchor LSN 1, writes Term 2 barrier
	// at LSN 2, run2Prime at LSN 3, run3Prime at LSN 4, and run4Prime at LSN 5.
	var term2Recs []wal.Record
	p2WALFS := sim.NewSimFS(sim.NewRand(9604))
	p2, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(p2WALFS, wal.WithPerShardLSN(true)),
		engine.WithMutationObserver(func(rec wal.Record, waitWAL func() error) error {
			if err := waitWAL(); err != nil {
				return err
			}
			term2Recs = append(term2Recs, rec)
			return nil
		}),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new p2: %v", err)
	}
	defer func() { _ = p2.Close() }()
	if err := p2.ApplyReplicated(term1Recs[:1]); err != nil {
		t.Fatalf("p2 seed anchor: %v", err)
	}
	bLSN, err := p2.AppendTermBarrier(2)
	if err != nil {
		t.Fatalf("p2 AppendTermBarrier(2): %v", err)
	}
	_, _, _, bHash := p2.WALState()
	barrierRec := wal.Record{
		Type:       wal.RecTermBarrier,
		ShardID:    1,
		Term:       2,
		LSN:        bLSN,
		PrefixHash: bHash,
		Payload:    wal.EncodeTermBarrier(wal.TermBarrierPayload{Term: 2, PrevTerm: 1, PrevLSN: 1}),
	}
	p2.SetCommittedLSN(bLSN)

	run2Prime := makeRepRunID(9612)
	run3Prime := makeRepRunID(9613)
	run4Prime := makeRepRunID(9614)
	for i, tc := range []struct {
		id  repID
		key string
	}{
		{run2Prime, "idem-r2-prime"},
		{run3Prime, "idem-r3-prime"},
		{run4Prime, "idem-r4-prime"},
	} {
		if _, err := extCreate(ctx, p2, makeRepCreateState(tc.id, tc.key)); err != nil {
			t.Fatalf("p2 Create %d: %v", i, err)
		}
		p2.SetCommittedLSN(bLSN + uint64(i+1))
	}

	// Replicate Term 2 barrier + run2Prime + run3Prime initially with commit=1
	// (buffered), then advance commit via empty commit-advance call to LSN 4.
	batchTerm2 := append([]wal.Record{barrierRec}, term2Recs[:2]...)
	if err := fol.ApplyReplicatedWithCommit(batchTerm2, 1); err != nil {
		t.Fatalf("ApplyReplicatedWithCommit(term2, commit=1): %v", err)
	}
	if fol.DurableLSN() != 4 || fol.AppliedLSN() != 1 {
		t.Fatalf("after buffered term2: durable=%d applied=%d, want (4,1)", fol.DurableLSN(), fol.AppliedLSN())
	}
	if err := fol.ApplyReplicatedWithCommit(nil, 4); err != nil {
		t.Fatalf("ApplyReplicatedWithCommit(nil, 4): %v", err)
	}
	if fol.AppliedLSN() != 4 || fol.CommittedLSN() != 4 {
		t.Fatalf("after commit advance: applied=%d committed=%d, want (4,4)", fol.AppliedLSN(), fol.CommittedLSN())
	}

	// Verify run1, run2Prime, run3Prime exist and truncated run2/run3 never existed!
	for name, tc := range map[string]struct {
		id   repID
		want bool
	}{
		"run1":      {run1, true},
		"run2":      {run2, false},
		"run3":      {run3, false},
		"run2Prime": {run2Prime, true},
		"run3Prime": {run3Prime, true},
	} {
		ex, err := extExists(ctx, fol, tc.id)
		if err != nil || ex != tc.want {
			t.Fatalf("Exists(%s) = (%v, %v), want (%v, nil)", name, ex, err, tc.want)
		}
	}

	// Buffer LSN 5 (run4Prime) uncommitted, then verify FlushPendingReplicated()
	// drains it cleanly into memory (promotion path).
	if err := fol.ApplyReplicatedWithCommit(term2Recs[2:3], 4); err != nil {
		t.Fatalf("ApplyReplicatedWithCommit(LSN 5, commit=4): %v", err)
	}
	if fol.DurableLSN() != 5 || fol.AppliedLSN() != 4 {
		t.Fatalf("before flush: durable=%d applied=%d, want (5,4)", fol.DurableLSN(), fol.AppliedLSN())
	}
	if ex, _ := extExists(ctx, fol, run4Prime); ex {
		t.Fatalf("run4Prime should not be visible before FlushPendingReplicated")
	}
	if err := fol.FlushPendingReplicated(); err != nil {
		t.Fatalf("FlushPendingReplicated: %v", err)
	}
	if fol.AppliedLSN() != 5 || fol.CommittedLSN() != 5 {
		t.Fatalf("after flush: applied=%d committed=%d, want (5,5)", fol.AppliedLSN(), fol.CommittedLSN())
	}
	if ex, err := extExists(ctx, fol, run4Prime); err != nil || !ex {
		t.Fatalf("Exists(run4Prime) after flush = (%v, %v), want (true, nil)", ex, err)
	}
}

func TestTruncateUnappliedSuffixFlushesCommittedPrefixBeforeCrash(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_760_200_000, 0))

	// Primary produces committed records at LSN 1..5 covering:
	//   LSN 1: Create(run1, idem="idem-k1")
	//   LSN 2: Create(run2, idem="idem-k2")
	//   LSN 3: Delete(run2) -> hot idempotency tombstone for "idem-k2"
	//   LSN 4: ClaimFinalization(claimMD) -> active finalization claim
	//   LSN 5: SaveStep(run1, "step-1") -> hot run mutation
	// followed by uncommitted diverged runs at LSN 6..8.
	var recs []wal.Record
	pWALFS := sim.NewSimFS(sim.NewRand(9701))
	prim, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(pWALFS, wal.WithPerShardLSN(true)),
		engine.WithMutationObserver(func(rec wal.Record, waitWAL func() error) error {
			if err := waitWAL(); err != nil {
				return err
			}
			recs = append(recs, rec)
			return nil
		}),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new primary: %v", err)
	}
	defer func() { _ = prim.Close() }()
	prim.SetTerm(1)

	run1 := makeRepRunID(9701)
	run2 := makeRepRunID(9702)
	run6 := makeRepRunID(9706)
	run7 := makeRepRunID(9707)
	run8 := makeRepRunID(9708)
	claimMD := repClaimSpec{ID: run1}

	if _, err := extCreate(ctx, prim, makeRepCreateState(run1, "idem-k1")); err != nil {
		t.Fatalf("prim Create run1: %v", err)
	}
	prim.SetCommittedLSN(1)
	if _, err := extCreate(ctx, prim, makeRepCreateState(run2, "idem-k2")); err != nil {
		t.Fatalf("prim Create run2: %v", err)
	}
	prim.SetCommittedLSN(2)
	if err := extDelete(ctx, prim, run2); err != nil {
		t.Fatalf("prim Delete run2: %v", err)
	}
	prim.SetCommittedLSN(3)
	claim, err := extClaim(ctx, prim, claimMD)
	if err != nil || !claim.Claimed() {
		t.Fatalf("prim ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
	}
	prim.SetCommittedLSN(4)
	if _, err := extAppendItem(ctx, prim, run1, "step-1", []byte(`{"ok":true}`), 0); err != nil {
		t.Fatalf("prim SaveStep run1: %v", err)
	}
	prim.SetCommittedLSN(5)

	for i, tc := range []struct {
		id  repID
		key string
	}{
		{run6, "idem-k6"},
		{run7, "idem-k7"},
		{run8, "idem-k8"},
	} {
		if _, err := extCreate(ctx, prim, makeRepCreateState(tc.id, tc.key)); err != nil {
			t.Fatalf("prim Create uncommitted %d: %v", i, err)
		}
		prim.SetCommittedLSN(uint64(6 + i))
	}
	if len(recs) != 8 {
		t.Fatalf("primary records = %d, want 8", len(recs))
	}

	// Follower with cold store + auxSpill + WAL.
	folWALFS := sim.NewSimFS(sim.NewRand(9702))
	folColdFS := sim.NewSimFS(sim.NewRand(9703))
	openFollower := func() *engine.Engine {
		eng, err := engine.New(
			engine.WithClock(clk),
			engine.WithShardID(1),
			engine.WithArenaBytes(4<<20),
			engine.WithMaxRuns(256),
			engine.WithAuxMaxEntries(512),
			engine.WithWALStore(folWALFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(4096)),
			engine.WithColdStore(folColdFS, cold.WithSyncIO(true)),
			engine.WithAuxSpillAge(time.Hour),

			engine.WithKeyTTL(24*time.Hour),
			engine.WithClaimTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("open follower: %v", err)
		}
		return eng
	}

	fol := openFollower()
	// Apply LSN 1..2 first and flush run2 to cold so LSN 3 (Delete run2) creates
	// a pending cold tombstone that must also be flushed before RecShardReset.
	if err := fol.ApplyReplicatedWithCommit(recs[:2], 2); err != nil {
		t.Fatalf("ApplyReplicatedWithCommit(1..2, commit=2): %v", err)
	}
	if err := fol.FlushRun(run2.RunID); err != nil {
		t.Fatalf("FlushRun(run2): %v", err)
	}
	// Apply LSN 3 (Delete run2 -> pending cold tombstone + hot idem tombstone)
	// while keeping LSN 4..5 committed-but-buffered and LSN 6..8 uncommitted in
	// pendingReplicated.
	if err := fol.ApplyReplicatedWithCommit(recs[2:], 3); err != nil {
		t.Fatalf("ApplyReplicatedWithCommit(3..8, commit=3): %v", err)
	}
	if got := fol.AppliedLSN(); got != 3 {
		t.Fatalf("AppliedLSN before truncate = %d, want 3", got)
	}
	if got := fol.DurableLSN(); got != 8 {
		t.Fatalf("DurableLSN before truncate = %d, want 8", got)
	}

	// Truncate uncommitted suffix 6..8 back to anchor LSN 5.
	anchor := recs[4]
	if err := fol.TruncateUnappliedSuffix(anchor.LSN, anchor.Term, anchor.PrefixHash); err != nil {
		t.Fatalf("TruncateUnappliedSuffix(5): %v", err)
	}
	// the follower knows commit 3 only, so LSN 4..5 stay pending.
	if got := fol.AppliedLSN(); got != 3 {
		t.Fatalf("AppliedLSN after truncate = %d, want 3", got)
	}
	if got := fol.CommittedLSN(); got != 3 {
		t.Fatalf("CommittedLSN after truncate = %d, want 3", got)
	}

	// Simulate an immediate power-loss crash right after TruncateUnappliedSuffix
	// (without clean Close) and reopen from disk.
	folWALFS.Crash(sim.PowerLossDropAll)
	folColdFS.Crash(sim.PowerLossDropAll)
	_ = fol.Close()

	reopened := openFollower()
	defer func() { _ = reopened.Close() }()

	gotTerm, gotDur, _, gotHash := reopened.WALState()
	if gotTerm != anchor.Term || gotDur != anchor.LSN || gotHash != anchor.PrefixHash {
		t.Fatalf("reopened WALState = (%d,%d,0x%x), want (%d,%d,0x%x)",
			gotTerm, gotDur, gotHash, anchor.Term, anchor.LSN, anchor.PrefixHash)
	}

	// Verify run1 and its step survived intact.
	if ex, err := extExists(ctx, reopened, run1); err != nil || !ex {
		t.Fatalf("reopened Exists(run1) = (%v, %v), want (true, nil)", ex, err)
	}
	steps, err := extLoadItems(ctx, reopened, run1)
	if err != nil {
		t.Fatalf("reopened LoadSteps(run1): %v", err)
	}
	if string(steps["step-1"]) != `{"ok":true}` {
		t.Fatalf("reopened step-1 = %q, want {\"ok\":true}", string(steps["step-1"]))
	}

	// Verify run2 remains deleted and uncommitted runs 6..8 are gone.
	for name, rid := range map[string]repID{
		"run2": run2,
		"run6": run6,
		"run7": run7,
		"run8": run8,
	} {
		if ex, err := extExists(ctx, reopened, rid); err != nil || ex {
			t.Fatalf("reopened Exists(%s) = (%v, %v), want (false, nil)", name, ex, err)
		}
	}

	// Verify live idempotency key "idem-k1" survived.
	dup1 := makeRepRunID(9791)
	if _, err := extCreate(ctx, reopened, makeRepCreateState(dup1, "idem-k1")); !errors.Is(err, statestore.ErrAlreadyExists) {
		t.Fatalf("reopened Create dup idem-k1 = %v, want ErrIdentifierExists", err)
	}

	// Verify idempotency tombstone "idem-k2" survived.
	dup2 := makeRepRunID(9792)
	if _, err := extCreate(ctx, reopened, makeRepCreateState(dup2, "idem-k2")); !errors.Is(err, statestore.ErrTombstoned) {
		t.Fatalf("reopened Create tombstoned idem-k2 = %v, want ErrIdentifierTombstone", err)
	}

	// Verify active finalization claim survived.
	claim2, err := extClaim(ctx, reopened, claimMD)
	if err != nil {
		t.Fatalf("reopened ClaimFinalization: %v", err)
	}
	if claim2.Claimed() {
		t.Fatalf("reopened ClaimFinalization unexpectedly succeeded; committed claim at LSN 4 was lost")
	}

	// Verify that even without a cold store or auxSpill, TruncateUnappliedSuffix
	// succeeds using RecShardTruncate, preserves committed runs <= anchorLSN,
	// and discards uncommitted runs > anchorLSN across crash & reopen.
	walOnlyFS := sim.NewSimFS(sim.NewRand(9709))
	openWALOnly := func() *engine.Engine {
		t.Helper()
		eng, err := engine.New(
			engine.WithClock(clk),
			engine.WithShardID(1),
			engine.WithArenaBytes(4<<20),
			engine.WithMaxRuns(64),
			engine.WithAuxMaxEntries(128),
			engine.WithWALStore(walOnlyFS, wal.WithPerShardLSN(true)),

			engine.WithKeyTTL(24*time.Hour),
			engine.WithClaimTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("open walOnlyFol: %v", err)
		}
		return eng
	}
	walOnlyFol := openWALOnly()
	if err := walOnlyFol.ApplyReplicatedWithCommit(recs[:2], 1); err != nil {
		t.Fatalf("walOnlyFol ApplyReplicatedWithCommit: %v", err)
	}
	if err := walOnlyFol.TruncateUnappliedSuffix(recs[0].LSN, recs[0].Term, recs[0].PrefixHash); err != nil {
		t.Fatalf("walOnlyFol TruncateUnappliedSuffix without cold store = %v, want nil", err)
	}
	walOnlyFS.Crash(sim.PowerLossDropAll)
	_ = walOnlyFol.Close()

	walOnlyReopened := openWALOnly()
	defer func() { _ = walOnlyReopened.Close() }()
	if ex, err := extExists(ctx, walOnlyReopened, run1); err != nil || !ex {
		t.Fatalf("walOnlyReopened Exists(run1) = (%v, %v), want (true, nil)", ex, err)
	}
	if ex, err := extExists(ctx, walOnlyReopened, run2); err != nil || ex {
		t.Fatalf("walOnlyReopened Exists(run2) = (%v, %v), want (false, nil)", ex, err)
	}
}

func TestSaveDeferAndSaveRejectedDeferDupWaitForCommit(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_760_300_000, 0))

	type caseSpec struct {
		name      string
		callFirst func(ctx context.Context, eng *engine.Engine, id repID) error
		callRetry func(ctx context.Context, eng *engine.Engine, id repID) error
		wantFirst error
	}

	big3M := bytes.Repeat([]byte("a"), 3*1024*1024)
	big3M[0], big3M[len(big3M)-1] = '"', '"'
	over2M := bytes.Repeat([]byte("b"), 2*1024*1024)
	over2M[0], over2M[len(over2M)-1] = '"', '"'

	cases := []caseSpec{
		{
			name: "size_cap_rejected_defer",
			callFirst: func(ctx context.Context, eng *engine.Engine, id repID) error {
				return eng.PutSubRecord(ctx, id.RunID, statestore.PutSubRecordReq{
					Record: statestore.SubRecord{
						Label:   "app-fn",
						Key:     "d-over",
						Status:  repSubStatusAfterRun,
						Payload: over2M,
					},
					MaxCount:         20,
					MaxAggPayload:    4 << 20,
					OverflowStatus:   repSubStatusRejected,
					RejectOnOverflow: true,
				})
			},
			callRetry: func(ctx context.Context, eng *engine.Engine, id repID) error {
				return eng.PutSubRecord(ctx, id.RunID, statestore.PutSubRecordReq{
					Record: statestore.SubRecord{
						Label:   "app-fn",
						Key:     "d-over",
						Status:  repSubStatusAfterRun,
						Payload: over2M,
					},
					MaxCount:         20,
					MaxAggPayload:    4 << 20,
					OverflowStatus:   repSubStatusRejected,
					RejectOnOverflow: true,
				})
			},
			wantFirst: statestore.ErrAggregateExceeded,
		},
		{
			name: "normal_defer",
			callFirst: func(ctx context.Context, eng *engine.Engine, id repID) error {
				return eng.PutSubRecord(ctx, id.RunID, statestore.PutSubRecordReq{
					Record: statestore.SubRecord{
						Label:   "app-fn",
						Key:     "d-norm",
						Status:  repSubStatusAfterRun,
						Payload: []byte(`"ok"`),
					},
					MaxCount:         20,
					MaxAggPayload:    4 << 20,
					OverflowStatus:   repSubStatusRejected,
					RejectOnOverflow: true,
				})
			},
			callRetry: func(ctx context.Context, eng *engine.Engine, id repID) error {
				return eng.PutSubRecord(ctx, id.RunID, statestore.PutSubRecordReq{
					Record: statestore.SubRecord{
						Label:   "app-fn",
						Key:     "d-norm",
						Status:  repSubStatusAfterRun,
						Payload: []byte(`"ok"`),
					},
					MaxCount:         20,
					MaxAggPayload:    4 << 20,
					OverflowStatus:   repSubStatusRejected,
					RejectOnOverflow: true,
				})
			},
		},
		{
			name: "save_rejected_defer",
			callFirst: func(ctx context.Context, eng *engine.Engine, id repID) error {
				return eng.PutSubRecord(ctx, id.RunID, statestore.PutSubRecordReq{
					Record: statestore.SubRecord{
						Label:  "app-fn",
						Key:    "d-rej",
						Status: repSubStatusRejected,
					},
					MaxCount: 20,
				})
			},
			callRetry: func(ctx context.Context, eng *engine.Engine, id repID) error {
				return eng.PutSubRecord(ctx, id.RunID, statestore.PutSubRecordReq{
					Record: statestore.SubRecord{
						Label:  "app-fn",
						Key:    "d-rej",
						Status: repSubStatusRejected,
					},
					MaxCount: 20,
				})
			},
		},
	}

	for idx, tc := range cases {
		for _, fenceBeforeCommit := range []bool{true, false} {
			mode := "commit"
			if fenceBeforeCommit {
				mode = "fenced"
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				walFS := sim.NewSimFS(sim.NewRand(uint64(9800 + idx*2)))
				var blockNext atomic.Bool
				hookEntered := make(chan uint64, 1)
				releaseHook := make(chan error, 1)

				var eng *engine.Engine
				var err error
				eng, err = engine.New(
					engine.WithClock(clk),
					engine.WithShardID(1),
					engine.WithArenaBytes(16<<20),
					engine.WithMaxRuns(64),
					engine.WithAuxMaxEntries(128),
					engine.WithWALStore(walFS, wal.WithPerShardLSN(true)),
					engine.WithMutationObserver(func(rec wal.Record, waitWAL func() error) error {
						if err := waitWAL(); err != nil {
							return err
						}
						if blockNext.CompareAndSwap(true, false) {
							hookEntered <- rec.LSN
							err := <-releaseHook
							if err == nil {
								eng.SetCommittedLSN(rec.LSN)
							}
							return err
						}
						eng.SetCommittedLSN(rec.LSN)
						return nil
					}),

					engine.WithKeyTTL(24*time.Hour),
					engine.WithClaimTTL(24*time.Hour),
				)
				if err != nil {
					t.Fatalf("new eng: %v", err)
				}
				defer func() { _ = eng.Close() }()
				eng.SetTerm(1)

				id := makeRepRunID(uint64(9800 + idx*10))
				if _, err := extCreate(ctx, eng, makeRepCreateState(id, fmt.Sprintf("idem-def-%d-%s", idx, mode))); err != nil {
					t.Fatalf("Create: %v", err)
				}
				if err := eng.PutSubRecord(ctx, id.RunID, statestore.PutSubRecordReq{
					Record: statestore.SubRecord{
						Label:   "app-fn",
						Key:     "d-base-3m",
						Status:  repSubStatusAfterRun,
						Payload: big3M,
					},
					MaxCount:         20,
					MaxAggPayload:    4 << 20,
					OverflowStatus:   repSubStatusRejected,
					RejectOnOverflow: true,
				}); err != nil {
					t.Fatalf("PutSubRecord base 3MiB: %v", err)
				}

				blockNext.Store(true)
				firstDone := make(chan error, 1)
				go func() {
					firstDone <- tc.callFirst(ctx, eng, id)
				}()

				select {
				case <-hookEntered:
				case <-time.After(2 * time.Second):
					t.Fatalf("timed out waiting for first mutation to reach hook")
				}

				// Launch identical retry while the first mutation is still uncommitted.
				retryDone := make(chan error, 1)
				go func() {
					retryDone <- tc.callRetry(ctx, eng, id)
				}()

				// the retry must block and not return nil for an uncommitted
				// defer or sentinel.  it must park in the engine's commit wait.
				waitParkedInCommitWait(t, retryDone)

				if fenceBeforeCommit {
					if _, _, _, err := eng.Fence(); err != nil {
						t.Fatalf("Fence: %v", err)
					}
					select {
					case err := <-retryDone:
						if !errors.Is(err, engine.ErrFenced) {
							t.Fatalf("retry after Fence = %v, want ErrFenced", err)
						}
					case <-time.After(2 * time.Second):
						t.Fatalf("timed out waiting for retry to wake on Fence")
					}
					releaseHook <- engine.ErrFenced
					if err := <-firstDone; !errors.Is(err, engine.ErrMutationOutcomeUnknown) {
						t.Fatalf("first call after fenced hook = %v, want ErrMutationOutcomeUnknown", err)
					}
				} else {
					releaseHook <- nil
					firstErr := <-firstDone
					if tc.wantFirst != nil {
						if !errors.Is(firstErr, tc.wantFirst) {
							t.Fatalf("first call = %v, want %v", firstErr, tc.wantFirst)
						}
					} else if firstErr != nil {
						t.Fatalf("first call = %v, want nil", firstErr)
					}
					select {
					case err := <-retryDone:
						if err != nil {
							t.Fatalf("retry after commit = %v, want nil", err)
						}
					case <-time.After(2 * time.Second):
						t.Fatalf("timed out waiting for retry after commit")
					}
				}
			})
		}
	}
}

// waitParkedInCommitWait waits until a goroutine is blocked in the engine's
// commit wait.  it fails at once if done delivers first, because then the
// call returned before the record it depends on committed.
func waitParkedInCommitWait(t *testing.T, done <-chan error) {
	t.Helper()
	buf := make([]byte, 4<<20)
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			t.Fatalf("call returned before the record it depends on committed: err=%v", err)
		default:
		}
		n := runtime.Stack(buf, true)
		for _, g := range strings.Split(string(buf[:n]), "\n\n") {
			header, _, _ := strings.Cut(g, "\n")
			parked := strings.Contains(header, "[select") || strings.Contains(header, "[chan receive")
			if parked && strings.Contains(g, "(*Engine).waitCommittedLSN(") {
				return
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("no goroutine parked in the engine commit wait")
}

func TestPendingReplicatedCapsAppliedAndCheckpointAcrossTermBarrierAndReclaim(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_760_600_000, 0))

	// Primary produces 5 records (LSN 1..5).
	var recs []wal.Record
	pWALFS := sim.NewSimFS(sim.NewRand(9801))
	prim, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(pWALFS, wal.WithPerShardLSN(true)),
		engine.WithMutationObserver(func(rec wal.Record, waitWAL func() error) error {
			if err := waitWAL(); err != nil {
				return err
			}
			recs = append(recs, rec)
			return nil
		}),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new primary: %v", err)
	}
	defer func() { _ = prim.Close() }()
	prim.SetTerm(1)

	runIDs := make([]repID, 5)
	for i := 0; i < 5; i++ {
		runIDs[i] = makeRepRunID(uint64(9810 + i))
		if _, err := extCreate(ctx, prim, makeRepCreateState(runIDs[i], fmt.Sprintf("cap-k-%d", i))); err != nil {
			t.Fatalf("prim Create %d: %v", i, err)
		}
		prim.SetCommittedLSN(uint64(i + 1))
	}
	if len(recs) != 5 {
		t.Fatalf("primary records = %d, want 5", len(recs))
	}

	// Follower with small WAL segments + cold store so flushed runs 1..3 would
	// otherwise allow ReclaimWAL to reclaim past LSN 3 if pendingReplicated were
	// not capping appliedLSN / checkpointLSN.
	fWALFS := sim.NewSimFS(sim.NewRand(9802))
	fColdFS := sim.NewSimFS(sim.NewRand(9803))
	fol, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(fWALFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(512)),
		engine.WithColdStore(fColdFS, cold.WithSyncIO(true)),
		engine.WithCommitTracking(true),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new follower: %v", err)
	}
	defer func() { _ = fol.Close() }()

	// Apply LSN 1..3 as committed and keep LSN 4..5 buffered in pendingReplicated.
	if err := fol.ApplyReplicatedWithCommit(recs, 3); err != nil {
		t.Fatalf("ApplyReplicatedWithCommit(1..5, commit=3): %v", err)
	}
	// Flush committed runs 1..3 to cold so nothing in RunIndex pins LSN 1..3.
	for i := 0; i < 3; i++ {
		if err := fol.FlushRun(runIDs[i].RunID); err != nil {
			t.Fatalf("FlushRun %d: %v", i, err)
		}
	}
	if got := fol.AppliedLSN(); got != 3 {
		t.Fatalf("AppliedLSN before AppendTermBarrier = %d, want 3", got)
	}

	// AppendTermBarrier(term=2) writes LSN 6 while LSN 4..5 remain in pendingReplicated.
	barrierLSN, err := fol.AppendTermBarrier(2)
	if err != nil {
		t.Fatalf("AppendTermBarrier(2): %v", err)
	}
	if barrierLSN != 6 {
		t.Fatalf("barrierLSN = %d, want 6", barrierLSN)
	}
	fol.SetCommittedLSN(6)

	if got := fol.AppliedLSN(); got > 3 {
		t.Fatalf("AppliedLSN advanced past pendingReplicated[0]-1: got %d, want <= 3", got)
	}
	if got := fol.CheckpointLSN(); got > 3 {
		t.Fatalf("CheckpointLSN advanced past pendingReplicated[0]-1: got %d, want <= 3", got)
	}

	// ReclaimWAL must NEVER reclaim WAL segments holding LSN 4..5 or advance
	// checkpoint past 3.
	if _, err := fol.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL: %v", err)
	}
	if got := fol.AppliedLSN(); got > 3 {
		t.Fatalf("AppliedLSN after ReclaimWAL = %d, want <= 3", got)
	}
	if got := fol.CheckpointLSN(); got > 3 {
		t.Fatalf("CheckpointLSN after ReclaimWAL = %d, want <= 3", got)
	}

	// Verify draining pendingReplicated still applies runs 4 and 5 cleanly.
	if err := fol.FlushPendingReplicated(); err != nil {
		t.Fatalf("FlushPendingReplicated: %v", err)
	}
	for i := 3; i < 5; i++ {
		if ex, err := extExists(ctx, fol, runIDs[i]); err != nil || !ex {
			t.Fatalf("Exists(run%d) after FlushPendingReplicated = (%v, %v), want (true, nil)", i+1, ex, err)
		}
	}
}

type blockingColdFS struct {
	sys.FileStore
	arm     atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (b *blockingColdFS) Open(name string) (sys.File, error) {
	f, err := b.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &blockingColdFile{File: f, parent: b}, nil
}

type blockingColdFile struct {
	sys.File
	parent *blockingColdFS
}

func (f *blockingColdFile) Pwrite(p []byte, off int64) (int, error) {
	if f.parent.arm.CompareAndSwap(true, false) {
		close(f.parent.entered)
		<-f.parent.release
	}
	return f.File.Pwrite(p, off)
}

func TestFlushDirtyForSnapshotDeterministicRetryPauseAndTierFlushing(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	primWALFS := sim.NewSimFS(sim.NewRand(9510))
	rawColdFS := sim.NewSimFS(sim.NewRand(9511))
	coldFS := &blockingColdFS{
		FileStore: rawColdFS,
		entered:   make(chan struct{}),
		release:   make(chan struct{}),
	}

	var (
		hookMu   sync.Mutex
		gateStep bool
		entered  = make(chan uint64, 128)
		releases = make(map[uint64]chan struct{})
		closed   = make(map[uint64]bool)
	)
	getReleaseCh := func(lsn uint64) chan struct{} {
		hookMu.Lock()
		defer hookMu.Unlock()
		ch, ok := releases[lsn]
		if !ok {
			ch = make(chan struct{})
			releases[lsn] = ch
		}
		return ch
	}
	releaseLSN := func(lsn uint64) {
		hookMu.Lock()
		ch, ok := releases[lsn]
		if !ok {
			ch = make(chan struct{})
			releases[lsn] = ch
		}
		if !closed[lsn] {
			closed[lsn] = true
			close(ch)
		}
		hookMu.Unlock()
	}
	releaseAll := func() {
		hookMu.Lock()
		gateStep = false
		for lsn, ch := range releases {
			if !closed[lsn] {
				closed[lsn] = true
				close(ch)
			}
		}
		hookMu.Unlock()
	}

	hook := repHookFunc(func(_ context.Context, rec wal.Record) error {
		hookMu.Lock()
		shouldGate := gateStep && rec.Type == wal.RecSaveStep
		hookMu.Unlock()
		if !shouldGate {
			return nil
		}
		rel := getReleaseCh(rec.LSN)
		entered <- rec.LSN
		<-rel
		return nil
	})

	prim, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(8<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(primWALFS, wal.WithPerShardLSN(true)),
		engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
		engine.WithReplicationHook(hook),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new primary: %v", err)
	}
	defer func() {
		releaseAll()
		_ = prim.Close()
	}()

	// Part A: Deterministically drive FlushDirtyForSnapshot through its
	// uncommitted InFlightLSN retry loop (waitForCommitLSN > 0,
	// uncommittedRetries >= 2, and snapshotPauseWrites activation).
	id1 := makeRepRunID(9510)
	if _, err := extCreate(ctx, prim, makeRepCreateState(id1, "det-snap-k1")); err != nil {
		t.Fatalf("Create id1: %v", err)
	}
	snapTerm, snapLSN, _, snapHash := prim.WALState()
	prim.SetCommittedLSN(snapLSN)

	hookMu.Lock()
	gateStep = true
	hookMu.Unlock()

	type stepOp struct {
		errCh chan error
	}
	launchStep := func(name string) stepOp {
		ch := make(chan error, 1)
		go func() {
			_, sErr := extAppendItem(ctx, prim, id1, name, []byte(`"val-`+name+`"`), 0)
			ch <- sErr
		}()
		return stepOp{errCh: ch}
	}

	// Hold SaveStep #1 inside ReplicationHook so id1 has FirstUnflushedLSN <=
	// snapLSN and InFlightLSN > committedLSN before FlushDirtyForSnapshot starts.
	prevOp := launchStep("s1")
	prevLSN := <-entered
	if prevLSN <= snapLSN {
		t.Fatalf("expected step1 LSN > snapLSN (%d), got %d", snapLSN, prevLSN)
	}

	snapDone := make(chan error, 1)
	go func() {
		snapDone <- prim.FlushDirtyForSnapshot(ctx, snapLSN, 0)
	}()

	// Feed subsequent SaveStep calls on id1 while always keeping the newest
	// InFlightLSN uncommitted before committing the prior one. After at most
	// two retries (uncommittedRetries >= 2), FlushDirtyForSnapshot activates
	// snapshotPauseWrites, which deterministically blocks the probe write from
	// reaching ReplicationHook until FlushDirtyForSnapshot finishes.
	var (
		pausedOp       *stepOp
		pausedDetected bool
		committedSteps = 0
	)
	for attempt := 2; attempt <= 64; attempt++ {
		select {
		case err := <-snapDone:
			t.Fatalf("FlushDirtyForSnapshot returned early while LSN %d was uncommitted: %v", prevLSN, err)
		default:
		}

		nextOp := launchStep(fmt.Sprintf("s%d", attempt))
		select {
		case nextLSN := <-entered:
			// Not yet paused by snapshotPauseWrites: commit and release prevLSN
			// while nextLSN is already staged as InFlightLSN > committedLSN so
			// FlushDirtyForSnapshot wakes and hits another uncommitted retry.
			prim.SetCommittedLSN(prevLSN)
			releaseLSN(prevLSN)
			if err := <-prevOp.errCh; err != nil {
				t.Fatalf("SaveStep prev (lsn=%d) failed: %v", prevLSN, err)
			}
			committedSteps++
			prevOp = nextOp
			prevLSN = nextLSN
		case <-time.After(40 * time.Millisecond):
			// Probe write blocked in waitSnapshotWritePause before reaching
			// ReplicationHook, proving uncommittedRetries >= 2 activated
			// snapshotPauseWrites!
			pausedOp = &nextOp
			pausedDetected = true
		}
		if pausedDetected {
			break
		}
	}
	if !pausedDetected {
		t.Fatalf("expected FlushDirtyForSnapshot to activate snapshotPauseWrites after >= 2 uncommitted retries")
	}

	// FlushDirtyForSnapshot must STILL be waiting on prevLSN.
	select {
	case err := <-snapDone:
		t.Fatalf("FlushDirtyForSnapshot returned early before prevLSN %d committed: %v", prevLSN, err)
	default:
	}

	// Commit and release prevLSN -> FlushDirtyForSnapshot flushes id1, clears
	// snapshotPauseWrites, and completes.
	prim.SetCommittedLSN(prevLSN)
	releaseLSN(prevLSN)
	if err := <-prevOp.errCh; err != nil {
		t.Fatalf("SaveStep prev (lsn=%d) failed: %v", prevLSN, err)
	}
	committedSteps++

	if err := <-snapDone; err != nil {
		t.Fatalf("FlushDirtyForSnapshot Part A: %v", err)
	}

	// Once FlushDirtyForSnapshot released snapshotPauseWrites, the paused
	// probe write must unblock, enter ReplicationHook, and succeed cleanly.
	pausedLSN := <-entered
	prim.SetCommittedLSN(pausedLSN)
	releaseLSN(pausedLSN)
	if err := <-pausedOp.errCh; err != nil {
		t.Fatalf("SaveStep paused op (lsn=%d) failed: %v", pausedLSN, err)
	}
	if committedSteps < 2 {
		t.Fatalf("expected >= 2 uncommitted retry cycles, got %d", committedSteps)
	}

	// Verify snapshot at snapLSN cleanly restores id1 on a fresh follower.
	snapA, err := prim.PinCatchupSnapshotUpTo(snapLSN)
	if err != nil {
		t.Fatalf("PinCatchupSnapshotUpTo Part A: %v", err)
	}
	defer snapA.Unpin()

	installAndCheck := func(snap *engine.CatchupSnapshot, term, lsn, hash uint64, wantRun repID, wantStep string) {
		t.Helper()
		follWALFS := sim.NewSimFS(sim.NewRand(9520 + lsn))
		follColdFS := sim.NewSimFS(sim.NewRand(9530 + lsn))
		foll, fErr := engine.New(
			engine.WithClock(clk),
			engine.WithShardID(1),
			engine.WithArenaBytes(8<<20),
			engine.WithMaxRuns(256),
			engine.WithAuxMaxEntries(512),
			engine.WithWALStore(follWALFS, wal.WithPerShardLSN(true)),
			engine.WithColdStore(follColdFS, cold.WithSyncIO(true)),

			engine.WithKeyTTL(24*time.Hour),
			engine.WithClaimTTL(24*time.Hour),
		)
		if fErr != nil {
			t.Fatalf("new follower: %v", fErr)
		}
		defer func() { _ = foll.Close() }()

		if err := foll.WipeColdAndAuxForInstall(); err != nil {
			t.Fatalf("WipeColdAndAuxForInstall: %v", err)
		}
		buf := make([]byte, 64<<10)
		for _, blk := range snap.ColdBlocks {
			var off int64
			for off < blk.Size {
				n, rErr := prim.ReadColdBlockChunk(blk.Filename, off, buf)
				if n > 0 {
					if wErr := foll.WriteColdBlockChunk(blk.Filename, off, buf[:n]); wErr != nil {
						t.Fatalf("WriteColdBlockChunk: %v", wErr)
					}
					off += int64(n)
				}
				if errors.Is(rErr, io.EOF) {
					break
				}
				if rErr != nil {
					t.Fatalf("ReadColdBlockChunk: %v", rErr)
				}
			}
			if err := foll.FinalizeColdBlock(blk.Filename); err != nil {
				t.Fatalf("FinalizeColdBlock: %v", err)
			}
		}
		if err := foll.ResetFromColdSnapshot(term, lsn, hash); err != nil {
			t.Fatalf("ResetFromColdSnapshot: %v", err)
		}
		ex, err := extExists(ctx, foll, wantRun)
		if err != nil || !ex {
			t.Fatalf("follower Exists(%s) = (%v, %v), want (true, nil)", wantRun.RunID, ex, err)
		}
		if wantStep != "" {
			steps, err := extLoadItems(ctx, foll, wantRun)
			if err != nil {
				t.Fatalf("follower LoadSteps(%s): %v", wantRun.RunID, err)
			}
			if _, ok := steps[wantStep]; !ok {
				t.Fatalf("follower missing committed step %q in snapshot", wantStep)
			}
		}
	}
	installAndCheck(snapA, snapTerm, snapLSN, snapHash, id1, "s1")

	// Part B: Deterministically hold a run in TierFlushing during
	// FlushDirtyForSnapshot and verify FlushDirtyForSnapshot waits on
	// flushEpoch until TierFlushing transitions to TierCold.
	hookMu.Lock()
	gateStep = false
	hookMu.Unlock()

	id2 := makeRepRunID(9520)
	if _, err := extCreate(ctx, prim, makeRepCreateState(id2, "det-snap-k2")); err != nil {
		t.Fatalf("Create id2: %v", err)
	}
	if _, err := extAppendItem(ctx, prim, id2, "flushing-step", []byte(`"ok"`), 0); err != nil {
		t.Fatalf("SaveStep id2: %v", err)
	}
	snapTerm2, snapLSN2, _, snapHash2 := prim.WALState()
	prim.SetCommittedLSN(snapLSN2)

	// Arm coldFS barrier so FlushRun(id2) pauses deterministically while id2 is
	// in TierFlushing with FirstUnflushedLSN <= snapLSN2.
	coldFS.arm.Store(true)
	flushRunDone := make(chan error, 1)
	go func() {
		flushRunDone <- prim.FlushRun(id2.RunID)
	}()
	<-coldFS.entered

	snap2Done := make(chan error, 1)
	go func() {
		snap2Done <- prim.FlushDirtyForSnapshot(ctx, snapLSN2, 0)
	}()

	// FlushDirtyForSnapshot must NOT return early while id2 is TierFlushing.
	select {
	case err := <-snap2Done:
		t.Fatalf("FlushDirtyForSnapshot returned early while id2 was TierFlushing: %v", err)
	case <-time.After(30 * time.Millisecond):
	}

	// Release coldFS write -> FlushRun transitions id2 to TierCold and notifies
	// flushEpoch -> FlushDirtyForSnapshot completes cleanly.
	close(coldFS.release)
	if err := <-flushRunDone; err != nil {
		t.Fatalf("FlushRun(id2): %v", err)
	}
	if err := <-snap2Done; err != nil {
		t.Fatalf("FlushDirtyForSnapshot Part B: %v", err)
	}

	snapB, err := prim.PinCatchupSnapshotUpTo(snapLSN2)
	if err != nil {
		t.Fatalf("PinCatchupSnapshotUpTo Part B: %v", err)
	}
	defer snapB.Unpin()
	installAndCheck(snapB, snapTerm2, snapLSN2, snapHash2, id2, "flushing-step")
}
