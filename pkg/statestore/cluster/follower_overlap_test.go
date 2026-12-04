package cluster_test

import (
	"fmt"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/cluster"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/stretchr/testify/require"
)

type countingFileStore struct {
	inner  sys.FileStore
	opens  atomic.Int64
	preads atomic.Int64
}

func (c *countingFileStore) Open(name string) (sys.File, error) {
	c.opens.Add(1)
	f, err := c.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &countingFile{inner: f, preads: &c.preads}, nil
}

func (c *countingFileStore) Remove(name string) error              { return c.inner.Remove(name) }
func (c *countingFileStore) Rename(oldName, newName string) error  { return c.inner.Rename(oldName, newName) }
func (c *countingFileStore) List() ([]string, error)               { return c.inner.List() }
func (c *countingFileStore) SyncDir() error                        { return c.inner.SyncDir() }

func (c *countingFileStore) Lock(name string) (io.Closer, error) {
	if l, ok := c.inner.(sys.Locker); ok {
		return l.Lock(name)
	}
	return io.NopCloser(nil), nil
}

func (c *countingFileStore) resetCounts() {
	c.opens.Store(0)
	c.preads.Store(0)
}

type countingFile struct {
	inner  sys.File
	preads *atomic.Int64
}

func (f *countingFile) Pread(p []byte, off int64) (int, error) {
	f.preads.Add(1)
	return f.inner.Pread(p, off)
}

func (f *countingFile) Pwrite(p []byte, off int64) (int, error) { return f.inner.Pwrite(p, off) }
func (f *countingFile) Fdatasync() error                        { return f.inner.Fdatasync() }
func (f *countingFile) Truncate(size int64) error               { return f.inner.Truncate(size) }
func (f *countingFile) Size() (int64, error)                    { return f.inner.Size() }
func (f *countingFile) Close() error                            { return f.inner.Close() }

func openCountingFollower(
	t *testing.T,
	clk *sim.SimClock,
	seed uint64,
	segBytes int64,
) (*cluster.Follower, *engine.Engine, *wal.WAL, *countingFileStore, func()) {
	t.Helper()
	cfs := &countingFileStore{inner: sim.NewSimFS(sim.NewRand(seed))}
	w, err := wal.Open(cfs,
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(segBytes),
	)
	require.NoError(t, err)
	wc := wal.NewNodeWALCoordinator(w, clk)
	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithSharedWAL(wc),
		engine.WithCommitTracking(true),
		engine.WithStartFenced(true),
		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	require.NoError(t, err)
	f := cluster.NewFollower(1, eng, clk)
	f.SetWAL(w)
	cleanup := func() {
		_ = eng.Close()
		_ = wc.Close()
	}
	return f, eng, w, cfs, cleanup
}

// TestFollowerOverlapVerificationSingleWALScan verifies that an overlapping
// batch whose records have been evicted from Follower.recentHistory executes at
// most a single batched WAL.ReplayShardRange scan instead of scanning per
// record, while still rejecting corrupted terms, prefix hashes, and missing
// records with NeedTruncate.
func TestFollowerOverlapVerificationSingleWALScan(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_767_200_000, 0))
	const (
		totalRecords  = 6000
		batchSize     = 500
		overlapStart  = 100 // 1-indexed LSN (index 99), evicted from recentHistory (limit 4096)
		overlapCount  = 500 // LSNs 100..599
		segmentBytes  = 16 << 10
	)

	f, eng, w, cfs, cleanup := openCountingFollower(t, clk, 7101, segmentBytes)
	defer cleanup()

	// Build 6,000 contiguous records across multiple WAL segments so records
	// 1..1904 are evicted from the follower's in-memory recentHistory cache.
	terms := make([]uint64, totalRecords)
	for i := range terms {
		terms[i] = uint64(i + 1)
	}
	recs := barrierRecords(0, 0, 0, terms)
	require.Len(t, recs, totalRecords)

	for start := 0; start < len(recs); start += batchSize {
		end := min(start+batchSize, len(recs))
		last := recs[end-1]
		f.UpdateMembership(1, last.Term)
		var prevLSN, prevHash uint64
		if start > 0 {
			prevLSN = recs[start-1].LSN
			prevHash = recs[start-1].PrefixHash
		}
		ack := f.HandleBatch(cluster.ReplBatchMsg{
			ShardID:            1,
			Epoch:              1,
			Term:               last.Term,
			LeaderCommittedLSN: last.LSN,
			PrevLSN:            prevLSN,
			PrevPrefixHash:     prevHash,
			Records:            recs[start:end],
		})
		require.True(t, ack.OK, "seed batch [%d:%d] failed: %s", start, end, ack.ErrMsg)
	}

	require.Equal(t, uint64(totalRecords), eng.CommittedLSN())

	// Confirm the WAL actually spans multiple segments.
	files, err := cfs.List()
	require.NoError(t, err)
	require.Greater(t, len(files), 3, "expected multiple WAL segments for %d records", totalRecords)

	overlapRecs := recs[overlapStart-1 : overlapStart-1+overlapCount]
	require.Equal(t, uint64(overlapStart), overlapRecs[0].LSN)
	require.Equal(t, uint64(overlapStart+overlapCount-1), overlapRecs[len(overlapRecs)-1].LSN)

	// Measure the exact Open and Pread cost of ONE ReplayShardRange scan over
	// [100, 599] as our baseline.
	cfs.resetCounts()
	var baselineSeen int
	err = w.ReplayShardRange(1, overlapRecs[0].LSN, overlapRecs[len(overlapRecs)-1].LSN, func(_ wal.Record) error {
		baselineSeen++
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, overlapCount, baselineSeen)
	singleScanOpens := cfs.opens.Load()
	singleScanPreads := cfs.preads.Load()
	require.Positive(t, singleScanPreads, "expected WAL scan to perform Pread calls")

	// 1. Exact overlapping re-delivery of 500 evicted records must succeed with
	// exactly ONE WAL scan (not 500 scans).
	cfs.resetCounts()
	ack := f.HandleBatch(cluster.ReplBatchMsg{
		ShardID:            1,
		Epoch:              1,
		Term:               recs[totalRecords-1].Term,
		LeaderCommittedLSN: recs[totalRecords-1].LSN,
		PrevLSN:            recs[overlapStart-2].LSN,
		PrevPrefixHash:     recs[overlapStart-2].PrefixHash,
		Records:            overlapRecs,
	})
	require.True(t, ack.OK, ack.ErrMsg)
	require.False(t, ack.NeedTruncate)
	require.False(t, ack.NeedCatchup)
	require.Equal(t, uint64(totalRecords), ack.DurableLSN)
	require.Equal(t, singleScanOpens, cfs.opens.Load(), "expected a single WAL scan (opens)")
	require.Equal(t, singleScanPreads, cfs.preads.Load(), "expected a single WAL scan (preads)")

	// 2. Corrupted Term in the middle of the overlapping batch (still <= local
	// lastTerm so it reaches WAL verification) must return NeedTruncate using a
	// single WAL scan.
	badTermBatch := append([]wal.Record(nil), overlapRecs...)
	mid := len(badTermBatch) / 2
	badTermBatch[mid].Term--
	cfs.resetCounts()
	ack = f.HandleBatch(cluster.ReplBatchMsg{
		ShardID:            1,
		Epoch:              1,
		Term:               recs[totalRecords-1].Term,
		LeaderCommittedLSN: recs[totalRecords-1].LSN,
		PrevLSN:            recs[overlapStart-2].LSN,
		PrevPrefixHash:     recs[overlapStart-2].PrefixHash,
		Records:            badTermBatch,
	})
	require.False(t, ack.OK)
	require.True(t, ack.NeedTruncate)
	require.Contains(t, ack.ErrMsg, fmt.Sprintf("overlap wal term mismatch at lsn %d", badTermBatch[mid].LSN))
	require.Equal(t, singleScanOpens, cfs.opens.Load(), "expected a single WAL scan on term mismatch")
	require.Equal(t, singleScanPreads, cfs.preads.Load(), "expected a single WAL scan on term mismatch")

	// 3. Corrupted PrefixHash in the middle of the overlapping batch must return
	// NeedTruncate using a single WAL scan.
	badHashBatch := append([]wal.Record(nil), overlapRecs...)
	badHashBatch[mid].PrefixHash ^= 1
	cfs.resetCounts()
	ack = f.HandleBatch(cluster.ReplBatchMsg{
		ShardID:            1,
		Epoch:              1,
		Term:               recs[totalRecords-1].Term,
		LeaderCommittedLSN: recs[totalRecords-1].LSN,
		PrevLSN:            recs[overlapStart-2].LSN,
		PrevPrefixHash:     recs[overlapStart-2].PrefixHash,
		Records:            badHashBatch,
	})
	require.False(t, ack.OK)
	require.True(t, ack.NeedTruncate)
	require.Contains(t, ack.ErrMsg, fmt.Sprintf("overlap wal prefix hash mismatch at lsn %d", badHashBatch[mid].LSN))
	require.Equal(t, singleScanOpens, cfs.opens.Load(), "expected a single WAL scan on prefix hash mismatch")
	require.Equal(t, singleScanPreads, cfs.preads.Load(), "expected a single WAL scan on prefix hash mismatch")

	// 4. Reclaim early WAL segments so records 100..599 are missing from disk
	// while still below durableLSN (and not anchored at durableLSN). Re-delivery
	// must fail with NeedTruncate.
	require.NoError(t, w.SetCheckpoint(1, uint64(totalRecords-100)))
	reclaimed, err := w.Reclaim(func(uint32) uint64 { return uint64(totalRecords - 100) }, 0)
	require.NoError(t, err)
	require.Positive(t, reclaimed, "expected early WAL segments to be reclaimed")

	cfs.resetCounts()
	ack = f.HandleBatch(cluster.ReplBatchMsg{
		ShardID:            1,
		Epoch:              1,
		Term:               recs[totalRecords-1].Term,
		LeaderCommittedLSN: recs[totalRecords-1].LSN,
		PrevLSN:            recs[overlapStart-2].LSN,
		PrevPrefixHash:     recs[overlapStart-2].PrefixHash,
		Records:            overlapRecs,
	})
	require.False(t, ack.OK)
	require.True(t, ack.NeedTruncate)
	require.Contains(t, ack.ErrMsg, fmt.Sprintf("unable to verify overlapping record at lsn %d", overlapRecs[0].LSN))
}

// TestFollowerOverlapVerificationResetAnchorFallback verifies that the batched
// overlap check preserves RecShardReset anchor validation when the reset anchor
// LSN has been evicted from Follower.recentHistory.
func TestFollowerOverlapVerificationResetAnchorFallback(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_767_210_000, 0))
	const (
		resetLSN     = uint64(500)
		resetTerm    = uint64(500)
		resetHash    = uint64(0xCAFEBABE12345678)
		postResetCnt = 5000 // > followerHistoryLimit (4096) so resetLSN is evicted
		batchSize    = 500
	)

	f, _, w, cfs, cleanup := openCountingFollower(t, clk, 7102, 16<<10)
	defer cleanup()

	require.NoError(t, w.AppendShardReset(1, resetTerm, resetLSN, resetHash))
	f.SyncFromStore()

	terms := make([]uint64, postResetCnt)
	for i := range terms {
		terms[i] = resetTerm + uint64(i+1)
	}
	postRecs := barrierRecords(resetTerm, resetLSN, resetHash, terms)
	require.Len(t, postRecs, postResetCnt)

	for start := 0; start < len(postRecs); start += batchSize {
		end := min(start+batchSize, len(postRecs))
		last := postRecs[end-1]
		f.UpdateMembership(1, last.Term)
		prevLSN, prevHash := resetLSN, resetHash
		if start > 0 {
			prevLSN = postRecs[start-1].LSN
			prevHash = postRecs[start-1].PrefixHash
		}
		ack := f.HandleBatch(cluster.ReplBatchMsg{
			ShardID:            1,
			Epoch:              1,
			Term:               last.Term,
			LeaderCommittedLSN: last.LSN,
			PrevLSN:            prevLSN,
			PrevPrefixHash:     prevHash,
			Records:            postRecs[start:end],
		})
		require.True(t, ack.OK, "post-reset batch [%d:%d] failed: %s", start, end, ack.ErrMsg)
	}

	// Build an overlapping batch starting right at the evicted reset anchor LSN
	// followed by 200 post-reset evicted records.
	anchorRec := wal.Record{
		Type:       wal.RecTermBarrier,
		ShardID:    1,
		Term:       resetTerm,
		LSN:        resetLSN,
		PrefixHash: resetHash,
	}
	overlapWithAnchor := append([]wal.Record{anchorRec}, postRecs[:200]...)
	topTerm := postRecs[len(postRecs)-1].Term
	topLSN := postRecs[len(postRecs)-1].LSN

	// Baseline single WAL scan over [resetLSN, resetLSN+200].
	cfs.resetCounts()
	err := w.ReplayShardRange(1, resetLSN, postRecs[199].LSN, func(_ wal.Record) error { return nil })
	require.NoError(t, err)
	singleScanPreads := cfs.preads.Load()

	// Matching reset anchor + post-reset records must pass in a single WAL scan.
	cfs.resetCounts()
	ack := f.HandleBatch(cluster.ReplBatchMsg{
		ShardID:            1,
		Epoch:              1,
		Term:               topTerm,
		LeaderCommittedLSN: topLSN,
		Records:            overlapWithAnchor,
	})
	require.True(t, ack.OK, ack.ErrMsg)
	require.Equal(t, singleScanPreads, cfs.preads.Load(), "expected single WAL scan with reset anchor")

	// Mismatched reset anchor hash must be rejected with NeedTruncate.
	badAnchorBatch := append([]wal.Record(nil), overlapWithAnchor...)
	badAnchorBatch[0].PrefixHash ^= 0xFF
	ack = f.HandleBatch(cluster.ReplBatchMsg{
		ShardID:            1,
		Epoch:              1,
		Term:               topTerm,
		LeaderCommittedLSN: topLSN,
		Records:            badAnchorBatch,
	})
	require.False(t, ack.OK)
	require.True(t, ack.NeedTruncate)
	require.Contains(t, ack.ErrMsg, fmt.Sprintf("overlap wal reset anchor prefix hash mismatch at lsn %d", resetLSN))

	// Mismatched reset anchor term must be rejected with NeedTruncate.
	badAnchorTermBatch := append([]wal.Record(nil), overlapWithAnchor...)
	badAnchorTermBatch[0].Term--
	ack = f.HandleBatch(cluster.ReplBatchMsg{
		ShardID:            1,
		Epoch:              1,
		Term:               topTerm,
		LeaderCommittedLSN: topLSN,
		Records:            badAnchorTermBatch,
	})
	require.False(t, ack.OK)
	require.True(t, ack.NeedTruncate)
	require.Contains(t, ack.ErrMsg, fmt.Sprintf("overlap wal reset anchor term mismatch at lsn %d", resetLSN))
}
