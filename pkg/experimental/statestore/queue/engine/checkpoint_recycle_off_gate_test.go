package engine

import (
	"context"
	"encoding/binary"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// recycleWriteFS calls onRecycle before each write of a free block header,
// which is the first disk write of a cold block recycle.
type recycleWriteFS struct {
	sys.FileStore
	mu        sync.Mutex
	onRecycle func()
}

func (fs *recycleWriteFS) setOnRecycle(fn func()) {
	fs.mu.Lock()
	fs.onRecycle = fn
	fs.mu.Unlock()
}

func (fs *recycleWriteFS) Open(name string) (sys.File, error) {
	f, err := fs.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &recycleWriteFile{
		File: f,
		fs:   fs,
	}, nil
}

type recycleWriteFile struct {
	sys.File
	fs *recycleWriteFS
}

func (f *recycleWriteFile) Pwrite(p []byte, off int64) (int, error) {
	if off == 0 && len(p) > 5 &&
		binary.LittleEndian.Uint32(p[0:4]) == coldqueue.BlockHeaderMagic &&
		coldqueue.BlockType(p[5]) == coldqueue.BlockTypeFree {
		f.fs.mu.Lock()
		fn := f.fs.onRecycle
		f.fs.mu.Unlock()
		if fn != nil {
			fn()
		}
	}
	return f.File.Pwrite(p, off)
}

// a checkpoint recycles the previous 0x13 chain and the cold blocks retired
// before its cut.  the recycle writes and syncs each block, so it must run
// with coldGateMu unlocked, else refills and spills wait for that disk I/O.
// the reclaim mutex stays locked, so Close and a restore wait for it.
func TestCheckpointRecyclesWithColdGateUnlocked(t *testing.T) {
	var fs *recycleWriteFS
	_, tbl, clk, _, _, _ := openHookColdEnv(t, 9200, func(o *coldqueue.Options) {
		fs = &recycleWriteFS{FileStore: o.FS}
		o.FS = fs
	}, nil)
	ctx := context.Background()

	ptr := makePtr(7, 1, 1)
	enqueue := func(i int) {
		now := clk.NowMS()
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  fmt.Appendf(nil, "recycle-%d", i),
			GroupID: makeGroupIDWithTS(now, uint64(i)),
			AtMS:    now,
			Payload: make([]byte, 512),
		})
		require.NoError(t, err)
	}
	checkpoint := func() {
		_, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.AppliedLSN())
		require.NoError(t, err)
		require.True(t, wrote)
	}

	for i := range 16 {
		enqueue(i)
	}
	checkpoint()

	var recycles, gateLocked, reclaimUnlocked int
	fs.setOnRecycle(func() {
		recycles++
		if tbl.coldGateMu.TryLock() {
			tbl.coldGateMu.Unlock()
		} else {
			gateLocked++
		}
		if tbl.reclaimMu.TryLock() {
			tbl.reclaimMu.Unlock()
			reclaimUnlocked++
		}
	})
	for i := 16; i < 20; i++ {
		enqueue(i)
	}
	checkpoint()
	fs.setOnRecycle(nil)

	require.Positive(t, recycles, "the checkpoint recycled no block")
	require.Zero(t, gateLocked, "coldGateMu was locked during %d of %d recycles", gateLocked, recycles)
	require.Zero(t, reclaimUnlocked, "reclaimMu was unlocked during %d of %d recycles", reclaimUnlocked, recycles)
	require.Positive(t, tbl.ColdGateStats().Phases[ColdGateRecycle].Count)
}

// the snapshot pin keeps coldGateMu locked through its checkpoint.  it must
// still recycle the blocks that its commit freed, else the previous 0x13 chain
// keeps its disk space until a restart.
func TestSnapshotPinCheckpointRecycles(t *testing.T) {
	var fs *recycleWriteFS
	_, tbl, clk, _, _, _ := openHookColdEnv(t, 9201, func(o *coldqueue.Options) {
		fs = &recycleWriteFS{FileStore: o.FS}
		o.FS = fs
	}, nil)
	ctx := context.Background()

	ptr := makePtr(7, 2, 2)
	for i := range 4 {
		now := clk.NowMS()
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  fmt.Appendf(nil, "pin-%d", i),
			GroupID: makeGroupIDWithTS(now, uint64(i)),
			AtMS:    now,
			Payload: []byte("p"),
		})
		require.NoError(t, err)
		if i == 1 {
			_, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.AppliedLSN())
			require.NoError(t, err)
			require.True(t, wrote)
		}
	}

	var recycles int
	fs.setOnRecycle(func() { recycles++ })
	tbl.reclaimMu.Lock()
	tbl.coldGateMu.Lock()
	tbl.SetPersistedCommitLSN(tbl.AppliedLSN())
	_, wrote, err := tbl.checkpointCutUnderColdGateLocked(ctx, nil)
	tbl.coldGateMu.Unlock()
	tbl.reclaimMu.Unlock()
	fs.setOnRecycle(nil)
	require.NoError(t, err)
	require.True(t, wrote)
	require.Positive(t, recycles, "the snapshot pin checkpoint recycled no block")
}
