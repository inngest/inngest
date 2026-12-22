package wal

import (
	"encoding/binary"
	"hash/crc32"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

func openTestStripes(t *testing.T, fs sys.FileStore, k int) ([]*WAL, *StripeLayout) {
	t.Helper()
	logs, layout, err := OpenStripes(fs, k, WithPerShardLSN(true), WithSegmentBytes(4096))
	require.NoError(t, err)
	t.Cleanup(func() { _ = layout.Close() })
	return logs, layout
}

func appendStripeRecord(t *testing.T, w *WAL, id uint32) {
	t.Helper()
	_, err := w.AppendSync(Record{Type: RecSaveStep, ShardID: id, Term: 1, Payload: []byte("stripe")})
	require.NoError(t, err)
}

func TestStripeLegacy(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(231))
	for _, k := range []int{-1, MaxStripes + 1} {
		_, _, err := OpenStripes(fs, k)
		require.Error(t, err)
	}
	w, err := Open(fs, WithPerShardLSN(true))
	require.NoError(t, err)
	appendStripeRecord(t, w, 17)
	require.NoError(t, w.Close())
	for _, k := range []int{0, 1} {
		logs, l := openTestStripes(t, fs, k)
		require.Same(t, fs, logs[0].FileStore())
		require.NoError(t, l.Bind(17))
		require.Equal(t, 0, l.Stripe(17))
		require.Equal(t, uint64(1), logs[0].ShardDurableLSN(17))
		require.NoError(t, l.Close())
	}
	_, _, err = OpenStripes(fs, 2)
	require.ErrorIs(t, err, ErrCorruptSegment)
	names, err := fs.List()
	require.NoError(t, err)
	require.ElementsMatch(t, []string{lockName, segmentFilename(1)}, names)
}

func TestStripeRestart(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(233))
	fs.SetCapacityLimit(1 << 20)
	logs, l := openTestStripes(t, fs, 4)
	_, err := Open(fs)
	require.ErrorIs(t, err, sys.ErrLocked)
	_, _, err = OpenStripes(fs, 8)
	require.ErrorIs(t, err, sys.ErrLocked)
	var wg sync.WaitGroup
	for id := uint32(1); id <= 16; id++ {
		wg.Go(func() {
			if err := l.Bind(id); err != nil {
				t.Errorf("bind %d: %v", id, err)
			}
		})
	}
	wg.Wait()
	for id := uint32(1); id <= 16; id++ {
		w := logs[l.Stripe(id)]
		appendStripeRecord(t, w, id)
		require.NoError(t, w.PersistCommittedLSN(id, 1))
		_, total, ok := w.DiskSpace()
		require.True(t, ok)
		require.Equal(t, uint64(1<<20), total)
	}
	fs.Crash(sim.PowerLossReorderSubset)
	_, err = Open(fs)
	require.ErrorIs(t, err, ErrCorruptSegment)
	for _, k := range []int{1, 2, 8} {
		_, _, err = OpenStripes(fs, k)
		require.ErrorIs(t, err, ErrCorruptSegment)
	}
	reopened, l2 := openTestStripes(t, fs, 4)
	stats := fs.Stats()
	for id := uint32(1); id <= 16; id++ {
		require.Equal(t, l.Stripe(id), l2.Stripe(id))
		require.NoError(t, l2.Bind(id))
		for i, w := range reopened {
			want := uint64(0)
			if i == l2.Stripe(id) {
				want = 1
			}
			require.Equal(t, want, w.ShardDurableLSN(id))
			require.Equal(t, want, w.PersistedCommittedLSN(id))
		}
	}
	require.Equal(t, stats.BytesWritten, fs.Stats().BytesWritten)
	require.NoError(t, l2.Close())
	require.ErrorIs(t, l2.Bind(20), ErrWALClosed)
	require.Zero(t, fs.Stats().OpenHandles)
}

func TestStripeBalanced(t *testing.T) {
	for k := 1; k <= MaxStripes; k++ {
		l := StripeLayout{count: k}
		for block := range 4 {
			seen := make(map[int]bool)
			for offset := range k {
				seen[l.Stripe(uint32(1+k*block+offset))] = true
			}
			require.Len(t, seen, k)
		}
		seen := make(map[int]bool)
		for block := range k {
			seen[l.Stripe(uint32(1+k*block))] = true
		}
		require.Len(t, seen, k)
	}
}

func TestStripeRejectDamage(t *testing.T) {
	for _, tc := range []string{"manifest missing", "manifest short", "bad CRC", "bad mapping", "missing segment", "unbound", "misplaced", "legacy segment", "unexpected stripe", "legacy stripe"} {
		t.Run(tc, func(t *testing.T) {
			fs := sim.NewSimFS(sim.NewRand(234))
			logs, l := openTestStripes(t, fs, 2)
			require.NoError(t, l.Bind(1))
			appendStripeRecord(t, logs[0], 1)
			require.NoError(t, logs[0].PersistCommittedLSN(1, 1))
			switch tc {
			case "unbound":
				appendStripeRecord(t, logs[1], 2)
			case "misplaced":
				appendStripeRecord(t, logs[1], 1)
			}
			require.NoError(t, l.Close())
			switch tc {
			case "manifest missing":
				require.NoError(t, fs.Remove(stripeManifest))
			case "manifest short", "bad mapping":
				f, err := fs.Open(stripeManifest)
				require.NoError(t, err)
				if tc == "manifest short" {
					require.NoError(t, f.Truncate(15))
				} else {
					buf := make([]byte, 24)
					_, err := readFullAt(f, buf, 0)
					require.NoError(t, err)
					binary.LittleEndian.PutUint32(buf[16:], 1)
					binary.LittleEndian.PutUint32(buf[20:], crc32.Checksum(buf[:20], crc32cTable))
					_, err = f.Pwrite(buf, 0)
					require.NoError(t, err)
				}
				require.NoError(t, f.Close())
			case "bad CRC":
				fs.InjectBitRot(stripeManifest, 12, 1)
			case "missing segment":
				require.NoError(t, fs.Remove(stripePrefix(0)+segmentFilename(1)))
			case "legacy segment", "unexpected stripe", "legacy stripe":
				name := map[string]string{"legacy segment": segmentFilename(1), "unexpected stripe": stripePrefix(2) + segmentFilename(1), "legacy stripe": "wal-s1-1.seg"}[tc]
				f, err := fs.Open(name)
				require.NoError(t, err)
				require.NoError(t, f.Close())
			}
			for range 2 {
				_, _, err := OpenStripes(fs, 2, WithPerShardLSN(true))
				require.ErrorIs(t, err, ErrCorruptSegment)
				require.Zero(t, fs.Stats().OpenHandles)
			}
		})
	}
}

func TestStripeLocalHalt(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(235))
	logs, l := openTestStripes(t, fs, 2)
	require.NoError(t, l.Bind(1))
	require.NoError(t, l.Bind(2))
	fs.InjectWriteError(sim.ErrInjectedIO, 1)
	_, err := logs[0].AppendSync(Record{Type: RecSaveStep, ShardID: 1, Term: 1})
	require.ErrorIs(t, err, ErrWALHalted)
	require.True(t, logs[0].Halted())
	appendStripeRecord(t, logs[1], 2)
	require.False(t, logs[1].Halted())
	fs.Crash(sim.PowerLossDropAll)
	reopened, _ := openTestStripes(t, fs, 2)
	require.Zero(t, reopened[0].ShardDurableLSN(1))
	require.Equal(t, uint64(1), reopened[1].ShardDurableLSN(2))
}

type stripeFaultStore struct {
	*sim.SimFS
	failRename, failDirSync bool
}

func (s *stripeFaultStore) Rename(from, to string) error {
	if s.failRename && to == stripeManifest {
		return sim.ErrInjectedIO
	}
	return s.SimFS.Rename(from, to)
}

func (s *stripeFaultStore) SyncDir() error {
	if s.failDirSync {
		return sim.ErrInjectedIO
	}
	return s.SimFS.SyncDir()
}

func TestStripeBindFailure(t *testing.T) {
	for _, fault := range []string{"write", "file sync", "rename", "directory sync"} {
		t.Run(fault, func(t *testing.T) {
			fs := &stripeFaultStore{SimFS: sim.NewSimFS(sim.NewRand(236))}
			logs, l := openTestStripes(t, fs, 2)
			require.NoError(t, l.Bind(1))
			appendStripeRecord(t, logs[0], 1)
			switch fault {
			case "write":
				fs.InjectWriteError(sim.ErrInjectedIO, 1)
			case "file sync":
				fs.InjectSyncError(sim.ErrInjectedIO, 1)
			case "rename":
				fs.failRename = true
			case "directory sync":
				fs.failDirSync = true
			}
			require.ErrorIs(t, l.Bind(2), sim.ErrInjectedIO)
			require.NotContains(t, l.bound, uint32(2))
			require.NoError(t, l.Bind(1))
			fs.failRename, fs.failDirSync = false, false
			fs.Crash(sim.PowerLossDropAll)
			reopened, l2 := openTestStripes(t, fs, 2)
			require.Equal(t, uint64(1), reopened[0].ShardDurableLSN(1))
			require.NotContains(t, l2.bound, uint32(2))
			require.NoError(t, l2.Bind(2))
			appendStripeRecord(t, reopened[1], 2)
			fs.Crash(sim.PowerLossDropAll)
			afterRetry, _ := openTestStripes(t, fs, 2)
			require.Equal(t, uint64(1), afterRetry[1].ShardDurableLSN(2))
		})
	}
}

func TestStripeReclaim(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(237))
	logs, l := openTestStripes(t, fs, 2)
	for i, w := range logs {
		id := uint32(i + 1)
		require.NoError(t, l.Bind(id))
		appendStripeRecord(t, w, id)
		require.NoError(t, w.SealActiveSegment())
		require.NoError(t, w.SetCheckpoint(id, 2))
	}
	n, err := logs[0].Reclaim(func(uint32) uint64 { return 2 }, 0)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	fs.Crash(sim.PowerLossDropAll)
	reopened, _ := openTestStripes(t, fs, 2)
	require.Equal(t, 1, reopened[0].Stats().Segments)
	require.Equal(t, 2, reopened[1].Stats().Segments)
	for i, w := range reopened {
		id := uint32(i + 1)
		require.Equal(t, uint64(2), w.Checkpoint(id))
		appendStripeRecord(t, w, id)
		require.Equal(t, uint64(2), w.ShardDurableLSN(id))
	}
}

func TestStripeIncompleteInitialization(t *testing.T) {
	fs := &stripeFaultStore{SimFS: sim.NewSimFS(sim.NewRand(238)), failRename: true}
	_, _, err := OpenStripes(fs, 2)
	require.ErrorIs(t, err, sim.ErrInjectedIO)
	require.Zero(t, fs.Stats().OpenHandles)
	fs.Crash(sim.PowerLossDropAll)
	fs.failRename = false
	// Single-stripe Open still rejects a directory with striped segment files.
	_, err = Open(fs)
	require.ErrorIs(t, err, ErrCorruptSegment)
	// OpenStripes recovers cleanly from a crash during fresh initialization
	// when all pre-existing files are empty initial segments and/or wal-stripes.tmp.
	logs, l, err := OpenStripes(fs, 2, WithPerShardLSN(true))
	require.NoError(t, err)
	require.NoError(t, l.Bind(1))
	appendStripeRecord(t, logs[0], 1)
	require.NoError(t, l.Close())
	_, err = Open(fs)
	require.ErrorIs(t, err, ErrCorruptSegment)
}

func TestStripeOSRestart(t *testing.T) {
	fs, err := sys.NewOSFileStore(t.TempDir())
	require.NoError(t, err)
	logs, l := openTestStripes(t, fs, 3)
	require.NoError(t, l.Bind(3))
	appendStripeRecord(t, logs[2], 3)
	require.NoError(t, l.Close())
	reopened, _ := openTestStripes(t, fs, 3)
	require.Equal(t, uint64(1), reopened[2].ShardDurableLSN(3))
}

func TestStripePersistedRouting(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(239))
	logs, l := openTestStripes(t, fs, 2)
	require.Equal(t, 0, l.Stripe(1))
	l.bound[1] = 1
	require.NoError(t, l.save())
	appendStripeRecord(t, logs[1], 1)
	require.NoError(t, l.Close())
	for round := range 2 {
		logs, l = openTestStripes(t, fs, 2)
		require.Equal(t, 1, l.Stripe(1))
		require.NoError(t, l.Bind(1))
		require.NoError(t, l.Bind(3))
		require.Equal(t, 1, l.Stripe(3))
		require.Equal(t, uint64(1+round), logs[1].ShardDurableLSN(1))
		appendStripeRecord(t, logs[l.Stripe(1)], 1)
		require.NoError(t, l.Close())
	}
}

func TestStripeHaltReleasesPendingBytes(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(241))
	logs, l, err := OpenStripes(fs, 2, WithPerShardLSN(true), WithWALDelay(time.Hour))
	require.NoError(t, err)
	defer l.Close()
	require.NoError(t, l.Bind(1))
	require.NoError(t, l.Bind(2))
	a, b := NewNodeWALCoordinator(logs[0], nil), NewNodeWALCoordinator(logs[1], nil)
	ShareNodeAdmission([]*NodeWALCoordinator{a, b})
	_, err = logs[0].Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("pending")})
	require.NoError(t, err)
	a.SetMaxWALPendingBytes(logs[0].PendingBytes())
	require.Positive(t, b.MaxWALPendingBytes())
	require.Equal(t, b.MaxWALPendingBytes(), b.WALPendingBytes())
	fs.InjectWriteError(sim.ErrInjectedIO, 1)
	require.ErrorIs(t, logs[0].SetCheckpoint(1, 1), ErrWALHalted)
	require.Zero(t, b.WALPendingBytes())
	appendStripeRecord(t, logs[1], 2)
	require.Zero(t, logs[0].ShardDurableLSN(1))
	require.Equal(t, uint64(1), logs[1].ShardDurableLSN(2))
	require.ErrorIs(t, l.Close(), ErrWALHalted)
}

func TestStripeRejectInvalidManifestEntries(t *testing.T) {
	for _, tc := range []string{"duplicate", "out of range"} {
		t.Run(tc, func(t *testing.T) {
			fs := sim.NewSimFS(sim.NewRand(242))
			_, layout := openTestStripes(t, fs, 2)
			require.NoError(t, layout.Bind(1))
			require.NoError(t, layout.Bind(2))
			require.NoError(t, layout.Close())
			f, err := fs.Open(stripeManifest)
			require.NoError(t, err)
			var data [32]byte
			_, err = readFullAt(f, data[:], 0)
			require.NoError(t, err)
			if tc == "duplicate" {
				binary.LittleEndian.PutUint32(data[20:], 1)
			} else {
				binary.LittleEndian.PutUint32(data[16:], 2)
			}
			binary.LittleEndian.PutUint32(data[28:], crc32.Checksum(data[:28], crc32cTable))
			_, err = f.Pwrite(data[:], 0)
			require.NoError(t, err)
			require.NoError(t, f.Close())
			_, _, err = OpenStripes(fs, 2, WithPerShardLSN(true))
			require.ErrorIs(t, err, ErrCorruptSegment)
		})
	}
}
