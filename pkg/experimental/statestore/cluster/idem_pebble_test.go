package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

type idemBackendMode struct {
	name   string
	pebble bool
}

var idemBackendModes = []idemBackendMode{
	{name: "memory", pebble: false},
	{name: "pebble", pebble: true},
}

func newTestIdemStoreForMode(
	t *testing.T,
	mode idemBackendMode,
	clk sys.Clock,
	coord *wal.NodeWALCoordinator,
	commitTracking bool,
	startFenced bool,
	overlayMax int,
) (*IdemStore, string) {
	t.Helper()
	cfg := IdemStoreConfig{
		ShardID:        idemTestShard,
		Clock:          clk,
		WALCoord:       coord,
		DefaultTTL:     24 * time.Hour,
		CommitTracking: commitTracking,
		StartFenced:    startFenced,
	}
	var pebbleDir string
	if mode.pebble {
		pebbleDir = filepath.Join(t.TempDir(), "idem-pebble")
		cfg.PebbleDir = pebbleDir
		cfg.PebbleCacheBytes = 16 << 20
		cfg.PebbleMemTableBytes = 4 << 20
		cfg.PebbleOverlayMaxItems = overlayMax
	} else if coord != nil {
		cfg.SnapFS = sim.NewSimFS(sim.NewRand(77))
	}
	s, err := NewIdemStore(cfg)
	require.NoError(t, err)
	return s, pebbleDir
}

func TestIdemDualBackendConformance(t *testing.T) {
	for _, mode := range idemBackendModes {
		t.Run(mode.name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			walFS := sim.NewSimFS(sim.NewRand(101))
			w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			coord := wal.NewNodeWALCoordinator(w, clk)
			defer func() { _ = coord.Close() }()

			s, _ := newTestIdemStoreForMode(t, mode, clk, coord, false, false, 64)
			defer func() { _ = s.Close() }()

			// Verify FileSnapshotStore adapter contract (both memory and Pebble).
			fs := s.FileSnapshotStore()
			require.NotNil(t, fs)
			if mode.pebble {
				require.Equal(t, IdemPebbleSnapshotEngineTag, fs.SnapshotEngineTag())
			} else {
				require.Equal(t, IdemMemSnapshotEngineTag, fs.SnapshotEngineTag())
			}

			// Invalid zero runID rejected.
			_, _, err = s.Claim(ctx, "acct1", "k0", ulid.ULID{}, time.Hour)
			require.ErrorIs(t, err, statestore.ErrInvalidArg)
			err = s.TombstoneWithRunID(ctx, "acct1", "k0", ulid.ULID{}, clk.NowMS()+1000)
			require.ErrorIs(t, err, statestore.ErrInvalidArg)

			run1 := idemTestRun(1)
			run2 := idemTestRun(2)
			run3 := idemTestRun(3)

			// Claim -> Created, duplicate Claim -> Exists.
			got, st, err := s.Claim(ctx, "acct\x001", "k1", run1, time.Hour)
			require.NoError(t, err)
			require.Equal(t, IdemClaimCreated, st)
			require.Equal(t, run1, got)

			// Distinct account with same key does not collide even with null byte in accountID.
			got, st, err = s.Claim(ctx, "acct", "\x001k1", run2, time.Hour)
			require.NoError(t, err)
			require.Equal(t, IdemClaimCreated, st)
			require.Equal(t, run2, got)

			// Persist to Pebble (no-op for memory) and verify reads hit Pebble cleanly.
			require.NoError(t, s.PersistCommitted())
			if mode.pebble {
				require.Zero(t, s.overlayCount.Load(), "committed overlay entries should be evicted after PersistCommitted")
			}

			got, st = s.Lookup("acct\x001", "k1")
			require.Equal(t, IdemClaimExists, st)
			require.Equal(t, run1, got)

			got, st, err = s.Claim(ctx, "acct\x001", "k1", run3, 2*time.Hour)
			require.NoError(t, err)
			require.Equal(t, IdemClaimExists, st)
			require.Equal(t, run1, got)

			// Tombstone with wrong owner is a no-op.
			require.NoError(t, s.TombstoneWithRunID(ctx, "acct\x001", "k1", run3, clk.NowMS()+time.Hour.Milliseconds()))
			got, st = s.Lookup("acct\x001", "k1")
			require.Equal(t, IdemClaimExists, st)
			require.Equal(t, run1, got)

			// Tombstone with matching owner converts live claim to tombstone without extending expiry.
			origExp := clk.NowMS() + time.Hour.Milliseconds()
			require.NoError(t, s.TombstoneWithRunID(ctx, "acct\x001", "k1", run1, origExp+10*time.Hour.Milliseconds()))
			require.NoError(t, s.PersistCommitted())

			got, st = s.Lookup("acct\x001", "k1")
			require.Equal(t, IdemClaimTombstone, st)
			require.Equal(t, run1, got)

			got, st, err = s.Claim(ctx, "acct\x001", "k1", run3, time.Hour)
			require.NoError(t, err)
			require.Equal(t, IdemClaimTombstone, st)
			require.Equal(t, run1, got)

			// Advance past original 1h expiry (verifying tombstone did NOT extend it to 11h).
			clk.Advance(time.Hour + time.Second)
			_, st = s.Lookup("acct\x001", "k1")
			require.Equal(t, IdemClaimNotFound, st)

			// Re-claim after expiry with a new runID & longer TTL, persist, and
			// verify SweepExpired does NOT wipe the re-claimed key!
			got, st, err = s.Claim(ctx, "acct\x001", "k1", run3, 24*time.Hour)
			require.NoError(t, err)
			require.Equal(t, IdemClaimCreated, st)
			require.Equal(t, run3, got)

			// Sweep BEFORE PersistCommitted (overlay shadows old expired Pebble entry).
			_ = s.SweepExpired()
			got, st = s.Lookup("acct\x001", "k1")
			require.Equal(t, IdemClaimExists, st)
			require.Equal(t, run3, got)

			// Persist re-claimed key (updates primary & deletes old expiry index),
			// then sweep again and verify re-claimed key stays live!
			require.NoError(t, s.PersistCommitted())
			_ = s.SweepExpired()
			got, st = s.Lookup("acct\x001", "k1")
			require.Equal(t, IdemClaimExists, st)
			require.Equal(t, run3, got)

			// Test shortened tombstone in overlay swept BEFORE PersistCommitted:
			// must NEVER resurrect the longer-lived Pebble claim!
			shortExp := clk.NowMS() + 5*time.Minute.Milliseconds()
			require.NoError(t, s.TombstoneWithRunID(ctx, "acct\x001", "k1", run3, shortExp))
			clk.Advance(10 * time.Minute)
			removed := s.SweepExpired()
			require.GreaterOrEqual(t, removed, 1)
			_, st = s.Lookup("acct\x001", "k1")
			require.Equal(t, IdemClaimNotFound, st, "sweeping shortened tombstone must not resurrect older Pebble claim")

			// Snapshot / Restore round-trip works identically on both backends.
			_, st, err = s.Claim(ctx, "acct2", "snap-key", run2, 12*time.Hour)
			require.NoError(t, err)
			require.Equal(t, IdemClaimCreated, st)
			require.NoError(t, s.PersistCommitted())

			blob, snapLSN, err := s.SnapshotUpToWithLSN(0)
			require.NoError(t, err)
			term, _, _, hash := s.WALState()

			walFS2 := sim.NewSimFS(sim.NewRand(102))
			w2, err := wal.Open(walFS2, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			coord2 := wal.NewNodeWALCoordinator(w2, clk)
			defer func() { _ = coord2.Close() }()
			s2, _ := newTestIdemStoreForMode(t, mode, clk, coord2, false, false, 64)
			defer func() { _ = s2.Close() }()

			require.NoError(t, s2.Restore(blob, term, snapLSN, hash))
			got, st = s2.Lookup("acct2", "snap-key")
			require.Equal(t, IdemClaimExists, st)
			require.Equal(t, run2, got)
		})
	}
}

func TestIdemDualBackendCommitWaitAndUncommittedRollback(t *testing.T) {
	for _, mode := range idemBackendModes {
		t.Run(mode.name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

			claims := []idemTestClaim{
				{key: "K", run: idemTestRun(1)},
				{key: "J", run: idemTestRun(2)},
				{key: "X", run: idemTestRun(3)},
			}
			recs := idemPrimaryRecords(t, clk, claims, map[string]time.Duration{
				"K": 24 * time.Hour,
				"J": time.Hour,
			})
			require.Len(t, recs, 5) // LSN 2,3,4 claims; LSN 5,6 tombstones

			walFS := sim.NewSimFS(sim.NewRand(201))
			w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			coord := wal.NewNodeWALCoordinator(w, clk)

			s, pebbleDir := newTestIdemStoreForMode(t, mode, clk, coord, true, true, 16)
			_, err = s.AppendTermBarrier(1)
			require.NoError(t, err)
			s.UnfenceFollower(1)

			// Commit K (LSN 2) and J (LSN 3), persist via ReclaimWAL.
			require.NoError(t, s.ApplyReplicatedWithCommit(recs[:2], 3))
			require.NoError(t, s.ReclaimWAL())

			// Commit X (LSN 4), leave tombstones at LSN 5 and 6 durable-only (uncommitted).
			require.NoError(t, s.ApplyReplicatedWithCommit(recs[2:], 4))
			require.Equal(t, uint64(4), s.AppliedLSN())
			require.Equal(t, uint64(4), s.CommittedLSN())

			// Test TruncateUnappliedSuffix drops pending uncommitted records 5 & 6.
			require.NoError(t, s.TruncateUnappliedSuffix(4, 1, recs[2].PrefixHash))
			require.NoError(t, s.FlushPendingReplicated())
			for _, c := range claims {
				id, st, err := s.LookupContext(ctx, "acct", c.key)
				require.NoError(t, err)
				require.Equal(t, IdemClaimExists, st)
				require.Equal(t, c.run, id)
			}

			// Re-append uncommitted tombstones 5 & 6, restart from WAL + Pebble/SnapFS,
			// verify uncommitted tail triggers ReadCommitWaiter and rolls back cleanly.
			require.NoError(t, s.ApplyReplicatedWithCommit(recs[3:], 4))
			snapFS := s.snapFS
			require.NoError(t, s.Close())
			require.NoError(t, coord.Close())

			clk.Advance(2 * time.Hour)
			w2, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			coord2 := wal.NewNodeWALCoordinator(w2, clk)
			defer func() { _ = coord2.Close() }()

			cfg2 := IdemStoreConfig{
				ShardID:        idemTestShard,
				Clock:          clk,
				WALCoord:       coord2,
				DefaultTTL:     24 * time.Hour,
				CommitTracking: true,
				StartFenced:    true,
			}
			if mode.pebble {
				cfg2.PebbleDir = pebbleDir
			} else {
				cfg2.SnapFS = snapFS
			}
			s2, err := NewIdemStore(cfg2)
			require.NoError(t, err)
			defer func() { _ = s2.Close() }()

			require.Equal(t, uint64(4), s2.AppliedLSN())
			require.Equal(t, uint64(4), s2.CommittedLSN())
			require.Equal(t, uint64(6), s2.DurableLSN())

			// Lookup while fenced returns ErrFenced.
			_, _, err = s2.LookupContext(ctx, "acct", "K")
			require.ErrorIs(t, err, engine.ErrFenced)

			// Unfence and install ReadCommitWaiter; lookup on uncommitted K (LSN 5) waits.
			waiterCalled := make(chan uint64, 1)
			unblockWaiter := make(chan struct{})
			s2.SetReadCommitWaiter(func(ctx context.Context, lsn uint64) error {
				waiterCalled <- lsn
				select {
				case <-unblockWaiter:
					return engine.ErrFenced
				case <-ctx.Done():
					return ctx.Err()
				}
			})
			s2.Unfence(1)

			lookupDone := make(chan error, 1)
			go func() {
				_, _, lErr := s2.LookupContext(ctx, "acct", "K")
				lookupDone <- lErr
			}()
			require.Equal(t, uint64(5), <-waiterCalled)
			close(unblockWaiter)
			require.ErrorIs(t, <-lookupDone, engine.ErrFenced)

			// ReclaimWAL persists committed state up to LSN 4 without touching uncommitted 5 & 6.
			require.NoError(t, s2.ReclaimWAL())

			// TruncateWAL + RebuildFromWAL(4) rolls back uncommitted tombstones 5 & 6.
			_, _, _, err = s2.Fence()
			require.NoError(t, err)
			require.NoError(t, s2.TruncateWAL(1, 4, recs[2].PrefixHash))
			require.NoError(t, s2.RebuildFromWAL(4))
			s2.SetReadCommitWaiter(nil)
			s2.Unfence(1)

			for _, c := range claims {
				id, st, err := s2.LookupContext(ctx, "acct", c.key)
				require.NoError(t, err)
				require.Equal(t, IdemClaimExists, st, "committed claim %s must survive rollback", c.key)
				require.Equal(t, c.run, id)
			}
		})
	}
}

func TestIdemPebbleCrashRecoveryAndWALReclaim(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walDir := t.TempDir()
	pebbleDir := filepath.Join(t.TempDir(), "idem-pebble")
	snapDir := t.TempDir()
	snapFS, err := sys.NewOSFileStore(snapDir)
	require.NoError(t, err)

	walFS, err := sys.NewOSFileStore(walDir)
	require.NoError(t, err)
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(4096))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)

	s, err := NewIdemStore(IdemStoreConfig{
		ShardID:               idemTestShard,
		Clock:                 clk,
		WALCoord:              coord,
		SnapFS:                snapFS, // intentionally set to verify Pebble does NOT write idem.snap
		DefaultTTL:            24 * time.Hour,
		PebbleDir:             pebbleDir,
		PebbleCacheBytes:      16 << 20,
		PebbleMemTableBytes:   2 << 20,
		PebbleOverlayMaxItems: 500,
	})
	require.NoError(t, err)

	// Write 200 keys -> ReclaimWAL -> verify no idem.snap written & WAL checkpoint advances!
	for i := range 200 {
		_, st, err := s.Claim(ctx, "acct", fmt.Sprintf("k-%04d", i), idemTestRun(i+1), 24*time.Hour)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, st)
	}
	require.NoError(t, s.ReclaimWAL())
	require.Zero(t, s.overlayCount.Load())

	snapNames, err := snapFS.List()
	require.NoError(t, err)
	require.NotContains(t, snapNames, idemSnapFilename, "Pebble backend must not write monolithic idem.snap")

	reclaimedSegs, err := coord.Reclaim(0)
	require.NoError(t, err)
	require.GreaterOrEqual(t, reclaimedSegs, 1, "sealed WAL segments below Pebble persistedLSN should be reclaimed")
	require.Greater(t, w.Checkpoint(idemTestShard), uint64(200))

	// Write 50 more keys WITHOUT calling ReclaimWAL (only in WAL + overlay), then close.
	for i := 200; i < 250; i++ {
		_, st, err := s.Claim(ctx, "acct", fmt.Sprintf("k-%04d", i), idemTestRun(i+1), 24*time.Hour)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, st)
	}
	// Tombstone key 10 (already in Pebble!) without calling ReclaimWAL.
	require.NoError(t, s.TombstoneWithRunID(ctx, "acct", "k-0010", idemTestRun(11), clk.NowMS()+24*time.Hour.Milliseconds()))
	require.NoError(t, s.Close())
	require.NoError(t, coord.Close())

	// Reopen from disk: Pebble loads 0..199, WAL replays 200..249 + tombstone for k-0010.
	walFS2, err := sys.NewOSFileStore(walDir)
	require.NoError(t, err)
	w2, err := wal.Open(walFS2, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(4096))
	require.NoError(t, err)
	coord2 := wal.NewNodeWALCoordinator(w2, clk)
	defer func() { _ = coord2.Close() }()

	s2, err := NewIdemStore(IdemStoreConfig{
		ShardID:    idemTestShard,
		Clock:      clk,
		WALCoord:   coord2,
		DefaultTTL: 24 * time.Hour,
		PebbleDir:  pebbleDir,
	})
	require.NoError(t, err)
	defer func() { _ = s2.Close() }()

	for i := range 250 {
		id, st := s2.Lookup("acct", fmt.Sprintf("k-%04d", i))
		if i == 10 {
			require.Equal(t, IdemClaimTombstone, st, "key 10 should be tombstoned after WAL tail replay")
			require.Equal(t, idemTestRun(11), id)
		} else {
			require.Equal(t, IdemClaimExists, st, "key %d should exist after recovery", i)
			require.Equal(t, idemTestRun(i+1), id)
		}
	}

	// RebuildFromWAL below persistedLSN returns ErrNeedCatchup and sets NeedsCatchup.
	require.ErrorIs(t, s2.RebuildFromWAL(50), ErrNeedCatchup)
	require.True(t, s2.NeedsCatchup())

	// WipeDiskSnapshot wipes Pebble & install marker cleanly.
	require.NoError(t, s2.WipeDiskSnapshot())
	require.False(t, s2.NeedsCatchup())
	s2.Unfence(1)
	_, st := s2.Lookup("acct", "k-0001")
	require.Equal(t, IdemClaimNotFound, st)
}

func TestIdemPebbleQuarantineAndInstallMarker(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	pebbleDir := filepath.Join(t.TempDir(), "idem-pebble")

	walFS := sim.NewSimFS(sim.NewRand(301))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)

	s, err := NewIdemStore(IdemStoreConfig{
		ShardID:        idemTestShard,
		Clock:          clk,
		WALCoord:       coord,
		DefaultTTL:     24 * time.Hour,
		CommitTracking: true,
		PebbleDir:      pebbleDir,
	})
	require.NoError(t, err)
	recs := idemPrimaryRecords(t, clk, []idemTestClaim{{key: "K", run: idemTestRun(1)}}, nil)
	_, err = s.AppendTermBarrier(1)
	require.NoError(t, err)
	require.NoError(t, s.ApplyReplicatedWithCommit(recs, 2))
	require.NoError(t, s.ReclaimWAL())
	require.NoError(t, s.Close())
	require.NoError(t, coord.Close())

	// Open with a fresh (lost) WAL: Pebble is at LSN 2 > WAL durable 0 -> quarantined!
	lostWALFS := sim.NewSimFS(sim.NewRand(302))
	w2, err := wal.Open(lostWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord2 := wal.NewNodeWALCoordinator(w2, clk)
	s2, err := NewIdemStore(IdemStoreConfig{
		ShardID:        idemTestShard,
		Clock:          clk,
		WALCoord:       coord2,
		DefaultTTL:     24 * time.Hour,
		CommitTracking: true,
		StartFenced:    true,
		PebbleDir:      pebbleDir,
	})
	require.NoError(t, err)
	require.True(t, s2.NeedsCatchup())
	require.True(t, s2.IsFenced())

	// Verify quarantine directory contains moved DB and install marker exists.
	quarEntries, err := os.ReadDir(pebbleDir + ".quarantine")
	require.NoError(t, err)
	require.NotEmpty(t, quarEntries)
	_, err = os.Stat(filepath.Join(pebbleDir+".marker", "install.inprogress"))
	require.NoError(t, err)

	// Reopening again keeps NeedsCatchup latched because install marker persists.
	require.NoError(t, s2.Close())
	require.NoError(t, coord2.Close())

	w3, err := wal.Open(lostWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord3 := wal.NewNodeWALCoordinator(w3, clk)
	defer func() { _ = coord3.Close() }()
	s3, err := NewIdemStore(IdemStoreConfig{
		ShardID:        idemTestShard,
		Clock:          clk,
		WALCoord:       coord3,
		DefaultTTL:     24 * time.Hour,
		CommitTracking: true,
		StartFenced:    true,
		PebbleDir:      pebbleDir,
	})
	require.NoError(t, err)
	defer func() { _ = s3.Close() }()
	require.True(t, s3.NeedsCatchup())

	// Unfence must refuse to clear fenced while NeedsCatchup is latched, and
	// the quarantined key K must not exist in Pebble or the overlay.
	s3.Unfence(0)
	require.True(t, s3.IsFenced())
	_, _, err = s3.LookupContext(ctx, "acct", "K")
	require.ErrorIs(t, err, engine.ErrFenced)
	_, found, err := s3.pebble.get(idemMapKey{accountID: "acct", key: "K"})
	require.NoError(t, err)
	require.False(t, found)
	require.Zero(t, s3.overlayCount.Load())
}

func transferIdemFileSnapshot(
	t *testing.T,
	primary *IdemStore,
	follower *IdemStore,
	minSnapLSN uint64,
	chunkSize int,
	parallel bool,
) uint64 {
	t.Helper()
	pSnap := primary.FileSnapshotStore()
	fSnap := follower.FileSnapshotStore()
	require.NotNil(t, pSnap)
	require.NotNil(t, fSnap)
	require.Equal(t, IdemPebbleSnapshotEngineTag, pSnap.SnapshotEngineTag())
	require.Equal(t, pSnap.SnapshotEngineTag(), fSnap.SnapshotEngineTag())

	require.NoError(t, pSnap.FlushForSnapshot(context.Background(), minSnapLSN, 0))

	pinID, actualLSN, files, unpin, err := pSnap.PinSnapshotWithHandle(minSnapLSN)
	require.NoError(t, err)
	defer unpin()
	require.GreaterOrEqual(t, actualLSN, minSnapLSN)
	require.NotEmpty(t, files)

	term, durableLSN, _, prefixHash := primary.WALState()
	if actualLSN > 0 && actualLSN != durableLSN {
		term, prefixHash, err = primary.resolveWALMetaAtLSN(actualLSN, durableLSN, term, prefixHash)
		require.NoError(t, err)
	}

	require.NoError(t, fSnap.WipeForInstall())
	require.True(t, fSnap.NeedsCatchup())

	copyFile := func(sf SnapshotFile) error {
		if sf.Size == 0 {
			return fSnap.FinalizeSnapshotFile(sf.Family, sf.Name, sf.Checksum)
		}
		buf := make([]byte, chunkSize)
		var off int64
		for off < sf.Size {
			n, rErr := pSnap.ReadSnapshotChunkForPin(pinID, sf.Family, sf.Name, off, buf)
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				return rErr
			}
			if n > 0 {
				if err := fSnap.WriteSnapshotChunk(sf.Family, sf.Name, off, buf[:n]); err != nil {
					return err
				}
				off += int64(n)
			}
			if errors.Is(rErr, io.EOF) {
				break
			}
		}
		return fSnap.FinalizeSnapshotFile(sf.Family, sf.Name, sf.Checksum)
	}

	if parallel {
		var wg sync.WaitGroup
		errCh := make(chan error, len(files))
		for _, sf := range files {
			wg.Add(1)
			go func(sf SnapshotFile) {
				defer wg.Done()
				if err := copyFile(sf); err != nil {
					errCh <- err
				}
			}(sf)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			require.NoError(t, err)
		}
	} else {
		for _, sf := range files {
			require.NoError(t, copyFile(sf))
		}
	}

	require.NoError(t, fSnap.ResetFromSnapshot(term, actualLSN, prefixHash))
	require.False(t, fSnap.NeedsCatchup())
	return actualLSN
}

func TestIdemPebbleFileSnapshotEndToEnd(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	sharedCache := pebble.NewCache(32 << 20)
	defer sharedCache.Unref()

	pWALFS := sim.NewSimFS(sim.NewRand(401))
	pWAL, err := wal.Open(pWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	pCoord := wal.NewNodeWALCoordinator(pWAL, clk)
	defer func() { _ = pCoord.Close() }()

	pDir := filepath.Join(t.TempDir(), "primary-idem")
	primary, err := NewIdemStore(IdemStoreConfig{
		ShardID:               idemTestShard,
		Clock:                 clk,
		WALCoord:              pCoord,
		DefaultTTL:            24 * time.Hour,
		PebbleDir:             pDir,
		PebbleSharedCache:     sharedCache,
		PebbleMemTableBytes:   2 << 20,
		PebbleOverlayMaxItems: 50,
	})
	require.NoError(t, err)
	defer func() { _ = primary.Close() }()

	// Populate primary with claims, tombstones, and an expired-then-reclaimed key.
	_, err = primary.AppendTermBarrier(1)
	require.NoError(t, err)
	for i := range 120 {
		_, st, err := primary.Claim(ctx, "acct", fmt.Sprintf("key-%03d", i), idemTestRun(i+1), 12*time.Hour)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, st)
	}
	require.NoError(t, primary.TombstoneWithRunID(ctx, "acct", "key-005", idemTestRun(6), clk.NowMS()+12*time.Hour.Milliseconds()))
	_, _, err = primary.Claim(ctx, "acct", "ephemeral", idemTestRun(900), 10*time.Minute)
	require.NoError(t, err)
	clk.Advance(15 * time.Minute)
	_, _, err = primary.Claim(ctx, "acct", "ephemeral", idemTestRun(901), 12*time.Hour)
	require.NoError(t, err)

	snap1TargetLSN := primary.CommittedLSN()

	// Pin snapshot 1, then perform concurrent writes + PersistCommitted on primary
	// while pin 1 is open, and open overlapping pin 2!
	pSnap := primary.FileSnapshotStore()
	require.NoError(t, pSnap.FlushForSnapshot(ctx, snap1TargetLSN, 0))
	pin1ID, pin1LSN, pin1Files, unpin1, err := pSnap.PinSnapshotWithHandle(snap1TargetLSN)
	require.NoError(t, err)
	require.Equal(t, snap1TargetLSN, pin1LSN)

	// Write new keys AFTER pin 1 and flush them to Pebble!
	for i := 120; i < 180; i++ {
		_, st, err := primary.Claim(ctx, "acct", fmt.Sprintf("key-%03d", i), idemTestRun(i+1), 12*time.Hour)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, st)
	}
	require.NoError(t, primary.PersistCommitted())

	// Open overlapping pin 2 at the newer LSN.
	pin2TargetLSN := primary.CommittedLSN()
	pin2ID, pin2LSN, pin2Files, unpin2, err := pSnap.PinSnapshotWithHandle(pin2TargetLSN)
	require.NoError(t, err)
	require.Equal(t, pin2TargetLSN, pin2LSN)
	require.NotEqual(t, pin1ID, pin2ID)
	require.Greater(t, pin2LSN, pin1LSN)

	// Install pin 1 onto follower 1 (verifying pin 1 does NOT contain keys 120..179).
	f1WALDir := t.TempDir()
	f1WALFS, err := sys.NewOSFileStore(f1WALDir)
	require.NoError(t, err)
	f1WAL, err := wal.Open(f1WALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	f1Coord := wal.NewNodeWALCoordinator(f1WAL, clk)
	f1Dir := filepath.Join(t.TempDir(), "follower1-idem")
	follower1, err := NewIdemStore(IdemStoreConfig{
		ShardID:           idemTestShard,
		Clock:             clk,
		WALCoord:          f1Coord,
		DefaultTTL:        24 * time.Hour,
		CommitTracking:    true,
		StartFenced:       true,
		PebbleDir:         f1Dir,
		PebbleSharedCache: sharedCache,
	})
	require.NoError(t, err)

	f1Snap := follower1.FileSnapshotStore()
	require.NoError(t, f1Snap.WipeForInstall())
	term1, hash1, err := primary.resolveWALMetaAtLSN(pin1LSN, primary.DurableLSN(), primary.Term(), 0)
	require.NoError(t, err)
	for _, sf := range pin1Files {
		if sf.Size == 0 {
			require.NoError(t, f1Snap.FinalizeSnapshotFile(sf.Family, sf.Name, sf.Checksum))
			continue
		}
		buf := make([]byte, 4096)
		var off int64
		for off < sf.Size {
			n, rErr := pSnap.ReadSnapshotChunkForPin(pin1ID, sf.Family, sf.Name, off, buf)
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				require.NoError(t, rErr)
			}
			if n > 0 {
				require.NoError(t, f1Snap.WriteSnapshotChunk(sf.Family, sf.Name, off, buf[:n]))
				off += int64(n)
			}
			if errors.Is(rErr, io.EOF) {
				break
			}
		}
		require.NoError(t, f1Snap.FinalizeSnapshotFile(sf.Family, sf.Name, sf.Checksum))
	}
	require.NoError(t, f1Snap.ResetFromSnapshot(term1, pin1LSN, hash1))
	unpin1()

	// Verify checkpoint dir for pin 1 was cleaned up while pin 2 still works!
	_, statErr := os.Stat(fmt.Sprintf("%s.ckpt-%d", pDir, pin1ID))
	require.True(t, os.IsNotExist(statErr), "unpin1 must remove its checkpoint directory")
	require.NotEmpty(t, pin2Files)
	// Verify pin 2 is still readable via ReadSnapshotChunkForPin.
	tmpBuf := make([]byte, 64)
	_, readErr := pSnap.ReadSnapshotChunkForPin(pin2ID, pin2Files[0].Family, pin2Files[0].Name, 0, tmpBuf)
	require.True(t, readErr == nil || errors.Is(readErr, io.EOF))
	unpin2()
	_, statErr = os.Stat(fmt.Sprintf("%s.ckpt-%d", pDir, pin2ID))
	require.True(t, os.IsNotExist(statErr), "unpin2 must remove its checkpoint directory")

	// Verify follower 1 has exact state at pin1LSN.
	follower1.UnfenceFollower(term1)
	require.False(t, follower1.NeedsCatchup())
	require.Equal(t, pin1LSN, follower1.AppliedLSN())
	require.Equal(t, pin1LSN, follower1.CommittedLSN())

	for i := range 120 {
		id, st, err := follower1.LookupContext(ctx, "acct", fmt.Sprintf("key-%03d", i))
		require.NoError(t, err)
		if i == 5 {
			require.Equal(t, IdemClaimTombstone, st)
		} else {
			require.Equal(t, IdemClaimExists, st)
		}
		require.Equal(t, idemTestRun(i+1), id)
	}
	id, st, err := follower1.LookupContext(ctx, "acct", "ephemeral")
	require.NoError(t, err)
	require.Equal(t, IdemClaimExists, st)
	require.Equal(t, idemTestRun(901), id)

	// Keys 120..179 written AFTER pin1 must NOT be in follower 1!
	_, st, err = follower1.LookupContext(ctx, "acct", "key-120")
	require.NoError(t, err)
	require.Equal(t, IdemClaimNotFound, st)

	// Close & reopen follower 1 from disk and verify state survives restart cleanly.
	require.NoError(t, follower1.Close())
	require.NoError(t, f1Coord.Close())

	f1WALFS2, err := sys.NewOSFileStore(f1WALDir)
	require.NoError(t, err)
	f1WAL2, err := wal.Open(f1WALFS2, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	f1Coord2 := wal.NewNodeWALCoordinator(f1WAL2, clk)
	defer func() { _ = f1Coord2.Close() }()

	follower1Reopened, err := NewIdemStore(IdemStoreConfig{
		ShardID:           idemTestShard,
		Clock:             clk,
		WALCoord:          f1Coord2,
		DefaultTTL:        24 * time.Hour,
		CommitTracking:    true,
		StartFenced:       true,
		PebbleDir:         f1Dir,
		PebbleSharedCache: sharedCache,
	})
	require.NoError(t, err)
	defer func() { _ = follower1Reopened.Close() }()
	require.False(t, follower1Reopened.NeedsCatchup())
	require.Equal(t, pin1LSN, follower1Reopened.AppliedLSN())
	follower1Reopened.UnfenceFollower(term1)
	id, st, err = follower1Reopened.LookupContext(ctx, "acct", "key-042")
	require.NoError(t, err)
	require.Equal(t, IdemClaimExists, st)
	require.Equal(t, idemTestRun(43), id)

	// Test AbortSnapshotInstall followed by clean parallel retry on follower 2!
	f2WALFS := sim.NewSimFS(sim.NewRand(402))
	f2WAL, err := wal.Open(f2WALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	f2Coord := wal.NewNodeWALCoordinator(f2WAL, clk)
	defer func() { _ = f2Coord.Close() }()

	f2Dir := filepath.Join(t.TempDir(), "follower2-idem")
	follower2, err := NewIdemStore(IdemStoreConfig{
		ShardID:           idemTestShard,
		Clock:             clk,
		WALCoord:          f2Coord,
		DefaultTTL:        24 * time.Hour,
		CommitTracking:    true,
		StartFenced:       true,
		PebbleDir:         f2Dir,
		PebbleSharedCache: sharedCache,
	})
	require.NoError(t, err)
	defer func() { _ = follower2.Close() }()

	f2Snap := follower2.FileSnapshotStore()
	require.NoError(t, f2Snap.WipeForInstall())
	require.NoError(t, f2Snap.WriteSnapshotChunk(SnapshotFamilyBlock, "partial.sst", 0, []byte("incomplete")))
	f2Snap.AbortSnapshotInstall()
	require.True(t, follower2.NeedsCatchup(), "AbortSnapshotInstall must keep NeedsCatchup latched")

	// Retry full parallel chunked install at latest LSN!
	installedLSN := transferIdemFileSnapshot(t, primary, follower2, pin2TargetLSN, 1024, true)
	require.Equal(t, pin2TargetLSN, installedLSN)
	follower2.UnfenceFollower(1)
	id, st, err = follower2.LookupContext(ctx, "acct", "key-179")
	require.NoError(t, err)
	require.Equal(t, IdemClaimExists, st)
	require.Equal(t, idemTestRun(180), id)
}

func TestIdemPebbleFileSnapshotEmptyTransfer(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	primary, err := NewIdemStore(IdemStoreConfig{
		ShardID:    idemTestShard,
		Clock:      clk,
		DefaultTTL: 24 * time.Hour,
		PebbleDir:  filepath.Join(t.TempDir(), "empty-primary"),
	})
	require.NoError(t, err)
	defer func() { _ = primary.Close() }()

	follower, err := NewIdemStore(IdemStoreConfig{
		ShardID:    idemTestShard,
		Clock:      clk,
		DefaultTTL: 24 * time.Hour,
		PebbleDir:  filepath.Join(t.TempDir(), "empty-follower"),
	})
	require.NoError(t, err)
	defer func() { _ = follower.Close() }()

	actualLSN := transferIdemFileSnapshot(t, primary, follower, 0, 512, false)
	require.Zero(t, actualLSN)
	require.False(t, follower.NeedsCatchup())
}

func TestIdemPebbleSweepExpiredOOfExpiredAndRaceSafety(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	s, err := NewIdemStore(IdemStoreConfig{
		ShardID:               idemTestShard,
		Clock:                 clk,
		DefaultTTL:            24 * time.Hour,
		PebbleDir:             filepath.Join(t.TempDir(), "sweep-idem"),
		PebbleCacheBytes:      32 << 20,
		PebbleMemTableBytes:   4 << 20,
		PebbleOverlayMaxItems: 8192,
	})
	require.NoError(t, err)
	defer func() { _ = s.Close() }()

	const liveCount = 20000
	const shortCount = 500

	for i := range liveCount {
		_, st, err := s.Claim(ctx, "acct", fmt.Sprintf("live-%06d", i), idemTestRun(i+1), 24*time.Hour)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, st)
	}
	for i := range shortCount {
		_, st, err := s.Claim(ctx, "acct", fmt.Sprintf("short-%04d", i), idemTestRun(liveCount+i+1), time.Hour)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, st)
	}
	require.NoError(t, s.PersistCommitted())
	require.Zero(t, s.overlayCount.Load())

	// Sweep with 0 expired keys must return 0 very quickly (O(expired)).
	startZero := time.Now()
	require.Equal(t, 0, s.SweepExpired())
	zeroDur := time.Since(startZero)
	t.Logf("SweepExpired(0 of %d keys) took %v", liveCount+shortCount, zeroDur)

	// Advance clock 2h so only shortCount expire; re-claim 10 of them into overlay BEFORE sweeping!
	clk.Advance(2 * time.Hour)
	for i := range 10 {
		_, st, err := s.Claim(ctx, "acct", fmt.Sprintf("short-%04d", i), idemTestRun(90000+i), 24*time.Hour)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, st)
	}

	// Sweep must remove exactly shortCount - 10 (skipping the 10 re-claimed in overlay!).
	removed := s.SweepExpired()
	require.Equal(t, shortCount-10, removed)

	for i := range 10 {
		id, st := s.Lookup("acct", fmt.Sprintf("short-%04d", i))
		require.Equal(t, IdemClaimExists, st)
		require.Equal(t, idemTestRun(90000+i), id)
	}
	for i := 10; i < shortCount; i++ {
		_, st := s.Lookup("acct", fmt.Sprintf("short-%04d", i))
		require.Equal(t, IdemClaimNotFound, st)
	}
	// Sample live keys untouched.
	for i := 0; i < liveCount; i += 1000 {
		id, st := s.Lookup("acct", fmt.Sprintf("live-%06d", i))
		require.Equal(t, IdemClaimExists, st)
		require.Equal(t, idemTestRun(i+1), id)
	}

	// Concurrent stress test (-race safe): concurrent Claims, Lookups, Tombstones,
	// PersistCommitted, and SweepExpired!
	var wg sync.WaitGroup
	stop := make(chan struct{})
	var ops atomic.Int64
	for g := range 4 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				k := fmt.Sprintf("race-%d-%d", worker, i%200)
				r := idemTestRun(100000 + worker*10000 + i)
				_, _, err := s.Claim(ctx, "race-acct", k, r, 5*time.Minute)
				if err != nil {
					t.Errorf("Claim error: %v", err)
					return
				}
				_, _, err = s.LookupContext(ctx, "race-acct", k)
				if err != nil {
					t.Errorf("LookupContext error: %v", err)
					return
				}
				if i%7 == 0 {
					_ = s.TombstoneWithRunID(ctx, "race-acct", k, r, clk.NowMS()+2*time.Minute.Milliseconds())
				}
				ops.Add(1)
			}
		}(g)
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = s.PersistCommitted()
				time.Sleep(2 * time.Millisecond)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				clk.Advance(time.Minute)
				_ = s.SweepExpired()
				time.Sleep(2 * time.Millisecond)
			}
		}
	}()
	time.Sleep(150 * time.Millisecond)
	close(stop)
	wg.Wait()
	require.Positive(t, ops.Load())
}

func TestIdemPebbleNegativeFollowerCutoffSafe(t *testing.T) {
	ctx := context.Background()
	// Clock at Unix(100, 0): followerExpiryGrace (1h) makes sweepCutoffMS() negative!
	clk := sim.NewSimClock(time.Unix(100, 0))
	s, err := NewIdemStore(IdemStoreConfig{
		ShardID:     idemTestShard,
		Clock:       clk,
		DefaultTTL:  24 * time.Hour,
		StartFenced: false,
		PebbleDir:   filepath.Join(t.TempDir(), "neg-cutoff"),
	})
	require.NoError(t, err)
	defer func() { _ = s.Close() }()

	_, st, err := s.Claim(ctx, "acct", "k1", idemTestRun(1), time.Hour)
	require.NoError(t, err)
	require.Equal(t, IdemClaimCreated, st)
	require.NoError(t, s.PersistCommitted())

	// Switch to follower mode so sweepCutoffMS() = 100_000 - 3_600_000 < 0.
	_, _, _, err = s.Fence()
	require.NoError(t, err)
	s.UnfenceFollower(1)

	require.Equal(t, 0, s.SweepExpired(), "negative follower cutoff must never sweep positive-expiry keys")
	id, st := s.Lookup("acct", "k1")
	require.Equal(t, IdemClaimExists, st)
	require.Equal(t, idemTestRun(1), id)
}

func TestIdemPebbleScale250KKeysHeapAndSweep(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 250K scale test in -short mode")
	}
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	runtime.GC()
	var mBefore runtime.MemStats
	runtime.ReadMemStats(&mBefore)

	s, err := NewIdemStore(IdemStoreConfig{
		ShardID:               idemTestShard,
		Clock:                 clk,
		DefaultTTL:            24 * time.Hour,
		PebbleDir:             filepath.Join(t.TempDir(), "scale-250k"),
		PebbleCacheBytes:      32 << 20,
		PebbleMemTableBytes:   8 << 20,
		PebbleOverlayMaxItems: 16384,
	})
	require.NoError(t, err)
	defer func() { _ = s.Close() }()

	const totalKeys = 250_000
	const expiredKeys = 1_000

	for i := range totalKeys {
		ttl := 24 * time.Hour
		if i < expiredKeys {
			ttl = time.Hour
		}
		_, st, err := s.Claim(ctx, "acct-scale", fmt.Sprintf("idemp-key-%07d", i), idemTestRun(i+1), ttl)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, st)
	}
	require.NoError(t, s.PersistCommitted())
	require.Zero(t, s.overlayCount.Load())

	runtime.GC()
	var mAfter runtime.MemStats
	runtime.ReadMemStats(&mAfter)

	var heapDeltaMiB float64
	if mAfter.HeapInuse > mBefore.HeapInuse {
		heapDeltaMiB = float64(mAfter.HeapInuse-mBefore.HeapInuse) / (1 << 20)
	}
	t.Logf("250K keys Pebble HeapInuse delta: %.2f MiB (before=%.2f MiB, after=%.2f MiB)",
		heapDeltaMiB, float64(mBefore.HeapInuse)/(1<<20), float64(mAfter.HeapInuse)/(1<<20))

	// Fast O(expired) sweep with 0 expired keys.
	t0 := time.Now()
	require.Equal(t, 0, s.SweepExpired())
	dZero := time.Since(t0)

	// Expire exactly 1,000 keys and verify O(expired) sweep speed & accuracy.
	clk.Advance(2 * time.Hour)
	t1 := time.Now()
	removed := s.SweepExpired()
	dExpired := time.Since(t1)
	require.Equal(t, expiredKeys, removed)
	t.Logf("250K keys SweepExpired(0)=%v, SweepExpired(%d)=%v", dZero, expiredKeys, dExpired)

	// Verify positive & negative lookups.
	_, st := s.Lookup("acct-scale", "idemp-key-0000000")
	require.Equal(t, IdemClaimNotFound, st)
	id, st := s.Lookup("acct-scale", fmt.Sprintf("idemp-key-%07d", totalKeys-1))
	require.Equal(t, IdemClaimExists, st)
	require.Equal(t, idemTestRun(totalKeys), id)
	_, st = s.Lookup("acct-scale", "definitely-missing-key")
	require.Equal(t, IdemClaimNotFound, st)
}

func BenchmarkIdemPebble1MKeys(b *testing.B) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	s, err := NewIdemStore(IdemStoreConfig{
		ShardID:               idemTestShard,
		Clock:                 clk,
		DefaultTTL:            24 * time.Hour,
		PebbleDir:             filepath.Join(b.TempDir(), "bench-1m"),
		PebbleCacheBytes:      64 << 20,
		PebbleMemTableBytes:   8 << 20,
		PebbleOverlayMaxItems: 32768,
	})
	require.NoError(b, err)
	defer func() { _ = s.Close() }()

	const totalKeys = 1_000_000
	const shortKeys = 1_000

	insertStart := time.Now()
	for i := range totalKeys {
		ttl := 24 * time.Hour
		if i < shortKeys {
			ttl = time.Hour
		}
		_, _, err := s.Claim(ctx, "acct-1m", fmt.Sprintf("k-%07d", i), idemTestRun(i+1), ttl)
		require.NoError(b, err)
	}
	require.NoError(b, s.PersistCommitted())
	insertDur := time.Since(insertStart)

	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	b.Logf("1M keys loaded in %v, HeapInuse=%.2f MiB, overlayCount=%d",
		insertDur, float64(ms.HeapInuse)/(1<<20), s.overlayCount.Load())

	b.Run("NegativeLookup_Bloom", func(b *testing.B) {
		b.ResetTimer()
		for i := range b.N {
			_, st := s.Lookup("acct-1m", fmt.Sprintf("miss-%d", i))
			if st != IdemClaimNotFound {
				b.Fatalf("expected NotFound, got %v", st)
			}
		}
	})

	b.Run("PositiveLookup", func(b *testing.B) {
		b.ResetTimer()
		for i := range b.N {
			_, st := s.Lookup("acct-1m", fmt.Sprintf("k-%07d", shortKeys+(i%(totalKeys-shortKeys))))
			if st != IdemClaimExists {
				b.Fatalf("expected Exists, got %v", st)
			}
		}
	})

	b.Run("SweepExpired_0", func(b *testing.B) {
		b.ResetTimer()
		for range b.N {
			if n := s.SweepExpired(); n != 0 {
				b.Fatalf("expected 0 expired, got %d", n)
			}
		}
	})

	firstSweep1000 := true
	seedSeq := 0
	b.Run("SweepExpired_1000", func(b *testing.B) {
		var totalDur time.Duration
		for range b.N {
			b.StopTimer()
			if firstSweep1000 {
				firstSweep1000 = false
				clk.Advance(2 * time.Hour)
			} else {
				seedSeq++
				for i := range shortKeys {
					_, _, cErr := s.Claim(ctx, "acct-1m", fmt.Sprintf("exp-%06d-%04d", seedSeq, i), idemTestRun(totalKeys+seedSeq*shortKeys+i+1), 100*time.Millisecond)
					if cErr != nil {
						b.Fatalf("re-seed short key %d: %v", i, cErr)
					}
				}
				// Drain the overlay batch into Pebble's memtable without forcing
				// an L0 SST flush on every iteration (which would stack hundreds
				// of tiny overlapping L0 tables during benchmarking).
				if _, pErr := s.persistCommitted(false, false, false); pErr != nil {
					b.Fatalf("re-seed persistCommitted: %v", pErr)
				}
				clk.Advance(200 * time.Millisecond)
			}
			b.StartTimer()
			t0 := time.Now()
			removed := s.SweepExpired()
			totalDur += time.Since(t0)
			if removed != shortKeys {
				b.Fatalf("expected %d removed, got %d", shortKeys, removed)
			}
		}
		b.ReportMetric(float64(totalDur.Microseconds())/float64(max(b.N, 1)), "us/sweep1000")
	})
}

// TestIdemPebbleReclaimWALSweepsExpiredKeys checks that ReclaimWAL sweeps
// expired keys from Pebble SSTs.  this prevents expired keys from accumulating
// or appearing in PinSnapshot checkpoints without a separate SweepExpired call.
func TestIdemPebbleReclaimWALSweepsExpiredKeys(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(6101))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()

	pebbleDir := filepath.Join(t.TempDir(), "reclaim-sweep")
	s, err := NewIdemStore(IdemStoreConfig{
		ShardID:               idemTestShard,
		Clock:                 clk,
		WALCoord:              coord,
		DefaultTTL:            24 * time.Hour,
		PebbleDir:             pebbleDir,
		PebbleOverlayMaxItems: 1024,
	})
	require.NoError(t, err)
	defer func() { _ = s.Close() }()

	for i := range 20 {
		ttl := time.Hour
		if i >= 10 {
			ttl = 48 * time.Hour
		}
		_, st, err := s.Claim(ctx, "acct", fmt.Sprintf("k-%02d", i), idemTestRun(i+1), ttl)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, st)
	}
	require.NoError(t, s.ReclaimWAL())
	require.Zero(t, s.overlayCount.Load())

	// Advance past 1h TTL + follower grace, then invoke ONLY ReclaimWAL() (production path).
	clk.Advance(3 * time.Hour)
	require.NoError(t, s.ReclaimWAL())

	// Verify expired keys 0..9 were physically deleted from Pebble SSTs, while 10..19 remain.
	for i := range 10 {
		_, found, gErr := s.pebble.get(idemMapKey{accountID: "acct", key: fmt.Sprintf("k-%02d", i)})
		require.NoError(t, gErr)
		require.False(t, found, "expired key k-%02d must be deleted from Pebble by ReclaimWAL", i)
	}
	for i := 10; i < 20; i++ {
		_, found, gErr := s.pebble.get(idemMapKey{accountID: "acct", key: fmt.Sprintf("k-%02d", i)})
		require.NoError(t, gErr)
		require.True(t, found, "live key k-%02d must remain in Pebble", i)
	}

	// Verify PinSnapshot checkpoint transferred to a follower does NOT contain expired keys.
	fWALFS := sim.NewSimFS(sim.NewRand(6102))
	fWAL, err := wal.Open(fWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	fCoord := wal.NewNodeWALCoordinator(fWAL, clk)
	defer func() { _ = fCoord.Close() }()
	follower, err := NewIdemStore(IdemStoreConfig{
		ShardID:    idemTestShard,
		Clock:      clk,
		WALCoord:   fCoord,
		DefaultTTL: 24 * time.Hour,
		PebbleDir:  filepath.Join(t.TempDir(), "reclaim-sweep-follower"),
	})
	require.NoError(t, err)
	defer func() { _ = follower.Close() }()

	transferIdemFileSnapshot(t, s, follower, s.CommittedLSN(), 4096, false)
	for i := range 10 {
		_, found, gErr := follower.pebble.get(idemMapKey{accountID: "acct", key: fmt.Sprintf("k-%02d", i)})
		require.NoError(t, gErr)
		require.False(t, found, "expired key k-%02d must be absent from pinned snapshot", i)
	}
	for i := 10; i < 20; i++ {
		id, st := follower.Lookup("acct", fmt.Sprintf("k-%02d", i))
		require.Equal(t, IdemClaimExists, st)
		require.Equal(t, idemTestRun(i+1), id)
	}
}

// TestIdemPebbleRebuildFromWALDoesNotAdvanceCheckpointPastPersistedLSN
// checks recovery after the overlay drains into
// Pebble's volatile memtable (syncFlush=false, DisableWAL=true) so
// appliedMemLSN > 0 while persistedLSN == 0, RebuildFromWALAll MUST NOT advance
// the WAL coordinator checkpoint past persistedLSN, so WAL segments are not
// deleted and a crash+reopen recovers 100% of keys.
func TestIdemPebbleRebuildFromWALDoesNotAdvanceCheckpointPastPersistedLSN(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walDir := t.TempDir()
	pebbleDir := filepath.Join(t.TempDir(), "volatile-memtable")

	walFS, err := sys.NewOSFileStore(walDir)
	require.NoError(t, err)
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(2048))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)

	s, err := NewIdemStore(IdemStoreConfig{
		ShardID:               idemTestShard,
		Clock:                 clk,
		WALCoord:              coord,
		DefaultTTL:            24 * time.Hour,
		PebbleDir:             pebbleDir,
		PebbleMemTableBytes:   16 << 20, // large memtable so NoSync writes stay volatile
		PebbleOverlayMaxItems: 10000,    // manual persistCommitted(false, false, false) below
	})
	require.NoError(t, err)

	const numKeys = 120
	for i := range numKeys {
		_, st, err := s.Claim(ctx, "acct", fmt.Sprintf("k-%03d", i), idemTestRun(i+1), 24*time.Hour)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, st)
	}

	// Drain overlay into Pebble memtable ONLY (syncFlush=false).
	_, err = s.persistCommitted(false, false, false)
	require.NoError(t, err)
	require.Greater(t, s.pebble.appliedMemLSN.Load(), uint64(0))
	require.Zero(t, s.pebble.persistedLSN.Load())

	// Run RebuildFromWALAll() in-process: checkpoint MUST stay at 0 (not appliedMemLSN+1).
	require.NoError(t, s.RebuildFromWALAll())
	require.Zero(t, w.Checkpoint(idemTestShard), "RebuildFromWALAll must not advance WAL checkpoint past persistedLSN")

	// WAL reclaim must NOT delete segments containing our un-flushed keys.
	reclaimed, err := coord.Reclaim(0)
	require.NoError(t, err)
	require.Zero(t, reclaimed, "WAL segments must not be reclaimed before Pebble SST flush")

	// Simulate crash (wipe Pebble memtable by closing without Flush? Note Pebble Close
	// flushes memtable, so simulate abrupt crash by deleting Pebble dir to represent
	// empty-on-disk SSTs since persistedLSN == 0, while keeping the WAL intact!).
	require.NoError(t, s.Close())
	require.NoError(t, coord.Close())
	require.NoError(t, os.RemoveAll(pebbleDir))

	// Reopen from disk WAL + empty Pebble -> 100% of keys must be recovered!
	walFS2, err := sys.NewOSFileStore(walDir)
	require.NoError(t, err)
	w2, err := wal.Open(walFS2, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(2048))
	require.NoError(t, err)
	coord2 := wal.NewNodeWALCoordinator(w2, clk)
	defer func() { _ = coord2.Close() }()

	s2, err := NewIdemStore(IdemStoreConfig{
		ShardID:    idemTestShard,
		Clock:      clk,
		WALCoord:   coord2,
		DefaultTTL: 24 * time.Hour,
		PebbleDir:  pebbleDir,
	})
	require.NoError(t, err)
	defer func() { _ = s2.Close() }()

	for i := range numKeys {
		id, st := s2.Lookup("acct", fmt.Sprintf("k-%03d", i))
		require.Equal(t, IdemClaimExists, st, "key k-%03d lost after crash recovery", i)
		require.Equal(t, idemTestRun(i+1), id)
	}
}

// TestIdemPebblePersistCommittedDoesNotResurrectSweptOrTombstonedKeys checks
// persistCommitted racing with TombstoneWithRunID and SweepExpired.
// shortening the expiry and sweeping the key removes it from Pebble.
func TestIdemPebblePersistCommittedDoesNotResurrectSweptOrTombstonedKeys(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(6201))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()

	s, err := NewIdemStore(IdemStoreConfig{
		ShardID:               idemTestShard,
		Clock:                 clk,
		WALCoord:              coord,
		DefaultTTL:            24 * time.Hour,
		PebbleDir:             filepath.Join(t.TempDir(), "resurrect-race"),
		PebbleOverlayMaxItems: 10000,
	})
	require.NoError(t, err)
	defer func() { _ = s.Close() }()

	const iterations = 60
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_, _ = s.persistCommitted(false, false, false)
			}
		}
	}()

	for i := range iterations {
		key := fmt.Sprintf("race-tomb-%03d", i)
		run := idemTestRun(i + 1)
		// Claim with long TTL, immediately shorten via tombstone, advance past short TTL, sweep!
		_, st, err := s.Claim(ctx, "acct", key, run, 24*time.Hour)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, st)

		shortExp := clk.NowMS() + 1000
		require.NoError(t, s.TombstoneWithRunID(ctx, "acct", key, run, shortExp))
		clk.Advance(2 * time.Second)
		_ = s.SweepExpired()

		// After SweepExpired, the key must stay expired (NEVER resurrected as a 24h live claim!).
		_, curSt := s.Lookup("acct", key)
		require.Equal(t, IdemClaimNotFound, curSt, "iteration %d: key %s resurrected!", i, key)
	}
	close(stop)
	wg.Wait()

	// Final check across all iterations after a final flush.
	require.NoError(t, s.PersistCommitted())
	for i := range iterations {
		key := fmt.Sprintf("race-tomb-%03d", i)
		_, curSt := s.Lookup("acct", key)
		require.Equal(t, IdemClaimNotFound, curSt, "key %s resurrected after final persist", key)
	}
}

// TestIdemPebbleAsyncOverlayFlusherDoesNotStallApply checks that
// ApplyReplicatedWithCommit returns when the overlay crosses overlayMaxItems
// even while reclaimMu is locked.  the background flusher drains the overlay
// after reclaimMu unlocks.
func TestIdemPebbleAsyncOverlayFlusherDoesNotStallApply(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(6301))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()

	s, err := NewIdemStore(IdemStoreConfig{
		ShardID:               idemTestShard,
		Clock:                 clk,
		WALCoord:              coord,
		DefaultTTL:            24 * time.Hour,
		CommitTracking:        true,
		StartFenced:           true,
		PebbleDir:             filepath.Join(t.TempDir(), "async-flusher"),
		PebbleOverlayMaxItems: 4,
	})
	require.NoError(t, err)
	defer func() { _ = s.Close() }()

	_, err = s.AppendTermBarrier(1)
	require.NoError(t, err)
	s.UnfenceFollower(1)

	claims := make([]idemTestClaim, 10)
	for i := range claims {
		claims[i] = idemTestClaim{key: fmt.Sprintf("async-%d", i), run: idemTestRun(i + 1)}
	}
	recs := idemPrimaryRecords(t, clk, claims, nil)

	// Hold the runtime reclaim lock to simulate an in-flight ReclaimWAL/flush.
	entered := make(chan struct{})
	release := make(chan struct{})
	reclaimHeld := make(chan struct{})
	go func() {
		defer close(reclaimHeld)
		_ = s.rt.WithReclaim(func() error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered

	done := make(chan error, 1)
	go func() {
		done <- s.ApplyReplicatedWithCommit(recs, recs[len(recs)-1].LSN)
	}()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		close(release)
		<-reclaimHeld
		t.Fatal("ApplyReplicatedWithCommit blocked on reclaim lock (maybePersistOverlay was synchronous!)")
	}
	close(release)
	<-reclaimHeld

	// Background flusher must drain overlayCount down to 0 asynchronously.
	require.Eventually(t, func() bool {
		return s.overlayCount.Load() == 0
	}, 3*time.Second, 10*time.Millisecond, "background overlay flusher should drain overlay")
}

// TestIdemPebblePersistedTermAndHashSyncAfterMemtableDrain checks a memtable
// drain with syncFlush=false followed by ReclaimWAL with syncFlush=true and
// no new writes.  persistedTerm, persistedLSN, and persistedHash must match
// the WAL metadata.
func TestIdemPebblePersistedTermAndHashSyncAfterMemtableDrain(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(6401))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()

	s, err := NewIdemStore(IdemStoreConfig{
		ShardID:               idemTestShard,
		Clock:                 clk,
		WALCoord:              coord,
		DefaultTTL:            24 * time.Hour,
		PebbleDir:             filepath.Join(t.TempDir(), "persisted-meta-sync"),
		PebbleOverlayMaxItems: 1000,
	})
	require.NoError(t, err)
	defer func() { _ = s.Close() }()

	_, err = s.AppendTermBarrier(3)
	require.NoError(t, err)
	_, st, err := s.Claim(ctx, "acct", "k1", idemTestRun(1), 24*time.Hour)
	require.NoError(t, err)
	require.Equal(t, IdemClaimCreated, st)

	wantTerm, wantLSN, _, wantHash := s.WALState()
	require.Equal(t, uint64(3), wantTerm)
	require.Greater(t, wantLSN, uint64(0))
	require.NotZero(t, wantHash)

	// Step 1: memtable-only drain (syncFlush=false).
	_, err = s.persistCommitted(false, false, false)
	require.NoError(t, err)
	require.Equal(t, wantLSN, s.pebble.appliedMemLSN.Load())
	require.Zero(t, s.pebble.persistedLSN.Load())

	// Step 2: ReclaimWAL() (syncFlush=true) with ZERO new writes.
	require.NoError(t, s.ReclaimWAL())
	require.Equal(t, wantLSN, s.pebble.persistedLSN.Load())
	require.Equal(t, wantTerm, s.pebble.persistedTerm.Load())
	require.Equal(t, wantHash, s.pebble.persistedHash.Load())
}

// TestNodeMountIdemPebbleFSWithoutDataDir checks that NodeConfig.IdemPebbleFS
// works with an empty DataDir and nil ShardFSFactory.
func TestNodeMountIdemPebbleFSWithoutDataDir(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	mt := NewMemTransport(clk)
	const (
		nodeID   = "n-idem-vfs"
		nodeAddr = "n-idem-vfs:9000"
		bootID   = "n-idem-vfs-boot-1"
	)
	_, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{{
			ID:         nodeID,
			Addr:       nodeAddr,
			AZ:         "az-a",
			BootID:     bootID,
			Voter:      true,
			ShardKinds: NewShardKindSet(ShardKindIdem),
		}},
		RF:            1,
		NumRunShards:  0,
		NumIdemShards: 1,
		LeaseTTLMS:    (24 * time.Hour).Milliseconds(),
	})
	require.NoError(t, err)

	node, err := NewNode(NodeConfig{
		NodeID:       nodeID,
		Addr:         nodeAddr,
		AZ:           "az-a",
		BootID:       bootID,
		Voter:        true,
		RF:           1,
		ShardKinds:   NewShardKindSet(ShardKindIdem),
		WALFS:        sim.NewSimFS(sim.NewRand(6501)),
		IdemPebbleFS: vfs.NewMem(),
		Clock:        clk,
		Coordinator:  coord,
		Transport:    mt.Client(nodeAddr),
		KeyTTL:       24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = node.Close() }()

	mt.Register(nodeAddr, node.HandleRPC)
	require.NoError(t, node.Start(ctx))

	tbl := coord.Table()
	require.Len(t, tbl.Shards, 1)
	for _, sr := range tbl.Shards {
		ms := node.replicas[sr.ShardID]
		require.NotNil(t, ms)
		require.NotNil(t, ms.idem)
		require.Equal(t, IdemPebbleSnapshotEngineTag, ms.idem.FileSnapshotStore().SnapshotEngineTag(), "IdemPebbleFS with empty DataDir must mount Pebble backend")
	}
}

// TestIdemPebblePropagatesErrorsOnClosedDB checks that
// deleteKeysFromPebbleStripeLocked, TombstoneWithRunID, and applyRecordMemory
// return Pebble errors to the caller.
func TestIdemPebblePropagatesErrorsOnClosedDB(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	s, err := NewIdemStore(IdemStoreConfig{
		ShardID:               idemTestShard,
		Clock:                 clk,
		DefaultTTL:            24 * time.Hour,
		PebbleDir:             filepath.Join(t.TempDir(), "err-prop"),
		PebbleOverlayMaxItems: 1000,
	})
	require.NoError(t, err)
	defer func() { _ = s.Close() }()

	run1 := idemTestRun(1)
	_, st, err := s.Claim(ctx, "acct", "k-exp", run1, time.Second)
	require.NoError(t, err)
	require.Equal(t, IdemClaimCreated, st)

	// Advance past expiry while entry is still in overlay, then close Pebble DB
	// underneath (simulating fenced/installing window where p.db == nil).
	clk.Advance(5 * time.Second)
	s.pebble.writeMu.Lock()
	require.NoError(t, s.pebble.closeDBLocked())
	s.pebble.writeMu.Unlock()

	// deleteKeysFromPebbleStripeLocked must return ErrFenced when p.db == nil.
	mk := idemMapKey{accountID: "acct", key: "k-exp"}
	require.ErrorIs(t, s.pebble.deleteKeysFromPebbleStripeLocked([]idemMapKey{mk}), engine.ErrFenced)

	// TombstoneWithRunID must propagate ErrFenced and NOT delete the overlay entry.
	err = s.TombstoneWithRunID(ctx, "acct", "k-exp", run1, clk.NowMS()+time.Hour.Milliseconds())
	require.ErrorIs(t, err, engine.ErrFenced)
	stripe := &s.stripes[idemStripeIndex("acct", "k-exp")]
	stripe.mu.RLock()
	_, stillInOverlay := stripe.entries[mk]
	stripe.mu.RUnlock()
	require.True(t, stillInOverlay, "overlay entry must not be deleted when Pebble delete fails")

	// applyRecordMemory must propagate ErrFenced when pebble.get fails while
	// a snapshot floor pin requires loading the prior entry from Pebble.
	_, unpin := s.pinSnapFloor()
	defer unpin()
	payload := encodeIdemWALPayload(idemWALOpClaim, "acct", "k-new", idemTestRun(2), clk.NowMS()+time.Hour.Milliseconds())
	rec := wal.Record{
		ShardID: idemTestShard,
		Type:    wal.RecUpdateMeta,
		LSN:     s.CommittedLSN() + 10,
		Payload: payload,
	}
	require.ErrorIs(t, s.applyRecordMemory(rec), engine.ErrFenced)
}

// TestIdemPebblePersistCommittedDoesNotBlockApplyOrStripes verifies that an
// in-flight persistCommitted / ReclaimWAL paused on Pebble's writeMu never
// holds applyMu or stripe locks, so follower ApplyReplicatedWithCommit and
// stripe lookups/writes continue unimpeded during Pebble writes and flushes.
func TestIdemPebblePersistCommittedDoesNotBlockApplyOrStripes(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(6601))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()

	s, err := NewIdemStore(IdemStoreConfig{
		ShardID:               idemTestShard,
		Clock:                 clk,
		WALCoord:              coord,
		DefaultTTL:            24 * time.Hour,
		CommitTracking:        true,
		StartFenced:           true,
		PebbleDir:             filepath.Join(t.TempDir(), "nonblocking-persist"),
		PebbleOverlayMaxItems: 10000,
	})
	require.NoError(t, err)
	defer func() { _ = s.Close() }()

	_, err = s.AppendTermBarrier(1)
	require.NoError(t, err)
	s.UnfenceFollower(1)

	// Populate entries across all 16 stripes.
	const initialKeys = 256
	const concurrentKeys = 64
	allClaims := make([]idemTestClaim, initialKeys+concurrentKeys)
	for i := range allClaims {
		allClaims[i] = idemTestClaim{
			key: fmt.Sprintf("nb-key-%04d", i),
			run: idemTestRun(i + 1),
		}
	}
	allRecs := idemPrimaryRecords(t, clk, allClaims, nil)

	initRecs := allRecs[:initialKeys]
	concRecs := allRecs[initialKeys:]
	require.NoError(t, s.ApplyReplicatedWithCommit(initRecs, initRecs[len(initRecs)-1].LSN))

	// Hold p.writeMu so ReclaimWAL -> persistCommitted blocks right before
	// applying the first stripe chunk to Pebble.
	s.pebble.writeMu.Lock()
	reclaimEntered := make(chan struct{})
	sim.SetPointHook(func(point string) {
		if point == "shard.reclaim.before_checkpoint" {
			select {
			case <-reclaimEntered:
			default:
				close(reclaimEntered)
			}
		}
	})
	defer sim.SetPointHook(nil)
	reclaimDone := make(chan error, 1)
	go func() {
		reclaimDone <- s.ReclaimWAL()
	}()

	// Wait until ReclaimWAL has acquired the runtime reclaim lock and reached checkpoint.
	select {
	case <-reclaimEntered:
	case <-time.After(2 * time.Second):
		sim.SetPointHook(nil)
		s.pebble.writeMu.Unlock()
		t.Fatal("ReclaimWAL did not reach checkpoint")
	}
	sim.SetPointHook(nil)

	// Give ReclaimWAL time to pass the brief entry snapshot and block on p.writeMu.
	time.Sleep(25 * time.Millisecond)

	// applyMu and all 16 stripe locks MUST be free while persistCommitted waits on Pebble.
	applyDone := make(chan error, 1)
	go func() {
		applyDone <- s.ApplyReplicatedWithCommit(concRecs, concRecs[len(concRecs)-1].LSN)
	}()

	select {
	case err := <-applyDone:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		s.pebble.writeMu.Unlock()
		t.Fatal("ApplyReplicatedWithCommit blocked while persistCommitted waited on Pebble writeMu")
	}

	// Lookups across all stripes must also succeed immediately while writeMu is held.
	for i := range initialKeys + concurrentKeys {
		id, st, lErr := s.LookupContext(ctx, "acct", fmt.Sprintf("nb-key-%04d", i))
		require.NoError(t, lErr)
		require.Equal(t, IdemClaimExists, st)
		require.Equal(t, idemTestRun(i+1), id)
	}

	// Release writeMu and verify ReclaimWAL finishes cleanly.
	s.pebble.writeMu.Unlock()
	select {
	case err := <-reclaimDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("ReclaimWAL did not finish after releasing writeMu")
	}

	// Drain remaining concurrent entries and verify every key is durable in Pebble.
	require.NoError(t, s.ReclaimWAL())
	require.Equal(t, int64(0), s.overlayCount.Load())
	for i := range initialKeys + concurrentKeys {
		id, st, lErr := s.LookupContext(ctx, "acct", fmt.Sprintf("nb-key-%04d", i))
		require.NoError(t, lErr)
		require.Equal(t, IdemClaimExists, st)
		require.Equal(t, idemTestRun(i+1), id)
	}
}

// TestIdemPebbleTombstoneDeleteGenPreventsStaleResurrection verifies that a
// concurrent TombstoneWithRunID deleting an expired entry from Pebble (which
// increments st.pebbleDelGen) prevents an in-flight chunked persistCommitted
// pass from writing a stale pre-delete copy into Pebble.
func TestIdemPebbleTombstoneDeleteGenPreventsStaleResurrection(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(6701))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()

	s, err := NewIdemStore(IdemStoreConfig{
		ShardID:               idemTestShard,
		Clock:                 clk,
		WALCoord:              coord,
		DefaultTTL:            24 * time.Hour,
		PebbleDir:             filepath.Join(t.TempDir(), "delgen-race"),
		PebbleOverlayMaxItems: 10000,
	})
	require.NoError(t, err)
	defer func() { _ = s.Close() }()

	const iterations = 80
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_, _ = s.persistCommitted(false, false, false)
			}
		}
	}()

	for i := range iterations {
		key := fmt.Sprintf("delgen-k-%03d", i)
		run := idemTestRun(i + 1)
		_, st, err := s.Claim(ctx, "acct", key, run, 24*time.Hour)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, st)

		// Shorten expiry via tombstone, advance past expiry, and invoke
		// TombstoneWithRunID again to trigger the expired-entry Pebble delete path.
		shortExp := clk.NowMS() + 1000
		require.NoError(t, s.TombstoneWithRunID(ctx, "acct", key, run, shortExp))
		clk.Advance(2 * time.Second)
		require.NoError(t, s.TombstoneWithRunID(ctx, "acct", key, run, clk.NowMS()-1))

		_, curSt := s.Lookup("acct", key)
		require.Equal(t, IdemClaimNotFound, curSt, "iteration %d: key %s resurrected after TombstoneWithRunID delete", i, key)
	}
	close(stop)
	wg.Wait()

	require.NoError(t, s.PersistCommitted())
	for i := range iterations {
		key := fmt.Sprintf("delgen-k-%03d", i)
		_, curSt := s.Lookup("acct", key)
		require.Equal(t, IdemClaimNotFound, curSt, "key %s resurrected after final PersistCommitted", key)
	}
}
