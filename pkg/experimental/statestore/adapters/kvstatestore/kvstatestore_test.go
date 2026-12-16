package kvstatestore_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/domain"
	"github.com/inngest/inngest/pkg/execution/loops"
	"github.com/inngest/inngest/pkg/execution/state/kv"
	"github.com/inngest/inngest/pkg/execution/state/kv/kvtest"
	"github.com/inngest/inngest/pkg/experimental/statestore/adapters/kvstatestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

type testCluster struct {
	coord      *cluster.MemCoordinator
	nodes      map[string]*cluster.Node
	nodeOrder  []string
	transports map[string]*tcp.Transport
	clientTr   *tcp.Transport
	client     *cluster.Client
	store      *kvstatestore.Store
	cancel     context.CancelFunc
}

func newTestCluster(t *testing.T, useMemEngine bool) *testCluster {
	t.Helper()

	clk := sys.NewRealClock()
	nodeIDs := []string{"n1", "n2", "n3"}
	azs := []string{"az-a", "az-b", "az-c"}

	coord := cluster.NewMemCoordinatorWithConfig(cluster.MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "mem-leader",
		LeaderAddr: "mem-leader",
	})

	var handlerMu sync.RWMutex
	handlers := make(map[string]cluster.Handler, len(nodeIDs))
	transports := make(map[string]*tcp.Transport, len(nodeIDs))
	addrs := make(map[string]string, len(nodeIDs))

	for _, id := range nodeIDs {
		tr := tcp.New(tcp.Config{
			ControlStreamsPerNode: 2,
			BulkStreamsPerNode:    2,
		})
		nodeID := id
		addr, err := tr.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			handlerMu.RLock()
			h := handlers[nodeID]
			handlerMu.RUnlock()
			if h == nil {
				return 0, nil, cluster.ErrPeerUnavailable
			}
			return h(ctx, msgID, payload)
		})
		require.NoError(t, err, "tcp listen %s", id)
		transports[id] = tr
		addrs[id] = addr
	}

	initNodes := make([]cluster.NodeRow, len(nodeIDs))
	for i, id := range nodeIDs {
		initNodes[i] = cluster.NodeRow{
			ID:     id,
			Addr:   addrs[id],
			AZ:     azs[i],
			BootID: id + "-boot-1",
			Voter:  true,
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	_, err := coord.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		Nodes:        initNodes,
		RF:           2,
		NumRunShards: 1,
		NumKVShards:  4,
	})
	if err != nil {
		cancel()
		t.Fatalf("CmdInit: %v", err)
	}

	nodes := make(map[string]*cluster.Node, len(nodeIDs))
	for i, id := range nodeIDs {
		node, err := cluster.NewNode(cluster.NodeConfig{
			NodeID:                     id,
			Addr:                       addrs[id],
			AZ:                         azs[i],
			BootID:                     id + "-boot-1",
			Clock:                      clk,
			Coordinator:                coord,
			Transport:                  transports[id],
			DataDir:                    t.TempDir(),
			ReportInterval:             80 * time.Millisecond,
			KeyTTL:                     24 * time.Hour,
			ClaimTTL:                   24 * time.Hour,
			KVUseMemEngine:             useMemEngine,
			KVCacheBytes:               64 << 20,
			KVMemTableBytes:            8 << 20,
			KVMinBlockCacheBytes:       8 << 20,
			KVCommitPersistInterval:    25 * time.Millisecond,
			KVCommitPersistMinInterval: 5 * time.Millisecond,
			KVSweepInterval:            cluster.DefaultKVSweepInterval,
			EngineOpts: []engine.Option{
				engine.WithArenaBytes(4 << 20),
				engine.WithMaxOverflowBytes(8 << 20),
				engine.WithMaxRuns(128),
			},
		})
		if err != nil {
			cancel()
			t.Fatalf("NewNode %s: %v", id, err)
		}
		nodes[id] = node
		handlerMu.Lock()
		handlers[id] = node.HandleRPC
		handlerMu.Unlock()
	}

	for _, id := range nodeIDs {
		if err := nodes[id].Start(ctx); err != nil {
			cancel()
			t.Fatalf("Start %s: %v", id, err)
		}
	}

	waitUntil(t, 10*time.Second, "all kv cluster primaries open and synced", func() bool {
		tbl := coord.Table()
		for _, sr := range tbl.Shards {
			if sr.Primary == "" || sr.MinCommittedTerm < sr.Term {
				return false
			}
			rep := nodes[sr.Primary].Replica(sr.ShardID)
			if rep == nil || !rep.IsOpen() {
				return false
			}
			for _, peer := range sr.InSync {
				if peer == sr.Primary {
					continue
				}
				if nodes[peer].Replica(sr.ShardID) == nil {
					return false
				}
				if r := rep.Replicator(); r == nil || r.PeerAckedLSN(peer) < 1 {
					return false
				}
			}
		}
		return true
	})

	for _, id := range nodeIDs {
		_, err := nodes[id].SendReport(ctx)
		require.NoError(t, err, "initial SendReport %s", id)
	}

	seeds := make([]string, len(nodeIDs))
	for i, id := range nodeIDs {
		seeds[i] = addrs[id]
	}
	clientTr := tcp.New(tcp.Config{
		ControlStreamsPerNode: 2,
		BulkStreamsPerNode:    2,
	})
	client, err := cluster.NewClient(cluster.ClientConfig{
		Transport:    clientTr,
		Seeds:        seeds,
		Clock:        clk,
		MaxRetries:   10,
		RetryBackoff: 15 * time.Millisecond,
	})
	if err != nil {
		cancel()
		t.Fatalf("NewClient: %v", err)
	}

	tc := &testCluster{
		coord:      coord,
		nodes:      nodes,
		nodeOrder:  nodeIDs,
		transports: transports,
		clientTr:   clientTr,
		client:     client,
		store:      kvstatestore.New(client),
		cancel:     cancel,
	}
	t.Cleanup(tc.close)
	return tc
}

func (tc *testCluster) close() {
	tc.cancel()
	if tc.clientTr != nil {
		_ = tc.clientTr.Close()
	}
	for _, id := range tc.nodeOrder {
		if tr := tc.transports[id]; tr != nil {
			_ = tr.Close()
		}
		if n := tc.nodes[id]; n != nil {
			_ = n.Close()
		}
	}
	_ = tc.coord.Close()
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	if cond() {
		return
	}
	t.Fatalf("timed out after %v waiting for: %s", timeout, desc)
}

var engineModes = []struct {
	name         string
	useMemEngine bool
}{
	{name: "mem", useMemEngine: true},
	{name: "pebble", useMemEngine: false},
}

func TestKVStatestoreConformance_Store(t *testing.T) {
	for _, mode := range engineModes {
		t.Run(mode.name, func(t *testing.T) {
			tc := newTestCluster(t, mode.useMemEngine)
			kvtest.RunStore(t, func(*testing.T) kv.Store {
				return tc.store
			})
		})
	}
}

func TestKVStatestoreConformance_ListStore(t *testing.T) {
	for _, mode := range engineModes {
		t.Run(mode.name, func(t *testing.T) {
			tc := newTestCluster(t, mode.useMemEngine)
			kvtest.RunListStore(t, func(*testing.T) kv.ListStore {
				return tc.store
			})
		})
	}
}

func TestKVStatestoreValidationAndIsolation(t *testing.T) {
	ctx := context.Background()
	tc := newTestCluster(t, true)
	s := tc.store

	tenantA := domain.NewTenant(uuid.New(), uuid.New())
	baseKey := kv.Key{Tenant: tenantA, Namespace: "ns_1", Key: "key_1"}

	// Validate every kv.Key validation error before any network call.
	invalidKeys := []struct {
		name string
		key  kv.Key
		want error
	}{
		{
			name: "empty namespace",
			key:  kv.Key{Tenant: tenantA, Namespace: "", Key: "k"},
			want: kv.ErrEmptyNamespace,
		},
		{
			name: "namespace too long",
			key:  kv.Key{Tenant: tenantA, Namespace: strings.Repeat("a", kv.MaxPartLen+1), Key: "k"},
			want: kv.ErrNamespaceTooLong,
		},
		{
			name: "invalid namespace",
			key:  kv.Key{Tenant: tenantA, Namespace: "a/b", Key: "k"},
			want: kv.ErrInvalidNamespace,
		},
		{
			name: "empty key",
			key:  kv.Key{Tenant: tenantA, Namespace: "ns", Key: ""},
			want: kv.ErrEmptyKey,
		},
		{
			name: "key too long",
			key:  kv.Key{Tenant: tenantA, Namespace: "ns", Key: strings.Repeat("k", kv.MaxKeyLen+1)},
			want: kv.ErrKeyTooLong,
		},
		{
			name: "directory too long",
			key:  kv.Key{Tenant: tenantA, Namespace: "ns", Directory: strings.Repeat("d", kv.MaxDirectoryLen+1), Key: "k"},
			want: kv.ErrDirectoryTooLong,
		},
		{
			name: "invalid directory",
			key:  kv.Key{Tenant: tenantA, Namespace: "ns", Directory: "bad/dir", Key: "k"},
			want: kv.ErrInvalidDirectory,
		},
		{
			name: "invalid key",
			key:  kv.Key{Tenant: tenantA, Namespace: "ns", Key: "bad/key"},
			want: kv.ErrInvalidKey,
		},
	}
	for _, tt := range invalidKeys {
		t.Run("key/"+tt.name, func(t *testing.T) {
			_, err := s.Get(ctx, tt.key)
			require.ErrorIs(t, err, tt.want)
			_, err = s.Set(ctx, kv.Entry{Key: tt.key, Value: json.RawMessage(`1`)})
			require.ErrorIs(t, err, tt.want)
			require.ErrorIs(t, s.Delete(ctx, tt.key), tt.want)
			require.ErrorIs(t, s.Extend(ctx, tt.key, time.Now().Add(time.Minute)), tt.want)
			_, err = s.Push(ctx, tt.key, kv.Item{ID: "i1", Value: json.RawMessage(`1`)})
			require.ErrorIs(t, err, tt.want)
			_, err = s.Peek(ctx, tt.key, 0)
			require.ErrorIs(t, err, tt.want)
			_, err = s.PeekUpTo(ctx, tt.key, 1, 0)
			require.ErrorIs(t, err, tt.want)
			_, err = s.Stat(ctx, tt.key)
			require.ErrorIs(t, err, tt.want)
			require.ErrorIs(t, s.Remove(ctx, tt.key, []string{"i1"}), tt.want)
			require.ErrorIs(t, s.Clear(ctx, tt.key), tt.want)
		})
	}

	// Validate item IDs on Push and Remove.
	for _, badID := range []string{"", "a:b", "#seq", strings.Repeat("x", kv.MaxPartLen+1)} {
		_, err := s.Push(ctx, baseKey, kv.Item{ID: badID, Value: json.RawMessage(`1`)})
		require.ErrorIs(t, err, kv.ErrInvalidItemID)
		require.ErrorIs(t, s.Remove(ctx, baseKey, []string{"ok", badID}), kv.ErrInvalidItemID)
	}

	// Negative expected versions always conflict.
	_, err := s.Set(ctx, kv.Entry{Key: baseKey, Value: json.RawMessage(`1`)}, kv.WithExpected(-1))
	require.ErrorIs(t, err, kv.ErrConflict)
	require.ErrorIs(t, s.Delete(ctx, baseKey, kv.WithExpected(-1)), kv.ErrConflict)

	// Zero Extend returns ErrNotFound on missing key and is a no-op on live key.
	require.ErrorIs(t, s.Extend(ctx, baseKey, time.Time{}), kv.ErrNotFound)

	// Store value and ListStore list under the same kv.Key are isolated.
	valEntry, err := s.Set(ctx, kv.Entry{Key: baseKey, Value: json.RawMessage(`{"kind":"value"}`)}, kv.WithTTL(time.Hour))
	require.NoError(t, err)
	require.False(t, valEntry.ExpiresAt.IsZero())
	require.NoError(t, s.Extend(ctx, baseKey, time.Time{}))

	added, err := s.Push(ctx, baseKey, kv.Item{ID: "item_1", Value: json.RawMessage(`{"kind":"list"}`)})
	require.NoError(t, err)
	require.True(t, added)

	gotVal, err := s.Get(ctx, baseKey)
	require.NoError(t, err)
	require.Equal(t, valEntry, gotVal)

	require.NoError(t, s.Delete(ctx, baseKey))
	gotList, err := s.Peek(ctx, baseKey, 0)
	require.NoError(t, err)
	require.Len(t, gotList, 1)
	require.Equal(t, "item_1", gotList[0].ID)

	// Tenant isolation across both AccountID and EnvID.
	tenantSameAcctDiffEnv := domain.NewTenant(tenantA.AccountID(), uuid.New())
	tenantDiffAcctSameEnv := domain.NewTenant(uuid.New(), tenantA.EnvID())
	kA := kv.Key{Tenant: tenantA, Namespace: "iso", Key: "shared"}
	kB := kv.Key{Tenant: tenantSameAcctDiffEnv, Namespace: "iso", Key: "shared"}
	kC := kv.Key{Tenant: tenantDiffAcctSameEnv, Namespace: "iso", Key: "shared"}

	_, err = s.Set(ctx, kv.Entry{Key: kA, Value: json.RawMessage(`"A"`)})
	require.NoError(t, err)
	_, err = s.Set(ctx, kv.Entry{Key: kB, Value: json.RawMessage(`"B"`)})
	require.NoError(t, err)
	_, err = s.Set(ctx, kv.Entry{Key: kC, Value: json.RawMessage(`"C"`)})
	require.NoError(t, err)

	gotA, err := s.Get(ctx, kA)
	require.NoError(t, err)
	require.Equal(t, json.RawMessage(`"A"`), gotA.Value)
	gotB, err := s.Get(ctx, kB)
	require.NoError(t, err)
	require.Equal(t, json.RawMessage(`"B"`), gotB.Value)
	gotC, err := s.Get(ctx, kC)
	require.NoError(t, err)
	require.Equal(t, json.RawMessage(`"C"`), gotC.Value)

	// Past WithExpiresAt expires immediately even when WithTTL is also supplied.
	kPast := kv.Key{Tenant: tenantA, Namespace: "iso", Key: "past"}
	_, err = s.Set(ctx, kv.Entry{Key: kPast, Value: json.RawMessage(`1`)}, kv.WithTTL(time.Hour), kv.WithExpiresAt(time.Now().Add(-time.Second)))
	require.NoError(t, err)
	_, err = s.Get(ctx, kPast)
	require.ErrorIs(t, err, kv.ErrNotFound)

	// Non-zero pre-epoch WithExpiresAt also expires immediately without error.
	kEpoch := kv.Key{Tenant: tenantA, Namespace: "iso", Key: "epoch"}
	_, err = s.Set(ctx, kv.Entry{Key: kEpoch, Value: json.RawMessage(`1`)}, kv.WithTTL(time.Hour), kv.WithExpiresAt(time.Unix(0, 0).UTC()))
	require.NoError(t, err)
	_, err = s.Get(ctx, kEpoch)
	require.ErrorIs(t, err, kv.ErrNotFound)
}

type instrumentedInboxKV struct {
	kv.Store
	kv.ListStore
}

func TestKVStatestoreLoopsEndToEnd(t *testing.T) {
	for _, mode := range engineModes {
		t.Run(mode.name, func(t *testing.T) {
			ctx := context.Background()
			tc := newTestCluster(t, mode.useMemEngine)

			var countsMu sync.Mutex
			counts := map[kv.Op]int{}
			resetCounts := func() {
				countsMu.Lock()
				clear(counts)
				countsMu.Unlock()
			}
			snapshotCounts := func() map[kv.Op]int {
				countsMu.Lock()
				defer countsMu.Unlock()
				out := make(map[kv.Op]int, len(counts))
				for k, v := range counts {
					out[k] = v
				}
				return out
			}
			hook := kv.HookFunc(func(_ context.Context, op kv.Operation) {
				countsMu.Lock()
				counts[op.Op]++
				countsMu.Unlock()
			})

			instStore := kv.Instrument(tc.store, hook)
			instList := kv.InstrumentList(tc.store, hook)
			instBoth := instrumentedInboxKV{
				Store:     instStore,
				ListStore: instList,
			}

			loopStore := loops.NewStore(instStore)
			inboxStore := loops.NewInboxStore(instBoth)
			indexStore := loops.NewIndex(instList)

			tenant := domain.NewTenant(uuid.New(), uuid.New())
			fnA := uuid.New()
			fnB := uuid.New()
			id := loops.NewScopedID(tenant, fnA, "user-42", "pr-101")

			// 1. Open creates the loop instance once, and Load returns it.
			resetCounts()
			snap, err := loopStore.Open(ctx, id)
			require.NoError(t, err)
			require.Equal(t, id, snap.ID)
			require.NotEqual(t, ulid.ULID{}, snap.LoopID)
			require.Equal(t, int64(0), snap.Counter)
			require.Greater(t, snap.Version, int64(0))
			require.Nil(t, snap.State)
			require.Equal(t, map[kv.Op]int{kv.OpSet: 1}, snapshotCounts())

			again, err := loopStore.Open(ctx, id)
			require.NoError(t, err)
			require.Equal(t, snap, again)

			loaded, err := loopStore.Load(ctx, id)
			require.NoError(t, err)
			require.Equal(t, snap, loaded)

			// 2. Touch does 0 Get, 0 Set, 1 Extend and preserves Version and Counter.
			resetCounts()
			touchedAt := time.Now().Add(2 * loops.OpenTTL).UTC().Truncate(time.Millisecond)
			require.NoError(t, loopStore.Touch(ctx, id, touchedAt))
			require.Equal(t, map[kv.Op]int{kv.OpExtend: 1}, snapshotCounts())

			afterTouch, err := loopStore.Load(ctx, id)
			require.NoError(t, err)
			require.Equal(t, snap.Version, afterTouch.Version)
			require.Equal(t, snap.Counter, afterTouch.Counter)
			require.Equal(t, touchedAt, afterTouch.ExpiresAt)

			// 3. Blind-CAS Commit does 0 Get, 1 Set, even after Touch.
			resetCounts()
			run1 := ulid.Make()
			commit1Exp := time.Now().Add(time.Hour).UTC().Truncate(time.Millisecond)
			c1, err := loopStore.Commit(ctx, loops.Commit{
				Base:      snap,
				RunID:     run1,
				State:     json.RawMessage(`{"step":1,"ok":true}`),
				Card:      json.RawMessage(`{"status":"running"}`),
				ExpiresAt: commit1Exp,
			})
			require.NoError(t, err)
			require.Equal(t, map[kv.Op]int{kv.OpSet: 1}, snapshotCounts())
			require.Equal(t, int64(1), c1.Counter)
			require.Greater(t, c1.Version, snap.Version)
			require.Equal(t, commit1Exp, c1.ExpiresAt)

			// 4. Blind-CAS Commit with a 4 MiB JSON state over the TCP bulk lane.
			const fourMiB = 4 << 20
			largeState := json.RawMessage(fmt.Sprintf(`{"blob":"%s"}`, strings.Repeat("a", fourMiB)))
			bulkBefore := tc.clientTr.Stats().BulkRequests
			resetCounts()
			run2 := ulid.Make()
			commit2Exp := time.Now().Add(90 * time.Minute).UTC().Truncate(time.Millisecond)
			c2, err := loopStore.Commit(ctx, loops.Commit{
				Base:      c1,
				RunID:     run2,
				State:     largeState,
				ExpiresAt: commit2Exp,
			})
			require.NoError(t, err)
			require.Equal(t, map[kv.Op]int{kv.OpSet: 1}, snapshotCounts())
			require.Greater(t, tc.clientTr.Stats().BulkRequests, bulkBefore, "4 MiB loop commit must use TCP bulk lane")
			require.Equal(t, int64(2), c2.Counter)
			require.Equal(t, largeState, c2.State)
			require.JSONEq(t, `{"status":"running"}`, string(c2.Card))

			loadedLarge, err := loopStore.Load(ctx, id)
			require.NoError(t, err)
			require.Equal(t, c2, loadedLarge)

			// Same-run retry falls back to 1 Get after CAS conflict and returns idempotently.
			resetCounts()
			c2Retry, err := loopStore.Commit(ctx, loops.Commit{
				Base:      c1,
				RunID:     run2,
				State:     largeState,
				ExpiresAt: commit2Exp,
			})
			require.NoError(t, err)
			require.Equal(t, c2, c2Retry)
			require.Equal(t, map[kv.Op]int{kv.OpSet: 1, kv.OpGet: 1}, snapshotCounts())

			// 5. Expire is aborted by a concurrent Touch, then succeeds once expired.
			extendedExp := commit2Exp.Add(time.Hour)
			require.NoError(t, loopStore.Touch(ctx, id, extendedExp))
			require.ErrorIs(t, loopStore.Expire(ctx, c2, commit2Exp.Add(time.Minute)), loops.ErrConflict)

			afterExtend, err := loopStore.Load(ctx, id)
			require.NoError(t, err)
			require.Equal(t, extendedExp, afterExtend.ExpiresAt)
			require.ErrorIs(t, loopStore.Expire(ctx, afterExtend, extendedExp.Add(-time.Second)), loops.ErrConflict)

			resetCounts()
			require.NoError(t, loopStore.Expire(ctx, afterExtend, extendedExp.Add(time.Second)))
			require.Equal(t, map[kv.Op]int{kv.OpDelete: 1}, snapshotCounts())

			_, err = loopStore.Load(ctx, id)
			require.ErrorIs(t, err, loops.ErrNotFound)

			// 6. Re-Open after Expire gets a new LoopID & strictly higher Version; End does 0 Get, 1 Delete.
			fresh, err := loopStore.Open(ctx, id)
			require.NoError(t, err)
			require.NotEqual(t, snap.LoopID, fresh.LoopID)
			require.Greater(t, fresh.Version, c2.Version)

			resetCounts()
			require.NoError(t, loopStore.End(ctx, fresh))
			require.Equal(t, map[kv.Op]int{kv.OpDelete: 1}, snapshotCounts())
			_, err = loopStore.Load(ctx, id)
			require.ErrorIs(t, err, loops.ErrNotFound)

			// 7. Inbox lifecycle: Push, Stat, SaveSnapshot, PeekUpTo, Remove, Delete.
			inbox := loops.Inbox{
				Tenant: tenant,
				LoopID: fresh.LoopID,
				Name:   "approvals",
			}
			ev1 := loops.InboxEvent{ID: ulid.Make(), Event: json.RawMessage(`{"name":"pr/approved","data":{"n":1}}`)}
			ev2 := loops.InboxEvent{ID: ulid.Make(), Event: json.RawMessage(`{"name":"pr/approved","data":{"n":2}}`)}
			ev3 := loops.InboxEvent{ID: ulid.Make(), Event: json.RawMessage(`{"name":"pr/approved","data":{"n":3}}`)}

			require.NoError(t, inboxStore.Push(ctx, inbox, ev1))
			require.NoError(t, inboxStore.Push(ctx, inbox, ev1)) // duplicate ignored
			require.NoError(t, inboxStore.Push(ctx, inbox, ev2))

			st, err := inboxStore.Stat(ctx, inbox)
			require.NoError(t, err)
			require.Equal(t, 2, st.Count)
			require.Equal(t, int64(len(ev1.Event)+len(ev2.Event)), st.Bytes)
			require.Greater(t, st.LastSeq, uint64(0))

			snapRunID := ulid.Make()
			wantSnap := loops.InboxSnapshot{
				LoopID: fresh.LoopID,
				Inboxes: map[string]loops.InboxWatermark{
					inbox.Name: {Count: st.Count, MaxSeq: st.LastSeq},
				},
			}
			savedSnap, err := inboxStore.SaveSnapshot(ctx, tenant, snapRunID, wantSnap)
			require.NoError(t, err)
			require.Equal(t, wantSnap, savedSnap)

			// Push ev3 after snapshot watermark; SaveSnapshot retry returns original snapshot.
			require.NoError(t, inboxStore.Push(ctx, inbox, ev3))
			retriedSnap, err := inboxStore.SaveSnapshot(ctx, tenant, snapRunID, loops.InboxSnapshot{
				LoopID:  fresh.LoopID,
				Inboxes: map[string]loops.InboxWatermark{inbox.Name: {Count: 3, MaxSeq: st.LastSeq + 10}},
			})
			require.NoError(t, err)
			require.Equal(t, wantSnap, retriedSnap)

			loadedSnap, err := inboxStore.LoadSnapshot(ctx, tenant, snapRunID)
			require.NoError(t, err)
			require.Equal(t, wantSnap, loadedSnap)

			// PeekUpTo returns only events at or before the watermark.
			bounded, err := inboxStore.PeekUpTo(ctx, inbox, st.LastSeq, 0)
			require.NoError(t, err)
			require.Equal(t, []loops.InboxEvent{ev1, ev2}, bounded)

			// Remove consumed events leaves only ev3.
			require.NoError(t, inboxStore.Remove(ctx, inbox, []ulid.ULID{ev1.ID, ev2.ID}))
			remaining, err := inboxStore.Peek(ctx, inbox, 0)
			require.NoError(t, err)
			require.Equal(t, []loops.InboxEvent{ev3}, remaining)

			require.NoError(t, inboxStore.DeleteSnapshot(ctx, tenant, snapRunID))
			_, err = inboxStore.LoadSnapshot(ctx, tenant, snapRunID)
			require.ErrorIs(t, err, loops.ErrSnapshotNotFound)

			require.NoError(t, inboxStore.Delete(ctx, inbox))
			emptyInbox, err := inboxStore.Peek(ctx, inbox, 0)
			require.NoError(t, err)
			require.Empty(t, emptyInbox)

			// 8. Subscriptions lifecycle: AddSubscription, Subscriptions, RemoveSubscription, ClearSubscriptions.
			sub1 := loops.Inbox{Tenant: tenant, LoopID: fresh.LoopID, Name: "reviews"}
			sub2 := loops.Inbox{Tenant: tenant, LoopID: fresh.LoopID, Name: "ci"}
			pause1 := uuid.New()
			pause2 := uuid.New()

			require.NoError(t, inboxStore.AddSubscription(ctx, sub1, "pr/reviewed", "event.data.pr == 101", pause1))
			require.NoError(t, inboxStore.AddSubscription(ctx, sub1, "pr/reviewed", "ignored", uuid.New())) // duplicate kept
			require.NoError(t, inboxStore.AddSubscription(ctx, sub2, "ci/done", "", pause2))

			subs, err := inboxStore.Subscriptions(ctx, tenant, fresh.LoopID)
			require.NoError(t, err)
			require.Equal(t, []loops.Subscription{
				{Name: "reviews", Event: "pr/reviewed", If: "event.data.pr == 101", PauseID: pause1},
				{Name: "ci", Event: "ci/done", PauseID: pause2},
			}, subs)

			require.NoError(t, inboxStore.RemoveSubscription(ctx, sub1))
			subs, err = inboxStore.Subscriptions(ctx, tenant, fresh.LoopID)
			require.NoError(t, err)
			require.Equal(t, []loops.Subscription{
				{Name: "ci", Event: "ci/done", PauseID: pause2},
			}, subs)

			require.NoError(t, inboxStore.ClearSubscriptions(ctx, tenant, fresh.LoopID))
			subs, err = inboxStore.Subscriptions(ctx, tenant, fresh.LoopID)
			require.NoError(t, err)
			require.Empty(t, subs)

			// 9. Scope index lifecycle: Upsert (including overwrite), List with filters, Delete.
			now := time.Now().UTC().Truncate(time.Millisecond)
			loopA1 := ulid.Make()
			loopA2 := ulid.Make()
			loopB1 := ulid.Make()
			loopExpired := ulid.Make()

			require.NoError(t, indexStore.Upsert(ctx, tenant, loops.IndexEntry{
				LoopID:     loopA1,
				FunctionID: fnA,
				Scope:      "user-42",
				Key:        "pr-1",
				Card:       json.RawMessage(`{"status":"pending"}`),
				UpdatedAt:  now,
				ExpiresAt:  now.Add(time.Hour),
			}))
			// Overwrite in place updates card.
			require.NoError(t, indexStore.Upsert(ctx, tenant, loops.IndexEntry{
				LoopID:     loopA1,
				FunctionID: fnA,
				Scope:      "user-42",
				Key:        "pr-1",
				Card:       json.RawMessage(`{"status":"approved"}`),
				UpdatedAt:  now.Add(time.Second),
				ExpiresAt:  now.Add(time.Hour),
			}))
			require.NoError(t, indexStore.Upsert(ctx, tenant, loops.IndexEntry{
				LoopID:     loopA2,
				FunctionID: fnA,
				Scope:      "user-42",
				Key:        "pr-2",
				Card:       json.RawMessage(`{"status":"open"}`),
				UpdatedAt:  now,
				ExpiresAt:  now.Add(time.Hour),
			}))
			require.NoError(t, indexStore.Upsert(ctx, tenant, loops.IndexEntry{
				LoopID:     loopB1,
				FunctionID: fnB,
				Scope:      "user-42",
				Key:        "deploy-1",
				UpdatedAt:  now,
				ExpiresAt:  now.Add(time.Hour),
			}))
			require.NoError(t, indexStore.Upsert(ctx, tenant, loops.IndexEntry{
				LoopID:     loopExpired,
				FunctionID: fnA,
				Scope:      "user-42",
				Key:        "pr-old",
				UpdatedAt:  now.Add(-2 * time.Hour),
				ExpiresAt:  now.Add(-time.Minute),
			}))

			allActive, err := indexStore.List(ctx, loops.ListFilter{
				Tenant: tenant,
				Scope:  "user-42",
				Now:    now,
			})
			require.NoError(t, err)
			require.Len(t, allActive, 3)
			require.Equal(t, loopA1, allActive[0].LoopID)
			require.JSONEq(t, `{"status":"approved"}`, string(allActive[0].Card))

			byFnAndPrefix, err := indexStore.List(ctx, loops.ListFilter{
				Tenant:     tenant,
				Scope:      "user-42",
				FunctionID: &fnA,
				KeyPrefix:  "pr-",
				Now:        now,
			})
			require.NoError(t, err)
			require.Len(t, byFnAndPrefix, 2)

			require.NoError(t, indexStore.Delete(ctx, tenant, "user-42", loopA1))
			afterDelete, err := indexStore.List(ctx, loops.ListFilter{
				Tenant:     tenant,
				Scope:      "user-42",
				FunctionID: &fnA,
				Now:        now,
			})
			require.NoError(t, err)
			require.Len(t, afterDelete, 1)
			require.Equal(t, loopA2, afterDelete[0].LoopID)
		})
	}
}

func TestStorePeekPagination(t *testing.T) {
	ctx := context.Background()
	tenant := domain.NewTenant(uuid.New(), uuid.New())
	key := kv.Key{Tenant: tenant, Namespace: "inbox", Key: "paged"}

	type pageCall struct {
		limit  int
		minSeq uint64
		maxSeq uint64
	}

	t.Run("Peek all spans multiple truncated pages", func(t *testing.T) {
		var calls []pageCall
		pages := []struct {
			items     []kvstore.Item
			truncated bool
		}{
			{
				items: []kvstore.Item{
					{ID: "i1", Seq: 1, Value: []byte(`"v1"`)},
					{ID: "i2", Seq: 2, Value: []byte(`"v2"`)},
				},
				truncated: true,
			},
			{
				items: []kvstore.Item{
					{ID: "i3", Seq: 5, Value: []byte(`"v3"`)},
					{ID: "i4", Seq: 8, Value: []byte(`"v4"`)},
				},
				truncated: true,
			},
			{
				items: []kvstore.Item{
					{ID: "i5", Seq: 9, Value: []byte(`"v5"`)},
				},
				truncated: false,
			},
		}

		store := kvstatestore.NewWithPeekMetaForTest(func(_ context.Context, _ kvstore.Key, limit int, minSeq, maxSeq uint64) ([]kvstore.Item, kvstore.Meta, bool, error) {
			idx := len(calls)
			calls = append(calls, pageCall{limit: limit, minSeq: minSeq, maxSeq: maxSeq})
			require.Less(t, idx, len(pages))
			return pages[idx].items, kvstore.Meta{Version: 1, LastSeq: 9}, pages[idx].truncated, nil
		})

		got, err := store.Peek(ctx, key, 0)
		require.NoError(t, err)
		require.Equal(t, []pageCall{
			{limit: 0, minSeq: 0, maxSeq: kvstore.NoMaxSeq},
			{limit: 0, minSeq: 3, maxSeq: 9},
			{limit: 0, minSeq: 9, maxSeq: 9},
		}, calls)
		require.Equal(t, []kv.Item{
			{ID: "i1", Seq: 1, Value: json.RawMessage(`"v1"`)},
			{ID: "i2", Seq: 2, Value: json.RawMessage(`"v2"`)},
			{ID: "i3", Seq: 5, Value: json.RawMessage(`"v3"`)},
			{ID: "i4", Seq: 8, Value: json.RawMessage(`"v4"`)},
			{ID: "i5", Seq: 9, Value: json.RawMessage(`"v5"`)},
		}, got)
	})

	t.Run("Peek with positive limit decrements remaining across pages", func(t *testing.T) {
		var calls []pageCall
		pages := []struct {
			items     []kvstore.Item
			truncated bool
		}{
			{
				items: []kvstore.Item{
					{ID: "i1", Seq: 10, Value: []byte(`1`)},
					{ID: "i2", Seq: 20, Value: []byte(`2`)},
				},
				truncated: true,
			},
			{
				items: []kvstore.Item{
					{ID: "i3", Seq: 30, Value: []byte(`3`)},
					{ID: "i4", Seq: 40, Value: []byte(`4`)},
				},
				truncated: true,
			},
			{
				items: []kvstore.Item{
					{ID: "i5", Seq: 50, Value: []byte(`5`)},
				},
				truncated: true,
			},
		}

		store := kvstatestore.NewWithPeekMetaForTest(func(_ context.Context, _ kvstore.Key, limit int, minSeq, maxSeq uint64) ([]kvstore.Item, kvstore.Meta, bool, error) {
			idx := len(calls)
			calls = append(calls, pageCall{limit: limit, minSeq: minSeq, maxSeq: maxSeq})
			require.Less(t, idx, len(pages))
			return pages[idx].items, kvstore.Meta{Version: 1, LastSeq: 60}, pages[idx].truncated, nil
		})

		got, err := store.Peek(ctx, key, 5)
		require.NoError(t, err)
		require.Equal(t, []pageCall{
			{limit: 5, minSeq: 0, maxSeq: kvstore.NoMaxSeq},
			{limit: 3, minSeq: 21, maxSeq: 60},
			{limit: 1, minSeq: 41, maxSeq: 60},
		}, calls)
		require.Len(t, got, 5)
		require.Equal(t, uint64(50), got[4].Seq)
	})

	t.Run("PeekUpTo paginates and stops when lastSeq reaches maxSeq", func(t *testing.T) {
		var calls []pageCall
		pages := []struct {
			items     []kvstore.Item
			truncated bool
		}{
			{
				items: []kvstore.Item{
					{ID: "i1", Seq: 1, Value: []byte(`1`)},
					{ID: "i2", Seq: 3, Value: []byte(`2`)},
				},
				truncated: true,
			},
			{
				items: []kvstore.Item{
					{ID: "i3", Seq: 4, Value: []byte(`3`)},
					{ID: "i4", Seq: 6, Value: []byte(`4`)},
				},
				truncated: true,
			},
		}

		store := kvstatestore.NewWithPeekPageForTest(func(_ context.Context, _ kvstore.Key, limit int, minSeq, maxSeq uint64) ([]kvstore.Item, bool, error) {
			idx := len(calls)
			calls = append(calls, pageCall{limit: limit, minSeq: minSeq, maxSeq: maxSeq})
			require.Less(t, idx, len(pages))
			return pages[idx].items, pages[idx].truncated, nil
		})

		got, err := store.PeekUpTo(ctx, key, 6, 0)
		require.NoError(t, err)
		require.Equal(t, []pageCall{
			{limit: 0, minSeq: 0, maxSeq: 6},
			{limit: 0, minSeq: 4, maxSeq: 6},
		}, calls)
		require.Len(t, got, 4)
		require.Equal(t, uint64(6), got[3].Seq)
	})

	t.Run("maxSeq MaxUint64 boundary does not overflow minSeq", func(t *testing.T) {
		var calls []pageCall
		store := kvstatestore.NewWithPeekMetaForTest(func(_ context.Context, _ kvstore.Key, limit int, minSeq, maxSeq uint64) ([]kvstore.Item, kvstore.Meta, bool, error) {
			calls = append(calls, pageCall{limit: limit, minSeq: minSeq, maxSeq: maxSeq})
			if len(calls) == 1 {
				return []kvstore.Item{
					{ID: "before-max", Seq: math.MaxUint64 - 1, Value: []byte(`1`)},
				}, kvstore.Meta{Version: 1, LastSeq: math.MaxUint64}, true, nil
			}
			return []kvstore.Item{
				{ID: "at-max", Seq: math.MaxUint64, Value: []byte(`2`)},
			}, kvstore.Meta{Version: 1, LastSeq: math.MaxUint64}, true, nil
		})

		got, err := store.PeekUpTo(ctx, key, math.MaxUint64, 0)
		require.NoError(t, err)
		require.Equal(t, []pageCall{
			{limit: 0, minSeq: 0, maxSeq: math.MaxUint64},
			{limit: 0, minSeq: math.MaxUint64, maxSeq: math.MaxUint64},
		}, calls)
		require.Len(t, got, 2)
		require.Equal(t, uint64(math.MaxUint64), got[1].Seq)
	})

	t.Run("empty truncated page terminates and page error maps cleanly", func(t *testing.T) {
		var calls int
		store := kvstatestore.NewWithPeekPageForTest(func(_ context.Context, _ kvstore.Key, _ int, _, _ uint64) ([]kvstore.Item, bool, error) {
			calls++
			return nil, true, nil
		})
		got, err := store.Peek(ctx, key, 0)
		require.NoError(t, err)
		require.Empty(t, got)
		require.Equal(t, 1, calls)

		errStore := kvstatestore.NewWithPeekMetaForTest(func(_ context.Context, _ kvstore.Key, _ int, minSeq, _ uint64) ([]kvstore.Item, kvstore.Meta, bool, error) {
			if minSeq == 0 {
				return []kvstore.Item{{ID: "i1", Seq: 1, Value: []byte(`1`)}}, kvstore.Meta{Version: 1, LastSeq: 2}, true, nil
			}
			return nil, kvstore.Meta{}, false, kvstore.ErrNotFound
		})
		_, err = errStore.Peek(ctx, key, 0)
		require.ErrorIs(t, err, kv.ErrNotFound)
	})
}

func TestStorePeekPaginationDeduplicatesAndTerminatesUnderSustainedPush(t *testing.T) {
	ctx := context.Background()
	tenant := domain.NewTenant(uuid.New(), uuid.New())
	key := kv.Key{Tenant: tenant, Namespace: "inbox", Key: "dedup-bounded"}

	t.Run("single non-truncated page skips KVListStat fast path", func(t *testing.T) {
		// NewWithPeekPageForTest panics if KVListStat is called.
		store := kvstatestore.NewWithPeekPageForTest(func(_ context.Context, _ kvstore.Key, _ int, _, _ uint64) ([]kvstore.Item, bool, error) {
			return []kvstore.Item{
				{ID: "a", Seq: 1, Value: []byte(`"v1"`)},
			}, false, nil
		})
		got, err := store.Peek(ctx, key, 0)
		require.NoError(t, err)
		require.Equal(t, []kv.Item{{ID: "a", Seq: 1, Value: json.RawMessage(`"v1"`)}}, got)
	})

	t.Run("deduplicates ID removed and re-pushed across pages", func(t *testing.T) {
		var pageCalls int
		store := kvstatestore.NewWithPeekMetaForTest(func(_ context.Context, _ kvstore.Key, _ int, minSeq, maxSeq uint64) ([]kvstore.Item, kvstore.Meta, bool, error) {
			pageCalls++
			switch pageCalls {
			case 1:
				require.EqualValues(t, 0, minSeq)
				require.EqualValues(t, kvstore.NoMaxSeq, maxSeq)
				return []kvstore.Item{
					{ID: "a", Seq: 1, Value: []byte(`"a-v1"`)},
					{ID: "b", Seq: 2, Value: []byte(`"b-v1"`)},
				}, kvstore.Meta{Version: 1, LastSeq: 5}, true, nil
			case 2:
				require.EqualValues(t, 3, minSeq)
				require.EqualValues(t, 5, maxSeq)
				// "a" was removed and re-pushed at seq 4 between pages.
				return []kvstore.Item{
					{ID: "a", Seq: 4, Value: []byte(`"a-v2"`)},
					{ID: "c", Seq: 5, Value: []byte(`"c-v1"`)},
				}, kvstore.Meta{Version: 1, LastSeq: 5}, false, nil
			default:
				t.Fatalf("unexpected page call %d", pageCalls)
				return nil, kvstore.Meta{}, false, nil
			}
		})

		got, err := store.Peek(ctx, key, 0)
		require.NoError(t, err)
		require.Equal(t, []kv.Item{
			{ID: "a", Seq: 1, Value: json.RawMessage(`"a-v1"`)},
			{ID: "b", Seq: 2, Value: json.RawMessage(`"b-v1"`)},
			{ID: "c", Seq: 5, Value: json.RawMessage(`"c-v1"`)},
		}, got)

		// PeekUpTo also deduplicates across pages without calling KVListStat.
		var upToCalls int
		upToStore := kvstatestore.NewWithPeekPageForTest(func(_ context.Context, _ kvstore.Key, _ int, minSeq, maxSeq uint64) ([]kvstore.Item, bool, error) {
			upToCalls++
			require.EqualValues(t, 5, maxSeq)
			if upToCalls == 1 {
				return []kvstore.Item{{ID: "a", Seq: 1, Value: []byte(`1`)}}, true, nil
			}
			require.EqualValues(t, 2, minSeq)
			return []kvstore.Item{
				{ID: "a", Seq: 4, Value: []byte(`2`)},
				{ID: "b", Seq: 5, Value: []byte(`3`)},
			}, false, nil
		})
		gotUpTo, err := upToStore.PeekUpTo(ctx, key, 5, 0)
		require.NoError(t, err)
		require.Equal(t, []kv.Item{
			{ID: "a", Seq: 1, Value: json.RawMessage(`1`)},
			{ID: "b", Seq: 5, Value: json.RawMessage(`3`)},
		}, gotUpTo)
	})

	t.Run("terminates under sustained pushes by pinning maxSeq from page 1 metadata", func(t *testing.T) {
		// Simulate an ever-growing list where each page request appends two more
		// items beyond the current tail while keeping the same snapshot version.
		// Pinning maxSeq from page 1's LastSeq bounds pagination with zero KVListStat calls.
		nextSeq := uint64(6)
		items := []kvstore.Item{
			{ID: "i1", Seq: 1, Value: []byte(`1`)},
			{ID: "i2", Seq: 2, Value: []byte(`2`)},
			{ID: "i3", Seq: 3, Value: []byte(`3`)},
			{ID: "i4", Seq: 4, Value: []byte(`4`)},
			{ID: "i5", Seq: 5, Value: []byte(`5`)},
		}
		var pageCalls int
		const maxPageItems = 2

		store := kvstatestore.NewWithPeekMetaForTest(func(_ context.Context, _ kvstore.Key, _ int, minSeq, maxSeq uint64) ([]kvstore.Item, kvstore.Meta, bool, error) {
			pageCalls++
			require.LessOrEqual(t, pageCalls, 10, "pagination did not terminate under sustained pushes")

			// Append new items on every call to simulate sustained concurrent pushes.
			for range 2 {
				items = append(items, kvstore.Item{
					ID:    fmt.Sprintf("i%d", nextSeq),
					Seq:   nextSeq,
					Value: []byte(`9`),
				})
				nextSeq++
			}
			curLast := items[len(items)-1].Seq

			var matching []kvstore.Item
			for _, it := range items {
				if it.Seq < minSeq || it.Seq > maxSeq {
					continue
				}
				matching = append(matching, it)
			}
			meta := kvstore.Meta{Version: 1, LastSeq: curLast}
			if len(matching) > maxPageItems {
				return matching[:maxPageItems], meta, true, nil
			}
			return matching, meta, false, nil
		})

		got, err := store.Peek(ctx, key, 0)
		require.NoError(t, err)
		// After page 1, items had seqs 1..7 so page 1's LastSeq pinned maxSeq = 7.
		require.Len(t, got, 7)
		require.Equal(t, uint64(1), got[0].Seq)
		require.Equal(t, uint64(7), got[len(got)-1].Seq)
	})

	t.Run("retries and returns empty when list is cleared between page 1 and page 2 (never partial prefix)", func(t *testing.T) {
		var pageCalls int
		store := kvstatestore.NewWithPeekMetaForTest(func(_ context.Context, _ kvstore.Key, _ int, minSeq, maxSeq uint64) ([]kvstore.Item, kvstore.Meta, bool, error) {
			pageCalls++
			switch pageCalls {
			case 1:
				require.EqualValues(t, 0, minSeq)
				require.EqualValues(t, kvstore.NoMaxSeq, maxSeq)
				return []kvstore.Item{{ID: "a", Seq: 1, Value: []byte(`1`)}}, kvstore.Meta{Version: 5, LastSeq: 2}, true, nil
			case 2:
				// List was cleared before page 2: page 2 observes version=0 != 5.
				require.EqualValues(t, 2, minSeq)
				require.EqualValues(t, 2, maxSeq)
				return nil, kvstore.Meta{}, false, nil
			case 3:
				// Retry restarts from minSeq=0, maxSeq=NoMaxSeq and observes empty list.
				require.EqualValues(t, 0, minSeq)
				require.EqualValues(t, kvstore.NoMaxSeq, maxSeq)
				return nil, kvstore.Meta{}, false, nil
			default:
				t.Fatalf("unexpected page call %d", pageCalls)
				return nil, kvstore.Meta{}, false, nil
			}
		})

		got, err := store.Peek(ctx, key, 0)
		require.NoError(t, err)
		require.Equal(t, 3, pageCalls)
		require.Empty(t, got)
	})
}

type testImmediateKVLog struct {
	mu   sync.Mutex
	next uint64
}

func (l *testImmediateKVLog) Stage([]byte) (kvengine.Staged, error) {
	l.mu.Lock()
	l.next++
	lsn := l.next
	l.mu.Unlock()
	return kvengine.Staged{LSN: lsn}, nil
}

func (l *testImmediateKVLog) Finish(context.Context, kvengine.Staged) error { return nil }
func (l *testImmediateKVLog) WaitCommitted(context.Context, uint64) error   { return nil }

func TestStorePeekRetriesOnClearAndRecreateAcrossPages(t *testing.T) {
	ctx := context.Background()
	tenant := domain.NewTenant(uuid.New(), uuid.New())
	key := kv.Key{Tenant: tenant, Namespace: "inbox", Key: "clear-recreate"}

	t.Run("mock version change across Clear and Push retries cleanly and returns only new list", func(t *testing.T) {
		var pageCalls int
		store := kvstatestore.NewWithPeekMetaForTest(func(_ context.Context, _ kvstore.Key, _ int, minSeq, maxSeq uint64) ([]kvstore.Item, kvstore.Meta, bool, error) {
			pageCalls++
			switch pageCalls {
			case 1:
				require.EqualValues(t, 0, minSeq)
				require.EqualValues(t, kvstore.NoMaxSeq, maxSeq)
				return []kvstore.Item{
					{ID: "old1", Seq: 1, Value: []byte(`"old"`)},
				}, kvstore.Meta{Version: 5, LastSeq: 10}, true, nil
			case 2:
				// Between page 1 and page 2 the list was cleared and recreated with new1.
				require.EqualValues(t, 2, minSeq)
				require.EqualValues(t, 10, maxSeq)
				return []kvstore.Item{
					{ID: "new1", Seq: 10, Value: []byte(`"new"`)},
				}, kvstore.Meta{Version: 10, LastSeq: 10}, false, nil
			case 3:
				// Retry must reset minSeq = 0 and unpin maxSeq back to NoMaxSeq.
				require.EqualValues(t, 0, minSeq)
				require.EqualValues(t, kvstore.NoMaxSeq, maxSeq)
				return []kvstore.Item{
					{ID: "new1", Seq: 10, Value: []byte(`"new"`)},
				}, kvstore.Meta{Version: 10, LastSeq: 10}, false, nil
			default:
				t.Fatalf("unexpected page call %d", pageCalls)
				return nil, kvstore.Meta{}, false, nil
			}
		})

		got, err := store.Peek(ctx, key, 0)
		require.NoError(t, err)
		require.Equal(t, 3, pageCalls)
		require.Equal(t, []kv.Item{
			{ID: "new1", Seq: 10, Value: json.RawMessage(`"new"`)},
		}, got)
	})

	t.Run("real kvstore.Table Clear and Push between pages never returns mixed old1 and new1", func(t *testing.T) {
		eng := kvengine.NewMemEngine()
		log := &testImmediateKVLog{}
		tbl, err := kvengine.NewTable(kvengine.TableOptions{
			Engine: eng,
			Log:    log,
			Clock:  sys.NewRealClock(),
		})
		require.NoError(t, err)

		kvKey, err := kvstore.NewKey([32]byte(tenant), kvstore.KindList, key.Namespace, key.Key)
		require.NoError(t, err)

		// Push two items whose values force page 1 to truncate at 1 item under pageBudget.
		val1 := []byte(`"old-item-1"`)
		val2 := []byte(`"old-item-2"`)
		_, err = tbl.Push(ctx, kvstore.PushReq{Key: kvKey, Item: kvstore.Item{ID: "old1", Value: val1}})
		require.NoError(t, err)
		_, err = tbl.Push(ctx, kvstore.PushReq{Key: kvKey, Item: kvstore.Item{ID: "old2", Value: val2}})
		require.NoError(t, err)
		tbl.AdvanceCommit(100)

		pageBudget := len(val1) + 1 // fits one item per page so page 1 sets truncated=true
		var (
			pageCalls int
			mutated   bool
		)
		store := kvstatestore.NewWithPeekMetaForTest(func(ctx context.Context, k kvstore.Key, limit int, minSeq, maxSeq uint64) ([]kvstore.Item, kvstore.Meta, bool, error) {
			pageCalls++
			if pageCalls == 2 && !mutated {
				// Clear and recreate the list right between page 1 and page 2.
				mutated = true
				require.NoError(t, tbl.Clear(ctx, k))
				_, err := tbl.Push(ctx, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "new1", Value: []byte(`"new-item-1"`)}})
				require.NoError(t, err)
				tbl.AdvanceCommit(200)
			}
			return tbl.PeekRangeBoundedWithMeta(ctx, k, limit, minSeq, maxSeq, pageBudget, 0)
		})

		got, err := store.Peek(ctx, key, 0)
		require.NoError(t, err)
		require.True(t, mutated)
		require.Equal(t, 3, pageCalls)
		require.Len(t, got, 1)
		require.Equal(t, "new1", got[0].ID)
		require.Equal(t, json.RawMessage(`"new-item-1"`), got[0].Value)
	})

	t.Run("PeekUpTo retries and returns empty when list is cleared between pages", func(t *testing.T) {
		var pageCalls int
		store := kvstatestore.NewWithPeekMetaForTest(func(_ context.Context, _ kvstore.Key, _ int, minSeq, maxSeq uint64) ([]kvstore.Item, kvstore.Meta, bool, error) {
			pageCalls++
			switch pageCalls {
			case 1:
				require.EqualValues(t, 0, minSeq)
				require.EqualValues(t, 10, maxSeq)
				return []kvstore.Item{{ID: "old1", Seq: 1, Value: []byte(`1`)}}, kvstore.Meta{Version: 5, LastSeq: 10}, true, nil
			case 2:
				// List was cleared before page 2: version drops to 0.
				require.EqualValues(t, 2, minSeq)
				require.EqualValues(t, 10, maxSeq)
				return nil, kvstore.Meta{}, false, nil
			case 3:
				require.EqualValues(t, 0, minSeq)
				require.EqualValues(t, 10, maxSeq)
				return nil, kvstore.Meta{}, false, nil
			default:
				t.Fatalf("unexpected page call %d", pageCalls)
				return nil, kvstore.Meta{}, false, nil
			}
		})

		got, err := store.PeekUpTo(ctx, key, 10, 0)
		require.NoError(t, err)
		require.Equal(t, 3, pageCalls)
		require.Empty(t, got)
	})

	t.Run("exhausted version retries returns ErrConflict", func(t *testing.T) {
		var ver uint64
		store := kvstatestore.NewWithPeekMetaForTest(func(_ context.Context, _ kvstore.Key, _ int, _, _ uint64) ([]kvstore.Item, kvstore.Meta, bool, error) {
			ver++
			return []kvstore.Item{{ID: fmt.Sprintf("i%d", ver), Seq: ver, Value: []byte(`1`)}}, kvstore.Meta{Version: ver, LastSeq: ver + 10}, true, nil
		})

		_, err := store.Peek(ctx, key, 0)
		require.ErrorIs(t, err, kv.ErrConflict)
	})

	t.Run("concurrent Clear vs paginated Peek linearizability probe never returns partial prefix", func(t *testing.T) {
		eng := kvengine.NewMemEngine()
		log := &testImmediateKVLog{}
		tbl, err := kvengine.NewTable(kvengine.TableOptions{
			Engine: eng,
			Log:    log,
			Clock:  sys.NewRealClock(),
		})
		require.NoError(t, err)

		kvKey, err := kvstore.NewKey([32]byte(tenant), kvstore.KindList, key.Namespace, key.Key)
		require.NoError(t, err)

		const itemCount = 6
		valBytes := []byte(`"item-payload-value"`)
		pageBudget := len(valBytes)*2 + 1 // 2 items per page -> 3 pages for full list

		store := kvstatestore.NewWithPeekMetaForTest(func(ctx context.Context, k kvstore.Key, limit int, minSeq, maxSeq uint64) ([]kvstore.Item, kvstore.Meta, bool, error) {
			return tbl.PeekRangeBoundedWithMeta(ctx, k, limit, minSeq, maxSeq, pageBudget, 0)
		})

		// Repeatedly populate a 6-item list, then race Clear against paginated Peek.
		// Every Peek MUST return either the full 6-item list, empty [], or ErrConflict
		// (if cleared mid-retry) — NEVER a partial prefix of length 1..5!
		for iter := 0; iter < 100; iter++ {
			for i := 0; i < itemCount; i++ {
				_, err := tbl.Push(ctx, kvstore.PushReq{
					Key:  kvKey,
					Item: kvstore.Item{ID: fmt.Sprintf("it-%d-%d", iter, i), Value: valBytes},
				})
				require.NoError(t, err)
			}
			tbl.AdvanceCommit(uint64((iter + 1) * 100))

			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = tbl.Clear(ctx, kvKey)
				tbl.AdvanceCommit(uint64((iter+1)*100 + 50))
			}()

			got, peekErr := store.Peek(ctx, key, 0)
			wg.Wait()
			if peekErr != nil {
				require.ErrorIs(t, peekErr, kv.ErrConflict)
				continue
			}
			if len(got) != 0 && len(got) != itemCount {
				t.Fatalf("iter %d: Peek returned partial prefix of cleared list: len=%d (want 0 or %d)", iter, len(got), itemCount)
			}
		}
	})
}

func TestStoreDirectoryAndRange(t *testing.T) {
	tc := newTestCluster(t, false)
	defer tc.close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	tenant := domain.NewTenant(uuid.New(), uuid.New())
	dirA := "vol:01J9ABCDEF0123456789"
	dirB := "vol:01J9OTHER"

	t.Run("DirectoryRoundTripOnValueAndListOps", func(t *testing.T) {
		dirKey := kv.Key{
			Tenant:    tenant,
			Namespace: "fs_ns",
			Directory: dirA,
			Key:       "node:root",
		}
		flatKey := kv.Key{
			Tenant:    tenant,
			Namespace: "fs_ns",
			Key:       "node:root",
		}

		// Directory key and flat key with identical name are independent.
		exp := time.Now().UTC().Add(time.Hour).Truncate(time.Millisecond)
		setDir, err := tc.store.Set(ctx, kv.Entry{
			Key:   dirKey,
			Value: json.RawMessage(`{"scope":"dir"}`),
		}, kv.WithExpiresAt(exp))
		require.NoError(t, err)
		require.Equal(t, dirKey, setDir.Key)
		require.Greater(t, setDir.Version, int64(0))
		require.Equal(t, exp, setDir.ExpiresAt)

		_, err = tc.store.Get(ctx, flatKey)
		require.ErrorIs(t, err, kv.ErrNotFound)

		_, err = tc.store.Set(ctx, kv.Entry{
			Key:   flatKey,
			Value: json.RawMessage(`{"scope":"flat"}`),
		})
		require.NoError(t, err)

		gotDir, err := tc.store.Get(ctx, dirKey)
		require.NoError(t, err)
		require.Equal(t, dirKey, gotDir.Key)
		require.JSONEq(t, `{"scope":"dir"}`, string(gotDir.Value))
		require.Equal(t, setDir.Version, gotDir.Version)

		// Extend directory key expiry.
		later := exp.Add(time.Hour)
		require.NoError(t, tc.store.Extend(ctx, dirKey, later))
		gotExt, err := tc.store.Get(ctx, dirKey)
		require.NoError(t, err)
		require.Equal(t, later, gotExt.ExpiresAt)

		// Delete directory key does not affect flat key.
		require.NoError(t, tc.store.Delete(ctx, dirKey, kv.WithExpected(gotDir.Version)))
		_, err = tc.store.Get(ctx, dirKey)
		require.ErrorIs(t, err, kv.ErrNotFound)
		gotFlat, err := tc.store.Get(ctx, flatKey)
		require.NoError(t, err)
		require.JSONEq(t, `{"scope":"flat"}`, string(gotFlat.Value))

		// List Push/Peek/Stat/Remove/Clear on a directory key.
		listKey := kv.Key{
			Tenant:    tenant,
			Namespace: "fs_ns",
			Directory: dirA,
			Key:       "events:log",
		}
		pushed, err := tc.store.Push(ctx, listKey, kv.Item{ID: "it-1", Value: json.RawMessage(`"one"`)})
		require.NoError(t, err)
		require.True(t, pushed)
		pushed, err = tc.store.Push(ctx, listKey, kv.Item{ID: "it-2", Value: json.RawMessage(`"two"`)})
		require.NoError(t, err)
		require.True(t, pushed)

		items, err := tc.store.Peek(ctx, listKey, 10)
		require.NoError(t, err)
		require.Len(t, items, 2)
		require.Equal(t, "it-1", items[0].ID)
		require.Equal(t, "it-2", items[1].ID)

		st, err := tc.store.Stat(ctx, listKey)
		require.NoError(t, err)
		require.Equal(t, 2, st.Count)

		require.NoError(t, tc.store.Remove(ctx, listKey, []string{"it-1"}))
		items, err = tc.store.Peek(ctx, listKey, 10)
		require.NoError(t, err)
		require.Len(t, items, 1)
		require.Equal(t, "it-2", items[0].ID)

		require.NoError(t, tc.store.Clear(ctx, listKey))
		items, err = tc.store.Peek(ctx, listKey, 10)
		require.NoError(t, err)
		require.Empty(t, items)
	})

	t.Run("RangeValidation", func(t *testing.T) {
		_, err := tc.store.Range(ctx, kv.RangeReq{
			Tenant:    tenant,
			Namespace: "range_ns",
			Directory: "",
		})
		require.ErrorIs(t, err, kv.ErrEmptyDirectory)

		_, err = tc.store.Range(ctx, kv.RangeReq{
			Tenant:    tenant,
			Namespace: "range_ns",
			Directory: dirA,
			Limit:     -1,
		})
		require.ErrorIs(t, err, kv.ErrInvalidRange)

		_, err = tc.store.Range(ctx, kv.RangeReq{
			Tenant:    tenant,
			Namespace: "range_ns",
			Directory: dirA,
			Prefix:    "bad/slash",
		})
		require.ErrorIs(t, err, kv.ErrInvalidRange)
	})

	t.Run("RangeForwardReversePaginationAndKeysOnly", func(t *testing.T) {
		ns := "range_ns"
		names := []string{
			"entry:01",
			"entry:02",
			"entry:03",
			"entry:04",
			"entry:05",
			"other:01",
		}
		exp := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Millisecond)
		for _, name := range names {
			_, err := tc.store.Set(ctx, kv.Entry{
				Key: kv.Key{
					Tenant:    tenant,
					Namespace: ns,
					Directory: dirA,
					Key:       name,
				},
				Value: json.RawMessage(fmt.Sprintf(`{"k":%q}`, name)),
			}, kv.WithExpiresAt(exp))
			require.NoError(t, err)
		}
		// Write keys in another directory and flat namespace to verify isolation.
		_, err := tc.store.Set(ctx, kv.Entry{
			Key:   kv.Key{Tenant: tenant, Namespace: ns, Directory: dirB, Key: "entry:00"},
			Value: json.RawMessage(`{"k":"dirB"}`),
		})
		require.NoError(t, err)
		_, err = tc.store.Set(ctx, kv.Entry{
			Key:   kv.Key{Tenant: tenant, Namespace: ns, Key: "entry:00"},
			Value: json.RawMessage(`{"k":"flat"}`),
		})
		require.NoError(t, err)

		// Full forward scan with pagination (Limit = 2).
		var gotForward []string
		var cursor string
		for {
			resp, rErr := tc.store.Range(ctx, kv.RangeReq{
				Tenant:    tenant,
				Namespace: ns,
				Directory: dirA,
				After:     cursor,
				Limit:     2,
			})
			require.NoError(t, rErr)
			for _, e := range resp.Entries {
				require.Equal(t, tenant, e.Key.Tenant)
				require.Equal(t, ns, e.Key.Namespace)
				require.Equal(t, dirA, e.Key.Directory)
				require.Greater(t, e.Version, int64(0))
				require.Equal(t, exp, e.ExpiresAt)
				require.JSONEq(t, fmt.Sprintf(`{"k":%q}`, e.Key.Key), string(e.Value))
				gotForward = append(gotForward, e.Key.Key)
			}
			if !resp.HasMore {
				break
			}
			require.NotEmpty(t, resp.NextCursor)
			cursor = resp.NextCursor
		}
		require.Equal(t, names, gotForward)

		// Prefix filter + Reverse pagination (Limit = 2).
		var gotReverse []string
		cursor = ""
		for {
			resp, rErr := tc.store.Range(ctx, kv.RangeReq{
				Tenant:    tenant,
				Namespace: ns,
				Directory: dirA,
				Prefix:    "entry:",
				After:     cursor,
				Limit:     2,
				Reverse:   true,
			})
			require.NoError(t, rErr)
			for _, e := range resp.Entries {
				gotReverse = append(gotReverse, e.Key.Key)
			}
			if !resp.HasMore {
				break
			}
			cursor = resp.NextCursor
		}
		require.Equal(t, []string{"entry:05", "entry:04", "entry:03", "entry:02", "entry:01"}, gotReverse)

		// KeysOnly + Start/End bounds.
		koResp, err := tc.store.Range(ctx, kv.RangeReq{
			Tenant:    tenant,
			Namespace: ns,
			Directory: dirA,
			Start:     "entry:02",
			End:       "entry:05",
			KeysOnly:  true,
		})
		require.NoError(t, err)
		require.False(t, koResp.HasMore)
		require.Len(t, koResp.Entries, 3)
		for i, wantName := range []string{"entry:02", "entry:03", "entry:04"} {
			require.Equal(t, wantName, koResp.Entries[i].Key.Key)
			require.Equal(t, dirA, koResp.Entries[i].Key.Directory)
			require.Nil(t, koResp.Entries[i].Value)
			require.Greater(t, koResp.Entries[i].Version, int64(0))
			require.Equal(t, exp, koResp.Entries[i].ExpiresAt)
		}
	})

	t.Run("MaxLengthKeyPartsSetGetAndRange", func(t *testing.T) {
		require.Equal(t, 32, kv.MaxPartLen)
		require.Equal(t, 64, kv.MaxDirectoryLen)
		require.Equal(t, 128, kv.MaxKeyLen)

		maxNS := strings.Repeat("n", kv.MaxPartLen)
		maxDir := strings.Repeat("d", kv.MaxDirectoryLen-3) + ":01"
		prefix := strings.Repeat("k", kv.MaxKeyLen-2) + ":"
		name1 := prefix + "1"
		name2 := prefix + "2"
		name3 := prefix + "3"

		exp := time.Now().UTC().Add(time.Hour).Truncate(time.Millisecond)
		for i, name := range []string{name1, name2, name3} {
			k := kv.Key{
				Tenant:    tenant,
				Namespace: maxNS,
				Directory: maxDir,
				Key:       name,
			}
			val := json.RawMessage(fmt.Sprintf(`{"idx":%d}`, i+1))
			setEntry, err := tc.store.Set(ctx, kv.Entry{Key: k, Value: val}, kv.WithExpiresAt(exp))
			require.NoError(t, err)
			require.Equal(t, k, setEntry.Key)
			require.Greater(t, setEntry.Version, int64(0))
			require.Equal(t, exp, setEntry.ExpiresAt)

			gotEntry, err := tc.store.Get(ctx, k)
			require.NoError(t, err)
			require.Equal(t, setEntry, gotEntry)
		}

		// Forward paginated Range with max-length Start/End/NextCursor/After.
		p1, err := tc.store.Range(ctx, kv.RangeReq{
			Tenant:    tenant,
			Namespace: maxNS,
			Directory: maxDir,
			Start:     name1,
			End:       name3,
			Limit:     1,
		})
		require.NoError(t, err)
		require.True(t, p1.HasMore)
		require.Equal(t, name1, p1.NextCursor)
		require.Len(t, p1.Entries, 1)
		require.Equal(t, name1, p1.Entries[0].Key.Key)
		require.Equal(t, maxNS, p1.Entries[0].Key.Namespace)
		require.Equal(t, maxDir, p1.Entries[0].Key.Directory)
		require.JSONEq(t, `{"idx":1}`, string(p1.Entries[0].Value))

		p2, err := tc.store.Range(ctx, kv.RangeReq{
			Tenant:    tenant,
			Namespace: maxNS,
			Directory: maxDir,
			Start:     name1,
			End:       name3,
			After:     p1.NextCursor,
			Limit:     10,
		})
		require.NoError(t, err)
		require.False(t, p2.HasMore)
		require.Len(t, p2.Entries, 1)
		require.Equal(t, name2, p2.Entries[0].Key.Key)
		require.JSONEq(t, `{"idx":2}`, string(p2.Entries[0].Value))

		// Exact 128-byte Prefix match.
		prefResp, err := tc.store.Range(ctx, kv.RangeReq{
			Tenant:    tenant,
			Namespace: maxNS,
			Directory: maxDir,
			Prefix:    name3,
			Limit:     10,
		})
		require.NoError(t, err)
		require.False(t, prefResp.HasMore)
		require.Len(t, prefResp.Entries, 1)
		require.Equal(t, name3, prefResp.Entries[0].Key.Key)
		require.JSONEq(t, `{"idx":3}`, string(prefResp.Entries[0].Value))

		// Reverse scan with 128-byte After cursor.
		revResp, err := tc.store.Range(ctx, kv.RangeReq{
			Tenant:    tenant,
			Namespace: maxNS,
			Directory: maxDir,
			After:     name3,
			Reverse:   true,
			Limit:     10,
		})
		require.NoError(t, err)
		require.False(t, revResp.HasMore)
		require.Len(t, revResp.Entries, 2)
		require.Equal(t, name2, revResp.Entries[0].Key.Key)
		require.Equal(t, name1, revResp.Entries[1].Key.Key)
	})
}
