package cluster

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// keepStore is one open shard in the cross-engine keep-data tests.
type keepStore struct {
	rt         *shard.Runtime
	coord      *wal.NodeWALCoordinator
	checkpoint func() error
	wipe       func() error
	close      func()
}

// keepEngine opens one shard kind on disks that survive a restart.
type keepEngine struct {
	open func(t *testing.T, walFS *sim.SimFS) keepStore
	// write adds records to an open shard. round is 0 below the checkpoint
	// and 1 above it.
	write func(t *testing.T, s keepStore, round int)
	// files returns the data on disk while the shard is closed.
	files func(t *testing.T) map[string]string
	// keepDir contains kept.json and wipe.started.
	keepDir func(t *testing.T) sys.FileStore
}

func pebbleRows(t *testing.T, dir string, fs vfs.FS) map[string]string {
	t.Helper()
	db, err := pebble.Open(dir, &pebble.Options{
		FS:       fs,
		ReadOnly: true,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	it, err := db.NewIter(nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, it.Close()) }()
	out := make(map[string]string)
	for it.First(); it.Valid(); it.Next() {
		out[string(it.Key())] = string(it.Value())
	}
	return out
}

func storeFiles(t *testing.T, fs sys.FileStore, keep func(name string) bool) map[string]string {
	t.Helper()
	names, err := fs.List()
	require.NoError(t, err)
	out := make(map[string]string)
	for _, name := range names {
		if !keep(name) {
			continue
		}
		f, err := fs.Open(name)
		require.NoError(t, err)
		size, err := f.Size()
		require.NoError(t, err)
		raw := make([]byte, size)
		if size > 0 {
			_, err = f.Pread(raw, 0)
			require.NoError(t, err)
		}
		require.NoError(t, f.Close())
		out[name] = string(raw)
	}
	return out
}

func keepEngines(t *testing.T) map[string]keepEngine {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	commitAll := func(commit func(uint64)) idemRecordHook {
		return func(_ context.Context, rec wal.Record) error {
			commit(rec.LSN)
			return nil
		}
	}

	kvH := newKVGroupConformHarness(t, kvBackendPebble, kvTestShard, clk, 9001)
	kvMetaFS := sim.NewSimFS(sim.NewRand(9004))
	var kv *KVGroup
	kvEngine := keepEngine{
		open: func(t *testing.T, walFS *sim.SimFS) keepStore {
			g, coord := openKVTestGroup(t, clk, walFS, kvH, func(c *KVGroupConfig) {
				c.CommitTracking = true
				c.StartFenced = true
				c.MetaFS = kvMetaFS
			})
			kv = g
			return keepStore{
				rt:         g.Runtime(),
				coord:      coord,
				checkpoint: g.ReclaimWAL,
				wipe:       g.WipeForInstall,
				close:      func() { closeKVGroupAndHarness(t, g, coord, kvH) },
			}
		},
		write: func(t *testing.T, _ keepStore, round int) {
			if round == 0 {
				kv.SetReplicationHook(commitAll(kv.SetCommittedLSN))
				kv.Unfence(1)
			}
			for i := range 4 {
				_, err := kv.Table().Set(t.Context(), kvstore.SetReq{
					Key:   kvTestKey(t, kvstore.KindValue, "ns", string(rune('a'+4*round+i))),
					Value: []byte("value"),
				})
				require.NoError(t, err)
			}
		},
		files: func(t *testing.T) map[string]string {
			entries, err := kvH.pebbleFS.List(kvH.pebbleDir)
			require.NoError(t, err)
			var dbDirs []string
			for _, name := range entries {
				if strings.HasPrefix(name, "db-") {
					dbDirs = append(dbDirs, name)
				}
			}
			require.Len(t, dbDirs, 1, "expected one pebblepool db-* directory in %v", entries)
			return pebbleRows(t, kvH.pebbleFS.PathJoin(kvH.pebbleDir, dbDirs[0]), kvH.pebbleFS)
		},
		keepDir: func(*testing.T) sys.FileStore { return kv.metaFS },
	}

	idemEngine := func(cfg func(*IdemStoreConfig), files func(*testing.T) map[string]string, keepDir sys.FileStore) keepEngine {
		var s *IdemStore
		return keepEngine{
			open: func(t *testing.T, walFS *sim.SimFS) keepStore {
				w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
				require.NoError(t, err)
				coord := wal.NewNodeWALCoordinator(w, clk)
				c := IdemStoreConfig{
					ShardID:        idemTestShard,
					Clock:          clk,
					WALCoord:       coord,
					DefaultTTL:     24 * time.Hour,
					CommitTracking: true,
					StartFenced:    true,
				}
				cfg(&c)
				s, err = NewIdemStore(c)
				require.NoError(t, err)
				store := s
				return keepStore{
					rt:         store.Runtime(),
					coord:      coord,
					checkpoint: store.ReclaimWAL,
					wipe:       store.FileSnapshotStore().WipeForInstall,
					close: func() {
						_ = store.Close()
						_ = coord.Close()
					},
				}
			},
			write: func(t *testing.T, _ keepStore, round int) {
				if round == 0 {
					s.SetReplicationHook(commitAll(s.SetCommittedLSN))
					s.Unfence(1)
				}
				for i := range 4 {
					_, _, err := s.Claim(t.Context(), "acct", string(rune('a'+4*round+i)), idemTestRun(4*round+i), time.Hour)
					require.NoError(t, err)
				}
			},
			files:   files,
			keepDir: func(*testing.T) sys.FileStore { return keepDir },
		}
	}
	snapFS := sim.NewSimFS(sim.NewRand(9002))
	pebbleDir := filepath.Join(t.TempDir(), "idem")
	pebbleKeep, err := sys.NewOSFileStore(pebbleDir + ".keep")
	require.NoError(t, err)

	coldFS := sim.NewSimFS(sim.NewRand(9003))
	coldFS.SetRequireAlignedIO(cold.PageSize)
	runKeepFS := sim.NewSimFS(sim.NewRand(9005))
	var run *engine.Engine
	runEngine := keepEngine{
		open: func(t *testing.T, walFS *sim.SimFS) keepStore {
			w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			coord := wal.NewNodeWALCoordinator(w, clk)
			run, err = engine.New(
				engine.WithClock(clk),
				engine.WithShardID(1),
				engine.WithArenaBytes(4<<20),
				engine.WithMaxRuns(256),
				engine.WithSharedWAL(coord),
				engine.WithCommitTracking(true),
				engine.WithStartFenced(true),
				engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
				engine.WithKeepFS(runKeepFS),
				engine.WithKeyTTL(24*time.Hour),
			)
			require.NoError(t, err)
			eng := run
			return keepStore{
				rt:         eng.Runtime(),
				coord:      coord,
				checkpoint: func() error { return eng.ReclaimWALContext(context.Background()) },
				wipe:       eng.WipeColdAndAuxForInstall,
				close: func() {
					_ = eng.Close()
					_ = coord.Close()
				},
			}
		},
		write: func(t *testing.T, _ keepStore, round int) {
			if round == 0 {
				run.SetReplicationHook(commitAll(run.SetCommittedLSN))
				run.Unfence(1)
			}
			for i := range 4 {
				id := ulid.MustNew(uint64(1_766_000_000_000+4*round+i), nil)
				_, err := run.CreateRecord(t.Context(), record.CreateRecordReq{
					ID:     id,
					Meta:   record.RecordMeta{ID: id},
					Events: [][]byte{[]byte(`{"name":"test/event","data":{}}`)},
				})
				require.NoError(t, err)
				if round == 0 {
					require.NoError(t, run.FlushRun(id))
				}
			}
		},
		files: func(t *testing.T) map[string]string {
			return storeFiles(t, coldFS, func(name string) bool {
				return !isKeepFile(name)
			})
		},
		keepDir: func(*testing.T) sys.FileStore { return runKeepFS },
	}

	return map[string]keepEngine{
		"kv":  kvEngine,
		"run": runEngine,
		"idem snapshot file": idemEngine(
			func(c *IdemStoreConfig) { c.SnapFS = snapFS },
			func(t *testing.T) map[string]string {
				return storeFiles(t, snapFS, func(name string) bool { return name == idemSnapFilename })
			},
			snapFS,
		),
		"idem pebble": idemEngine(
			func(c *IdemStoreConfig) { c.PebbleDir, c.KeepFS = pebbleDir, pebbleKeep },
			func(t *testing.T) map[string]string { return pebbleRows(t, pebbleDir, vfs.Default) },
			pebbleKeep,
		),
	}
}

func isKeepFile(name string) bool {
	switch name {
	case "kept.json", "wipe.started", "install.inprogress", "quarantine.inprogress":
		return true
	}
	return len(name) > 3 && name[:3] == "wal"
}

// Each shard kind must keep its files and its WAL records when recovery finds
// a gap, and must delete them only after an install starts.
func TestShardKindsKeepDataUntilInstall(t *testing.T) {
	for name, e := range keepEngines(t) {
		t.Run(name, func(t *testing.T) {
			walFS := sim.NewSimFS(sim.NewRand(9100))
			s := e.open(t, walFS)
			id := s.rt.ShardID()
			e.write(t, s, 0)
			require.NoError(t, s.checkpoint())
			ckpt := s.rt.CheckpointLSN()
			require.NotZero(t, ckpt)
			e.write(t, s, 1)
			_, durable, _, _ := s.rt.WALState()
			require.Greater(t, durable, ckpt+2)
			s.coord.ResetShardCheckpoint(id, ckpt+3)
			require.NoError(t, s.coord.PersistCheckpoints())
			s.close()
			files := e.files(t)
			require.NotEmpty(t, files)

			for range 2 {
				s = e.open(t, walFS)
				require.True(t, s.rt.NeedsCatchup())
				kept := s.rt.KeptData()
				require.NotNil(t, kept)
				require.Equal(t, ckpt, kept.CheckpointLSN)
				require.Equal(t, durable, kept.DurableLSN)
				require.Equal(t, uint64(1), kept.LastTerm)
				require.NotZero(t, kept.FirstWALLSN)
				require.False(t, s.rt.WALRegistered(), "the shard still uses space in the shared WAL")
				kf, kErr := e.keepDir(t).Open("kept.json")
				require.NoError(t, kErr)
				ksz, szErr := kf.Size()
				require.NoError(t, szErr)
				require.NoError(t, kf.Close())
				require.Zero(t, ksz%4096, "kept.json must be 4 KiB-aligned for O_DIRECT filesystems")
				s.close()
				require.Equal(t, files, e.files(t), "the shard lost local data")
			}

			s = e.open(t, walFS)
			require.NoError(t, s.wipe())
			require.Nil(t, s.rt.KeptData())
			s.close()
			started, err := installmarker.HasNamed(e.keepDir(t), "wipe.started")
			require.NoError(t, err)
			require.True(t, started, "a restart would keep the files of a partial install")
			s = e.open(t, walFS)
			require.True(t, s.rt.NeedsCatchup())
			require.Nil(t, s.rt.KeptData())
			s.close()
		})
	}
}

type failWipeSnapshotStore struct {
	FileSnapshotStore
	err error
}

func (f failWipeSnapshotStore) WipeForInstall() error {
	return f.err
}

// Regression test for P2-1: if WipeForInstall fails BEFORE beginWipe clears
// Runtime.KeptData(), Replica.HasLocalData() must NOT stick at false.
func TestReplicaHasLocalDataPreservedWhenWipeForInstallFailsBeforeBeginWipe(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9201))
	snapFS := sim.NewSimFS(sim.NewRand(9202))
	catchupFS := sim.NewSimFS(sim.NewRand(9203))

	// Create an IdemStore with a checkpointed snapshot, then reopen with an empty
	// WAL so recovery enters NeedsCatchup with KeptData != nil.
	f1, coord1 := quarantineFollower(t, clk, walFS, snapFS)
	require.NoError(t, f1.Close())
	require.NoError(t, coord1.Close())

	emptyWALFS := sim.NewSimFS(sim.NewRand(9204))
	idem, coord := openIdemFollower(t, clk, emptyWALFS, snapFS)
	defer func() {
		_ = idem.Close()
		_ = coord.Close()
	}()
	require.NotNil(t, idem.Runtime().KeptData())

	tr := NewMemTransport(clk)
	const primaryAddr = "primary:9000"
	const followerAddr = "follower:9000"
	tr.Register(primaryAddr, func(_ context.Context, msgType uint8, payload []byte) (uint8, []byte, error) {
		switch msgType {
		case MsgCatchupStartReq:
			req, err := DecodeCatchupStartReq(payload)
			require.NoError(t, err)
			return MsgCatchupStartResp, EncodeCatchupStartResp(CatchupStartRespMsg{
				ShardID:   req.ShardID,
				OK:        true,
				SessionID: req.SessionID,
				Term:      req.Term,
				SnapLSN:   10,
				EngineTag: idem.FileSnapshotStore().SnapshotEngineTag(),
			}), nil
		case MsgCatchupDoneReq:
			return MsgCatchupDoneResp, EncodeCatchupDoneResp(CatchupDoneRespMsg{OK: true}), nil
		default:
			return 0, nil, errors.New("unexpected rpc")
		}
	})

	rep, err := NewReplica(ReplicaConfig{
		ShardID:   idemTestShard,
		Kind:      ShardKindIdem,
		NodeID:    "f1",
		BootID:    "boot-f1",
		SelfAddr:  followerAddr,
		Clock:     clk,
		WALCoord:  coord,
		Transport: tr,
		IdemStore: idem,
		CatchupFSFactory: func() (sys.FileStore, error) {
			return catchupFS, nil
		},
	})
	require.NoError(t, err)
	defer rep.Stop()

	// Wrap rep.snap so WipeForInstall fails BEFORE beginWipe touches kept.json.
	rep.snap = failWipeSnapshotStore{
		FileSnapshotStore: rep.snap,
		err:               errors.New("simulated pre-beginWipe install marker error"),
	}
	require.NoError(t, rep.ApplyTable(t.Context(), &Table{
		Version: 1,
		Shards: map[uint32]ShardRow{
			idemTestShard: {
				ShardID:  idemTestShard,
				Kind:     ShardKindIdem,
				Epoch:    1,
				Term:     2,
				Primary:  "p1",
				Replicas: []string{"p1", "f1"},
				InSync:   []string{"p1"},
			},
		},
		Nodes: map[string]NodeRow{
			"p1": {ID: "p1", Addr: primaryAddr},
			"f1": {ID: "f1", Addr: followerAddr},
		},
	}))

	require.True(t, rep.HasLocalData(), "kept-data replica must report HasLocalData=true before catchup")
	err = rep.RunCatchup(t.Context(), primaryAddr, catchupFS)
	require.ErrorContains(t, err, "simulated pre-beginWipe install marker error")
	require.NotNil(t, idem.Runtime().KeptData(), "KeptData must still be intact")
	require.True(t, rep.HasLocalData(), "HasLocalData must be restored to true when WipeForInstall fails before beginWipe")
}

// Regression test for P2-3: in-memory Pebble Idem nodes wire an in-memory SimFS
// KeepFS, and idemMarkerEngine.KeepLocal clears markedStartup and sweepCursor.
func TestInMemoryPebbleIdemNodeHasKeepFSAndKeepLocalClearsState(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9301))
	pebbleFS := vfs.NewMem()
	coord := NewMemCoordinator(clk)
	tr := NewMemTransport(clk)
	defer coord.Close()

	node, err := NewNode(NodeConfig{
		NodeID:       "n1",
		Addr:         "n1:9000",
		BootID:       "boot-n1",
		Clock:        clk,
		WALFS:        walFS,
		Coordinator:  coord,
		Transport:    tr,
		IdemPebbleFS: pebbleFS,
		KeyTTL:       24 * time.Hour,
	})
	require.NoError(t, err)
	defer node.Close()

	_, err = coord.Propose(t.Context(), Command{
		Type:          CmdInit,
		RF:            1,
		NumIdemShards: 1,
		Nodes: []NodeRow{{
			ID:     "n1",
			Addr:   "n1:9000",
			BootID: "boot-n1",
			Voter:  true,
		}},
		LeaseTTLMS: 5000,
		MaxDriftMS: 50,
	})
	require.NoError(t, err)

	tbl := coord.Table()
	require.Len(t, tbl.IdemShardIDs, 1)
	sid := tbl.IdemShardIDs[0]
	require.NoError(t, node.ReconcileTable(t.Context(), tbl))

	node.mu.RLock()
	ms := node.replicas[sid]
	node.mu.RUnlock()
	require.NotNil(t, ms)
	require.NotNil(t, ms.idem)
	require.True(t, ms.idemPebble)
	require.NotNil(t, ms.idem.keepFS, "in-memory Pebble Idem node must wire a non-nil KeepFS")

	// Verify KeepLocal clears both markedStartup and p.sweepCursor.
	eng := &idemMarkerEngine{idemShardEngine: &idemShardEngine{store: ms.idem}}
	eng.mu.Lock()
	eng.markedStartup = true
	eng.mu.Unlock()
	ms.idem.pebble.writeMu.Lock()
	ms.idem.pebble.sweepCursor = []byte("cursor-key")
	ms.idem.pebble.writeMu.Unlock()

	require.NoError(t, eng.KeepLocal())

	eng.mu.Lock()
	marked := eng.markedStartup
	eng.mu.Unlock()
	require.False(t, marked, "KeepLocal must clear markedStartup")

	ms.idem.pebble.writeMu.Lock()
	cursor := ms.idem.pebble.sweepCursor
	ms.idem.pebble.writeMu.Unlock()
	require.Nil(t, cursor, "KeepLocal must clear pebble sweepCursor")
}

// Regression test for typed-nil sys.FileStore defense-in-depth in cluster/
// constructors and KeepFS() implementations.
func TestTypedNilFileStoreNormalizedInKeepFS(t *testing.T) {
	var typedNilFS *sim.SimFS
	var ifaceFS sys.FileStore = typedNilFS
	require.True(t, ifaceFS != nil, "sanity: typed-nil interface is non-nil before normalization")
	require.True(t, normalizeFileStore(ifaceFS) == nil, "normalizeFileStore must collapse typed-nil to untyped nil")

	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9401))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()

	// IdemStore with typed-nil SnapFS and KeepFS must normalize to untyped nil.
	idem, err := NewIdemStore(IdemStoreConfig{
		ShardID:    91,
		Clock:      clk,
		WALCoord:   coord,
		SnapFS:     typedNilFS,
		KeepFS:     typedNilFS,
		DefaultTTL: time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = idem.Close() }()
	require.True(t, idem.snapFS == nil)
	require.True(t, idem.keepFS == nil)
	mEng := &idemMarkerEngine{idemShardEngine: &idemShardEngine{store: idem}}
	require.True(t, mEng.KeepFS() == nil)

	// KVGroup with typed-nil MetaFS must normalize to untyped nil.
	kvMemPool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
	require.NoError(t, err)
	defer func() { _ = kvMemPool.Close() }()
	kvg, err := OpenKVGroup(KVGroupConfig{
		GroupID: 92,
		NodeID:  "n1",
		Clock:   clk,
		WAL:     w,
		MemDB:   kvMemPool.DBForGroup(92),
		MetaFS:  typedNilFS,
	})
	require.NoError(t, err)
	defer func() { _ = kvg.Close() }()
	require.True(t, kvg.metaFS == nil)
	require.True(t, kvg.engAdapter.KeepFS() == nil)

	// QueueGroup with typed-nil MetaFS must normalize to untyped nil.
	qMemPool, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
	require.NoError(t, err)
	defer func() { _ = qMemPool.Close() }()
	qg, err := OpenQueueGroup(QueueGroupConfig{
		GroupID:    93,
		NodeID:     "n1",
		Clock:      clk,
		WAL:        w,
		MemDB:      qMemPool.DBForGroup(93),
		ColdLogDir: t.TempDir(),
		MetaFS:     typedNilFS,
	})
	require.NoError(t, err)
	defer func() { _ = qg.Close() }()
	require.True(t, qg.metaFS == nil)
	require.True(t, qg.engAdapter.KeepFS() == nil)
}

type hookWipeSnapshotStore struct {
	FileSnapshotStore
	onWipe func() error
}

func (h hookWipeSnapshotStore) WipeForInstall() error {
	return h.onWipe()
}

// Regression test for P2-A: a live follower (KeptData() == nil, local data still
// intact) whose WipeForInstall fails BEFORE writing wipe.started / destroying
// local data must reset localDataWiped=false so HasLocalData() stays true and
// never falsely bypasses the A2 concurrent-wipe limit. Conversely, if a failure
// occurs AFTER wipe.started is written, HasLocalData() must remain false.
func TestReplicaHasLocalDataPreservedWhenLiveReplicaWipeFailsBeforeDestruction(t *testing.T) {
	setupLiveFollower := func(t *testing.T, seed uint64) (*Replica, *IdemStore, sys.FileStore, string, sys.FileStore) {
		t.Helper()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(seed))
		snapFS := sim.NewSimFS(sim.NewRand(seed + 1))
		catchupFS := sim.NewSimFS(sim.NewRand(seed + 2))

		idem, coord := quarantineFollower(t, clk, walFS, snapFS)
		t.Cleanup(func() {
			_ = idem.Close()
			_ = coord.Close()
		})
		require.Nil(t, idem.Runtime().KeptData(), "live follower must not be in kept state")
		require.Greater(t, idem.AppliedLSN(), uint64(0), "live follower must hold applied data")

		tr := NewMemTransport(clk)
		const primaryAddr = "primary:9000"
		const followerAddr = "follower:9000"
		tr.Register(primaryAddr, func(_ context.Context, msgType uint8, payload []byte) (uint8, []byte, error) {
			switch msgType {
			case MsgCatchupStartReq:
				req, err := DecodeCatchupStartReq(payload)
				require.NoError(t, err)
				return MsgCatchupStartResp, EncodeCatchupStartResp(CatchupStartRespMsg{
					ShardID:   req.ShardID,
					OK:        true,
					SessionID: req.SessionID,
					Term:      req.Term,
					SnapLSN:   10,
					EngineTag: idem.FileSnapshotStore().SnapshotEngineTag(),
				}), nil
			case MsgCatchupDoneReq:
				return MsgCatchupDoneResp, EncodeCatchupDoneResp(CatchupDoneRespMsg{OK: true}), nil
			default:
				return 0, nil, errors.New("unexpected rpc")
			}
		})

		rep, err := NewReplica(ReplicaConfig{
			ShardID:   idemTestShard,
			Kind:      ShardKindIdem,
			NodeID:    "f1",
			BootID:    "boot-f1",
			SelfAddr:  followerAddr,
			Clock:     clk,
			WALCoord:  coord,
			Transport: tr,
			IdemStore: idem,
			CatchupFSFactory: func() (sys.FileStore, error) {
				return catchupFS, nil
			},
		})
		require.NoError(t, err)
		t.Cleanup(rep.Stop)

		require.NoError(t, rep.ApplyTable(t.Context(), &Table{
			Version: 1,
			Shards: map[uint32]ShardRow{
				idemTestShard: {
					ShardID:  idemTestShard,
					Kind:     ShardKindIdem,
					Epoch:    1,
					Term:     2,
					Primary:  "p1",
					Replicas: []string{"p1", "f1"},
					InSync:   []string{"p1"},
				},
			},
			Nodes: map[string]NodeRow{
				"p1": {ID: "p1", Addr: primaryAddr},
				"f1": {ID: "f1", Addr: followerAddr},
			},
		}))
		require.True(t, rep.HasLocalData(), "live follower must report HasLocalData=true before catchup")
		return rep, idem, snapFS, primaryAddr, catchupFS
	}

	t.Run("fail_before_wipe_preserves_has_local_data", func(t *testing.T) {
		rep, _, _, primaryAddr, catchupFS := setupLiveFollower(t, 9501)
		rep.snap = failWipeSnapshotStore{
			FileSnapshotStore: rep.snap,
			err:               errors.New("simulated WriteInstallMarker failure before wipe"),
		}
		err := rep.RunFullCatchup(t.Context(), primaryAddr, catchupFS)
		require.ErrorContains(t, err, "simulated WriteInstallMarker failure before wipe")
		require.True(t, rep.HasLocalData(), "live follower must restore HasLocalData=true when WipeForInstall fails before wipe begins")
	})

	t.Run("fail_after_wipe_started_keeps_has_local_data_false", func(t *testing.T) {
		rep, _, snapFS, primaryAddr, catchupFS := setupLiveFollower(t, 9511)
		rep.snap = hookWipeSnapshotStore{
			FileSnapshotStore: rep.snap,
			onWipe: func() error {
				if err := installmarker.WriteNamed(snapFS, "wipe.started"); err != nil {
					return err
				}
				return errors.New("simulated failure after wipe.started written")
			},
		}
		err := rep.RunFullCatchup(t.Context(), primaryAddr, catchupFS)
		require.ErrorContains(t, err, "simulated failure after wipe.started written")
		require.False(t, rep.HasLocalData(), "follower must keep HasLocalData=false once wipe.started has been written")
	})

	t.Run("second_failed_wipe_never_clears_prior_localDataWiped", func(t *testing.T) {
		rep, _, _, primaryAddr, catchupFS := setupLiveFollower(t, 9521)
		// Simulate a prior attempt that already set localDataWiped=true (e.g.
		// partial WipeLocal failure before zeroing watermarks). A subsequent
		// failed WipeForInstall must never flip localDataWiped back to false.
		rep.setLocalDataWiped(true)
		require.False(t, rep.HasLocalData())
		rep.snap = failWipeSnapshotStore{
			FileSnapshotStore: rep.snap,
			err:               errors.New("simulated second failure before wipe"),
		}
		err := rep.RunFullCatchup(t.Context(), primaryAddr, catchupFS)
		require.ErrorContains(t, err, "simulated second failure before wipe")
		require.False(t, rep.HasLocalData(), "prior localDataWiped=true must stay latched across subsequent failed wipe retries")
	})
}

// TestForceElectEmptySnapshotResetAllEngines verifies P0-1 & P2-B across all
// non-QueueGroup FileSnapshotStore backends (idem pebble, idem snapshot file,
// KVGroup, and runEngineSnapshot): WipeForInstall -> stageEmptySnapshotForReset
// -> ResetFromSnapshot(0, 0, 0) must finalize every staged file and succeed.
func TestForceElectEmptySnapshotResetAllEngines(t *testing.T) {
	commitAll := func(commit func(uint64)) idemRecordHook {
		return func(_ context.Context, rec wal.Record) error {
			commit(rec.LSN)
			return nil
		}
	}
	t.Run("idem_pebble", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(9601))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		t.Cleanup(func() { _ = coord.Close() })

		pebbleDir := filepath.Join(t.TempDir(), "idem-pebble")
		keepFS := sim.NewSimFS(sim.NewRand(9602))
		idem, err := NewIdemStore(IdemStoreConfig{
			ShardID:        1,
			Clock:          clk,
			WALCoord:       coord,
			DefaultTTL:     24 * time.Hour,
			CommitTracking: true,
			StartFenced:    true,
			PebbleDir:      pebbleDir,
			KeepFS:         keepFS,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = idem.Close() })
		idem.SetReplicationHook(commitAll(idem.SetCommittedLSN))
		idem.Unfence(1)
		_, _, err = idem.Claim(t.Context(), "acct", "idem-pebble-k1", idemTestRun(1), time.Hour)
		require.NoError(t, err)
		require.NoError(t, idem.ReclaimWAL())

		snap := idem.FileSnapshotStore()
		stager, ok := snap.(emptySnapshotResetStager)
		require.True(t, ok, "idem pebble FileSnapshotStore must implement emptySnapshotResetStager")
		require.NoError(t, snap.WipeForInstall())
		require.NoError(t, stager.stageEmptySnapshotForReset())
		require.NoError(t, snap.ResetFromSnapshot(0, 0, 0))
		require.False(t, idem.NeedsCatchup())
		idem.Unfence(2)
		_, status, err := idem.Claim(t.Context(), "acct", "idem-pebble-k2", idemTestRun(2), time.Hour)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, status)
	})

	t.Run("idem_mem", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(9611))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		t.Cleanup(func() { _ = coord.Close() })

		snapFS := sim.NewSimFS(sim.NewRand(9612))
		idem, err := NewIdemStore(IdemStoreConfig{
			ShardID:        2,
			Clock:          clk,
			WALCoord:       coord,
			DefaultTTL:     24 * time.Hour,
			CommitTracking: true,
			StartFenced:    true,
			SnapFS:         snapFS,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = idem.Close() })
		idem.SetReplicationHook(commitAll(idem.SetCommittedLSN))
		idem.Unfence(1)
		_, _, err = idem.Claim(t.Context(), "acct", "idem-mem-k1", idemTestRun(3), time.Hour)
		require.NoError(t, err)
		require.NoError(t, idem.ReclaimWAL())

		snap := idem.FileSnapshotStore()
		stager, ok := snap.(emptySnapshotResetStager)
		require.True(t, ok)
		require.NoError(t, snap.WipeForInstall())
		require.NoError(t, stager.stageEmptySnapshotForReset())
		require.NoError(t, snap.ResetFromSnapshot(0, 0, 0))
		require.False(t, idem.NeedsCatchup())
	})

	t.Run("kv_group", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(9621))
		kvH := newKVGroupConformHarness(t, kvBackendPebble, kvTestShard, clk, 9622)
		metaFS := sim.NewSimFS(sim.NewRand(9623))
		kvg, coord := openKVTestGroup(t, clk, walFS, kvH, func(c *KVGroupConfig) {
			c.CommitTracking = true
			c.StartFenced = true
			c.MetaFS = metaFS
		})
		t.Cleanup(func() { closeKVGroupAndHarness(t, kvg, coord, kvH) })

		stager, ok := FileSnapshotStore(kvg).(emptySnapshotResetStager)
		require.True(t, ok)
		require.NoError(t, kvg.WipeForInstall())
		require.NoError(t, stager.stageEmptySnapshotForReset())
		require.NoError(t, kvg.ResetFromSnapshot(0, 0, 0))
		require.False(t, kvg.NeedsCatchup())
	})

	t.Run("run_engine", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(9631))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		t.Cleanup(func() { _ = coord.Close() })

		coldFS := sim.NewSimFS(sim.NewRand(9632))
		coldFS.SetRequireAlignedIO(cold.PageSize)
		keepFS := sim.NewSimFS(sim.NewRand(9633))
		eng, err := engine.New(
			engine.WithClock(clk),
			engine.WithShardID(4),
			engine.WithArenaBytes(4<<20),
			engine.WithMaxRuns(256),
			engine.WithSharedWAL(coord),
			engine.WithCommitTracking(true),
			engine.WithStartFenced(true),
			engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
			engine.WithKeepFS(keepFS),
			engine.WithKeyTTL(24*time.Hour),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = eng.Close() })

		snap := NewRunEngineSnapshot(eng)
		stager, ok := snap.(emptySnapshotResetStager)
		require.True(t, ok)
		require.NoError(t, snap.WipeForInstall())
		require.NoError(t, stager.stageEmptySnapshotForReset())
		require.NoError(t, snap.ResetFromSnapshot(0, 0, 0))
		require.False(t, eng.NeedsCatchup())
	})
}
