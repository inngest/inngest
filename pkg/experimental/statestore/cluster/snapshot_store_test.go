package cluster_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

// plainShardStore is a shard store that is not a run engine, not an
// IdemStore and not a FileSnapshotStore.  the embedded IdemStore gives it the
// WAL and replication methods.
type plainShardStore struct {
	*cluster.IdemStore
}

const (
	fakeStateFile = "state.blob"
	fakeExtraFile = "extra.bin"
)

type fakeFileKey struct {
	family cluster.SnapshotFileFamily
	name   string
}

// fakeFileStore is a FileSnapshotStore whose snapshot is two files in memory.
// state.blob is in the block family and contains the IdemStore snapshot.
// extra.bin is in the aux family and contains the bytes in extra.
type fakeFileStore struct {
	*cluster.IdemStore
	tag   string
	extra []byte

	mu             sync.Mutex
	pinned         map[fakeFileKey][]byte
	unpins         int
	wipes          int
	aborts         int
	incoming       map[fakeFileKey][]byte
	finalized      map[fakeFileKey]bool
	installedExtra []byte
}

func (s *fakeFileStore) SnapshotEngineTag() string {
	return s.tag
}

func (s *fakeFileStore) FlushForSnapshot(ctx context.Context, snapLSN uint64, _ int64) error {
	s.SetCommittedLSN(snapLSN)
	return ctx.Err()
}

func (s *fakeFileStore) PinSnapshotWithHandle(snapLSN uint64) (uint64, uint64, []cluster.SnapshotFile, func(), error) {
	blob, err := s.SnapshotUpTo(snapLSN)
	if err != nil {
		return 0, 0, nil, nil, err
	}
	stateKey := fakeFileKey{
		family: cluster.SnapshotFamilyBlock,
		name:   fakeStateFile,
	}
	extraKey := fakeFileKey{
		family: cluster.SnapshotFamilyBlock,
		name:   fakeExtraFile,
	}
	s.mu.Lock()
	s.pinned = map[fakeFileKey][]byte{
		stateKey: blob,
		extraKey: s.extra,
	}
	s.mu.Unlock()
	files := []cluster.SnapshotFile{
		{
			Family: stateKey.family,
			Name:   stateKey.name,
			Size:   int64(len(blob)),
		},
		{
			Family: extraKey.family,
			Name:   extraKey.name,
			Size:   int64(len(s.extra)),
		},
	}
	unpin := func() {
		s.mu.Lock()
		s.pinned = nil
		s.unpins++
		s.mu.Unlock()
	}
	return 1, snapLSN, files, unpin, nil
}

func (s *fakeFileStore) ReadSnapshotChunkForPin(_ uint64, family cluster.SnapshotFileFamily, name string, off int64, buf []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.pinned[fakeFileKey{family: family, name: name}]
	if !ok {
		return 0, fmt.Errorf("fake store: file %q in family %d is not pinned", name, family)
	}
	return copy(buf, data[off:]), nil
}

func (s *fakeFileStore) WipeForInstall() error {
	s.mu.Lock()
	s.wipes++
	s.incoming = make(map[fakeFileKey][]byte)
	s.finalized = make(map[fakeFileKey]bool)
	s.mu.Unlock()
	return nil
}

func (s *fakeFileStore) WriteSnapshotChunk(family cluster.SnapshotFileFamily, name string, off int64, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := fakeFileKey{family: family, name: name}
	if off != int64(len(s.incoming[key])) {
		return fmt.Errorf("fake store: write to %q at %d, want %d", name, off, len(s.incoming[key]))
	}
	s.incoming[key] = append(s.incoming[key], data...)
	return nil
}

func (s *fakeFileStore) FinalizeSnapshotFile(family cluster.SnapshotFileFamily, name string, _ uint32) error {
	s.mu.Lock()
	s.finalized[fakeFileKey{family: family, name: name}] = true
	s.mu.Unlock()
	return nil
}

func (s *fakeFileStore) ResetFromSnapshot(term, snapLSN, prefixHash uint64) error {
	stateKey := fakeFileKey{
		family: cluster.SnapshotFamilyBlock,
		name:   fakeStateFile,
	}
	extraKey := fakeFileKey{
		family: cluster.SnapshotFamilyBlock,
		name:   fakeExtraFile,
	}
	s.mu.Lock()
	if len(s.finalized) != 2 || !s.finalized[stateKey] || !s.finalized[extraKey] {
		s.mu.Unlock()
		return fmt.Errorf("fake store: finalized files = %v, want state.blob and extra.bin", s.finalized)
	}
	blob := s.incoming[stateKey]
	s.installedExtra = s.incoming[extraKey]
	s.mu.Unlock()
	return s.Restore(blob, term, snapLSN, prefixHash)
}

func (s *fakeFileStore) AbortSnapshotInstall() {
	s.mu.Lock()
	s.aborts++
	s.mu.Unlock()
}

// snapshotTestCluster is a two node table with one idempotency shard.  the
// follower is not in InSync, so a write on the primary commits without it.
// the primary still sends its records to the follower, so each test asks for
// a full snapshot with RunFullCatchup.
type snapshotTestCluster struct {
	clk        *sim.SimClock
	coord      *cluster.MemCoordinator
	mt         *cluster.MemTransport
	tbl        *cluster.Table
	shardID    uint32
	primaryID  string
	followerID string
}

func newSnapshotTestCluster(t *testing.T) *snapshotTestCluster {
	t.Helper()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })

	tbl, err := coord.Propose(context.Background(), cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "node-1", Addr: "node-1:9000", AZ: "az-a", BootID: "boot-node-1"},
			{ID: "node-2", Addr: "node-2:9000", AZ: "az-b", BootID: "boot-node-2"},
		},
		RF:            2,
		NumRunShards:  1,
		NumIdemShards: 1,
	})
	if err != nil {
		t.Fatalf("CmdInit: %v", err)
	}
	shardID := tbl.IdemShardIDs[0]
	row, _ := tbl.Shard(shardID)
	followerID := row.Replicas[1]
	if followerID == row.Primary {
		followerID = row.Replicas[0]
	}
	tbl, err = coord.Propose(context.Background(), cluster.Command{
		Type:           cluster.CmdShrinkInSync,
		ShardID:        shardID,
		ExpectedEpoch:  row.Epoch,
		ExpectedTerm:   row.Term,
		ProposerNodeID: row.Primary,
		ProposerBootID: row.PrimaryBootID,
		NodeID:         followerID,
	})
	if err != nil {
		t.Fatalf("CmdShrinkInSync: %v", err)
	}
	return &snapshotTestCluster{
		clk:        clk,
		coord:      coord,
		mt:         cluster.NewMemTransport(clk),
		tbl:        tbl,
		shardID:    shardID,
		primaryID:  row.Primary,
		followerID: followerID,
	}
}

// replica starts a Replica for nodeID.  wire puts the IdemStore, or a store
// that wraps it, in the config.
func (c *snapshotTestCluster) replica(
	t *testing.T,
	nodeID string,
	seed uint64,
	wire func(cfg *cluster.ReplicaConfig, st *cluster.IdemStore),
) (*cluster.IdemStore, *cluster.Replica) {
	t.Helper()
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(seed)), wal.WithClock(c.clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("open wal: %v", err)
	}
	wc := wal.NewNodeWALCoordinator(w, c.clk)
	st, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:        c.shardID,
		Clock:          c.clk,
		WALCoord:       wc,
		SnapFS:         sim.NewSimFS(sim.NewRand(seed + 1000)),
		DefaultTTL:     24 * time.Hour,
		CommitTracking: true,
	})
	if err != nil {
		t.Fatalf("NewIdemStore: %v", err)
	}
	addr := nodeID + ":9000"
	cfg := cluster.ReplicaConfig{
		ShardID:           c.shardID,
		Kind:              cluster.ShardKindIdem,
		NodeID:            nodeID,
		BootID:            "boot-" + nodeID,
		SelfAddr:          addr,
		Clock:             c.clk,
		WALCoord:          wc,
		Coordinator:       c.coord,
		Transport:         c.mt.Client(addr),
		CatchupChunkBytes: 16,
	}
	wire(&cfg, st)
	rep, err := cluster.NewReplica(cfg)
	if err != nil {
		t.Fatalf("NewReplica: %v", err)
	}
	c.mt.Register(addr, rep.HandleRPC)
	t.Cleanup(func() {
		rep.Stop()
		_ = st.Close()
		_ = wc.Close()
	})
	return st, rep
}

// start applies the table on both replicas and gives the primary a lease.
func (c *snapshotTestCluster) start(t *testing.T, primary, follower *cluster.Replica) {
	t.Helper()
	ctx := context.Background()
	if err := follower.ApplyTable(ctx, c.tbl); err != nil {
		t.Fatalf("follower ApplyTable: %v", err)
	}
	if err := primary.ApplyTable(ctx, c.tbl); err != nil {
		t.Fatalf("primary ApplyTable: %v", err)
	}
	grantLease(primary, c.clk, 30*time.Second)
}

func wireIdemStore(cfg *cluster.ReplicaConfig, st *cluster.IdemStore) {
	cfg.IdemStore = st
}

func wirePlainStore(cfg *cluster.ReplicaConfig, st *cluster.IdemStore) {
	cfg.Store = plainShardStore{IdemStore: st}
}

func wireFakeFileStore(dst **fakeFileStore, tag string, extra []byte) func(*cluster.ReplicaConfig, *cluster.IdemStore) {
	return func(cfg *cluster.ReplicaConfig, st *cluster.IdemStore) {
		*dst = &fakeFileStore{
			IdemStore: st,
			tag:       tag,
			extra:     extra,
		}
		cfg.Store = *dst
	}
}

func TestCatchupStartFailsForStoreWithoutSnapshot(t *testing.T) {
	ctx := context.Background()
	c := newSnapshotTestCluster(t)
	pStore, pRep := c.replica(t, c.primaryID, 9901, wirePlainStore)
	_, fRep := c.replica(t, c.followerID, 9902, wirePlainStore)
	c.start(t, pRep, fRep)

	run1 := ulid.MustNew(1_700_000_000_101, nil)
	if _, _, err := pStore.Claim(ctx, "acct-1", "k1", run1, time.Hour); err != nil {
		t.Fatalf("Claim k1: %v", err)
	}

	resp := pRep.HandleCatchupStart(ctx, cluster.CatchupStartReqMsg{
		ShardID:           c.shardID,
		SessionID:         1,
		FollowerID:        c.followerID,
		FollowerAddr:      c.followerID + ":9000",
		NeedsFullSnapshot: true,
	})
	if resp.OK {
		t.Fatalf("HandleCatchupStart OK for a store with no snapshot: %+v", resp)
	}
	if resp.ErrMsg != cluster.ErrSnapshotUnsupported.Error() {
		t.Fatalf("HandleCatchupStart ErrMsg = %q, want %q", resp.ErrMsg, cluster.ErrSnapshotUnsupported.Error())
	}
	if n := pRep.ActiveCatchupSessions(); n != 0 {
		t.Fatalf("primary has %d catchup sessions after the refusal, want 0", n)
	}

	err := fRep.RunFullCatchup(ctx, c.primaryID+":9000", sim.NewSimFS(sim.NewRand(9903)))
	if err == nil || !strings.Contains(err.Error(), cluster.ErrSnapshotUnsupported.Error()) {
		t.Fatalf("RunFullCatchup err = %v, want %v from the primary", err, cluster.ErrSnapshotUnsupported)
	}
}

func TestCatchupInstallFailsForStoreWithoutSnapshot(t *testing.T) {
	ctx := context.Background()
	c := newSnapshotTestCluster(t)
	pStore, pRep := c.replica(t, c.primaryID, 9911, wireIdemStore)
	_, fRep := c.replica(t, c.followerID, 9912, wirePlainStore)
	c.start(t, pRep, fRep)

	run1 := ulid.MustNew(1_700_000_000_101, nil)
	if _, _, err := pStore.Claim(ctx, "acct-1", "k1", run1, time.Hour); err != nil {
		t.Fatalf("Claim k1: %v", err)
	}

	err := fRep.RunFullCatchup(ctx, c.primaryID+":9000", sim.NewSimFS(sim.NewRand(9913)))
	if !errors.Is(err, cluster.ErrSnapshotUnsupported) {
		t.Fatalf("RunFullCatchup err = %v, want ErrSnapshotUnsupported", err)
	}
	waitUntil(t, 2*time.Second, "primary session closed after the follower abort", func() bool {
		return pRep.ActiveCatchupSessions() == 0
	})
	row, _ := c.coord.Table().Shard(c.shardID)
	if slices.Contains(row.InSync, c.followerID) {
		t.Fatal("follower is in InSync after a refused install")
	}
}

func TestCatchupRefusesSnapshotWithOtherEngineTag(t *testing.T) {
	ctx := context.Background()
	c := newSnapshotTestCluster(t)
	var pFake, fFake *fakeFileStore
	pStore, pRep := c.replica(t, c.primaryID, 9921, wireFakeFileStore(&pFake, "fake-files/1", []byte("extra")))
	_, fRep := c.replica(t, c.followerID, 9922, wireFakeFileStore(&fFake, "fake-files/2", nil))
	c.start(t, pRep, fRep)

	run1 := ulid.MustNew(1_700_000_000_101, nil)
	if _, _, err := pStore.Claim(ctx, "acct-1", "k1", run1, time.Hour); err != nil {
		t.Fatalf("Claim k1: %v", err)
	}

	err := fRep.RunFullCatchup(ctx, c.primaryID+":9000", sim.NewSimFS(sim.NewRand(9923)))
	if !errors.Is(err, cluster.ErrSnapshotEngineMismatch) {
		t.Fatalf("RunFullCatchup err = %v, want ErrSnapshotEngineMismatch", err)
	}
	for _, tag := range []string{"fake-files/1", "fake-files/2"} {
		if !strings.Contains(err.Error(), tag) {
			t.Fatalf("RunFullCatchup err = %q, want it to name tag %q", err, tag)
		}
	}
	fFake.mu.Lock()
	wipes := fFake.wipes
	fFake.mu.Unlock()
	if wipes != 0 {
		t.Fatalf("follower wiped its files %d times for a refused snapshot, want 0", wipes)
	}
	waitUntil(t, 2*time.Second, "primary unpinned after the follower abort", func() bool {
		pFake.mu.Lock()
		defer pFake.mu.Unlock()
		return pRep.ActiveCatchupSessions() == 0 && pFake.unpins == 1
	})
}

func TestCatchupFileSnapshotStoreFullTransfer(t *testing.T) {
	ctx := context.Background()
	c := newSnapshotTestCluster(t)
	extra := bytes.Repeat([]byte("0123456789abcdef-"), 5)
	var pFake, fFake *fakeFileStore
	pStore, pRep := c.replica(t, c.primaryID, 9931, wireFakeFileStore(&pFake, "fake-files/1", extra))
	fStore, fRep := c.replica(t, c.followerID, 9932, wireFakeFileStore(&fFake, "fake-files/1", nil))
	c.start(t, pRep, fRep)

	run1 := ulid.MustNew(1_700_000_000_101, nil)
	run2 := ulid.MustNew(1_700_000_000_102, nil)
	if _, _, err := pStore.Claim(ctx, "acct-1", "k1", run1, time.Hour); err != nil {
		t.Fatalf("Claim k1: %v", err)
	}
	if _, _, err := pStore.Claim(ctx, "acct-1", "k2", run2, time.Hour); err != nil {
		t.Fatalf("Claim k2: %v", err)
	}
	if err := pStore.TombstoneWithRunID(ctx, "acct-1", "k2", run2, c.clk.NowMS()+time.Hour.Milliseconds()); err != nil {
		t.Fatalf("TombstoneWithRunID k2: %v", err)
	}

	if err := fRep.RunFullCatchup(ctx, c.primaryID+":9000", sim.NewSimFS(sim.NewRand(9933))); err != nil {
		t.Fatalf("RunFullCatchup: %v", err)
	}
	waitUntil(t, 2*time.Second, "follower in InSync", func() bool {
		row, _ := c.coord.Table().Shard(c.shardID)
		return slices.Contains(row.InSync, c.followerID)
	})

	if id, st := fStore.Lookup("acct-1", "k1"); st != cluster.IdemClaimExists || id != run1 {
		t.Fatalf("follower k1 = (%v, %v), want (%v, Exists)", id, st, run1)
	}
	if _, st := fStore.Lookup("acct-1", "k2"); st != cluster.IdemClaimTombstone {
		t.Fatalf("follower k2 = %v, want Tombstone", st)
	}

	fFake.mu.Lock()
	installedExtra := fFake.installedExtra
	wipes, aborts := fFake.wipes, fFake.aborts
	fFake.mu.Unlock()
	if !bytes.Equal(installedExtra, extra) {
		t.Fatalf("follower extra.bin = %q, want %q", installedExtra, extra)
	}
	if wipes != 1 || aborts != 0 {
		t.Fatalf("follower wipes = %d, aborts = %d, want 1 and 0", wipes, aborts)
	}
	pFake.mu.Lock()
	unpins := pFake.unpins
	pFake.mu.Unlock()
	if unpins != 1 || pRep.ActiveCatchupSessions() != 0 {
		t.Fatalf("primary unpins = %d, sessions = %d, want 1 and 0", unpins, pRep.ActiveCatchupSessions())
	}
	if fRep.NeedsCatchup() {
		t.Fatal("follower needs catchup after a completed install")
	}

	// a write after the install replicates to the follower only if the
	// reset left the follower's WAL state equal to the primary's.
	run3 := ulid.MustNew(1_700_000_000_103, nil)
	if _, _, err := pStore.Claim(ctx, "acct-1", "k3", run3, time.Hour); err != nil {
		t.Fatalf("Claim k3: %v", err)
	}
	waitUntil(t, 2*time.Second, "k3 on the follower", func() bool {
		id, st := fStore.Lookup("acct-1", "k3")
		return st == cluster.IdemClaimExists && id == run3
	})
}

func TestCatchupStartRespCodecCarriesEngineTag(t *testing.T) {
	in := cluster.CatchupStartRespMsg{
		ShardID:   7,
		OK:        true,
		SessionID: 99,
		EngineTag: "fake-files/1",
		ColdBlocks: []cluster.CatchupBlockInfo{
			{
				Filename: fakeStateFile,
				Size:     12,
			},
		},
	}
	out, err := cluster.DecodeCatchupStartResp(cluster.EncodeCatchupStartResp(in))
	if err != nil {
		t.Fatalf("DecodeCatchupStartResp: %v", err)
	}
	if out.EngineTag != in.EngineTag || len(out.ColdBlocks) != 1 || out.ColdBlocks[0].Filename != fakeStateFile {
		t.Fatalf("decoded = %+v, want tag %q and one block", out, in.EngineTag)
	}
}
