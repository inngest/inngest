package cluster

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/stretchr/testify/require"
)

type fakePartOp struct {
	seq partition.PartitionSeq
	key string
	val string
}

type fakePartSnapshot struct {
	snapSeq partition.PartitionSeq
	entries []PartSnapEntry
}

type fakePartState struct {
	localEpoch    partition.OwnershipEpoch
	active        bool
	frozen        bool
	frozenAtSeq   partition.PartitionSeq
	reclaimed     bool
	snapInstalled bool
	snapEpoch     partition.OwnershipEpoch
	durableSeq    partition.PartitionSeq

	kv        map[string]string
	log       []fakePartOp
	snapshots map[uint64]fakePartSnapshot
	staged    map[uint64]map[string]string
}

func newFakePartState() *fakePartState {
	return &fakePartState{
		kv:        map[string]string{},
		snapshots: map[uint64]fakePartSnapshot{},
		staged:    map[uint64]map[string]string{},
	}
}

type fakePartitionMoveCluster struct {
	t     *testing.T
	coord *MemCoordinator

	mu                   sync.Mutex
	alive                map[uint32]bool
	parts                map[uint32]map[partition.PartitionID]*fakePartState
	nextSnapID           uint64
	oracleKV             map[partition.PartitionID]map[string]string
	oracleSeq            map[partition.PartitionID]partition.PartitionSeq
	pinSnapBeforeFreeze  map[partition.PartitionID]*fakePartSnapshot // optional: simulate older pinned snap S < F for Retarget tail test
	compactedThrough     map[uint32]map[partition.PartitionID]partition.PartitionSeq
	uncommittedFreezeCnt int  // optional: next N FreezePartition calls return Committed=false
	failSnapChunkOnce    bool // optional: inject transient error after chunk 1
	disableRetarget      bool
	onAfterActivate      func() // optional hook to simulate crash between ActivatePartition and AckActivated
	onInstallTail        func(groupID uint32, partID partition.PartitionID, durableSeq partition.PartitionSeq)

	// Protocol audit counters and invariant latches.
	fetchTailCalls        int
	freezeCalls           int
	reclaimCalls          int
	unfreezeCalls         int
	activateCalls         int
	freezeBeforeDurableCP bool
	reclaimBeforeActiveCP bool
}

func partitionTestNodes() []NodeRow {
	return []NodeRow{
		{ID: "n1", Addr: "10.0.0.1:9000", AZ: "az-a", BootID: "b1", Voter: true},
		{ID: "n2", Addr: "10.0.0.2:9000", AZ: "az-b", BootID: "b2", Voter: true},
		{ID: "n3", Addr: "10.0.0.3:9000", AZ: "az-c", BootID: "b3", Voter: true},
	}
}

func newFakePartitionMoveCluster(t *testing.T, numKVGroups, numPartitions int) *fakePartitionMoveCluster {
	t.Helper()
	coord := NewMemCoordinator(nil)
	t.Cleanup(func() { _ = coord.Close() })
	tbl, err := coord.Propose(context.Background(), Command{
		Type:             CmdInit,
		Nodes:            partitionTestNodes(),
		RF:               2,
		NumRunShards:     1,
		NumKVShards:      numKVGroups,
		KVPartitionCount: numPartitions,
	})
	require.NoError(t, err)
	require.NoError(t, tbl.ValidateInvariants())

	c := &fakePartitionMoveCluster{
		t:                   t,
		coord:               coord,
		alive:               map[uint32]bool{},
		parts:               map[uint32]map[partition.PartitionID]*fakePartState{},
		oracleKV:            map[partition.PartitionID]map[string]string{},
		oracleSeq:           map[partition.PartitionID]partition.PartitionSeq{},
		pinSnapBeforeFreeze: map[partition.PartitionID]*fakePartSnapshot{},
		compactedThrough:    map[uint32]map[partition.PartitionID]partition.PartitionSeq{},
	}
	for _, gid := range tbl.KVShardIDs {
		c.alive[gid] = true
		c.parts[gid] = map[partition.PartitionID]*fakePartState{}
	}
	for pid, row := range tbl.Partitions {
		ps := newFakePartState()
		ps.localEpoch = row.OwnershipEpoch
		ps.active = true
		ps.snapInstalled = true
		ps.snapEpoch = row.OwnershipEpoch
		c.parts[row.OwnerGroupID][pid] = ps
		c.oracleKV[pid] = map[string]string{}
		c.oracleSeq[pid] = 0
	}
	return c
}

func (c *fakePartitionMoveCluster) kvGroupIDs() []uint32 {
	return slices.Clone(c.coord.Table().KVShardIDs)
}

func (c *fakePartitionMoveCluster) setGroupAlive(gid uint32, alive bool) {
	c.mu.Lock()
	c.alive[gid] = alive
	c.mu.Unlock()
}

func (c *fakePartitionMoveCluster) IsGroupAlive(_ *Table, groupID uint32) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.alive[groupID]
}

func (c *fakePartitionMoveCluster) PickRetargetGroup(tbl *Table, row PartitionRow) (uint32, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.disableRetarget || row.Migration == nil {
		return 0, false
	}
	for _, gid := range tbl.KVShardIDs {
		if gid == row.Migration.SrcGroupID || gid == row.Migration.TargetGroupID {
			continue
		}
		if c.alive[gid] {
			return gid, true
		}
	}
	return 0, false
}

// Write commits a linearizable client write strictly on groupID if groupID is
// locally writable (alive, active, unreclaimed, unfrozen, valid epoch).
func (c *fakePartitionMoveCluster) Write(groupID uint32, partID partition.PartitionID, key, val string) (partition.PartitionSeq, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.alive[groupID] {
		return 0, ErrPeerUnavailable
	}
	ps := c.parts[groupID][partID]
	if ps == nil {
		return 0, ErrPartNotFound
	}
	if ps.reclaimed {
		return 0, ErrPartReclaimed
	}
	if ps.frozen {
		return 0, ErrPartFrozen
	}
	if !ps.active || !ps.localEpoch.Valid() {
		return 0, ErrPartStaleEpoch
	}
	// Verify single-authoritative-owner and Step 6 CP-fenced activation invariant:
	// a published destination MUST NOT accept writes before OwnerActivated == true in CP.
	row, ok := c.coord.Table().Partition(partID)
	require.True(c.t, ok)
	if !row.OwnerActivated && row.OwnerGroupID == groupID {
		return 0, ErrPartStaleEpoch
	}
	require.Equal(c.t, row.OwnerGroupID, groupID, "non-authoritative group accepted write")
	require.Equal(c.t, row.OwnershipEpoch, ps.localEpoch, "stale-epoch group accepted write")

	nextSeq := ps.durableSeq + 1
	require.Equal(c.t, c.oracleSeq[partID]+1, nextSeq, "PartitionSeq must remain strictly monotonic with zero gaps")
	ps.durableSeq = nextSeq
	ps.kv[key] = val
	ps.log = append(ps.log, fakePartOp{seq: nextSeq, key: key, val: val})
	c.oracleKV[partID][key] = val
	c.oracleSeq[partID] = nextSeq
	return nextSeq, nil
}

// Read serves a linearizable read strictly on locally writable groupID.
func (c *fakePartitionMoveCluster) Read(groupID uint32, partID partition.PartitionID, key string) (string, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.alive[groupID] {
		return "", false, ErrPeerUnavailable
	}
	ps := c.parts[groupID][partID]
	if ps == nil {
		return "", false, ErrPartNotFound
	}
	if ps.reclaimed {
		return "", false, ErrPartReclaimed
	}
	if ps.frozen {
		return "", false, ErrPartFrozen
	}
	if !ps.active {
		return "", false, ErrPartStaleEpoch
	}
	if row, ok := c.coord.Table().Partition(partID); ok && row.OwnerGroupID == groupID && !row.OwnerActivated {
		return "", false, ErrPartStaleEpoch
	}
	v, ok := ps.kv[key]
	return v, ok, nil
}

func (c *fakePartitionMoveCluster) assertOwnerMatchesOracle(partID partition.PartitionID) {
	c.t.Helper()
	row, ok := c.coord.Table().Partition(partID)
	require.True(c.t, ok)
	c.mu.Lock()
	defer c.mu.Unlock()
	ps := c.parts[row.OwnerGroupID][partID]
	require.NotNil(c.t, ps)
	require.True(c.t, ps.active)
	require.False(c.t, ps.frozen)
	require.False(c.t, ps.reclaimed)
	require.Equal(c.t, row.OwnershipEpoch, ps.localEpoch)
	require.Equal(c.t, c.oracleSeq[partID], ps.durableSeq)
	require.Equal(c.t, c.oracleKV[partID], ps.kv)
	require.False(c.t, c.freezeBeforeDurableCP, "FreezePartition called before CmdPartitionMarkFreezeSent was durable in CP")
	require.False(c.t, c.reclaimBeforeActiveCP, "ReclaimPartition called before OwnerActivated was true in CP")
}

func encodeFakeOpPayload(op fakePartOp) []byte {
	buf := make([]byte, 0, 8+len(op.key)+len(op.val))
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(op.key)))
	buf = append(buf, op.key...)
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(op.val)))
	buf = append(buf, op.val...)
	return buf
}

func decodeFakeOpPayload(b []byte) (string, string, error) {
	if len(b) < 4 {
		return "", "", ErrInvalidMessage
	}
	klen := int(binary.LittleEndian.Uint32(b[:4]))
	if len(b) < 4+klen+4 {
		return "", "", ErrInvalidMessage
	}
	k := string(b[4 : 4+klen])
	vlen := int(binary.LittleEndian.Uint32(b[4+klen : 8+klen]))
	if len(b) != 8+klen+vlen {
		return "", "", ErrInvalidMessage
	}
	v := string(b[8+klen:])
	return k, v, nil
}

func (c *fakePartitionMoveCluster) getOrCreatePartLocked(gid uint32, pid partition.PartitionID) *fakePartState {
	if c.parts[gid] == nil {
		c.parts[gid] = map[partition.PartitionID]*fakePartState{}
	}
	ps := c.parts[gid][pid]
	if ps == nil {
		ps = newFakePartState()
		c.parts[gid][pid] = ps
	}
	return ps
}

func roundTripCodec[T any](t *testing.T, msg T, enc func(T) []byte, dec func([]byte) (T, error)) T {
	t.Helper()
	raw := enc(msg)
	out, err := dec(raw)
	require.NoError(t, err)
	return out
}

func (c *fakePartitionMoveCluster) ReadSnapshotChunk(_ context.Context, groupID uint32, req PartSnapReadReq) (PartSnapReadResp, error) {
	req = roundTripCodec(c.t, req, EncodePartSnapReadReq, DecodePartSnapReadReq)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.alive[groupID] {
		return PartSnapReadResp{}, ErrPeerUnavailable
	}
	ps := c.parts[groupID][req.PartitionID]
	if req.CloseOnly {
		if ps != nil {
			if req.SnapID != 0 {
				delete(ps.snapshots, req.SnapID)
			} else {
				clear(ps.snapshots)
			}
		}
		return roundTripCodec(c.t, PartSnapReadResp{
			SnapID:         req.SnapID,
			OwnershipEpoch: req.OwnershipEpoch,
			Done:           true,
		}, EncodePartSnapReadResp, DecodePartSnapReadResp), nil
	}
	if ps == nil {
		return roundTripCodec(c.t, PartSnapReadResp{Err: EncodePartError(ErrPartNotFound)}, EncodePartSnapReadResp, DecodePartSnapReadResp), nil
	}
	if ps.reclaimed {
		return roundTripCodec(c.t, PartSnapReadResp{Err: EncodePartError(ErrPartReclaimed)}, EncodePartSnapReadResp, DecodePartSnapReadResp), nil
	}
	if err := partition.ValidateOwner(req.OwnershipEpoch, ps.localEpoch); err != nil {
		return roundTripCodec(c.t, PartSnapReadResp{Err: EncodePartError(err)}, EncodePartSnapReadResp, DecodePartSnapReadResp), nil
	}

	snapID := req.SnapID
	var snap fakePartSnapshot
	if snapID == 0 {
		c.nextSnapID++
		snapID = c.nextSnapID
		if pinned := c.pinSnapBeforeFreeze[req.PartitionID]; pinned != nil {
			snap = *pinned
		} else {
			keys := make([]string, 0, len(ps.kv))
			for k := range ps.kv {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			entries := make([]PartSnapEntry, 0, len(keys))
			for _, k := range keys {
				entries = append(entries, PartSnapEntry{Key: []byte(k), Value: []byte(ps.kv[k])})
			}
			snap = fakePartSnapshot{snapSeq: ps.durableSeq, entries: entries}
		}
		ps.snapshots[snapID] = snap
	} else {
		var ok bool
		snap, ok = ps.snapshots[snapID]
		if !ok {
			return roundTripCodec(c.t, PartSnapReadResp{Err: EncodePartError(ErrPartNotFound)}, EncodePartSnapReadResp, DecodePartSnapReadResp), nil
		}
	}

	startIdx := 0
	if len(req.Cursor) == 4 {
		startIdx = int(binary.LittleEndian.Uint32(req.Cursor))
	}
	if startIdx > 0 && c.failSnapChunkOnce {
		c.failSnapChunkOnce = false
		return PartSnapReadResp{}, errors.New("injected mid-snapshot chunk failure")
	}

	maxBytes := int(req.MaxBytes)
	if maxBytes <= 0 {
		maxBytes = int(DefaultPartSnapChunkBytes)
	}
	var chunk []PartSnapEntry
	used := 0
	idx := startIdx
	for idx < len(snap.entries) {
		e := snap.entries[idx]
		sz := len(e.Key) + len(e.Value)
		if len(chunk) > 0 && used+sz > maxBytes {
			break
		}
		chunk = append(chunk, e)
		used += sz
		idx++
	}
	done := idx >= len(snap.entries)
	var nextCursor []byte
	if !done {
		nextCursor = make([]byte, 4)
		binary.LittleEndian.PutUint32(nextCursor, uint32(idx))
	}
	resp := PartSnapReadResp{
		SnapID:         snapID,
		SnapSeq:        snap.snapSeq,
		OwnershipEpoch: ps.localEpoch,
		Entries:        chunk,
		NextCursor:     nextCursor,
		Done:           done,
	}
	return roundTripCodec(c.t, resp, EncodePartSnapReadResp, DecodePartSnapReadResp), nil
}

func (c *fakePartitionMoveCluster) InstallSnapshotChunk(_ context.Context, groupID uint32, req PartSnapInstallReq) (PartSnapInstallResp, error) {
	req = roundTripCodec(c.t, req, EncodePartSnapInstallReq, DecodePartSnapInstallReq)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.alive[groupID] {
		return PartSnapInstallResp{}, ErrPeerUnavailable
	}
	ps := c.getOrCreatePartLocked(groupID, req.PartitionID)
	if ps.active && req.ExpectedEpoch <= ps.localEpoch {
		return roundTripCodec(c.t, PartSnapInstallResp{Err: EncodePartError(ErrPartStaleEpoch)}, EncodePartSnapInstallResp, DecodePartSnapInstallResp), nil
	}
	if ps.staged[req.SnapID] == nil {
		ps.staged[req.SnapID] = map[string]string{}
	}
	for _, e := range req.Entries {
		ps.staged[req.SnapID][string(e.Key)] = string(e.Value)
	}
	if req.Final {
		ps.kv = maps.Clone(ps.staged[req.SnapID])
		delete(ps.staged, req.SnapID)
		ps.log = nil
		ps.reclaimed = false
		ps.frozen = false
		ps.frozenAtSeq = 0
		ps.snapInstalled = true
		ps.snapEpoch = req.ExpectedEpoch
		ps.durableSeq = req.SnapSeq
	}
	resp := PartSnapInstallResp{
		DurableSeq:    ps.durableSeq,
		SnapInstalled: ps.snapInstalled,
	}
	return roundTripCodec(c.t, resp, EncodePartSnapInstallResp, DecodePartSnapInstallResp), nil
}

func (c *fakePartitionMoveCluster) FetchTail(_ context.Context, groupID uint32, req PartTailFetchReq) (PartTailFetchResp, error) {
	req = roundTripCodec(c.t, req, EncodePartTailFetchReq, DecodePartTailFetchReq)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fetchTailCalls++
	if !c.alive[groupID] {
		return PartTailFetchResp{}, ErrPeerUnavailable
	}
	ps := c.parts[groupID][req.PartitionID]
	if ps == nil {
		return roundTripCodec(c.t, PartTailFetchResp{Err: EncodePartError(ErrPartNotFound)}, EncodePartTailFetchResp, DecodePartTailFetchResp), nil
	}
	if err := partition.ValidateOwner(req.OwnershipEpoch, ps.localEpoch); err != nil {
		return roundTripCodec(c.t, PartTailFetchResp{Err: EncodePartError(err)}, EncodePartTailFetchResp, DecodePartTailFetchResp), nil
	}
	if compacted := c.compactedThrough[groupID][req.PartitionID]; compacted > 0 && req.AfterSeq < compacted {
		return roundTripCodec(c.t, PartTailFetchResp{Err: EncodePartError(ErrNeedCatchup)}, EncodePartTailFetchResp, DecodePartTailFetchResp), nil
	}

	maxBytes := int(req.MaxBytes)
	if maxBytes <= 0 {
		maxBytes = int(DefaultPartTailFetchBytes)
	}
	var batches []PartTailBatch
	used := 0
	for _, op := range ps.log {
		if op.seq <= req.AfterSeq {
			continue
		}
		payload := encodeFakeOpPayload(op)
		if len(batches) > 0 && used+len(payload) > maxBytes {
			break
		}
		batches = append(batches, PartTailBatch{
			FirstSeq:   op.seq,
			BatchCount: 1,
			Payload:    payload,
		})
		used += len(payload)
	}
	resp := PartTailFetchResp{
		Batches:      batches,
		CommittedSeq: ps.durableSeq,
		Frozen:       ps.frozen,
		FrozenAtSeq:  ps.frozenAtSeq,
	}
	return roundTripCodec(c.t, resp, EncodePartTailFetchResp, DecodePartTailFetchResp), nil
}

func (c *fakePartitionMoveCluster) InstallTail(_ context.Context, groupID uint32, req PartTailInstallReq) (PartTailInstallResp, error) {
	req = roundTripCodec(c.t, req, EncodePartTailInstallReq, DecodePartTailInstallReq)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.alive[groupID] {
		return PartTailInstallResp{}, ErrPeerUnavailable
	}
	ps := c.parts[groupID][req.PartitionID]
	if ps == nil || !ps.snapInstalled || ps.reclaimed {
		return roundTripCodec(c.t, PartTailInstallResp{Err: EncodePartError(ErrPartNotFound)}, EncodePartTailInstallResp, DecodePartTailInstallResp), nil
	}
	if ps.snapEpoch != 0 && req.ExpectedEpoch != ps.snapEpoch {
		return roundTripCodec(c.t, PartTailInstallResp{Err: EncodePartError(ErrPartStaleEpoch)}, EncodePartTailInstallResp, DecodePartTailInstallResp), nil
	}
	for _, b := range req.Batches {
		if err := partition.ValidateContiguousNextSeq(ps.durableSeq, b.FirstSeq); err != nil {
			return roundTripCodec(c.t, PartTailInstallResp{Err: EncodePartError(ErrPartSeqGap)}, EncodePartTailInstallResp, DecodePartTailInstallResp), nil
		}
		k, v, err := decodeFakeOpPayload(b.Payload)
		if err != nil {
			return roundTripCodec(c.t, PartTailInstallResp{Err: EncodePartError(err)}, EncodePartTailInstallResp, DecodePartTailInstallResp), nil
		}
		ps.kv[k] = v
		ps.durableSeq = b.FirstSeq + partition.PartitionSeq(b.BatchCount-1)
		ps.log = append(ps.log, fakePartOp{seq: ps.durableSeq, key: k, val: v})
	}
	resp := PartTailInstallResp{DurableSeq: ps.durableSeq}
	hook := c.onInstallTail
	c.mu.Unlock()
	if hook != nil {
		hook(groupID, req.PartitionID, resp.DurableSeq)
	}
	c.mu.Lock()
	return roundTripCodec(c.t, resp, EncodePartTailInstallResp, DecodePartTailInstallResp), nil
}

func (c *fakePartitionMoveCluster) FreezePartition(_ context.Context, groupID uint32, req PartFreezeReq) (PartFreezeResp, error) {
	req = roundTripCodec(c.t, req, EncodePartFreezeReq, DecodePartFreezeReq)
	// Audit CP invariant: FreezePartition MUST NEVER be called before FreezeSent is durable!
	row, ok := c.coord.Table().Partition(req.PartitionID)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.freezeCalls++
	if !ok || row.Migration == nil || !row.Migration.FreezeSent {
		c.freezeBeforeDurableCP = true
	}
	if !c.alive[groupID] {
		return PartFreezeResp{}, ErrPeerUnavailable
	}
	ps := c.parts[groupID][req.PartitionID]
	if ps == nil {
		return roundTripCodec(c.t, PartFreezeResp{Err: EncodePartError(ErrPartNotFound)}, EncodePartFreezeResp, DecodePartFreezeResp), nil
	}
	if err := partition.ValidateOwner(req.ExpectedEpoch, ps.localEpoch); err != nil {
		return roundTripCodec(c.t, PartFreezeResp{Err: EncodePartError(err)}, EncodePartFreezeResp, DecodePartFreezeResp), nil
	}
	if c.uncommittedFreezeCnt > 0 {
		c.uncommittedFreezeCnt--
		resp := PartFreezeResp{FrozenAtSeq: ps.durableSeq, Committed: false}
		return roundTripCodec(c.t, resp, EncodePartFreezeResp, DecodePartFreezeResp), nil
	}
	if !ps.frozen {
		ps.frozen = true
		ps.frozenAtSeq = ps.durableSeq
	}
	resp := PartFreezeResp{FrozenAtSeq: ps.frozenAtSeq, Committed: true}
	return roundTripCodec(c.t, resp, EncodePartFreezeResp, DecodePartFreezeResp), nil
}

func (c *fakePartitionMoveCluster) PartitionStatus(_ context.Context, groupID uint32, req PartStatusReq) (PartStatusResp, error) {
	req = roundTripCodec(c.t, req, EncodePartStatusReq, DecodePartStatusReq)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.alive[groupID] {
		return PartStatusResp{}, ErrPeerUnavailable
	}
	ps := c.parts[groupID][req.PartitionID]
	if ps == nil {
		return roundTripCodec(c.t, PartStatusResp{Err: EncodePartError(ErrPartNotFound)}, EncodePartStatusResp, DecodePartStatusResp), nil
	}
	resp := PartStatusResp{
		LocalEpoch:    ps.localEpoch,
		Active:        ps.active,
		Frozen:        ps.frozen,
		FrozenAtSeq:   ps.frozenAtSeq,
		Reclaimed:     ps.reclaimed,
		SnapInstalled: ps.snapInstalled,
		SnapEpoch:     ps.snapEpoch,
		DurableSeq:    ps.durableSeq,
	}
	return roundTripCodec(c.t, resp, EncodePartStatusResp, DecodePartStatusResp), nil
}

func (c *fakePartitionMoveCluster) ActivatePartition(_ context.Context, groupID uint32, req PartActivateReq) (PartActivateResp, error) {
	req = roundTripCodec(c.t, req, EncodePartActivateReq, DecodePartActivateReq)
	// Hard-fencing contract (ClusterPartitionMove.tla ActivateDest):
	// target verifies (Epoch == cpEpoch && OwnerGroupID == groupID) against CP.
	row, ok := c.coord.Table().Partition(req.PartitionID)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.activateCalls++
	if !c.alive[groupID] {
		return PartActivateResp{}, ErrPeerUnavailable
	}
	if !ok || row.OwnerGroupID != groupID || row.OwnershipEpoch != req.Epoch {
		return roundTripCodec(c.t, PartActivateResp{Err: EncodePartError(ErrPartStaleEpoch)}, EncodePartActivateResp, DecodePartActivateResp), nil
	}
	ps := c.parts[groupID][req.PartitionID]
	if ps == nil || !ps.snapInstalled || ps.reclaimed {
		return roundTripCodec(c.t, PartActivateResp{Err: EncodePartError(ErrPartNotFound)}, EncodePartActivateResp, DecodePartActivateResp), nil
	}
	if ps.durableSeq != req.ExpectedSeq {
		return roundTripCodec(c.t, PartActivateResp{Err: EncodePartError(ErrPartSeqGap)}, EncodePartActivateResp, DecodePartActivateResp), nil
	}
	ps.active = true
	ps.localEpoch = req.Epoch
	hook := c.onAfterActivate
	c.onAfterActivate = nil
	resp := PartActivateResp{Activated: true}
	if hook != nil {
		c.mu.Unlock()
		hook()
		c.mu.Lock()
	}
	return roundTripCodec(c.t, resp, EncodePartActivateResp, DecodePartActivateResp), nil
}

func (c *fakePartitionMoveCluster) UnfreezePartition(_ context.Context, groupID uint32, req PartUnfreezeReq) (PartUnfreezeResp, error) {
	req = roundTripCodec(c.t, req, EncodePartUnfreezeReq, DecodePartUnfreezeReq)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.unfreezeCalls++
	if !c.alive[groupID] {
		return PartUnfreezeResp{}, ErrPeerUnavailable
	}
	ps := c.parts[groupID][req.PartitionID]
	if ps == nil {
		return roundTripCodec(c.t, PartUnfreezeResp{Err: EncodePartError(ErrPartNotFound)}, EncodePartUnfreezeResp, DecodePartUnfreezeResp), nil
	}
	if ps.reclaimed {
		return roundTripCodec(c.t, PartUnfreezeResp{Err: EncodePartError(ErrPartReclaimed)}, EncodePartUnfreezeResp, DecodePartUnfreezeResp), nil
	}
	if req.ExpectedEpoch != ps.localEpoch {
		return roundTripCodec(c.t, PartUnfreezeResp{Err: EncodePartError(ErrPartStaleEpoch)}, EncodePartUnfreezeResp, DecodePartUnfreezeResp), nil
	}
	if req.NewEpoch > ps.localEpoch {
		ps.localEpoch = req.NewEpoch
	}
	ps.frozen = false
	ps.frozenAtSeq = 0
	resp := PartUnfreezeResp{Unfrozen: true}
	return roundTripCodec(c.t, resp, EncodePartUnfreezeResp, DecodePartUnfreezeResp), nil
}

func (c *fakePartitionMoveCluster) ReclaimPartition(_ context.Context, groupID uint32, req PartReclaimReq) (PartReclaimResp, error) {
	req = roundTripCodec(c.t, req, EncodePartReclaimReq, DecodePartReclaimReq)
	// Audit SafeReclaim invariant: ReclaimPartition MUST NEVER be called before OwnerActivated == true!
	row, ok := c.coord.Table().Partition(req.PartitionID)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reclaimCalls++
	if !ok || !row.OwnerActivated || row.OwnerGroupID == groupID {
		c.reclaimBeforeActiveCP = true
	}
	if !c.alive[groupID] {
		return PartReclaimResp{}, ErrPeerUnavailable
	}
	ps := c.parts[groupID][req.PartitionID]
	if ps == nil {
		return roundTripCodec(c.t, PartReclaimResp{Reclaimed: true}, EncodePartReclaimResp, DecodePartReclaimResp), nil
	}
	if ps.localEpoch >= req.ReclaimBelowEpoch {
		return roundTripCodec(c.t, PartReclaimResp{Err: EncodePartError(ErrPartStaleEpoch)}, EncodePartReclaimResp, DecodePartReclaimResp), nil
	}
	if req.ExpectedLocalEpoch.Valid() && ps.localEpoch != req.ExpectedLocalEpoch {
		return roundTripCodec(c.t, PartReclaimResp{Err: EncodePartError(ErrPartStaleEpoch)}, EncodePartReclaimResp, DecodePartReclaimResp), nil
	}
	if req.ExpectedSnapEpoch.Valid() && ps.snapEpoch != req.ExpectedSnapEpoch {
		return roundTripCodec(c.t, PartReclaimResp{Err: EncodePartError(ErrPartStaleEpoch)}, EncodePartReclaimResp, DecodePartReclaimResp), nil
	}
	ps.reclaimed = true
	ps.active = false
	ps.frozen = false
	ps.frozenAtSeq = 0
	ps.snapInstalled = false
	ps.snapEpoch = 0
	ps.durableSeq = 0
	ps.kv = map[string]string{}
	ps.log = nil
	resp := PartReclaimResp{Reclaimed: true}
	return roundTripCodec(c.t, resp, EncodePartReclaimResp, DecodePartReclaimResp), nil
}

func runMoveToCompletion(t *testing.T, orch *PartitionMoveOrchestrator, coord Coordinator, partID partition.PartitionID, maxSteps int) int {
	t.Helper()
	ctx := context.Background()
	for i := 1; i <= maxSteps; i++ {
		done, err := orch.StepPartitionMove(ctx, 1, coord.Table(), partID)
		require.NoError(t, err, "step %d failed", i)
		require.NoError(t, coord.Table().ValidateInvariants())
		if done {
			return i
		}
	}
	t.Fatalf("partition %d migration did not complete within %d steps", partID, maxSteps)
	return 0
}

func TestControllerPartitionMoveHappyPathAndConcurrentWrites(t *testing.T) {
	cl := newFakePartitionMoveCluster(t, 3, 3)
	groups := cl.kvGroupIDs()
	g1, g2 := groups[0], groups[1]

	// Find a partition owned by g1.
	partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

	// Write initial keys on g1 (multi-chunk snapshot when SnapChunkBytes is small).
	for i := 1; i <= 10; i++ {
		_, err := cl.Write(g1, partID, fmt.Sprintf("k%02d", i), fmt.Sprintf("v%02d", i))
		require.NoError(t, err)
	}

	orch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{
		SnapChunkBytes:        24, // force multiple snapshot chunks
		TailFetchBytes:        32, // force multiple tail fetch rounds
		FreezeOnlyWhenZeroLag: true,
	})

	ctx := context.Background()
	_, err := orch.StartMove(ctx, 1, partID, g2)
	require.NoError(t, err)

	// Step 1b: installs multi-chunk snapshot on g2.
	done, err := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
	require.NoError(t, err)
	require.False(t, done)

	// Concurrent client writes on g1 AFTER snapshot S=10, BEFORE freeze!
	for i := 11; i <= 15; i++ {
		_, err := cl.Write(g1, partID, fmt.Sprintf("k%02d", i), fmt.Sprintf("v%02d", i))
		require.NoError(t, err)
	}

	// Drive remaining steps to completion; verify writes after Freeze fail with ErrPartFrozen.
	sawFrozenWriteRejection := false
	for step := 0; step < 30; step++ {
		tbl := cl.coord.Table()
		row, _ := tbl.Partition(partID)
		if row.Migration != nil && row.Migration.FreezeSent && row.OwnerGroupID == g1 {
			// Attempt a write on g1; once frozen, must be rejected with ErrPartFrozen.
			_, werr := cl.Write(g1, partID, "during-freeze", "nope")
			if errors.Is(werr, ErrPartFrozen) {
				sawFrozenWriteRejection = true
				// Linearizable read on frozen source must also be rejected.
				_, _, rerr := cl.Read(g1, partID, "k01")
				require.ErrorIs(t, rerr, ErrPartFrozen)
			}
		}
		done, err = orch.StepPartitionMove(ctx, 1, tbl, partID)
		require.NoError(t, err)
		require.NoError(t, cl.coord.Table().ValidateInvariants())
		if done {
			break
		}
	}
	require.True(t, done)
	require.True(t, sawFrozenWriteRejection, "expected g1 to reject writes/reads while durably frozen")

	row, ok := cl.coord.Table().Partition(partID)
	require.True(t, ok)
	require.Nil(t, row.Migration)
	require.Equal(t, g2, row.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(2), row.OwnershipEpoch)
	require.True(t, row.OwnerActivated)

	// Verify new writes succeed on g2 and old source g1 is reclaimed.
	seq, err := cl.Write(g2, partID, "post-cutover", "ok")
	require.NoError(t, err)
	require.Equal(t, cl.oracleSeq[partID], seq)
	_, _, rerr := cl.Read(g1, partID, "k01")
	require.ErrorIs(t, rerr, ErrPartReclaimed)

	cl.assertOwnerMatchesOracle(partID)
	require.GreaterOrEqual(t, cl.freezeCalls, 1)
	require.GreaterOrEqual(t, cl.reclaimCalls, 1)
}

func TestControllerPartitionMoveCrashBetweenEveryStep(t *testing.T) {
	cl := newFakePartitionMoveCluster(t, 3, 3)
	groups := cl.kvGroupIDs()
	g1, g2 := groups[0], groups[1]
	partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

	for i := 1; i <= 6; i++ {
		_, err := cl.Write(g1, partID, fmt.Sprintf("key-%d", i), fmt.Sprintf("val-%d", i))
		require.NoError(t, err)
	}

	// Inject:
	//  - 1 mid-snapshot failure (verifies crash recovery restarts snapshot cleanly)
	//  - 2 uncommitted freeze responses (simulating failover truncation of appended freeze)
	cl.failSnapChunkOnce = true
	cl.uncommittedFreezeCnt = 2

	ctx := context.Background()
	cfg := PartitionMoveConfig{
		SnapChunkBytes:        20,
		TailFetchBytes:        24,
		FreezeOnlyWhenZeroLag: true,
	}

	startOrch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, cfg)
	_, err := startOrch.StartMove(ctx, 1, partID, g2)
	require.NoError(t, err)

	// Drop the orchestrator and construct a brand-new stateless instance on EVERY
	// single step (CoordinatorRecover from durable CP Table + PartitionStatus only).
	injectedPostSnapWrite := false
	completed := false
	for step := 1; step <= 40; step++ {
		freshOrch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, cfg)
		tbl := cl.coord.Table()

		done, err := freshOrch.StepPartitionMove(ctx, uint64(step), tbl, partID)
		if err != nil {
			// Mid-snapshot injected error is expected once; retry with fresh orchestrator.
			require.Contains(t, err.Error(), "injected mid-snapshot")
			continue
		}
		require.NoError(t, cl.coord.Table().ValidateInvariants())

		// Inject a concurrent write once snapshot is installed on g2 before freeze.
		if !injectedPostSnapWrite {
			st, stErr := cl.PartitionStatus(ctx, g2, PartStatusReq{GroupID: g2, PartitionID: partID})
			if stErr == nil && st.Err.OK() && st.SnapInstalled {
				_, werr := cl.Write(g1, partID, "post-snap", "v-tail")
				require.NoError(t, werr)
				injectedPostSnapWrite = true
			}
		}
		if done {
			completed = true
			break
		}
	}
	require.True(t, completed)
	require.True(t, injectedPostSnapWrite)

	row, _ := cl.coord.Table().Partition(partID)
	require.Nil(t, row.Migration)
	require.Equal(t, g2, row.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(2), row.OwnershipEpoch)
	require.True(t, row.OwnerActivated)
	cl.assertOwnerMatchesOracle(partID)
}

func TestControllerPartitionMovePreFreezeTargetDeathCancelAndRetry(t *testing.T) {
	cl := newFakePartitionMoveCluster(t, 3, 3)
	groups := cl.kvGroupIDs()
	g1, g2, g3 := groups[0], groups[1], groups[2]
	partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

	_, err := cl.Write(g1, partID, "a", "1")
	require.NoError(t, err)

	orch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{FreezeOnlyWhenZeroLag: true})
	ctx := context.Background()

	_, err = orch.StartMove(ctx, 1, partID, g2)
	require.NoError(t, err)

	// Install snapshot on g2 (Step 1b), still pre-freeze (FreezeSent == false).
	done, err := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
	require.NoError(t, err)
	require.False(t, done)

	// Target g2 dies BEFORE FreezeSent is marked.
	cl.setGroupAlive(g2, false)

	// Next step must issue CmdPartitionCancelPreFreeze at the SAME OwnershipEpoch (1).
	done, err = orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
	require.NoError(t, err)
	require.True(t, done)
	require.Equal(t, 0, cl.freezeCalls, "pre-freeze cancel must never call FreezePartition")

	row, _ := cl.coord.Table().Partition(partID)
	require.Nil(t, row.Migration)
	require.Equal(t, g1, row.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(1), row.OwnershipEpoch)

	// g1 continues serving writes cleanly at epoch 1.
	_, err = cl.Write(g1, partID, "b", "2")
	require.NoError(t, err)

	// Fresh move to healthy g3 completes cleanly.
	_, err = orch.StartMove(ctx, 1, partID, g3)
	require.NoError(t, err)
	runMoveToCompletion(t, orch, cl.coord, partID, 20)

	row, _ = cl.coord.Table().Partition(partID)
	require.Nil(t, row.Migration)
	require.Equal(t, g3, row.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(2), row.OwnershipEpoch)
	cl.assertOwnerMatchesOracle(partID)
}

func TestControllerPartitionMovePostFreezeTargetDeathRetargetWithFrozenTail(t *testing.T) {
	cl := newFakePartitionMoveCluster(t, 3, 3)
	groups := cl.kvGroupIDs()
	g1, g2, g3 := groups[0], groups[1], groups[2]
	partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

	// Write seq 1..3, pin an earlier snapshot S=3, then write seq 4..6 so
	// frozen cut F=6 > S=3. After retarget to g3, g3 gets snap S=3 and MUST
	// install frozen tail (3, 6] before PublishOwner (proving BugRetargetSkipsTail
	// cannot occur!).
	for i := 1; i <= 3; i++ {
		_, err := cl.Write(g1, partID, fmt.Sprintf("k%d", i), fmt.Sprintf("v%d", i))
		require.NoError(t, err)
	}
	cl.mu.Lock()
	cl.pinSnapBeforeFreeze[partID] = &fakePartSnapshot{
		snapSeq: 3,
		entries: []PartSnapEntry{
			{Key: []byte("k1"), Value: []byte("v1")},
			{Key: []byte("k2"), Value: []byte("v2")},
			{Key: []byte("k3"), Value: []byte("v3")},
		},
	}
	cl.mu.Unlock()
	for i := 4; i <= 6; i++ {
		_, err := cl.Write(g1, partID, fmt.Sprintf("k%d", i), fmt.Sprintf("v%d", i))
		require.NoError(t, err)
	}

	orch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{
		FreezeOnlyWhenZeroLag: true,
		AllowFrozenRetarget:   true,
	})
	ctx := context.Background()

	_, err := orch.StartMove(ctx, 1, partID, g2)
	require.NoError(t, err)

	// Advance until g1 is durably frozen at F=6 (FreezeSent=true, g1.frozen=true).
	for {
		done, err := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
		require.NoError(t, err)
		require.False(t, done)
		st, err := cl.PartitionStatus(ctx, g1, PartStatusReq{GroupID: g1, PartitionID: partID})
		require.NoError(t, err)
		if st.Frozen {
			require.Equal(t, partition.PartitionSeq(6), st.FrozenAtSeq)
			break
		}
	}

	// Kill g2 post-freeze!
	cl.setGroupAlive(g2, false)

	// Next step must Retarget to healthy g3 (TargetGen bumps 1 -> 2).
	done, err := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
	require.NoError(t, err)
	require.False(t, done)

	row, _ := cl.coord.Table().Partition(partID)
	require.NotNil(t, row.Migration)
	require.Equal(t, g3, row.Migration.TargetGroupID)
	require.Equal(t, uint64(2), row.Migration.TargetGen)
	require.True(t, row.Migration.FreezeSent)

	// Drive to completion (retarget snapshot S=3 -> frozen tail (3,6] -> publish -> activate -> reclaim).
	runMoveToCompletion(t, orch, cl.coord, partID, 20)

	row, _ = cl.coord.Table().Partition(partID)
	require.Nil(t, row.Migration)
	require.Equal(t, g3, row.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(2), row.OwnershipEpoch)
	require.True(t, row.OwnerActivated)

	// Verify ALL 6 writes (both snapshot S=3 and frozen tail 4..6) are on g3!
	cl.assertOwnerMatchesOracle(partID)
}

func TestControllerPartitionMovePostFreezeTargetDeathAbortAndUnfreeze(t *testing.T) {
	cl := newFakePartitionMoveCluster(t, 3, 3)
	groups := cl.kvGroupIDs()
	g1, g2 := groups[0], groups[1]
	partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

	// Disable retargeting (no alternate healthy group).
	cl.disableRetarget = true

	_, err := cl.Write(g1, partID, "before-abort", "v1")
	require.NoError(t, err)

	orch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{FreezeOnlyWhenZeroLag: true})
	ctx := context.Background()

	_, err = orch.StartMove(ctx, 1, partID, g2)
	require.NoError(t, err)

	// Advance until g1 is durably frozen.
	for {
		done, err := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
		require.NoError(t, err)
		require.False(t, done)
		st, err := cl.PartitionStatus(ctx, g1, PartStatusReq{GroupID: g1, PartitionID: partID})
		require.NoError(t, err)
		if st.Frozen {
			break
		}
	}

	// Kill g2 with no alternate group available -> AbortMigration (epoch 1 -> 2).
	cl.setGroupAlive(g2, false)
	done, err := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
	require.NoError(t, err)
	require.False(t, done)

	row, _ := cl.coord.Table().Partition(partID)
	require.NotNil(t, row.Migration)
	require.True(t, row.Migration.Aborting)
	require.Equal(t, uint32(0), row.Migration.TargetGroupID)
	require.Equal(t, g1, row.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(2), row.OwnershipEpoch)

	// Step A: Unfreeze(g1, ExpectedEpoch: 1, NewEpoch: 2).
	done, err = orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
	require.NoError(t, err)
	require.False(t, done)
	require.Equal(t, 1, cl.unfreezeCalls)

	// Simulate controller crash RIGHT between Unfreeze and CompleteAbort!
	recoveredOrch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{FreezeOnlyWhenZeroLag: true})
	done, err = recoveredOrch.StepPartitionMove(ctx, 2, cl.coord.Table(), partID)
	require.NoError(t, err)
	require.True(t, done)
	// Must NOT re-send Unfreeze; idempotently completes abort.
	require.Equal(t, 1, cl.unfreezeCalls)

	row, _ = cl.coord.Table().Partition(partID)
	require.Nil(t, row.Migration)
	require.Equal(t, g1, row.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(2), row.OwnershipEpoch)

	// g1 resumes serving writes cleanly at bumped epoch 2!
	_, err = cl.Write(g1, partID, "after-abort", "v2")
	require.NoError(t, err)
	cl.assertOwnerMatchesOracle(partID)
}

func TestControllerPartitionMoveDoubleRetargetABAFencesZombiePublish(t *testing.T) {
	cl := newFakePartitionMoveCluster(t, 3, 3)
	groups := cl.kvGroupIDs()
	g1, g2, g3 := groups[0], groups[1], groups[2]
	partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

	_, err := cl.Write(g1, partID, "aba-k1", "v1")
	require.NoError(t, err)

	orch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{
		FreezeOnlyWhenZeroLag: true,
		AllowFrozenRetarget:   true,
	})
	ctx := context.Background()

	_, err = orch.StartMove(ctx, 1, partID, g2)
	require.NoError(t, err)

	// Advance until g1 is frozen (Target=g2, TargetGen=1).
	for {
		done, err := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
		require.NoError(t, err)
		require.False(t, done)
		st, err := cl.PartitionStatus(ctx, g1, PartStatusReq{GroupID: g1, PartitionID: partID})
		require.NoError(t, err)
		if st.Frozen {
			break
		}
	}

	// Capture a stale PublishOwner command prepared under (Epoch=1, Target=g2, TargetGen=1).
	stalePublishCmd := Command{
		Type:                   CmdPartitionPublishOwner,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
	}

	// Retarget #1: g2 dies -> retarget to g3 (TargetGen=2).
	cl.setGroupAlive(g2, false)
	_, err = orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
	require.NoError(t, err)
	row, _ := cl.coord.Table().Partition(partID)
	require.Equal(t, g3, row.Migration.TargetGroupID)
	require.Equal(t, uint64(2), row.Migration.TargetGen)

	// Retarget #2 (ABA!): g2 recovers, g3 dies -> retarget BACK to g2 (TargetGen=3).
	cl.setGroupAlive(g2, true)
	cl.setGroupAlive(g3, false)
	_, err = orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
	require.NoError(t, err)
	row, _ = cl.coord.Table().Partition(partID)
	require.Equal(t, g2, row.Migration.TargetGroupID)
	require.Equal(t, uint64(3), row.Migration.TargetGen)

	// Stale zombie PublishOwner from TargetGen=1 MUST fail closed even though
	// OwnershipEpoch==1 and TargetGroupID==g2 match again!
	_, err = cl.coord.Propose(ctx, stalePublishCmd)
	require.ErrorIs(t, err, ErrInvalidCommand)

	// Current orchestrator using TargetGen=3 completes cleanly.
	runMoveToCompletion(t, orch, cl.coord, partID, 20)
	row, _ = cl.coord.Table().Partition(partID)
	require.Nil(t, row.Migration)
	require.Equal(t, g2, row.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(2), row.OwnershipEpoch)
	cl.assertOwnerMatchesOracle(partID)
}

func TestControllerPartitionMovePostPublishDeadDestRollbackRecovery(t *testing.T) {
	cl := newFakePartitionMoveCluster(t, 3, 3)
	groups := cl.kvGroupIDs()
	g1, g2 := groups[0], groups[1]
	partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

	for i := 1; i <= 4; i++ {
		_, err := cl.Write(g1, partID, fmt.Sprintf("rec-%d", i), fmt.Sprintf("val-%d", i))
		require.NoError(t, err)
	}

	orch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{FreezeOnlyWhenZeroLag: true})
	ctx := context.Background()

	_, err := orch.StartMove(ctx, 1, partID, g2)
	require.NoError(t, err)

	// Advance right up to Step 5 PublishOwner (Owner=g2, Epoch=2, OwnerActivated=false).
	for {
		done, err := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
		require.NoError(t, err)
		require.False(t, done)
		row, _ := cl.coord.Table().Partition(partID)
		if row.OwnerGroupID == g2 && !row.OwnerActivated {
			break
		}
	}

	// Verify SafeReclaim: g1 has NOT been reclaimed yet and still holds frozen state at Epoch 1!
	require.Equal(t, 0, cl.reclaimCalls)
	stG1, err := cl.PartitionStatus(ctx, g1, PartStatusReq{GroupID: g1, PartitionID: partID})
	require.NoError(t, err)
	require.True(t, stG1.Frozen)
	require.False(t, stG1.Reclaimed)
	require.Equal(t, partition.OwnershipEpoch(1), stG1.LocalEpoch)

	// Published destination g2 dies BEFORE Step 6 Activate!
	cl.setGroupAlive(g2, false)

	// Step A: RecoverDeadDest rolls ownership back to g1 at Epoch 3 (oldEpoch+2) with Aborting=true.
	done, err := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
	require.NoError(t, err)
	require.False(t, done)

	row, _ := cl.coord.Table().Partition(partID)
	require.Equal(t, g1, row.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(3), row.OwnershipEpoch)
	require.True(t, row.OwnerActivated)
	require.NotNil(t, row.Migration)
	require.True(t, row.Migration.Aborting)

	// Step B + C: Orchestrator queries g1 status (LocalEpoch=1 != 3-1=2!) and
	// sends Unfreeze(g1, ExpectedEpoch: 1, NewEpoch: 3) -> CompleteAbort.
	runMoveToCompletion(t, orch, cl.coord, partID, 10)

	row, _ = cl.coord.Table().Partition(partID)
	require.Nil(t, row.Migration)
	require.Equal(t, g1, row.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(3), row.OwnershipEpoch)

	// Even if dead g2 later reconnects, a stale ActivatePartition(Epoch=2) is fenced!
	cl.setGroupAlive(g2, true)
	actResp, err := cl.ActivatePartition(ctx, g2, PartActivateReq{
		GroupID:     g2,
		PartitionID: partID,
		Epoch:       2,
		ExpectedSeq: 4,
	})
	require.NoError(t, err)
	require.ErrorIs(t, actResp.Err.Err(), ErrPartStaleEpoch)

	// g1 serves new writes cleanly at Epoch 3 with zero data loss and zero wedge!
	_, err = cl.Write(g1, partID, "after-recover", "v5")
	require.NoError(t, err)
	cl.assertOwnerMatchesOracle(partID)
}

func TestControllerPartitionMoveMultiHopBounceBack(t *testing.T) {
	cl := newFakePartitionMoveCluster(t, 3, 3)
	groups := cl.kvGroupIDs()
	g1, g2 := groups[0], groups[1]
	partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

	orch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{FreezeOnlyWhenZeroLag: true})
	ctx := context.Background()

	// Epoch 1 writes on g1.
	_, err := cl.Write(g1, partID, "hop1", "g1-e1")
	require.NoError(t, err)
	_, err = cl.Write(g1, partID, "shared", "from-g1-e1")
	require.NoError(t, err)

	// Hop 1: g1 -> g2 (epoch 1 -> 2), reclaiming g1.
	_, err = orch.StartMove(ctx, 1, partID, g2)
	require.NoError(t, err)
	runMoveToCompletion(t, orch, cl.coord, partID, 20)

	row, _ := cl.coord.Table().Partition(partID)
	require.Equal(t, g2, row.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(2), row.OwnershipEpoch)
	cl.assertOwnerMatchesOracle(partID)

	// Epoch 2 writes on g2.
	_, err = cl.Write(g2, partID, "hop2", "g2-e2")
	require.NoError(t, err)
	_, err = cl.Write(g2, partID, "shared", "from-g2-e2")
	require.NoError(t, err)

	// Hop 2 (bounce-back): g2 -> g1 (epoch 2 -> 3), re-adopting previously reclaimed g1!
	_, err = orch.StartMove(ctx, 1, partID, g1)
	require.NoError(t, err)
	runMoveToCompletion(t, orch, cl.coord, partID, 20)

	row, _ = cl.coord.Table().Partition(partID)
	require.Nil(t, row.Migration)
	require.Equal(t, g1, row.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(3), row.OwnershipEpoch)
	require.True(t, row.OwnerActivated)

	// Epoch 3 writes on g1 continue strictly monotonic PartitionSeq!
	seq, err := cl.Write(g1, partID, "hop3", "g1-e3")
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(5), seq)
	cl.assertOwnerMatchesOracle(partID)
}

func TestControllerPartitionMoveEmptyPartitionAndStepAllPartitions(t *testing.T) {
	cl := newFakePartitionMoveCluster(t, 3, 6)
	groups := cl.kvGroupIDs()
	g1, g2, g3 := groups[0], groups[1], groups[2]

	g1Parts := cl.coord.Table().PartitionsForGroup(g1)
	require.GreaterOrEqual(t, len(g1Parts), 2)
	emptyPart := g1Parts[0].PartitionID
	busyPart := g1Parts[1].PartitionID

	// Leave emptyPart at 0 writes; write 3 ops to busyPart.
	for i := 1; i <= 3; i++ {
		_, err := cl.Write(g1, busyPart, fmt.Sprintf("k%d", i), fmt.Sprintf("v%d", i))
		require.NoError(t, err)
	}

	orch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{})
	ctx := context.Background()

	_, err := orch.StartMove(ctx, 1, emptyPart, g2)
	require.NoError(t, err)
	_, err = orch.StartMove(ctx, 1, busyPart, g3)
	require.NoError(t, err)

	// Drive both migrations concurrently via StepAllPartitions.
	for i := 0; i < 20; i++ {
		require.NoError(t, orch.StepAllPartitions(ctx, 1, cl.coord.Table()))
		r1, _ := cl.coord.Table().Partition(emptyPart)
		r2, _ := cl.coord.Table().Partition(busyPart)
		if r1.Migration == nil && r2.Migration == nil {
			break
		}
	}

	r1, _ := cl.coord.Table().Partition(emptyPart)
	r2, _ := cl.coord.Table().Partition(busyPart)
	require.Nil(t, r1.Migration)
	require.Nil(t, r2.Migration)
	require.Equal(t, g2, r1.OwnerGroupID)
	require.Equal(t, g3, r2.OwnerGroupID)
	cl.assertOwnerMatchesOracle(emptyPart)
	cl.assertOwnerMatchesOracle(busyPart)
}

func TestValidateTailBatchesRejectsGapsAndUncommittedTail(t *testing.T) {
	// Contiguous valid batches: (5, 8] <= maxSeq 10.
	last, err := validateTailBatches(5, 10, []PartTailBatch{
		{FirstSeq: 6, BatchCount: 2},
		{FirstSeq: 8, BatchCount: 1},
	})
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(8), last)

	// Sequence gap: afterSeq=5, FirstSeq=7.
	_, err = validateTailBatches(5, 10, []PartTailBatch{
		{FirstSeq: 7, BatchCount: 1},
	})
	require.ErrorIs(t, err, ErrPartSeqGap)
	require.ErrorIs(t, err, partition.ErrNonContiguousSeq)

	// Uncommitted tail exceeding source CommittedSeq/FrozenAtSeq (BugStreamUncommittedTail).
	_, err = validateTailBatches(5, 7, []PartTailBatch{
		{FirstSeq: 6, BatchCount: 3}, // lastSeq=8 > maxSeq=7
	})
	require.ErrorIs(t, err, ErrPartSeqGap)

	// Zero batch count rejected.
	_, err = validateTailBatches(5, 10, []PartTailBatch{
		{FirstSeq: 6, BatchCount: 0},
	})
	require.ErrorIs(t, err, ErrPartSeqGap)
}

func TestControllerPartitionMoveStep6FencesWritesBeforeAckActivated(t *testing.T) {
	t.Run("crash_between_activate_and_ack_recovers_cleanly", func(t *testing.T) {
		cl := newFakePartitionMoveCluster(t, 3, 3)
		groups := cl.kvGroupIDs()
		g1, g2 := groups[0], groups[1]
		partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

		_, err := cl.Write(g1, partID, "k1", "v1")
		require.NoError(t, err)

		orch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{FreezeOnlyWhenZeroLag: true})
		_, err = orch.StartMove(context.Background(), 1, partID, g2)
		require.NoError(t, err)

		// Advance to Step 5 PublishOwner (Owner=g2, Epoch=2, OwnerActivated=false).
		for {
			done, err := orch.StepPartitionMove(context.Background(), 1, cl.coord.Table(), partID)
			require.NoError(t, err)
			require.False(t, done)
			row, _ := cl.coord.Table().Partition(partID)
			if row.OwnerGroupID == g2 && !row.OwnerActivated {
				break
			}
		}

		// Simulate controller crash right after ActivatePartition succeeds and
		// before CmdPartitionAckActivated can be proposed.
		stepCtx, cancel := context.WithCancel(context.Background())
		cl.onAfterActivate = cancel
		_, err = orch.StepPartitionMove(stepCtx, 1, cl.coord.Table(), partID)
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, 1, cl.activateCalls)

		row, _ := cl.coord.Table().Partition(partID)
		require.Equal(t, g2, row.OwnerGroupID)
		require.False(t, row.OwnerActivated)

		// Hard-fencing contract: even though g2 received ActivatePartition,
		// writes and reads on g2 MUST be rejected while OwnerActivated == false!
		_, werr := cl.Write(g2, partID, "premature", "must-fail")
		require.ErrorIs(t, werr, ErrPartStaleEpoch)
		_, _, rerr := cl.Read(g2, partID, "k1")
		require.ErrorIs(t, rerr, ErrPartStaleEpoch)

		// Fresh recovered orchestrator commits CmdPartitionAckActivated without
		// re-sending ActivatePartition, and g2 then serves writes cleanly.
		recoveredOrch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{FreezeOnlyWhenZeroLag: true})
		done, err := recoveredOrch.StepPartitionMove(context.Background(), 2, cl.coord.Table(), partID)
		require.NoError(t, err)
		require.False(t, done)
		require.Equal(t, 1, cl.activateCalls)

		row, _ = cl.coord.Table().Partition(partID)
		require.True(t, row.OwnerActivated)
		_, err = cl.Write(g2, partID, "post-ack", "ok")
		require.NoError(t, err)

		runMoveToCompletion(t, recoveredOrch, cl.coord, partID, 10)
		cl.assertOwnerMatchesOracle(partID)
	})

	t.Run("target_dies_between_activate_and_ack_rolls_back_without_data_loss", func(t *testing.T) {
		cl := newFakePartitionMoveCluster(t, 3, 3)
		groups := cl.kvGroupIDs()
		g1, g2 := groups[0], groups[1]
		partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

		_, err := cl.Write(g1, partID, "k1", "v1")
		require.NoError(t, err)

		orch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{FreezeOnlyWhenZeroLag: true})
		_, err = orch.StartMove(context.Background(), 1, partID, g2)
		require.NoError(t, err)

		for {
			done, err := orch.StepPartitionMove(context.Background(), 1, cl.coord.Table(), partID)
			require.NoError(t, err)
			require.False(t, done)
			row, _ := cl.coord.Table().Partition(partID)
			if row.OwnerGroupID == g2 && !row.OwnerActivated {
				break
			}
		}

		// Crash controller between ActivatePartition and CmdPartitionAckActivated.
		stepCtx, cancel := context.WithCancel(context.Background())
		cl.onAfterActivate = cancel
		_, err = orch.StepPartitionMove(stepCtx, 1, cl.coord.Table(), partID)
		require.ErrorIs(t, err, context.Canceled)

		// Attempted write on unacknowledged g2 fails; g2 then dies before AckActivated.
		_, werr := cl.Write(g2, partID, "blocked", "nope")
		require.ErrorIs(t, werr, ErrPartStaleEpoch)
		cl.setGroupAlive(g2, false)

		// RecoverDeadDest safely rolls back to g1 at epoch 3 with zero lost writes.
		recoveredOrch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{FreezeOnlyWhenZeroLag: true})
		runMoveToCompletion(t, recoveredOrch, cl.coord, partID, 10)
		row, _ := cl.coord.Table().Partition(partID)
		require.Equal(t, g1, row.OwnerGroupID)
		require.Equal(t, partition.OwnershipEpoch(3), row.OwnershipEpoch)
		_, err = cl.Write(g1, partID, "k2", "v2")
		require.NoError(t, err)
		cl.assertOwnerMatchesOracle(partID)
	})
}

func TestControllerPartitionMoveStep6RejectsStaleTargetDurableSeqAndSnapEpoch(t *testing.T) {
	cl := newFakePartitionMoveCluster(t, 3, 3)
	groups := cl.kvGroupIDs()
	g1, g2 := groups[0], groups[1]
	partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

	for i := 1; i <= 3; i++ {
		_, err := cl.Write(g1, partID, fmt.Sprintf("k%d", i), fmt.Sprintf("v%d", i))
		require.NoError(t, err)
	}

	orch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{FreezeOnlyWhenZeroLag: true})
	ctx := context.Background()
	_, err := orch.StartMove(ctx, 1, partID, g2)
	require.NoError(t, err)

	// Advance to Step 5 PublishOwner (Owner=g2, Epoch=2, OwnerActivated=false).
	for {
		done, err := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
		require.NoError(t, err)
		require.False(t, done)
		row, _ := cl.coord.Table().Partition(partID)
		if row.OwnerGroupID == g2 && !row.OwnerActivated {
			break
		}
	}

	// Simulate corrupt/regressed DurableSeq on g2 (< durable CP FrozenAtSeq 3):
	// target MUST NOT activate, and P1-2 rolls back cleanly via RecoverDeadDest!
	cl.mu.Lock()
	cl.parts[g2][partID].durableSeq = 1
	cl.mu.Unlock()

	done, err := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
	require.NoError(t, err)
	require.False(t, done)
	require.Equal(t, 0, cl.activateCalls, "must never activate destination missing frozen writes")

	row, _ := cl.coord.Table().Partition(partID)
	require.Equal(t, g1, row.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(3), row.OwnershipEpoch)
	require.NotNil(t, row.Migration)
	require.True(t, row.Migration.Aborting)

	runMoveToCompletion(t, orch, cl.coord, partID, 10)
	cl.assertOwnerMatchesOracle(partID)

	// targetNeedsSnapshot must also treat SnapEpoch==0 as needing a fresh snapshot.
	require.True(t, targetNeedsSnapshot(PartStatusResp{SnapInstalled: true, SnapEpoch: 0}, false, 1))
	require.False(t, targetNeedsSnapshot(PartStatusResp{SnapInstalled: true, SnapEpoch: 1}, false, 1))
}

func TestControllerPartitionMoveCancelPreFreezeWALCompactionFallback(t *testing.T) {
	cl := newFakePartitionMoveCluster(t, 3, 3)
	groups := cl.kvGroupIDs()
	g1, g2 := groups[0], groups[1]
	partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

	_, err := cl.Write(g1, partID, "k1", "v1")
	require.NoError(t, err)
	_, err = cl.Write(g1, partID, "k2", "v2")
	require.NoError(t, err)

	orch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{FreezeOnlyWhenZeroLag: true})
	ctx := context.Background()

	// Attempt 1 (Epoch 1): install snapshot on g2 at S=2, then g2 dies pre-freeze.
	_, err = orch.StartMove(ctx, 1, partID, g2)
	require.NoError(t, err)
	done, err := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
	require.NoError(t, err)
	require.False(t, done)

	cl.setGroupAlive(g2, false)
	done, err = orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
	require.NoError(t, err)
	require.True(t, done)

	// g1 takes more writes and compacts its WAL past S=2!
	for i := 3; i <= 6; i++ {
		_, err := cl.Write(g1, partID, fmt.Sprintf("k%d", i), fmt.Sprintf("v%d", i))
		require.NoError(t, err)
	}
	cl.mu.Lock()
	cl.compactedThrough[g1] = map[partition.PartitionID]partition.PartitionSeq{partID: 5}
	cl.mu.Unlock()

	// g2 recovers still holding stale snapshot (Epoch=1, DurableSeq=2).
	// Attempt 2 at SAME Epoch 1 hits ErrNeedCatchup on FetchTail and MUST fall
	// back to a fresh snapshot transfer instead of wedging!
	cl.setGroupAlive(g2, true)
	_, err = orch.StartMove(ctx, 1, partID, g2)
	require.NoError(t, err)
	runMoveToCompletion(t, orch, cl.coord, partID, 20)

	row, _ := cl.coord.Table().Partition(partID)
	require.Nil(t, row.Migration)
	require.Equal(t, g2, row.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(2), row.OwnershipEpoch)
	cl.assertOwnerMatchesOracle(partID)
}

type faultySnapTransport struct {
	PartitionMoveTransport
	readResp PartSnapReadResp
}

func (f faultySnapTransport) ReadSnapshotChunk(_ context.Context, _ uint32, _ PartSnapReadReq) (PartSnapReadResp, error) {
	return f.readResp, nil
}

func TestControllerPartitionMoveTransferSnapshotProgressGuards(t *testing.T) {
	cl := newFakePartitionMoveCluster(t, 2, 2)
	groups := cl.kvGroupIDs()
	g1, g2 := groups[0], groups[1]
	partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

	t.Run("zero_snap_id_with_done_false_rejected", func(t *testing.T) {
		orch := NewPartitionMoveOrchestrator(cl.coord, faultySnapTransport{
			PartitionMoveTransport: cl,
			readResp: PartSnapReadResp{
				SnapID:         0,
				SnapSeq:        1,
				OwnershipEpoch: 1,
				Entries:        []PartSnapEntry{{Key: []byte("k"), Value: []byte("v")}},
				NextCursor:     []byte{1},
				Done:           false,
			},
		}, cl, PartitionMoveConfig{})
		err := orch.transferSnapshot(context.Background(), g1, g2, partID, 1, 1)
		require.ErrorIs(t, err, ErrInvalidMessage)
	})

	t.Run("empty_cursor_with_nonempty_entries_and_done_false_rejected", func(t *testing.T) {
		orch := NewPartitionMoveOrchestrator(cl.coord, faultySnapTransport{
			PartitionMoveTransport: cl,
			readResp: PartSnapReadResp{
				SnapID:         7,
				SnapSeq:        1,
				OwnershipEpoch: 1,
				Entries:        []PartSnapEntry{{Key: []byte("k"), Value: []byte("v")}},
				NextCursor:     nil,
				Done:           false,
			},
		}, cl, PartitionMoveConfig{})
		err := orch.transferSnapshot(context.Background(), g1, g2, partID, 1, 1)
		require.ErrorIs(t, err, ErrCatchupStalled)
	})
}

// setupRecoverDeadDestWithHealedStaleActiveG2 drives G1 -> G2 through
// ActivatePartition (so G2 holds Active=true, LocalEpoch=2), crashes before
// AckActivated, kills G2, rolls back via RecoverDeadDest to G1 at epoch 3,
// commits additional writes on G1, and heals G2 still holding stale
// Active=true, LocalEpoch=2.
func setupRecoverDeadDestWithHealedStaleActiveG2(t *testing.T) (cl *fakePartitionMoveCluster, partID partition.PartitionID, g1, g2, g3 uint32) {
	t.Helper()
	cl = newFakePartitionMoveCluster(t, 3, 3)
	groups := cl.kvGroupIDs()
	g1, g2, g3 = groups[0], groups[1], groups[2]
	partID = cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

	_, err := cl.Write(g1, partID, "k1", "v1")
	require.NoError(t, err)

	orch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{FreezeOnlyWhenZeroLag: true})
	ctx := context.Background()
	_, err = orch.StartMove(ctx, 1, partID, g2)
	require.NoError(t, err)

	for {
		done, err := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
		require.NoError(t, err)
		require.False(t, done)
		row, _ := cl.coord.Table().Partition(partID)
		if row.OwnerGroupID == g2 && !row.OwnerActivated {
			break
		}
	}

	// Crash right after ActivatePartition succeeds on G2 (before AckActivated).
	stepCtx, cancel := context.WithCancel(ctx)
	cl.onAfterActivate = cancel
	_, err = orch.StepPartitionMove(stepCtx, 1, cl.coord.Table(), partID)
	require.ErrorIs(t, err, context.Canceled)

	// G2 dies before AckActivated -> RecoverDeadDest rolls back to G1 at epoch 3.
	cl.setGroupAlive(g2, false)
	recoveredOrch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{FreezeOnlyWhenZeroLag: true})
	runMoveToCompletion(t, recoveredOrch, cl.coord, partID, 10)

	row, _ := cl.coord.Table().Partition(partID)
	require.Equal(t, g1, row.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(3), row.OwnershipEpoch)
	require.Nil(t, row.Migration)

	// Commit new writes on G1 at epoch 3, then heal G2 still holding stale Active=true, LocalEpoch=2.
	_, err = cl.Write(g1, partID, "k2", "v2")
	require.NoError(t, err)
	_, err = cl.Write(g1, partID, "k3", "v3")
	require.NoError(t, err)
	cl.setGroupAlive(g2, true)

	stG2, err := cl.PartitionStatus(ctx, g2, PartStatusReq{GroupID: g2, PartitionID: partID})
	require.NoError(t, err)
	require.True(t, stG2.Active)
	require.Equal(t, partition.OwnershipEpoch(2), stG2.LocalEpoch)
	return cl, partID, g1, g2, g3
}

func TestControllerPartitionMoveReclaimsHealedStaleActiveTargetAfterRecoverDeadDest(t *testing.T) {
	t.Run("fresh_start_move_to_healed_g2", func(t *testing.T) {
		cl, partID, g1, g2, _ := setupRecoverDeadDestWithHealedStaleActiveG2(t)
		orch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{FreezeOnlyWhenZeroLag: true})
		ctx := context.Background()

		_, err := orch.StartMove(ctx, 2, partID, g2)
		require.NoError(t, err)

		// First step in stepPreFreeze reclaims stale G2 (epoch 2 < 3) instead of wedging.
		reclaimsBefore := cl.reclaimCalls
		done, err := orch.StepPartitionMove(ctx, 2, cl.coord.Table(), partID)
		require.NoError(t, err)
		require.False(t, done)
		require.Equal(t, reclaimsBefore+1, cl.reclaimCalls)

		stG2, err := cl.PartitionStatus(ctx, g2, PartStatusReq{GroupID: g2, PartitionID: partID})
		require.NoError(t, err)
		require.True(t, stG2.Reclaimed)
		require.False(t, stG2.Active)

		runMoveToCompletion(t, orch, cl.coord, partID, 20)
		row, _ := cl.coord.Table().Partition(partID)
		require.Nil(t, row.Migration)
		require.Equal(t, g2, row.OwnerGroupID)
		require.Equal(t, partition.OwnershipEpoch(4), row.OwnershipEpoch)
		require.True(t, row.OwnerActivated)

		_, err = cl.Write(g2, partID, "k4", "v4")
		require.NoError(t, err)
		cl.assertOwnerMatchesOracle(partID)
		// G1 was reclaimed cleanly after G2 activated.
		_, _, rerr := cl.Read(g1, partID, "k1")
		require.ErrorIs(t, rerr, ErrPartReclaimed)
	})

	t.Run("post_freeze_retarget_to_healed_g2", func(t *testing.T) {
		cl, partID, g1, g2, g3 := setupRecoverDeadDestWithHealedStaleActiveG2(t)
		orch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{
			FreezeOnlyWhenZeroLag: true,
			AllowFrozenRetarget:   true,
		})
		ctx := context.Background()

		// Start G1 -> G3 at epoch 3 (TargetGen=2) and advance until G1 is durably frozen.
		_, err := orch.StartMove(ctx, 2, partID, g3)
		require.NoError(t, err)
		for {
			done, err := orch.StepPartitionMove(ctx, 2, cl.coord.Table(), partID)
			require.NoError(t, err)
			require.False(t, done)
			st, err := cl.PartitionStatus(ctx, g1, PartStatusReq{GroupID: g1, PartitionID: partID})
			require.NoError(t, err)
			if st.Frozen {
				break
			}
		}

		// Kill G3 post-freeze -> Retarget picks healed G2 (still Active=true, LocalEpoch=2), TargetGen=3!
		cl.setGroupAlive(g3, false)
		done, err := orch.StepPartitionMove(ctx, 2, cl.coord.Table(), partID)
		require.NoError(t, err)
		require.False(t, done)
		row, _ := cl.coord.Table().Partition(partID)
		require.NotNil(t, row.Migration)
		require.Equal(t, g2, row.Migration.TargetGroupID)
		require.Equal(t, uint64(3), row.Migration.TargetGen)

		// Next step in stepPostFreeze reclaims stale G2 (epoch 2 < 3) instead of wedging frozen G1!
		reclaimsBefore := cl.reclaimCalls
		done, err = orch.StepPartitionMove(ctx, 2, cl.coord.Table(), partID)
		require.NoError(t, err)
		require.False(t, done)
		require.Equal(t, reclaimsBefore+1, cl.reclaimCalls)

		runMoveToCompletion(t, orch, cl.coord, partID, 20)
		row, _ = cl.coord.Table().Partition(partID)
		require.Nil(t, row.Migration)
		require.Equal(t, g2, row.OwnerGroupID)
		require.Equal(t, partition.OwnershipEpoch(4), row.OwnershipEpoch)
		require.True(t, row.OwnerActivated)

		_, err = cl.Write(g2, partID, "k4", "v4")
		require.NoError(t, err)
		cl.assertOwnerMatchesOracle(partID)
	})

	t.Run("target_at_current_or_future_epoch_still_fails_closed", func(t *testing.T) {
		cl := newFakePartitionMoveCluster(t, 3, 3)
		groups := cl.kvGroupIDs()
		g1, g2 := groups[0], groups[1]
		partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

		orch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{FreezeOnlyWhenZeroLag: true})
		ctx := context.Background()
		_, err := orch.StartMove(ctx, 1, partID, g2)
		require.NoError(t, err)

		// Corrupt G2 to report Active=true at LocalEpoch == CP epoch (1).
		cl.mu.Lock()
		ps := cl.getOrCreatePartLocked(g2, partID)
		ps.active = true
		ps.localEpoch = 1
		cl.mu.Unlock()

		_, err = orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
		require.ErrorIs(t, err, ErrPartStaleEpoch)
		require.Equal(t, 0, cl.reclaimCalls, "must never reclaim target at >= CP epoch")
	})
}

func TestControllerPartitionMoveStep6FutureEpochAndReclaimedGuards(t *testing.T) {
	cl := newFakePartitionMoveCluster(t, 3, 3)
	groups := cl.kvGroupIDs()
	g1, g2 := groups[0], groups[1]
	partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

	_, err := cl.Write(g1, partID, "k1", "v1")
	require.NoError(t, err)

	orch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{FreezeOnlyWhenZeroLag: true})
	ctx := context.Background()
	_, err = orch.StartMove(ctx, 1, partID, g2)
	require.NoError(t, err)

	for {
		done, err := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
		require.NoError(t, err)
		require.False(t, done)
		row, _ := cl.coord.Table().Partition(partID)
		if row.OwnerGroupID == g2 && !row.OwnerActivated {
			break
		}
	}

	// Future epoch on target fails fast with ErrPartFutureEpoch.
	cl.mu.Lock()
	cl.parts[g2][partID].localEpoch = 5
	cl.mu.Unlock()

	_, err = orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
	require.ErrorIs(t, err, ErrPartFutureEpoch)
	require.Equal(t, 0, cl.activateCalls)

	// Corrupt state Active=true && Reclaimed=true at exact CP epoch (2) must NOT
	// propose CmdPartitionAckActivated; P1-2 rolls back cleanly via RecoverDeadDest.
	cl.mu.Lock()
	cl.parts[g2][partID].localEpoch = 2
	cl.parts[g2][partID].active = true
	cl.parts[g2][partID].reclaimed = true
	cl.mu.Unlock()

	done, err := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
	require.NoError(t, err)
	require.False(t, done)
	require.Equal(t, 0, cl.activateCalls)
	row, _ := cl.coord.Table().Partition(partID)
	require.Equal(t, g1, row.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(3), row.OwnershipEpoch)
	require.True(t, row.Migration.Aborting)
}

// P1-1 regression: Source is down for 1 tick in Step 6 while a late snapshot
// chunk at a lower seq arrived on target. Because Step 6 uses durable CP
// PartitionMigration.FrozenAtSeq (NEVER falling back to target DurableSeq),
// target MUST NOT activate at the lower seq; once source recovers, rollback via
// RecoverDeadDest preserves every committed write.
func TestControllerPartitionMoveStep6SourceDownLateSnapshotDoesNotActivate(t *testing.T) {
	cl := newFakePartitionMoveCluster(t, 3, 3)
	groups := cl.kvGroupIDs()
	g1, g2 := groups[0], groups[1]
	partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

	for i := 1; i <= 5; i++ {
		_, err := cl.Write(g1, partID, fmt.Sprintf("k%d", i), fmt.Sprintf("v%d", i))
		require.NoError(t, err)
	}

	orch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{FreezeOnlyWhenZeroLag: true})
	ctx := context.Background()
	_, err := orch.StartMove(ctx, 1, partID, g2)
	require.NoError(t, err)

	// Advance to Step 5 PublishOwner (Owner=g2, Epoch=2, OwnerActivated=false, FrozenAtSeq=5).
	for {
		done, err := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
		require.NoError(t, err)
		require.False(t, done)
		row, _ := cl.coord.Table().Partition(partID)
		if row.OwnerGroupID == g2 && !row.OwnerActivated {
			require.Equal(t, partition.PartitionSeq(5), row.Migration.FrozenAtSeq)
			break
		}
	}

	// Simulate: (1) source G1 temporarily down for 1 tick AND (2) a late snapshot
	// chunk at a lower seq (2 < FrozenAtSeq=5) overwrote G2's staged copy!
	cl.setGroupAlive(g1, false)
	cl.mu.Lock()
	cl.parts[g2][partID].durableSeq = 2
	cl.parts[g2][partID].kv = map[string]string{"k1": "v1", "k2": "v2"}
	cl.mu.Unlock()

	// Tick 1: G1 is down; Step 6 MUST NOT fall back to G2's DurableSeq=2!
	// It detects invalidCopy (2 != durable CP FrozenAtSeq 5) and waits for G1 to
	// recover so RecoverDeadDest can roll back safely.
	_, err = orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
	require.ErrorIs(t, err, ErrPeerUnavailable)
	require.Equal(t, 0, cl.activateCalls, "target must NEVER activate at lower seq when source is down")
	row, _ := cl.coord.Table().Partition(partID)
	require.False(t, row.OwnerActivated)

	// Tick 2: G1 comes back alive -> RecoverDeadDest rolls back to G1 at epoch 3,
	// unfreezes G1, and completes abort with ALL 5 writes intact!
	cl.setGroupAlive(g1, true)
	runMoveToCompletion(t, orch, cl.coord, partID, 10)
	row, _ = cl.coord.Table().Partition(partID)
	require.Nil(t, row.Migration)
	require.Equal(t, g1, row.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(3), row.OwnershipEpoch)
	cl.assertOwnerMatchesOracle(partID)
}

// P1-2 regression: Alive published target that lost its partition copy (returns
// ErrPartNotFound) rolls back cleanly via RecoverDeadDest instead of wedging.
func TestControllerPartitionMoveStep6AliveTargetLostCopyRollsBack(t *testing.T) {
	cl := newFakePartitionMoveCluster(t, 3, 3)
	groups := cl.kvGroupIDs()
	g1, g2 := groups[0], groups[1]
	partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

	for i := 1; i <= 3; i++ {
		_, err := cl.Write(g1, partID, fmt.Sprintf("k%d", i), fmt.Sprintf("v%d", i))
		require.NoError(t, err)
	}

	orch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{FreezeOnlyWhenZeroLag: true})
	ctx := context.Background()
	_, err := orch.StartMove(ctx, 1, partID, g2)
	require.NoError(t, err)

	for {
		done, err := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
		require.NoError(t, err)
		require.False(t, done)
		row, _ := cl.coord.Table().Partition(partID)
		if row.OwnerGroupID == g2 && !row.OwnerActivated {
			break
		}
	}

	// G2 remains alive, but completely lost its local copy of partID!
	cl.mu.Lock()
	delete(cl.parts[g2], partID)
	cl.mu.Unlock()

	runMoveToCompletion(t, orch, cl.coord, partID, 10)
	require.Equal(t, 0, cl.activateCalls)
	row, _ := cl.coord.Table().Partition(partID)
	require.Nil(t, row.Migration)
	require.Equal(t, g1, row.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(3), row.OwnershipEpoch)
	_, err = cl.Write(g1, partID, "after-rollback", "ok")
	require.NoError(t, err)
	cl.assertOwnerMatchesOracle(partID)
}

// P2-6 & P2-8 regression: StartMove(G1->G2, gen=1) -> CancelPreFreeze ->
// StartMove(G1->G2, gen=2) fences stale gen=1 MarkFreezeSent/PublishOwner, and
// delayed ReclaimPartition with mismatched ExpectedLocalEpoch/ExpectedSnapEpoch
// cannot wipe a fresh staging copy.
func TestControllerPartitionMoveCancelPreFreezeSameTargetFencesStaleGenAndReclaim(t *testing.T) {
	cl := newFakePartitionMoveCluster(t, 3, 3)
	groups := cl.kvGroupIDs()
	g1, g2 := groups[0], groups[1]
	partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

	_, err := cl.Write(g1, partID, "k1", "v1")
	require.NoError(t, err)

	orch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{FreezeOnlyWhenZeroLag: true})
	ctx := context.Background()

	// Attempt 1: G1 -> G2 gets TargetGen=1.
	_, err = orch.StartMove(ctx, 1, partID, g2)
	require.NoError(t, err)
	row, _ := cl.coord.Table().Partition(partID)
	require.Equal(t, uint64(1), row.Migration.TargetGen)

	// Target dies pre-freeze -> CancelPreFreeze.
	cl.setGroupAlive(g2, false)
	done, err := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
	require.NoError(t, err)
	require.True(t, done)

	// Target heals -> Attempt 2 to SAME target G2 gets strictly larger TargetGen=2!
	cl.setGroupAlive(g2, true)
	_, err = orch.StartMove(ctx, 1, partID, g2)
	require.NoError(t, err)
	row, _ = cl.coord.Table().Partition(partID)
	require.Equal(t, uint64(2), row.Migration.TargetGen)

	// Stale MarkFreezeSent(gen=1) MUST fail closed!
	_, err = cl.coord.Propose(ctx, Command{
		Type:                   CmdPartitionMarkFreezeSent,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	// Advance until FreezeSent=true (gen=2), then verify stale PublishOwner(gen=1) fails closed!
	for {
		done, err := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
		require.NoError(t, err)
		require.False(t, done)
		row, _ = cl.coord.Table().Partition(partID)
		if row.Migration != nil && row.Migration.FreezeSent {
			break
		}
	}
	_, err = cl.coord.Propose(ctx, Command{
		Type:                   CmdPartitionPublishOwner,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
		FrozenAtSeq:            1,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	// Delayed ReclaimPartition with mismatched ExpectedSnapEpoch cannot wipe G2's staged snapshot.
	recResp, err := cl.ReclaimPartition(ctx, g2, PartReclaimReq{
		GroupID:            g2,
		PartitionID:        partID,
		ReclaimBelowEpoch:  2,
		TargetGen:          1,
		ExpectedLocalEpoch: 0,
		ExpectedSnapEpoch:  99, // mismatched!
	})
	require.NoError(t, err)
	require.ErrorIs(t, recResp.Err.Err(), ErrPartStaleEpoch)

	// Current orchestrator using gen=2 finishes cleanly!
	runMoveToCompletion(t, orch, cl.coord, partID, 20)
	cl.assertOwnerMatchesOracle(partID)
}

// P2-16 regression: If former SrcGroupID dies permanently during Step 7 after
// OwnerActivated == true, Step 7 completes via CmdPartitionCompleteMigration so
// future moves are never blocked; if former Src later heals and is targeted,
// reclaimStaleTarget cleans it up safely before snapshot install.
func TestControllerPartitionMoveStep7DeadSourceCompletesAndHealedReclaimsLater(t *testing.T) {
	cl := newFakePartitionMoveCluster(t, 3, 3)
	groups := cl.kvGroupIDs()
	g1, g2, g3 := groups[0], groups[1], groups[2]
	partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

	_, err := cl.Write(g1, partID, "k1", "v1")
	require.NoError(t, err)

	orch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{FreezeOnlyWhenZeroLag: true})
	ctx := context.Background()
	_, err = orch.StartMove(ctx, 1, partID, g2)
	require.NoError(t, err)

	// Advance until Step 6 OwnerActivated == true (before Step 7 Reclaim).
	for {
		done, err := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
		require.NoError(t, err)
		require.False(t, done)
		row, _ := cl.coord.Table().Partition(partID)
		if row.OwnerGroupID == g2 && row.OwnerActivated {
			break
		}
	}

	// Former source G1 dies permanently before Step 7 reclaim!
	cl.setGroupAlive(g1, false)
	done, err := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
	require.NoError(t, err)
	require.True(t, done, "dead former source in Step 7 must not block CompleteMigration")
	require.Equal(t, 0, cl.reclaimCalls)

	row, _ := cl.coord.Table().Partition(partID)
	require.Nil(t, row.Migration)
	require.Equal(t, g2, row.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(2), row.OwnershipEpoch)

	// Subsequent move G2 -> G3 proceeds unblocked while G1 is still dead!
	_, err = cl.Write(g2, partID, "k2", "v2")
	require.NoError(t, err)
	_, err = orch.StartMove(ctx, 1, partID, g3)
	require.NoError(t, err)
	runMoveToCompletion(t, orch, cl.coord, partID, 20)
	cl.assertOwnerMatchesOracle(partID)

	// Later G1 heals (still frozen at stale epoch 1) and is targeted (G3 -> G1):
	// reclaimStaleTarget cleans up stale G1 before snapshot install!
	cl.setGroupAlive(g1, true)
	_, err = cl.Write(g3, partID, "k3", "v3")
	require.NoError(t, err)
	_, err = orch.StartMove(ctx, 1, partID, g1)
	require.NoError(t, err)
	runMoveToCompletion(t, orch, cl.coord, partID, 20)

	row, _ = cl.coord.Table().Partition(partID)
	require.Nil(t, row.Migration)
	require.Equal(t, g1, row.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(4), row.OwnershipEpoch)
	cl.assertOwnerMatchesOracle(partID)
}

// P2-17 regression: Default config (AllowFrozenRetarget=false) prefers
// CmdPartitionAbortMigration over holding the source frozen across a cold
// snapshot transfer when Target dies post-freeze, while still retargeting when
// a replacement group already holds a warm snapshot at OwnershipEpoch.
func TestControllerPartitionMovePostFreezePrefersAbortOverColdRetarget(t *testing.T) {
	t.Run("cold_replacement_prefers_abort", func(t *testing.T) {
		cl := newFakePartitionMoveCluster(t, 3, 3)
		groups := cl.kvGroupIDs()
		g1, g2 := groups[0], groups[1]
		partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

		_, err := cl.Write(g1, partID, "k1", "v1")
		require.NoError(t, err)

		// Default AllowFrozenRetarget == false; g3 is alive and cold.
		orch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{FreezeOnlyWhenZeroLag: true})
		ctx := context.Background()
		_, err = orch.StartMove(ctx, 1, partID, g2)
		require.NoError(t, err)

		for {
			done, err := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
			require.NoError(t, err)
			require.False(t, done)
			st, err := cl.PartitionStatus(ctx, g1, PartStatusReq{GroupID: g1, PartitionID: partID})
			require.NoError(t, err)
			if st.Frozen {
				break
			}
		}

		// Kill g2 post-freeze; g3 is alive but has no warm snapshot -> must AbortMigration!
		cl.setGroupAlive(g2, false)
		done, err := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
		require.NoError(t, err)
		require.False(t, done)

		row, _ := cl.coord.Table().Partition(partID)
		require.NotNil(t, row.Migration)
		require.True(t, row.Migration.Aborting, "default config must prefer AbortMigration over cold frozen retarget")
		require.Equal(t, partition.OwnershipEpoch(2), row.OwnershipEpoch)

		runMoveToCompletion(t, orch, cl.coord, partID, 10)
		_, err = cl.Write(g1, partID, "k2", "v2")
		require.NoError(t, err)
		cl.assertOwnerMatchesOracle(partID)
	})

	t.Run("warm_replacement_retargets_under_default_config", func(t *testing.T) {
		cl := newFakePartitionMoveCluster(t, 3, 3)
		groups := cl.kvGroupIDs()
		g1, g2, g3 := groups[0], groups[1], groups[2]
		partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

		_, err := cl.Write(g1, partID, "k1", "v1")
		require.NoError(t, err)

		orch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{FreezeOnlyWhenZeroLag: true})
		ctx := context.Background()
		_, err = orch.StartMove(ctx, 1, partID, g2)
		require.NoError(t, err)

		for {
			done, err := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
			require.NoError(t, err)
			require.False(t, done)
			st, err := cl.PartitionStatus(ctx, g1, PartStatusReq{GroupID: g1, PartitionID: partID})
			require.NoError(t, err)
			if st.Frozen {
				break
			}
		}

		// Pre-warm g3 with a snapshot at epoch 1.
		cl.mu.Lock()
		ps3 := cl.getOrCreatePartLocked(g3, partID)
		ps3.snapInstalled = true
		ps3.snapEpoch = 1
		ps3.durableSeq = 1
		ps3.kv = map[string]string{"k1": "v1"}
		cl.mu.Unlock()

		// Kill g2 post-freeze -> warm g3 is retargeted immediately!
		cl.setGroupAlive(g2, false)
		done, err := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
		require.NoError(t, err)
		require.False(t, done)

		row, _ := cl.coord.Table().Partition(partID)
		require.NotNil(t, row.Migration)
		require.False(t, row.Migration.Aborting)
		require.Equal(t, g3, row.Migration.TargetGroupID)

		runMoveToCompletion(t, orch, cl.coord, partID, 20)
		cl.assertOwnerMatchesOracle(partID)
	})
}

// TestPartitionMovePreFreezeHotTailConvergence verifies Fix 1 (Step 2 tight
// catchup loop and stall safeguard) when FreezeOnlyWhenZeroLag is false:
//
//   - Subtest A: a hot partition where every FetchTail sees lagBefore > maxGap
//     (and concurrent writes keep arriving while InstallTail runs) converges in
//     a tight loop inside a single StepPartitionMove call, proposes
//     CmdPartitionMarkFreezeSent once remainingLag <= maxGap, and completes all
//     7 steps with zero data loss.
//   - Subtest B: a sustained ultra-hot partition whose write rate exceeds the
//     single-stream drain rate (remainingLag plateaus/grows above maxGap but
//     <= defaultMaxPreFreezeForceFreezeLag) breaks out via the 3-round stall
//     safeguard, freezes, drains the frozen tail, and completes all 7 steps
//     with zero data loss.
func TestPartitionMovePreFreezeHotTailConvergence(t *testing.T) {
	t.Run("hot_partition_converges_in_tight_loop_despite_lagBefore_gt_maxGap", func(t *testing.T) {
		cl := newFakePartitionMoveCluster(t, 3, 3)
		groups := cl.kvGroupIDs()
		g1, g2 := groups[0], groups[1]
		partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

		for i := 1; i <= 5; i++ {
			_, err := cl.Write(g1, partID, fmt.Sprintf("k%03d", i), fmt.Sprintf("v%03d", i))
			require.NoError(t, err)
		}

		// Each encoded fakePartOp payload for "k001"/"v001" is 16 bytes, so
		// TailFetchBytes=120 drains 7 batches per FetchTail round.
		orch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{
			TailFetchBytes:   120,
			MaxFreezeTailGap: 4,
		})

		ctx := context.Background()
		_, err := orch.StartMove(ctx, 1, partID, g2)
		require.NoError(t, err)

		// Step 1b: install snapshot at seq 5 on g2.
		done, err := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
		require.NoError(t, err)
		require.False(t, done)

		// Queue 18 writes (seqs 6..23) so round 0 starts with lagBefore = 18 > maxGap (4).
		writeIdx := 5
		writeBatch := func(n int) {
			for range n {
				writeIdx++
				_, werr := cl.Write(g1, partID, fmt.Sprintf("k%03d", writeIdx), fmt.Sprintf("v%03d", writeIdx))
				if errors.Is(werr, ErrPartFrozen) {
					return
				}
				require.NoError(t, werr)
			}
		}
		writeBatch(18)

		// Continuously append writes during InstallTail so EVERY FetchTail
		// round observes lagBefore > maxGap (under the old single-round
		// lagBefore > maxGap gate this livelocked Step 2 forever):
		//   round 0: lagBefore=18, drains 7 -> remainingLag=11; hook adds 3 (g1=26)
		//   round 1: lagBefore=14, drains 7 -> remainingLag=7;  hook adds 2 (g1=28)
		//   round 2: lagBefore=9,  drains 7 -> remainingLag=2 <= 4 -> MarkFreezeSent!
		//            hook adds 5 more concurrently during InstallTail (drained post-freeze).
		installRound := 0
		cl.onInstallTail = func(_ uint32, _ partition.PartitionID, _ partition.PartitionSeq) {
			installRound++
			switch installRound {
			case 1:
				writeBatch(3)
			case 2:
				writeBatch(2)
			case 3:
				writeBatch(5)
			}
		}

		// A single StepPartitionMove must run the tight catchup loop and commit
		// CmdPartitionMarkFreezeSent without yielding between rounds.
		done, err = orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
		require.NoError(t, err)
		require.False(t, done)

		row, ok := cl.coord.Table().Partition(partID)
		require.True(t, ok)
		require.NotNil(t, row.Migration)
		require.True(t, row.Migration.FreezeSent, "tight catchup loop must commit FreezeSent in one step once remainingLag <= maxGap")
		require.Equal(t, 3, cl.fetchTailCalls, "expected 3 tight FetchTail rounds inside one stepPreFreeze call")

		// Disable hook writes once past freeze and finish Steps 3..7 cleanly.
		cl.onInstallTail = nil
		runMoveToCompletion(t, orch, cl.coord, partID, 25)

		row, ok = cl.coord.Table().Partition(partID)
		require.True(t, ok)
		require.Nil(t, row.Migration)
		require.Equal(t, g2, row.OwnerGroupID)
		require.Equal(t, partition.OwnershipEpoch(2), row.OwnershipEpoch)
		require.True(t, row.OwnerActivated)
		cl.assertOwnerMatchesOracle(partID)
	})

	t.Run("sustained_ultra_hot_partition_breaks_out_via_stall_safeguard", func(t *testing.T) {
		cl := newFakePartitionMoveCluster(t, 3, 3)
		groups := cl.kvGroupIDs()
		g1, g2 := groups[0], groups[1]
		partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

		for i := 1; i <= 5; i++ {
			_, err := cl.Write(g1, partID, fmt.Sprintf("k%03d", i), fmt.Sprintf("v%03d", i))
			require.NoError(t, err)
		}

		// TailFetchBytes=50 drains 3 batches (48 bytes) per FetchTail round.
		orch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{
			TailFetchBytes:   50,
			MaxFreezeTailGap: 4,
		})

		ctx := context.Background()
		_, err := orch.StartMove(ctx, 1, partID, g2)
		require.NoError(t, err)

		// Step 1b: install snapshot at seq 5 on g2.
		done, err := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
		require.NoError(t, err)
		require.False(t, done)

		writeIdx := 5
		writeBatch := func(n int) {
			for range n {
				writeIdx++
				_, werr := cl.Write(g1, partID, fmt.Sprintf("k%03d", writeIdx), fmt.Sprintf("v%03d", writeIdx))
				if errors.Is(werr, ErrPartFrozen) {
					return
				}
				require.NoError(t, werr)
			}
		}
		// Start 10 batches behind snapshot.
		writeBatch(10)

		// Write 4 batches on every InstallTail (> 3 batches drained/round) so
		// remainingLag grows 7 -> 8 -> 9 -> 10 across rounds 0..3.
		cl.onInstallTail = func(_ uint32, _ partition.PartitionID, _ partition.PartitionSeq) {
			writeBatch(4)
		}

		// Round 0: lag=7; Round 1: lag=8 (stall=1); Round 2: lag=9 (stall=2);
		// Round 3: lag=10 (stall=3 >= preFreezeStallThreshold && <= forceFreezeLag)
		// -> breaks out early and proposes CmdPartitionMarkFreezeSent!
		done, err = orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
		require.NoError(t, err)
		require.False(t, done)

		row, ok := cl.coord.Table().Partition(partID)
		require.True(t, ok)
		require.NotNil(t, row.Migration)
		require.True(t, row.Migration.FreezeSent, "stall safeguard must break out and mark FreezeSent")
		require.Equal(t, 4, cl.fetchTailCalls, "expected stall safeguard to break out after 4 rounds (1 baseline + 3 stalled)")

		// Complete Steps 3..7 (source freezes, rejecting any further hook writes
		// with ErrPartFrozen, Step 4a drains the remaining frozen tail across
		// multiple rounds, and Steps 5..7 activate and reclaim cleanly).
		runMoveToCompletion(t, orch, cl.coord, partID, 40)

		row, ok = cl.coord.Table().Partition(partID)
		require.True(t, ok)
		require.Nil(t, row.Migration)
		require.Equal(t, g2, row.OwnerGroupID)
		require.Equal(t, partition.OwnershipEpoch(2), row.OwnershipEpoch)
		require.True(t, row.OwnerActivated)
		cl.assertOwnerMatchesOracle(partID)
	})
}

type snapResumeSpyTransport struct {
	PartitionMoveTransport

	mu                sync.Mutex
	snapReadCalls     int
	snapReadZeroCalls int
	stepOrder         []partition.PartitionID
	onReadSnapshot    func(req PartSnapReadReq) (override *PartSnapReadResp)
}

func (s *snapResumeSpyTransport) recordPart(partID partition.PartitionID) {
	s.mu.Lock()
	s.stepOrder = append(s.stepOrder, partID)
	s.mu.Unlock()
}

func (s *snapResumeSpyTransport) resetOrder() {
	s.mu.Lock()
	s.stepOrder = nil
	s.mu.Unlock()
}

func (s *snapResumeSpyTransport) orderSnapshot() []partition.PartitionID {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.stepOrder)
}

func (s *snapResumeSpyTransport) ReadSnapshotChunk(ctx context.Context, groupID uint32, req PartSnapReadReq) (PartSnapReadResp, error) {
	s.mu.Lock()
	if !req.CloseOnly {
		s.snapReadCalls++
		if req.SnapID == 0 {
			s.snapReadZeroCalls++
		}
	}
	s.stepOrder = append(s.stepOrder, req.PartitionID)
	hook := s.onReadSnapshot
	s.mu.Unlock()
	if hook != nil {
		if resp := hook(req); resp != nil {
			return *resp, nil
		}
	}
	return s.PartitionMoveTransport.ReadSnapshotChunk(ctx, groupID, req)
}

func (s *snapResumeSpyTransport) PartitionStatus(ctx context.Context, groupID uint32, req PartStatusReq) (PartStatusResp, error) {
	s.recordPart(req.PartitionID)
	return s.PartitionMoveTransport.PartitionStatus(ctx, groupID, req)
}

// TestPartitionMoveResumableSnapshotAcrossTicks verifies Item 2b volatile
// resumable snapshot cursors:
//   - Multi-chunk snapshot with MaxSnapChunksPerStep=2 resumes cleanly across
//     multiple StepAllPartitions ticks WITHOUT restarting from chunk 0
//     (SnapID == 0 is called ONLY once).
//   - When the source drops an active snapshot session mid-transfer (returning
//     ErrPartNotFound or ErrCatchupAborted), the stale resume entry is evicted
//     and transferSnapshot falls back cleanly to SnapID == 0.
func TestPartitionMoveResumableSnapshotAcrossTicks(t *testing.T) {
	t.Run("resumes_across_ticks_without_restarting_from_chunk_0", func(t *testing.T) {
		cl := newFakePartitionMoveCluster(t, 3, 3)
		groups := cl.kvGroupIDs()
		g1, g2 := groups[0], groups[1]
		partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

		// Write 10 keys (each key+val = 20 bytes); with SnapChunkBytes=20 every
		// entry produces its own chunk (10 chunks total -> 5 ticks at 2/tick).
		for i := 1; i <= 10; i++ {
			_, err := cl.Write(g1, partID, fmt.Sprintf("key-%06d", i), fmt.Sprintf("val-%06d", i))
			require.NoError(t, err)
		}

		spy := &snapResumeSpyTransport{PartitionMoveTransport: cl}
		cache := NewPartSnapResumeCache()
		orch := NewPartitionMoveOrchestrator(cl.coord, spy, cl, PartitionMoveConfig{
			SnapChunkBytes:        20,
			SnapResumeCache:       cache,
			MaxSnapChunksPerStep:  2,
			SnapSliceDuration:     5 * time.Second,
			FreezeOnlyWhenZeroLag: true,
		})
		ctx := context.Background()
		_, err := orch.StartMove(ctx, 1, partID, g2)
		require.NoError(t, err)

		// Tick 1: transfers 2 chunks and yields cleanly (no error, resume cursor cached).
		require.NoError(t, orch.StepAllPartitions(ctx, 1, cl.coord.Table()))
		require.Equal(t, 1, spy.snapReadZeroCalls, "first tick must open SnapID == 0 once")
		require.Equal(t, 2, spy.snapReadCalls, "first tick must transfer exactly MaxSnapChunksPerStep=2 chunks")
		require.Equal(t, 1, cache.Len(), "resume cursor must be cached after slice yield")

		st2, err := cl.PartitionStatus(ctx, g2, PartStatusReq{GroupID: g2, PartitionID: partID})
		require.NoError(t, err)
		require.False(t, st2.SnapInstalled, "snapshot must not be installed yet after 2/10 chunks")

		// Continue ticking StepAllPartitions until snapshot is durably installed.
		ticks := 1
		for !st2.SnapInstalled && ticks < 20 {
			require.NoError(t, orch.StepAllPartitions(ctx, 1, cl.coord.Table()))
			ticks++
			st2, err = cl.PartitionStatus(ctx, g2, PartStatusReq{GroupID: g2, PartitionID: partID})
			require.NoError(t, err)
		}
		require.True(t, st2.SnapInstalled, "snapshot must complete across ticks")
		require.Equal(t, 1, spy.snapReadZeroCalls, "resumable snapshot MUST call SnapID == 0 ONLY once across all ticks")
		require.Equal(t, 10, spy.snapReadCalls, "expected exactly 10 chunk reads with zero restarts")
		require.Equal(t, 5, ticks, "expected 10 chunks at 2 chunks/tick to complete in 5 ticks")
		require.Equal(t, 0, cache.Len(), "resume entry must be removed once snapshot finishes")

		// Complete Steps 2..7 cleanly and verify full oracle match.
		for range 15 {
			require.NoError(t, orch.StepAllPartitions(ctx, 1, cl.coord.Table()))
			row, _ := cl.coord.Table().Partition(partID)
			if row.Migration == nil {
				break
			}
		}
		row, _ := cl.coord.Table().Partition(partID)
		require.Nil(t, row.Migration)
		require.Equal(t, g2, row.OwnerGroupID)
		require.Equal(t, partition.OwnershipEpoch(2), row.OwnershipEpoch)
		require.True(t, row.OwnerActivated)
		cl.assertOwnerMatchesOracle(partID)
	})

	t.Run("stale_session_eviction_fallback_on_dropped_source_session", func(t *testing.T) {
		for _, dropMode := range []string{"source_not_found", "catchup_aborted"} {
			t.Run(dropMode, func(t *testing.T) {
				cl := newFakePartitionMoveCluster(t, 3, 3)
				groups := cl.kvGroupIDs()
				g1, g2 := groups[0], groups[1]
				partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

				for i := 1; i <= 6; i++ {
					_, err := cl.Write(g1, partID, fmt.Sprintf("key-%06d", i), fmt.Sprintf("val-%06d", i))
					require.NoError(t, err)
				}

				spy := &snapResumeSpyTransport{PartitionMoveTransport: cl}
				cache := NewPartSnapResumeCache()
				orch := NewPartitionMoveOrchestrator(cl.coord, spy, cl, PartitionMoveConfig{
					SnapChunkBytes:        20,
					SnapResumeCache:       cache,
					MaxSnapChunksPerStep:  2,
					SnapSliceDuration:     5 * time.Second,
					FreezeOnlyWhenZeroLag: true,
				})
				ctx := context.Background()
				_, err := orch.StartMove(ctx, 1, partID, g2)
				require.NoError(t, err)

				// Tick 1: transfers 2 chunks and caches snapID=1.
				require.NoError(t, orch.StepAllPartitions(ctx, 1, cl.coord.Table()))
				require.Equal(t, 1, spy.snapReadZeroCalls)
				require.Equal(t, 1, cache.Len())

				// Simulate source dropping the active snapshot session mid-transfer.
				if dropMode == "source_not_found" {
					cl.mu.Lock()
					clear(cl.parts[g1][partID].snapshots)
					cl.mu.Unlock()
				} else {
					injected := false
					spy.onReadSnapshot = func(req PartSnapReadReq) *PartSnapReadResp {
						if !injected && req.SnapID != 0 {
							injected = true
							return &PartSnapReadResp{Err: EncodePartError(ErrCatchupAborted)}
						}
						return nil
					}
				}

				// Tick 2: hits stale-session error on cached snapID != 0, evicts cache,
				// falls back cleanly to SnapID == 0, and transfers 2 chunks of the fresh session.
				require.NoError(t, orch.StepAllPartitions(ctx, 1, cl.coord.Table()))
				require.Equal(t, 2, spy.snapReadZeroCalls, "stale session must evict cache and fall back to SnapID == 0")

				// Remaining ticks complete without any further SnapID == 0 restart.
				for range 20 {
					require.NoError(t, orch.StepAllPartitions(ctx, 1, cl.coord.Table()))
					row, _ := cl.coord.Table().Partition(partID)
					if row.Migration == nil {
						break
					}
				}
				require.Equal(t, 2, spy.snapReadZeroCalls, "fresh session must resume without restarting again")
				require.Equal(t, 0, cache.Len())
				row, _ := cl.coord.Table().Partition(partID)
				require.Nil(t, row.Migration)
				require.Equal(t, g2, row.OwnerGroupID)
				cl.assertOwnerMatchesOracle(partID)
			})
		}
	})
}

// TestPartitionMovePriorityPreventsFrozenStarvation verifies Item 2b priority
// tiering in StepAllPartitions:
//   - Partition 1 (lower PartitionID) is in Tier 2 (Step 1b streaming a large
//     multi-chunk snapshot).
//   - Partition 2 (higher PartitionID) is in Tier 0 (FreezeSent == true).
//   - On the VERY FIRST StepAllPartitions tick, Partition 2 MUST execute BEFORE
//     Partition 1 and advance through Steps 4/5/6 without starvation.
func TestPartitionMovePriorityPreventsFrozenStarvation(t *testing.T) {
	// Unit-check priority tier classification across all 5 active migration states.
	require.Equal(t, 0, partitionMovePriorityTier(PartitionRow{
		OwnerGroupID: 1, OwnerActivated: true,
		Migration: &PartitionMigration{SrcGroupID: 1, TargetGroupID: 2, FreezeSent: true, Aborting: true},
	}), "Aborting must be Tier 0")
	require.Equal(t, 0, partitionMovePriorityTier(PartitionRow{
		OwnerGroupID: 2, OwnerActivated: false,
		Migration: &PartitionMigration{SrcGroupID: 1, TargetGroupID: 2, FreezeSent: true},
	}), "Published unactivated must be Tier 0")
	require.Equal(t, 0, partitionMovePriorityTier(PartitionRow{
		OwnerGroupID: 1, OwnerActivated: true,
		Migration: &PartitionMigration{SrcGroupID: 1, TargetGroupID: 2, FreezeSent: true},
	}), "Post-freeze FreezeSent must be Tier 0")
	require.Equal(t, 1, partitionMovePriorityTier(PartitionRow{
		OwnerGroupID: 2, OwnerActivated: true,
		Migration: &PartitionMigration{SrcGroupID: 1, TargetGroupID: 2, FreezeSent: true},
	}), "OwnerActivated Step 7 reclaim must be Tier 1")
	require.Equal(t, 2, partitionMovePriorityTier(PartitionRow{
		OwnerGroupID: 1, OwnerActivated: true,
		Migration: &PartitionMigration{SrcGroupID: 1, TargetGroupID: 2, FreezeSent: false},
	}), "Pre-freeze bulk work must be Tier 2")

	cl := newFakePartitionMoveCluster(t, 3, 6)
	groups := cl.kvGroupIDs()
	g1, g2, g3 := groups[0], groups[1], groups[2]

	g1Parts := cl.coord.Table().PartitionsForGroup(g1)
	require.GreaterOrEqual(t, len(g1Parts), 2)
	part1 := g1Parts[0].PartitionID
	part2 := g1Parts[1].PartitionID
	require.Less(t, part1, part2, "part1 must have lower PartitionID than part2")

	// Seed part1 with 10 keys (multi-chunk snapshot) and part2 with 2 keys.
	for i := 1; i <= 10; i++ {
		_, err := cl.Write(g1, part1, fmt.Sprintf("p1-k%04d", i), fmt.Sprintf("p1-v%04d", i))
		require.NoError(t, err)
	}
	for i := 1; i <= 2; i++ {
		_, err := cl.Write(g1, part2, fmt.Sprintf("p2-k%04d", i), fmt.Sprintf("p2-v%04d", i))
		require.NoError(t, err)
	}

	spy := &snapResumeSpyTransport{PartitionMoveTransport: cl}
	cache := NewPartSnapResumeCache()
	orch := NewPartitionMoveOrchestrator(cl.coord, spy, cl, PartitionMoveConfig{
		SnapChunkBytes:        16,
		SnapResumeCache:       cache,
		MaxSnapChunksPerStep:  2,
		SnapSliceDuration:     5 * time.Second,
		FreezeOnlyWhenZeroLag: true,
	})
	ctx := context.Background()

	// Drive part2 (higher PartitionID) until FreezeSent=true and G1 is durably frozen.
	_, err := orch.StartMove(ctx, 1, part2, g3)
	require.NoError(t, err)
	for range 10 {
		_, err := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), part2)
		require.NoError(t, err)
		row2, _ := cl.coord.Table().Partition(part2)
		if row2.Migration != nil && row2.Migration.FreezeSent {
			st, stErr := cl.PartitionStatus(ctx, g1, PartStatusReq{GroupID: g1, PartitionID: part2})
			require.NoError(t, stErr)
			if st.Frozen {
				break
			}
		}
	}
	row2Before, _ := cl.coord.Table().Partition(part2)
	require.NotNil(t, row2Before.Migration)
	require.True(t, row2Before.Migration.FreezeSent)
	require.Equal(t, g1, row2Before.OwnerGroupID, "part2 must be frozen on g1 ready for Step 5 PublishOwner")

	// Now start part1 (lower PartitionID) in Step 1b pre-freeze snapshot streaming.
	_, err = orch.StartMove(ctx, 1, part1, g2)
	require.NoError(t, err)

	// VERY FIRST StepAllPartitions tick: part2 (Tier 0, higher PartitionID) MUST
	// run BEFORE part1 (Tier 2, lower PartitionID) and publish immediately!
	spy.resetOrder()
	require.NoError(t, orch.StepAllPartitions(ctx, 1, cl.coord.Table()))
	order := spy.orderSnapshot()
	require.NotEmpty(t, order)
	firstPart1Idx := slices.Index(order, part1)
	firstPart2Idx := slices.Index(order, part2)
	require.NotEqual(t, -1, firstPart2Idx, "part2 must be stepped on tick 1")
	require.NotEqual(t, -1, firstPart1Idx, "part1 must also make sliced progress on tick 1")
	require.Less(t, firstPart2Idx, firstPart1Idx, "Tier-0 frozen part2 must execute BEFORE Tier-2 pre-freeze part1")

	// Assert part2 advanced to Step 5 Published (Owner=g3) on the VERY FIRST tick!
	row2AfterTick1, _ := cl.coord.Table().Partition(part2)
	require.Equal(t, g3, row2AfterTick1.OwnerGroupID, "frozen part2 must publish on tick 1")
	require.False(t, row2AfterTick1.OwnerActivated)

	// Tick 2: part2 (still Tier 0: published-unactivated) again executes BEFORE
	// part1 and activates immediately!
	spy.resetOrder()
	require.NoError(t, orch.StepAllPartitions(ctx, 1, cl.coord.Table()))
	order2 := spy.orderSnapshot()
	require.Less(t, slices.Index(order2, part2), slices.Index(order2, part1),
		"Tier-0 published-unactivated part2 must execute BEFORE Tier-2 part1")
	row2AfterTick2, _ := cl.coord.Table().Partition(part2)
	require.Equal(t, g3, row2AfterTick2.OwnerGroupID)
	require.True(t, row2AfterTick2.OwnerActivated, "part2 must activate on tick 2 without waiting for part1 snapshot")

	// Tick 3: part2 (Tier 1: OwnerActivated Step 7 reclaim) executes BEFORE
	// Tier-2 part1 snapshot!
	spy.resetOrder()
	require.NoError(t, orch.StepAllPartitions(ctx, 1, cl.coord.Table()))
	order3 := spy.orderSnapshot()
	require.Less(t, slices.Index(order3, part2), slices.Index(order3, part1),
		"Tier-1 Step-7 reclaim part2 must execute BEFORE Tier-2 part1")

	// Drive remaining ticks until both part1 and part2 finish cleanly.
	for range 25 {
		require.NoError(t, orch.StepAllPartitions(ctx, 1, cl.coord.Table()))
		r1, _ := cl.coord.Table().Partition(part1)
		r2, _ := cl.coord.Table().Partition(part2)
		if r1.Migration == nil && r2.Migration == nil {
			break
		}
	}
	r1, _ := cl.coord.Table().Partition(part1)
	r2, _ := cl.coord.Table().Partition(part2)
	require.Nil(t, r1.Migration)
	require.Nil(t, r2.Migration)
	require.Equal(t, g2, r1.OwnerGroupID)
	require.Equal(t, g3, r2.OwnerGroupID)
	require.Equal(t, 0, cache.Len())
	cl.assertOwnerMatchesOracle(part1)
	cl.assertOwnerMatchesOracle(part2)
}

type faultInjectingPartMoveTransport struct {
	PartitionMoveTransport
	onStatus      func(ctx context.Context, groupID uint32, req PartStatusReq) (PartStatusResp, error, bool)
	onActivate    func(ctx context.Context, groupID uint32, req PartActivateReq) (PartActivateResp, error, bool)
	onInstallTail func(ctx context.Context, groupID uint32, req PartTailInstallReq) (PartTailInstallResp, error, bool)
}

func (f *faultInjectingPartMoveTransport) PartitionStatus(ctx context.Context, groupID uint32, req PartStatusReq) (PartStatusResp, error) {
	if f.onStatus != nil {
		if resp, err, handled := f.onStatus(ctx, groupID, req); handled {
			return resp, err
		}
	}
	return f.PartitionMoveTransport.PartitionStatus(ctx, groupID, req)
}

func (f *faultInjectingPartMoveTransport) ActivatePartition(ctx context.Context, groupID uint32, req PartActivateReq) (PartActivateResp, error) {
	if f.onActivate != nil {
		if resp, err, handled := f.onActivate(ctx, groupID, req); handled {
			return resp, err
		}
	}
	return f.PartitionMoveTransport.ActivatePartition(ctx, groupID, req)
}

func (f *faultInjectingPartMoveTransport) InstallTail(ctx context.Context, groupID uint32, req PartTailInstallReq) (PartTailInstallResp, error) {
	if f.onInstallTail != nil {
		if resp, err, handled := f.onInstallTail(ctx, groupID, req); handled {
			return resp, err
		}
	}
	return f.PartitionMoveTransport.InstallTail(ctx, groupID, req)
}

// TestControllerPartitionMoveDeadTargetPrimaryRecoversPromptly verifies B7:
// when a target group still has live RF3 quorum (IsGroupAlive == true) but its
// primary dies, gets fenced, or blackholes between Freeze/Publish and Activate,
// the controller MUST NOT leave writes frozen across a multi-second primary
// election window; it bounds the target probe and immediately rolls back /
// aborts onto the alive, open retained source (while still protecting against
// concurrent AckActivated races and allowing a healthy target to activate if
// the source primary is transiently failing over).
func TestControllerPartitionMoveDeadTargetPrimaryRecoversPromptly(t *testing.T) {
	driveToPublished := func(t *testing.T, cl *fakePartitionMoveCluster, partID partition.PartitionID, g1, g2 uint32) {
		t.Helper()
		ctx := context.Background()
		for i := 1; i <= 3; i++ {
			_, err := cl.Write(g1, partID, fmt.Sprintf("k%d", i), fmt.Sprintf("v%d", i))
			require.NoError(t, err)
		}
		orch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{FreezeOnlyWhenZeroLag: true})
		_, err := orch.StartMove(ctx, 1, partID, g2)
		require.NoError(t, err)
		for range 12 {
			done, err := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
			require.NoError(t, err)
			require.False(t, done)
			row, _ := cl.coord.Table().Partition(partID)
			if row.OwnerGroupID == g2 && !row.OwnerActivated {
				return
			}
		}
		t.Fatalf("partition %d never reached published-unactivated state", partID)
	}

	t.Run("Published_TargetPrimaryCrashed_RollsBackImmediately", func(t *testing.T) {
		cl := newFakePartitionMoveCluster(t, 3, 3)
		groups := cl.kvGroupIDs()
		g1, g2 := groups[0], groups[1]
		partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID
		driveToPublished(t, cl, partID, g1, g2)

		// Target group G2 remains alive (RF3 quorum intact), but its primary is dead.
		require.True(t, cl.IsGroupAlive(cl.coord.Table(), g2))
		tr := &faultInjectingPartMoveTransport{
			PartitionMoveTransport: cl,
			onStatus: func(_ context.Context, groupID uint32, _ PartStatusReq) (PartStatusResp, error, bool) {
				if groupID == g2 {
					return PartStatusResp{}, ErrPeerUnavailable, true
				}
				return PartStatusResp{}, nil, false
			},
		}
		orch := NewPartitionMoveOrchestrator(cl.coord, tr, cl, PartitionMoveConfig{
			FreezeOnlyWhenZeroLag: true,
			Tier0TargetRPCTimeout: 50 * time.Millisecond,
		})

		done, err := orch.StepPartitionMove(context.Background(), 1, cl.coord.Table(), partID)
		require.NoError(t, err)
		require.False(t, done)

		row, _ := cl.coord.Table().Partition(partID)
		require.Equal(t, g1, row.OwnerGroupID, "must roll back immediately to alive retained source")
		require.Equal(t, partition.OwnershipEpoch(3), row.OwnershipEpoch)
		require.NotNil(t, row.Migration)
		require.True(t, row.Migration.Aborting)

		runMoveToCompletion(t, orch, cl.coord, partID, 6)
		_, err = cl.Write(g1, partID, "after-rollback", "ok")
		require.NoError(t, err)
		cl.assertOwnerMatchesOracle(partID)
	})

	t.Run("Published_TargetPrimaryBlackholed_TimesOutFastAndRollsBack", func(t *testing.T) {
		cl := newFakePartitionMoveCluster(t, 3, 3)
		groups := cl.kvGroupIDs()
		g1, g2 := groups[0], groups[1]
		partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID
		driveToPublished(t, cl, partID, g1, g2)

		// Target primary silently drops packets (blocks until probe ctx expires).
		tr := &faultInjectingPartMoveTransport{
			PartitionMoveTransport: cl,
			onStatus: func(ctx context.Context, groupID uint32, _ PartStatusReq) (PartStatusResp, error, bool) {
				if groupID == g2 {
					<-ctx.Done()
					return PartStatusResp{}, ctx.Err(), true
				}
				return PartStatusResp{}, nil, false
			},
		}
		orch := NewPartitionMoveOrchestrator(cl.coord, tr, cl, PartitionMoveConfig{
			FreezeOnlyWhenZeroLag: true,
			Tier0TargetRPCTimeout: 50 * time.Millisecond,
		})

		stepCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		start := time.Now()
		done, err := orch.StepPartitionMove(stepCtx, 1, cl.coord.Table(), partID)
		elapsed := time.Since(start)
		require.NoError(t, err)
		require.False(t, done)
		require.Less(t, elapsed, 500*time.Millisecond, "blackholed target primary must fail fast well under 2s step budget")

		row, _ := cl.coord.Table().Partition(partID)
		require.Equal(t, g1, row.OwnerGroupID)
		require.Equal(t, partition.OwnershipEpoch(3), row.OwnershipEpoch)
		require.True(t, row.Migration.Aborting)

		runMoveToCompletion(t, orch, cl.coord, partID, 6)
		_, err = cl.Write(g1, partID, "after-blackhole-rollback", "ok")
		require.NoError(t, err)
		cl.assertOwnerMatchesOracle(partID)
	})

	t.Run("Published_TargetPrimaryFencedDuringActivate_RollsBack", func(t *testing.T) {
		cl := newFakePartitionMoveCluster(t, 3, 3)
		groups := cl.kvGroupIDs()
		g1, g2 := groups[0], groups[1]
		partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID
		driveToPublished(t, cl, partID, g1, g2)

		tr := &faultInjectingPartMoveTransport{
			PartitionMoveTransport: cl,
			onActivate: func(_ context.Context, groupID uint32, _ PartActivateReq) (PartActivateResp, error, bool) {
				if groupID == g2 {
					return PartActivateResp{}, &NotPrimaryError{ShardID: g2, PrimaryNode: "n2"}, true
				}
				return PartActivateResp{}, nil, false
			},
		}
		orch := NewPartitionMoveOrchestrator(cl.coord, tr, cl, PartitionMoveConfig{
			FreezeOnlyWhenZeroLag: true,
			Tier0TargetRPCTimeout: 50 * time.Millisecond,
		})

		done, err := orch.StepPartitionMove(context.Background(), 1, cl.coord.Table(), partID)
		require.NoError(t, err)
		require.False(t, done)
		row, _ := cl.coord.Table().Partition(partID)
		require.Equal(t, g1, row.OwnerGroupID)
		require.Equal(t, partition.OwnershipEpoch(3), row.OwnershipEpoch)
		require.True(t, row.Migration.Aborting)

		runMoveToCompletion(t, orch, cl.coord, partID, 6)
		cl.assertOwnerMatchesOracle(partID)
	})

	t.Run("Published_ActivateCommitsAckBeforeIOEOF_DoesNotRollBack", func(t *testing.T) {
		cl := newFakePartitionMoveCluster(t, 3, 3)
		groups := cl.kvGroupIDs()
		g1, g2 := groups[0], groups[1]
		partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID
		driveToPublished(t, cl, partID, g1, g2)

		tr := &faultInjectingPartMoveTransport{
			PartitionMoveTransport: cl,
			onActivate: func(ctx context.Context, groupID uint32, req PartActivateReq) (PartActivateResp, error, bool) {
				if groupID == g2 {
					_, aerr := cl.ActivatePartition(ctx, groupID, req)
					require.NoError(t, aerr)
					_, perr := cl.coord.Propose(ctx, Command{
						Type:                   CmdPartitionAckActivated,
						PartitionID:            partID,
						ExpectedOwnershipEpoch: req.Epoch,
						GroupID:                g2,
					})
					require.NoError(t, perr)
					return PartActivateResp{}, io.EOF, true
				}
				return PartActivateResp{}, nil, false
			},
		}
		orch := NewPartitionMoveOrchestrator(cl.coord, tr, cl, PartitionMoveConfig{
			FreezeOnlyWhenZeroLag: true,
			Tier0TargetRPCTimeout: 50 * time.Millisecond,
		})

		done, err := orch.StepPartitionMove(context.Background(), 1, cl.coord.Table(), partID)
		require.NoError(t, err)
		require.False(t, done)
		row, _ := cl.coord.Table().Partition(partID)
		require.Equal(t, g2, row.OwnerGroupID, "must NOT roll back after AckActivated already committed")
		require.True(t, row.OwnerActivated)

		runMoveToCompletion(t, orch, cl.coord, partID, 6)
		_, err = cl.Write(g2, partID, "post-ack-eof", "ok")
		require.NoError(t, err)
		cl.assertOwnerMatchesOracle(partID)
	})

	t.Run("Published_SourcePrimaryUnavailable_HealthyTargetStillActivates", func(t *testing.T) {
		cl := newFakePartitionMoveCluster(t, 3, 3)
		groups := cl.kvGroupIDs()
		g1, g2 := groups[0], groups[1]
		partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID
		driveToPublished(t, cl, partID, g1, g2)

		tr := &faultInjectingPartMoveTransport{
			PartitionMoveTransport: cl,
			onStatus: func(_ context.Context, groupID uint32, _ PartStatusReq) (PartStatusResp, error, bool) {
				if groupID == g1 {
					return PartStatusResp{}, ErrNotPrimary, true
				}
				return PartStatusResp{}, nil, false
			},
		}
		orch := NewPartitionMoveOrchestrator(cl.coord, tr, cl, PartitionMoveConfig{
			FreezeOnlyWhenZeroLag: true,
			Tier0TargetRPCTimeout: 50 * time.Millisecond,
		})

		done, err := orch.StepPartitionMove(context.Background(), 1, cl.coord.Table(), partID)
		require.NoError(t, err)
		require.False(t, done)
		row, _ := cl.coord.Table().Partition(partID)
		require.Equal(t, g2, row.OwnerGroupID)
		require.True(t, row.OwnerActivated, "transient source primary outage must not block activation of healthy target")

		// Source primary recovers before Step 7 reclaim.
		tr.onStatus = nil
		runMoveToCompletion(t, orch, cl.coord, partID, 6)
		_, err = cl.Write(g2, partID, "post-src-blip", "ok")
		require.NoError(t, err)
		cl.assertOwnerMatchesOracle(partID)
	})

	t.Run("PostFreeze_TargetPrimaryUnreachable_AbortsPromptly", func(t *testing.T) {
		cl := newFakePartitionMoveCluster(t, 3, 3)
		groups := cl.kvGroupIDs()
		g1, g2 := groups[0], groups[1]
		partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

		_, err := cl.Write(g1, partID, "k1", "v1")
		require.NoError(t, err)
		baseOrch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{FreezeOnlyWhenZeroLag: true})
		_, err = baseOrch.StartMove(context.Background(), 1, partID, g2)
		require.NoError(t, err)

		// Advance until G1 is durably frozen (before Step 5 PublishOwner).
		for range 12 {
			_, err := baseOrch.StepPartitionMove(context.Background(), 1, cl.coord.Table(), partID)
			require.NoError(t, err)
			row, _ := cl.coord.Table().Partition(partID)
			if row.Migration != nil && row.Migration.FreezeSent && row.OwnerGroupID == g1 {
				st, stErr := cl.PartitionStatus(context.Background(), g1, PartStatusReq{GroupID: g1, PartitionID: partID})
				require.NoError(t, stErr)
				if st.Frozen {
					break
				}
			}
		}

		// Target group G2 stays alive, but its primary is unreachable.
		tr := &faultInjectingPartMoveTransport{
			PartitionMoveTransport: cl,
			onStatus: func(_ context.Context, groupID uint32, _ PartStatusReq) (PartStatusResp, error, bool) {
				if groupID == g2 {
					return PartStatusResp{}, ErrNotPrimary, true
				}
				return PartStatusResp{}, nil, false
			},
		}
		orch := NewPartitionMoveOrchestrator(cl.coord, tr, cl, PartitionMoveConfig{
			FreezeOnlyWhenZeroLag: true,
			Tier0TargetRPCTimeout: 50 * time.Millisecond,
		})

		done, err := orch.StepPartitionMove(context.Background(), 1, cl.coord.Table(), partID)
		require.NoError(t, err)
		require.False(t, done)
		row, _ := cl.coord.Table().Partition(partID)
		require.Equal(t, g1, row.OwnerGroupID)
		require.Equal(t, partition.OwnershipEpoch(2), row.OwnershipEpoch)
		require.NotNil(t, row.Migration)
		require.True(t, row.Migration.Aborting, "must abort immediately when target primary dies post-freeze")

		runMoveToCompletion(t, orch, cl.coord, partID, 6)
		_, err = cl.Write(g1, partID, "after-postfreeze-abort", "ok")
		require.NoError(t, err)
		cl.assertOwnerMatchesOracle(partID)
	})

	t.Run("Published_SlowActivateWriteTimeout_HealthyPrimaryDoesNotRollBack", func(t *testing.T) {
		cl := newFakePartitionMoveCluster(t, 3, 3)
		groups := cl.kvGroupIDs()
		g1, g2 := groups[0], groups[1]
		partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID
		driveToPublished(t, cl, partID, g1, g2)

		var statusProbes int
		tr := &faultInjectingPartMoveTransport{
			PartitionMoveTransport: cl,
			onStatus: func(ctx context.Context, groupID uint32, req PartStatusReq) (PartStatusResp, error, bool) {
				if groupID == g2 {
					statusProbes++
				}
				return PartStatusResp{}, nil, false
			},
			onActivate: func(ctx context.Context, groupID uint32, _ PartActivateReq) (PartActivateResp, error, bool) {
				if groupID == g2 {
					<-ctx.Done()
					return PartActivateResp{}, ctx.Err(), true
				}
				return PartActivateResp{}, nil, false
			},
		}
		orch := NewPartitionMoveOrchestrator(cl.coord, tr, cl, PartitionMoveConfig{
			FreezeOnlyWhenZeroLag:   true,
			Tier0TargetRPCTimeout:   40 * time.Millisecond,
			Tier0TargetWriteTimeout: 80 * time.Millisecond,
		})

		done, err := orch.StepPartitionMove(context.Background(), 1, cl.coord.Table(), partID)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.False(t, done)
		require.GreaterOrEqual(t, statusProbes, 2, "must probe PartitionStatus after ActivatePartition DeadlineExceeded")

		// Healthy primary responded to PartitionStatus probe -> MUST NOT roll back!
		row, _ := cl.coord.Table().Partition(partID)
		require.Equal(t, g2, row.OwnerGroupID)
		require.Equal(t, partition.OwnershipEpoch(2), row.OwnershipEpoch)
		require.NotNil(t, row.Migration)
		require.False(t, row.Migration.Aborting)

		// Unblock ActivatePartition and finish cleanly.
		tr.onActivate = nil
		runMoveToCompletion(t, orch, cl.coord, partID, 6)
		_, err = cl.Write(g2, partID, "after-slow-activate", "ok")
		require.NoError(t, err)
		cl.assertOwnerMatchesOracle(partID)
	})

	t.Run("Published_BlackholedActivateWriteTimeout_UnreachableProbeRollsBack", func(t *testing.T) {
		cl := newFakePartitionMoveCluster(t, 3, 3)
		groups := cl.kvGroupIDs()
		g1, g2 := groups[0], groups[1]
		partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID
		driveToPublished(t, cl, partID, g1, g2)

		var statusCalls int
		tr := &faultInjectingPartMoveTransport{
			PartitionMoveTransport: cl,
			onStatus: func(ctx context.Context, groupID uint32, _ PartStatusReq) (PartStatusResp, error, bool) {
				if groupID == g2 {
					statusCalls++
					// First status succeeds; post-timeout probe blackholes.
					if statusCalls >= 2 {
						<-ctx.Done()
						return PartStatusResp{}, ctx.Err(), true
					}
				}
				return PartStatusResp{}, nil, false
			},
			onActivate: func(ctx context.Context, groupID uint32, _ PartActivateReq) (PartActivateResp, error, bool) {
				if groupID == g2 {
					<-ctx.Done()
					return PartActivateResp{}, ctx.Err(), true
				}
				return PartActivateResp{}, nil, false
			},
		}
		orch := NewPartitionMoveOrchestrator(cl.coord, tr, cl, PartitionMoveConfig{
			FreezeOnlyWhenZeroLag:   true,
			Tier0TargetRPCTimeout:   40 * time.Millisecond,
			Tier0TargetWriteTimeout: 80 * time.Millisecond,
		})

		done, err := orch.StepPartitionMove(context.Background(), 1, cl.coord.Table(), partID)
		require.NoError(t, err)
		require.False(t, done)

		row, _ := cl.coord.Table().Partition(partID)
		require.Equal(t, g1, row.OwnerGroupID)
		require.Equal(t, partition.OwnershipEpoch(3), row.OwnershipEpoch)
		require.NotNil(t, row.Migration)
		require.True(t, row.Migration.Aborting)

		tr.onStatus = nil
		tr.onActivate = nil
		runMoveToCompletion(t, orch, cl.coord, partID, 6)
		cl.assertOwnerMatchesOracle(partID)
	})

	t.Run("PostFreeze_SlowInstallTailWriteTimeout_HealthyPrimaryDoesNotAbort", func(t *testing.T) {
		cl := newFakePartitionMoveCluster(t, 3, 3)
		groups := cl.kvGroupIDs()
		g1, g2 := groups[0], groups[1]
		partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

		_, err := cl.Write(g1, partID, "k1", "v1")
		require.NoError(t, err)
		baseOrch := NewPartitionMoveOrchestrator(cl.coord, cl, cl, PartitionMoveConfig{
			MaxFreezeTailGap: 100,
		})
		_, err = baseOrch.StartMove(context.Background(), 1, partID, g2)
		require.NoError(t, err)
		// Step 1b: install snapshot at seq 1.
		_, err = baseOrch.StepPartitionMove(context.Background(), 1, cl.coord.Table(), partID)
		require.NoError(t, err)
		// Write k2 after snapshot so frozen tail install is required after freeze.
		_, err = cl.Write(g1, partID, "k2", "v2")
		require.NoError(t, err)
		// Mark FreezeSent + freeze source at seq 2 (without calling InstallTail yet).
		_, err = cl.coord.Propose(context.Background(), Command{
			Type:                   CmdPartitionMarkFreezeSent,
			PartitionID:            partID,
			ExpectedOwnershipEpoch: 1,
			ExpectedTargetGroupID:  g2,
			ExpectedTargetGen:      1,
		})
		require.NoError(t, err)
		_, err = cl.FreezePartition(context.Background(), g1, PartFreezeReq{
			GroupID:       g1,
			PartitionID:   partID,
			ExpectedEpoch: 1,
		})
		require.NoError(t, err)

		var statusProbes int
		tr := &faultInjectingPartMoveTransport{
			PartitionMoveTransport: cl,
			onStatus: func(_ context.Context, groupID uint32, _ PartStatusReq) (PartStatusResp, error, bool) {
				if groupID == g2 {
					statusProbes++
				}
				return PartStatusResp{}, nil, false
			},
			onInstallTail: func(ctx context.Context, groupID uint32, _ PartTailInstallReq) (PartTailInstallResp, error, bool) {
				if groupID == g2 {
					<-ctx.Done()
					return PartTailInstallResp{}, ctx.Err(), true
				}
				return PartTailInstallResp{}, nil, false
			},
		}
		orch := NewPartitionMoveOrchestrator(cl.coord, tr, cl, PartitionMoveConfig{
			MaxFreezeTailGap:        100,
			Tier0TargetRPCTimeout:   40 * time.Millisecond,
			Tier0TargetWriteTimeout: 80 * time.Millisecond,
		})

		done, err := orch.StepPartitionMove(context.Background(), 1, cl.coord.Table(), partID)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.False(t, done)
		require.GreaterOrEqual(t, statusProbes, 2, "must probe PartitionStatus after InstallTail DeadlineExceeded")

		// Healthy primary responded -> MUST NOT abort!
		row, _ := cl.coord.Table().Partition(partID)
		require.Equal(t, g1, row.OwnerGroupID)
		require.Equal(t, partition.OwnershipEpoch(1), row.OwnershipEpoch)
		require.NotNil(t, row.Migration)
		require.False(t, row.Migration.Aborting)

		tr.onInstallTail = nil
		runMoveToCompletion(t, orch, cl.coord, partID, 8)
		cl.assertOwnerMatchesOracle(partID)
	})

	t.Run("Published_BlackholedActivateWithinBoundedStepBudgetRollsBackSameTick", func(t *testing.T) {
		// Verify default budgets leave >=500ms headroom inside the 2s production
		// partitionMoveStepContext budget so probe + rollback Raft proposal
		// complete within the same tick.
		require.LessOrEqual(t,
			DefaultTier0TargetWriteTimeout+DefaultTier0TargetRPCTimeout,
			1500*time.Millisecond,
			"default Tier-0 write+probe timeouts must leave >=500ms headroom inside 2s step budget")

		cl := newFakePartitionMoveCluster(t, 3, 3)
		groups := cl.kvGroupIDs()
		g1, g2 := groups[0], groups[1]
		partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

		driveToPublished(t, cl, partID, g1, g2)

		var targetStatusCount int
		tr := &faultInjectingPartMoveTransport{
			PartitionMoveTransport: cl,
			onStatus: func(ctx context.Context, groupID uint32, _ PartStatusReq) (PartStatusResp, error, bool) {
				if groupID == g2 {
					targetStatusCount++
					if targetStatusCount >= 2 {
						// Blackhole the post-write verification probe.
						<-ctx.Done()
						return PartStatusResp{}, ctx.Err(), true
					}
				}
				return PartStatusResp{}, nil, false
			},
			onActivate: func(ctx context.Context, groupID uint32, _ PartActivateReq) (PartActivateResp, error, bool) {
				if groupID == g2 {
					<-ctx.Done()
					return PartActivateResp{}, ctx.Err(), true
				}
				return PartActivateResp{}, nil, false
			},
		}
		// Scale the 2s / 1000ms / 350ms production ratio down 10x (200ms / 100ms / 35ms)
		// to prove same-tick write timeout + probe timeout + rollback proposal succeed
		// before the bounded parent step context expires.
		orch := NewPartitionMoveOrchestrator(cl.coord, tr, cl, PartitionMoveConfig{
			MaxFreezeTailGap:        100,
			Tier0TargetWriteTimeout: 100 * time.Millisecond,
			Tier0TargetRPCTimeout:   35 * time.Millisecond,
		})

		stepCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()

		done, err := orch.StepPartitionMove(stepCtx, 1, cl.coord.Table(), partID)
		require.NoError(t, err)
		require.False(t, done)
		require.NoError(t, stepCtx.Err(), "rollback must complete with headroom before parent stepCtx expires")

		row, ok := cl.coord.Table().Partition(partID)
		require.True(t, ok)
		require.Equal(t, g1, row.OwnerGroupID)
		require.Equal(t, partition.OwnershipEpoch(3), row.OwnershipEpoch)
		require.True(t, row.OwnerActivated)
		require.NotNil(t, row.Migration)
		require.True(t, row.Migration.Aborting)
	})
}
