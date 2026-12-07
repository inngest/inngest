package cluster

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/oklog/ulid/v2"
)

// idemDownTransport fails every Idem tombstone RPC while down is set, as an
// Idem shard with no reachable primary does.
type idemDownTransport struct {
	RPCTransport
	down atomic.Bool
}

func (t *idemDownTransport) Call(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	if msgID == MsgIdemTombstoneReq && t.down.Load() {
		return 0, nil, ErrPeerUnavailable
	}
	return t.RPCTransport.Call(ctx, addr, msgID, payload)
}

// TestIdemShardRecoveryResendsRecentTombstones checks that a Run shard
// primary resends the Idem tombstones that failed while an Idem shard was
// down, once that shard gets a new primary.  deletes older than
// idemRecoveryReemitWindow are not resent.
func TestIdemShardRecoveryResendsRecentTombstones(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_760_000_000, 0))
	rng := sim.NewRand(7741)
	emb, err := NewEmbedded(ctx, EmbeddedConfig{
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
	n := emb.Node()
	tr := &idemDownTransport{RPCTransport: n.transport}
	n.transport = tr
	c := emb.Client()

	keyStatus := func(key string) statestore.TTLKeyStatus {
		t.Helper()
		res, err := c.LookupKey(ctx, statestore.GlobalKeyRef{
			Namespace: "acct",
			Key:       key,
		}, nil)
		if err != nil {
			t.Fatalf("LookupKey(%s): %v", key, err)
		}
		return res.Status
	}
	// deleteWhileIdemDown deletes a keyed run while every Idem tombstone RPC
	// fails, and returns after the outbox gives up on it.
	deleteWhileIdemDown := func(key string) ulid.ULID {
		t.Helper()
		id := rng.NewULID(uint64(clk.NowMS()))
		req := statestore.CreateRecordReq{
			ID: id,
			Meta: statestore.RecordMeta{
				ID:   id,
				Body: []byte(`{}`),
			},
			Events: [][]byte{[]byte(`{}`)},
			Keys: statestore.RecordKeys{
				GlobalKey: &statestore.GlobalKeyRef{
					Namespace: "acct",
					Key:       key,
				},
			},
		}
		if _, err := c.CreateRecord(ctx, req); err != nil {
			t.Fatalf("CreateRecord(%s): %v", key, err)
		}
		tr.down.Store(true)
		if err := c.DeleteRecord(ctx, statestore.DeleteRecordReq{ID: id}); err != nil {
			t.Fatalf("DeleteRecord(%s): %v", key, err)
		}
		// the retry backoff sleeps on the sim clock.
		for i := 0; i < 200 && n.tombstonePending.Load() > 0; i++ {
			clk.Advance(time.Second)
			time.Sleep(2 * time.Millisecond)
		}
		if p := n.tombstonePending.Load(); p != 0 {
			t.Fatalf("outbox still has %d tombstones pending for %s", p, key)
		}
		if st := keyStatus(key); st != statestore.TTLKeyExists {
			t.Fatalf("key %s after failed delivery = %v, want it still live", key, st)
		}
		return id
	}

	deleteWhileIdemDown("k-old")
	clk.Advance(idemRecoveryReemitWindow + time.Minute)
	deleteWhileIdemDown("k-recent")
	tr.down.Store(false)

	cur := n.currentTable()
	n.noteRecoveredIdemShards(cur, cur)
	n.idemReemitMu.Lock()
	pending := len(n.idemReemitPending)
	n.idemReemitMu.Unlock()
	if pending != 0 {
		t.Fatalf("an unchanged table marked %d Idem shards for a resend", pending)
	}

	// the previous table had no primary for any Idem shard.
	prev := cur.Clone()
	for _, sid := range prev.IdemShardIDs {
		row := prev.Shards[sid]
		row.Primary = ""
		prev.Shards[sid] = row
	}
	n.noteRecoveredIdemShards(prev, cur)

	deadline := time.Now().Add(5 * time.Second)
	for keyStatus("k-recent") != statestore.TTLKeyTombstone {
		if time.Now().After(deadline) {
			t.Fatal("the Idem tombstone of the recent delete was not resent after the Idem shard recovered")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if st := keyStatus("k-old"); st != statestore.TTLKeyExists {
		t.Fatalf("key of a delete older than the resend window = %v, want it still live", st)
	}
}
