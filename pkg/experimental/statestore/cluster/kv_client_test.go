package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

type recordedKVCall struct {
	addr    string
	msgID   uint8
	payload []byte
	bulk    bool
}

type mockKVTransport struct {
	mu      sync.Mutex
	calls   []recordedKVCall
	handler func(ctx context.Context, addr string, msgID uint8, payload []byte, bulk bool) (uint8, []byte, error)
}

func (m *mockKVTransport) Call(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	return m.dispatch(ctx, addr, msgID, payload, false)
}

func (m *mockKVTransport) CallBulk(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	return m.dispatch(ctx, addr, msgID, payload, true)
}

func (m *mockKVTransport) dispatch(ctx context.Context, addr string, msgID uint8, payload []byte, bulk bool) (uint8, []byte, error) {
	cp := append([]byte(nil), payload...)
	m.mu.Lock()
	m.calls = append(m.calls, recordedKVCall{addr: addr, msgID: msgID, payload: cp, bulk: bulk})
	h := m.handler
	m.mu.Unlock()
	if h == nil {
		return 0, nil, ErrPeerUnavailable
	}
	return h(ctx, addr, msgID, cp, bulk)
}

func (m *mockKVTransport) snapshot() []recordedKVCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]recordedKVCall, len(m.calls))
	copy(out, m.calls)
	return out
}

func (m *mockKVTransport) reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = nil
}

func newTestKVCoord(t *testing.T, numKVShards int) (*MemCoordinator, *Table) {
	t.Helper()
	coord := NewMemCoordinator(sys.NewRealClock())
	tbl, err := coord.Propose(context.Background(), Command{
		Type:         CmdInit,
		RF:           2,
		NumRunShards: 1,
		NumKVShards:  numKVShards,
		Nodes: []NodeRow{
			{ID: "n1", Addr: "addr-n1", AZ: "az-a", BootID: "b1", Voter: true},
			{ID: "n2", Addr: "addr-n2", AZ: "az-b", BootID: "b2", Voter: true},
			{ID: "n3", Addr: "addr-n3", AZ: "az-c", BootID: "b3", Voter: true},
		},
	})
	if err != nil {
		t.Fatalf("CmdInit: %v", err)
	}
	return coord, tbl
}

func newTestKVClient(t *testing.T, tr RPCTransport, coord Coordinator) *Client {
	t.Helper()
	c, err := NewClient(ClientConfig{
		Transport:    tr,
		Coordinator:  coord,
		MaxRetries:   4,
		RetryBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return c
}

func TestKVClientRoutingViaKVSlots(t *testing.T) {
	coord, tbl := newTestKVCoord(t, 4)
	if len(tbl.KVShardIDs) != 4 {
		t.Fatalf("expected 4 KV shards, got %d", len(tbl.KVShardIDs))
	}

	// Find keys that route to each distinct KV shard via RouteKVKey.
	keysByShard := make(map[uint32]kvstore.Key, len(tbl.KVShardIDs))
	for i := range 5000 {
		if len(keysByShard) == len(tbl.KVShardIDs) {
			break
		}
		k := testKVKey(t, kvstore.KindValue, byte(i), "ns", fmt.Sprintf("key_%d", i))
		sr, ok := tbl.RouteKVKey(k)
		if !ok {
			t.Fatalf("RouteKVKey returned false for valid table")
		}
		if _, exists := keysByShard[sr.ShardID]; !exists {
			keysByShard[sr.ShardID] = k
		}
	}
	if len(keysByShard) != len(tbl.KVShardIDs) {
		t.Fatalf("only covered %d/%d KV shards", len(keysByShard), len(tbl.KVShardIDs))
	}

	tr := &mockKVTransport{
		handler: func(_ context.Context, addr string, msgID uint8, payload []byte, bulk bool) (uint8, []byte, error) {
			if msgID != MsgKVGet {
				t.Fatalf("unexpected msgID %d", msgID)
			}
			if bulk {
				t.Fatalf("small KVGet must use control lane")
			}
			req, err := DecodeKVGetReq(payload)
			if err != nil {
				return 0, nil, err
			}
			wantShard, ok := tbl.RouteKVKey(req.Key)
			if !ok {
				t.Fatalf("RouteKVKey failed")
			}
			wantNode, _ := tbl.Node(wantShard.Primary)
			if addr != wantNode.Addr {
				t.Fatalf("routed to %q, want %q (shard %d)", addr, wantNode.Addr, wantShard.ShardID)
			}
			if req.Header.ShardID != wantShard.ShardID || req.Header.Epoch != wantShard.Epoch || req.Header.TableVersion != tbl.Version {
				t.Fatalf("header mismatch: got %+v, want shard=%d epoch=%d ver=%d",
					req.Header, wantShard.ShardID, wantShard.Epoch, tbl.Version)
			}
			respBytes, err := EncodeKVGetResp(KVGetResp{
				Meta:  kvstore.Meta{Version: uint64(wantShard.ShardID), ValueLen: 2},
				Value: []byte("ok"),
			})
			return MsgKVGet, respBytes, err
		},
	}

	client := newTestKVClient(t, tr, coord)
	for shardID, k := range keysByShard {
		meta, val, err := client.KVGet(context.Background(), k)
		if err != nil {
			t.Fatalf("KVGet(shard %d): %v", shardID, err)
		}
		if meta.Version != uint64(shardID) || string(val) != "ok" {
			t.Fatalf("KVGet(shard %d): got meta=%+v val=%q", shardID, meta, val)
		}
	}
}

func TestKVClientMissingKVShardsReturnsErrShardNotFound(t *testing.T) {
	coord, _ := newTestKVCoord(t, 0)
	tr := &mockKVTransport{}
	client := newTestKVClient(t, tr, coord)

	k := testKVKey(t, kvstore.KindValue, 1, "ns", "k1")
	_, _, err := client.KVGet(context.Background(), k)
	if !errors.Is(err, ErrShardNotFound) {
		t.Fatalf("KVGet with 0 KV shards: got %v, want ErrShardNotFound", err)
	}
	if calls := tr.snapshot(); len(calls) != 0 {
		t.Fatalf("expected 0 RPC calls when no KV shards exist, got %d", len(calls))
	}
}

func TestKVClientRefreshDiscoversKVShards(t *testing.T) {
	// Seed-based client initially caches a table with 0 KV shards, then refreshes
	// from seed and discovers KV shards on version 2.
	_, tblV1 := newTestKVCoord(t, 0)
	_, tblV2 := newTestKVCoord(t, 2)
	tblV2.Version = tblV1.Version + 1

	k := testKVKey(t, kvstore.KindValue, 3, "ns", "k1")
	wantShard, ok := tblV2.RouteKVKey(k)
	if !ok {
		t.Fatalf("RouteKVKey failed on v2")
	}
	wantNode, _ := tblV2.Node(wantShard.Primary)

	var refreshed bool
	tr := &mockKVTransport{
		handler: func(_ context.Context, addr string, msgID uint8, payload []byte, _ bool) (uint8, []byte, error) {
			if msgID == MsgGetTableReq {
				refreshed = true
				b, err := EncodeGetTableResp(tblV2, "addr-n1", nil)
				return MsgGetTableResp, b, err
			}
			if msgID != MsgKVGet {
				t.Fatalf("unexpected msgID %d", msgID)
			}
			if addr != wantNode.Addr {
				t.Fatalf("routed to %q, want %q", addr, wantNode.Addr)
			}
			b, err := EncodeKVGetResp(KVGetResp{Meta: kvstore.Meta{Version: 7}, Value: []byte("found")})
			return MsgKVGet, b, err
		},
	}

	client, err := NewClient(ClientConfig{
		Transport:    tr,
		Seeds:        []string{"addr-n1"},
		MaxRetries:   3,
		RetryBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	client.storeTableIfNewer(tblV1)

	meta, val, err := client.KVGet(context.Background(), k)
	if err != nil {
		t.Fatalf("KVGet after refresh: %v", err)
	}
	if !refreshed {
		t.Fatalf("expected table refresh")
	}
	if meta.Version != 7 || string(val) != "found" {
		t.Fatalf("unexpected result meta=%+v val=%q", meta, val)
	}
}

func TestKVClientRedirectOnNotPrimaryAndWrongShard(t *testing.T) {
	for _, withHint := range []bool{true, false} {
		name := "NotPrimaryError_with_hint"
		if !withHint {
			name = "NotPrimaryError_refresh_without_hint"
		}
		t.Run(name, func(t *testing.T) {
			coord, tbl := newTestKVCoord(t, 2)
			k := testKVKey(t, kvstore.KindValue, 7, "ns", "redirect_np")
			row1, sr, ok := tbl.RouteKVKeyPartition(k)
			if !ok {
				t.Fatalf("RouteKVKeyPartition failed")
			}
			oldPrimary, _ := tbl.Node(sr.Primary)
			// Confirm term barrier so CmdTransferPrimary is valid.
			var err error
			tbl, err = coord.Propose(context.Background(), Command{
				Type:           CmdConfirmTermBarrier,
				ShardID:        sr.ShardID,
				ExpectedEpoch:  sr.Epoch,
				ExpectedTerm:   sr.Term,
				Term:           sr.Term,
				ProposerNodeID: sr.Primary,
				ProposerBootID: oldPrimary.BootID,
			})
			if err != nil {
				t.Fatalf("CmdConfirmTermBarrier: %v", err)
			}
			sr, _ = tbl.Shard(sr.ShardID)

			// Pick the other replica as new primary.
			var newPrimaryID string
			for _, r := range sr.Replicas {
				if r != sr.Primary {
					newPrimaryID = r
					break
				}
			}
			newPrimary, _ := tbl.Node(newPrimaryID)

			var attempts int
			tr := &mockKVTransport{
				handler: func(_ context.Context, addr string, msgID uint8, payload []byte, _ bool) (uint8, []byte, error) {
					attempts++
					req, decErr := DecodeKVSetReq(payload)
					if decErr != nil {
						t.Fatalf("attempt %d DecodeKVSetReq: %v", attempts, decErr)
					}
					if attempts == 1 {
						if addr != oldPrimary.Addr {
							t.Fatalf("attempt 1 addr=%q, want %q", addr, oldPrimary.Addr)
						}
						if req.Header.ShardID != sr.ShardID || req.Header.PartitionID != row1.PartitionID || req.Header.OwnershipEpoch != row1.OwnershipEpoch {
							t.Fatalf("attempt 1 hdr=(shard=%d part=%d epoch=%d), want (shard=%d part=%d epoch=%d)",
								req.Header.ShardID, req.Header.PartitionID, req.Header.OwnershipEpoch,
								sr.ShardID, row1.PartitionID, row1.OwnershipEpoch)
						}
						// Simulate primary transfer on coordinator too.
						if _, err := coord.Propose(context.Background(), Command{
							Type:            CmdTransferPrimary,
							ShardID:         sr.ShardID,
							ExpectedEpoch:   sr.Epoch,
							ExpectedTerm:    sr.Term,
							ProposerNodeID:  sr.Primary,
							ProposerBootID:  oldPrimary.BootID,
							CandidateBootID: newPrimary.BootID,
							FromNode:        sr.Primary,
							ToNode:          newPrimaryID,
						}); err != nil {
							t.Fatalf("CmdTransferPrimary: %v", err)
						}
						npe := &NotPrimaryError{
							ShardID:      sr.ShardID,
							PrimaryNode:  newPrimaryID,
							TableVersion: tbl.Version + 1,
							Reason:       "transferred",
						}
						if withHint {
							npe.PrimaryAddr = newPrimary.Addr
						}
						b, err := EncodeKVSetResp(KVSetResp{Err: EncodeWireError(npe)})
						return MsgKVSet, b, err
					}
					if addr != newPrimary.Addr {
						t.Fatalf("attempt 2 addr=%q, want %q", addr, newPrimary.Addr)
					}
					curTbl := coord.Table()
					row2, sr2, ok := curTbl.RouteKVKeyPartition(k)
					if !ok {
						t.Fatalf("refreshed RouteKVKeyPartition failed")
					}
					if req.Header.ShardID != sr2.ShardID || req.Header.PartitionID != row2.PartitionID || req.Header.OwnershipEpoch != row2.OwnershipEpoch {
						t.Fatalf("attempt 2 hdr=(shard=%d part=%d epoch=%d), want (shard=%d part=%d epoch=%d)",
							req.Header.ShardID, req.Header.PartitionID, req.Header.OwnershipEpoch,
							sr2.ShardID, row2.PartitionID, row2.OwnershipEpoch)
					}
					b, err := EncodeKVSetResp(KVSetResp{Meta: kvstore.Meta{Version: 11}})
					return MsgKVSet, b, err
				},
			}

			client := newTestKVClient(t, tr, coord)
			meta, err := client.KVSet(context.Background(), kvstore.SetReq{Key: k, Value: []byte("v1")})
			if err != nil {
				t.Fatalf("KVSet with NotPrimary redirect: %v", err)
			}
			if attempts != 2 {
				t.Fatalf("expected 2 attempts, got %d", attempts)
			}
			if meta.Version != 11 {
				t.Fatalf("meta.Version=%d, want 11", meta.Version)
			}
		})
	}

	t.Run("WrongShardError_refreshes_table_and_retries", func(t *testing.T) {
		// Seed client starts with stale table v1, receives WrongShardError from old shard,
		// refreshes to v2 with updated KVSlots, and succeeds on the new shard.
		_, tblV1 := newTestKVCoord(t, 2)
		k := testKVKey(t, kvstore.KindValue, 9, "ns", "redirect_ws")
		row1, sr1, ok := tblV1.RouteKVKeyPartition(k)
		if !ok {
			t.Fatalf("RouteKVKeyPartition failed")
		}

		// Build v2 where the slot for k is owned by the other KV shard.
		tblV2 := tblV1.Clone()
		tblV2.Version = tblV1.Version + 1
		var otherShardID uint32
		for _, id := range tblV2.KVShardIDs {
			if id != sr1.ShardID {
				otherShardID = id
				break
			}
		}
		row2 := row1
		row2.OwnerGroupID = otherShardID
		row2.OwnershipEpoch = row1.OwnershipEpoch + 1
		tblV2.Partitions[row2.PartitionID] = row2
		tblV2.KVSlots.SetSlotsMatching(tblV2.KVSlotPartitions, uint32(row2.PartitionID), otherShardID)
		sr2 := tblV2.Shards[otherShardID]
		node2, _ := tblV2.Node(sr2.Primary)

		var kvCalls int
		tr := &mockKVTransport{
			handler: func(_ context.Context, addr string, msgID uint8, payload []byte, _ bool) (uint8, []byte, error) {
				if msgID == MsgGetTableReq {
					b, err := EncodeGetTableResp(tblV2, "addr-n1", nil)
					return MsgGetTableResp, b, err
				}
				kvCalls++
				req, err := DecodeKVDeleteReq(payload)
				if err != nil {
					return 0, nil, err
				}
				if kvCalls == 1 {
					if req.Header.ShardID != sr1.ShardID || req.Header.PartitionID != row1.PartitionID || req.Header.OwnershipEpoch != row1.OwnershipEpoch {
						t.Fatalf("attempt 1 hdr=(shard=%d part=%d epoch=%d), want (shard=%d part=%d epoch=%d)",
							req.Header.ShardID, req.Header.PartitionID, req.Header.OwnershipEpoch,
							sr1.ShardID, row1.PartitionID, row1.OwnershipEpoch)
					}
					wse := &WrongShardError{
						ShardID:         sr1.ShardID,
						ExpectedShardID: otherShardID,
						TableVersion:    tblV2.Version,
						Reason:          "slot moved",
					}
					b, err := EncodeKVDeleteResp(KVDeleteResp{Err: EncodeWireError(wse)})
					return MsgKVDelete, b, err
				}
				if req.Header.ShardID != otherShardID || req.Header.PartitionID != row2.PartitionID || req.Header.OwnershipEpoch != row2.OwnershipEpoch || addr != node2.Addr {
					t.Fatalf("attempt 2 hdr=(shard=%d part=%d epoch=%d) addr=%q, want (shard=%d part=%d epoch=%d) addr=%q",
						req.Header.ShardID, req.Header.PartitionID, req.Header.OwnershipEpoch, addr,
						otherShardID, row2.PartitionID, row2.OwnershipEpoch, node2.Addr)
				}
				b, err := EncodeKVDeleteResp(KVDeleteResp{})
				return MsgKVDelete, b, err
			},
		}

		client, err := NewClient(ClientConfig{
			Transport:    tr,
			Seeds:        []string{"addr-n1"},
			MaxRetries:   3,
			RetryBackoff: time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		client.storeTableIfNewer(tblV1)

		if err := client.KVDelete(context.Background(), kvstore.DeleteReq{Key: k}); err != nil {
			t.Fatalf("KVDelete with WrongShard redirect: %v", err)
		}
		if kvCalls != 2 {
			t.Fatalf("expected 2 KVDelete attempts, got %d", kvCalls)
		}
	})

	t.Run("PartitionMovedError_PrimaryAddr_hint_on_stale_table", func(t *testing.T) {
		// Exercises client.go:869-871 when MsgGetTableReq returns a stale table
		// after PartitionMovedError: attempt 2 MUST follow PartitionMovedError.PrimaryAddr
		// away from the stale primary, and once MsgGetTableReq returns the newer table,
		// attempt 3 MUST send the updated ShardID/PartitionID/OwnershipEpoch.
		_, tblV1 := newTestKVCoord(t, 2)
		k := testKVKey(t, kvstore.KindValue, 13, "ns", "redirect_pme_hint")
		row1, sr1, ok := tblV1.RouteKVKeyPartition(k)
		if !ok {
			t.Fatalf("RouteKVKeyPartition failed")
		}
		node1, _ := tblV1.Node(sr1.Primary)

		var otherShardID uint32
		for _, id := range tblV1.KVShardIDs {
			if id != sr1.ShardID {
				otherShardID = id
				break
			}
		}
		tblV2 := tblV1.Clone()
		tblV2.Version = tblV1.Version + 1
		row2 := row1
		row2.OwnerGroupID = otherShardID
		row2.OwnershipEpoch = row1.OwnershipEpoch + 1
		tblV2.Partitions[row2.PartitionID] = row2
		tblV2.KVSlots.SetSlotsMatching(tblV2.KVSlotPartitions, uint32(row2.PartitionID), otherShardID)
		sr2 := tblV2.Shards[otherShardID]
		if sr2.Primary == sr1.Primary {
			for _, nid := range sr2.Replicas {
				if nid != sr1.Primary {
					sr2.Primary = nid
					tblV2.Shards[otherShardID] = sr2
					break
				}
			}
		}
		node2, _ := tblV2.Node(sr2.Primary)
		if node2.Addr == node1.Addr {
			t.Fatalf("expected distinct primary addresses for redirect test (both %q)", node1.Addr)
		}

		var getTableCalls, kvCalls int
		tr := &mockKVTransport{
			handler: func(_ context.Context, addr string, msgID uint8, payload []byte, _ bool) (uint8, []byte, error) {
				if msgID == MsgGetTableReq {
					getTableCalls++
					if getTableCalls == 1 {
						// Return stale tblV1 so client MUST use PrimaryAddr hint on attempt 2.
						b, err := EncodeGetTableResp(tblV1, "addr-n1", nil)
						return MsgGetTableResp, b, err
					}
					b, err := EncodeGetTableResp(tblV2, "addr-n1", nil)
					return MsgGetTableResp, b, err
				}
				kvCalls++
				req, err := DecodeKVGetReq(payload)
				if err != nil {
					return 0, nil, err
				}
				switch kvCalls {
				case 1:
					if addr != node1.Addr || req.Header.ShardID != sr1.ShardID || req.Header.PartitionID != row1.PartitionID || req.Header.OwnershipEpoch != row1.OwnershipEpoch {
						t.Fatalf("attempt 1 addr=%q hdr=(shard=%d part=%d epoch=%d), want addr=%q (shard=%d part=%d epoch=%d)",
							addr, req.Header.ShardID, req.Header.PartitionID, req.Header.OwnershipEpoch,
							node1.Addr, sr1.ShardID, row1.PartitionID, row1.OwnershipEpoch)
					}
					pme := &PartitionMovedError{
						PartitionID:    row2.PartitionID,
						OwnerGroupID:   row2.OwnerGroupID,
						OwnershipEpoch: row2.OwnershipEpoch,
						PrimaryAddr:    node2.Addr,
					}
					b, err := EncodeKVGetResp(KVGetResp{Err: EncodeWireError(pme)})
					return MsgKVGet, b, err
				case 2:
					// Stale table refresh kept tblV1, so client MUST still route to node2.Addr via PrimaryAddr hint.
					if addr != node2.Addr {
						t.Fatalf("attempt 2 addr=%q, want hint PrimaryAddr=%q despite stale table", addr, node2.Addr)
					}
					if req.Header.PartitionID != row1.PartitionID || req.Header.OwnershipEpoch != row1.OwnershipEpoch {
						t.Fatalf("attempt 2 hdr=(part=%d epoch=%d), want stale (part=%d epoch=%d)",
							req.Header.PartitionID, req.Header.OwnershipEpoch, row1.PartitionID, row1.OwnershipEpoch)
					}
					pme := &PartitionMovedError{
						PartitionID:    row2.PartitionID,
						OwnerGroupID:   row2.OwnerGroupID,
						OwnershipEpoch: row2.OwnershipEpoch,
						PrimaryAddr:    node2.Addr,
					}
					b, err := EncodeKVGetResp(KVGetResp{Err: EncodeWireError(pme)})
					return MsgKVGet, b, err
				case 3:
					if addr != node2.Addr || req.Header.ShardID != otherShardID || req.Header.PartitionID != row2.PartitionID || req.Header.OwnershipEpoch != row2.OwnershipEpoch {
						t.Fatalf("attempt 3 addr=%q hdr=(shard=%d part=%d epoch=%d), want addr=%q (shard=%d part=%d epoch=%d)",
							addr, req.Header.ShardID, req.Header.PartitionID, req.Header.OwnershipEpoch,
							node2.Addr, otherShardID, row2.PartitionID, row2.OwnershipEpoch)
					}
					b, err := EncodeKVGetResp(KVGetResp{
						Meta:  kvstore.Meta{Version: 23, ValueLen: 7},
						Value: []byte("hint-ok"),
					})
					return MsgKVGet, b, err
				default:
					t.Fatalf("unexpected KVGet attempt %d", kvCalls)
					return 0, nil, nil
				}
			},
		}

		client, err := NewClient(ClientConfig{
			Transport:    tr,
			Seeds:        []string{"addr-n1"},
			MaxRetries:   4,
			RetryBackoff: time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		client.storeTableIfNewer(tblV1)

		meta, val, err := client.KVGet(context.Background(), k)
		if err != nil {
			t.Fatalf("KVGet with PartitionMovedError PrimaryAddr hint: %v", err)
		}
		if kvCalls != 3 || getTableCalls < 2 {
			t.Fatalf("expected 3 KVGet attempts and >=2 GetTable calls, got kvCalls=%d getTableCalls=%d", kvCalls, getTableCalls)
		}
		if meta.Version != 23 || string(val) != "hint-ok" {
			t.Fatalf("unexpected result meta=%+v val=%q", meta, val)
		}
	})
}

func TestKVClientTransportLaneSelection(t *testing.T) {
	coord, _ := newTestKVCoord(t, 2)
	valKey := testKVKey(t, kvstore.KindValue, 1, "ns", "lane_val")
	bigValKey := testKVKey(t, kvstore.KindValue, 3, "ns", "lane_big_val")
	listKey := testKVKey(t, kvstore.KindList, 2, "ns", "lane_list")

	const eightMiB = 8 << 20
	eightMiBPayload := bytes.Repeat([]byte{0x5A}, eightMiB)
	smallPayload := bytes.Repeat([]byte{0x11}, 512)
	largePayload := bytes.Repeat([]byte{0x22}, 512<<10) // 512 KiB > MaxSmallFrameBytes (256 KiB)

	tr := &mockKVTransport{
		handler: func(_ context.Context, _ string, msgID uint8, payload []byte, bulk bool) (uint8, []byte, error) {
			switch msgID {
			case MsgKVGet:
				req, err := DecodeKVGetReq(payload)
				if err != nil {
					return 0, nil, err
				}
				val := smallPayload
				if req.Key == bigValKey {
					val = eightMiBPayload
				}
				b, err := EncodeKVGetResp(KVGetResp{
					Meta:  kvstore.Meta{Version: 1, ValueLen: uint32(len(val))},
					Value: val,
				})
				if err != nil {
					return 0, nil, err
				}
				if !bulk && len(b) > MaxSmallFrameBytes {
					return 0, nil, tcp.ErrFrameTooLarge
				}
				return MsgKVGet, b, nil
			case MsgKVSet:
				b, err := EncodeKVSetResp(KVSetResp{Meta: kvstore.Meta{Version: 2}})
				return MsgKVSet, b, err
			case MsgKVDelete:
				b, err := EncodeKVDeleteResp(KVDeleteResp{})
				return MsgKVDelete, b, err
			case MsgKVExtend:
				b, err := EncodeKVExtendResp(KVExtendResp{})
				return MsgKVExtend, b, err
			case MsgKVListPush:
				b, err := EncodeKVListPushResp(KVListPushResp{Pushed: true})
				return MsgKVListPush, b, err
			case MsgKVListPeek:
				b, err := EncodeKVListPeekResp(KVListPeekResp{
					Items: []kvstore.Item{{ID: "big", Seq: 1, Value: eightMiBPayload}},
				})
				return MsgKVListPeek, b, err
			case MsgKVListRemove:
				b, err := EncodeKVListRemoveResp(KVListRemoveResp{})
				return MsgKVListRemove, b, err
			case MsgKVListClear:
				b, err := EncodeKVListClearResp(KVListClearResp{})
				return MsgKVListClear, b, err
			case MsgKVListStat:
				b, err := EncodeKVListStatResp(KVListStatResp{Stat: kvstore.ListStat{Count: 1}})
				return MsgKVListStat, b, err
			default:
				return 0, nil, fmt.Errorf("unexpected msgID %d", msgID)
			}
		},
	}

	client := newTestKVClient(t, tr, coord)
	ctx := context.Background()

	// 1a. Small KVGet stays on the control lane and never touches bulk.
	tr.reset()
	meta, val, err := client.KVGet(ctx, valKey)
	if err != nil {
		t.Fatalf("KVGet(small): %v", err)
	}
	if meta.ValueLen != uint32(len(smallPayload)) || !bytes.Equal(val, smallPayload) {
		t.Fatalf("KVGet(small) response mismatch: len=%d", len(val))
	}
	if calls := tr.snapshot(); len(calls) != 1 || calls[0].bulk {
		t.Fatalf("KVGet(small) must stay on control lane: %+v", calls)
	}

	// 1b. Large KVGet (> MaxSmallFrameBytes) tries control lane first and
	// automatically falls back to CallBulk on tcp.ErrFrameTooLarge.
	tr.reset()
	meta, val, err = client.KVGet(ctx, bigValKey)
	if err != nil {
		t.Fatalf("KVGet(8MiB): %v", err)
	}
	if meta.ValueLen != eightMiB || !bytes.Equal(val, eightMiBPayload) {
		t.Fatalf("KVGet(8MiB) response mismatch: len=%d", len(val))
	}
	if calls := tr.snapshot(); len(calls) != 2 || calls[0].bulk || !calls[1].bulk {
		t.Fatalf("KVGet(8MiB) must try control then fall back to CallBulk: %+v", calls)
	}

	// 2. KVListPeek ALWAYS uses CallBulk, even with a tiny request, and returns 8 MiB item cleanly.
	tr.reset()
	items, err := client.KVListPeek(ctx, listKey, 10, kvstore.NoMaxSeq)
	if err != nil {
		t.Fatalf("KVListPeek: %v", err)
	}
	if len(items) != 1 || !bytes.Equal(items[0].Value, eightMiBPayload) {
		t.Fatalf("KVListPeek 8MiB response mismatch")
	}
	if calls := tr.snapshot(); len(calls) != 1 || !calls[0].bulk || len(calls[0].payload) >= 200 {
		t.Fatalf("KVListPeek must use CallBulk even for tiny request: %+v", calls)
	}

	// 3. KVSet with 512 B uses small Call; KVSet with 512 KiB uses CallBulk.
	tr.reset()
	if _, err := client.KVSet(ctx, kvstore.SetReq{Key: valKey, Value: smallPayload}); err != nil {
		t.Fatalf("KVSet(512B): %v", err)
	}
	if calls := tr.snapshot(); len(calls) != 1 || calls[0].bulk {
		t.Fatalf("KVSet(512B) should use small Call, got bulk=%v", calls[0].bulk)
	}

	tr.reset()
	if _, err := client.KVSet(ctx, kvstore.SetReq{Key: valKey, Value: largePayload}); err != nil {
		t.Fatalf("KVSet(512KiB): %v", err)
	}
	if calls := tr.snapshot(); len(calls) != 1 || !calls[0].bulk {
		t.Fatalf("KVSet(512KiB) should use CallBulk, got bulk=%v", calls[0].bulk)
	}

	// 4. KVListPush with 512 B uses small Call; with 512 KiB uses CallBulk.
	tr.reset()
	if _, err := client.KVListPush(ctx, kvstore.PushReq{Key: listKey, Item: kvstore.Item{ID: "i1", Value: smallPayload}}); err != nil {
		t.Fatalf("KVListPush(512B): %v", err)
	}
	if calls := tr.snapshot(); len(calls) != 1 || calls[0].bulk {
		t.Fatalf("KVListPush(512B) should use small Call, got bulk=%v", calls[0].bulk)
	}

	tr.reset()
	if _, err := client.KVListPush(ctx, kvstore.PushReq{Key: listKey, Item: kvstore.Item{ID: "i2", Value: largePayload}}); err != nil {
		t.Fatalf("KVListPush(512KiB): %v", err)
	}
	if calls := tr.snapshot(); len(calls) != 1 || !calls[0].bulk {
		t.Fatalf("KVListPush(512KiB) should use CallBulk, got bulk=%v", calls[0].bulk)
	}

	// 5. Small ops use small Call.
	smallOps := []struct {
		name string
		fn   func() error
	}{
		{"KVDelete", func() error { return client.KVDelete(ctx, kvstore.DeleteReq{Key: valKey}) }},
		{"KVExtend", func() error { return client.KVExtend(ctx, valKey, 1700000000000) }},
		{"KVListRemove", func() error {
			return client.KVListRemove(ctx, kvstore.RemoveReq{Key: listKey, IDs: []string{"a", "b"}})
		}},
		{"KVListClear", func() error { return client.KVListClear(ctx, listKey) }},
		{"KVListStat", func() error { _, err := client.KVListStat(ctx, listKey); return err }},
	}
	for _, op := range smallOps {
		tr.reset()
		if err := op.fn(); err != nil {
			t.Fatalf("%s: %v", op.name, err)
		}
		if calls := tr.snapshot(); len(calls) != 1 || calls[0].bulk {
			t.Fatalf("%s should use small Call, got %+v", op.name, calls)
		}
	}

	// 6. KVListRemove with exact MaxRemoveIDs (4096) fits under MaxSmallFrameBytes
	// on the control lane, while > MaxRemoveIDs is rejected locally with 0 RPCs.
	maxIDs := make([]string, kvstore.MaxRemoveIDs)
	for i := range maxIDs {
		maxIDs[i] = fmt.Sprintf("item_id_%024d", i)
	}
	tr.reset()
	if err := client.KVListRemove(ctx, kvstore.RemoveReq{Key: listKey, IDs: maxIDs}); err != nil {
		t.Fatalf("KVListRemove(MaxRemoveIDs): %v", err)
	}
	if calls := tr.snapshot(); len(calls) != 1 || calls[0].bulk {
		t.Fatalf("KVListRemove(MaxRemoveIDs) should use small Call, got %+v", calls)
	}

	tr.reset()
	tooManyIDs := append(maxIDs, "one_too_many")
	if err := client.KVListRemove(ctx, kvstore.RemoveReq{Key: listKey, IDs: tooManyIDs}); !errors.Is(err, statestore.ErrInvalidArg) {
		t.Fatalf("KVListRemove(MaxRemoveIDs+1): got %v, want statestore.ErrInvalidArg", err)
	}
	if calls := tr.snapshot(); len(calls) != 0 {
		t.Fatalf("KVListRemove(MaxRemoveIDs+1) sent %d RPCs, want 0", len(calls))
	}
}

func TestKVClientAllOperationsWireParity(t *testing.T) {
	coord, _ := newTestKVCoord(t, 2)
	valKey := testKVKey(t, kvstore.KindValue, 5, "ns_all", "k_val")
	listKey := testKVKey(t, kvstore.KindList, 6, "ns_all", "k_list")

	wantSet := kvstore.SetReq{
		Key:         valKey,
		Value:       []byte("v-data"),
		Expected:    new(uint64(3)),
		TTL:         45 * time.Second,
		ExpiresAtMS: 1700000099000,
	}
	wantDel := kvstore.DeleteReq{
		Key:                 valKey,
		Expected:            new(uint64(4)),
		ExpectedExpiresAtMS: new(int64(1700000099000)),
	}
	wantPush := kvstore.PushReq{
		Key:         listKey,
		Item:        kvstore.Item{ID: "it-1", Value: []byte("v1")},
		Overwrite:   true,
		MaxItems:    25,
		MaxBytes:    4096,
		TTL:         time.Minute,
		ExpiresAtMS: 1700000123000,
	}
	wantRemove := kvstore.RemoveReq{
		Key:         listKey,
		IDs:         []string{"it-1", "it-2"},
		TTL:         15 * time.Second,
		ExpiresAtMS: 1700000150000,
	}
	wantStat := kvstore.ListStat{Count: 2, Bytes: 42, LastSeq: 9, ExpiresAtMS: 1700000150000}

	tr := &mockKVTransport{
		handler: func(_ context.Context, _ string, msgID uint8, payload []byte, _ bool) (uint8, []byte, error) {
			switch msgID {
			case MsgKVSet:
				req, err := DecodeKVSetReq(payload)
				if err != nil {
					return 0, nil, err
				}
				if req.Key != wantSet.Key || !bytes.Equal(req.Value, wantSet.Value) ||
					!reflect.DeepEqual(req.Expected, wantSet.Expected) ||
					req.TTL != wantSet.TTL || req.ExpiresAtMS != wantSet.ExpiresAtMS {
					t.Fatalf("KVSet req mismatch: %+v", req)
				}
				b, err := EncodeKVSetResp(KVSetResp{Meta: kvstore.Meta{Version: 4, ExpiresAtMS: req.ExpiresAtMS, ValueLen: uint32(len(req.Value))}})
				return MsgKVSet, b, err
			case MsgKVDelete:
				req, err := DecodeKVDeleteReq(payload)
				if err != nil {
					return 0, nil, err
				}
				if req.Key != wantDel.Key || !reflect.DeepEqual(req.Expected, wantDel.Expected) ||
					!reflect.DeepEqual(req.ExpectedExpiresAtMS, wantDel.ExpectedExpiresAtMS) {
					t.Fatalf("KVDelete req mismatch: %+v", req)
				}
				b, err := EncodeKVDeleteResp(KVDeleteResp{})
				return MsgKVDelete, b, err
			case MsgKVExtend:
				req, err := DecodeKVExtendReq(payload)
				if err != nil {
					return 0, nil, err
				}
				if req.Key != valKey || req.ExpiresAtMS != 1700000200000 {
					t.Fatalf("KVExtend req mismatch: %+v", req)
				}
				b, err := EncodeKVExtendResp(KVExtendResp{})
				return MsgKVExtend, b, err
			case MsgKVListPush:
				req, err := DecodeKVListPushReq(payload)
				if err != nil {
					return 0, nil, err
				}
				if req.Key != wantPush.Key || !reflect.DeepEqual(req.Item, wantPush.Item) ||
					req.Overwrite != wantPush.Overwrite || req.MaxItems != wantPush.MaxItems ||
					req.MaxBytes != wantPush.MaxBytes || req.TTL != wantPush.TTL ||
					req.ExpiresAtMS != wantPush.ExpiresAtMS {
					t.Fatalf("KVListPush req mismatch: %+v", req)
				}
				b, err := EncodeKVListPushResp(KVListPushResp{Pushed: true})
				return MsgKVListPush, b, err
			case MsgKVListPeek:
				req, err := DecodeKVListPeekReq(payload)
				if err != nil {
					return 0, nil, err
				}
				if req.Key != listKey || req.Limit != 10 || req.MaxSeq != 99 {
					t.Fatalf("KVListPeek req mismatch: %+v", req)
				}
				b, err := EncodeKVListPeekResp(KVListPeekResp{
					Items: []kvstore.Item{{ID: "it-1", Seq: 5, Value: []byte("v1")}},
				})
				return MsgKVListPeek, b, err
			case MsgKVListRemove:
				req, err := DecodeKVListRemoveReq(payload)
				if err != nil {
					return 0, nil, err
				}
				if req.Key != wantRemove.Key || !reflect.DeepEqual(req.IDs, wantRemove.IDs) ||
					req.TTL != wantRemove.TTL || req.ExpiresAtMS != wantRemove.ExpiresAtMS {
					t.Fatalf("KVListRemove req mismatch: %+v", req)
				}
				b, err := EncodeKVListRemoveResp(KVListRemoveResp{})
				return MsgKVListRemove, b, err
			case MsgKVListClear:
				req, err := DecodeKVListClearReq(payload)
				if err != nil {
					return 0, nil, err
				}
				if req.Key != listKey {
					t.Fatalf("KVListClear req mismatch: %+v", req)
				}
				b, err := EncodeKVListClearResp(KVListClearResp{})
				return MsgKVListClear, b, err
			case MsgKVListStat:
				req, err := DecodeKVListStatReq(payload)
				if err != nil {
					return 0, nil, err
				}
				if req.Key != listKey {
					t.Fatalf("KVListStat req mismatch: %+v", req)
				}
				b, err := EncodeKVListStatResp(KVListStatResp{Stat: wantStat})
				return MsgKVListStat, b, err
			default:
				return 0, nil, fmt.Errorf("unexpected msgID %d", msgID)
			}
		},
	}

	client := newTestKVClient(t, tr, coord)
	ctx := context.Background()

	meta, err := client.KVSet(ctx, wantSet)
	if err != nil || meta.Version != 4 {
		t.Fatalf("KVSet: meta=%+v err=%v", meta, err)
	}
	if err := client.KVDelete(ctx, wantDel); err != nil {
		t.Fatalf("KVDelete: %v", err)
	}
	if err := client.KVExtend(ctx, valKey, 1700000200000); err != nil {
		t.Fatalf("KVExtend: %v", err)
	}
	pushed, err := client.KVListPush(ctx, wantPush)
	if err != nil || !pushed {
		t.Fatalf("KVListPush: pushed=%v err=%v", pushed, err)
	}
	items, err := client.KVListPeek(ctx, listKey, 10, 99)
	if err != nil || len(items) != 1 || items[0].ID != "it-1" || items[0].Seq != 5 {
		t.Fatalf("KVListPeek: items=%+v err=%v", items, err)
	}
	if err := client.KVListRemove(ctx, wantRemove); err != nil {
		t.Fatalf("KVListRemove: %v", err)
	}
	if err := client.KVListClear(ctx, listKey); err != nil {
		t.Fatalf("KVListClear: %v", err)
	}
	stat, err := client.KVListStat(ctx, listKey)
	if err != nil || stat != wantStat {
		t.Fatalf("KVListStat: stat=%+v err=%v", stat, err)
	}
}

func TestKVClientWireSentinelErrorsPreserveErrorsIs(t *testing.T) {
	coord, _ := newTestKVCoord(t, 2)
	valKey := testKVKey(t, kvstore.KindValue, 1, "ns", "err_val")
	listKey := testKVKey(t, kvstore.KindList, 2, "ns", "err_list")

	cases := []struct {
		name      string
		sentinel  error
		wantCalls int
		call      func(c *Client) error
		encode    func(we WireError) (uint8, []byte, error)
	}{
		{
			name:      "ErrNotFound",
			sentinel:  kvstore.ErrNotFound,
			wantCalls: 1,
			call:      func(c *Client) error { _, _, err := c.KVGet(context.Background(), valKey); return err },
			encode: func(we WireError) (uint8, []byte, error) {
				b, err := EncodeKVGetResp(KVGetResp{Err: we})
				return MsgKVGet, b, err
			},
		},
		{
			name:      "ErrConflict",
			sentinel:  kvstore.ErrConflict,
			wantCalls: 1,
			call: func(c *Client) error {
				_, err := c.KVSet(context.Background(), kvstore.SetReq{Key: valKey})
				return err
			},
			encode: func(we WireError) (uint8, []byte, error) {
				b, err := EncodeKVSetResp(KVSetResp{Err: we})
				return MsgKVSet, b, err
			},
		},
		{
			name:      "ErrFull",
			sentinel:  kvstore.ErrFull,
			wantCalls: 1,
			call: func(c *Client) error {
				_, err := c.KVListPush(context.Background(), kvstore.PushReq{Key: listKey, Item: kvstore.Item{ID: "i1"}})
				return err
			},
			encode: func(we WireError) (uint8, []byte, error) {
				b, err := EncodeKVListPushResp(KVListPushResp{Err: we})
				return MsgKVListPush, b, err
			},
		},
		{
			name:      "ErrTooLarge",
			sentinel:  kvstore.ErrTooLarge,
			wantCalls: 1,
			call: func(c *Client) error {
				_, err := c.KVSet(context.Background(), kvstore.SetReq{Key: valKey})
				return err
			},
			encode: func(we WireError) (uint8, []byte, error) {
				b, err := EncodeKVSetResp(KVSetResp{Err: we})
				return MsgKVSet, b, err
			},
		},
		{
			name:      "ErrOverlayFull",
			sentinel:  kvstore.ErrOverlayFull,
			wantCalls: 5, // 1 initial attempt + MaxRetries(4) retries
			call:      func(c *Client) error { return c.KVDelete(context.Background(), kvstore.DeleteReq{Key: valKey}) },
			encode: func(we WireError) (uint8, []byte, error) {
				b, err := EncodeKVDeleteResp(KVDeleteResp{Err: we})
				return MsgKVDelete, b, err
			},
		},
		{
			name:      "ErrInvalidKey",
			sentinel:  kvstore.ErrInvalidKey,
			wantCalls: 1,
			call:      func(c *Client) error { _, err := c.KVListStat(context.Background(), listKey); return err },
			encode: func(we WireError) (uint8, []byte, error) {
				b, err := EncodeKVListStatResp(KVListStatResp{Err: we})
				return MsgKVListStat, b, err
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			tr := &mockKVTransport{
				handler: func(_ context.Context, _ string, _ uint8, _ []byte, _ bool) (uint8, []byte, error) {
					calls++
					return tc.encode(EncodeWireError(fmt.Errorf("server detail: %w", tc.sentinel)))
				},
			}
			client := newTestKVClient(t, tr, coord)
			err := tc.call(client)
			if !errors.Is(err, tc.sentinel) {
				t.Fatalf("got err=%v, want errors.Is(..., %v)", err, tc.sentinel)
			}
			if calls != tc.wantCalls {
				t.Fatalf("domain error %s: got %d calls, want %d", tc.name, calls, tc.wantCalls)
			}
		})
	}
}

func TestKVClientWriteVsReadRetryPolicy(t *testing.T) {
	coord, _ := newTestKVCoord(t, 2)
	valKey := testKVKey(t, kvstore.KindValue, 11, "ns", "retry_val")
	listKey := testKVKey(t, kvstore.KindList, 12, "ns", "retry_list")

	// Writes MUST NOT retry on ambiguous post-send transport errors (e.g. io.EOF)
	// or engine.ErrMutationOutcomeUnknown.
	writes := []struct {
		name  string
		msgID uint8
		call  func(c *Client) error
		resp  func(we WireError) ([]byte, error)
	}{
		{
			name:  "KVSet",
			msgID: MsgKVSet,
			call: func(c *Client) error {
				_, err := c.KVSet(context.Background(), kvstore.SetReq{Key: valKey})
				return err
			},
			resp: func(we WireError) ([]byte, error) { return EncodeKVSetResp(KVSetResp{Err: we}) },
		},
		{
			name:  "KVDelete",
			msgID: MsgKVDelete,
			call:  func(c *Client) error { return c.KVDelete(context.Background(), kvstore.DeleteReq{Key: valKey}) },
			resp:  func(we WireError) ([]byte, error) { return EncodeKVDeleteResp(KVDeleteResp{Err: we}) },
		},
		{
			name:  "KVExtend",
			msgID: MsgKVExtend,
			call:  func(c *Client) error { return c.KVExtend(context.Background(), valKey, 1700000000000) },
			resp:  func(we WireError) ([]byte, error) { return EncodeKVExtendResp(KVExtendResp{Err: we}) },
		},
		{
			name:  "KVListPush",
			msgID: MsgKVListPush,
			call: func(c *Client) error {
				_, err := c.KVListPush(context.Background(), kvstore.PushReq{Key: listKey, Item: kvstore.Item{ID: "i1"}})
				return err
			},
			resp: func(we WireError) ([]byte, error) { return EncodeKVListPushResp(KVListPushResp{Err: we}) },
		},
		{
			name:  "KVListRemove",
			msgID: MsgKVListRemove,
			call: func(c *Client) error {
				return c.KVListRemove(context.Background(), kvstore.RemoveReq{Key: listKey, IDs: []string{"i1"}})
			},
			resp: func(we WireError) ([]byte, error) { return EncodeKVListRemoveResp(KVListRemoveResp{Err: we}) },
		},
		{
			name:  "KVListClear",
			msgID: MsgKVListClear,
			call:  func(c *Client) error { return c.KVListClear(context.Background(), listKey) },
			resp:  func(we WireError) ([]byte, error) { return EncodeKVListClearResp(KVListClearResp{Err: we}) },
		},
	}

	for _, w := range writes {
		t.Run(w.name+"/no_retry_on_post_send_eof", func(t *testing.T) {
			var calls int
			tr := &mockKVTransport{
				handler: func(_ context.Context, _ string, _ uint8, _ []byte, _ bool) (uint8, []byte, error) {
					calls++
					return 0, nil, io.EOF
				},
			}
			client := newTestKVClient(t, tr, coord)
			if err := w.call(client); !errors.Is(err, io.EOF) {
				t.Fatalf("got %v, want io.EOF", err)
			}
			if calls != 1 {
				t.Fatalf("%s must not retry on post-send EOF: got %d calls", w.name, calls)
			}
		})

		t.Run(w.name+"/no_retry_on_outcome_unknown", func(t *testing.T) {
			var calls int
			tr := &mockKVTransport{
				handler: func(_ context.Context, _ string, _ uint8, _ []byte, _ bool) (uint8, []byte, error) {
					calls++
					b, err := w.resp(EncodeWireError(engine.ErrMutationOutcomeUnknown))
					return w.msgID, b, err
				},
			}
			client := newTestKVClient(t, tr, coord)
			if err := w.call(client); !errors.Is(err, engine.ErrMutationOutcomeUnknown) {
				t.Fatalf("got %v, want ErrMutationOutcomeUnknown", err)
			}
			if calls != 1 {
				t.Fatalf("%s must not retry on ErrMutationOutcomeUnknown: got %d calls", w.name, calls)
			}
		})

		t.Run(w.name+"/retries_on_pre_exec_fenced", func(t *testing.T) {
			var calls int
			tr := &mockKVTransport{
				handler: func(_ context.Context, _ string, _ uint8, _ []byte, _ bool) (uint8, []byte, error) {
					calls++
					if calls == 1 {
						b, err := w.resp(EncodeWireError(engine.ErrFenced))
						return w.msgID, b, err
					}
					b, err := w.resp(WireError{})
					return w.msgID, b, err
				},
			}
			client := newTestKVClient(t, tr, coord)
			if err := w.call(client); err != nil {
				t.Fatalf("%s retry after ErrFenced failed: %v", w.name, err)
			}
			if calls != 2 {
				t.Fatalf("%s expected 2 calls (1 fenced + 1 ok), got %d", w.name, calls)
			}
		})
	}

	// Reads DO retry on transient ErrPeerUnavailable.
	reads := []struct {
		name string
		call func(c *Client) error
		ok   func() (uint8, []byte, error)
	}{
		{
			name: "KVGet",
			call: func(c *Client) error { _, _, err := c.KVGet(context.Background(), valKey); return err },
			ok:   func() (uint8, []byte, error) { b, err := EncodeKVGetResp(KVGetResp{}); return MsgKVGet, b, err },
		},
		{
			name: "KVListPeek",
			call: func(c *Client) error {
				_, err := c.KVListPeek(context.Background(), listKey, 10, kvstore.NoMaxSeq)
				return err
			},
			ok: func() (uint8, []byte, error) {
				b, err := EncodeKVListPeekResp(KVListPeekResp{})
				return MsgKVListPeek, b, err
			},
		},
		{
			name: "KVListStat",
			call: func(c *Client) error { _, err := c.KVListStat(context.Background(), listKey); return err },
			ok: func() (uint8, []byte, error) {
				b, err := EncodeKVListStatResp(KVListStatResp{})
				return MsgKVListStat, b, err
			},
		},
	}

	for _, rd := range reads {
		t.Run(rd.name+"/retries_on_peer_unavailable", func(t *testing.T) {
			var calls int
			tr := &mockKVTransport{
				handler: func(_ context.Context, _ string, _ uint8, _ []byte, _ bool) (uint8, []byte, error) {
					calls++
					if calls == 1 {
						return 0, nil, ErrPeerUnavailable
					}
					return rd.ok()
				},
			}
			client := newTestKVClient(t, tr, coord)
			if err := rd.call(client); err != nil {
				t.Fatalf("%s retry after ErrPeerUnavailable failed: %v", rd.name, err)
			}
			if calls != 2 {
				t.Fatalf("%s expected 2 calls, got %d", rd.name, calls)
			}
		})
	}
}

func TestKVClientRejectsOutOfBoundsKeyWithoutPanic(t *testing.T) {
	coord, _ := newTestKVCoord(t, 2)
	tr := &mockKVTransport{}
	client := newTestKVClient(t, tr, coord)

	badKey := kvstore.Key{Kind: kvstore.KindValue, NSLen: kvstore.MaxPartLen + 1, NameLen: 1}
	if _, _, err := client.KVGet(context.Background(), badKey); !errors.Is(err, kvstore.ErrInvalidKey) {
		t.Fatalf("KVGet(badKey): got %v, want ErrInvalidKey", err)
	}
	if _, err := client.KVSet(context.Background(), kvstore.SetReq{Key: badKey}); !errors.Is(err, kvstore.ErrInvalidKey) {
		t.Fatalf("KVSet(badKey): got %v, want ErrInvalidKey", err)
	}
	if calls := tr.snapshot(); len(calls) != 0 {
		t.Fatalf("expected 0 RPC calls for invalid key bounds, got %d", len(calls))
	}
}

func TestKVClientLocalValueSizeCheck(t *testing.T) {
	coord, _ := newTestKVCoord(t, 2)
	valKey := testKVKey(t, kvstore.KindValue, 13, "ns", "oversize_val")
	listKey := testKVKey(t, kvstore.KindList, 14, "ns", "oversize_list")

	tr := &mockKVTransport{
		handler: func(_ context.Context, _ string, msgID uint8, _ []byte, _ bool) (uint8, []byte, error) {
			switch msgID {
			case MsgKVSet:
				b, err := EncodeKVSetResp(KVSetResp{Meta: kvstore.Meta{Version: 1, ValueLen: kvstore.MaxValueBytes}})
				return MsgKVSet, b, err
			case MsgKVListPush:
				b, err := EncodeKVListPushResp(KVListPushResp{Pushed: true})
				return MsgKVListPush, b, err
			default:
				return 0, nil, fmt.Errorf("unexpected msgID %d", msgID)
			}
		},
	}
	client := newTestKVClient(t, tr, coord)
	ctx := context.Background()

	// 41 MiB (above MaxBulkFrameBytes) and MaxValueBytes+1 must both fail
	// locally with kvstore.ErrTooLarge and zero RPCs sent.
	oversized41MiB := make([]byte, 41<<20)
	for _, sz := range []int{kvstore.MaxValueBytes + 1, 41 << 20} {
		val := oversized41MiB[:sz]
		tr.reset()
		if meta, err := client.KVSet(ctx, kvstore.SetReq{Key: valKey, Value: val}); !errors.Is(err, kvstore.ErrTooLarge) || meta != (kvstore.Meta{}) {
			t.Fatalf("KVSet(%d bytes): got meta=%+v err=%v, want zero meta and ErrTooLarge", sz, meta, err)
		}
		if calls := tr.snapshot(); len(calls) != 0 {
			t.Fatalf("KVSet(%d bytes) sent %d RPCs, want 0", sz, len(calls))
		}

		tr.reset()
		if pushed, err := client.KVListPush(ctx, kvstore.PushReq{
			Key:  listKey,
			Item: kvstore.Item{ID: "big", Value: val},
		}); !errors.Is(err, kvstore.ErrTooLarge) || pushed {
			t.Fatalf("KVListPush(%d bytes): got pushed=%v err=%v, want false and ErrTooLarge", sz, pushed, err)
		}
		if calls := tr.snapshot(); len(calls) != 0 {
			t.Fatalf("KVListPush(%d bytes) sent %d RPCs, want 0", sz, len(calls))
		}
	}

	// Exact MaxValueBytes boundary must still be forwarded to the transport.
	exactMax := oversized41MiB[:kvstore.MaxValueBytes]
	tr.reset()
	if meta, err := client.KVSet(ctx, kvstore.SetReq{Key: valKey, Value: exactMax}); err != nil || meta.ValueLen != kvstore.MaxValueBytes {
		t.Fatalf("KVSet(MaxValueBytes): got meta=%+v err=%v", meta, err)
	}
	if calls := tr.snapshot(); len(calls) != 1 || !calls[0].bulk {
		t.Fatalf("KVSet(MaxValueBytes) expected 1 bulk RPC, got %+v", calls)
	}

	tr.reset()
	if pushed, err := client.KVListPush(ctx, kvstore.PushReq{
		Key:  listKey,
		Item: kvstore.Item{ID: "exact", Value: exactMax},
	}); err != nil || !pushed {
		t.Fatalf("KVListPush(MaxValueBytes): got pushed=%v err=%v", pushed, err)
	}
	if calls := tr.snapshot(); len(calls) != 1 || !calls[0].bulk {
		t.Fatalf("KVListPush(MaxValueBytes) expected 1 bulk RPC, got %+v", calls)
	}
}

func TestKVClientRetriesOnErrOverlayFull(t *testing.T) {
	coord, _ := newTestKVCoord(t, 2)
	valKey := testKVKey(t, kvstore.KindValue, 15, "ns", "ovf_val")
	listKey := testKVKey(t, kvstore.KindList, 16, "ns", "ovf_list")

	t.Run("KVSet_transient_overlay_full_succeeds", func(t *testing.T) {
		var attempts int
		tr := &mockKVTransport{
			handler: func(_ context.Context, _ string, msgID uint8, _ []byte, _ bool) (uint8, []byte, error) {
				attempts++
				if attempts <= 2 {
					b, err := EncodeKVSetResp(KVSetResp{Err: EncodeWireError(kvstore.ErrOverlayFull)})
					return msgID, b, err
				}
				b, err := EncodeKVSetResp(KVSetResp{Meta: kvstore.Meta{Version: 42, ValueLen: 5}})
				return msgID, b, err
			},
		}
		client := newTestKVClient(t, tr, coord)
		meta, err := client.KVSet(context.Background(), kvstore.SetReq{Key: valKey, Value: []byte("hello")})
		if err != nil {
			t.Fatalf("KVSet retry after transient ErrOverlayFull failed: %v", err)
		}
		if attempts != 3 {
			t.Fatalf("expected 3 attempts, got %d", attempts)
		}
		if meta.Version != 42 || meta.ValueLen != 5 {
			t.Fatalf("unexpected meta after retry: %+v", meta)
		}
	})

	t.Run("KVListPush_transient_overlay_full_succeeds", func(t *testing.T) {
		var attempts int
		tr := &mockKVTransport{
			handler: func(_ context.Context, _ string, msgID uint8, _ []byte, _ bool) (uint8, []byte, error) {
				attempts++
				if attempts == 1 {
					b, err := EncodeKVListPushResp(KVListPushResp{Err: EncodeWireError(kvstore.ErrOverlayFull)})
					return msgID, b, err
				}
				b, err := EncodeKVListPushResp(KVListPushResp{Pushed: true})
				return msgID, b, err
			},
		}
		client := newTestKVClient(t, tr, coord)
		pushed, err := client.KVListPush(context.Background(), kvstore.PushReq{
			Key:  listKey,
			Item: kvstore.Item{ID: "i1", Value: []byte("payload")},
		})
		if err != nil || !pushed {
			t.Fatalf("KVListPush retry after transient ErrOverlayFull: pushed=%v err=%v", pushed, err)
		}
		if attempts != 2 {
			t.Fatalf("expected 2 attempts, got %d", attempts)
		}
	})

	t.Run("context_cancel_stops_overlay_full_retry", func(t *testing.T) {
		var attempts int
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tr := &mockKVTransport{
			handler: func(_ context.Context, _ string, msgID uint8, _ []byte, _ bool) (uint8, []byte, error) {
				attempts++
				cancel()
				b, err := EncodeKVSetResp(KVSetResp{Err: EncodeWireError(kvstore.ErrOverlayFull)})
				return msgID, b, err
			},
		}
		client, err := NewClient(ClientConfig{
			Transport:    tr,
			Coordinator:  coord,
			MaxRetries:   5,
			RetryBackoff: time.Second,
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		_, err = client.KVSet(ctx, kvstore.SetReq{Key: valKey, Value: []byte("x")})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
		if attempts != 1 {
			t.Fatalf("expected 1 attempt before cancel, got %d", attempts)
		}
	})
}

func TestKVClientListPeekPagePagination(t *testing.T) {
	coord, _ := newTestKVCoord(t, 2)
	listKey := testKVKey(t, kvstore.KindList, 21, "ns", "page_list")

	allItems := []kvstore.Item{
		{ID: "i1", Seq: 10, Value: []byte("v1")},
		{ID: "i2", Seq: 20, Value: []byte("v2")},
		{ID: "i3", Seq: 30, Value: []byte("v3")},
	}
	var seenMinSeqs []uint64
	tr := &mockKVTransport{
		handler: func(_ context.Context, _ string, msgID uint8, payload []byte, bulk bool) (uint8, []byte, error) {
			if msgID != MsgKVListPeek || !bulk {
				t.Fatalf("unexpected call msgID=%d bulk=%v", msgID, bulk)
			}
			req, err := DecodeKVListPeekReq(payload)
			if err != nil {
				return 0, nil, err
			}
			seenMinSeqs = append(seenMinSeqs, req.MinSeq)
			var page []kvstore.Item
			for _, it := range allItems {
				if it.Seq >= req.MinSeq && it.Seq <= req.MaxSeq {
					page = append(page, it)
				}
			}
			truncated := false
			if len(page) > 2 {
				page = page[:2]
				truncated = true
			}
			b, err := EncodeKVListPeekResp(KVListPeekResp{Items: page, Truncated: truncated})
			return MsgKVListPeek, b, err
		},
	}

	client := newTestKVClient(t, tr, coord)
	ctx := context.Background()

	p1, trunc1, err := client.KVListPeekPage(ctx, listKey, 0, 0, kvstore.NoMaxSeq)
	if err != nil || !trunc1 || len(p1) != 2 || p1[0].Seq != 10 || p1[1].Seq != 20 {
		t.Fatalf("page 1: items=%+v trunc=%v err=%v", p1, trunc1, err)
	}
	p2, trunc2, err := client.KVListPeekPage(ctx, listKey, 0, p1[1].Seq+1, kvstore.NoMaxSeq)
	if err != nil || trunc2 || len(p2) != 1 || p2[0].Seq != 30 {
		t.Fatalf("page 2: items=%+v trunc=%v err=%v", p2, trunc2, err)
	}
	if !reflect.DeepEqual(seenMinSeqs, []uint64{0, 21}) {
		t.Fatalf("seen MinSeqs = %v, want [0 21]", seenMinSeqs)
	}
}

func TestKVClientGetControlLaneAndBulkFallbackOverTCP(t *testing.T) {
	smallKey := testKVKey(t, kvstore.KindValue, 31, "tcp_ns", "small_val")
	largeKey := testKVKey(t, kvstore.KindValue, 32, "tcp_ns", "large_val")
	smallVal := bytes.Repeat([]byte{0x2A}, 1024)
	largeVal := bytes.Repeat([]byte{0x7B}, 512<<10) // 512 KiB > MaxSmallFrameBytes

	srv := tcp.New(tcp.Config{})
	defer func() { _ = srv.Close() }()
	addr, err := srv.Listen("127.0.0.1:0", func(_ context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID != MsgKVGet {
			return 0, nil, fmt.Errorf("unexpected msgID %d", msgID)
		}
		req, err := DecodeKVGetReq(payload)
		if err != nil {
			return 0, nil, err
		}
		val := smallVal
		if req.Key == largeKey {
			val = largeVal
		}
		b, err := EncodeKVGetResp(KVGetResp{
			Meta:  kvstore.Meta{Version: 7, ValueLen: uint32(len(val))},
			Value: val,
		})
		return MsgKVGet, b, err
	})
	if err != nil {
		t.Fatalf("tcp Listen: %v", err)
	}

	cliTr := tcp.New(tcp.Config{})
	defer func() { _ = cliTr.Close() }()

	coord := NewMemCoordinator(sys.NewRealClock())
	if _, err := coord.Propose(context.Background(), Command{
		Type:         CmdInit,
		RF:           1,
		NumRunShards: 1,
		NumKVShards:  2,
		Nodes: []NodeRow{
			{ID: "n1", Addr: addr, AZ: "az-a", BootID: "b1", Voter: true},
		},
	}); err != nil {
		t.Fatalf("CmdInit: %v", err)
	}
	client := newTestKVClient(t, cliTr, coord)

	// Small KVGet stays on control lane (BulkRequests remains 0).
	meta, got, err := client.KVGet(context.Background(), smallKey)
	if err != nil {
		t.Fatalf("KVGet(small over TCP): %v", err)
	}
	if meta.Version != 7 || !bytes.Equal(got, smallVal) {
		t.Fatalf("KVGet(small over TCP) mismatch: meta=%+v len=%d", meta, len(got))
	}
	st1 := cliTr.Stats()
	if st1.ControlRequests != 1 || st1.BulkRequests != 0 {
		t.Fatalf("after small KVGet: control=%d bulk=%d, want 1 and 0", st1.ControlRequests, st1.BulkRequests)
	}

	// Large KVGet (> MaxSmallFrameBytes) tries control, receives ErrFrameTooLarge,
	// falls back to bulk, and returns the complete payload cleanly.
	meta, got, err = client.KVGet(context.Background(), largeKey)
	if err != nil {
		t.Fatalf("KVGet(large over TCP): %v", err)
	}
	if meta.Version != 7 || !bytes.Equal(got, largeVal) {
		t.Fatalf("KVGet(large over TCP) mismatch: meta=%+v len=%d", meta, len(got))
	}
	st2 := cliTr.Stats()
	if st2.ControlRequests != 2 || st2.BulkRequests != 1 {
		t.Fatalf("after large KVGet: control=%d bulk=%d, want 2 and 1", st2.ControlRequests, st2.BulkRequests)
	}
}

func TestWireErrorKVBulkReadLimitCompatibility(t *testing.T) {
	// Verify WireErrKVBulkReadLimit is appended after existing codes without
	// renumbering prior wire error codes.
	if WireErrKVBulkReadLimit != WireErrIndexBudgetSoftLimit+1 {
		t.Fatalf("WireErrKVBulkReadLimit = %d, want %d (appended after WireErrIndexBudgetSoftLimit)",
			WireErrKVBulkReadLimit, WireErrIndexBudgetSoftLimit+1)
	}

	wrapped := fmt.Errorf("cluster: kv shard 7 concurrent bulk read limit (32) exceeded: %w: %w",
		ErrKVBulkReadLimit, statestore.ErrLimitExceeded)
	we := EncodeWireError(wrapped)
	if we.Code != WireErrKVBulkReadLimit {
		t.Fatalf("EncodeWireError(ErrKVBulkReadLimit) code = %d, want %d", we.Code, WireErrKVBulkReadLimit)
	}
	decoded := DecodeWireError(we)
	if !errors.Is(decoded, ErrKVBulkReadLimit) {
		t.Fatalf("decoded err %v does not match ErrKVBulkReadLimit", decoded)
	}
	if !errors.Is(decoded, statestore.ErrLimitExceeded) {
		t.Fatalf("decoded err %v does not match statestore.ErrLimitExceeded", decoded)
	}
	if decoded.Error() != wrapped.Error() {
		t.Fatalf("decoded err message = %q, want %q", decoded.Error(), wrapped.Error())
	}

	// Empty-message fallback still preserves both sentinels.
	decodedEmpty := DecodeWireError(WireError{Code: WireErrKVBulkReadLimit})
	if !errors.Is(decodedEmpty, ErrKVBulkReadLimit) || !errors.Is(decodedEmpty, statestore.ErrLimitExceeded) {
		t.Fatalf("empty-msg decoded err %v must match both sentinels", decodedEmpty)
	}

	// Unrelated statestore.ErrLimitExceeded must remain WireErrLimitExceeded
	// and must NOT match ErrKVBulkReadLimit.
	plainLimit := EncodeWireError(fmt.Errorf("quota exceeded: %w", statestore.ErrLimitExceeded))
	if plainLimit.Code != WireErrLimitExceeded {
		t.Fatalf("EncodeWireError(statestore.ErrLimitExceeded) code = %d, want %d", plainLimit.Code, WireErrLimitExceeded)
	}
	decodedPlain := DecodeWireError(plainLimit)
	if !errors.Is(decodedPlain, statestore.ErrLimitExceeded) {
		t.Fatalf("decoded plain limit err %v does not match statestore.ErrLimitExceeded", decodedPlain)
	}
	if errors.Is(decodedPlain, ErrKVBulkReadLimit) {
		t.Fatalf("decoded plain limit err %v must NOT match ErrKVBulkReadLimit", decodedPlain)
	}
}

func TestKVClientRetriesOnErrKVBulkReadLimit(t *testing.T) {
	coord, _ := newTestKVCoord(t, 2)
	valKey := testKVKey(t, kvstore.KindValue, 41, "ns", "bulk_lim_val")
	listKey := testKVKey(t, kvstore.KindList, 42, "ns", "bulk_lim_list")
	bulkLimitErr := fmt.Errorf("cluster: kv shard 1 concurrent bulk read limit (32) exceeded: %w: %w",
		ErrKVBulkReadLimit, statestore.ErrLimitExceeded)

	t.Run("KVGet_transient_bulk_read_limit_succeeds", func(t *testing.T) {
		beforeRetries, _ := clusterMetricValue(t, "inngest_statestore_client_retries_total", map[string]string{
			"op":     "kv_get",
			"reason": "kv_bulk_read_limit",
		})
		var attempts int
		tr := &mockKVTransport{
			handler: func(_ context.Context, _ string, msgID uint8, _ []byte, _ bool) (uint8, []byte, error) {
				attempts++
				if attempts <= 2 {
					b, err := EncodeKVGetResp(KVGetResp{Err: EncodeWireError(bulkLimitErr)})
					return msgID, b, err
				}
				b, err := EncodeKVGetResp(KVGetResp{
					Meta:  kvstore.Meta{Version: 9, ValueLen: 5},
					Value: []byte("hello"),
				})
				return msgID, b, err
			},
		}
		client := newTestKVClient(t, tr, coord)
		meta, val, err := client.KVGet(context.Background(), valKey)
		if err != nil {
			t.Fatalf("KVGet retry after transient ErrKVBulkReadLimit failed: %v", err)
		}
		if attempts != 3 {
			t.Fatalf("expected 3 attempts, got %d", attempts)
		}
		if meta.Version != 9 || string(val) != "hello" {
			t.Fatalf("unexpected result after retry: meta=%+v val=%q", meta, val)
		}
		if got, _ := clusterMetricValue(t, "inngest_statestore_client_retries_total", map[string]string{
			"op":     "kv_get",
			"reason": "kv_bulk_read_limit",
		}); got < beforeRetries+2 {
			t.Fatalf("expected kv_get kv_bulk_read_limit retries >= %d, got %d", beforeRetries+2, got)
		}
	})

	t.Run("KVListPeek_transient_bulk_read_limit_succeeds", func(t *testing.T) {
		beforeRetries, _ := clusterMetricValue(t, "inngest_statestore_client_retries_total", map[string]string{
			"op":     "kv_list_peek",
			"reason": "kv_bulk_read_limit",
		})
		var attempts int
		tr := &mockKVTransport{
			handler: func(_ context.Context, _ string, msgID uint8, _ []byte, _ bool) (uint8, []byte, error) {
				attempts++
				if attempts == 1 {
					b, err := EncodeKVListPeekResp(KVListPeekResp{Err: EncodeWireError(bulkLimitErr)})
					return msgID, b, err
				}
				b, err := EncodeKVListPeekResp(KVListPeekResp{
					Items: []kvstore.Item{{ID: "item-1", Seq: 1, Value: []byte("ok")}},
				})
				return msgID, b, err
			},
		}
		client := newTestKVClient(t, tr, coord)
		items, err := client.KVListPeek(context.Background(), listKey, 10, kvstore.NoMaxSeq)
		if err != nil {
			t.Fatalf("KVListPeek retry after transient ErrKVBulkReadLimit failed: %v", err)
		}
		if attempts != 2 {
			t.Fatalf("expected 2 attempts, got %d", attempts)
		}
		if len(items) != 1 || items[0].ID != "item-1" {
			t.Fatalf("unexpected items after retry: %+v", items)
		}
		if got, _ := clusterMetricValue(t, "inngest_statestore_client_retries_total", map[string]string{
			"op":     "kv_list_peek",
			"reason": "kv_bulk_read_limit",
		}); got < beforeRetries+1 {
			t.Fatalf("expected kv_list_peek kv_bulk_read_limit retries >= %d, got %d", beforeRetries+1, got)
		}
	})

	t.Run("KVGet_exhausts_retries_returns_both_sentinels", func(t *testing.T) {
		var attempts int
		tr := &mockKVTransport{
			handler: func(_ context.Context, _ string, msgID uint8, _ []byte, _ bool) (uint8, []byte, error) {
				attempts++
				b, err := EncodeKVGetResp(KVGetResp{Err: EncodeWireError(bulkLimitErr)})
				return msgID, b, err
			},
		}
		client := newTestKVClient(t, tr, coord) // MaxRetries = 4 -> 5 attempts
		_, _, err := client.KVGet(context.Background(), valKey)
		if !errors.Is(err, ErrKVBulkReadLimit) || !errors.Is(err, statestore.ErrLimitExceeded) {
			t.Fatalf("exhausted KVGet err = %v, want match for both ErrKVBulkReadLimit and statestore.ErrLimitExceeded", err)
		}
		if attempts != 5 {
			t.Fatalf("expected 5 attempts (1 + MaxRetries=4), got %d", attempts)
		}
	})

	t.Run("unrelated_ErrLimitExceeded_not_retried", func(t *testing.T) {
		var attempts int
		tr := &mockKVTransport{
			handler: func(_ context.Context, _ string, msgID uint8, _ []byte, _ bool) (uint8, []byte, error) {
				attempts++
				b, err := EncodeKVGetResp(KVGetResp{Err: EncodeWireError(statestore.ErrLimitExceeded)})
				return msgID, b, err
			},
		}
		client := newTestKVClient(t, tr, coord)
		_, _, err := client.KVGet(context.Background(), valKey)
		if !errors.Is(err, statestore.ErrLimitExceeded) {
			t.Fatalf("got err = %v, want statestore.ErrLimitExceeded", err)
		}
		if errors.Is(err, ErrKVBulkReadLimit) {
			t.Fatalf("unrelated ErrLimitExceeded must not match ErrKVBulkReadLimit: %v", err)
		}
		if attempts != 1 {
			t.Fatalf("unrelated ErrLimitExceeded must not be retried: got %d attempts, want 1", attempts)
		}
	})

	t.Run("context_cancel_stops_bulk_read_limit_retry", func(t *testing.T) {
		var attempts int
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tr := &mockKVTransport{
			handler: func(_ context.Context, _ string, msgID uint8, _ []byte, _ bool) (uint8, []byte, error) {
				attempts++
				cancel()
				b, err := EncodeKVGetResp(KVGetResp{Err: EncodeWireError(bulkLimitErr)})
				return msgID, b, err
			},
		}
		client, err := NewClient(ClientConfig{
			Transport:    tr,
			Coordinator:  coord,
			MaxRetries:   5,
			RetryBackoff: time.Second,
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		_, _, err = client.KVGet(ctx, valKey)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
		if attempts != 1 {
			t.Fatalf("expected 1 attempt before cancel, got %d", attempts)
		}
	})
}
