package cluster

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
)

// handlePartitionMigrationMessage dispatches all 9 internal partition migration
// RPC request types (192..208) to the corresponding response types (193..209).
// Every RPC routes strictly to the live primary of req.GroupID.
func (n *Node) handlePartitionMigrationMessage(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
	switch msgID {
	case MsgPartSnapReadReq:
		return n.handlePartSnapRead(ctx, payload)
	case MsgPartSnapInstallReq:
		return n.handlePartSnapInstall(ctx, payload)
	case MsgPartTailFetchReq:
		return n.handlePartTailFetch(ctx, payload)
	case MsgPartTailInstallReq:
		return n.handlePartTailInstall(ctx, payload)
	case MsgPartFreezeReq:
		return n.handlePartFreeze(ctx, payload)
	case MsgPartStatusReq:
		return n.handlePartStatus(ctx, payload)
	case MsgPartActivateReq:
		return n.handlePartActivate(ctx, payload)
	case MsgPartUnfreezeReq:
		return n.handlePartUnfreeze(ctx, payload)
	case MsgPartReclaimReq:
		return n.handlePartReclaim(ctx, payload)
	default:
		return 0, nil, fmt.Errorf("%w: unsupported partition migration msgID %d", ErrInvalidMessage, msgID)
	}
}

// partitionMoveGroup is the common migration surface implemented by both
// *KVGroup and *QueueGroup so all 9 MsgPartMove* RPCs dispatch uniformly over
// TCP regardless of ShardKind.
type partitionMoveGroup interface {
	ReadPartitionSnapshotChunk(ctx context.Context, req PartSnapReadReq) (PartSnapReadResp, error)
	InstallPartitionSnapshotChunkWithFollowers(ctx context.Context, req PartSnapInstallReq, fanoutFn func(context.Context, PartSnapInstallReq) error) (PartSnapInstallResp, error)
	StagePartitionSnapshotChunkWithVerify(ctx context.Context, req PartSnapInstallReq, verifyFollower func() error) (PartSnapInstallResp, error)
	FetchPartitionTail(ctx context.Context, req PartTailFetchReq) (PartTailFetchResp, error)
	InstallPartitionTail(ctx context.Context, req PartTailInstallReq) (PartTailInstallResp, error)
	FreezePartition(ctx context.Context, req PartFreezeReq) (PartFreezeResp, error)
	PartitionStatus(ctx context.Context, req PartStatusReq) (PartStatusResp, error)
	ActivatePartition(ctx context.Context, req PartActivateReq, cpVerify func() error) (PartActivateResp, error)
	UnfreezePartition(ctx context.Context, req PartUnfreezeReq) (PartUnfreezeResp, error)
	ReclaimPartition(ctx context.Context, req PartReclaimReq) (PartReclaimResp, error)
}

var (
	_ partitionMoveGroup = (*KVGroup)(nil)
	_ partitionMoveGroup = (*QueueGroup)(nil)
)

func mountedPartitionMoveGroup(ms *mountedShard) partitionMoveGroup {
	if ms == nil {
		return nil
	}
	if ms.kvGroup != nil {
		return ms.kvGroup
	}
	if ms.queueGroup != nil {
		return ms.queueGroup
	}
	return nil
}

func isPartitionMoveShardKind(kind ShardKind) bool {
	return kind == ShardKindKV || kind == ShardKindQueue
}

// lookupPrimaryPartitionMoveGroup resolves groupID to a mounted partition-move
// group (*KVGroup or *QueueGroup) on this node and enforces primary ownership
// (CheckPrimaryWrite for mutations, CheckPrimaryReadTerm for read-only
// migration queries).
func (n *Node) lookupPrimaryPartitionMoveGroup(groupID uint32, isWrite bool) (*mountedShard, partitionMoveGroup, uint64, error) {
	ms := n.mountedShardFast(groupID)
	grp := mountedPartitionMoveGroup(ms)
	if grp == nil || ms.replica == nil {
		var tableVer uint64
		if tbl := n.currentTable(); tbl != nil {
			tableVer = tbl.Version
		}
		return nil, nil, 0, &WrongShardError{
			ShardID:      groupID,
			TableVersion: tableVer,
			Reason:       "partition group not mounted on node",
		}
	}
	if isWrite {
		if err := ms.replica.CheckPrimaryWrite(); err != nil {
			return nil, nil, 0, err
		}
		return ms, grp, 0, nil
	}
	termBefore, err := ms.replica.CheckPrimaryReadTerm()
	if err != nil {
		return nil, nil, 0, err
	}
	return ms, grp, termBefore, nil
}

func (n *Node) handlePartSnapRead(ctx context.Context, payload []byte) (uint8, []byte, error) {
	req, err := DecodePartSnapReadReq(payload)
	if err != nil {
		return MsgPartSnapReadResp, EncodePartSnapReadResp(PartSnapReadResp{Err: EncodePartError(err)}), nil
	}
	ms, grp, termBefore, err := n.lookupPrimaryPartitionMoveGroup(req.GroupID, false)
	if err != nil {
		return MsgPartSnapReadResp, EncodePartSnapReadResp(PartSnapReadResp{Err: EncodePartError(err)}), nil
	}
	if req.CloseOnly {
		if kv, ok := grp.(*KVGroup); ok {
			if !req.PartitionID.Valid() {
				return MsgPartSnapReadResp, EncodePartSnapReadResp(PartSnapReadResp{Err: EncodePartError(partition.ErrInvalidPartitionID)}), nil
			}
			var closed []*partSnapReadSession
			kv.partMigMu.Lock()
			if req.SnapID != 0 {
				if s := kv.partSnapReads[req.SnapID]; s != nil && s.partID == req.PartitionID &&
					(!req.OwnershipEpoch.Valid() || s.epoch == req.OwnershipEpoch) {
					delete(kv.partSnapReads, req.SnapID)
					closed = append(closed, s)
				}
			} else {
				for id, s := range kv.partSnapReads {
					if s.partID == req.PartitionID &&
						(!req.OwnershipEpoch.Valid() || s.epoch == req.OwnershipEpoch) {
						delete(kv.partSnapReads, id)
						closed = append(closed, s)
					}
				}
			}
			kv.partMigMu.Unlock()
			for _, s := range closed {
				s.closeLocked()
			}
			return MsgPartSnapReadResp, EncodePartSnapReadResp(PartSnapReadResp{
				SnapID:         req.SnapID,
				OwnershipEpoch: req.OwnershipEpoch,
				Done:           true,
			}), nil
		}
	}
	resp, err := grp.ReadPartitionSnapshotChunk(ctx, req)
	if err = recheckRead(ms, termBefore, err); err != nil {
		err = n.mapFencedError(req.GroupID, err)
		return MsgPartSnapReadResp, EncodePartSnapReadResp(PartSnapReadResp{Err: EncodePartError(err)}), nil
	}
	return MsgPartSnapReadResp, EncodePartSnapReadResp(resp), nil
}

func (n *Node) handlePartSnapInstall(ctx context.Context, payload []byte) (uint8, []byte, error) {
	req, err := DecodePartSnapInstallReq(payload)
	if err != nil {
		return MsgPartSnapInstallResp, EncodePartSnapInstallResp(PartSnapInstallResp{Err: EncodePartError(err)}), nil
	}
	ms, grp, _, err := n.lookupPrimaryPartitionMoveGroup(req.GroupID, true)
	if err != nil {
		return MsgPartSnapInstallResp, EncodePartSnapInstallResp(PartSnapInstallResp{Err: EncodePartError(err)}), nil
	}
	// Defense-in-depth: reject stale epochs against the node's known
	// table before acquiring migMu or fanning out to followers.
	if tbl := n.currentTable(); tbl != nil {
		if row, ok := tbl.Partition(req.PartitionID); ok && req.ExpectedEpoch < row.OwnershipEpoch {
			return MsgPartSnapInstallResp, EncodePartSnapInstallResp(PartSnapInstallResp{Err: EncodePartError(ErrPartStaleEpoch)}), nil
		}
	}
	// Validate all primary guards inside migMu before fanning out
	// MsgPartSnapStageReq to RF3 followers, then commit the snap-install op.
	resp, err := grp.InstallPartitionSnapshotChunkWithFollowers(ctx, req, func(fctx context.Context, freq PartSnapInstallReq) error {
		return n.fanOutPartSnapStageToFollowers(fctx, ms, freq)
	})
	if err != nil {
		err = n.mapFencedError(req.GroupID, err)
		return MsgPartSnapInstallResp, EncodePartSnapInstallResp(PartSnapInstallResp{Err: EncodePartError(err)}), nil
	}
	return MsgPartSnapInstallResp, EncodePartSnapInstallResp(resp), nil
}

// fanOutPartSnapStageToFollowers forwards req to every other InSync peer of
// req.GroupID (and best-effort to Expanding peers) using MsgPartSnapStageReq
// (replication lane 1..31, bulk stream) tagged with the primary's current term.
// Fails closed if any InSync peer address cannot be resolved, cancelling sibling
// goroutines on the first InSync error.
func (n *Node) fanOutPartSnapStageToFollowers(ctx context.Context, ms *mountedShard, req PartSnapInstallReq) error {
	if n.transport == nil {
		return nil
	}
	tbl := n.currentTable()
	if tbl == nil {
		return nil
	}
	sr, ok := tbl.Shard(req.GroupID)
	if !ok {
		return nil
	}
	inSyncSeen := make(map[string]struct{}, len(sr.InSync))
	var inSyncAddrs []string
	for _, peerID := range sr.InSync {
		inSyncSeen[peerID] = struct{}{}
		if peerID == n.cfg.NodeID {
			continue
		}
		node, exists := tbl.Nodes[peerID]
		if !exists || node.Addr == "" {
			return fmt.Errorf("%w: missing address for InSync peer %s of group %d", ErrPeerUnavailable, peerID, req.GroupID)
		}
		inSyncAddrs = append(inSyncAddrs, node.Addr)
	}
	var expandingAddrs []string
	for _, peerID := range sr.Expanding {
		if peerID == n.cfg.NodeID {
			continue
		}
		if _, already := inSyncSeen[peerID]; already {
			continue
		}
		if node, exists := tbl.Nodes[peerID]; exists && node.Addr != "" {
			expandingAddrs = append(expandingAddrs, node.Addr)
		}
	}
	if len(inSyncAddrs) == 0 && len(expandingAddrs) == 0 {
		return nil
	}
	term, err := ms.replica.CheckPrimaryReadTerm()
	if err != nil {
		return err
	}
	reqBytes := EncodePartSnapInstallReq(req)
	wirePayload := make([]byte, 8+len(reqBytes))
	binary.LittleEndian.PutUint64(wirePayload[0:8], term)
	copy(wirePayload[8:], reqBytes)

	fanCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	sendToPeer := func(callCtx context.Context, peerAddr string) error {
		respID, respBytes, callErr := n.transport.CallBulk(callCtx, peerAddr, MsgPartSnapStageReq, wirePayload)
		if callErr != nil {
			return callErr
		}
		if respID != MsgPartSnapStageResp {
			return fmt.Errorf("%w: unexpected part snap stage response id %d", ErrInvalidMessage, respID)
		}
		resp, decErr := DecodePartSnapInstallResp(respBytes)
		if decErr != nil {
			return decErr
		}
		return resp.Err.Err()
	}

	var (
		inSyncWG sync.WaitGroup
		expWG    sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)
	for _, addr := range inSyncAddrs {
		peerAddr := addr
		inSyncWG.Add(1)
		go func() {
			defer inSyncWG.Done()
			if peerErr := sendToPeer(fanCtx, peerAddr); peerErr != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = peerErr
					cancel()
				}
				errMu.Unlock()
			}
		}()
	}
	if len(expandingAddrs) > 0 {
		expCtx, expCancel := withClockTimeout(fanCtx, n.clock, 250*time.Millisecond)
		defer expCancel()
		for _, addr := range expandingAddrs {
			peerAddr := addr
			expWG.Add(1)
			go func() {
				defer expWG.Done()
				// Best-effort pre-staging for expanding replicas; bounded so a hung
				// expanding peer can never stall InSync snapshot staging.
				_ = sendToPeer(expCtx, peerAddr)
			}()
		}
		inSyncWG.Wait()
		expWG.Wait()
	} else {
		inSyncWG.Wait()
	}
	return firstErr
}

// handlePartSnapStageFollower processes an internal MsgPartSnapStageReq from
// the group primary, validating follower mode and term equality both upfront
// and inside snapImportMu + PauseAndDrainApply before ImportPartition.
func (n *Node) handlePartSnapStageFollower(ctx context.Context, payload []byte) (uint8, []byte, error) {
	if len(payload) < 8 {
		err := fmt.Errorf("%w: part snap stage payload too short (%d bytes)", ErrInvalidMessage, len(payload))
		return MsgPartSnapStageResp, EncodePartSnapInstallResp(PartSnapInstallResp{Err: EncodePartError(err)}), nil
	}
	term := binary.LittleEndian.Uint64(payload[0:8])
	req, err := DecodePartSnapInstallReq(payload[8:])
	if err != nil {
		return MsgPartSnapStageResp, EncodePartSnapInstallResp(PartSnapInstallResp{Err: EncodePartError(err)}), nil
	}
	ms := n.mountedShardFast(req.GroupID)
	grp := mountedPartitionMoveGroup(ms)
	if grp == nil || ms.replica == nil {
		var tableVer uint64
		if tbl := n.currentTable(); tbl != nil {
			tableVer = tbl.Version
		}
		err = &WrongShardError{
			ShardID:      req.GroupID,
			TableVersion: tableVer,
			Reason:       "partition group not mounted on follower",
		}
		return MsgPartSnapStageResp, EncodePartSnapInstallResp(PartSnapInstallResp{Err: EncodePartError(err)}), nil
	}
	verifyFollower := func() error {
		if ms.replica.Mode() != ModeFollower {
			return ErrNotPrimary
		}
		if term == 0 || ms.replica.CurrentTerm() != term {
			return ErrTermStale
		}
		return nil
	}
	resp, err := grp.StagePartitionSnapshotChunkWithVerify(ctx, req, verifyFollower)
	if err != nil {
		return MsgPartSnapStageResp, EncodePartSnapInstallResp(PartSnapInstallResp{Err: EncodePartError(err)}), nil
	}
	return MsgPartSnapStageResp, EncodePartSnapInstallResp(resp), nil
}

func (n *Node) handlePartTailFetch(ctx context.Context, payload []byte) (uint8, []byte, error) {
	req, err := DecodePartTailFetchReq(payload)
	if err != nil {
		return MsgPartTailFetchResp, EncodePartTailFetchResp(PartTailFetchResp{Err: EncodePartError(err)}), nil
	}
	ms, grp, termBefore, err := n.lookupPrimaryPartitionMoveGroup(req.GroupID, false)
	if err != nil {
		return MsgPartTailFetchResp, EncodePartTailFetchResp(PartTailFetchResp{Err: EncodePartError(err)}), nil
	}
	resp, err := grp.FetchPartitionTail(ctx, req)
	if err = recheckRead(ms, termBefore, err); err != nil {
		err = n.mapFencedError(req.GroupID, err)
		return MsgPartTailFetchResp, EncodePartTailFetchResp(PartTailFetchResp{Err: EncodePartError(err)}), nil
	}
	return MsgPartTailFetchResp, EncodePartTailFetchResp(resp), nil
}

func (n *Node) handlePartTailInstall(ctx context.Context, payload []byte) (uint8, []byte, error) {
	req, err := DecodePartTailInstallReq(payload)
	if err != nil {
		return MsgPartTailInstallResp, EncodePartTailInstallResp(PartTailInstallResp{Err: EncodePartError(err)}), nil
	}
	_, grp, _, err := n.lookupPrimaryPartitionMoveGroup(req.GroupID, true)
	if err != nil {
		return MsgPartTailInstallResp, EncodePartTailInstallResp(PartTailInstallResp{Err: EncodePartError(err)}), nil
	}
	// Defense-in-depth (P1-3): reject stale epochs against the node's known table.
	if tbl := n.currentTable(); tbl != nil {
		if row, ok := tbl.Partition(req.PartitionID); ok && req.ExpectedEpoch < row.OwnershipEpoch {
			return MsgPartTailInstallResp, EncodePartTailInstallResp(PartTailInstallResp{Err: EncodePartError(ErrPartStaleEpoch)}), nil
		}
	}
	resp, err := grp.InstallPartitionTail(ctx, req)
	if err != nil {
		err = n.mapFencedError(req.GroupID, err)
		return MsgPartTailInstallResp, EncodePartTailInstallResp(PartTailInstallResp{Err: EncodePartError(err)}), nil
	}
	return MsgPartTailInstallResp, EncodePartTailInstallResp(resp), nil
}

func (n *Node) handlePartFreeze(ctx context.Context, payload []byte) (uint8, []byte, error) {
	req, err := DecodePartFreezeReq(payload)
	if err != nil {
		return MsgPartFreezeResp, EncodePartFreezeResp(PartFreezeResp{Err: EncodePartError(err)}), nil
	}
	_, grp, _, err := n.lookupPrimaryPartitionMoveGroup(req.GroupID, true)
	if err != nil {
		return MsgPartFreezeResp, EncodePartFreezeResp(PartFreezeResp{Err: EncodePartError(err)}), nil
	}
	resp, err := grp.FreezePartition(ctx, req)
	if err != nil {
		err = n.mapFencedError(req.GroupID, err)
		return MsgPartFreezeResp, EncodePartFreezeResp(PartFreezeResp{Err: EncodePartError(err)}), nil
	}
	return MsgPartFreezeResp, EncodePartFreezeResp(resp), nil
}

func (n *Node) handlePartStatus(ctx context.Context, payload []byte) (uint8, []byte, error) {
	req, err := DecodePartStatusReq(payload)
	if err != nil {
		return MsgPartStatusResp, EncodePartStatusResp(PartStatusResp{Err: EncodePartError(err)}), nil
	}
	ms, grp, termBefore, err := n.lookupPrimaryPartitionMoveGroup(req.GroupID, false)
	if err != nil {
		return MsgPartStatusResp, EncodePartStatusResp(PartStatusResp{Err: EncodePartError(err)}), nil
	}
	resp, err := grp.PartitionStatus(ctx, req)
	if err = recheckRead(ms, termBefore, err); err != nil {
		err = n.mapFencedError(req.GroupID, err)
		return MsgPartStatusResp, EncodePartStatusResp(PartStatusResp{Err: EncodePartError(err)}), nil
	}
	return MsgPartStatusResp, EncodePartStatusResp(resp), nil
}

func (n *Node) handlePartActivate(ctx context.Context, payload []byte) (uint8, []byte, error) {
	req, err := DecodePartActivateReq(payload)
	if err != nil {
		return MsgPartActivateResp, EncodePartActivateResp(PartActivateResp{Err: EncodePartError(err)}), nil
	}
	_, grp, _, err := n.lookupPrimaryPartitionMoveGroup(req.GroupID, true)
	if err != nil {
		return MsgPartActivateResp, EncodePartActivateResp(PartActivateResp{Err: EncodePartError(err)}), nil
	}
	cpVerify := func() error {
		return n.verifyPartitionActivateAgainstCP(ctx, req)
	}
	resp, err := grp.ActivatePartition(ctx, req, cpVerify)
	if err != nil {
		err = n.mapFencedError(req.GroupID, err)
		return MsgPartActivateResp, EncodePartActivateResp(PartActivateResp{Err: EncodePartError(err)}), nil
	}
	return MsgPartActivateResp, EncodePartActivateResp(resp), nil
}

// fetchAuthoritativeTable performs a strictly linearizable read of the
// committed routing table from the current coordinator leader (local
// GetAuthoritativeTable when this node is leader, or linearizable
// MsgGetTableReq over CallBulk following *NotLeaderError redirects across
// voters). It NEVER calls RemoteCoordinator.RefreshTable and NEVER falls back
// to cached/follower tables.
func (n *Node) fetchAuthoritativeTable(ctx context.Context) (*Table, error) {
	if n.coord == nil {
		return nil, errors.New("cluster: coordinator not configured for partition activation verification")
	}
	if authCoord, ok := n.coord.(interface {
		GetAuthoritativeTable(context.Context) (*Table, error)
	}); ok {
		tbl, err := authCoord.GetAuthoritativeTable(ctx)
		if err == nil {
			if tbl == nil {
				return nil, ErrPeerUnavailable
			}
			n.advanceTable(tbl, false)
			return tbl, nil
		}
		if !errors.Is(err, ErrNotLeader) {
			return nil, err
		}
	}

	if n.transport == nil {
		return nil, ErrNotLeader
	}

	// Build candidate voter addresses (leader hint first, then RemoteCoordinator
	// seeds, then known voters from the current table).
	tried := make(map[string]bool)
	queue := make([]string, 0, 8)
	enqueue := func(addr string) {
		if addr == "" || addr == n.cfg.Addr || tried[addr] {
			return
		}
		if !slices.Contains(queue, addr) {
			queue = append(queue, addr)
		}
	}
	enqueue(n.coord.LeaderAddr())
	if rc, ok := n.coord.(*RemoteCoordinator); ok {
		for _, addr := range rc.candidateAddrsCtx(ctx, false) {
			enqueue(addr)
		}
	}
	if cur := n.currentTable(); cur != nil {
		voterIDs := make([]string, 0, len(cur.Nodes))
		for id, nr := range cur.Nodes {
			if nr.Voter && !nr.Removed && nr.Addr != "" {
				voterIDs = append(voterIDs, id)
			}
		}
		slices.Sort(voterIDs)
		for _, id := range voterIDs {
			enqueue(cur.Nodes[id].Addr)
		}
	}

	var knownVer uint64
	if cur := n.currentTable(); cur != nil {
		knownVer = cur.Version
	}
	reqBytes := EncodeGetTableReq(GetTableReq{
		KnownVersion: knownVer,
		Linearizable: true,
	})

	var lastErr error
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		addr := queue[0]
		queue = queue[1:]
		if tried[addr] {
			continue
		}
		tried[addr] = true

		// Use CallBulk so large routing tables never trip MaxSmallFrameBytes.
		respID, respBytes, err := n.transport.CallBulk(ctx, addr, MsgGetTableReq, reqBytes)
		if err != nil {
			lastErr = err
			continue
		}
		if respID != MsgGetTableResp {
			lastErr = fmt.Errorf("%w: unexpected get-table response id %d", ErrInvalidMessage, respID)
			continue
		}
		tbl, leaderAddr, err := DecodeGetTableResp(respBytes)
		if err != nil {
			var nle *NotLeaderError
			if errors.As(err, &nle) && nle.LeaderAddr != "" && !tried[nle.LeaderAddr] && nle.LeaderAddr != n.cfg.Addr {
				queue = append([]string{nle.LeaderAddr}, queue...)
			} else if leaderAddr != "" && !tried[leaderAddr] && leaderAddr != n.cfg.Addr {
				queue = append([]string{leaderAddr}, queue...)
			}
			lastErr = err
			continue
		}
		if tbl == nil {
			lastErr = ErrPeerUnavailable
			continue
		}
		n.advanceTable(tbl, false)
		return tbl, nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, ErrNotLeader
}

// verifyPartitionActivateAgainstCP enforces the ClusterPartitionMove.tla
// ActivateDest hard CP-epoch fence so a delayed MsgPartActivateReq after
// RecoverDeadDest rollback never activates a stale destination.
func (n *Node) verifyPartitionActivateAgainstCP(ctx context.Context, req PartActivateReq) error {
	tbl, err := n.fetchAuthoritativeTable(ctx)
	if err != nil {
		return err
	}
	row, ok := tbl.Partition(req.PartitionID)
	if !ok {
		return fmt.Errorf("%w: partition %d not found in CP table", ErrPartNotFound, req.PartitionID)
	}
	if row.OwnerGroupID != req.GroupID || row.OwnershipEpoch != req.Epoch {
		return fmt.Errorf("%w: CP owner=(group=%d, epoch=%d) != activate=(group=%d, epoch=%d)",
			ErrPartStaleEpoch, row.OwnerGroupID, row.OwnershipEpoch, req.GroupID, req.Epoch)
	}
	if row.Migration == nil || row.Migration.Aborting || row.Migration.TargetGroupID != req.GroupID {
		return fmt.Errorf("%w: CP migration not active for target group %d at epoch %d",
			ErrPartStaleEpoch, req.GroupID, req.Epoch)
	}
	if req.TargetGen > 0 && row.Migration.TargetGen != req.TargetGen {
		return fmt.Errorf("%w: CP target_gen %d != activate target_gen %d",
			ErrPartStaleEpoch, row.Migration.TargetGen, req.TargetGen)
	}
	return nil
}

func (n *Node) handlePartUnfreeze(ctx context.Context, payload []byte) (uint8, []byte, error) {
	req, err := DecodePartUnfreezeReq(payload)
	if err != nil {
		return MsgPartUnfreezeResp, EncodePartUnfreezeResp(PartUnfreezeResp{Err: EncodePartError(err)}), nil
	}
	_, grp, _, err := n.lookupPrimaryPartitionMoveGroup(req.GroupID, true)
	if err != nil {
		return MsgPartUnfreezeResp, EncodePartUnfreezeResp(PartUnfreezeResp{Err: EncodePartError(err)}), nil
	}
	resp, err := grp.UnfreezePartition(ctx, req)
	if err != nil {
		err = n.mapFencedError(req.GroupID, err)
		return MsgPartUnfreezeResp, EncodePartUnfreezeResp(PartUnfreezeResp{Err: EncodePartError(err)}), nil
	}
	return MsgPartUnfreezeResp, EncodePartUnfreezeResp(resp), nil
}

func (n *Node) handlePartReclaim(ctx context.Context, payload []byte) (uint8, []byte, error) {
	req, err := DecodePartReclaimReq(payload)
	if err != nil {
		return MsgPartReclaimResp, EncodePartReclaimResp(PartReclaimResp{Err: EncodePartError(err)}), nil
	}
	_, grp, _, err := n.lookupPrimaryPartitionMoveGroup(req.GroupID, true)
	if err != nil {
		return MsgPartReclaimResp, EncodePartReclaimResp(PartReclaimResp{Err: EncodePartError(err)}), nil
	}
	resp, err := grp.ReclaimPartition(ctx, req)
	if err != nil {
		err = n.mapFencedError(req.GroupID, err)
		return MsgPartReclaimResp, EncodePartReclaimResp(PartReclaimResp{Err: EncodePartError(err)}), nil
	}
	return MsgPartReclaimResp, EncodePartReclaimResp(resp), nil
}

// handleAdminMovePartition processes MsgAdminMovePartition on the coordinator
// leader, initiating a live partition migration via Controller.StartPartitionMove
// (or direct CmdPartitionStartMigration fallback if no Controller is attached)
// and returning *NotLeaderError redirects on non-leader nodes.
func (n *Node) handleAdminMovePartition(ctx context.Context, payload []byte) (uint8, []byte, error) {
	req, err := DecodeAdminMovePartitionReq(payload)
	if err != nil {
		return MsgAdminMovePartition, EncodeAdminMovePartitionResp(AdminMovePartitionResp{Err: EncodeWireError(err)}), nil
	}
	if !req.PartitionID.Valid() {
		return MsgAdminMovePartition, EncodeAdminMovePartitionResp(AdminMovePartitionResp{
			Err: EncodeWireError(fmt.Errorf("%w: invalid partition id %d", ErrInvalidCommand, req.PartitionID)),
		}), nil
	}
	if req.TargetGroupID == 0 {
		return MsgAdminMovePartition, EncodeAdminMovePartitionResp(AdminMovePartitionResp{
			Err: EncodeWireError(fmt.Errorf("%w: target group id must be > 0", ErrInvalidCommand)),
		}), nil
	}
	if err := n.requireCoordinatorLeader(); err != nil {
		return MsgAdminMovePartition, EncodeAdminMovePartitionResp(AdminMovePartitionResp{Err: EncodeWireError(err)}), nil
	}
	encodeAdminPartResp := func(e error) (uint8, []byte, error) {
		if errors.Is(e, ErrNotLeader) {
			e = &NotLeaderError{LeaderAddr: n.coord.LeaderAddr()}
		} else if errors.Is(e, ErrPartitionNotFound) && !errors.Is(e, ErrPartNotFound) {
			e = fmt.Errorf("%w: %s", ErrPartNotFound, e.Error())
		}
		return MsgAdminMovePartition, EncodeAdminMovePartitionResp(AdminMovePartitionResp{Err: EncodeWireError(e)}), nil
	}
	if n.cfg.Controller != nil {
		err = n.cfg.Controller.StartPartitionMove(ctx, req.PartitionID, req.TargetGroupID)
		return encodeAdminPartResp(err)
	}
	tbl := n.coord.Table()
	if tbl == nil {
		return encodeAdminPartResp(fmt.Errorf("%w: routing table unavailable", ErrInvalidCommand))
	}
	row, ok := tbl.Partition(req.PartitionID)
	if !ok {
		return encodeAdminPartResp(fmt.Errorf("%w: partition %d", ErrPartNotFound, req.PartitionID))
	}
	if row.Migration != nil {
		return encodeAdminPartResp(fmt.Errorf("%w: partition %d already has an active migration", ErrInvalidCommand, req.PartitionID))
	}
	_, err = n.coord.Propose(ctx, Command{
		Type:                   CmdPartitionStartMigration,
		PartitionID:            req.PartitionID,
		ExpectedOwnershipEpoch: row.OwnershipEpoch,
		TargetGroupID:          req.TargetGroupID,
	})
	return encodeAdminPartResp(err)
}

// -----------------------------------------------------------------------------
// TransportPartitionMoveClient (implements PartitionMoveTransport)
// -----------------------------------------------------------------------------

// TransportPartitionMoveClient implements PartitionMoveTransport over an
// RPCTransport by resolving each target group's current primary address from
// tableFn. Control RPCs use Call; bulk data-transfer RPCs (SnapRead,
// SnapInstall, TailFetch, TailInstall) use CallBulk.
type TransportPartitionMoveClient struct {
	tableFn   func() *Table
	transport RPCTransport
}

var _ PartitionMoveTransport = (*TransportPartitionMoveClient)(nil)

// NewTransportPartitionMoveClient constructs a PartitionMoveTransport backed by
// tableFn and transport.
func NewTransportPartitionMoveClient(tableFn func() *Table, transport RPCTransport) *TransportPartitionMoveClient {
	return &TransportPartitionMoveClient{
		tableFn:   tableFn,
		transport: transport,
	}
}

func (c *TransportPartitionMoveClient) resolvePrimaryAddr(groupID uint32) (string, error) {
	if c == nil || c.transport == nil {
		return "", fmt.Errorf("%w: partition move transport unavailable", ErrPeerUnavailable)
	}
	if c.tableFn == nil {
		return "", fmt.Errorf("%w: routing table getter unavailable", ErrPeerUnavailable)
	}
	tbl := c.tableFn()
	if tbl == nil {
		return "", fmt.Errorf("%w: routing table unavailable", ErrPeerUnavailable)
	}
	sr, ok := tbl.Shard(groupID)
	if !ok || !isPartitionMoveShardKind(sr.Kind) {
		return "", fmt.Errorf("%w: group %d", ErrShardNotFound, groupID)
	}
	if sr.Primary == "" {
		return "", fmt.Errorf("%w: group %d has no primary", ErrPeerUnavailable, groupID)
	}
	node, ok := tbl.Nodes[sr.Primary]
	if !ok || node.Addr == "" {
		return "", fmt.Errorf("%w: primary node %s for group %d has no address", ErrPeerUnavailable, sr.Primary, groupID)
	}
	return node.Addr, nil
}

func (c *TransportPartitionMoveClient) call(
	ctx context.Context,
	groupID uint32,
	bulk bool,
	reqID, wantRespID uint8,
	payload []byte,
) ([]byte, error) {
	addr, err := c.resolvePrimaryAddr(groupID)
	if err != nil {
		return nil, err
	}
	var (
		respID    uint8
		respBytes []byte
	)
	if bulk {
		respID, respBytes, err = c.transport.CallBulk(ctx, addr, reqID, payload)
	} else {
		respID, respBytes, err = c.transport.Call(ctx, addr, reqID, payload)
	}
	if err != nil {
		return nil, err
	}
	if respID != wantRespID {
		return nil, fmt.Errorf("%w: unexpected partition migration response id %d (want %d)", ErrInvalidMessage, respID, wantRespID)
	}
	return respBytes, nil
}

func (c *TransportPartitionMoveClient) ReadSnapshotChunk(ctx context.Context, groupID uint32, req PartSnapReadReq) (PartSnapReadResp, error) {
	if req.GroupID == 0 {
		req.GroupID = groupID
	}
	respBytes, err := c.call(ctx, groupID, true, MsgPartSnapReadReq, MsgPartSnapReadResp, EncodePartSnapReadReq(req))
	if err != nil {
		return PartSnapReadResp{}, err
	}
	return DecodePartSnapReadResp(respBytes)
}

func (c *TransportPartitionMoveClient) InstallSnapshotChunk(ctx context.Context, groupID uint32, req PartSnapInstallReq) (PartSnapInstallResp, error) {
	if req.GroupID == 0 {
		req.GroupID = groupID
	}
	respBytes, err := c.call(ctx, groupID, true, MsgPartSnapInstallReq, MsgPartSnapInstallResp, EncodePartSnapInstallReq(req))
	if err != nil {
		return PartSnapInstallResp{}, err
	}
	return DecodePartSnapInstallResp(respBytes)
}

func (c *TransportPartitionMoveClient) FetchTail(ctx context.Context, groupID uint32, req PartTailFetchReq) (PartTailFetchResp, error) {
	if req.GroupID == 0 {
		req.GroupID = groupID
	}
	respBytes, err := c.call(ctx, groupID, true, MsgPartTailFetchReq, MsgPartTailFetchResp, EncodePartTailFetchReq(req))
	if err != nil {
		return PartTailFetchResp{}, err
	}
	return DecodePartTailFetchResp(respBytes)
}

func (c *TransportPartitionMoveClient) InstallTail(ctx context.Context, groupID uint32, req PartTailInstallReq) (PartTailInstallResp, error) {
	if req.GroupID == 0 {
		req.GroupID = groupID
	}
	respBytes, err := c.call(ctx, groupID, true, MsgPartTailInstallReq, MsgPartTailInstallResp, EncodePartTailInstallReq(req))
	if err != nil {
		return PartTailInstallResp{}, err
	}
	return DecodePartTailInstallResp(respBytes)
}

func (c *TransportPartitionMoveClient) FreezePartition(ctx context.Context, groupID uint32, req PartFreezeReq) (PartFreezeResp, error) {
	if req.GroupID == 0 {
		req.GroupID = groupID
	}
	respBytes, err := c.call(ctx, groupID, false, MsgPartFreezeReq, MsgPartFreezeResp, EncodePartFreezeReq(req))
	if err != nil {
		return PartFreezeResp{}, err
	}
	return DecodePartFreezeResp(respBytes)
}

func (c *TransportPartitionMoveClient) PartitionStatus(ctx context.Context, groupID uint32, req PartStatusReq) (PartStatusResp, error) {
	if req.GroupID == 0 {
		req.GroupID = groupID
	}
	respBytes, err := c.call(ctx, groupID, false, MsgPartStatusReq, MsgPartStatusResp, EncodePartStatusReq(req))
	if err != nil {
		return PartStatusResp{}, err
	}
	return DecodePartStatusResp(respBytes)
}

func (c *TransportPartitionMoveClient) ActivatePartition(ctx context.Context, groupID uint32, req PartActivateReq) (PartActivateResp, error) {
	if req.GroupID == 0 {
		req.GroupID = groupID
	}
	respBytes, err := c.call(ctx, groupID, false, MsgPartActivateReq, MsgPartActivateResp, EncodePartActivateReq(req))
	if err != nil {
		return PartActivateResp{}, err
	}
	return DecodePartActivateResp(respBytes)
}

func (c *TransportPartitionMoveClient) UnfreezePartition(ctx context.Context, groupID uint32, req PartUnfreezeReq) (PartUnfreezeResp, error) {
	if req.GroupID == 0 {
		req.GroupID = groupID
	}
	respBytes, err := c.call(ctx, groupID, false, MsgPartUnfreezeReq, MsgPartUnfreezeResp, EncodePartUnfreezeReq(req))
	if err != nil {
		return PartUnfreezeResp{}, err
	}
	return DecodePartUnfreezeResp(respBytes)
}

func (c *TransportPartitionMoveClient) ReclaimPartition(ctx context.Context, groupID uint32, req PartReclaimReq) (PartReclaimResp, error) {
	if req.GroupID == 0 {
		req.GroupID = groupID
	}
	respBytes, err := c.call(ctx, groupID, false, MsgPartReclaimReq, MsgPartReclaimResp, EncodePartReclaimReq(req))
	if err != nil {
		return PartReclaimResp{}, err
	}
	return DecodePartReclaimResp(respBytes)
}

// -----------------------------------------------------------------------------
// ControllerPartitionHealth (implements PartitionGroupHealth)
// -----------------------------------------------------------------------------

// ControllerPartitionHealth implements PartitionGroupHealth using Controller's
// existing node and shard liveness checks against snapshotted (or live)
// coordinator reports.
type ControllerPartitionHealth struct {
	ctrl       *Controller
	hasSnap    bool
	snapReport map[string]NodeReportState
	snapMono   time.Duration
}

var _ PartitionGroupHealth = (*ControllerPartitionHealth)(nil)

// NewControllerPartitionHealth constructs a PartitionGroupHealth backed by ctrl.
func NewControllerPartitionHealth(ctrl *Controller) *ControllerPartitionHealth {
	return &ControllerPartitionHealth{ctrl: ctrl}
}

func newControllerPartitionHealthSnapshot(
	ctrl *Controller,
	reports map[string]NodeReportState,
	nowMono time.Duration,
) *ControllerPartitionHealth {
	return &ControllerPartitionHealth{
		ctrl:       ctrl,
		hasSnap:    true,
		snapReport: reports,
		snapMono:   nowMono,
	}
}

func (h *ControllerPartitionHealth) reportsAndNow() (map[string]NodeReportState, time.Duration) {
	if h.hasSnap {
		return h.snapReport, h.snapMono
	}
	return h.ctrl.coord.LatestReports(), h.ctrl.cfg.Clock.MonoNow()
}

// IsGroupAlive reports whether groupID still has a live electable replica
// quorum (including PreBarrierInSync while MinCommittedTerm < Term) with at
// least one non-degraded electable peer. Routine primary failover (PlanElect)
// or planned TransferPrimary keeps IsGroupAlive == true so transient election
// windows retry RPCs instead of aborting or rolling back healthy migrations.
func (h *ControllerPartitionHealth) IsGroupAlive(tbl *Table, groupID uint32) bool {
	if h == nil || h.ctrl == nil || h.ctrl.coord == nil || tbl == nil {
		return false
	}
	sr, ok := tbl.Shard(groupID)
	if !ok || !isPartitionMoveShardKind(sr.Kind) {
		return false
	}
	reports, nowMono := h.reportsAndNow()

	electable := make([]string, 0, len(sr.InSync)+len(sr.PreBarrierInSync))
	seen := make(map[string]struct{}, len(sr.InSync)+len(sr.PreBarrierInSync))
	addPeers := func(peers []string) {
		for _, id := range peers {
			if _, exists := seen[id]; exists {
				continue
			}
			seen[id] = struct{}{}
			electable = append(electable, id)
		}
	}
	addPeers(sr.InSync)
	if sr.MinCommittedTerm < sr.Term {
		addPeers(sr.PreBarrierInSync)
	}
	if len(electable) == 0 {
		return false
	}

	liveElectable := 0
	liveHealthy := 0
	for _, peerID := range electable {
		node, exists := tbl.Nodes[peerID]
		if !exists || node.Removed {
			continue
		}
		if !h.ctrl.isNodeLive(tbl, reports, peerID, nowMono) || !h.ctrl.reportBootMatches(tbl, reports, peerID) {
			continue
		}
		liveElectable++
		if !node.Degraded {
			liveHealthy++
		}
	}
	if liveHealthy == 0 {
		return false
	}
	quorum := len(sr.InSync)/2 + 1
	if len(sr.InSync) == 0 {
		quorum = 1
	}
	return liveElectable >= quorum
}

// IsGroupHealthyTarget reports whether groupID is healthy to accept a NEW
// migration or post-freeze retarget: requires an alive, boot-current,
// non-degraded, non-draining open primary at the table term plus live InSync
// quorum.
func (h *ControllerPartitionHealth) IsGroupHealthyTarget(tbl *Table, groupID uint32) bool {
	if h == nil || h.ctrl == nil || h.ctrl.coord == nil || tbl == nil {
		return false
	}
	sr, ok := tbl.Shard(groupID)
	if !ok || !isPartitionMoveShardKind(sr.Kind) || sr.Primary == "" || len(sr.InSync) == 0 {
		return false
	}
	if !slices.Contains(sr.InSync, sr.Primary) {
		return false
	}
	pNode, ok := tbl.Nodes[sr.Primary]
	if !ok || pNode.Removed || pNode.Degraded || pNode.Drain {
		return false
	}
	reports, nowMono := h.reportsAndNow()
	if !h.ctrl.isNodeLive(tbl, reports, sr.Primary, nowMono) ||
		!tbl.IsPrimaryBootCurrent(groupID) ||
		!h.ctrl.reportBootMatches(tbl, reports, sr.Primary) {
		return false
	}
	pRep, ok := reports[sr.Primary]
	if !ok {
		return false
	}
	pSR, hasSR := pRep.Report.Shards[groupID]
	if !hasSR || !pSR.Open || pSR.Role != "primary" || pSR.NeedsCatchup || (pSR.Term != 0 && pSR.Term != sr.Term) {
		return false
	}

	liveInSync := 0
	for _, peerID := range sr.InSync {
		node, exists := tbl.Nodes[peerID]
		if !exists || node.Removed {
			continue
		}
		if !h.ctrl.isNodeLive(tbl, reports, peerID, nowMono) || !h.ctrl.reportBootMatches(tbl, reports, peerID) {
			continue
		}
		liveInSync++
	}
	quorum := len(sr.InSync)/2 + 1
	return liveInSync >= quorum
}

// PickRetargetGroup selects a healthy alternate group matching row.Kind
// (excluding SrcGroupID and TargetGroupID), preferring the candidate hosting
// the fewest partitions of that kind (breaking ties by smallest GroupID).
func (h *ControllerPartitionHealth) PickRetargetGroup(tbl *Table, row PartitionRow) (uint32, bool) {
	if h == nil || h.ctrl == nil || tbl == nil || row.Migration == nil {
		return 0, false
	}
	var baseGIDs []uint32
	switch row.Kind {
	case ShardKindKV:
		baseGIDs = tbl.KVShardIDs
	case ShardKindQueue:
		baseGIDs = tbl.QueueShardIDs
	default:
		return 0, false
	}
	partCounts := make(map[uint32]int, len(baseGIDs))
	for _, pr := range tbl.Partitions {
		if pr.Kind == row.Kind {
			partCounts[pr.OwnerGroupID]++
		}
	}
	gids := slices.Clone(baseGIDs)
	slices.Sort(gids)

	var (
		bestGID   uint32
		bestCount int
		found     bool
	)
	for _, gid := range gids {
		if gid == row.Migration.SrcGroupID || gid == row.Migration.TargetGroupID {
			continue
		}
		if !h.IsGroupHealthyTarget(tbl, gid) {
			continue
		}
		cnt := partCounts[gid]
		if !found || cnt < bestCount {
			bestGID = gid
			bestCount = cnt
			found = true
		}
	}
	return bestGID, found
}

func tableHasActivePartitionMigration(tbl *Table) bool {
	if tbl == nil || len(tbl.Partitions) == 0 {
		return false
	}
	for _, row := range tbl.Partitions {
		if row.Migration != nil {
			return true
		}
	}
	return false
}

// partitionMoveStepContext unconditionally caps each partition-migration step
// to <= stepSyncRPCBudget (2s) while respecting any tighter caller deadline.
func (c *Controller) partitionMoveStepContext(ctx context.Context) (context.Context, context.CancelFunc) {
	const budget = 2 * time.Second
	return withClockTimeout(ctx, c.cfg.Clock, budget)
}
