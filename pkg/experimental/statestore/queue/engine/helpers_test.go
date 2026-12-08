package engine

import (
	"context"
	"encoding/binary"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// openRealEnv creates a real *wal.WAL + real *coldqueue.ODirectFIFOWheelStore
// + *Shard on deterministic SimFS instances with 4096-byte O_DIRECT alignment
// enforced, plus a reopen helper that simulates abrupt power loss via
// SimFS.Crash(PowerLossDropAll) without calling Close().
type realEnv struct {
	t        *testing.T
	walFS    *sim.SimFS
	coldFS   *sim.SimFS
	clk      *sim.SimClock
	w        *wal.WAL
	cold     *coldqueue.ODirectFIFOWheelStore
	sh       *Shard
	coldOpts coldqueue.Options
	shOpts   ShardOptions
}

func openRealEnv(
	t *testing.T,
	seed uint64,
	mutCold func(*coldqueue.Options),
	mutShard func(*ShardOptions),
) *realEnv {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(seed*19 + 3))
	coldFS := sim.NewSimFS(sim.NewRand(seed*37 + 5))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	cOpts := coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 64 << 10,
		MaxStagingBytes:       256 << 10,
	}
	if mutCold != nil {
		mutCold(&cOpts)
	}
	cold, err := coldqueue.Open(cOpts)
	if err != nil {
		_ = w.Close()
		t.Fatalf("coldqueue.Open: %v", err)
	}

	sOpts := ShardOptions{
		ShardID:                 11,
		VShard:                  11,
		WAL:                     w,
		Cold:                    cold,
		Clock:                   clk,
		MaxKHot:                 2,
		MinKHot:                 1,
		L0SlotMaxBytes:          1024,
		DefaultProvisionalTTLMS: 1000,
		DefaultLeaseTTLMS:       5000,
		PoisonOnFree:            true,
		AutoPersist:             true,
	}
	if mutShard != nil {
		mutShard(&sOpts)
	}
	sh, err := OpenShard(ctx, sOpts)
	if err != nil {
		_ = cold.Close()
		_ = w.Close()
		t.Fatalf("OpenShard: %v", err)
	}

	env := &realEnv{
		t:        t,
		walFS:    walFS,
		coldFS:   coldFS,
		clk:      clk,
		w:        w,
		cold:     cold,
		sh:       sh,
		coldOpts: cOpts,
		shOpts:   sOpts,
	}
	t.Cleanup(func() {
		if env.sh != nil {
			_ = env.sh.Close()
		}
		if env.cold != nil {
			_ = env.cold.Close()
		}
		if env.w != nil {
			_ = env.w.Close()
		}
	})
	return env
}

// crashAndReopen simulates abrupt power loss (NO Close() of WAL or Cold!)
// followed by full recovery from durable SimFS state.
func (e *realEnv) crashAndReopen(ctx context.Context) {
	e.t.Helper()
	e.walFS.Crash(sim.PowerLossDropAll)
	e.coldFS.Crash(sim.PowerLossDropAll)

	// Close old Go handles best-effort (releasing off-heap mmaps only; SimFS
	// already dropped unsynced pages on Crash).
	if e.sh != nil {
		if tbl := e.sh.Table(); tbl != nil {
			_ = tbl.Close()
		}
	}
	e.sh = nil
	e.cold = nil
	e.w = nil

	w, err := wal.Open(e.walFS, wal.WithClock(e.clk), wal.WithPerShardLSN(true))
	if err != nil {
		e.t.Fatalf("reopen wal.Open: %v", err)
	}
	cOpts := e.coldOpts
	cOpts.FS = e.coldFS
	cOpts.Clock = e.clk
	cold, err := coldqueue.Open(cOpts)
	if err != nil {
		_ = w.Close()
		e.t.Fatalf("reopen coldqueue.Open: %v", err)
	}
	sOpts := e.shOpts
	sOpts.WAL = w
	sOpts.Cold = cold
	sOpts.Clock = e.clk
	sh, err := OpenShard(ctx, sOpts)
	if err != nil {
		_ = cold.Close()
		_ = w.Close()
		e.t.Fatalf("reopen OpenShard: %v", err)
	}
	e.w = w
	e.cold = cold
	e.sh = sh
}

func perfTestPtr(acct, env, app, fn, bucket uint64) queue.PointerKey {
	var sc queue.ScopePath
	binary.BigEndian.PutUint64(sc.L1[:8], acct)
	binary.BigEndian.PutUint64(sc.L2[:8], env)
	binary.BigEndian.PutUint64(sc.L3[:8], app)
	binary.BigEndian.PutUint64(sc.L4[:8], fn)
	return queue.PointerKey{Scope: sc, BucketVer: 1, BucketID: bucket, KeyHash: bucket}
}

func makeScopedPtr(l1, l2, l3, l4 byte, bucketID, keyHash uint64) queue.PointerKey {
	var sp queue.ScopePath
	sp.L1[0] = l1
	sp.L2[0] = l2
	sp.L3[0] = l3
	sp.L4[0] = l4
	return queue.PointerKey{
		Scope:    sp,
		BucketID: bucketID,
		KeyHash:  keyHash,
	}
}

func makeScopeID(b byte) [16]byte {
	var id [16]byte
	id[0] = b
	return id
}
