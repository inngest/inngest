package queuev2

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// TestA18FixA_RestoreFromCheckpointCutDivergence verifies A18 Fix A:
//   - Split-disk / skewed snapshot where queue_v2_checkpoint.bin is ahead of
//     Pebble's durable StoreMeta.CheckpointSeq / AppliedCutSeq fails closed
//     with ErrCheckpointCutDiverged (wrapping shard.ErrNeedsCatchup).
//   - Normal crash strictly between Phase 2b (writeCheckpointFileAtomic) and
//     Phase 2c (CommitCheckpointCut) still succeeds because Phase 2a already
//     flushed StoreMeta.CheckpointSeq >= ckptSeq.
//   - Legacy 32-byte StoreMeta (without CheckpointSeq) is accepted when
//     AppliedWALSeq >= ckptWALSeq and rejected when AppliedWALSeq < ckptWALSeq.
func TestA18FixA_RestoreFromCheckpointCutDivergence(t *testing.T) {
	t.Run("SplitDiskRollbackToZeroOnOpen", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
		r := newTestReplica(t, 8801, clk, 88, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
			c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
		})
		defer r.close()

		ptr := streamA3Ptr(88, 1)
		if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("cold-1"),
			AtMS:    clk.NowMS() + 10_000,
			Payload: []byte("cold-1"),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		if _, err := r.part.Checkpoint(ctx); err != nil {
			t.Fatalf("Checkpoint: %v", err)
		}

		// Simulate split-disk crash: queue_v2_checkpoint.bin persists on partFS,
		// while Pebble rolls back to an empty database (StoreMeta=0, AppliedCutSeq=0).
		_ = r.part.Close()
		_ = r.cstore.Close()
		_ = r.clog.Close()
		if err := r.idxSpy.Apply(func(w coldstore.IndexWriter) error {
			var smK [coldstore.StoreMetaKeyLen]byte
			var cutK [coldstore.AppliedCutSeqKeyLen]byte
			if err := w.Delete(coldstore.EncodeStoreMetaKey(&smK)); err != nil {
				return err
			}
			return w.Delete(coldstore.EncodeAppliedCutSeqKey(&cutK))
		}, 0); err != nil {
			t.Fatalf("wipe Pebble meta: %v", err)
		}
		if err := r.idxSpy.Flush(ctx); err != nil {
			t.Fatalf("Flush: %v", err)
		}

		clog2, err := coldlog.Open(coldlog.Config{
			FS:          r.fs,
			Clock:       clk,
			IOPool:      r.ioPool,
			ReadPool:    r.readPool,
			PartitionID: 88,
			Epoch:       1,
		})
		if err != nil {
			t.Fatalf("coldlog.Open: %v", err)
		}
		defer clog2.Close()
		cs2, err := coldstore.Open(coldstore.Config{
			ColdLog: clog2,
			Index:   r.idxSpy,
			Clock:   clk,
		})
		if err != nil {
			t.Fatalf("coldstore.Open: %v", err)
		}
		defer cs2.Close()

		_, err = Open(ctx, Config{
			PartitionID:      88,
			OwnershipEpoch:   1,
			Role:             RolePrimary,
			ColdStore:        cs2,
			Index:            r.idxSpy,
			FS:               r.fs,
			Clock:            clk,
			DirectColdLeadMS: 1_000,
		})
		if !errors.Is(err, ErrCheckpointCutDiverged) || !errors.Is(err, shard.ErrNeedsCatchup) {
			t.Fatalf("Open with Pebble behind checkpoint.bin = %v, want ErrCheckpointCutDiverged / shard.ErrNeedsCatchup", err)
		}
	})

	t.Run("SplitDiskRollbackToEarlierCheckpointOnOpen", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
		r := newTestReplica(t, 8802, clk, 88, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
			c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
		})
		defer r.close()

		ptr := streamA3Ptr(88, 1)
		k1, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("cold-1"),
			AtMS:    clk.NowMS() + 10_000,
			Payload: []byte("cold-1"),
		})
		if err != nil {
			t.Fatalf("Enqueue 1: %v", err)
		}
		ckpt1, err := r.part.Checkpoint(ctx)
		if err != nil {
			t.Fatalf("Checkpoint 1: %v", err)
		}
		meta1 := r.cstore.StoreMeta()
		cut1Seq := r.cstore.AppliedCutSeq()
		cut1Gen := r.cstore.AppliedCutGen()

		if err := r.part.CancelItem(ctx, queue.CancelItemReq{Pointer: ptr, ItemIDHash: k1.ItemKey}); err != nil {
			t.Fatalf("CancelItem 1: %v", err)
		}
		if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("cold-2"),
			AtMS:    clk.NowMS() + 15_000,
			Payload: []byte("cold-2"),
		}); err != nil {
			t.Fatalf("Enqueue 2: %v", err)
		}
		ckpt2, err := r.part.Checkpoint(ctx)
		if err != nil {
			t.Fatalf("Checkpoint 2: %v", err)
		}
		if ckpt2.CheckpointSeq <= ckpt1.CheckpointSeq {
			t.Fatalf("expected ckpt2 (%d) > ckpt1 (%d)", ckpt2.CheckpointSeq, ckpt1.CheckpointSeq)
		}

		// Roll Pebble metadata back to ckpt1 while leaving checkpoint.bin at ckpt2.
		_ = r.part.Close()
		_ = r.cstore.Close()
		_ = r.clog.Close()
		if err := r.idxSpy.Apply(func(w coldstore.IndexWriter) error {
			var smK [coldstore.StoreMetaKeyLen]byte
			var smV [coldstore.StoreMetaValLen]byte
			var cutK [coldstore.AppliedCutSeqKeyLen]byte
			var cutV [coldstore.AppliedCutSeqValLen]byte
			if err := w.Set(coldstore.EncodeStoreMetaKey(&smK), coldstore.EncodeStoreMetaVal(&smV, meta1)); err != nil {
				return err
			}
			return w.Set(coldstore.EncodeAppliedCutSeqKey(&cutK), coldstore.EncodeAppliedCutMetaVal(&cutV, cut1Seq, cut1Gen))
		}, 0); err != nil {
			t.Fatalf("rollback Pebble meta: %v", err)
		}
		if err := r.idxSpy.Flush(ctx); err != nil {
			t.Fatalf("Flush: %v", err)
		}

		clog2, err := coldlog.Open(coldlog.Config{
			FS:          r.fs,
			Clock:       clk,
			IOPool:      r.ioPool,
			ReadPool:    r.readPool,
			PartitionID: 88,
			Epoch:       1,
		})
		if err != nil {
			t.Fatalf("coldlog.Open: %v", err)
		}
		defer clog2.Close()
		cs2, err := coldstore.Open(coldstore.Config{
			ColdLog: clog2,
			Index:   r.idxSpy,
			Clock:   clk,
		})
		if err != nil {
			t.Fatalf("coldstore.Open: %v", err)
		}
		defer cs2.Close()

		_, err = Open(ctx, Config{
			PartitionID:      88,
			OwnershipEpoch:   1,
			Role:             RolePrimary,
			ColdStore:        cs2,
			Index:            r.idxSpy,
			FS:               r.fs,
			Clock:            clk,
			DirectColdLeadMS: 1_000,
		})
		if !errors.Is(err, ErrCheckpointCutDiverged) || !errors.Is(err, shard.ErrNeedsCatchup) {
			t.Fatalf("Open with stale Pebble meta1 vs ckpt2 = %v, want ErrCheckpointCutDiverged / shard.ErrNeedsCatchup", err)
		}
	})

	t.Run("DirectRestoreSkewedPebbleRejectedWithoutClobbering", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
		src := newTestReplica(t, 8803, clk, 88, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
			c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
		})
		defer src.close()
		dst := newTestReplica(t, 8804, clk, 88, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
			c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
		})
		defer dst.close()

		ptr := streamA3Ptr(88, 1)
		if _, err := src.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("cold-src"),
			AtMS:    clk.NowMS() + 10_000,
			Payload: []byte("cold-src"),
		}); err != nil {
			t.Fatalf("src Enqueue: %v", err)
		}
		ckptSrc, err := src.part.Checkpoint(ctx)
		if err != nil {
			t.Fatalf("src Checkpoint: %v", err)
		}

		// Enqueue a hot item on dst so we can confirm rejected RestoreFromCheckpoint
		// does not wipe dst's in-memory state.
		if _, err := dst.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("hot-dst"),
			AtMS:    clk.NowMS(),
			Payload: []byte("hot-dst"),
		}); err != nil {
			t.Fatalf("dst Enqueue: %v", err)
		}

		err = dst.part.RestoreFromCheckpoint(ctx, ckptSrc.Data)
		if !errors.Is(err, ErrCheckpointCutDiverged) || !errors.Is(err, shard.ErrNeedsCatchup) {
			t.Fatalf("RestoreFromCheckpoint(cold ckpt on empty dst) = %v, want ErrCheckpointCutDiverged / shard.ErrNeedsCatchup", err)
		}
		if dst.part.Stats().HotItems != 1 {
			t.Fatalf("rejected RestoreFromCheckpoint clobbered dst HotItems=%d, want 1", dst.part.Stats().HotItems)
		}
	})

	t.Run("ValidPhase2bTo2cCrashStillSucceeds", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
		r := newTestReplica(t, 8805, clk, 88, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
			c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
		})
		defer r.close()

		ptr := streamA3Ptr(88, 1)
		if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("cold-midcut"),
			AtMS:    clk.NowMS() + 10_000,
			Payload: []byte("cold-midcut"),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}

		hookErr := errors.New("injected Phase 2c crash")
		r.part.beforeCommitCutHook = func() error { return hookErr }
		if _, err := r.part.Checkpoint(ctx); !errors.Is(err, hookErr) {
			t.Fatalf("Checkpoint = %v, want %v", err, hookErr)
		}
		if r.cstore.AppliedCutSeq() != 0 {
			t.Fatalf("expected AppliedCutSeq=0 before Phase 2c commit, got %d", r.cstore.AppliedCutSeq())
		}
		if r.cstore.StoreMeta().CheckpointSeq == 0 {
			t.Fatalf("expected Phase 2a StoreMeta.CheckpointSeq > 0")
		}

		// Reopen must accept because Phase 2a flushed StoreMeta.CheckpointSeq >= ckptSeq,
		// and RestoreFromCheckpoint finishes CommitCheckpointCut cleanly.
		crashAndReopenWithSpies(t, r, 88, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
			c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
		})
		if r.cstore.AppliedCutSeq() != uint64(r.part.CheckpointSeq()) {
			t.Fatalf("AppliedCutSeq=%d != CheckpointSeq=%d after mid-cut reopen", r.cstore.AppliedCutSeq(), r.part.CheckpointSeq())
		}
	})

	t.Run("Legacy32ByteStoreMetaCompatAndSkewReject", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
		r := newTestReplica(t, 8806, clk, 88, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
			c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
		})
		defer r.close()

		ptr := streamA3Ptr(88, 1)
		if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("cold-legacy"),
			AtMS:    clk.NowMS() + 10_000,
			Payload: []byte("cold-legacy"),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		info, err := r.part.Checkpoint(ctx)
		if err != nil {
			t.Fatalf("Checkpoint: %v", err)
		}
		meta := r.cstore.StoreMeta()

		writeLegacyMeta := func(appliedWAL uint64) {
			t.Helper()
			var smK [coldstore.StoreMetaKeyLen]byte
			var legacy [coldstore.LegacyStoreMetaValLen]byte
			binary.BigEndian.PutUint64(legacy[0:8], appliedWAL)
			binary.BigEndian.PutUint64(legacy[8:16], meta.NextQueueID)
			binary.BigEndian.PutUint64(legacy[16:24], meta.DurableDeltaSeq)
			binary.BigEndian.PutUint64(legacy[24:32], meta.NextSegID)
			var cutK [coldstore.AppliedCutSeqKeyLen]byte
			if err := r.idxSpy.Apply(func(w coldstore.IndexWriter) error {
				if err := w.Set(coldstore.EncodeStoreMetaKey(&smK), legacy[:]); err != nil {
					return err
				}
				return w.Delete(coldstore.EncodeAppliedCutSeqKey(&cutK))
			}, 0); err != nil {
				t.Fatalf("write legacy StoreMeta: %v", err)
			}
			if err := r.idxSpy.Flush(ctx); err != nil {
				t.Fatalf("Flush: %v", err)
			}
		}

		// Case 1: Legacy 32-byte StoreMeta with AppliedWALSeq == ckptWALSeq -> accepted.
		_ = r.part.Close()
		_ = r.cstore.Close()
		_ = r.clog.Close()
		writeLegacyMeta(info.CheckpointWALSeq)
		crashAndReopenWithSpies(t, r, 88, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
			c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
		})

		// Case 2: Legacy 32-byte StoreMeta with AppliedWALSeq < ckptWALSeq -> rejected.
		_ = r.part.Close()
		_ = r.cstore.Close()
		_ = r.clog.Close()
		writeLegacyMeta(info.CheckpointWALSeq - 1)
		clog2, err := coldlog.Open(coldlog.Config{
			FS:          r.fs,
			Clock:       clk,
			IOPool:      r.ioPool,
			ReadPool:    r.readPool,
			PartitionID: 88,
			Epoch:       1,
		})
		if err != nil {
			t.Fatalf("coldlog.Open: %v", err)
		}
		defer clog2.Close()
		cs2, err := coldstore.Open(coldstore.Config{
			ColdLog: clog2,
			Index:   r.idxSpy,
			Clock:   clk,
		})
		if err != nil {
			t.Fatalf("coldstore.Open: %v", err)
		}
		defer cs2.Close()
		_, err = Open(ctx, Config{
			PartitionID:      88,
			OwnershipEpoch:   1,
			Role:             RolePrimary,
			ColdStore:        cs2,
			Index:            r.idxSpy,
			FS:               r.fs,
			Clock:            clk,
			DirectColdLeadMS: 1_000,
		})
		if !errors.Is(err, ErrCheckpointCutDiverged) || !errors.Is(err, shard.ErrNeedsCatchup) {
			t.Fatalf("Open with stale legacy 32B StoreMeta = %v, want ErrCheckpointCutDiverged / shard.ErrNeedsCatchup", err)
		}
		_ = cs2.Close()
		_ = clog2.Close()

		// Case 3: Genuine 32-byte legacy StoreMeta upgraded via PurgeAboveSeq(0)
		// becomes 40-byte non-legacy and MUST reject split-disk checkpoint.bin
		// even when AppliedWALSeq >= ckptWALSeq.
		writeLegacyMeta(info.CheckpointWALSeq + 5)
		clog3, err := coldlog.Open(coldlog.Config{
			FS:          r.fs,
			Clock:       clk,
			IOPool:      r.ioPool,
			ReadPool:    r.readPool,
			PartitionID: 88,
			Epoch:       1,
		})
		if err != nil {
			t.Fatalf("coldlog.Open 3: %v", err)
		}
		defer clog3.Close()
		cs3, err := coldstore.Open(coldstore.Config{
			ColdLog:   clog3,
			Index:     r.idxSpy,
			Clock:     clk,
			SingleCut: true,
		})
		if err != nil {
			t.Fatalf("coldstore.Open 3: %v", err)
		}
		if !cs3.IsLegacyStoreMeta() {
			t.Fatal("expected IsLegacyStoreMeta() == true before PurgeAboveSeq(0)")
		}
		if err := cs3.PurgeAboveSeq(ctx, 0); err != nil {
			t.Fatalf("PurgeAboveSeq(0): %v", err)
		}
		if cs3.IsLegacyStoreMeta() {
			t.Fatal("expected IsLegacyStoreMeta() == false after PurgeAboveSeq(0)")
		}
		_ = cs3.Close()

		cs4, err := coldstore.Open(coldstore.Config{
			ColdLog:   clog3,
			Index:     r.idxSpy,
			Clock:     clk,
			SingleCut: true,
		})
		if err != nil {
			t.Fatalf("coldstore.Open 4: %v", err)
		}
		defer cs4.Close()
		if cs4.IsLegacyStoreMeta() {
			t.Fatal("reopened StoreMeta after PurgeAboveSeq(0) must not be legacy")
		}
		_, err = Open(ctx, Config{
			PartitionID:      88,
			OwnershipEpoch:   1,
			Role:             RolePrimary,
			ColdStore:        cs4,
			Index:            r.idxSpy,
			FS:               r.fs,
			Clock:            clk,
			DirectColdLeadMS: 1_000,
		})
		if !errors.Is(err, ErrCheckpointCutDiverged) || !errors.Is(err, shard.ErrNeedsCatchup) {
			t.Fatalf("Open after legacy PurgeAboveSeq(0) = %v, want ErrCheckpointCutDiverged / shard.ErrNeedsCatchup", err)
		}
	})

	// Regression for P1-1 (A18 Fix A): PurgeAboveSeq(0) after a Phase-2a crash
	// (40-byte StoreMeta with AppliedWALSeq=110, CheckpointSeq=10 -> clamped to
	// CheckpointSeq=0) followed by split-disk checkpoint.bin (ckptSeq=5,
	// ckptWALSeq=105) MUST reject with ErrCheckpointCutDiverged rather than
	// falling back to legacy AppliedWALSeq.
	t.Run("PurgeAboveSeqZeroAfterPhase2aCrashRejectsSplitDiskWithoutLegacyFallback", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
		r := newTestReplica(t, 8807, clk, 88, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
			c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
		})
		defer r.close()

		ptr := streamA3Ptr(88, 1)
		for i := range 5 {
			if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("cold-%d", i)),
				AtMS:    clk.NowMS() + 10_000 + int64(i),
				Payload: []byte("cold"),
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}
		info, err := r.part.Checkpoint(ctx)
		if err != nil {
			t.Fatalf("Checkpoint: %v", err)
		}
		if info.CheckpointSeq == 0 || info.CheckpointWALSeq == 0 {
			t.Fatalf("expected non-zero checkpoint metadata, got %+v", info)
		}

		// Simulate Phase-2a crash state (40-byte StoreMeta with higher
		// AppliedWALSeq and CheckpointSeq, AppliedCutSeq=0), followed by
		// PurgeAboveSeq(0) which clamps CheckpointSeq back to 0 while keeping
		// AppliedWALSeq > ckptWALSeq.
		if err := r.cstore.SetStoreMeta(ctx, coldstore.StoreMeta{
			AppliedWALSeq: info.CheckpointWALSeq + 5,
			NextQueueID:   r.cstore.StoreMeta().NextQueueID,
			CheckpointSeq: uint64(info.CheckpointSeq) + 5,
		}); err != nil {
			t.Fatalf("SetStoreMeta: %v", err)
		}
		if err := r.cstore.FlushIndex(ctx); err != nil {
			t.Fatalf("FlushIndex: %v", err)
		}
		if err := r.idxSpy.Apply(func(w coldstore.IndexWriter) error {
			var cutK [coldstore.AppliedCutSeqKeyLen]byte
			return w.Delete(coldstore.EncodeAppliedCutSeqKey(&cutK))
		}, 0); err != nil {
			t.Fatalf("delete AppliedCutSeq: %v", err)
		}
		if err := r.idxSpy.Flush(ctx); err != nil {
			t.Fatalf("Flush: %v", err)
		}

		_ = r.part.Close()
		_ = r.cstore.Close()
		_ = r.clog.Close()

		clog2, err := coldlog.Open(coldlog.Config{
			FS:          r.fs,
			Clock:       clk,
			IOPool:      r.ioPool,
			ReadPool:    r.readPool,
			PartitionID: 88,
			Epoch:       1,
		})
		if err != nil {
			t.Fatalf("coldlog.Open: %v", err)
		}
		defer clog2.Close()
		cs2, err := coldstore.Open(coldstore.Config{
			ColdLog:   clog2,
			Index:     r.idxSpy,
			Clock:     clk,
			SingleCut: true,
		})
		if err != nil {
			t.Fatalf("coldstore.Open: %v", err)
		}
		if cs2.IsLegacyStoreMeta() {
			t.Fatal("40-byte StoreMeta must not be marked legacy")
		}
		if err := cs2.PurgeAboveSeq(ctx, 0); err != nil {
			t.Fatalf("PurgeAboveSeq(0): %v", err)
		}
		if sm := cs2.StoreMeta(); sm.CheckpointSeq != 0 || sm.AppliedWALSeq < info.CheckpointWALSeq {
			t.Fatalf("unexpected StoreMeta after PurgeAboveSeq(0): %+v (ckptWALSeq=%d)", sm, info.CheckpointWALSeq)
		}
		if cs2.IsLegacyStoreMeta() {
			t.Fatal("StoreMeta after PurgeAboveSeq(0) must remain non-legacy")
		}
		_ = cs2.Close()

		// Reopen coldstore + partition with split-disk checkpoint.bin still on disk:
		// MUST fail closed with ErrCheckpointCutDiverged (no legacy AppliedWALSeq fallback).
		cs3, err := coldstore.Open(coldstore.Config{
			ColdLog:   clog2,
			Index:     r.idxSpy,
			Clock:     clk,
			SingleCut: true,
		})
		if err != nil {
			t.Fatalf("coldstore.Open 3: %v", err)
		}
		defer cs3.Close()
		if cs3.IsLegacyStoreMeta() {
			t.Fatal("reopened 40-byte StoreMeta after PurgeAboveSeq(0) must not be legacy")
		}
		_, err = Open(ctx, Config{
			PartitionID:      88,
			OwnershipEpoch:   1,
			Role:             RolePrimary,
			ColdStore:        cs3,
			Index:            r.idxSpy,
			FS:               r.fs,
			Clock:            clk,
			DirectColdLeadMS: 1_000,
		})
		if !errors.Is(err, ErrCheckpointCutDiverged) || !errors.Is(err, shard.ErrNeedsCatchup) {
			t.Fatalf("Open after PurgeAboveSeq(0) with split-disk checkpoint.bin = %v, want ErrCheckpointCutDiverged / shard.ErrNeedsCatchup", err)
		}
	})
}

// TestA18FixB_ReconcileColdCountsExactLookupPreservesLiveSibling verifies A18 Fix B:
// reconcileColdCountsLocked verifies backing 0x7B row existence via
// LookupExactItemUnfiltered for EVERY IsCold inProg lease (even with zero
// group-cancel watermarks), so a missing-row IsCold lease never undercounts a
// live sibling's ColdCount and ConfirmLeaseBatch succeeds cleanly.
func TestA18FixB_ReconcileColdCountsExactLookupPreservesLiveSibling(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	r := newTestReplica(t, 8810, clk, 88, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
		c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	})
	defer r.close()

	ptr := streamA3Ptr(88, 1)
	now := clk.NowMS()
	ghost, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("lease-ghost"),
		AtMS:    now + 5_000,
		Payload: []byte("lease-ghost"),
	})
	if err != nil {
		t.Fatalf("Enqueue ghost: %v", err)
	}
	sibling, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("live-sibling"),
		AtMS:    now + 6_000,
		Payload: []byte("live-sibling"),
	})
	if err != nil {
		t.Fatalf("Enqueue sibling: %v", err)
	}

	clk.Advance(10 * time.Second)
	// Claim + confirm ghost so it sits in inProg (IsCold=true) while sibling stays queued cold.
	cb, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   1,
		LeaseTTLMS: 30_000,
		ClientID:   "w1",
	})
	if err != nil || len(cb.Items) != 1 || cb.Items[0].ItemKey != ghost.ItemKey {
		t.Fatalf("ClaimBatch(ghost) = %+v, err=%v", cb, err)
	}

	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}

	// Simulate ghost's backing 0x7B/0x79/0x7A row missing from Pebble without
	// any cancel watermark (e.g., swept/pre-deleted row).
	_, d, ok := r.part.stripes[ptr.StripeIndex()].store.LookupByPointer(ptr)
	if !ok {
		t.Fatal("pointer missing before delete")
	}
	qid := d.QueueID()
	ipGhost, ok := r.part.inProg.Get(ghost.ItemKey)
	if !ok || !ipGhost.IsCold {
		t.Fatalf("expected ghost in inProg as IsCold, got ok=%v ip=%+v", ok, ipGhost)
	}
	if err := r.cstore.DeleteDirectForRestore(ctx, qid, ipGhost.AtMS, ghost.ItemKey, ipGhost.EnqueueSeq); err != nil {
		t.Fatalf("DeleteDirectForRestore(ghost): %v", err)
	}
	if err := r.cstore.FlushIndex(ctx); err != nil {
		t.Fatalf("FlushIndex: %v", err)
	}

	// Crash & reopen: reconcileColdCountsLocked must NOT subtract the missing-row
	// ghost lease from ColdCount, keeping live-sibling's ColdCount == 1, AND
	// because ghost was NOT canceled, RecoveryPreDeleted must remain false so
	// Scavenge fails closed instead of silently dropping a live job.
	crashAndReopenWithSpies(t, r, 88, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
		c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	})

	_, coldCnt, inProgCnt, _, _, found := r.part.PointerCounts(ptr)
	if !found || coldCnt != 1 || inProgCnt != 1 {
		t.Fatalf("PointerCounts after reopen = found=%v cold=%d inProg=%d, want found=true cold=1 inProg=1", found, coldCnt, inProgCnt)
	}
	reGhost, ok := r.part.inProg.Get(ghost.ItemKey)
	if !ok || reGhost.RecoveryPreDeleted {
		t.Fatalf("expected uncanceled ghost RecoveryPreDeleted=false after reopen, got ok=%v preDel=%v", ok, reGhost.RecoveryPreDeleted)
	}

	// Provisional ClaimBatch + ConfirmLeaseBatch for live-sibling MUST succeed (never ErrNotFound!).
	provResp, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    1,
		LeaseTTLMS:  30_000,
		ClientID:    "w2",
		Provisional: true,
	})
	if err != nil || len(provResp.Items) != 1 || provResp.Items[0].ItemKey != sibling.ItemKey {
		t.Fatalf("provisional ClaimBatch(sibling) = %+v, err=%v", provResp, err)
	}
	confResp, err := r.part.ConfirmLeaseBatch(ctx, queue.ConfirmLeaseBatchReq{
		Items: []queue.ConfirmLeaseReq{{
			ItemIDHash: sibling.ItemKey,
			LeaseToken: provResp.Items[0].Token.Token,
			ClientID:   "w2",
			LeaseTTLMS: 30_000,
		}},
	})
	if err != nil || len(confResp.Results) != 1 || confResp.Results[0].Err != nil {
		t.Fatalf("ConfirmLeaseBatch(sibling) = %+v, err=%v; must not fail with ErrNotFound", confResp, err)
	}
}

// TestA18FixC_ScavengeResolvesMissingRowLeases verifies A18 Fix C:
//   - A pre-deleted or canceled expired IsCold lease whose 0x7B row is missing
//     emits OpScavenge(DropItem=true), clearing inProg on both primary and
//     follower and unblocking FIFO pointers.
//   - An unexpected missing 0x7B row on a live, non-canceled, non-pre-deleted
//     expired IsCold lease still scavenges healthy expired siblings and surfaces
//     ErrMissingColdRow (wrapping shard.ErrNeedsCatchup) rather than silently
//     stranding inProg=1 forever.
func TestA18FixC_ScavengeResolvesMissingRowLeases(t *testing.T) {
	t.Run("PreDeletedCanceledColdLeaseDropsCleanlyAndUnblocksFIFO", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
		var envs []partition.MutationEnvelope
		pri := newTestReplica(t, 8820, clk, 88, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
			c.OnEnvelope = func(env partition.MutationEnvelope) error {
				env.Payload = bytes.Clone(env.Payload)
				envs = append(envs, env)
				return nil
			}
		})
		defer pri.close()
		fol := newTestReplica(t, 8821, clk, 88, 1, RoleFollower, func(c *Config) {
			c.DirectColdLeadMS = 1_000
		})
		defer fol.close()

		ptr := streamA3Ptr(88, 1)
		now := clk.NowMS()
		ghostGID := runIDAt(now, 1)
		nextGID := runIDAt(now+10_000, 2)
		ghost, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer:      ptr,
			ItemID:       []byte("fifo-ghost"),
			GroupID:      ghostGID,
			AtMS:         now + 5_000,
			PointerFlags: queue.PointerFlagFIFO,
			Payload:      []byte("fifo-ghost"),
		})
		if err != nil {
			t.Fatalf("Enqueue ghost: %v", err)
		}
		nextJob, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer:      ptr,
			ItemID:       []byte("fifo-next"),
			GroupID:      nextGID,
			AtMS:         now + 6_000,
			PointerFlags: queue.PointerFlagFIFO,
			Payload:      []byte("fifo-next"),
		})
		if err != nil {
			t.Fatalf("Enqueue next: %v", err)
		}

		clk.Advance(10 * time.Second)
		cb, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   1,
			LeaseTTLMS: 5_000,
			ClientID:   "w1",
		})
		if err != nil || len(cb.Items) != 1 || cb.Items[0].ItemKey != ghost.ItemKey {
			t.Fatalf("ClaimBatch(ghost) = %+v, err=%v", cb, err)
		}
		// Replicate to follower before checkpointing & simulating a canceled
		// lease whose backing 0x7B row was swept prior to restore.
		for _, env := range envs {
			if err := fol.part.ApplyEnvelope(ctx, env); err != nil {
				t.Fatalf("fol ApplyEnvelope: %v", err)
			}
		}
		envs = envs[:0]

		_, d, _ := pri.part.stripes[ptr.StripeIndex()].store.LookupByPointer(ptr)
		ipGhost, ok := pri.part.inProg.Get(ghost.ItemKey)
		if !ok || !ipGhost.IsCold {
			t.Fatalf("expected ghost in inProg as IsCold, got ok=%v ip=%+v", ok, ipGhost)
		}
		// Record a group cancel watermark covering ghost while ghost remains in
		// inProg, then checkpoint and remove ghost's backing 0x7B row (as if GC
		// swept it under the cancel watermark).
		pri.part.tracker.addGroupCancel(ghostGID, ipGhost.EnqueueSeq, ipGhost.EnqueueSeq)
		fol.part.tracker.addGroupCancel(ghostGID, ipGhost.EnqueueSeq, ipGhost.EnqueueSeq)

		if _, err := pri.part.Checkpoint(ctx); err != nil {
			t.Fatalf("Checkpoint: %v", err)
		}
		if err := pri.cstore.DeleteDirectForRestore(ctx, d.QueueID(), ipGhost.AtMS, ghost.ItemKey, ipGhost.EnqueueSeq); err != nil {
			t.Fatalf("DeleteDirectForRestore: %v", err)
		}
		if err := pri.cstore.FlushIndex(ctx); err != nil {
			t.Fatalf("FlushIndex: %v", err)
		}

		// Reopen primary so Fix B marks canceled missing-row ghost RecoveryPreDeleted=true.
		crashAndReopenWithSpies(t, pri, 88, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
			c.OnEnvelope = func(env partition.MutationEnvelope) error {
				env.Payload = bytes.Clone(env.Payload)
				envs = append(envs, env)
				return nil
			}
		})
		if reG, ok := pri.part.inProg.Get(ghost.ItemKey); !ok || !reG.RecoveryPreDeleted {
			t.Fatalf("expected canceled missing-row ghost RecoveryPreDeleted=true, got ok=%v preDel=%v", ok, reG.RecoveryPreDeleted)
		}

		// Expire lease and run Scavenge: must emit OpScavenge(DropItem=true),
		// clearing inProg on both primary and follower and unblocking FIFO.
		clk.Advance(10 * time.Second)
		sresp, err := pri.part.Scavenge(ctx, queue.ScavengeReq{})
		if err != nil {
			t.Fatalf("Scavenge: %v", err)
		}
		if sresp.ScavengeDropped+sresp.DroppedCanceled != 1 {
			t.Fatalf("Scavenge resp = %+v, want 1 dropped", sresp)
		}
		if pri.part.inProg.CountByPointer(ptr) != 0 {
			t.Fatalf("primary inProg = %d, want 0", pri.part.inProg.CountByPointer(ptr))
		}
		for _, env := range envs {
			if err := fol.part.ApplyEnvelope(ctx, env); err != nil {
				t.Fatalf("fol ApplyEnvelope(scavenge): %v", err)
			}
		}
		if fol.part.inProg.CountByPointer(ptr) != 0 {
			t.Fatalf("follower inProg = %d, want 0", fol.part.inProg.CountByPointer(ptr))
		}

		// FIFO pointer is now unblocked and delivers fifo-next immediately.
		cb2, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   1,
			LeaseTTLMS: 5_000,
			ClientID:   "w2",
		})
		if err != nil || len(cb2.Items) != 1 || cb2.Items[0].ItemKey != nextJob.ItemKey {
			t.Fatalf("ClaimBatch(fifo-next) = %+v, err=%v", cb2, err)
		}
	})

	t.Run("UnexpectedMissingColdRowFailsClosedEvenAfterRestart", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
		var envs []partition.MutationEnvelope
		pri := newTestReplica(t, 8823, clk, 88, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
			c.OnEnvelope = func(env partition.MutationEnvelope) error {
				env.Payload = bytes.Clone(env.Payload)
				envs = append(envs, env)
				return nil
			}
		})
		defer pri.close()
		fol := newTestReplica(t, 8824, clk, 88, 1, RoleFollower, func(c *Config) {
			c.DirectColdLeadMS = 1_000
		})
		defer fol.close()

		ptrCorrupt := streamA3Ptr(88, 1)
		ptrHealthy := ptrCorrupt
		ptrHealthy.KeyHash++
		now := clk.NowMS()

		corrupt, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrCorrupt,
			ItemID:  []byte("live-uncanceled"),
			AtMS:    now + 5_000,
			Payload: []byte("live-uncanceled"),
		})
		if err != nil {
			t.Fatalf("Enqueue corrupt: %v", err)
		}
		healthy, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrHealthy,
			ItemID:  []byte("healthy-after-restart"),
			AtMS:    now + 5_000,
			Payload: []byte("healthy-after-restart"),
		})
		if err != nil {
			t.Fatalf("Enqueue healthy: %v", err)
		}

		clk.Advance(10 * time.Second)
		if cb, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrCorrupt, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "c1"}); err != nil || len(cb.Items) != 1 {
			t.Fatalf("ClaimBatch(corrupt) = %+v, %v", cb, err)
		}
		if cb, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrHealthy, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "c1"}); err != nil || len(cb.Items) != 1 {
			t.Fatalf("ClaimBatch(healthy) = %+v, %v", cb, err)
		}
		for _, env := range envs {
			if err := fol.part.ApplyEnvelope(ctx, env); err != nil {
				t.Fatalf("fol ApplyEnvelope: %v", err)
			}
		}
		envs = envs[:0]

		if _, err := pri.part.Checkpoint(ctx); err != nil {
			t.Fatalf("Checkpoint: %v", err)
		}
		// Corrupt primary's 0x7B row for the uncanceled live lease, then restart primary.
		_, d, _ := pri.part.stripes[ptrCorrupt.StripeIndex()].store.LookupByPointer(ptrCorrupt)
		ipCorrupt, _ := pri.part.inProg.Get(corrupt.ItemKey)
		if err := pri.cstore.DeleteDirectForRestore(ctx, d.QueueID(), ipCorrupt.AtMS, corrupt.ItemKey, ipCorrupt.EnqueueSeq); err != nil {
			t.Fatalf("DeleteDirectForRestore: %v", err)
		}
		if err := pri.cstore.FlushIndex(ctx); err != nil {
			t.Fatalf("FlushIndex: %v", err)
		}
		crashAndReopenWithSpies(t, pri, 88, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
			c.OnEnvelope = func(env partition.MutationEnvelope) error {
				env.Payload = bytes.Clone(env.Payload)
				envs = append(envs, env)
				return nil
			}
		})

		// Expire leases and run Scavenge: MUST NOT drop live-uncanceled on the
		// healthy follower; must scavenge healthy-after-restart and fail closed
		// with ErrMissingColdRow (shard.ErrNeedsCatchup).
		clk.Advance(10 * time.Second)
		sresp, err := pri.part.Scavenge(ctx, queue.ScavengeReq{})
		if !errors.Is(err, ErrMissingColdRow) || !errors.Is(err, shard.ErrNeedsCatchup) {
			t.Fatalf("Scavenge after restart = %v, want ErrMissingColdRow / shard.ErrNeedsCatchup", err)
		}
		if sresp.ConfirmedRequeued != 1 || sresp.ScavengeDropped != 0 || sresp.DroppedCanceled != 0 {
			t.Fatalf("unexpected Scavenge resp = %+v, want ConfirmedRequeued=1 and 0 drops", sresp)
		}
		for _, env := range envs {
			if err := fol.part.ApplyEnvelope(ctx, env); err != nil {
				t.Fatalf("fol ApplyEnvelope(scavenge): %v", err)
			}
		}
		// Promote healthy follower: live-uncanceled MUST still be intact and
		// scavengeable + deliverable on the follower!
		fol.part.SetRole(RolePrimary)
		fol.part.cfg.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
		if _, err := fol.part.Scavenge(ctx, queue.ScavengeReq{}); err != nil {
			t.Fatalf("follower Scavenge: %v", err)
		}
		cbFol, err := fol.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrCorrupt, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "c2"})
		if err != nil || len(cbFol.Items) != 1 || cbFol.Items[0].ItemKey != corrupt.ItemKey {
			t.Fatalf("follower must deliver intact live-uncanceled job: got %+v, err=%v", cbFol.Items, err)
		}
		cbH, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrHealthy, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "c2"})
		if err != nil || len(cbH.Items) != 1 || cbH.Items[0].ItemKey != healthy.ItemKey {
			t.Fatalf("healthy sibling not claimable: got %+v, err=%v", cbH.Items, err)
		}
	})

	t.Run("UnexpectedMissingColdRowFailsClosedWithoutBlockingHealthyLeases", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
		r := newTestReplica(t, 8822, clk, 88, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
			c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
		})
		defer r.close()

		ptrCorrupt := streamA3Ptr(88, 1)
		ptrHealthy := ptrCorrupt
		ptrHealthy.KeyHash++
		now := clk.NowMS()

		corrupt, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrCorrupt,
			ItemID:  []byte("corrupt-row"),
			AtMS:    now + 5_000,
			Payload: []byte("corrupt-row"),
		})
		if err != nil {
			t.Fatalf("Enqueue corrupt: %v", err)
		}
		healthy, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrHealthy,
			ItemID:  []byte("healthy-job"),
			AtMS:    now + 5_000,
			Payload: []byte("healthy-job"),
		})
		if err != nil {
			t.Fatalf("Enqueue healthy: %v", err)
		}

		clk.Advance(10 * time.Second)
		if cb, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrCorrupt, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "c1"}); err != nil || len(cb.Items) != 1 {
			t.Fatalf("ClaimBatch(corrupt) = %+v, %v", cb, err)
		}
		if cb, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrHealthy, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "c1"}); err != nil || len(cb.Items) != 1 {
			t.Fatalf("ClaimBatch(healthy) = %+v, %v", cb, err)
		}

		// Delete ONLY corrupt's 0x7B row directly while it is live (not pre-deleted, not canceled).
		_, d, _ := r.part.stripes[ptrCorrupt.StripeIndex()].store.LookupByPointer(ptrCorrupt)
		ipCorrupt, _ := r.part.inProg.Get(corrupt.ItemKey)
		if err := r.cstore.DeleteDirectForRestore(ctx, d.QueueID(), ipCorrupt.AtMS, corrupt.ItemKey, ipCorrupt.EnqueueSeq); err != nil {
			t.Fatalf("DeleteDirectForRestore: %v", err)
		}

		clk.Advance(10 * time.Second)
		sresp, err := r.part.Scavenge(ctx, queue.ScavengeReq{})
		if !errors.Is(err, ErrMissingColdRow) || !errors.Is(err, shard.ErrNeedsCatchup) {
			t.Fatalf("Scavenge = %v, want ErrMissingColdRow / shard.ErrNeedsCatchup", err)
		}
		if sresp.ConfirmedRequeued != 1 {
			t.Fatalf("expected healthy sibling to still scavenge (ConfirmedRequeued=%d, want 1)", sresp.ConfirmedRequeued)
		}
		// Healthy job must be immediately claimable.
		cb, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrHealthy, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "c2"})
		if err != nil || len(cb.Items) != 1 || cb.Items[0].ItemKey != healthy.ItemKey {
			t.Fatalf("healthy job not claimable after Scavenge: %+v, err=%v", cb, err)
		}
	})

	// Regression for P1-2 (A18 Fix C): Concurrent MutateItemByID(ResetAttempt)
	// on a live expired HOT lease swaps HotHandle and frees ex.HotHandle while
	// keeping the lease token alive. Scavenge must retry with the updated
	// HotHandle and scavenge cleanly (NEVER returning ErrMissingColdRow /
	// shard.ErrNeedsCatchup).
	t.Run("ConcurrentResetAttemptOnLiveHotLeaseScavengesCleanly", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
		r := newTestReplica(t, 8825, clk, 88, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
			c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
		})
		defer r.close()

		ptrCold := streamA3Ptr(88, 1)
		ptrHot := ptrCold
		ptrHot.KeyHash++
		now := clk.NowMS()

		// 1. Enqueue cold item (due at now+5s) and claim it so it expires first.
		coldItem, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrCold,
			ItemID:  []byte("cold-first"),
			AtMS:    now + 5_000,
			Payload: []byte("cold-first-body"),
		})
		if err != nil {
			t.Fatalf("Enqueue cold: %v", err)
		}
		clk.Advance(6 * time.Second)
		cbCold, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:    ptrCold,
			MaxItems:   1,
			LeaseTTLMS: 5_000,
			ClientID:   "w-cold",
		})
		if err != nil || len(cbCold.Items) != 1 || cbCold.Items[0].ItemKey != coldItem.ItemKey {
			t.Fatalf("ClaimBatch(cold) = %+v, err=%v", cbCold, err)
		}

		// 2. Enqueue hot item, claim + requeue once so Attempt=1, then claim
		// again with slightly later expiry so DetectExpired returns [cold, hot].
		hotItem, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrHot,
			ItemID:  []byte("hot-reset-target"),
			AtMS:    clk.NowMS(),
			Payload: []byte("hot-reset-payload"),
		})
		if err != nil {
			t.Fatalf("Enqueue hot: %v", err)
		}
		cbHot1, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:    ptrHot,
			MaxItems:   1,
			LeaseTTLMS: 5_000,
			ClientID:   "w-hot",
		})
		if err != nil || len(cbHot1.Items) != 1 {
			t.Fatalf("ClaimBatch(hot 1) = %+v, err=%v", cbHot1, err)
		}
		if err := r.part.Requeue(ctx, RequeueReq{
			ItemKey: hotItem.ItemKey,
			Token:   cbHot1.Items[0].Token,
			NewAtMS: clk.NowMS(),
		}); err != nil {
			t.Fatalf("Requeue(hot): %v", err)
		}
		clk.Advance(100 * time.Millisecond)
		cbHot2, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:    ptrHot,
			MaxItems:   1,
			LeaseTTLMS: 5_000,
			ClientID:   "w-hot",
		})
		if err != nil || len(cbHot2.Items) != 1 || cbHot2.Items[0].Attempt != 1 {
			t.Fatalf("ClaimBatch(hot 2) = %+v, err=%v (want Attempt=1)", cbHot2, err)
		}

		ipBefore, ok := r.part.inProg.Get(hotItem.ItemKey)
		if !ok || ipBefore.IsCold || ipBefore.HotHandle == 0 {
			t.Fatalf("expected live HOT inProg entry, got ok=%v ip=%+v", ok, ipBefore)
		}
		oldHandle := ipBefore.HotHandle

		// Expire both leases.
		clk.Advance(10 * time.Second)

		// Fire MutateItemByID(ResetAttempt=true) mid-Scavenge (after
		// DetectExpired snapshotted [coldFirst, hotTarget] with oldHandle, right
		// when Scavenge reads coldFirst's payload) so oldHandle is freed before
		// Scavenge reads hotTarget.
		var resetFired bool
		scavengeCtx := &interruptReadCtx{
			Context: ctx,
			before: func() {
				resetFired = true
				if merr := r.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
					ItemIDHash:   hotItem.ItemKey,
					Pointer:      &ptrHot,
					ResetAttempt: true,
				}); merr != nil {
					t.Errorf("concurrent MutateItemByID(ResetAttempt): %v", merr)
				}
				ipAfter, ok := r.part.inProg.Get(hotItem.ItemKey)
				if !ok || ipAfter.IsCold || ipAfter.HotHandle == oldHandle || ipAfter.Token != ipBefore.Token {
					t.Errorf("expected HotHandle swap with same Token: before=%+v after=%+v ok=%v", ipBefore, ipAfter, ok)
				}
			},
		}

		sresp, err := r.part.Scavenge(scavengeCtx, queue.ScavengeReq{MaxItems: 10})
		if !resetFired {
			t.Fatal("expected interruptReadCtx to fire MutateItemByID mid-Scavenge")
		}
		if err != nil {
			t.Fatalf("Scavenge with concurrent ResetAttempt on live HOT lease = %v, want nil (must NOT return ErrMissingColdRow)", err)
		}
		if sresp.ConfirmedRequeued != 2 {
			t.Fatalf("Scavenge resp = %+v, want ConfirmedRequeued=2", sresp)
		}
		if r.part.inProg.Len() != 0 {
			t.Fatalf("expected all leases scavenged, remaining inProg=%d", r.part.inProg.Len())
		}

		// hotTarget must be immediately claimable with intact payload and Attempt=0.
		cbAfter, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:    ptrHot,
			MaxItems:   1,
			LeaseTTLMS: 5_000,
			ClientID:   "w-after",
		})
		if err != nil || len(cbAfter.Items) != 1 || cbAfter.Items[0].ItemKey != hotItem.ItemKey {
			t.Fatalf("ClaimBatch(hot after scavenge) = %+v, err=%v", cbAfter, err)
		}
		if !bytes.Equal(cbAfter.Items[0].Payload, []byte("hot-reset-payload")) || cbAfter.Items[0].Attempt != 0 {
			t.Fatalf("reclaimed hot item = payload=%q attempt=%d, want payload=hot-reset-payload attempt=0",
				cbAfter.Items[0].Payload, cbAfter.Items[0].Attempt)
		}
	})

	// Regression for P1-2 (A18 Fix C): Concurrent ResetAttempt + ExtendLease on
	// an expired HOT lease skips cleanly because cur.LeaseExpiresAtMS > nowMS.
	t.Run("ConcurrentResetAttemptAndExtendLeaseSkipsCleanly", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
		r := newTestReplica(t, 8826, clk, 88, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
			c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
		})
		defer r.close()

		ptrCold := streamA3Ptr(88, 1)
		ptrHot := ptrCold
		ptrHot.KeyHash++
		now := clk.NowMS()

		if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrCold,
			ItemID:  []byte("cold-trigger"),
			AtMS:    now + 5_000,
			Payload: []byte("cold-trigger"),
		}); err != nil {
			t.Fatalf("Enqueue cold: %v", err)
		}
		clk.Advance(6 * time.Second)
		if cb, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrCold, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "w1"}); err != nil || len(cb.Items) != 1 {
			t.Fatalf("ClaimBatch(cold) = %+v, %v", cb, err)
		}

		hotItem, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrHot,
			ItemID:  []byte("hot-renewed"),
			AtMS:    clk.NowMS(),
			Payload: []byte("hot-renewed"),
		})
		if err != nil {
			t.Fatalf("Enqueue hot: %v", err)
		}
		clk.Advance(100 * time.Millisecond)
		cbHot, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrHot, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "w2"})
		if err != nil || len(cbHot.Items) != 1 {
			t.Fatalf("ClaimBatch(hot) = %+v, %v", cbHot, err)
		}

		clk.Advance(10 * time.Second)
		var hookFired bool
		scavengeCtx := &interruptReadCtx{
			Context: ctx,
			before: func() {
				hookFired = true
				if err := r.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
					ItemIDHash:   hotItem.ItemKey,
					Pointer:      &ptrHot,
					ResetAttempt: true,
				}); err != nil {
					t.Errorf("MutateItemByID(ResetAttempt): %v", err)
				}
				if err := r.part.ExtendLease(ctx, ExtendLeaseReq{
					ItemKey:       hotItem.ItemKey,
					Token:         cbHot.Items[0].Token,
					NewLeaseTTLMS: 60_000,
					ClientID:      "w2",
				}); err != nil {
					t.Errorf("ExtendLease: %v", err)
				}
			},
		}
		sresp, err := r.part.Scavenge(scavengeCtx, queue.ScavengeReq{MaxItems: 10})
		if !hookFired {
			t.Fatal("expected interruptReadCtx to fire")
		}
		if err != nil {
			t.Fatalf("Scavenge = %v, want nil", err)
		}
		if sresp.ConfirmedRequeued != 1 {
			t.Fatalf("Scavenge resp = %+v, want ConfirmedRequeued=1 (renewed hot lease skipped)", sresp)
		}
		if _, ok := r.part.inProg.Get(hotItem.ItemKey); !ok {
			t.Fatal("renewed hot lease should remain in inProg")
		}
	})
}

// TestA7_ScavengeEndsLeasesOfJobsWithMissingSegment verifies A7:
// expired leases of jobs whose cold segment is missing on this replica do not
// stall healthy lease recovery (even >256 lost leases), are ended cleanly in
// place without destroying the cold row, and a healthy follower that still has
// the segment delivers all of them after failover.
func TestA7_ScavengeEndsLeasesOfJobsWithMissingSegment(t *testing.T) {
	ctx := context.Background()
	const lost = 300
	clk := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	var logs bytes.Buffer
	var envs []partition.MutationEnvelope
	primary := newTestReplica(t, 8601, clk, 86, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
		c.Logger = slog.New(slog.NewTextHandler(&logs, nil))
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			env.Payload = bytes.Clone(env.Payload)
			envs = append(envs, env)
			return nil
		}
	})
	defer primary.close()
	follower := newTestReplica(t, 8602, clk, 86, 1, RoleFollower, func(c *Config) {
		c.DirectColdLeadMS = 1_000
	})
	defer follower.close()

	ptr := streamA3Ptr(86, 1)
	enqueue := func(p queue.PointerKey, id string, atMS int64) queue.ItemKey {
		t.Helper()
		res, err := primary.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: p,
			ItemID:  []byte(id),
			AtMS:    atMS,
			Payload: []byte(id),
		})
		if err != nil {
			t.Fatal(err)
		}
		return res.ItemKey
	}
	claim := func(p *Partition, ptr queue.PointerKey, n int) ClaimBatchResp {
		t.Helper()
		resp, err := p.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   n,
			LeaseTTLMS: 5_000,
			ClientID:   "c",
		})
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	for i := range lost {
		enqueue(ptr, fmt.Sprintf("lost-%d", i), clk.NowMS()+10_000)
	}
	if err := primary.cstore.FlushAndSync(ctx); err != nil {
		t.Fatal(err)
	}
	clk.Advance(11 * time.Second)
	for got := 0; got < lost; {
		n := len(claim(primary.part, ptr, 100).Items)
		if n == 0 {
			t.Fatalf("claimed %d of %d jobs", got, lost)
		}
		got += n
	}
	loseColdSegment(t, primary)

	other := ptr
	other.KeyHash++
	healthy := enqueue(other, "healthy", clk.NowMS())
	clk.Advance(time.Second)
	if n := len(claim(primary.part, other, 1).Items); n != 1 {
		t.Fatalf("claimed %d healthy jobs, want 1", n)
	}

	clk.Advance(time.Minute)
	for range 3 {
		if _, err := primary.part.Scavenge(ctx, queue.ScavengeReq{}); err != nil {
			t.Fatalf("Scavenge: %v", err)
		}
	}
	if resp := claim(primary.part, other, 1); len(resp.Items) != 1 || resp.Items[0].ItemKey != healthy {
		t.Fatalf("healthy job not claimable after its lease expired: %+v", resp)
	}
	if n := primary.part.inProg.CountByPointer(ptr); n != 0 {
		t.Fatalf("%d leases of lost jobs remain", n)
	}
	logged := logs.Len()
	if logged == 0 {
		t.Fatal("lost jobs were not logged")
	}
	if _, err := primary.part.Scavenge(ctx, queue.ScavengeReq{}); err != nil {
		t.Fatal(err)
	}
	if logs.Len() != logged {
		t.Fatalf("later scavenge logged the same jobs again: %s", logs.String()[logged:])
	}

	// Follower still has the payloads and must deliver all 300 jobs as primary.
	for _, env := range envs {
		if err := follower.part.ApplyEnvelope(ctx, env); err != nil {
			t.Fatal(err)
		}
	}
	follower.part.SetRole(RolePrimary)
	seen := make(map[queue.ItemKey]struct{}, lost)
	for len(seen) < lost {
		resp := claim(follower.part, ptr, 100)
		if len(resp.Items) == 0 {
			t.Fatalf("replica with intact payloads delivered %d of %d jobs", len(seen), lost)
		}
		for _, it := range resp.Items {
			if !bytes.HasPrefix(it.Payload, []byte("lost-")) {
				t.Fatalf("payload = %q", it.Payload)
			}
			seen[it.ItemKey] = struct{}{}
		}
	}
}

// TestA8_ClaimBatchStatelessCursorBehindWindowCanceledJobs verifies A8:
// stateless cursor continuation in ClaimBatch delivers every live cold job
// behind >256 (500–2000) cold jobs canceled by a time-window BulkCancel at
// both the exact same AtMS and later AtMS, before AND after Checkpoint(),
// even when ColdCount reflects only live jobs while canceled rows still sit
// in Pebble, and never hides earlier newly-enqueued jobs behind a stale scan head.
func TestA8_ClaimBatchStatelessCursorBehindWindowCanceledJobs(t *testing.T) {
	for _, postCheckpoint := range []bool{false, true} {
		t.Run(fmt.Sprintf("postCheckpoint=%v", postCheckpoint), func(t *testing.T) {
			ctx := context.Background()
			const canceled = 600
			r, clk, ptr, _ := newMissingSegmentReplica(t, 8603)
			defer r.close()
			base := clk.NowMS()

			sameAtMS := base + 10_000
			laterAtMS := base + 20_000
			for i := range canceled {
				if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr,
					ItemID:  []byte(fmt.Sprintf("canceled-%04d", i)),
					GroupID: runIDAt(base, i),
					AtMS:    sameAtMS,
					Payload: []byte("canceled"),
				}); err != nil {
					t.Fatal(err)
				}
			}
			// Time-window BulkCancel covering all 600 canceled jobs (runIDAt(base, i)
			// has timestamp base).
			if err := r.part.BulkCancel(ctx, queue.BulkCancelReq{
				GroupScope: ptr.Scope.L4,
				StartMS:    base - 60_000,
				EndMS:      base + 500,
			}); err != nil {
				t.Fatal(err)
			}

			// Enqueue live cold jobs at BOTH the exact same AtMS as the canceled
			// rows AND a later AtMS (with group timestamp outside the cancel window).
			liveGroup := runIDAt(base+10_000, 1)
			liveSame, err := r.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte("zzz-live-same-atms"),
				GroupID: liveGroup,
				AtMS:    sameAtMS,
				Payload: []byte("live-same"),
			})
			if err != nil {
				t.Fatal(err)
			}
			liveLater, err := r.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte("live-later-atms"),
				GroupID: liveGroup,
				AtMS:    laterAtMS,
				Payload: []byte("live-later"),
			})
			if err != nil {
				t.Fatal(err)
			}

			if postCheckpoint {
				if _, err := r.part.Checkpoint(ctx); err != nil {
					t.Fatalf("Checkpoint: %v", err)
				}
			}
			clk.Advance(30 * time.Second)

			claimOne := func() ClaimBatchResp {
				t.Helper()
				resp, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
					Pointer:    ptr,
					MaxItems:   1,
					LeaseTTLMS: 60_000,
					ClientID:   "c",
				})
				if err != nil {
					t.Fatalf("ClaimBatch: %v", err)
				}
				return resp
			}

			got1 := claimOne()
			if len(got1.Items) != 1 || got1.Items[0].ItemKey != liveSame.ItemKey {
				t.Fatalf("claim 1 = %+v, want liveSame (%x)", got1.Items, liveSame.ItemKey)
			}
			got2 := claimOne()
			if len(got2.Items) != 1 || got2.Items[0].ItemKey != liveLater.ItemKey {
				t.Fatalf("claim 2 = %+v, want liveLater (%x)", got2.Items, liveLater.ItemKey)
			}
			// Drain to empty: must return 0 items cleanly without spinning.
			gotEmpty := claimOne()
			if len(gotEmpty.Items) != 0 {
				t.Fatalf("expected 0 remaining items, got %+v", gotEmpty.Items)
			}

			// Stateless cursor guarantee: a new early job enqueued ahead of all
			// canceled timestamps must be delivered immediately (no stale scan head).
			early, err := r.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte("early-live"),
				GroupID: liveGroup,
				AtMS:    base + 5_000,
				Payload: []byte("early"),
			})
			if err != nil {
				t.Fatal(err)
			}
			gotEarly := claimOne()
			if len(gotEarly.Items) != 1 || gotEarly.Items[0].ItemKey != early.ItemKey {
				t.Fatalf("early live job = %+v, want %x", gotEarly.Items, early.ItemKey)
			}
		})
	}

	// Directly exercise the worst-case A8 trigger: 600 window-canceled cold rows
	// STILL present in Pebble while descriptor ColdCount == 1 (e.g., when a
	// missing segment prevented checkpoint reconciliation from deleting the rows).
	t.Run("CanceledRowsRemainInPebbleWithLowColdCountAndMissingSegment", func(t *testing.T) {
		ctx := context.Background()
		const canceled = 600
		r, clk, ptr, _ := newMissingSegmentReplica(t, 8604)
		defer r.close()
		base := clk.NowMS()

		// 1 lost-segment item + 600 window-canceled items in the first segment,
		// then lose the segment, then enqueue 1 live item in a new segment.
		if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("lost-head"),
			GroupID: runIDAt(base+20_000, 1),
			AtMS:    base + 9_000,
			Payload: []byte("lost-head"),
		}); err != nil {
			t.Fatal(err)
		}
		loseColdSegment(t, r)

		for i := range canceled {
			if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("wcan-%04d", i)),
				GroupID: runIDAt(base, i),
				AtMS:    base + 10_000,
				Payload: []byte("wcan"),
			}); err != nil {
				t.Fatal(err)
			}
		}
		if err := r.part.BulkCancel(ctx, queue.BulkCancelReq{
			GroupScope: ptr.Scope.L4,
			StartMS:    base - 60_000,
			EndMS:      base + 500,
		}); err != nil {
			t.Fatal(err)
		}
		live, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("live-tail"),
			GroupID: runIDAt(base+20_000, 2),
			AtMS:    base + 15_000,
			Payload: []byte("live-tail"),
		})
		if err != nil {
			t.Fatal(err)
		}
		// Checkpoint: lost-head causes reconcileOneColdCancelQIDLocked to skipApply,
		// so all 600 window-canceled rows remain in Pebble.
		if _, err := r.part.Checkpoint(ctx); err != nil {
			t.Fatalf("Checkpoint: %v", err)
		}
		// Also simulate ColdCount lowered to 2 (only lost-head + live-tail) to
		// prove ClaimBatch has no maxScanLimit cap hiding live-tail.
		st := &r.part.stripes[ptr.StripeIndex()]
		st.mu.Lock()
		h, d, ok := st.store.LookupByPointer(ptr)
		if !ok {
			st.mu.Unlock()
			t.Fatal("pointer gone")
		}
		cMin, cHead, _ := st.store.ColdMeta(h)
		_ = r.part.setColdStateLocked(st, h, d, 2, cMin, cHead)
		st.mu.Unlock()

		clk.Advance(30 * time.Second)
		resp, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   1,
			LeaseTTLMS: 60_000,
			ClientID:   "c",
		})
		if err != nil || len(resp.Items) != 1 || resp.Items[0].ItemKey != live.ItemKey {
			t.Fatalf("ClaimBatch behind lost-head + %d window-canceled rows = %+v, err=%v; want live-tail", canceled, resp.Items, err)
		}
	})

	// Regression for Finding #3 (P1): MaxBytes early-break inside chunk 1 must
	// stop cursor continuation so smaller items in chunk 2 are never claimed
	// out of (AtMS, ItemKey) order ahead of an earlier oversized item.
	t.Run("MaxBytesStopsCursorContinuationWithoutOutOfOrderClaim", func(t *testing.T) {
		ctx := context.Background()
		r, clk, ptr, _ := newMissingSegmentReplica(t, 8605)
		defer r.close()
		base := clk.NowMS()

		// Add a windowed BulkCancel rule so ClaimBatch runs the non-parallel
		// cursor path with MaxBytes active.
		if err := r.part.BulkCancel(ctx, queue.BulkCancelReq{
			GroupScope: ptr.Scope.L4,
			StartMS:    base - 10_000,
			EndMS:      base - 5_000,
		}); err != nil {
			t.Fatal(err)
		}

		liveGroup := runIDAt(base+10_000, 1)
		smallFirst, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("000-small-first"),
			GroupID: liveGroup,
			AtMS:    base + 10_000,
			Payload: bytes.Repeat([]byte("a"), 50),
		})
		if err != nil {
			t.Fatal(err)
		}
		// Fill chunk 1 with oversized items (2 KiB each) so chunk 1 saturates
		// scanLimit and exceeds MaxBytes=500 right after smallFirst.
		for i := range 60 {
			if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("010-huge-%03d", i)),
				GroupID: liveGroup,
				AtMS:    base + 10_001 + int64(i),
				Payload: bytes.Repeat([]byte("b"), 2048),
			}); err != nil {
				t.Fatal(err)
			}
		}
		// Chunk 2 has a tiny item that WOULD fit in remaining MaxBytes if
		// ClaimBatch wrongly advanced past chunk 1.
		if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("999-small-later"),
			GroupID: liveGroup,
			AtMS:    base + 20_000,
			Payload: bytes.Repeat([]byte("c"), 20),
		}); err != nil {
			t.Fatal(err)
		}

		clk.Advance(30 * time.Second)
		resp, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   4,
			MaxBytes:   500,
			LeaseTTLMS: 60_000,
			ClientID:   "c",
		})
		if err != nil {
			t.Fatalf("ClaimBatch(MaxBytes): %v", err)
		}
		if len(resp.Items) != 1 || resp.Items[0].ItemKey != smallFirst.ItemKey {
			t.Fatalf("ClaimBatch(MaxBytes=500) returned %d items (%+v); want ONLY smallFirst (must not skip oversized item to claim later small item out of order)", len(resp.Items), resp.Items)
		}
	})
}

// TestB4_CancelAndDeleteJobWithMissingSegment verifies B4:
// CancelItem and MutateItemByID(Delete) (with and without pointer hint, pre-
// and post-checkpoint) cleanly remove a cold job whose segment file is missing,
// updating index, ColdCount, and live group tracking.
func TestB4_CancelAndDeleteJobWithMissingSegment(t *testing.T) {
	ctx := context.Background()
	groupID := [16]byte{9}
	otherGroupID := [16]byte{10}
	for _, postCheckpoint := range []bool{false, true} {
		for name, remove := range map[string]func(p *Partition, ptr queue.PointerKey, key queue.ItemKey) error{
			"cancel": func(p *Partition, ptr queue.PointerKey, key queue.ItemKey) error {
				return p.CancelItem(ctx, queue.CancelItemReq{
					Pointer:    ptr,
					ItemIDHash: key,
				})
			},
			"cancel_without_pointer": func(p *Partition, _ queue.PointerKey, key queue.ItemKey) error {
				p.itemPtrHint.Delete(key)
				return p.CancelItem(ctx, queue.CancelItemReq{
					ItemIDHash: key,
				})
			},
			"delete": func(p *Partition, ptr queue.PointerKey, key queue.ItemKey) error {
				return p.MutateItemByID(ctx, queue.MutateItemByIDReq{
					ItemIDHash: key,
					Pointer:    &ptr,
					Delete:     true,
				})
			},
			"delete_without_pointer": func(p *Partition, _ queue.PointerKey, key queue.ItemKey) error {
				p.itemPtrHint.Delete(key)
				return p.MutateItemByID(ctx, queue.MutateItemByIDReq{
					ItemIDHash: key,
					Delete:     true,
				})
			},
		} {
			t.Run(fmt.Sprintf("%s/postCkpt=%v", name, postCheckpoint), func(t *testing.T) {
				r, clk, ptr, _ := newMissingSegmentReplica(t, 8701)
				defer r.close()
				enqueue := func(id string, gid [16]byte) queue.ItemKey {
					t.Helper()
					res, err := r.part.Enqueue(ctx, queue.EnqueueReq{
						Pointer: ptr,
						ItemID:  []byte(id),
						GroupID: gid,
						AtMS:    clk.NowMS() + 10_000,
						Payload: []byte(id),
					})
					if err != nil {
						t.Fatal(err)
					}
					return res.ItemKey
				}
				lost := enqueue("lost", groupID)
				enqueue("other", otherGroupID)
				if postCheckpoint {
					if _, err := r.part.Checkpoint(ctx); err != nil {
						t.Fatal(err)
					}
				}
				loseColdSegment(t, r)
				clk.Advance(20 * time.Second)

				_, d, ok := r.part.stripes[ptr.StripeIndex()].store.LookupByPointer(ptr)
				if !ok {
					t.Fatal("pointer is gone")
				}
				qid := d.QueueID()
				if err := remove(r.part, ptr, lost); err != nil {
					t.Fatalf("remove: %v", err)
				}
				if r.cstore.HasItem(qid, lost) {
					if _, found, err := r.part.lookupColdByItemKey(ctx, qid, lost); err != nil || found {
						t.Fatalf("row of removed job remains: found=%v err=%v", found, err)
					}
				}
				groups := r.part.liveGroupIDsForPointer(packQID(int(ptr.StripeIndex()), qid))
				if len(groups) != 1 || groups[0] != otherGroupID {
					t.Fatalf("live groups = %x, want only %x", groups, otherGroupID)
				}
				if got := d.ColdCount(); got != 1 {
					t.Fatalf("ColdCount = %d, want 1", got)
				}
			})
		}
	}
}

// TestB4_CancelAndDeleteKeepFinalizeJobWithMissingSegment verifies that a cold
// finalize job whose segment is missing stays protected from CancelItem and
// MutateItemByID(Delete).
func TestB4_CancelAndDeleteKeepFinalizeJobWithMissingSegment(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	arena := NewArena(ArenaConfig{MaxBytes: 1})
	defer arena.Close()
	r := newTestReplica(t, 8702, clk, 87, 1, RolePrimary, func(c *Config) {
		c.Arena = arena
		c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	})
	defer r.close()

	ptr := streamA3Ptr(87, 1)
	run := runIDAt(clk.NowMS(), 1)
	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         ptr,
		ItemID:          []byte("start"),
		GroupID:         run,
		AtMS:            clk.NowMS(),
		FinalizeOnEmpty: true,
	}); err != nil {
		t.Fatal(err)
	}
	start, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer:  ptr,
		MaxItems: 1,
	})
	if err != nil || len(start.Items) != 1 {
		t.Fatalf("claim = %+v, %v", start, err)
	}
	if err := r.part.AckLease(ctx, AckLeaseReq{
		ItemKey: start.Items[0].ItemKey,
		Token:   start.Items[0].Token,
	}); err != nil {
		t.Fatal(err)
	}
	loseColdSegment(t, r)

	key := queue.FinalizeItemKey(run)
	finPtr := queue.FinalizePointer(ptr.Scope)
	for _, hint := range []*queue.PointerKey{nil, &finPtr} {
		if err := r.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
			ItemIDHash: key,
			Pointer:    hint,
			Delete:     true,
		}); !errors.Is(err, queue.ErrNotFound) {
			t.Fatalf("delete of finalize job = %v, want ErrNotFound", err)
		}
		req := queue.CancelItemReq{
			ItemIDHash: key,
		}
		if hint != nil {
			req.Pointer = *hint
		}
		if err := r.part.CancelItem(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	_, d, ok := r.part.stripes[finPtr.StripeIndex()].store.LookupByPointer(finPtr)
	if !ok || d.ColdCount() != 1 {
		t.Fatal("finalize job was wrongly removed")
	}
	if _, found, err := r.part.lookupColdByItemKey(ctx, d.QueueID(), key); err != nil || !found {
		t.Fatalf("row of finalize job is gone: found=%v err=%v", found, err)
	}
}

// TestB5_MissingSegmentIsolation verifies B5 under both pre- and post-checkpoint states:
//   - Duplicate Enqueue and EnqueueBatch of a lost job's ID return ErrDuplicateItem
//     (never ErrSegmentNotFound / ErrColdSegmentMissing).
//   - MutateItemByID (reschedule / reset attempt) on a lost job fails cleanly with
//     ErrColdSegmentMissing without corrupting index or ColdCount.
//   - ItemsByGroup isolates a single lost cold segment item and returns all healthy
//     hot and cold items in the same group/run, while a group containing only lost
//     cold items returns ErrColdSegmentMissing.
func TestB5_MissingSegmentIsolation(t *testing.T) {
	for _, postCheckpoint := range []bool{false, true} {
		t.Run(fmt.Sprintf("postCheckpoint=%v", postCheckpoint), func(t *testing.T) {
			ctx := context.Background()
			r, clk, ptr, _ := newMissingSegmentReplica(t, 8710)
			defer r.close()

			base := clk.NowMS()
			gidMixed := runIDAt(base, 1)
			gidOnlyLost := runIDAt(base, 2)

			lostMixed, err := r.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte("lost-mixed"),
				GroupID: gidMixed,
				AtMS:    base + 10_000,
				Payload: []byte("lost-mixed"),
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte("lost-only"),
				GroupID: gidOnlyLost,
				AtMS:    base + 10_001,
				Payload: []byte("lost-only"),
			}); err != nil {
				t.Fatal(err)
			}
			if postCheckpoint {
				if _, err := r.part.Checkpoint(ctx); err != nil {
					t.Fatal(err)
				}
			}
			loseColdSegment(t, r)

			// Add healthy cold AND healthy hot items to gidMixed after the first
			// segment was lost.
			healthyCold, err := r.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte("healthy-cold"),
				GroupID: gidMixed,
				AtMS:    base + 20_000,
				Payload: []byte("healthy-cold"),
			})
			if err != nil {
				t.Fatal(err)
			}
			healthyHot, err := r.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte("healthy-hot"),
				GroupID: gidMixed,
				AtMS:    base,
				Payload: []byte("healthy-hot"),
			})
			if err != nil {
				t.Fatal(err)
			}
			if postCheckpoint {
				if _, err := r.part.Checkpoint(ctx); err != nil {
					t.Fatal(err)
				}
			}

			// 1. Duplicate Enqueue of lost job ID returns ErrDuplicateItem.
			if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte("lost-mixed"),
				GroupID: gidMixed,
				AtMS:    base + 30_000,
				Payload: []byte("dup"),
			}); !errors.Is(err, queue.ErrDuplicateItem) {
				t.Fatalf("duplicate Enqueue(lost) = %v, want ErrDuplicateItem", err)
			}

			// 2. EnqueueBatch containing lost job ID returns ErrDuplicateItem atomically.
			if _, err := r.part.EnqueueBatch(ctx, []queue.EnqueueReq{
				{Pointer: ptr, ItemID: []byte("batch-new-1"), GroupID: gidMixed, AtMS: base + 30_000, Payload: []byte("b1")},
				{Pointer: ptr, ItemID: []byte("lost-mixed"), GroupID: gidMixed, AtMS: base + 30_000, Payload: []byte("dup")},
				{Pointer: ptr, ItemID: []byte("batch-new-2"), GroupID: gidMixed, AtMS: base + 30_000, Payload: []byte("b2")},
			}); !errors.Is(err, queue.ErrDuplicateItem) {
				t.Fatalf("EnqueueBatch with lost dup = %v, want ErrDuplicateItem", err)
			}

			// 3. MutateItemByID reschedule/reset-attempt fails cleanly with
			// ErrColdSegmentMissing without corrupting ColdCount or index.
			_, coldBefore, _, _, _, ok := r.part.PointerCounts(ptr)
			if !ok {
				t.Fatal("pointer missing")
			}
			if err := r.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
				ItemIDHash:   lostMixed.ItemKey,
				Pointer:      &ptr,
				HasAtMS:      true,
				NewAtMS:      base + 50_000,
				ResetAttempt: true,
			}); !errors.Is(err, ErrColdSegmentMissing) {
				t.Fatalf("MutateItemByID(reschedule lost) = %v, want ErrColdSegmentMissing", err)
			}
			_, coldAfter, _, _, _, _ := r.part.PointerCounts(ptr)
			if coldAfter != coldBefore {
				t.Fatalf("ColdCount changed after failed MutateItemByID: %d -> %d", coldBefore, coldAfter)
			}

			// 4. ItemsByGroup(gidMixed) isolates the single lost cold item and
			// returns both healthyHot and healthyCold cleanly.
			missingBefore := r.part.ColdSegmentMissingCount()
			resMixed, err := r.part.ItemsByGroup(ctx, gidMixed)
			if err != nil {
				t.Fatalf("ItemsByGroup(gidMixed) = %v, want nil (healthy items isolated)", err)
			}
			gotKeys := make(map[queue.ItemKey]bool, len(resMixed.Items))
			for _, it := range resMixed.Items {
				gotKeys[it.ItemIDHash] = true
			}
			if !gotKeys[healthyHot.ItemKey] || !gotKeys[healthyCold.ItemKey] || len(gotKeys) != 2 {
				t.Fatalf("ItemsByGroup(gidMixed) = %+v, want {healthyHot, healthyCold}", resMixed.Items)
			}
			if r.part.ColdSegmentMissingCount() <= missingBefore {
				t.Fatal("ItemsByGroup did not increment ColdSegmentMissingCount when skipping lost item")
			}

			// 5. ItemsByGroup(gidOnlyLost) returns ErrColdSegmentMissing since
			// zero healthy items exist in the group.
			if _, err := r.part.ItemsByGroup(ctx, gidOnlyLost); !errors.Is(err, ErrColdSegmentMissing) {
				t.Fatalf("ItemsByGroup(gidOnlyLost) = %v, want ErrColdSegmentMissing", err)
			}
		})
	}

	// Regression for Finding #2 (P1): a missing-segment cold row already
	// canceled by a windowed BulkCancel must NOT falsely trigger
	// ErrDuplicateItem on re-enqueue and must NOT be treated as live by
	// MutateItemByID(Delete) (which would double-decrement ColdCount on a
	// follower that reconciled the windowed BulkCancel).
	t.Run("WindowedBulkCancelMissingSegmentRow", func(t *testing.T) {
		ctx := context.Background()
		r, clk, ptr, _ := newMissingSegmentReplica(t, 8711)
		defer r.close()
		base := clk.NowMS()

		canceledGID := runIDAt(base, 1)
		liveGID := runIDAt(base+10_000, 1)
		item, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("win-canceled-lost"),
			GroupID: canceledGID,
			AtMS:    base + 10_000,
			Payload: []byte("v1"),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("sibling-live"),
			GroupID: liveGID,
			AtMS:    base + 10_001,
			Payload: []byte("live"),
		}); err != nil {
			t.Fatal(err)
		}
		if err := r.part.BulkCancel(ctx, queue.BulkCancelReq{
			GroupScope: ptr.Scope.L4,
			StartMS:    base - 60_000,
			EndMS:      base + 500,
		}); err != nil {
			t.Fatal(err)
		}
		loseColdSegment(t, r)

		// MutateItemByID(Delete) must see the row as already canceled (ErrNotFound).
		if err := r.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
			ItemIDHash: item.ItemKey,
			Pointer:    &ptr,
			Delete:     true,
		}); !errors.Is(err, queue.ErrNotFound) {
			t.Fatalf("MutateItemByID(Delete) on windowed-bulk-canceled lost row = %v, want ErrNotFound", err)
		}

		// Re-enqueue of the same ItemID with a live group must SUCCEED (no false ErrDuplicateItem).
		if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("win-canceled-lost"),
			GroupID: liveGID,
			AtMS:    base + 20_000,
			Payload: []byte("v2"),
		}); err != nil {
			t.Fatalf("re-enqueue of windowed-bulk-canceled lost item = %v, want nil", err)
		}
	})
}

// TestPrevOrderCursorBoundaries verifies prevOrderCursor produces the exact
// predecessor in ascending (AtMS, ItemKey) order across all byte-borrow and
// MinInt64 boundaries.
func TestPrevOrderCursorBoundaries(t *testing.T) {
	maxKey := queue.ItemKey{
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
	}
	var zeroKey queue.ItemKey

	// Simple decrement on last byte.
	k1 := queue.ItemKey{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 5}
	at, got, has := prevOrderCursor(100, k1)
	if !has || at != 100 || got != (queue.ItemKey{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 4}) {
		t.Fatalf("prevOrderCursor(100, ..05) = (%d, %x, %v)", at, got, has)
	}

	// Borrow across trailing zero bytes.
	k2 := queue.ItemKey{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0, 0}
	at, got, has = prevOrderCursor(100, k2)
	if !has || at != 100 || got != (queue.ItemKey{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff}) {
		t.Fatalf("prevOrderCursor(100, ..010000) = (%d, %x, %v)", at, got, has)
	}

	// Zero key with atMS > MinInt64 decrements atMS to (atMS-1, 0xff..ff).
	at, got, has = prevOrderCursor(100, zeroKey)
	if !has || at != 99 || got != maxKey {
		t.Fatalf("prevOrderCursor(100, zero) = (%d, %x, %v)", at, got, has)
	}

	// Global minimum (MinInt64, zero) disables cursor so scan starts from head.
	at, got, has = prevOrderCursor(math.MinInt64, zeroKey)
	if has || at != 0 || got != zeroKey {
		t.Fatalf("prevOrderCursor(MinInt64, zero) = (%d, %x, %v)", at, got, has)
	}
}

// TestA8_ParallelActiveMissingColdRefBehindManyBusyRows verifies P1-3 (A8):
// under parallelActive (maxItems >= 2), when reading[0] is healthy, >2100 busy
// (leased) rows sit before reading[1] whose cold segment is missing, and a
// healthy item sits after reading[1], ClaimBatch anchors recordMissingColdRefs
// directly before reading[1] via prevOrderCursor, records the missing ref, and
// delivers both healthy items cleanly without failing with ErrColdSegmentMissing.
func TestA8_ParallelActiveMissingColdRefBehindManyBusyRows(t *testing.T) {
	ctx := context.Background()
	r, clk, ptr, _ := newMissingSegmentReplica(t, 8830)
	defer r.close()
	base := clk.NowMS()

	// 1. Enqueue missing1 (AtMS = base+50s) into segment 1 and lose that segment.
	missing1, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("missing-after-busy"),
		AtMS:    base + 50_000,
		Payload: []byte("missing-after-busy"),
	})
	if err != nil {
		t.Fatalf("Enqueue missing1: %v", err)
	}
	loseColdSegment(t, r)

	// 2. Enqueue healthy0 (before busy), 2150 busy items (strictly between
	// healthy0 and missing1), and healthy2 (after missing1) into healthy segments.
	healthy0, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("healthy-0"),
		AtMS:    base + 40_000,
		Payload: []byte("healthy-0"),
	})
	if err != nil {
		t.Fatalf("Enqueue healthy0: %v", err)
	}
	const busyCount = 2150
	for i := range busyCount {
		if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("busy-%04d", i)),
			AtMS:    base + 45_000,
			Payload: []byte("busy"),
		}); err != nil {
			t.Fatalf("Enqueue busy-%d: %v", i, err)
		}
	}
	healthy2, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("healthy-2"),
		AtMS:    base + 55_000,
		Payload: []byte("healthy-2"),
	})
	if err != nil {
		t.Fatalf("Enqueue healthy2: %v", err)
	}

	// 3. Advance clock to base+46s (healthy0 + all 2150 busy items are due;
	// missing1 and healthy2 are not yet due). Lease healthy0 + all 2150 busy
	// items, then unclaim ONLY healthy0 back to base+40s so ordering is:
	//   healthy0 (unleased) -> 2150 busy (leased) -> missing1 (lost) -> healthy2 (unleased).
	clk.Advance(46 * time.Second)
	var healthy0Tok queue.LogicalLeaseToken
	leasedTotal := 0
	for leasedTotal < 1+busyCount {
		cb, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   256,
			LeaseTTLMS: 600_000,
			ClientID:   "busy-holder",
		})
		if err != nil {
			t.Fatalf("ClaimBatch(setup busy): %v", err)
		}
		if len(cb.Items) == 0 {
			t.Fatalf("setup claimed %d of %d items", leasedTotal, 1+busyCount)
		}
		for _, it := range cb.Items {
			if it.ItemKey == healthy0.ItemKey {
				healthy0Tok = it.Token
			}
		}
		leasedTotal += len(cb.Items)
	}
	if healthy0Tok.Token == 0 {
		t.Fatal("failed to lease healthy0 during setup")
	}
	if err := r.part.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
		Pointer:     ptr,
		RequeueAtMS: base + 40_000,
		Items: []queue.AckLeaseReq{{
			ItemIDHash: healthy0.ItemKey,
			LeaseToken: healthy0Tok.Token,
		}},
	}); err != nil {
		t.Fatalf("UnclaimAndPark(healthy0): %v", err)
	}

	// 4. Advance clock past missing1 and healthy2. ClaimBatch(MaxItems: 2) runs
	// with parallelActive=true: reading[0]=healthy0, >2100 busy rows precede
	// reading[1]=missing1. ClaimBatch must record missing1 and deliver
	// [healthy0, healthy2] cleanly!
	clk.Advance(20 * time.Second)
	cb, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   2,
		LeaseTTLMS: 60_000,
		ClientID:   "worker",
	})
	if err != nil {
		t.Fatalf("ClaimBatch(MaxItems=2, parallelActive) = %v, want nil", err)
	}
	if len(cb.Items) != 2 || cb.Items[0].ItemKey != healthy0.ItemKey || cb.Items[1].ItemKey != healthy2.ItemKey {
		t.Fatalf("ClaimBatch delivered %+v, want [healthy0=%x, healthy2=%x]",
			cb.Items, healthy0.ItemKey, healthy2.ItemKey)
	}
	if r.part.missingColdRefCount.Load() != 1 {
		t.Fatalf("expected missing1 recorded in missingColdRefs (count=%d, want 1; missing1=%x)",
			r.part.missingColdRefCount.Load(), missing1.ItemKey)
	}
}

// TestA8_ClaimBatchHeadRestartResetsReadBusyAndSkippedMissing verifies P2-4:
// skippedMissing and readBusy do not leak across head-restart paths in
// ClaimBatch (retrySegNotFound parallelActive head-reset, coldMutateGen
// restart, and parallelActive && needPayloadCancelCheck restart).
func TestA8_ClaimBatchHeadRestartResetsReadBusyAndSkippedMissing(t *testing.T) {
	t.Run("RetrySegNotFoundParallelActiveHeadResetClearsSkippedMissing", func(t *testing.T) {
		ctx := context.Background()
		r, clk, ptr, _ := newMissingSegmentReplica(t, 8840)
		defer r.close()
		base := clk.NowMS()

		// 1. Enqueue lostA into segment 1 and lose segment 1.
		lostA, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("lost-a"),
			AtMS:    base + 10_000,
			Payload: []byte("lost-a"),
		})
		if err != nil {
			t.Fatalf("Enqueue lostA: %v", err)
		}
		loseColdSegment(t, r)

		// Advance past lostA and run ClaimBatch once so lostA is recorded in
		// missingColdRefs (future scans skip lostA and set skippedMissing=true).
		clk.Advance(15 * time.Second)
		if _, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   1,
			LeaseTTLMS: 30_000,
			ClientID:   "prime",
		}); !errors.Is(err, ErrColdSegmentMissing) {
			t.Fatalf("priming ClaimBatch = %v, want ErrColdSegmentMissing", err)
		}
		if r.part.missingColdRefCount.Load() != 1 {
			t.Fatalf("expected lostA recorded in missingColdRefs, count=%d", r.part.missingColdRefCount.Load())
		}

		// 2. Enqueue lostB into segment 2 and lose segment 2 (NOT yet recorded
		// in missingColdRefs).
		lostB, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("lost-b"),
			AtMS:    clk.NowMS() + 5_000,
			Payload: []byte("lost-b"),
		})
		if err != nil {
			t.Fatalf("Enqueue lostB: %v", err)
		}
		loseColdSegment(t, r)
		clk.Advance(10 * time.Second)

		// 3. Run parallelActive ClaimBatch(MaxItems: 2): pass 1 drops lostA
		// (setting skippedMissing=true), selects reading=[lostB], and calls
		// readColdPayloadBatch([lostB]). On ReadPayloadBatch's ctx.Err() check
		// (call 3: call 1 = loop top, call 2 = ScanDueOrderAfterInto, call 3 =
		// ReadPayloadBatch), cancel BOTH lostA and lostB so after
		// retrySegNotFound head-reset the queue is empty.
		// skippedMissing must NOT leak from pass 1!
		var hookFired bool
		var missingCountAfterHook uint64
		claimCtx := &interruptNthErrCtx{
			Context: ctx,
			onErr: func(call int) {
				if call != 3 || hookFired {
					return
				}
				hookFired = true
				if cerr := r.part.CancelItem(ctx, queue.CancelItemReq{Pointer: ptr, ItemIDHash: lostA.ItemKey}); cerr != nil {
					t.Errorf("CancelItem(lostA): %v", cerr)
				}
				if cerr := r.part.CancelItem(ctx, queue.CancelItemReq{Pointer: ptr, ItemIDHash: lostB.ItemKey}); cerr != nil {
					t.Errorf("CancelItem(lostB): %v", cerr)
				}
				missingCountAfterHook = r.part.ColdSegmentMissingCount()
			},
		}
		resp, err := r.part.ClaimBatch(claimCtx, ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   2,
			LeaseTTLMS: 30_000,
			ClientID:   "w",
		})
		if !hookFired {
			t.Fatal("expected hook to fire before readColdPayloadBatch")
		}
		if err != nil {
			t.Fatalf("ClaimBatch after head-reset with all missing items canceled = %v, want nil (skippedMissing leaked)", err)
		}
		if len(resp.Items) != 0 || resp.RetrySelection {
			t.Fatalf("ClaimBatch resp = %+v, want empty and RetrySelection=false", resp)
		}
		if got := r.part.ColdSegmentMissingCount(); got != missingCountAfterHook {
			t.Fatalf("ColdSegmentMissingCount incremented from %d to %d after head-reset", missingCountAfterHook, got)
		}
	})

	t.Run("ColdMutateGenAndWindowCancelHeadRestartClearSkippedMissingAndReadBusy", func(t *testing.T) {
		for _, withWindowCancel := range []bool{false, true} {
			name := "ColdMutateGenRestart"
			if withWindowCancel {
				name = "NeedPayloadCancelCheckRestart"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				r, clk, ptr, _ := newMissingSegmentReplica(t, 8841)
				defer r.close()
				base := clk.NowMS()

				// Record lostA in missingColdRefs for the ColdMutateGenRestart
				// variant (which cancels lostA via CancelItem and bumps
				// coldMutateGen). For NeedPayloadCancelCheckRestart we avoid
				// CancelItem so coldMutateGen stays unchanged and ClaimBatch
				// takes the parallelActive && needPayloadCancelCheck restart
				// path directly.
				var lostA EnqueueResp
				if !withWindowCancel {
					var err error
					lostA, err = r.part.Enqueue(ctx, queue.EnqueueReq{
						Pointer: ptr,
						ItemID:  []byte("lost-a"),
						AtMS:    base + 10_000,
						Payload: []byte("lost-a"),
					})
					if err != nil {
						t.Fatalf("Enqueue lostA: %v", err)
					}
					loseColdSegment(t, r)
					clk.Advance(15 * time.Second)
					if _, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
						Pointer:    ptr,
						MaxItems:   1,
						LeaseTTLMS: 30_000,
						ClientID:   "prime",
					}); !errors.Is(err, ErrColdSegmentMissing) {
						t.Fatalf("priming ClaimBatch = %v, want ErrColdSegmentMissing", err)
					}
				}

				// Enqueue 70 cold items in a healthy segment and lease them all
				// so chunk 1 (scanLimit=64) saturates without filling maxItems=2
				// and advances hasColdCursor=true.
				const busyN = 70
				for i := range busyN {
					if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
						Pointer: ptr,
						ItemID:  []byte(fmt.Sprintf("busy-%03d", i)),
						GroupID: runIDAt(base+30_000, i),
						AtMS:    clk.NowMS() + 5_000,
						Payload: []byte("busy"),
					}); err != nil {
						t.Fatalf("Enqueue busy-%d: %v", i, err)
					}
				}
				clk.Advance(10 * time.Second)
				claimedBusy := 0
				for claimedBusy < busyN {
					cb, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
						Pointer:    ptr,
						MaxItems:   64,
						LeaseTTLMS: 600_000,
						ClientID:   "busy-holder",
					})
					if err != nil {
						t.Fatalf("ClaimBatch(busy): %v", err)
					}
					if len(cb.Items) == 0 {
						t.Fatalf("leased only %d of %d busy items", claimedBusy, busyN)
					}
					claimedBusy += len(cb.Items)
				}

				// Enqueue one unleased item at the head (earlier AtMS than all
				// busy items) and mark it in prov.reading so chunk 1 sets
				// readBusy=true!
				busyReading, err := r.part.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr,
					ItemID:  []byte("peer-reading"),
					GroupID: runIDAt(base, 1),
					AtMS:    base + 10_001,
					Payload: []byte("peer-reading"),
				})
				if err != nil {
					t.Fatalf("Enqueue busyReading: %v", err)
				}
				if err := r.cstore.FlushAndSync(ctx); err != nil {
					t.Fatalf("FlushAndSync: %v", err)
				}
				// Ensure busyReading is in cold storage (it was enqueued with
				// past AtMS so it landed hot; reclaim it to cold).
				_ = r.part.TryReclaimBytes(1 << 20)
				_, d, ok := r.part.stripes[ptr.StripeIndex()].store.LookupByPointer(ptr)
				if !ok {
					t.Fatal("pointer missing")
				}
				qid := d.QueueID()
				r.part.prov.mu.Lock()
				if r.part.prov.reading[qid] == nil {
					r.part.prov.reading[qid] = make(map[queue.ItemKey]struct{})
				}
				r.part.prov.reading[qid][busyReading.ItemKey] = struct{}{}
				r.part.prov.mu.Unlock()

				genBefore := r.part.coldMutateGenFor(ptr)

				// Intercept between chunk 1 (where readBusy=true and
				// hasColdCursor=true, plus skippedMissing=true in the
				// ColdMutateGenRestart variant) and chunk 2.
				var fired bool
				var missingCountAfterHook uint64
				errCtx := &interruptNthErrCtx{
					Context: ctx,
					onErr: func(call int) {
						// Chunk 1 does ctx.Err() at loop top (call 1) and inside
						// ScanDueOrderAfterInto (call 2); loop top of chunk 2 is call 3.
						if call != 3 || fired {
							return
						}
						fired = true
						r.part.prov.mu.Lock()
						delete(r.part.prov.reading[qid], busyReading.ItemKey)
						r.part.prov.mu.Unlock()
						if withWindowCancel {
							// BulkCancel covers busyReading's group without
							// bumping coldMutateGen, so chunk 2 enters the
							// parallelActive && needPayloadCancelCheck restart.
							if berr := r.part.BulkCancel(ctx, queue.BulkCancelReq{
								GroupScope: ptr.Scope.L4,
								StartMS:    base - 10_000,
								EndMS:      base + 500,
							}); berr != nil {
								t.Errorf("BulkCancel: %v", berr)
							}
						} else {
							if cerr := r.part.CancelItem(ctx, queue.CancelItemReq{Pointer: ptr, ItemIDHash: lostA.ItemKey}); cerr != nil {
								t.Errorf("CancelItem(lostA): %v", cerr)
							}
							if cerr := r.part.CancelItem(ctx, queue.CancelItemReq{Pointer: ptr, ItemIDHash: busyReading.ItemKey}); cerr != nil {
								t.Errorf("CancelItem(busyReading): %v", cerr)
							}
						}
						missingCountAfterHook = r.part.ColdSegmentMissingCount()
					},
				}

				resp, err := r.part.ClaimBatch(errCtx, ClaimBatchReq{
					Pointer:    ptr,
					MaxItems:   2,
					LeaseTTLMS: 30_000,
					ClientID:   "w",
				})
				if !fired {
					t.Fatal("expected chunk-2 head-restart hook to fire")
				}
				if withWindowCancel && r.part.coldMutateGenFor(ptr) != genBefore {
					t.Fatalf("expected coldMutateGen unchanged for NeedPayloadCancelCheckRestart (%d -> %d)", genBefore, r.part.coldMutateGenFor(ptr))
				}
				if err != nil {
					t.Fatalf("ClaimBatch = %v, want nil (skippedMissing leaked across head restart)", err)
				}
				if len(resp.Items) != 0 || resp.RetrySelection {
					t.Fatalf("ClaimBatch resp = %+v, want empty and RetrySelection=false (readBusy leaked across head restart)", resp)
				}
				if got := r.part.ColdSegmentMissingCount(); got != missingCountAfterHook {
					t.Fatalf("ColdSegmentMissingCount incremented from %d to %d after head restart", missingCountAfterHook, got)
				}
			})
		}
	})
}

type interruptNthErrCtx struct {
	context.Context
	calls int
	onErr func(call int)
}

func (c *interruptNthErrCtx) Err() error {
	c.calls++
	if c.onErr != nil {
		c.onErr(c.calls)
	}
	return c.Context.Err()
}
