package cluster_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/oklog/ulid/v2"
)

func embeddedCreateReq(id ulid.ULID, ns, key string) statestore.CreateRecordReq {
	req := statestore.CreateRecordReq{
		ID: id,
		Meta: statestore.RecordMeta{
			ID:   id,
			Body: []byte(`{"v":1}`),
		},
		Events: [][]byte{[]byte(`{"name":"embedded/test"}`)},
	}
	if key != "" {
		req.Keys.GlobalKey = &statestore.GlobalKeyRef{
			Namespace: ns,
			Key:       key,
		}
	}
	return req
}

func TestEmbedded_InMemoryRunAndIdemLifecycleAndSweep(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_760_000_000, 0))
	rng := sim.NewRand(7701)

	emb, err := cluster.NewEmbedded(ctx, cluster.EmbeddedConfig{
		KeyTTL: time.Hour,
		Clock:  clk,
		EngineOpts: []engine.Option{
			engine.WithArenaBytes(8 << 20),
			engine.WithMaxRuns(256),
		},
	})
	if err != nil {
		t.Fatalf("NewEmbedded: %v", err)
	}
	defer func() { _ = emb.Close() }()

	if emb.Node().WALCoordinator() != nil {
		t.Fatal("expected nil WALCoordinator in pure in-memory embedded mode")
	}
	if emb.RunEngine() == nil || emb.IdemStore() == nil || emb.Client() == nil {
		t.Fatal("expected RunEngine, IdemStore, and Client to be non-nil")
	}

	c := emb.Client()
	id1 := rng.NewULID(uint64(clk.NowMS()))
	if _, err := c.CreateRecord(ctx, embeddedCreateReq(id1, "acct-1", "k-emb-1")); err != nil {
		t.Fatalf("CreateRecord(id1): %v", err)
	}

	// Duplicate explicit key on a different RunID must return ErrAlreadyExists with id1.
	id2 := rng.NewULID(uint64(clk.NowMS()))
	dupSec, err := c.CreateRecord(ctx, embeddedCreateReq(id2, "acct-1", "k-emb-1"))
	if !errors.Is(err, statestore.ErrAlreadyExists) || dupSec.Meta.ID != id1 {
		t.Fatalf("dup CreateRecord = (%s, %v), want (%s, ErrAlreadyExists)", dupSec.Meta.ID, err, id1)
	}

	// LookupKey must find the active key on the Idem shard.
	lk, err := c.LookupKey(ctx, statestore.GlobalKeyRef{Namespace: "acct-1", Key: "k-emb-1"}, nil)
	if err != nil || lk.Status != statestore.TTLKeyExists || lk.Value != id1 {
		t.Fatalf("LookupKey = (%+v, %v), want Exists(%s)", lk, err, id1)
	}

	// Delete id1 and wait for async outbox tombstone propagation to Idem shard.
	if err := c.DeleteRecord(ctx, statestore.DeleteRecordReq{ID: id1}); err != nil {
		t.Fatalf("DeleteRecord(id1): %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		res, lErr := c.LookupKey(ctx, statestore.GlobalKeyRef{Namespace: "acct-1", Key: "k-emb-1"}, nil)
		if lErr == nil && res.Status == statestore.TTLKeyTombstone && res.Value == id1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for idem tombstone: last=(%+v, %v)", res, lErr)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Creating another run with the tombstoned key must return ErrTombstoned.
	id3 := rng.NewULID(uint64(clk.NowMS()))
	if _, err := c.CreateRecord(ctx, embeddedCreateReq(id3, "acct-1", "k-emb-1")); !errors.Is(err, statestore.ErrTombstoned) {
		t.Fatalf("CreateRecord after delete = %v, want ErrTombstoned", err)
	}

	// Advance clock past KeyTTL and verify ReclaimSharedWAL sweeps expired entries in memory.
	clk.Advance(2 * time.Hour)
	if _, err := emb.Node().SendReport(ctx); err != nil {
		t.Fatalf("SendReport after clock advance: %v", err)
	}
	if _, err := emb.Node().ReclaimSharedWAL(); err != nil {
		t.Fatalf("ReclaimSharedWAL in-memory: %v", err)
	}
	if swept := emb.IdemStore().SweepExpired(); swept != 0 {
		t.Fatalf("expected ReclaimSharedWAL to have already swept expired entries, remaining swept=%d", swept)
	}
	if _, st := emb.IdemStore().Lookup("acct-1", "k-emb-1"); st != cluster.IdemClaimNotFound {
		t.Fatalf("expected NotFound after expiry sweep, got %v", st)
	}

	// After TTL expiry, key can be reused cleanly.
	id4 := rng.NewULID(uint64(clk.NowMS()))
	if _, err := c.CreateRecord(ctx, embeddedCreateReq(id4, "acct-1", "k-emb-1")); err != nil {
		t.Fatalf("CreateRecord after expiry = %v, want nil", err)
	}
}

func TestEmbedded_PersistedRestartPreservesRunAndIdemTombstone(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	openEmb := func() *cluster.Embedded {
		t.Helper()
		emb, err := cluster.NewEmbedded(ctx, cluster.EmbeddedConfig{
			DataDir: dir,
			KeyTTL:  24 * time.Hour,
			EngineOpts: []engine.Option{
				engine.WithArenaBytes(8 << 20),
				engine.WithMaxRuns(256),
			},
		})
		if err != nil {
			t.Fatalf("NewEmbedded(dir): %v", err)
		}
		return emb
	}

	emb1 := openEmb()
	idLive := ulid.Make()
	idDel := ulid.Make()
	if _, err := emb1.Client().CreateRecord(ctx, embeddedCreateReq(idLive, "acct-p", "k-live")); err != nil {
		t.Fatalf("CreateRecord(idLive): %v", err)
	}
	if _, err := emb1.Client().AppendItem(ctx, statestore.AppendItemReq{
		ID:     idLive,
		ItemID: "step-1",
		Data:   []byte(`"persisted"`),
	}); err != nil {
		t.Fatalf("AppendItem(idLive): %v", err)
	}
	if _, err := emb1.Client().CreateRecord(ctx, embeddedCreateReq(idDel, "acct-p", "k-del")); err != nil {
		t.Fatalf("CreateRecord(idDel): %v", err)
	}
	if err := emb1.Client().DeleteRecord(ctx, statestore.DeleteRecordReq{ID: idDel}); err != nil {
		t.Fatalf("DeleteRecord(idDel): %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		res, lErr := emb1.Client().LookupKey(ctx, statestore.GlobalKeyRef{Namespace: "acct-p", Key: "k-del"}, nil)
		if lErr == nil && res.Status == statestore.TTLKeyTombstone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for idem tombstone before restart: (%+v, %v)", res, lErr)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := emb1.Close(); err != nil {
		t.Fatalf("Close emb1: %v", err)
	}

	// Reopen against the same directory and verify run data, live key, and deleted tombstone survived!
	emb2 := openEmb()
	defer func() { _ = emb2.Close() }()

	sec, err := emb2.Client().LoadSections(ctx, idLive, statestore.SectionItems)
	if err != nil || string(sec.Items["step-1"]) != `"persisted"` {
		t.Fatalf("LoadSections(idLive) after restart = (%v, %v), want step-1=\"persisted\"", sec.Items, err)
	}
	if _, err := emb2.Client().CreateRecord(ctx, embeddedCreateReq(ulid.Make(), "acct-p", "k-live")); !errors.Is(err, statestore.ErrAlreadyExists) {
		t.Fatalf("dup k-live after restart = %v, want ErrAlreadyExists", err)
	}
	if _, err := emb2.Client().CreateRecord(ctx, embeddedCreateReq(ulid.Make(), "acct-p", "k-del")); !errors.Is(err, statestore.ErrTombstoned) {
		t.Fatalf("recreate k-del after restart = %v, want ErrTombstoned", err)
	}
}

// TestEmbedded_MigrateChecksGlobalKeyClaim checks that a Migrate does not
// bring back a deleted run.  a Migrate of a live run onto its own key or a
// free key succeeds, and a key that another live run owns stays with that run.
func TestEmbedded_MigrateChecksGlobalKeyClaim(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_760_000_000, 0))
	rng := sim.NewRand(7731)
	emb, err := cluster.NewEmbedded(ctx, cluster.EmbeddedConfig{
		KeyTTL: 24 * time.Hour,
		Clock:  clk,
		EngineOpts: []engine.Option{
			engine.WithArenaBytes(8 << 20),
			engine.WithMaxRuns(256),
		},
	})
	if err != nil {
		t.Fatalf("NewEmbedded: %v", err)
	}
	defer func() { _ = emb.Close() }()
	c := emb.Client()

	migrateReq := func(id ulid.ULID, key string) statestore.CreateRecordReq {
		req := embeddedCreateReq(id, "acct", key)
		req.ReplaceIfExists = true
		return req
	}
	lookup := func(key string) statestore.TTLKeyResult {
		t.Helper()
		res, err := c.LookupKey(ctx, statestore.GlobalKeyRef{
			Namespace: "acct",
			Key:       key,
		}, nil)
		if err != nil {
			t.Fatalf("LookupKey(%s): %v", key, err)
		}
		return res
	}

	t.Run("live run keeps its key", func(t *testing.T) {
		id := rng.NewULID(uint64(clk.NowMS()))
		if _, err := c.CreateRecord(ctx, embeddedCreateReq(id, "acct", "k-own")); err != nil {
			t.Fatalf("CreateRecord: %v", err)
		}
		if _, err := c.CreateRecord(ctx, migrateReq(id, "k-own")); err != nil {
			t.Fatalf("Migrate onto its own key: %v", err)
		}
		if _, err := c.CreateRecord(ctx, migrateReq(id, "k-free")); err != nil {
			t.Fatalf("Migrate onto a free key: %v", err)
		}
		if res := lookup("k-free"); res.Status != statestore.TTLKeyExists || res.Value != id {
			t.Fatalf("LookupKey(k-free) = %+v, want Exists(%s)", res, id)
		}
	})

	t.Run("deleted run stays deleted", func(t *testing.T) {
		id := rng.NewULID(uint64(clk.NowMS()))
		if _, err := c.CreateRecord(ctx, embeddedCreateReq(id, "acct", "k-deleted")); err != nil {
			t.Fatalf("CreateRecord: %v", err)
		}
		if err := c.DeleteRecord(ctx, statestore.DeleteRecordReq{ID: id}); err != nil {
			t.Fatalf("DeleteRecord: %v", err)
		}
		dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := emb.Node().DrainTombstones(dctx); err != nil {
			t.Fatalf("DrainTombstones: %v", err)
		}
		if res := lookup("k-deleted"); res.Status != statestore.TTLKeyTombstone {
			t.Fatalf("LookupKey(k-deleted) = %+v, want a tombstone", res)
		}

		// the second Migrate runs after the 300 s RunIndex tombstone expires,
		// so only the Idem shard tombstone remains.
		for _, adv := range []time.Duration{0, 6 * time.Minute} {
			clk.Advance(adv)
			sec, err := c.CreateRecord(ctx, migrateReq(id, "k-deleted"))
			if !errors.Is(err, statestore.ErrTombstoned) || sec.TombstoneID != id {
				t.Fatalf("Migrate of a deleted run after +%v = (TombstoneID=%s, err=%v), want (%s, ErrTombstoned)", adv, sec.TombstoneID, err, id)
			}
			if ok, err := c.RecordExists(ctx, id); err != nil || ok {
				t.Fatalf("deleted run after Migrate +%v: exists=%v err=%v", adv, ok, err)
			}
		}
	})

	t.Run("key of another live run", func(t *testing.T) {
		owner := rng.NewULID(uint64(clk.NowMS()))
		if _, err := c.CreateRecord(ctx, embeddedCreateReq(owner, "acct", "k-taken")); err != nil {
			t.Fatalf("CreateRecord(owner): %v", err)
		}
		other := rng.NewULID(uint64(clk.NowMS()) + 1)
		if _, err := c.CreateRecord(ctx, embeddedCreateReq(other, "acct", "k-other")); err != nil {
			t.Fatalf("CreateRecord(other): %v", err)
		}
		if _, err := c.CreateRecord(ctx, migrateReq(other, "k-taken")); err != nil {
			t.Fatalf("Migrate onto another run's key: %v", err)
		}
		if res := lookup("k-taken"); res.Status != statestore.TTLKeyExists || res.Value != owner {
			t.Fatalf("LookupKey(k-taken) = %+v, want Exists(%s)", res, owner)
		}
	})
}
