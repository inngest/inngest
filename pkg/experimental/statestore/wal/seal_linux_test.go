package wal_test

import (
	"path/filepath"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestSealReleasesPreallocatedBlocks(t *testing.T) {
	dir := t.TempDir()
	fs, err := sys.NewOSFileStore(dir)
	require.NoError(t, err)
	const segmentBytes = 8 << 20
	w, err := wal.Open(fs, wal.WithSegmentBytes(segmentBytes))
	require.NoError(t, err)
	defer w.Close()
	_, err = w.AppendSync(wal.Record{Type: wal.RecKVOp, ShardID: 1, Term: 1})
	require.NoError(t, err)

	allocated := func() int64 {
		var st unix.Stat_t
		require.NoError(t, unix.Stat(filepath.Join(dir, "wal-00000001.seg"), &st))
		return st.Blocks * 512
	}
	before := allocated()
	if before < segmentBytes {
		t.Skip("filesystem did not reserve the segment")
	}
	require.NoError(t, w.SealActiveSegment())
	after := allocated()
	t.Logf("allocated bytes before seal %d, after seal %d", before, after)
	require.Less(t, after, int64(segmentBytes))
}
