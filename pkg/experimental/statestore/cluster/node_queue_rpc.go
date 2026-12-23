package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
)

func (n *Node) validateQueueShardByGroupBase(hdr ClientHeader, groupScope [16]byte, isWrite bool) (*mountedShard, *Table, uint64, error) {
	return n.validateShardAccess(hdr, isWrite, shardAccessSpec{
		kind:             ShardKindQueue,
		routeReason:      "queue group routes to a different shard",
		notMountedReason: "queue shard not mounted on node",
		route: func(tbl *Table) (uint32, bool) {
			expected, ok := tbl.RouteQueueGroup(groupScope)
			return expected.ShardID, ok
		},
	})
}

func (n *Node) validateQueueShardByLeaseBase(hdr ClientHeader, leaseToken uint64, isWrite bool) (*mountedShard, *Table, uint64, error) {
	if leaseToken == 0 {
		return nil, n.currentTable(), 0, stqueue.ErrInvalidArg
	}
	return n.validateShardAccess(hdr, isWrite, shardAccessSpec{
		kind:             ShardKindQueue,
		routeReason:      "queue lease token routes to a different shard",
		notMountedReason: "queue shard not mounted on node",
		route: func(tbl *Table) (uint32, bool) {
			expected, ok := tbl.RouteQueueLease(leaseToken)
			return expected.ShardID, ok
		},
		extraHeaderCheck: func(tableVer uint64) error {
			if tokenShard := stqueue.ShardIDFromLeaseToken(leaseToken); tokenShard != hdr.ShardID {
				return &WrongShardError{
					ShardID:         hdr.ShardID,
					ExpectedShardID: tokenShard,
					TableVersion:    tableVer,
					Reason:          "queue lease token shard prefix mismatches header shard",
				}
			}
			return nil
		},
	})
}

func (n *Node) validateQueueShardDirectBase(hdr ClientHeader, isWrite bool) (*mountedShard, *Table, uint64, error) {
	return n.validateShardAccess(hdr, isWrite, shardAccessSpec{
		kind:             ShardKindQueue,
		routeReason:      "shard is not a queue shard",
		notMountedReason: "queue shard not mounted on node",
	})
}


func queueScopeFromPath(p stqueue.ScopePath) [16]byte {
	var zero [16]byte
	switch {
	case p.L1 != zero:
		return p.L1
	case p.L2 != zero:
		return p.L2
	case p.L3 != zero:
		return p.L3
	default:
		return p.L4
	}
}

func queueNonZero16(primary, fallback [16]byte) [16]byte {
	var zero [16]byte
	if primary != zero {
		return primary
	}
	return fallback
}

func queueScopeFromOptPointer(ptr *stqueue.PointerKey, fallback [16]byte) [16]byte {
	if ptr != nil {
		if sc := queueScopeFromPath(ptr.Scope); sc != ([16]byte{}) {
			return sc
		}
	}
	return fallback
}

func newQueueOutcome(scope, group [16]byte, writeBytes int64) clientRPCOutcome {
	var zero [16]byte
	out := clientRPCOutcome{
		shardKind:  ShardKindQueue,
		namespace:  "queue",
		writeBytes: writeBytes,
	}
	if scope != zero {
		out.queueScope = scope
		out.hasQueueScope = true
	}
	if group != zero {
		out.queueGroup = group
		out.hasQueueGroup = true
	}
	return out
}

func (out *clientRPCOutcome) attributeQueue(scope stqueue.ScopePath) {
	out.attribution.FunctionID = scope.L4
	out.attribution.AppID = scope.L3
	if scope.L1 != ([16]byte{}) {
		out.queueScope = scope.L1
		out.hasQueueScope = true
	}
}

func queueDecodeErrOutcome(err error) clientRPCOutcome {
	return clientRPCOutcome{
		shardKind: ShardKindQueue,
		namespace: "queue",
		wireErr:   err,
	}
}

// --- Wire LeaseToken Conversion Helpers ---

// wireLeaseTokenFromQueue converts a v2 partition-local token (tag 0x1
// replicated or tag 0x2 volatile) into the shard-prefixed uint64 wire format
// expected by legacy Client.Queue* lease routing.
//
// Preconditions enforced by Table.Apply(CmdInit/CmdAddShards) and queuev2:
//   - shardID <= stqueue.MaxLegacyLeaseShardID (top 20 bits carry shardID).
//   - Replicated PartitionSeq <= stqueue.LeaseTokenReplicatedSeqMask (43 bits);
//     bit 43 is reserved for the volatile flag, so an out-of-range seq passes
//     through unmasked rather than silently aliasing a lower sequence.
//   - Volatile sequence <= stqueue.LeaseTokenVolatileSeqMask (35 bits).
func wireLeaseTokenFromQueue(shardID uint32, v2Tok uint64) uint64 {
	if v2Tok == 0 {
		return 0
	}
	if uint64(shardID) > stqueue.MaxLegacyLeaseShardID {
		return v2Tok
	}
	prefix := stqueue.LeaseTokenPrefixForShard(shardID)
	if seq, ok := stqueue.ParseLocalReplicatedToken(v2Tok); ok {
		if uint64(seq) > stqueue.LeaseTokenReplicatedSeqMask {
			return v2Tok
		}
		return prefix | uint64(seq)
	}
	if termTag, seq, ok := stqueue.ParseLocalVolatileToken(v2Tok); ok {
		return stqueue.FormatVolatileLeaseToken(prefix, termTag, seq)
	}
	return v2Tok
}

// queueTokenFromWire decodes a shard-prefixed uint64 wire lease token back
// into a versioned v2 local lease token. Already-versioned v2 tokens pass
// through unchanged.
func queueTokenFromWire(wireTok uint64) uint64 {
	if wireTok == 0 {
		return 0
	}
	if stqueue.IsValidLocalToken(wireTok) {
		return wireTok
	}
	if stqueue.IsVolatileLeaseToken(wireTok) {
		termTag := stqueue.TermTagFromVolatileLeaseToken(wireTok)
		seq := wireTok & stqueue.LeaseTokenVolatileSeqMask
		if tok, err := stqueue.FormatLocalVolatileToken(termTag, seq); err == nil {
			return tok
		}
		return wireTok
	}
	seq := wireTok & stqueue.LeaseTokenReplicatedSeqMask
	if seq == 0 {
		return wireTok
	}
	if tok, err := stqueue.FormatLocalReplicatedToken(partition.PartitionSeq(seq)); err == nil {
		return tok
	}
	return wireTok
}

// batchFailureIndex returns the index of the error that represents a batch in
// which every partition failed.  an unknown outcome has priority.  a retryable
// error in its place makes the client send the batch again, and the items that
// were committed the first time then fail as invalid leases.
func batchFailureIndex(errs []error) int {
	for i, err := range errs {
		if errors.Is(err, engine.ErrMutationOutcomeUnknown) || errors.Is(err, stqueue.ErrMutationOutcomeUnknown) {
			return i
		}
	}
	return 0
}

func encodeClaimedItemsWireTokens(shardID uint32, items []stqueue.ClaimedItem) {
	for i := range items {
		items[i].LeaseToken = wireLeaseTokenFromQueue(shardID, items[i].LeaseToken)
	}
}

// releaseUnsentClaim returns the items of a claim response that is not sent.
// without it the items stay leased until the TTL ends, and no worker has them.
// call it before the nonce is released.  a retry must not read the cached
// response after its leases are gone.
func (n *Node) releaseUnsentClaim(ctx context.Context, ms *mountedShard, nonce queueengine.ClaimWorkNonceKey, ptr stqueue.PointerKey, items []stqueue.ClaimedItem) {
	if ms == nil || ms.queueGroup == nil || len(items) == 0 {
		return
	}
	g := ms.queueGroup
	tok := items[0].LogicalToken
	if part := g.partition(tok.PartitionID); part != nil {
		part.ensureClaimReplay(g.markDirty).Delete(nonce)
	}
	if items[0].Provisional {
		// the engine compares local tokens, not tokens in wire format.
		for i := range items {
			items[i].LeaseToken = items[i].LogicalToken.Token
		}
		g.ReleaseVolatileTokens(tok.PartitionID, items)
		return
	}
	req := stqueue.UnclaimAndParkReq{
		Pointer: ptr,
		Items:   make([]stqueue.AckLeaseReq, len(items)),
	}
	for i := range items {
		req.Items[i] = stqueue.AckLeaseReq{
			ItemIDHash:   items[i].ItemIDHash,
			LeaseToken:   items[i].LogicalToken.Token,
			LogicalToken: items[i].LogicalToken,
			ClientID:     items[i].ClientID,
		}
	}
	if err := g.UnclaimAndPark(ctx, tok.PartitionID, tok.OwnershipEpoch, req); err != nil {
		n.log().Warn("cluster: unsent claim stays leased until its TTL ends",
			"node_id", n.cfg.NodeID,
			"shard_id", ms.shardID,
			"partition_id", tok.PartitionID,
			"items", len(items),
			"err", err,
		)
	}
}

// --- QueueGroup Validation, Partition Resolution & ClaimWorkNode Adapter ---

// validateQueueLocalPartition checks authoritative local QueueGroup state
// for partID before trusting cached node table ownership, so a stale node table
// never mis-rejects a locally owned partition or hides a local freeze/reclaim.
// Returns (handled=true, ms, tbl, termBefore, err) when local state decides the
// outcome, or handled=false to fall back to table routing.
func (n *Node) validateQueueLocalPartition(
	hdr ClientHeader,
	partID partition.PartitionID,
	tbl *Table,
	isWrite bool,
) (handled bool, ms *mountedShard, outTbl *Table, termBefore uint64, err error) {
	if !partID.Valid() {
		return false, nil, tbl, 0, nil
	}
	mounted := n.mountedShardFast(hdr.ShardID)
	if mounted == nil || mounted.queueGroup == nil {
		return false, nil, tbl, 0, nil
	}
	info := mounted.queueGroup.localPartitionInfo(partID)
	var (
		tblRow    PartitionRow
		hasTblRow bool
	)
	if tbl != nil {
		tblRow, hasTblRow = tbl.Partition(partID)
	}
	// If the cached table already recorded a strictly newer OwnershipEpoch than
	// local state, the table has progressed past this group's local view.
	if hasTblRow && info.localEpoch.Valid() && tblRow.OwnershipEpoch > info.localEpoch {
		if tblRow.OwnerGroupID != hdr.ShardID || (hdr.OwnershipEpoch != 0 && hdr.OwnershipEpoch < tblRow.OwnershipEpoch) {
			return true, nil, tbl, 0, &PartitionMovedError{
				PartitionID:    tblRow.PartitionID,
				OwnerGroupID:   tblRow.OwnerGroupID,
				OwnershipEpoch: tblRow.OwnershipEpoch,
				PrimaryAddr:    n.primaryAddrForGroup(tbl, tblRow.OwnerGroupID),
			}
		}
	}
	switch info.state {
	case queueLocalPartActive:
		if hdr.OwnershipEpoch != 0 && hdr.OwnershipEpoch < info.localEpoch {
			return true, nil, tbl, 0, &PartitionMovedError{
				PartitionID:    partID,
				OwnerGroupID:   hdr.ShardID,
				OwnershipEpoch: info.localEpoch,
				PrimaryAddr:    n.primaryAddrForGroup(tbl, hdr.ShardID),
			}
		}
		ms, outTbl, termBefore, err = n.validateQueueShardDirectBase(hdr, isWrite)
		return true, ms, outTbl, termBefore, err
	case queueLocalPartFrozen:
		ms, outTbl, termBefore, err = n.validateQueueShardDirectBase(hdr, isWrite)
		if err != nil {
			return true, ms, outTbl, termBefore, err
		}
		return true, ms, outTbl, termBefore, ErrPartFrozen
	case queueLocalPartReclaimed:
		if hasTblRow &&
			(!info.reclaimedBelow.Valid() || tblRow.OwnershipEpoch >= info.reclaimedBelow) &&
			(hdr.OwnershipEpoch == 0 || tblRow.OwnershipEpoch >= hdr.OwnershipEpoch) &&
			(tblRow.OwnerGroupID != hdr.ShardID || (hdr.OwnershipEpoch != 0 && tblRow.OwnershipEpoch > hdr.OwnershipEpoch)) {
			return true, nil, tbl, 0, &PartitionMovedError{
				PartitionID:    tblRow.PartitionID,
				OwnerGroupID:   tblRow.OwnerGroupID,
				OwnershipEpoch: tblRow.OwnershipEpoch,
				PrimaryAddr:    n.primaryAddrForGroup(tbl, tblRow.OwnerGroupID),
			}
		}
		ms, outTbl, termBefore, err = n.validateQueueShardDirectBase(hdr, isWrite)
		if err != nil {
			return true, ms, outTbl, termBefore, err
		}
		return true, ms, outTbl, termBefore, ErrPartReclaimed
	case queueLocalPartInactive:
		if hasTblRow && tblRow.OwnerGroupID != hdr.ShardID && (!info.localEpoch.Valid() || tblRow.OwnershipEpoch > info.localEpoch) {
			return true, nil, tbl, 0, &PartitionMovedError{
				PartitionID:    tblRow.PartitionID,
				OwnerGroupID:   tblRow.OwnerGroupID,
				OwnershipEpoch: tblRow.OwnershipEpoch,
				PrimaryAddr:    n.primaryAddrForGroup(tbl, tblRow.OwnerGroupID),
			}
		}
		if (hasTblRow && tblRow.OwnerGroupID == hdr.ShardID) ||
			(info.localEpoch.Valid() && (!hasTblRow || tblRow.OwnershipEpoch < info.localEpoch)) {
			ms, outTbl, termBefore, err = n.validateQueueShardDirectBase(hdr, isWrite)
			return true, ms, outTbl, termBefore, err
		}
	}
	return false, nil, tbl, 0, nil
}

// validateQueueShardByGroup checks authoritative local QueueGroup partition
// state before falling back to cached table routing so a stale node table never
// mis-rejects requests for locally owned or moved partitions.
func (n *Node) validateQueueShardByGroup(
	hdr ClientHeader,
	groupScope [16]byte,
	isWrite bool,
) (*mountedShard, *Table, uint64, error) {
	tbl := n.currentTable()
	partID := hdr.PartitionID
	if tbl != nil {
		if pidRaw, ok := tbl.QueueSlotPartitions.Route(QueueSlot(groupScope)); ok {
			slotPartID := partition.PartitionID(pidRaw)
			if partID != 0 && partID != slotPartID {
				expectedShard := uint32(0)
				if row, rok := tbl.Partition(slotPartID); rok {
					expectedShard = row.OwnerGroupID
				}
				return nil, tbl, 0, &WrongShardError{
					ShardID:         hdr.ShardID,
					ExpectedShardID: expectedShard,
					TableVersion:    tbl.Version,
					Reason:          "queue scope routes to a different partition",
				}
			}
			partID = slotPartID
		}
	}
	if handled, ms, outTbl, termBefore, err := n.validateQueueLocalPartition(hdr, partID, tbl, isWrite); handled {
		return ms, outTbl, termBefore, err
	}
	if tbl != nil {
		if row, sr, ok := tbl.RouteQueueGroupPartition(groupScope); ok {
			if sr.ShardID != hdr.ShardID {
				if hdr.PartitionID == 0 || hdr.PartitionID == row.PartitionID {
					return nil, tbl, 0, &PartitionMovedError{
						PartitionID:    row.PartitionID,
						OwnerGroupID:   row.OwnerGroupID,
						OwnershipEpoch: row.OwnershipEpoch,
						PrimaryAddr:    n.primaryAddrForGroup(tbl, row.OwnerGroupID),
					}
				}
				return nil, tbl, 0, &WrongShardError{
					ShardID:         hdr.ShardID,
					ExpectedShardID: sr.ShardID,
					TableVersion:    tbl.Version,
					Reason:          "queue scope routes to a different shard",
				}
			}
			if hdr.OwnershipEpoch != 0 && hdr.OwnershipEpoch < row.OwnershipEpoch {
				return nil, tbl, 0, &PartitionMovedError{
					PartitionID:    row.PartitionID,
					OwnerGroupID:   row.OwnerGroupID,
					OwnershipEpoch: row.OwnershipEpoch,
					PrimaryAddr:    n.primaryAddrForGroup(tbl, row.OwnerGroupID),
				}
			}
		} else if hdr.PartitionID != 0 {
			if row, ok := tbl.Partition(hdr.PartitionID); ok {
				if row.OwnerGroupID != hdr.ShardID || (hdr.OwnershipEpoch != 0 && hdr.OwnershipEpoch < row.OwnershipEpoch) {
					return nil, tbl, 0, &PartitionMovedError{
						PartitionID:    row.PartitionID,
						OwnerGroupID:   row.OwnerGroupID,
						OwnershipEpoch: row.OwnershipEpoch,
						PrimaryAddr:    n.primaryAddrForGroup(tbl, row.OwnerGroupID),
					}
				}
			}
		}
	}
	return n.validateQueueShardByGroupBase(hdr, groupScope, isWrite)
}

// validateQueueShardDirect checks authoritative local QueueGroup partition
// state for hdr.PartitionID before falling back to the cached Table.
func (n *Node) validateQueueShardDirect(
	hdr ClientHeader,
	isWrite bool,
) (*mountedShard, *Table, uint64, error) {
	if hdr.PartitionID != 0 {
		tbl := n.currentTable()
		if handled, ms, outTbl, termBefore, err := n.validateQueueLocalPartition(hdr, hdr.PartitionID, tbl, isWrite); handled {
			return ms, outTbl, termBefore, err
		}
		if tbl != nil {
			if row, ok := tbl.Partition(hdr.PartitionID); ok {
				if row.OwnerGroupID != hdr.ShardID || (hdr.OwnershipEpoch != 0 && hdr.OwnershipEpoch < row.OwnershipEpoch) {
					return nil, tbl, 0, &PartitionMovedError{
						PartitionID:    row.PartitionID,
						OwnerGroupID:   row.OwnerGroupID,
						OwnershipEpoch: row.OwnershipEpoch,
						PrimaryAddr:    n.primaryAddrForGroup(tbl, row.OwnerGroupID),
					}
				}
			}
		}
	}
	return n.validateQueueShardDirectBase(hdr, isWrite)
}

// validateQueueShardByLease validates a lease RPC using LogicalLeaseToken
// when present (never rejecting moved partitions via ShardIDFromLeaseToken),
// falling back to legacy shard-prefixed lease validation when LogicalToken is zero.
func (n *Node) validateQueueShardByLease(
	hdr ClientHeader,
	leaseToken uint64,
	logicalToken stqueue.LogicalLeaseToken,
	isWrite bool,
) (*mountedShard, *Table, uint64, error) {
	if hasLogicalLeaseToken(logicalToken) {
		if !logicalToken.IsValid() {
			return nil, n.currentTable(), 0, stqueue.ErrInvalidLeaseToken
		}
		if hdr.PartitionID != 0 && hdr.PartitionID != logicalToken.PartitionID {
			return nil, n.currentTable(), 0, stqueue.ErrInvalidLease
		}
		effHdr := hdr
		if effHdr.PartitionID == 0 {
			effHdr.PartitionID = logicalToken.PartitionID
		}
		return n.validateQueueShardDirect(effHdr, isWrite)
	}
	return n.validateQueueShardByLeaseBase(hdr, leaseToken, isWrite)
}

func (n *Node) resolveQueueGroupPartition(hdr ClientHeader, qg *QueueGroup) (partition.PartitionID, partition.OwnershipEpoch, error) {
	if qg == nil {
		return 0, 0, ErrNotPrimary
	}
	partID := hdr.PartitionID
	reqEpoch := hdr.OwnershipEpoch
	if partID == 0 {
		var ok bool
		partID, reqEpoch, ok = qg.PrimaryPartitionIDForGroup()
		if !ok {
			if qg.IsFenced() {
				return 0, 0, engine.ErrFenced
			}
			if qg.Role() != queueengine.RolePrimary {
				return 0, 0, ErrNotPrimary
			}
			return 0, 0, ErrPartNotFound
		}
		if hdr.OwnershipEpoch != 0 {
			reqEpoch = hdr.OwnershipEpoch
		}
		return partID, reqEpoch, nil
	}
	if reqEpoch == 0 {
		if ep, ok := qg.PartitionEpoch(partID); ok && ep.Valid() {
			reqEpoch = ep
		} else if tbl := n.currentTable(); tbl != nil {
			if row, ok := tbl.Partition(partID); ok && row.OwnershipEpoch.Valid() {
				reqEpoch = row.OwnershipEpoch
			}
		}
		if reqEpoch == 0 {
			reqEpoch = 1
		}
	}
	return partID, reqEpoch, nil
}

func (n *Node) resolveQueueGroupPartitionEpoch(hdr ClientHeader, qg *QueueGroup, pid partition.PartitionID, fallbackEpoch partition.OwnershipEpoch) partition.OwnershipEpoch {
	if hdr.OwnershipEpoch != 0 {
		return hdr.OwnershipEpoch
	}
	if qg != nil {
		if ep, ok := qg.PartitionEpoch(pid); ok && ep.Valid() {
			return ep
		}
	}
	if tbl := n.currentTable(); tbl != nil {
		if row, ok := tbl.Partition(pid); ok && row.OwnershipEpoch.Valid() {
			return row.OwnershipEpoch
		}
	}
	if fallbackEpoch.Valid() {
		return fallbackEpoch
	}
	return 1
}

// resolveQueueGroupLocalScopePartition resolves a static QueueSlotPartitions
// mapping for groupScope against authoritative local QueueGroup state before
// trusting cached table ownership. When allowZeroScope is true, a zero
// groupScope is routed through QueueSlot(zero16) rather than treated as an
// unscoped broadcast.
func (n *Node) resolveQueueGroupLocalScopePartition(
	hdr ClientHeader,
	qg *QueueGroup,
	groupScope [16]byte,
	allowZeroScope bool,
) (partID partition.PartitionID, epoch partition.OwnershipEpoch, handled bool, err error) {
	var zero16 [16]byte
	if !allowZeroScope && groupScope == zero16 {
		return 0, 0, false, nil
	}
	tbl := n.currentTable()
	if tbl == nil {
		return 0, 0, false, nil
	}
	pidRaw, ok := tbl.QueueSlotPartitions.Route(QueueSlot(groupScope))
	if !ok {
		return 0, 0, false, nil
	}
	partID = partition.PartitionID(pidRaw)
	row, hasRow := tbl.Partition(partID)
	info := qg.localPartitionInfo(partID)

	if hasRow && info.localEpoch.Valid() && row.OwnershipEpoch > info.localEpoch && row.OwnerGroupID != hdr.ShardID {
		return 0, 0, true, &PartitionMovedError{
			PartitionID:    row.PartitionID,
			OwnerGroupID:   row.OwnerGroupID,
			OwnershipEpoch: row.OwnershipEpoch,
			PrimaryAddr:    n.primaryAddrForGroup(tbl, row.OwnerGroupID),
		}
	}
	switch info.state {
	case queueLocalPartActive:
		ep := hdr.OwnershipEpoch
		if ep == 0 {
			ep = info.localEpoch
		}
		return partID, ep, true, nil
	case queueLocalPartFrozen:
		return 0, 0, true, ErrPartFrozen
	case queueLocalPartReclaimed:
		if hasRow &&
			(!info.reclaimedBelow.Valid() || row.OwnershipEpoch >= info.reclaimedBelow) &&
			(hdr.OwnershipEpoch == 0 || row.OwnershipEpoch >= hdr.OwnershipEpoch) &&
			(row.OwnerGroupID != hdr.ShardID || (hdr.OwnershipEpoch != 0 && row.OwnershipEpoch > hdr.OwnershipEpoch)) {
			return 0, 0, true, &PartitionMovedError{
				PartitionID:    row.PartitionID,
				OwnerGroupID:   row.OwnerGroupID,
				OwnershipEpoch: row.OwnershipEpoch,
				PrimaryAddr:    n.primaryAddrForGroup(tbl, row.OwnerGroupID),
			}
		}
		return 0, 0, true, ErrPartReclaimed
	}
	if hasRow {
		if row.OwnerGroupID != hdr.ShardID {
			return 0, 0, true, &PartitionMovedError{
				PartitionID:    row.PartitionID,
				OwnerGroupID:   row.OwnerGroupID,
				OwnershipEpoch: row.OwnershipEpoch,
				PrimaryAddr:    n.primaryAddrForGroup(tbl, row.OwnerGroupID),
			}
		}
		ep := n.resolveQueueGroupPartitionEpoch(hdr, qg, row.PartitionID, row.OwnershipEpoch)
		return row.PartitionID, ep, true, nil
	}
	return 0, 0, false, nil
}

func (n *Node) resolveQueueGroupPartitionForScope(
	hdr ClientHeader,
	qg *QueueGroup,
	groupScope [16]byte,
) (partition.PartitionID, partition.OwnershipEpoch, error) {
	if hdr.PartitionID == 0 {
		if pid, ep, handled, err := n.resolveQueueGroupLocalScopePartition(hdr, qg, groupScope, true); handled {
			return pid, ep, err
		}
	}
	return n.resolveQueueGroupPartition(hdr, qg)
}

// resolveQueueGroupTargetsForScope returns either the exact partition matching
// hdr.PartitionID / groupScope (checking authoritative local QueueGroup state
// before cached table ownership), or all active primary partitions hosted on qg
// when both hdr.PartitionID and groupScope are zero. A drained primary
// QueueGroup with 0 active partitions cleanly returns (nil, nil).
func (n *Node) resolveQueueGroupTargetsForScope(
	hdr ClientHeader,
	qg *QueueGroup,
	groupScope [16]byte,
) ([]queueGroupPartitionTarget, error) {
	return n.resolveQueueGroupTargetsForScopeMode(hdr, qg, groupScope, false)
}

func (n *Node) resolveQueueGroupTargetsForScopeMode(
	hdr ClientHeader,
	qg *QueueGroup,
	groupScope [16]byte,
	allowZeroScope bool,
) ([]queueGroupPartitionTarget, error) {
	if hdr.PartitionID != 0 {
		pid, ep, err := n.resolveQueueGroupPartition(hdr, qg)
		if err != nil {
			return nil, err
		}
		return []queueGroupPartitionTarget{{partID: pid, epoch: ep}}, nil
	}
	if pid, ep, handled, err := n.resolveQueueGroupLocalScopePartition(hdr, qg, groupScope, allowZeroScope); handled {
		if err != nil {
			return nil, err
		}
		return []queueGroupPartitionTarget{{partID: pid, epoch: ep}}, nil
	}
	return n.resolveQueueGroupTargetPartitions(hdr, qg)
}

// resolveQueueGroupTargetsForItemLookup resolves target partitions for
// scatter-gather item lookups/mutations (GetItem, InspectItem, MutateItemByID).
// When hdr.PartitionID != 0, it targets only that exact partition. When
// hdr.PartitionID == 0 (scatter-gather), it returns all active primary
// partitions on qg, ordering any local hint-matched partition first so fallback
// scans across sibling shards never bounce on stale hint scopes.
func (n *Node) resolveQueueGroupTargetsForItemLookup(
	hdr ClientHeader,
	qg *QueueGroup,
	hintScope [16]byte,
) ([]queueGroupPartitionTarget, error) {
	if hdr.PartitionID != 0 {
		pid, ep, err := n.resolveQueueGroupPartition(hdr, qg)
		if err != nil {
			return nil, err
		}
		return []queueGroupPartitionTarget{{partID: pid, epoch: ep}}, nil
	}
	targets, err := n.resolveQueueGroupTargetPartitions(hdr, qg)
	if err != nil || len(targets) <= 1 {
		return targets, err
	}
	var zero16 [16]byte
	if hintScope != zero16 {
		if tbl := n.currentTable(); tbl != nil {
			if row, sr, ok := tbl.RouteQueueGroupPartition(hintScope); ok && sr.ShardID == hdr.ShardID {
				for i := range targets {
					if targets[i].partID == row.PartitionID {
						if i > 0 {
							targets[0], targets[i] = targets[i], targets[0]
						}
						break
					}
				}
			}
		}
	}
	return targets, nil
}

type queueGroupPartitionTarget struct {
	partID partition.PartitionID
	epoch  partition.OwnershipEpoch
}

func (n *Node) resolveQueueGroupTargetPartitions(
	hdr ClientHeader,
	qg *QueueGroup,
) ([]queueGroupPartitionTarget, error) {
	if hdr.PartitionID != 0 {
		pid, ep, err := n.resolveQueueGroupPartition(hdr, qg)
		if err != nil {
			return nil, err
		}
		return []queueGroupPartitionTarget{{partID: pid, epoch: ep}}, nil
	}
	if qg == nil {
		return nil, ErrNotPrimary
	}
	if qg.IsFenced() {
		return nil, engine.ErrFenced
	}
	if qg.Role() != queueengine.RolePrimary {
		return nil, ErrNotPrimary
	}
	pids := qg.PrimaryPartitionIDs()
	if len(pids) == 0 {
		// An open primary QueueGroup whose partitions have all migrated away
		// legitimately hosts zero active partitions; shard-wide queries return
		// empty results rather than ErrPartNotFound.
		return nil, nil
	}
	out := make([]queueGroupPartitionTarget, 0, len(pids))
	for _, pid := range pids {
		ep := n.resolveQueueGroupPartitionEpoch(hdr, qg, pid, 0)
		out = append(out, queueGroupPartitionTarget{partID: pid, epoch: ep})
	}
	return out, nil
}

func (n *Node) resolveQueueGroupPartitionForLease(
	ctx context.Context,
	hdr ClientHeader,
	qg *QueueGroup,
	itemKey stqueue.ItemKey,
	rawTok uint64,
) (partition.PartitionID, partition.OwnershipEpoch, error) {
	if hdr.PartitionID == 0 && qg != nil && rawTok != 0 {
		if pid, ep, ok := qg.ResolvePartitionForLease(ctx, itemKey, rawTok); ok {
			ep = n.resolveQueueGroupPartitionEpoch(hdr, qg, pid, ep)
			return pid, ep, nil
		}
	}
	return n.resolveQueueGroupPartition(hdr, qg)
}

func (n *Node) mapQueueGroupRPCErr(shardID uint32, partID partition.PartitionID, reqEpoch partition.OwnershipEpoch, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, coldlog.ErrColdHalted) {
		if qg := n.QueueGroup(shardID); qg != nil {
			qg.observeColdErr(err)
		}
		return err
	}
	if errors.Is(err, queueengine.ErrNotPrimary) && !errors.Is(err, ErrNotPrimary) {
		err = fmt.Errorf("%w: %w", ErrNotPrimary, err)
	}
	if partID.Valid() && isPartitionUnavailableErr(err) {
		err = n.maybePartitionMovedError(shardID, partID, reqEpoch, err)
	}
	return n.mapFencedError(shardID, err)
}

func (n *Node) tryClaimWorkNodeQueueGroup(
	ctx context.Context,
	ms *mountedShard,
	cwReq *stqueue.ClaimWorkNodeReq,
	hasNonce bool,
	nonceKey queueengine.ClaimWorkNonceKey,
) (claimed stqueue.ClaimWorkResp, ok bool, nextWakeMS int64, immediateRetry bool, overloadErr error, fatalErr error) {
	qg := ms.queueGroup
	if qg == nil {
		return stqueue.ClaimWorkResp{}, false, 0, false, nil, nil
	}
	if rep := ms.replica.Replicator(); rep.claimBackpressured() {
		if !rep.claimProbe.CompareAndSwap(false, true) {
			retryMS := n.clock.NowMS() + claimWorkLimitBaseBackoff.Milliseconds()
			return stqueue.ClaimWorkResp{}, false, retryMS, false, statestore.ErrLimitExceeded, nil
		}
		defer rep.claimProbe.Store(false)
	}
	termBefore, termErr := ms.replica.CheckPrimaryReadTerm()
	if termErr != nil {
		return stqueue.ClaimWorkResp{}, false, 0, false, nil, nil
	}
	singleReq := stqueue.ClaimWorkReq{
		OwnerID:     cwReq.OwnerID,
		Seq:         cwReq.Seq,
		ClientID:    cwReq.ClientID,
		MaxItems:    cwReq.MaxItems,
		LeaseTTLMS:  cwReq.LeaseTTLMS,
		Provisional: true,
		LookaheadMS: cwReq.LookaheadMS,
		MaxWait:     0,
		ShardID:     ms.shardID,
	}
	_, resp, tryErr := qg.claimWorkAnyPartitionForNode(ctx, singleReq, func() error {
		return recheckRead(ms, termBefore, nil)
	})
	if tryErr != nil {
		if errors.Is(tryErr, stqueue.ErrMutationOutcomeUnknown) || errors.Is(tryErr, engine.ErrMutationOutcomeUnknown) {
			if hasNonce {
				n.queueWakeHub.markUnknown(nonceKey, cwReq.LeaseTTLMS)
			}
			return stqueue.ClaimWorkResp{}, false, 0, false, nil, tryErr
		}
		if ctx.Err() != nil {
			return stqueue.ClaimWorkResp{}, false, 0, false, nil, ctx.Err()
		}
		if isSkippableClaimWorkNodeShardErr(tryErr) || errors.Is(tryErr, queueengine.ErrNotPrimary) || isPartitionUnavailableErr(tryErr) {
			return stqueue.ClaimWorkResp{}, false, 0, false, nil, nil
		}
		if errors.Is(tryErr, stqueue.ErrOverlayFull) || errors.Is(tryErr, stqueue.ErrArenaFull) {
			return stqueue.ClaimWorkResp{}, false, 0, false, tryErr, nil
		}
		return stqueue.ClaimWorkResp{}, false, 0, false, nil, tryErr
	}
	if len(resp.Items) > 0 {
		encodeClaimedItemsWireTokens(ms.shardID, resp.Items)
		return resp, true, 0, false, nil, nil
	}
	wakeMS := qg.NextReadyWakeMS(n.clock.NowMS(), cwReq.LookaheadMS)
	return stqueue.ClaimWorkResp{}, false, wakeMS, false, nil, nil
}

// --- Queue Client RPC Dispatch (All 40 MsgQueue* RPCs) ---

func (n *Node) dispatchQueueClientRPC(ctx context.Context, msgID uint8, payload []byte, poolResp bool) (uint8, []byte, clientRPCOutcome, error) {
	var zero16 [16]byte
	switch msgID {
	case MsgQueueEnqueue:
		req, err := decodeQueueEnqueueReqBorrowed(payload)
		if err != nil {
			b, bp, encErr := encodeQueueEnqueueRespMaybePooled(poolResp, QueueEnqueueResp{Err: EncodeWireError(err)})
			decOut := queueDecodeErrOutcome(err)
			decOut.respBP = bp
			return msgID, b, decOut, encErr
		}
		out := newQueueOutcome(
			queueScopeFromPath(req.Req.Pointer.Scope),
			queueNonZero16(req.Req.GroupID, req.Req.Pointer.Scope.L4),
			int64(len(payload)),
		)
		out.attributeQueue(req.Req.Pointer.Scope)
		ms, _, _, err := n.validateQueueShardByGroup(req.Header, req.Req.Pointer.Scope.L4, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, bp, encErr := encodeQueueEnqueueRespMaybePooled(poolResp, QueueEnqueueResp{Err: EncodeWireError(err)})
			out.respBP = bp
			return msgID, b, out, encErr
		}
		partID, epoch, err := n.resolveQueueGroupPartitionForScope(req.Header, ms.queueGroup, req.Req.Pointer.Scope.L4)
		var res queueengine.EnqueueResp
		if err == nil {
			res, err = ms.queueGroup.Enqueue(ctx, partID, epoch, req.Req)
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		out.wireErr = err
		b, bp, encErr := encodeQueueEnqueueRespMaybePooled(poolResp, QueueEnqueueResp{
			Err:             EncodeWireError(err),
			LSN:             uint64(res.Seq),
			ItemIDHash:      res.ItemKey,
			ExistingGroupID: res.ExistingGroupID,
		})
		out.respBP = bp
		return msgID, b, out, encErr

	case MsgQueueEnqueueBatch:
		req, err := decodeQueueEnqueueBatchReqBorrowed(payload)
		if err != nil {
			b, bp, encErr := encodeQueueEnqueueBatchRespMaybePooled(poolResp, QueueEnqueueBatchResp{Err: EncodeWireError(err)})
			decOut := queueDecodeErrOutcome(err)
			decOut.respBP = bp
			return msgID, b, decOut, encErr
		}
		first := &req.Items[0]
		out := newQueueOutcome(
			queueScopeFromPath(first.Pointer.Scope),
			queueNonZero16(first.GroupID, first.Pointer.Scope.L4),
			int64(len(payload)),
		)
		out.attributeQueue(first.Pointer.Scope)
		ms, tbl, _, err := n.validateQueueShardByGroup(req.Header, first.Pointer.Scope.L4, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, bp, encErr := encodeQueueEnqueueBatchRespMaybePooled(poolResp, QueueEnqueueBatchResp{Err: EncodeWireError(err)})
			out.respBP = bp
			return msgID, b, out, encErr
		}
		if tbl != nil {
			firstRow, _, hasFirstPart := tbl.RouteQueueGroupPartition(first.Pointer.Scope.L4)
			firstLocalActive := hasFirstPart && ms.queueGroup.localPartitionInfo(firstRow.PartitionID).state == queueLocalPartActive
			for i := 1; i < len(req.Items); i++ {
				scopeL4 := req.Items[i].Pointer.Scope.L4
				if scopeL4 == first.Pointer.Scope.L4 {
					continue
				}
				if hasFirstPart {
					itemRow, itemSR, ok := tbl.RouteQueueGroupPartition(scopeL4)
					if !ok || itemRow.PartitionID != firstRow.PartitionID || (!firstLocalActive && itemSR.ShardID != req.Header.ShardID) {
						reason := "queue enqueue batch item routes to a different shard"
						if ok && itemSR.ShardID == req.Header.ShardID {
							reason = "queue enqueue batch item routes to a different partition"
						}
						routeErr := &WrongShardError{
							ShardID:         req.Header.ShardID,
							ExpectedShardID: itemSR.ShardID,
							TableVersion:    tbl.Version,
							Reason:          reason,
						}
						out.wireErr = routeErr
						b, bp, encErr := encodeQueueEnqueueBatchRespMaybePooled(poolResp, QueueEnqueueBatchResp{Err: EncodeWireError(routeErr)})
						out.respBP = bp
						return msgID, b, out, encErr
					}
					continue
				}
				expected, ok := tbl.RouteQueueGroup(scopeL4)
				if !ok || expected.ShardID != req.Header.ShardID {
					routeErr := &WrongShardError{
						ShardID:         req.Header.ShardID,
						ExpectedShardID: expected.ShardID,
						TableVersion:    tbl.Version,
						Reason:          "queue enqueue batch item routes to a different shard",
					}
					out.wireErr = routeErr
					b, bp, encErr := encodeQueueEnqueueBatchRespMaybePooled(poolResp, QueueEnqueueBatchResp{Err: EncodeWireError(routeErr)})
					out.respBP = bp
					return msgID, b, out, encErr
				}
			}
		}
		partID, epoch, err := n.resolveQueueGroupPartitionForScope(req.Header, ms.queueGroup, first.Pointer.Scope.L4)
		var (
			results       []QueueEnqueueBatchItemResp
			midBatchAbort error
		)
		if err == nil {
			// Fast path: single WAL envelope via QueueGroup.EnqueueBatch with
			// direct-to-cold routing for AtMS > now + DirectColdLeadMS.
			batchResps, batchErr := ms.queueGroup.EnqueueBatch(ctx, partID, epoch, req.Items)
			if batchErr == nil {
				results = make([]QueueEnqueueBatchItemResp, len(req.Items))
				for i := range batchResps {
					results[i] = QueueEnqueueBatchItemResp{
						LSN:        uint64(batchResps[i].Seq),
						ItemIDHash: batchResps[i].ItemKey,
					}
				}
			} else if !isEnqueueBatchShardErr(batchErr) || (len(req.Items) > 1 && errors.Is(batchErr, stqueue.ErrOverlayFull)) {
				// Prevalidation rejected at least one item before WAL staging
				// (or the combined envelope exceeded overlay budget before WAL
				// staging); fall back to per-item enqueue to preserve exact
				// per-item QueueEnqueueBatchItemResp semantics (duplicates,
				// cancels, partial overlay abort, etc.).
				results = make([]QueueEnqueueBatchItemResp, len(req.Items))
				anyAttemptedWAL := false
				for i := range req.Items {
					if ctxErr := ctx.Err(); ctxErr != nil {
						if !anyAttemptedWAL {
							err = ctxErr
							break
						}
						midBatchAbort = ctxErr
						mapped := EncodeWireError(ctxErr)
						for j := i; j < len(req.Items); j++ {
							results[j] = QueueEnqueueBatchItemResp{Err: mapped}
						}
						break
					}
					res, opErr := ms.queueGroup.Enqueue(ctx, partID, epoch, req.Items[i])
					if opErr != nil {
						if isEnqueueBatchShardErr(opErr) {
							isUnknown := errors.Is(opErr, stqueue.ErrMutationOutcomeUnknown) || errors.Is(opErr, engine.ErrMutationOutcomeUnknown)
							if !anyAttemptedWAL && !isUnknown {
								err = opErr
								break
							}
							mappedErr := n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, opErr)
							midBatchAbort = mappedErr
							results[i] = QueueEnqueueBatchItemResp{Err: EncodeWireError(mappedErr)}
							if i+1 < len(req.Items) {
								tailErr := mappedErr
								if isUnknown {
									tailErr = n.enqueueBatchUnattemptedTailErr(ctx, ms, req.Header.ShardID)
								}
								tailWire := EncodeWireError(tailErr)
								for j := i + 1; j < len(req.Items); j++ {
									results[j] = QueueEnqueueBatchItemResp{Err: tailWire}
								}
							}
							break
						}
						results[i] = QueueEnqueueBatchItemResp{
							Err:             EncodeWireError(opErr),
							ItemIDHash:      res.ItemKey,
							ExistingGroupID: res.ExistingGroupID,
						}
						continue
					}
					anyAttemptedWAL = true
					results[i] = QueueEnqueueBatchItemResp{
						LSN:        uint64(res.Seq),
						ItemIDHash: res.ItemKey,
					}
				}
			} else {
				err = batchErr
			}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		if err != nil {
			out.wireErr = err
		} else if midBatchAbort != nil {
			out.wireErr = midBatchAbort
		}
		wireResp := QueueEnqueueBatchResp{Err: EncodeWireError(err)}
		if err == nil {
			wireResp.Results = results
		}
		b, bp, encErr := encodeQueueEnqueueBatchRespMaybePooled(poolResp, wireResp)
		out.respBP = bp
		return msgID, b, out, encErr

	case MsgQueueClaimBatch:
		req, err := DecodeQueueClaimBatchReq(payload)
		if err != nil {
			b, bp, encErr := encodeQueueClaimBatchRespMaybePooled(poolResp, QueueClaimBatchResp{Err: EncodeWireError(err)})
			decOut := queueDecodeErrOutcome(err)
			decOut.respBP = bp
			return msgID, b, decOut, encErr
		}
		out := newQueueOutcome(
			queueScopeFromPath(req.Req.Pointer.Scope),
			req.Req.Pointer.Scope.L4,
			int64(len(payload)),
		)
		out.attributeQueue(req.Req.Pointer.Scope)
		var (
			ms         *mountedShard
			termBefore uint64
		)
		if req.Req.Provisional {
			ms, _, termBefore, err = n.validateQueueShardByGroup(req.Header, req.Req.Pointer.Scope.L4, false)
			if err == nil {
				err = ms.replica.CheckPrimaryWrite()
			}
		} else {
			ms, _, _, err = n.validateQueueShardByGroup(req.Header, req.Req.Pointer.Scope.L4, true)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, bp, encErr := encodeQueueClaimBatchRespMaybePooled(poolResp, QueueClaimBatchResp{Err: EncodeWireError(err)})
			out.respBP = bp
			return msgID, b, out, encErr
		}
		partID, epoch, err := n.resolveQueueGroupPartitionForScope(req.Header, ms.queueGroup, req.Req.Pointer.Scope.L4)
		var res stqueue.ClaimBatchResp
		if err == nil {
			// ClaimBatch can return empty with RetrySelection=true when head
			// candidates are dropped by a cancel, a concurrent cold read
			// collision, or a sequential-mode flip. Do a small bounded number
			// of fast server-side retries (flushing only when deferEngineApply
			// has unapplied committed work for this pointer/partition) and
			// return RetrySelection on the wire if still busy so RPC workers
			// are never pinned for long sleeps.
			const maxClaimBatchRetrySelection = 5
			claimReq := queueengine.ClaimBatchReq{
				Pointer:     req.Req.Pointer,
				MaxItems:    req.Req.MaxItems,
				LookaheadMS: req.Req.LookaheadMS,
				LeaseTTLMS:  req.Req.LeaseTTLMS,
				Provisional: req.Req.Provisional,
				Sequential:  req.Req.Sequential,
				ClientID:    req.Req.ClientID,
			}
			var v2Resp queueengine.ClaimBatchResp
			backoff := time.Millisecond
			for attempt := 0; ; attempt++ {
				v2Resp, err = ms.queueGroup.ClaimBatch(ctx, partID, epoch, claimReq)
				if err != nil || len(v2Resp.Items) > 0 || v2Resp.Parked || !v2Resp.RetrySelection || attempt >= maxClaimBatchRetrySelection {
					break
				}
				if ferr := ms.queueGroup.flushPendingForClaimRetry(ctx, partID, req.Req.Pointer); ferr != nil {
					err = ferr
					break
				}
				if attempt > 0 {
					timer := time.NewTimer(backoff)
					select {
					case <-ctx.Done():
						timer.Stop()
						err = ctx.Err()
					case <-timer.C:
					}
					if err != nil {
						break
					}
					if backoff < 8*time.Millisecond {
						backoff *= 2
					}
				}
			}
			if err == nil {
				items := convertClaimedItems(v2Resp.Items, n.clock.NowMS())
				res = stqueue.ClaimBatchResp{
					Items:          items,
					RemainingCount: v2Resp.RemainingCount,
					NextAtMS:       v2Resp.NextAtMS,
					Parked:         v2Resp.Parked,
					WakeAtMS:       v2Resp.WakeAtMS,
					RetrySelection: v2Resp.RetrySelection,
				}
			}
		}
		if req.Req.Provisional && err == nil {
			if rErr := recheckRead(ms, termBefore, nil); rErr != nil {
				if len(res.Items) > 0 {
					ms.queueGroup.ReleaseVolatileTokens(partID, res.Items)
					res = stqueue.ClaimBatchResp{}
				}
				err = rErr
			}
		}
		if err == nil && len(res.Items) > 0 {
			encodeClaimedItemsWireTokens(req.Header.ShardID, res.Items)
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		b, bp, encErr := encodeQueueClaimBatchRespMaybePooled(poolResp, QueueClaimBatchResp{
			Err:  EncodeWireError(err),
			Resp: res,
		})
		if encErr == nil && err == nil && claimResponseTooLarge(len(b), len(res.Items)) {
			releaseBinBuf(bp)
			bp = nil
			n.log().Warn("cluster: QueueClaimBatch response exceeded MaxQueueBulkResponseBytes",
				"node_id", n.cfg.NodeID,
				"shard_id", req.Header.ShardID,
				"encoded_bytes", len(b),
				"max_bytes", queueBulkResponseMaxBytes(),
			)
			n.releaseUnsentClaim(ctx, ms, queueengine.ClaimWorkNonceKey{}, req.Req.Pointer, res.Items)
			err = fmt.Errorf("cluster: QueueClaimBatch response size %d exceeds max bulk response size %d: %w",
				len(b), queueBulkResponseMaxBytes(), stqueue.ErrMutationOutcomeUnknown)
			b, bp, encErr = encodeQueueClaimBatchRespMaybePooled(poolResp, QueueClaimBatchResp{
				Err: EncodeWireError(err),
			})
		}
		out.respBP = bp
		out.wireErr = err
		if err == nil && len(res.Items) > 0 {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueConfirmLease:
		req, err := DecodeQueueConfirmLeaseReq(payload)
		if err != nil {
			b, bp, encErr := encodeQueueConfirmLeaseRespMaybePooled(poolResp, QueueConfirmLeaseResp{Err: EncodeWireError(err)})
			decOut := queueDecodeErrOutcome(err)
			decOut.respBP = bp
			return msgID, b, decOut, encErr
		}
		out := newQueueOutcome(zero16, [16]byte(req.Req.ItemIDHash), int64(len(payload)))
		ms, _, termBefore, err := n.validateQueueShardByLease(req.Header, req.Req.LeaseToken, req.Req.LogicalToken, false)
		if err == nil {
			err = ms.replica.CheckPrimaryWrite()
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, bp, encErr := encodeQueueConfirmLeaseRespMaybePooled(poolResp, QueueConfirmLeaseResp{Err: EncodeWireError(err)})
			out.respBP = bp
			return msgID, b, out, encErr
		}
		var (
			partID partition.PartitionID
			epoch  partition.OwnershipEpoch
			rawTok uint64
		)
		if hasLogicalLeaseToken(req.Req.LogicalToken) {
			partID = req.Req.LogicalToken.PartitionID
			epoch = n.resolveQueueGroupPartitionEpoch(req.Header, ms.queueGroup, partID, 0)
			rawTok = req.Req.LogicalToken.Token
		} else {
			rawTok = queueTokenFromWire(req.Req.LeaseToken)
			partID, epoch, err = n.resolveQueueGroupPartitionForLease(ctx, req.Header, ms.queueGroup, req.Req.ItemIDHash, rawTok)
		}
		var expMS int64
		if err == nil {
			var scope stqueue.ScopePath
			expMS, scope, err = ms.queueGroup.ConfirmLeaseLogicalWire(
				ctx, partID, epoch, req.Req.ItemIDHash,
				rawTok, req.Req.LogicalToken,
				req.Req.LeaseTTLMS, req.Req.ClientID,
			)
			out.attributeQueue(scope)
		}
		if err == nil || errors.Is(err, stqueue.ErrInvalidLease) {
			if rErr := recheckRead(ms, termBefore, nil); rErr != nil {
				err = rErr
				expMS = 0
			}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		out.wireErr = err
		b, bp, encErr := encodeQueueConfirmLeaseRespMaybePooled(poolResp, QueueConfirmLeaseResp{
			Err:              EncodeWireError(err),
			LeaseExpiresAtMS: expMS,
		})
		out.respBP = bp
		return msgID, b, out, encErr

	case MsgQueueExtendLease:
		req, err := DecodeQueueExtendLeaseReq(payload)
		if err != nil {
			b, bp, encErr := encodeQueueExtendLeaseRespMaybePooled(poolResp, QueueExtendLeaseResp{Err: EncodeWireError(err)})
			decOut := queueDecodeErrOutcome(err)
			decOut.respBP = bp
			return msgID, b, decOut, encErr
		}
		out := newQueueOutcome(zero16, [16]byte(req.Req.ItemIDHash), int64(len(payload)))
		var (
			ms         *mountedShard
			termBefore uint64
		)
		if req.Req.Confirm {
			ms, _, termBefore, err = n.validateQueueShardByLease(req.Header, req.Req.LeaseToken, req.Req.LogicalToken, false)
			if err == nil {
				err = ms.replica.CheckPrimaryWrite()
			}
		} else {
			ms, _, _, err = n.validateQueueShardByLease(req.Header, req.Req.LeaseToken, req.Req.LogicalToken, true)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, bp, encErr := encodeQueueExtendLeaseRespMaybePooled(poolResp, QueueExtendLeaseResp{Err: EncodeWireError(err)})
			out.respBP = bp
			return msgID, b, out, encErr
		}
		var (
			partID partition.PartitionID
			epoch  partition.OwnershipEpoch
			rawTok uint64
		)
		if hasLogicalLeaseToken(req.Req.LogicalToken) {
			partID = req.Req.LogicalToken.PartitionID
			epoch = n.resolveQueueGroupPartitionEpoch(req.Header, ms.queueGroup, partID, 0)
			rawTok = req.Req.LogicalToken.Token
		} else {
			rawTok = queueTokenFromWire(req.Req.LeaseToken)
			partID, epoch, err = n.resolveQueueGroupPartitionForLease(ctx, req.Header, ms.queueGroup, req.Req.ItemIDHash, rawTok)
		}
		var expMS int64
		if err == nil {
			var scope stqueue.ScopePath
			expMS, scope, err = ms.queueGroup.ExtendLeaseLogicalWire(
				ctx, partID, epoch, req.Req.ItemIDHash,
				rawTok, req.Req.LogicalToken,
				req.Req.NewLeaseTTLMS, req.Req.ClientID, req.Req.Confirm,
			)
			out.attributeQueue(scope)
		}
		if req.Req.Confirm && (err == nil || errors.Is(err, stqueue.ErrInvalidLease)) {
			if rErr := recheckRead(ms, termBefore, nil); rErr != nil {
				err = rErr
				expMS = 0
			}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		out.wireErr = err
		b, bp, encErr := encodeQueueExtendLeaseRespMaybePooled(poolResp, QueueExtendLeaseResp{
			Err:              EncodeWireError(err),
			LeaseExpiresAtMS: expMS,
		})
		out.respBP = bp
		return msgID, b, out, encErr

	case MsgQueueAckLease:
		req, err := DecodeQueueAckLeaseReq(payload)
		if err != nil {
			b, bp, encErr := encodeQueueAckLeaseRespMaybePooled(poolResp, QueueAckLeaseResp{Err: EncodeWireError(err)})
			decOut := queueDecodeErrOutcome(err)
			decOut.respBP = bp
			return msgID, b, decOut, encErr
		}
		out := newQueueOutcome(zero16, [16]byte(req.Req.ItemIDHash), int64(len(payload)))
		ms, _, _, err := n.validateQueueShardByLease(req.Header, req.Req.LeaseToken, req.Req.LogicalToken, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, bp, encErr := encodeQueueAckLeaseRespMaybePooled(poolResp, QueueAckLeaseResp{Err: EncodeWireError(err)})
			out.respBP = bp
			return msgID, b, out, encErr
		}
		var (
			partID partition.PartitionID
			epoch  partition.OwnershipEpoch
			rawTok uint64
		)
		if hasLogicalLeaseToken(req.Req.LogicalToken) {
			partID = req.Req.LogicalToken.PartitionID
			epoch = n.resolveQueueGroupPartitionEpoch(req.Header, ms.queueGroup, partID, 0)
			rawTok = req.Req.LogicalToken.Token
		} else {
			rawTok = queueTokenFromWire(req.Req.LeaseToken)
			partID, epoch, err = n.resolveQueueGroupPartitionForLease(ctx, req.Header, ms.queueGroup, req.Req.ItemIDHash, rawTok)
		}
		if err == nil {
			var scope stqueue.ScopePath
			scope, err = ms.queueGroup.AckLeaseLogicalWire(
				ctx, partID, epoch, req.Req.ItemIDHash,
				rawTok, req.Req.LogicalToken,
				req.Req.ClientID, req.Req.IdempotencyTTLMS,
			)
			out.attributeQueue(scope)
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		out.wireErr = err
		b, bp, encErr := encodeQueueAckLeaseRespMaybePooled(poolResp, QueueAckLeaseResp{
			Err: EncodeWireError(err),
		})
		out.respBP = bp
		return msgID, b, out, encErr

	case MsgQueueRequeue:
		req, err := decodeQueueRequeueReqBorrowed(payload)
		if err != nil {
			b, bp, encErr := encodeQueueRequeueRespMaybePooled(poolResp, QueueRequeueResp{Err: EncodeWireError(err)})
			decOut := queueDecodeErrOutcome(err)
			decOut.respBP = bp
			return msgID, b, decOut, encErr
		}
		out := newQueueOutcome(
			queueScopeFromOptPointer(req.Req.NewPointer, zero16),
			[16]byte(req.Req.ItemIDHash),
			int64(len(payload)),
		)
		ms, tbl, _, err := n.validateQueueShardByLease(req.Header, req.Req.LeaseToken, req.Req.LogicalToken, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, bp, encErr := encodeQueueRequeueRespMaybePooled(poolResp, QueueRequeueResp{Err: EncodeWireError(err)})
			out.respBP = bp
			return msgID, b, out, encErr
		}
		var (
			partID partition.PartitionID
			epoch  partition.OwnershipEpoch
			rawTok uint64
		)
		if hasLogicalLeaseToken(req.Req.LogicalToken) {
			partID = req.Req.LogicalToken.PartitionID
			epoch = n.resolveQueueGroupPartitionEpoch(req.Header, ms.queueGroup, partID, 0)
			rawTok = req.Req.LogicalToken.Token
		} else {
			rawTok = queueTokenFromWire(req.Req.LeaseToken)
			partID, epoch, err = n.resolveQueueGroupPartitionForLease(ctx, req.Header, ms.queueGroup, req.Req.ItemIDHash, rawTok)
		}
		if err == nil && req.Req.NewPointer != nil && tbl != nil {
			if pr, sr, ok := tbl.RouteQueueGroupPartition(req.Req.NewPointer.Scope.L4); ok {
				if pr.PartitionID != 0 && partID != 0 {
					if pr.PartitionID != partID {
						err = fmt.Errorf("cluster: requeue NewPointer routes to partition %d, expected %d: %w",
							pr.PartitionID, partID, stqueue.ErrInvalidArg)
					}
				} else if sr.ShardID != req.Header.ShardID {
					err = fmt.Errorf("cluster: requeue NewPointer routes to shard %d, expected %d: %w",
						sr.ShardID, req.Header.ShardID, stqueue.ErrInvalidArg)
				}
			} else if target, ok := tbl.RouteQueueGroup(req.Req.NewPointer.Scope.L4); ok && target.ShardID != req.Header.ShardID {
				err = fmt.Errorf("cluster: requeue NewPointer routes to shard %d, expected %d: %w",
					target.ShardID, req.Header.ShardID, stqueue.ErrInvalidArg)
			}
		}
		if err == nil {
			var scope stqueue.ScopePath
			scope, err = ms.queueGroup.RequeueLogicalWire(ctx, partID, epoch, req.Req, rawTok, req.Req.LogicalToken)
			out.attributeQueue(scope)
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		out.wireErr = err
		b, bp, encErr := encodeQueueRequeueRespMaybePooled(poolResp, QueueRequeueResp{
			Err: EncodeWireError(err),
		})
		out.respBP = bp
		return msgID, b, out, encErr

	case MsgQueueUnclaimAndPark:
		req, err := DecodeQueueUnclaimAndParkReq(payload)
		if err != nil {
			b, encErr := EncodeQueueUnclaimAndParkResp(QueueUnclaimAndParkResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(
			queueScopeFromPath(req.Req.Pointer.Scope),
			req.Req.Pointer.Scope.L4,
			int64(len(payload)),
		)
		out.attributeQueue(req.Req.Pointer.Scope)
		effHdr := req.Header
		var logicalPartID partition.PartitionID
		for i := range req.Req.Items {
			lt := req.Req.Items[i].LogicalToken
			if !hasLogicalLeaseToken(lt) {
				continue
			}
			if !lt.IsValid() {
				out.wireErr = stqueue.ErrInvalidLeaseToken
				b, encErr := EncodeQueueUnclaimAndParkResp(QueueUnclaimAndParkResp{Err: EncodeWireError(stqueue.ErrInvalidLeaseToken)})
				return msgID, b, out, encErr
			}
			if logicalPartID == 0 {
				logicalPartID = lt.PartitionID
			} else if logicalPartID != lt.PartitionID {
				out.wireErr = stqueue.ErrInvalidArg
				b, encErr := EncodeQueueUnclaimAndParkResp(QueueUnclaimAndParkResp{Err: EncodeWireError(stqueue.ErrInvalidArg)})
				return msgID, b, out, encErr
			}
		}
		if logicalPartID.Valid() {
			if effHdr.PartitionID != 0 && effHdr.PartitionID != logicalPartID {
				out.wireErr = stqueue.ErrInvalidLease
				b, encErr := EncodeQueueUnclaimAndParkResp(QueueUnclaimAndParkResp{Err: EncodeWireError(stqueue.ErrInvalidLease)})
				return msgID, b, out, encErr
			}
			effHdr.PartitionID = logicalPartID
		}
		var (
			ms         *mountedShard
			tbl        *Table
			termBefore uint64
		)
		if logicalPartID.Valid() {
			ms, tbl, termBefore, err = n.validateQueueShardDirect(effHdr, false)
			if err == nil && tbl != nil {
				if pidRaw, ok := tbl.QueueSlotPartitions.Route(QueueSlot(req.Req.Pointer.Scope.L4)); ok && partition.PartitionID(pidRaw) != logicalPartID {
					err = stqueue.ErrInvalidArg
				}
			}
		} else {
			ms, tbl, termBefore, err = n.validateQueueShardByGroup(effHdr, req.Req.Pointer.Scope.L4, false)
		}
		if err == nil {
			err = ms.replica.CheckPrimaryWrite()
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueUnclaimAndParkResp(QueueUnclaimAndParkResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		v2Req := req.Req
		var firstKey stqueue.ItemKey
		var firstRawTok uint64
		if len(v2Req.Items) > 0 {
			itemsCopy := make([]stqueue.AckLeaseReq, len(v2Req.Items))
			for i := range v2Req.Items {
				itemsCopy[i] = v2Req.Items[i]
				if hasLogicalLeaseToken(v2Req.Items[i].LogicalToken) {
					itemsCopy[i].LeaseToken = v2Req.Items[i].LogicalToken.Token
				} else {
					tok := v2Req.Items[i].LeaseToken
					if tok != 0 {
						if tokenShard := stqueue.ShardIDFromLeaseToken(tok); tokenShard != req.Header.ShardID {
							var tableVer uint64
							if tbl != nil {
								tableVer = tbl.Version
							}
							err = &WrongShardError{
								ShardID:         req.Header.ShardID,
								ExpectedShardID: tokenShard,
								TableVersion:    tableVer,
								Reason:          "queue lease token shard prefix mismatches header shard",
							}
							out.wireErr = err
							b, encErr := EncodeQueueUnclaimAndParkResp(QueueUnclaimAndParkResp{Err: EncodeWireError(err)})
							return msgID, b, out, encErr
						}
					}
					itemsCopy[i].LeaseToken = queueTokenFromWire(tok)
				}
				if firstRawTok == 0 && itemsCopy[i].LeaseToken != 0 {
					firstKey = itemsCopy[i].ItemIDHash
					firstRawTok = itemsCopy[i].LeaseToken
				}
			}
			v2Req.Items = itemsCopy
		}
		var (
			partID partition.PartitionID
			epoch  partition.OwnershipEpoch
		)
		if logicalPartID.Valid() {
			partID = logicalPartID
			epoch = n.resolveQueueGroupPartitionEpoch(effHdr, ms.queueGroup, partID, 0)
		} else if firstRawTok != 0 {
			partID, epoch, err = n.resolveQueueGroupPartitionForLease(ctx, effHdr, ms.queueGroup, firstKey, firstRawTok)
		} else {
			partID, epoch, err = n.resolveQueueGroupPartitionForScope(effHdr, ms.queueGroup, req.Req.Pointer.Scope.L4)
		}
		if err == nil {
			err = ms.queueGroup.UnclaimAndPark(ctx, partID, epoch, v2Req)
		}
		if err == nil {
			err = recheckRead(ms, termBefore, err)
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueUnclaimAndParkResp(QueueUnclaimAndParkResp{
			Err: EncodeWireError(err),
		})
		return msgID, b, out, encErr

	case MsgQueueClaimWork:
		req, err := DecodeQueueClaimWorkReq(payload)
		if err != nil {
			b, encErr := EncodeQueueClaimWorkResp(QueueClaimWorkResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(zero16, req.Req.OwnerID, int64(len(payload)))
		limit := n.cfg.ClaimWorkLimit
		if limit <= 0 {
			limit = DefaultClaimWorkLimit
		}
		if cur := n.claimWorkActive.Add(1); cur > int64(limit) {
			n.claimWorkActive.Add(-1)
			n.claimWorkRejected.Add(1)
			limitErr := fmt.Errorf("cluster: node ClaimWork limit %d exceeded: %w", limit, statestore.ErrLimitExceeded)
			out.wireErr = limitErr
			b, encErr := EncodeQueueClaimWorkResp(QueueClaimWorkResp{
				Err: EncodeWireError(limitErr),
			})
			return msgID, b, out, encErr
		}
		defer n.claimWorkActive.Add(-1)

		ms, _, termBefore, err := n.validateQueueShardDirect(req.Header, false)
		if err == nil {
			err = ms.replica.CheckPrimaryWrite()
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueClaimWorkResp(QueueClaimWorkResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}

		cwReq := req.Req
		cwReq.Provisional = true
		if cwReq.LeaseTTLMS <= 0 {
			cwReq.LeaseTTLMS = stqueue.DefaultProvisionalLeaseTTL.Milliseconds()
		}
		if cwReq.ShardID == 0 {
			cwReq.ShardID = req.Header.ShardID
		}

		if cwReq.Seq != 0 && cwReq.OwnerID != zero16 && n.queueWakeHub != nil {
			nonceKey := queueengine.ClaimWorkNonceKey{OwnerID: cwReq.OwnerID, Seq: cwReq.Seq}
			if err := n.queueWakeHub.AcquireNonce(ctx, nonceKey); err != nil {
				err = n.mapFencedError(req.Header.ShardID, err)
				out.wireErr = err
				b, encErr := EncodeQueueClaimWorkResp(QueueClaimWorkResp{Err: EncodeWireError(err)})
				return msgID, b, out, encErr
			}
			defer n.queueWakeHub.ReleaseNonce(nonceKey)
		}

		var (
			winPartID partition.PartitionID
			epoch     partition.OwnershipEpoch
			res       stqueue.ClaimWorkResp
		)
		verifyRead := func() error {
			return recheckRead(ms, termBefore, nil)
		}
		if req.Header.PartitionID != 0 {
			winPartID, epoch, err = n.resolveQueueGroupPartition(req.Header, ms.queueGroup)
			if err == nil {
				res, err = ms.queueGroup.ClaimWorkVerified(ctx, winPartID, epoch, cwReq, verifyRead)
			}
		} else {
			winPartID, res, err = ms.queueGroup.ClaimWorkAnyPartitionVerified(ctx, cwReq, verifyRead)
		}
		if err == nil && len(res.Items) == 0 {
			if rErr := recheckRead(ms, termBefore, nil); rErr != nil {
				err = rErr
			}
		}
		if err == nil && len(res.Items) > 0 {
			encodeClaimedItemsWireTokens(req.Header.ShardID, res.Items)
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, winPartID, epoch, err)
		b, bp, encErr := encodeQueueClaimWorkRespMaybePooled(poolResp, QueueClaimWorkResp{
			Err:  EncodeWireError(err),
			Resp: res,
		})
		if encErr == nil && err == nil && claimResponseTooLarge(len(b), len(res.Items)) {
			releaseBinBuf(bp)
			bp = nil
			n.log().Warn("cluster: QueueClaimWork response exceeded MaxQueueBulkResponseBytes",
				"node_id", n.cfg.NodeID,
				"shard_id", req.Header.ShardID,
				"encoded_bytes", len(b),
				"max_bytes", queueBulkResponseMaxBytes(),
			)
			n.releaseUnsentClaim(ctx, ms, queueengine.ClaimWorkNonceKey{OwnerID: cwReq.OwnerID, Seq: cwReq.Seq}, res.Pointer, res.Items)
			err = fmt.Errorf("cluster: QueueClaimWork response size %d exceeds max bulk response size %d: %w",
				len(b), queueBulkResponseMaxBytes(), stqueue.ErrMutationOutcomeUnknown)
			b, bp, encErr = encodeQueueClaimWorkRespMaybePooled(poolResp, QueueClaimWorkResp{
				Err: EncodeWireError(err),
			})
		}
		out.respBP = bp
		out.wireErr = err
		if err == nil && len(res.Items) > 0 {
			out.readBytes = int64(len(b))
			out.attributeQueue(res.Pointer.Scope)
			if sc := queueScopeFromPath(res.Pointer.Scope); sc != zero16 {
				out.queueScope = sc
				out.hasQueueScope = true
			}
			if grp := queueNonZero16(res.Items[0].GroupID, res.Pointer.Scope.L4); grp != zero16 {
				out.queueGroup = grp
				out.hasQueueGroup = true
			}
		}
		return msgID, b, out, encErr

	case MsgQueueClaimWorkNode:
		ctx, finish := engine.WithDeferredPostCommitWait(ctx)
		defer finish()
		return n.handleQueueClaimWorkNode(ctx, msgID, payload, poolResp)

	case MsgQueueCommitLease:
		req, err := decodeQueueCommitLeaseReqBorrowed(payload)
		if err != nil {
			b, bp, encErr := encodeQueueCommitLeaseRespMaybePooled(poolResp, QueueCommitLeaseResp{Err: EncodeWireError(err)})
			decOut := queueDecodeErrOutcome(err)
			decOut.respBP = bp
			return msgID, b, decOut, encErr
		}
		var commitScope [16]byte
		if len(req.Req.Next) > 0 {
			commitScope = queueScopeFromPath(req.Req.Next[0].Pointer.Scope)
		}
		out := newQueueOutcome(commitScope, [16]byte(req.Req.Ack.ItemIDHash), int64(len(payload)))
		ms, tbl, _, err := n.validateQueueShardByLease(req.Header, req.Req.Ack.LeaseToken, req.Req.Ack.LogicalToken, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, bp, encErr := encodeQueueCommitLeaseRespMaybePooled(poolResp, QueueCommitLeaseResp{Err: EncodeWireError(err)})
			out.respBP = bp
			return msgID, b, out, encErr
		}
		var (
			partID partition.PartitionID
			epoch  partition.OwnershipEpoch
			rawTok uint64
		)
		if hasLogicalLeaseToken(req.Req.Ack.LogicalToken) {
			partID = req.Req.Ack.LogicalToken.PartitionID
			epoch = n.resolveQueueGroupPartitionEpoch(req.Header, ms.queueGroup, partID, 0)
			rawTok = req.Req.Ack.LogicalToken.Token
		} else {
			rawTok = queueTokenFromWire(req.Req.Ack.LeaseToken)
			partID, epoch, err = n.resolveQueueGroupPartitionForLease(ctx, req.Header, ms.queueGroup, req.Req.Ack.ItemIDHash, rawTok)
		}
		if err == nil && tbl != nil {
			for i := range req.Req.Next {
				if pr, sr, ok := tbl.RouteQueueGroupPartition(req.Req.Next[i].Pointer.Scope.L4); ok {
					if pr.PartitionID != 0 && partID != 0 {
						if pr.PartitionID != partID {
							err = fmt.Errorf("cluster: commit lease next[%d] routes to partition %d, expected %d: %w",
								i, pr.PartitionID, partID, stqueue.ErrInvalidArg)
							break
						}
					} else if sr.ShardID != req.Header.ShardID {
						err = fmt.Errorf("cluster: commit lease next[%d] routes to shard %d, expected %d: %w",
							i, sr.ShardID, req.Header.ShardID, stqueue.ErrInvalidArg)
						break
					}
				} else if target, ok := tbl.RouteQueueGroup(req.Req.Next[i].Pointer.Scope.L4); ok && target.ShardID != req.Header.ShardID {
					err = fmt.Errorf("cluster: commit lease next[%d] routes to shard %d, expected %d: %w",
						i, target.ShardID, req.Header.ShardID, stqueue.ErrInvalidArg)
					break
				}
			}
		}
		var results []stqueue.EnqueueResp
		if err == nil {
			var scope stqueue.ScopePath
			results, scope, err = ms.queueGroup.CommitLeaseLogicalWire(ctx, partID, epoch, req.Req, rawTok, req.Req.Ack.LogicalToken)
			out.attributeQueue(scope)
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		out.wireErr = err
		if err != nil {
			results = nil
		}
		b, bp, encErr := encodeQueueCommitLeaseRespMaybePooled(poolResp, QueueCommitLeaseResp{
			Err:     EncodeWireError(err),
			Results: results,
		})
		out.respBP = bp
		return msgID, b, out, encErr

	case MsgQueueCancelItem:
		req, err := DecodeQueueCancelItemReq(payload)
		if err != nil {
			b, encErr := EncodeQueueCancelItemResp(QueueCancelItemResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(
			queueScopeFromPath(req.Req.Pointer.Scope),
			queueNonZero16(req.Req.GroupID, [16]byte(req.Req.ItemIDHash)),
			int64(len(payload)),
		)
		out.attributeQueue(req.Req.Pointer.Scope)
		var ms *mountedShard
		if req.Req.Pointer.Scope.L4 != zero16 {
			ms, _, _, err = n.validateQueueShardByGroup(req.Header, req.Req.Pointer.Scope.L4, true)
		} else {
			ms, _, _, err = n.validateQueueShardDirect(req.Header, true)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueCancelItemResp(QueueCancelItemResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetsForScope(req.Header, ms.queueGroup, req.Req.Pointer.Scope.L4)
		var (
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				if cerr := ms.queueGroup.CancelItem(ctx, tgt.partID, tgt.epoch, req.Req); cerr != nil {
					err = cerr
					break
				}
			}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueCancelItemResp(QueueCancelItemResp{Err: EncodeWireError(err)})
		return msgID, b, out, encErr

	case MsgQueueCancelPointer:
		req, err := DecodeQueueCancelPointerReq(payload)
		if err != nil {
			b, encErr := EncodeQueueCancelPointerResp(QueueCancelPointerResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(
			queueScopeFromPath(req.Pointer.Scope),
			req.Pointer.Scope.L4,
			int64(len(payload)),
		)
		out.attributeQueue(req.Pointer.Scope)
		ms, _, _, err := n.validateQueueShardByGroup(req.Header, req.Pointer.Scope.L4, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueCancelPointerResp(QueueCancelPointerResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetsForScopeMode(req.Header, ms.queueGroup, req.Pointer.Scope.L4, true)
		var (
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				if cerr := ms.queueGroup.CancelPointer(ctx, tgt.partID, tgt.epoch, req.Pointer); cerr != nil {
					err = cerr
					break
				}
			}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueCancelPointerResp(QueueCancelPointerResp{Err: EncodeWireError(err)})
		return msgID, b, out, encErr

	case MsgQueueCancelGroup:
		req, err := DecodeQueueCancelGroupReq(payload)
		if err != nil {
			b, encErr := EncodeQueueCancelGroupResp(QueueCancelGroupResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(req.Req.GroupScope, req.Req.GroupID, int64(len(payload)))
		var ms *mountedShard
		if req.Req.GroupScope != zero16 {
			ms, _, _, err = n.validateQueueShardByGroup(req.Header, req.Req.GroupScope, true)
		} else {
			ms, _, _, err = n.validateQueueShardDirect(req.Header, true)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueCancelGroupResp(QueueCancelGroupResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetsForScope(req.Header, ms.queueGroup, req.Req.GroupScope)
		var (
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				if cerr := ms.queueGroup.CancelGroup(ctx, tgt.partID, tgt.epoch, req.Req); cerr != nil {
					err = cerr
					break
				}
			}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueCancelGroupResp(QueueCancelGroupResp{Err: EncodeWireError(err)})
		return msgID, b, out, encErr

	case MsgQueueBulkCancel:
		req, err := DecodeQueueBulkCancelReq(payload)
		if err != nil {
			b, encErr := EncodeQueueBulkCancelResp(QueueBulkCancelResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(req.Req.GroupScope, req.Req.GroupScope, int64(len(payload)))
		var ms *mountedShard
		if req.Req.GroupScope != zero16 {
			ms, _, _, err = n.validateQueueShardByGroup(req.Header, req.Req.GroupScope, true)
		} else {
			ms, _, _, err = n.validateQueueShardDirect(req.Header, true)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueBulkCancelResp(QueueBulkCancelResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetsForScope(req.Header, ms.queueGroup, req.Req.GroupScope)
		var (
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				if cerr := ms.queueGroup.BulkCancel(ctx, tgt.partID, tgt.epoch, req.Req); cerr != nil {
					err = cerr
					break
				}
			}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueBulkCancelResp(QueueBulkCancelResp{Err: EncodeWireError(err)})
		return msgID, b, out, encErr

	case MsgQueueParkBucket:
		req, err := DecodeQueueParkBucketReq(payload)
		if err != nil {
			b, encErr := EncodeQueueParkBucketResp(QueueParkBucketResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(
			queueScopeFromPath(req.Req.Pointer.Scope),
			req.Req.Pointer.Scope.L4,
			int64(len(payload)),
		)
		out.attributeQueue(req.Req.Pointer.Scope)
		ms, _, _, err := n.validateQueueShardByGroup(req.Header, req.Req.Pointer.Scope.L4, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueParkBucketResp(QueueParkBucketResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetsForScopeMode(req.Header, ms.queueGroup, req.Req.Pointer.Scope.L4, true)
		var (
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				if perr := ms.queueGroup.ParkBucket(ctx, tgt.partID, tgt.epoch, req.Req); perr != nil {
					err = perr
					break
				}
			}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueParkBucketResp(QueueParkBucketResp{Err: EncodeWireError(err)})
		return msgID, b, out, encErr

	case MsgQueueWakeGroup:
		req, err := DecodeQueueWakeGroupReq(payload)
		if err != nil {
			b, encErr := EncodeQueueWakeGroupResp(QueueWakeGroupResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(
			queueScopeFromOptPointer(req.Req.Pointer, req.Req.GroupScope),
			wakeGroupScope(req.Req),
			int64(len(payload)),
		)
		if req.Req.Pointer == nil && req.Req.GroupScope == zero16 {
			out.wireErr = stqueue.ErrInvalidArg
			b, encErr := EncodeQueueWakeGroupResp(QueueWakeGroupResp{Err: EncodeWireError(stqueue.ErrInvalidArg)})
			return msgID, b, out, encErr
		}
		ms, _, termBefore, err := n.validateQueueShardByGroup(req.Header, wakeGroupScope(req.Req), false)
		if err == nil {
			err = ms.replica.CheckPrimaryWrite()
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueWakeGroupResp(QueueWakeGroupResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetsForScopeMode(req.Header, ms.queueGroup, wakeGroupScope(req.Req), req.Req.Pointer != nil)
		var (
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				if werr := ms.queueGroup.WakeGroup(ctx, tgt.partID, tgt.epoch, req.Req); werr != nil {
					err = werr
					break
				}
			}
		}
		if err == nil {
			err = recheckRead(ms, termBefore, err)
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueWakeGroupResp(QueueWakeGroupResp{Err: EncodeWireError(err)})
		return msgID, b, out, encErr

	case MsgQueueScavenge:
		req, err := DecodeQueueScavengeReq(payload)
		if err != nil {
			b, encErr := EncodeQueueScavengeResp(QueueScavengeResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(zero16, zero16, int64(len(payload)))
		ms, _, termBefore, err := n.validateQueueShardDirect(req.Header, false)
		if err == nil {
			err = ms.replica.CheckPrimaryWrite()
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueScavengeResp(QueueScavengeResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetPartitions(req.Header, ms.queueGroup)
		var (
			res        stqueue.ScavengeResp
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				partRes, serr := ms.queueGroup.Scavenge(ctx, tgt.partID, tgt.epoch, req.Req)
				if serr != nil {
					if errors.Is(serr, shard.ErrNeedsCatchup) {
						n.wakeReport()
					}
					err = serr
					break
				}
				res.Requeued += partRes.Requeued
				res.ProvisionalRequeued += partRes.ProvisionalRequeued
				res.ConfirmedRequeued += partRes.ConfirmedRequeued
				res.DroppedCanceled += partRes.DroppedCanceled
				res.ScavengeDropped += partRes.ScavengeDropped
			}
		}
		if err == nil {
			err = recheckRead(ms, termBefore, err)
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		if err != nil {
			res = stqueue.ScavengeResp{}
		}
		b, encErr := EncodeQueueScavengeResp(QueueScavengeResp{
			Err:  EncodeWireError(err),
			Resp: res,
		})
		return msgID, b, out, encErr

	case MsgQueueItemsByGroup:
		req, err := DecodeQueueItemsByGroupReq(payload)
		if err != nil {
			b, encErr := EncodeQueueItemsByGroupResp(QueueItemsByGroupResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(req.Req.GroupScope, req.Req.GroupID, 0)
		var (
			ms         *mountedShard
			termBefore uint64
		)
		if req.Req.GroupScope != zero16 {
			ms, _, termBefore, err = n.validateQueueShardByGroup(req.Header, req.Req.GroupScope, false)
		} else {
			ms, _, termBefore, err = n.validateQueueShardDirect(req.Header, false)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueItemsByGroupResp(QueueItemsByGroupResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetsForScope(req.Header, ms.queueGroup, req.Req.GroupScope)
		res := stqueue.ItemsByGroupResp{GroupID: req.Req.GroupID}
		var (
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				partRes, serr := ms.queueGroup.ItemsByGroup(ctx, tgt.partID, tgt.epoch, req.Req.GroupID)
				if serr != nil {
					err = serr
					break
				}
				res.Items = append(res.Items, partRes.Items...)
			}
		}
		var truncated bool
		if err = recheckRead(ms, termBefore, err); err != nil {
			res = stqueue.ItemsByGroupResp{}
		} else {
			res.Items = filterItemsByGroupCursor(res.Items, req.HasAfterCursor, req.AfterItemIDHash)
			res.Items, truncated = truncateItemsByGroup(res.Items, queueBulkResponseMaxBytes())
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueItemsByGroupResp(QueueItemsByGroupResp{
			Err:       EncodeWireError(err),
			GroupID:   res.GroupID,
			Items:     res.Items,
			Truncated: truncated,
		})
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueStats:
		req, err := DecodeQueueStatsReq(payload)
		if err != nil {
			b, encErr := EncodeQueueStatsResp(QueueStatsResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(zero16, zero16, 0)
		ms, _, termBefore, err := n.validateQueueShardDirect(req.Header, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueStatsResp(QueueStatsResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetPartitions(req.Header, ms.queueGroup)
		var (
			stats      stqueue.QueueStats
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				ps, serr := ms.queueGroup.Stats(ctx, tgt.partID, tgt.epoch)
				if serr != nil {
					err = serr
					break
				}
				stats.BacklogSize += ps.BacklogSize
				stats.InProgCount += ps.InProgCount
				stats.ReadyPointerCount += ps.ReadyPointerCount
				stats.ParkedPointerCount += ps.ParkedPointerCount
				stats.HotItemCount += ps.HotItemCount
				stats.L0ItemCount += ps.L0ItemCount
				stats.ColdItemCount += ps.ColdItemCount
				stats.PendingFinalizeCount += ps.PendingFinalizeCount
				stats.AllocatedHotChunks += ps.AllocatedHotChunks
				stats.AllocatedHotBytes += ps.AllocatedHotBytes
				stats.CanceledGroups += ps.CanceledGroups
				stats.CanceledItems += ps.CanceledItems
				stats.CanceledPointers += ps.CanceledPointers
				stats.BulkCancelRules += ps.BulkCancelRules
				stats.ScavengeDropped += ps.ScavengeDropped
				if ps.CommittedLSN > stats.CommittedLSN {
					stats.CommittedLSN = ps.CommittedLSN
				}
				if ps.PersistedCommitLSN > stats.PersistedCommitLSN {
					stats.PersistedCommitLSN = ps.PersistedCommitLSN
				}
				if ps.AppliedLSN > stats.AppliedLSN {
					stats.AppliedLSN = ps.AppliedLSN
				}
				if ps.CheckpointLSN > stats.CheckpointLSN {
					stats.CheckpointLSN = ps.CheckpointLSN
				}
			}
			if err == nil {
				stats.OverlayBytes = ms.queueGroup.OverlayBytes()
			}
		}
		if err = recheckRead(ms, termBefore, err); err != nil {
			stats = stqueue.QueueStats{}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueStatsResp(QueueStatsResp{
			Err:   EncodeWireError(err),
			Stats: stats,
		})
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueGroupSketches:
		req, err := DecodeQueueGroupSketchesReq(payload)
		if err != nil {
			b, encErr := EncodeQueueGroupSketchesResp(QueueGroupSketchesResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(req.GroupScope, req.GroupScope, 0)
		ms, _, termBefore, err := n.validateQueueShardByGroup(req.Header, req.GroupScope, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueGroupSketchesResp(QueueGroupSketchesResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		partID, epoch, err := n.resolveQueueGroupPartitionForScope(req.Header, ms.queueGroup, req.GroupScope)
		var (
			snap  stqueue.GroupSketchesSnapshot
			found bool
		)
		if err == nil {
			snap, found, err = ms.queueGroup.GroupSketches(ctx, partID, epoch, req.GroupScope)
		}
		if err = recheckRead(ms, termBefore, err); err != nil {
			snap = stqueue.GroupSketchesSnapshot{}
			found = false
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueGroupSketchesResp(QueueGroupSketchesResp{
			Err:      EncodeWireError(err),
			Found:    found,
			Snapshot: snap,
		})
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueTelemetrySnapshot:
		req, err := DecodeQueueTelemetrySnapshotReq(payload)
		if err != nil {
			b, encErr := EncodeQueueTelemetrySnapshotResp(QueueTelemetrySnapshotResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(zero16, zero16, 0)
		ms, _, termBefore, err := n.validateQueueShardDirect(req.Header, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueTelemetrySnapshotResp(QueueTelemetrySnapshotResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetPartitions(req.Header, ms.queueGroup)
		var (
			snap       stqueue.TopKSnapshot
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil && len(targets) > 0 {
			if len(targets) == 1 {
				lastPartID, lastEpoch = targets[0].partID, targets[0].epoch
				snap, err = ms.queueGroup.TelemetrySnapshot(ctx, targets[0].partID, targets[0].epoch, req.NowMS, req.Opts)
			} else {
				snaps := make([]stqueue.TopKSnapshot, 0, len(targets))
				for _, tgt := range targets {
					lastPartID, lastEpoch = tgt.partID, tgt.epoch
					ps, serr := ms.queueGroup.TelemetrySnapshot(ctx, tgt.partID, tgt.epoch, req.NowMS, req.Opts)
					if serr != nil {
						err = serr
						break
					}
					snaps = append(snaps, ps)
				}
				if err == nil {
					snap = queueengine.MergeTopKSnapshots(snaps...)
				}
			}
		}
		if err = recheckRead(ms, termBefore, err); err != nil {
			snap = stqueue.TopKSnapshot{}
		} else {
			boundTelemetrySnapshot(&snap, queueBulkResponseMaxBytes(), req.Opts.IncludeLatency)
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := encodeQueueTelemetrySnapshotResp(QueueTelemetrySnapshotResp{
			Err:      EncodeWireError(err),
			Snapshot: snap,
		}, req.Opts.IncludeLatency)
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueClientDeathStats:
		req, err := DecodeQueueClientDeathStatsReq(payload)
		if err != nil {
			b, encErr := EncodeQueueClientDeathStatsResp(QueueClientDeathStatsResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(zero16, zero16, 0)
		ms, _, termBefore, err := n.validateQueueShardDirect(req.Header, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueClientDeathStatsResp(QueueClientDeathStatsResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetPartitions(req.Header, ms.queueGroup)
		var (
			snap       stqueue.ClientDeathSnapshot
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil && len(targets) > 0 {
			if len(targets) == 1 {
				lastPartID, lastEpoch = targets[0].partID, targets[0].epoch
				snap, err = ms.queueGroup.ClientDeathStats(ctx, targets[0].partID, targets[0].epoch)
			} else {
				snaps := make([]stqueue.ClientDeathSnapshot, 0, len(targets))
				for _, tgt := range targets {
					lastPartID, lastEpoch = tgt.partID, tgt.epoch
					ps, serr := ms.queueGroup.ClientDeathStats(ctx, tgt.partID, tgt.epoch)
					if serr != nil {
						err = serr
						break
					}
					snaps = append(snaps, ps)
				}
				if err == nil {
					snap = queueengine.MergeClientDeathSnapshots(snaps...)
				}
			}
		}
		if err = recheckRead(ms, termBefore, err); err != nil {
			snap = stqueue.ClientDeathSnapshot{}
		} else {
			boundClientDeathSnapshot(&snap, queueBulkResponseMaxBytes())
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueClientDeathStatsResp(QueueClientDeathStatsResp{
			Err:      EncodeWireError(err),
			Snapshot: snap,
		})
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueInspectBucket:
		req, err := DecodeQueueInspectBucketReq(payload)
		if err != nil {
			b, encErr := EncodeQueueInspectBucketResp(QueueInspectBucketResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(queueScopeFromPath(req.Pointer.Scope), req.Pointer.Scope.L4, 0)
		out.attributeQueue(req.Pointer.Scope)
		ms, _, termBefore, err := n.validateQueueShardByGroup(req.Header, req.Pointer.Scope.L4, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueInspectBucketResp(QueueInspectBucketResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		partID, epoch, err := n.resolveQueueGroupPartitionForScope(req.Header, ms.queueGroup, req.Pointer.Scope.L4)
		var (
			ins   stqueue.BucketInspection
			found bool
		)
		if err == nil {
			ins, found, err = ms.queueGroup.InspectBucket(ctx, partID, epoch, req.Pointer)
		}
		if err = recheckRead(ms, termBefore, err); err != nil {
			ins = stqueue.BucketInspection{}
			found = false
		} else if found {
			boundBucketInspection(&ins, queueBulkResponseMaxBytes())
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueInspectBucketResp(QueueInspectBucketResp{
			Err:        EncodeWireError(err),
			Found:      found,
			Inspection: ins,
		})
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueInspectItem:
		req, err := DecodeQueueInspectItemReq(payload)
		if err != nil {
			b, encErr := EncodeQueueInspectItemResp(QueueInspectItemResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(
			queueScopeFromOptPointer(req.Req.Pointer, req.Req.GroupScope),
			[16]byte(req.Req.ItemIDHash),
			0,
		)
		ms, _, termBefore, err := n.validateQueueShardDirect(req.Header, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueInspectItemResp(QueueInspectItemResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		inspScope := req.Req.GroupScope
		if inspScope == zero16 && req.Req.Pointer != nil {
			inspScope = req.Req.Pointer.Scope.L4
		}
		targets, err := n.resolveQueueGroupTargetsForItemLookup(req.Header, ms.queueGroup, inspScope)
		var (
			ins        stqueue.ItemInspection
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			if len(targets) == 0 {
				err = stqueue.ErrNotFound
			} else {
				found := false
				for _, tgt := range targets {
					lastPartID, lastEpoch = tgt.partID, tgt.epoch
					pi, serr := ms.queueGroup.InspectItem(ctx, tgt.partID, tgt.epoch, req.Req.ItemIDHash)
					if serr == nil {
						ins = pi
						found = true
						break
					}
					if errors.Is(serr, stqueue.ErrNotFound) {
						continue
					}
					err = serr
					break
				}
				if err == nil && !found {
					err = stqueue.ErrNotFound
				}
			}
		}
		if err = recheckRead(ms, termBefore, err); err != nil {
			ins = stqueue.ItemInspection{}
		} else if ins.Item.LeaseToken != 0 {
			ins.Item.LeaseToken = wireLeaseTokenFromQueue(req.Header.ShardID, ins.Item.LeaseToken)
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueInspectItemResp(QueueInspectItemResp{
			Err:        EncodeWireError(err),
			Inspection: ins,
		})
		if err == nil {
			out.attributeQueue(ins.Item.Pointer.Scope)
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueSetScopePriority:
		req, err := DecodeQueueSetScopePriorityReq(payload)
		if err != nil {
			b, encErr := EncodeQueueSetScopePriorityResp(QueueSetScopePriorityResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		prioScope := req.Req.ScopeID
		prioGroup := req.Req.ScopeID
		var routeScope [16]byte
		if req.Req.Level == stqueue.ScopeLevelPointer {
			prioScope = queueScopeFromPath(req.Req.Pointer.Scope)
			prioGroup = req.Req.Pointer.Scope.L4
			routeScope = req.Req.Pointer.Scope.L4
		} else if req.Req.Level == stqueue.ScopeLevelL4 {
			routeScope = req.Req.ScopeID
		}
		out := newQueueOutcome(prioScope, prioGroup, int64(len(payload)))
		var ms *mountedShard
		switch {
		case req.Req.Level == stqueue.ScopeLevelPointer:
			ms, _, _, err = n.validateQueueShardByGroup(req.Header, req.Req.Pointer.Scope.L4, true)
		case req.Req.Level == stqueue.ScopeLevelL4 && req.Req.ScopeID != zero16:
			ms, _, _, err = n.validateQueueShardByGroup(req.Header, req.Req.ScopeID, true)
		default:
			ms, _, _, err = n.validateQueueShardDirect(req.Header, true)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueSetScopePriorityResp(QueueSetScopePriorityResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetsForScope(req.Header, ms.queueGroup, routeScope)
		var (
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				if serr := ms.queueGroup.SetScopePriority(ctx, tgt.partID, tgt.epoch, req.Req); serr != nil {
					err = serr
					break
				}
			}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueSetScopePriorityResp(QueueSetScopePriorityResp{Err: EncodeWireError(err)})
		return msgID, b, out, encErr

	case MsgQueuePauseScope:
		req, err := DecodeQueuePauseScopeReq(payload)
		if err != nil {
			b, encErr := EncodeQueuePauseScopeResp(QueuePauseScopeResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(req.Req.ScopeID, req.Req.ScopeID, int64(len(payload)))
		var (
			ms         *mountedShard
			routeScope [16]byte
		)
		if req.Req.Level == stqueue.ScopeLevelL4 && req.Req.ScopeID != zero16 {
			routeScope = req.Req.ScopeID
			ms, _, _, err = n.validateQueueShardByGroup(req.Header, req.Req.ScopeID, true)
		} else {
			ms, _, _, err = n.validateQueueShardDirect(req.Header, true)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueuePauseScopeResp(QueuePauseScopeResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetsForScope(req.Header, ms.queueGroup, routeScope)
		var (
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				if serr := ms.queueGroup.PauseScope(ctx, tgt.partID, tgt.epoch, req.Req); serr != nil {
					err = serr
					break
				}
			}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueuePauseScopeResp(QueuePauseScopeResp{Err: EncodeWireError(err)})
		return msgID, b, out, encErr

	case MsgQueueUnpauseScope:
		req, err := DecodeQueueUnpauseScopeReq(payload)
		if err != nil {
			b, encErr := EncodeQueueUnpauseScopeResp(QueueUnpauseScopeResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(req.Req.ScopeID, req.Req.ScopeID, int64(len(payload)))
		var (
			ms         *mountedShard
			routeScope [16]byte
		)
		if req.Req.Level == stqueue.ScopeLevelL4 && req.Req.ScopeID != zero16 {
			routeScope = req.Req.ScopeID
			ms, _, _, err = n.validateQueueShardByGroup(req.Header, req.Req.ScopeID, true)
		} else {
			ms, _, _, err = n.validateQueueShardDirect(req.Header, true)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueUnpauseScopeResp(QueueUnpauseScopeResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetsForScope(req.Header, ms.queueGroup, routeScope)
		var (
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				if serr := ms.queueGroup.UnpauseScope(ctx, tgt.partID, tgt.epoch, req.Req); serr != nil {
					err = serr
					break
				}
			}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueUnpauseScopeResp(QueueUnpauseScopeResp{Err: EncodeWireError(err)})
		return msgID, b, out, encErr

	case MsgQueueIsScopePaused:
		req, err := DecodeQueueIsScopePausedReq(payload)
		if err != nil {
			b, encErr := EncodeQueueIsScopePausedResp(QueueIsScopePausedResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(req.ScopeID, req.ScopeID, 0)
		var (
			ms         *mountedShard
			termBefore uint64
			routeScope [16]byte
		)
		if req.Level == stqueue.ScopeLevelL4 && req.ScopeID != zero16 {
			routeScope = req.ScopeID
			ms, _, termBefore, err = n.validateQueueShardByGroup(req.Header, req.ScopeID, false)
		} else {
			ms, _, termBefore, err = n.validateQueueShardDirect(req.Header, false)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueIsScopePausedResp(QueueIsScopePausedResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetsForScope(req.Header, ms.queueGroup, routeScope)
		var (
			paused     bool
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				pp, serr := ms.queueGroup.IsScopePaused(ctx, tgt.partID, tgt.epoch, req.Level, req.ScopeID)
				if serr != nil {
					err = serr
					break
				}
				if pp {
					paused = true
					break
				}
			}
		}
		if err = recheckRead(ms, termBefore, err); err != nil {
			paused = false
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueIsScopePausedResp(QueueIsScopePausedResp{
			Err:    EncodeWireError(err),
			Paused: paused,
		})
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueGetItem:
		req, err := DecodeQueueGetItemReq(payload)
		if err != nil {
			b, encErr := EncodeQueueGetItemResp(QueueGetItemResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(
			queueScopeFromOptPointer(req.Req.Pointer, req.Req.GroupScope),
			[16]byte(req.Req.ItemIDHash),
			0,
		)
		ms, _, termBefore, err := n.validateQueueShardDirect(req.Header, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueGetItemResp(QueueGetItemResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		getScope := req.Req.GroupScope
		if getScope == zero16 && req.Req.Pointer != nil {
			getScope = req.Req.Pointer.Scope.L4
		}
		targets, err := n.resolveQueueGroupTargetsForItemLookup(req.Header, ms.queueGroup, getScope)
		var (
			item       stqueue.StoredItem
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			if len(targets) == 0 {
				err = stqueue.ErrNotFound
			} else {
				found := false
				for _, tgt := range targets {
					lastPartID, lastEpoch = tgt.partID, tgt.epoch
					it, serr := ms.queueGroup.GetItem(ctx, tgt.partID, tgt.epoch, req.Req.ItemIDHash)
					if serr == nil {
						item = it
						found = true
						break
					}
					if errors.Is(serr, stqueue.ErrNotFound) {
						continue
					}
					err = serr
					break
				}
				if err == nil && !found {
					err = stqueue.ErrNotFound
				}
			}
		}
		if err = recheckRead(ms, termBefore, err); err != nil {
			item = stqueue.StoredItem{}
		} else if item.LeaseToken != 0 {
			item.LeaseToken = wireLeaseTokenFromQueue(req.Header.ShardID, item.LeaseToken)
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueGetItemResp(QueueGetItemResp{
			Err:  EncodeWireError(err),
			Item: item,
		})
		if err == nil {
			out.attributeQueue(item.Pointer.Scope)
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueuePeekPointer:
		req, err := DecodeQueuePeekPointerReq(payload)
		if err != nil {
			b, encErr := EncodeQueuePeekPointerResp(QueuePeekPointerResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(
			queueScopeFromPath(req.Req.Pointer.Scope),
			req.Req.Pointer.Scope.L4,
			0,
		)
		out.attributeQueue(req.Req.Pointer.Scope)
		ms, _, termBefore, err := n.validateQueueShardByGroup(req.Header, req.Req.Pointer.Scope.L4, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueuePeekPointerResp(QueuePeekPointerResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		partID, epoch, err := n.resolveQueueGroupPartitionForScope(req.Header, ms.queueGroup, req.Req.Pointer.Scope.L4)
		var items []stqueue.StoredItem
		if err == nil {
			items, err = ms.queueGroup.PeekPointer(ctx, partID, epoch, req.Req)
		}
		var truncated bool
		if err = recheckRead(ms, termBefore, err); err != nil {
			items = nil
		} else {
			for i := range items {
				if items[i].LeaseToken != 0 {
					items[i].LeaseToken = wireLeaseTokenFromQueue(req.Header.ShardID, items[i].LeaseToken)
				}
			}
			items, truncated = truncatePeekPointerItems(items, queueBulkResponseMaxBytes())
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		out.wireErr = err
		b, encErr := EncodeQueuePeekPointerResp(QueuePeekPointerResp{
			Err:       EncodeWireError(err),
			Items:     items,
			Truncated: truncated,
		})
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueScopeStats:
		req, err := DecodeQueueScopeStatsReq(payload)
		if err != nil {
			b, encErr := EncodeQueueScopeStatsResp(QueueScopeStatsResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(queueScopeFromPath(req.Scope), req.Scope.L4, 0)
		out.attributeQueue(req.Scope)
		var (
			ms         *mountedShard
			termBefore uint64
			routeScope [16]byte
		)
		if req.Level == stqueue.ScopeLevelL4 && req.Scope.L4 != zero16 {
			routeScope = req.Scope.L4
			ms, _, termBefore, err = n.validateQueueShardByGroup(req.Header, req.Scope.L4, false)
		} else {
			ms, _, termBefore, err = n.validateQueueShardDirect(req.Header, false)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueScopeStatsResp(QueueScopeStatsResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetsForScope(req.Header, ms.queueGroup, routeScope)
		var (
			stats      stqueue.ScopeStatsResp
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				ps, serr := ms.queueGroup.ScopeStats(ctx, tgt.partID, tgt.epoch, req.Scope, req.Level)
				if serr != nil {
					err = serr
					break
				}
				stats.ReadyCount += ps.ReadyCount
				stats.FutureCount += ps.FutureCount
				stats.InProgCount += ps.InProgCount
				stats.ParkedCount += ps.ParkedCount
				stats.ColdCount += ps.ColdCount
				stats.PointerCount += ps.PointerCount
			}
		}
		if err = recheckRead(ms, termBefore, err); err != nil {
			stats = stqueue.ScopeStatsResp{}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueScopeStatsResp(QueueScopeStatsResp{
			Err:   EncodeWireError(err),
			Stats: stats,
		})
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueListPointers:
		req, err := DecodeQueueListPointersReq(payload)
		if err != nil {
			b, encErr := EncodeQueueListPointersResp(QueueListPointersResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(queueScopeFromPath(req.Scope), req.Scope.L4, 0)
		out.attributeQueue(req.Scope)
		var (
			ms         *mountedShard
			termBefore uint64
			routeScope [16]byte
		)
		if req.Level == stqueue.ScopeLevelL4 && req.Scope.L4 != zero16 {
			routeScope = req.Scope.L4
			ms, _, termBefore, err = n.validateQueueShardByGroup(req.Header, req.Scope.L4, false)
		} else {
			ms, _, termBefore, err = n.validateQueueShardDirect(req.Header, false)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueListPointersResp(QueueListPointersResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetsForScope(req.Header, ms.queueGroup, routeScope)
		var (
			ptrs       []stqueue.PointerSummary
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				pp, serr := ms.queueGroup.ListPointers(ctx, tgt.partID, tgt.epoch, req.Scope, req.Level)
				if serr != nil {
					err = serr
					break
				}
				ptrs = append(ptrs, pp...)
			}
		}
		var truncated bool
		if err = recheckRead(ms, termBefore, err); err != nil {
			ptrs = nil
		} else {
			ptrs = filterListPointersCursor(ptrs, req.HasAfterCursor, req.AfterPointerHash)
			ptrs, truncated = truncateListPointers(ptrs, queueBulkResponseMaxBytes())
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueListPointersResp(QueueListPointersResp{
			Err:       EncodeWireError(err),
			Pointers:  ptrs,
			Truncated: truncated,
		})
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueReadyPointers:
		req, err := DecodeQueueReadyPointersReq(payload)
		if err != nil {
			b, encErr := EncodeQueueReadyPointersResp(QueueReadyPointersResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(zero16, zero16, 0)
		ms, _, termBefore, err := n.validateQueueShardDirect(req.Header, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueReadyPointersResp(QueueReadyPointersResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetPartitions(req.Header, ms.queueGroup)
		var (
			events     []stqueue.ReadyEvent
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				pe, serr := ms.queueGroup.ReadyPointers(ctx, tgt.partID, tgt.epoch)
				if serr != nil {
					err = serr
					break
				}
				events = append(events, pe...)
			}
		}
		var truncated bool
		if err = recheckRead(ms, termBefore, err); err != nil {
			events = nil
		} else {
			events = filterReadyPointersCursor(events, req.HasAfterCursor, req.AfterPointerHash)
			events, truncated = truncateReadyPointers(events, queueBulkResponseMaxBytes())
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueReadyPointersResp(QueueReadyPointersResp{
			Err:       EncodeWireError(err),
			Events:    events,
			Truncated: truncated,
		})
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueMutateItemByID:
		req, err := DecodeQueueMutateItemByIDReq(payload)
		if err != nil {
			b, encErr := EncodeQueueMutateItemByIDResp(QueueMutateItemByIDResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(
			queueScopeFromOptPointer(req.Req.Pointer, req.Req.GroupScope),
			[16]byte(req.Req.ItemIDHash),
			int64(len(payload)),
		)
		ms, _, _, err := n.validateQueueShardDirect(req.Header, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueMutateItemByIDResp(QueueMutateItemByIDResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		mutScope := req.Req.GroupScope
		if mutScope == zero16 && req.Req.Pointer != nil {
			mutScope = req.Req.Pointer.Scope.L4
		}
		targets, err := n.resolveQueueGroupTargetsForItemLookup(req.Header, ms.queueGroup, mutScope)
		var (
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			if len(targets) == 0 {
				err = stqueue.ErrNotFound
			} else {
				found := false
				for _, tgt := range targets {
					lastPartID, lastEpoch = tgt.partID, tgt.epoch
					merr := ms.queueGroup.MutateItemByID(ctx, tgt.partID, tgt.epoch, req.Req)
					if merr == nil {
						found = true
						break
					}
					if errors.Is(merr, stqueue.ErrNotFound) {
						continue
					}
					err = merr
					break
				}
				if err == nil && !found {
					err = stqueue.ErrNotFound
				}
			}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueMutateItemByIDResp(QueueMutateItemByIDResp{Err: EncodeWireError(err)})
		return msgID, b, out, encErr

	case MsgQueueGetSingleton:
		req, err := DecodeQueueGetSingletonReq(payload)
		if err != nil {
			b, encErr := EncodeQueueGetSingletonResp(QueueGetSingletonResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(req.ScopeL4, req.KeyHash, 0)
		ms, _, termBefore, err := n.validateQueueShardByGroup(req.Header, req.ScopeL4, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueGetSingletonResp(QueueGetSingletonResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		partID, epoch, err := n.resolveQueueGroupPartitionForScope(req.Header, ms.queueGroup, req.ScopeL4)
		var (
			gid   [16]byte
			found bool
		)
		if err == nil {
			gid, found, err = ms.queueGroup.GetSingletonRunID(ctx, partID, epoch, req.ScopeL4, req.KeyHash)
		}
		if err = recheckRead(ms, termBefore, err); err != nil {
			gid = [16]byte{}
			found = false
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueGetSingletonResp(QueueGetSingletonResp{
			Err:     EncodeWireError(err),
			Found:   found,
			GroupID: gid,
		})
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueReleaseSingleton:
		req, err := DecodeQueueReleaseSingletonReq(payload)
		if err != nil {
			b, encErr := EncodeQueueReleaseSingletonResp(QueueReleaseSingletonResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(
			req.Req.ScopeL4,
			queueNonZero16(req.Req.ExpectedGroupID, req.Req.KeyHash),
			int64(len(payload)),
		)
		ms, _, _, err := n.validateQueueShardByGroup(req.Header, req.Req.ScopeL4, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueReleaseSingletonResp(QueueReleaseSingletonResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		partID, epoch, err := n.resolveQueueGroupPartitionForScope(req.Header, ms.queueGroup, req.Req.ScopeL4)
		var (
			prevGID  [16]byte
			released bool
		)
		if err == nil {
			prevGID, released, err = ms.queueGroup.ReleaseSingleton(ctx, partID, epoch, req.Req)
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		out.wireErr = err
		if err != nil {
			prevGID = [16]byte{}
			released = false
		}
		b, encErr := EncodeQueueReleaseSingletonResp(QueueReleaseSingletonResp{
			Err:         EncodeWireError(err),
			Released:    released,
			PrevGroupID: prevGID,
		})
		return msgID, b, out, encErr

	case MsgQueueInspectRun:
		req, err := DecodeQueueInspectRunReq(payload)
		if err != nil {
			b, encErr := EncodeQueueInspectRunResp(QueueInspectRunResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(req.ScopeL4, req.GroupID, 0)
		var (
			ms         *mountedShard
			termBefore uint64
		)
		if req.ScopeL4 != zero16 {
			ms, _, termBefore, err = n.validateQueueShardByGroup(req.Header, req.ScopeL4, false)
		} else {
			ms, _, termBefore, err = n.validateQueueShardDirect(req.Header, false)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueInspectRunResp(QueueInspectRunResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		var (
			targets    []queueGroupPartitionTarget
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
			res        stqueue.InspectRunResp
		)
		err = recheckRead(ms, termBefore, nil)
		if err == nil {
			targets, err = n.resolveQueueGroupTargetsForScope(req.Header, ms.queueGroup, req.ScopeL4)
		}
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				pr, serr := ms.queueGroup.InspectRun(ctx, tgt.partID, tgt.epoch, req.ScopeL4, req.GroupID)
				if serr != nil {
					if errors.Is(serr, stqueue.ErrRunNotTracked) {
						continue
					}
					err = serr
					break
				}
				res.NormalJobs += pr.NormalJobs
				res.Finalizing = res.Finalizing || pr.Finalizing
				res.Tracked = res.Tracked || pr.Tracked
				res.HasSingleton = res.HasSingleton || pr.HasSingleton
			}
		}
		if err = recheckRead(ms, termBefore, err); err != nil {
			res = stqueue.InspectRunResp{}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueInspectRunResp(QueueInspectRunResp{
			Err:  EncodeWireError(err),
			Resp: res,
		})
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueConfirmLeaseBatch:
		req, err := DecodeQueueConfirmLeaseBatchReq(payload)
		if err != nil {
			b, encErr := EncodeQueueConfirmLeaseBatchResp(QueueConfirmLeaseBatchResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		var firstItem [16]byte
		if len(req.Req.Items) > 0 {
			firstItem = [16]byte(req.Req.Items[0].ItemIDHash)
		}
		out := newQueueOutcome(zero16, firstItem, int64(len(payload)))
		effHdr := req.Header
		if effHdr.PartitionID == 0 {
			var singlePID partition.PartitionID
			samePID := true
			for i := range req.Req.Items {
				lt := req.Req.Items[i].LogicalToken
				if !hasLogicalLeaseToken(lt) || !lt.PartitionID.Valid() {
					samePID = false
					break
				}
				if singlePID == 0 {
					singlePID = lt.PartitionID
				} else if singlePID != lt.PartitionID {
					samePID = false
					break
				}
			}
			if samePID && singlePID.Valid() && req.Req.Park == nil {
				effHdr.PartitionID = singlePID
			}
		}
		var (
			ms         *mountedShard
			tbl        *Table
			termBefore uint64
		)
		if req.Req.Park != nil {
			out.attributeQueue(req.Req.Park.Pointer.Scope)
			ms, tbl, termBefore, err = n.validateQueueShardByGroup(effHdr, req.Req.Park.Pointer.Scope.L4, false)
		} else {
			ms, tbl, termBefore, err = n.validateQueueShardDirect(effHdr, false)
		}
		if err == nil {
			err = ms.replica.CheckPrimaryWrite()
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueConfirmLeaseBatchResp(QueueConfirmLeaseBatchResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		if len(req.Req.Items) > stqueue.MaxLeaseBatchItems {
			err = stqueue.ErrInvalidArg
			out.wireErr = err
			b, encErr := EncodeQueueConfirmLeaseBatchResp(QueueConfirmLeaseBatchResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		v2Items := make([]stqueue.ConfirmLeaseReq, len(req.Req.Items))
		for i := range req.Req.Items {
			v2Items[i] = req.Req.Items[i]
			if hasLogicalLeaseToken(req.Req.Items[i].LogicalToken) {
				v2Items[i].LeaseToken = req.Req.Items[i].LogicalToken.Token
				continue
			}
			tok := req.Req.Items[i].LeaseToken
			if tok != 0 {
				if tokenShard := stqueue.ShardIDFromLeaseToken(tok); tokenShard != req.Header.ShardID {
					var tableVer uint64
					if tbl != nil {
						tableVer = tbl.Version
					}
					err = &WrongShardError{
						ShardID:         req.Header.ShardID,
						ExpectedShardID: tokenShard,
						TableVersion:    tableVer,
						Reason:          "queue lease token shard prefix mismatches header shard",
					}
					out.wireErr = err
					b, encErr := EncodeQueueConfirmLeaseBatchResp(QueueConfirmLeaseBatchResp{Err: EncodeWireError(err)})
					return msgID, b, out, encErr
				}
			}
			v2Items[i].LeaseToken = queueTokenFromWire(tok)
		}
		var firstKey stqueue.ItemKey
		var firstRawTok uint64
		for i := range v2Items {
			if v2Items[i].LeaseToken != 0 {
				firstKey = v2Items[i].ItemIDHash
				firstRawTok = v2Items[i].LeaseToken
				break
			}
		}
		partID, epoch, err := n.resolveQueueGroupPartitionForLease(ctx, effHdr, ms.queueGroup, firstKey, firstRawTok)
		var res stqueue.ConfirmLeaseBatchResp
		if err == nil {
			if effHdr.PartitionID == 0 && (len(v2Items) > 1 || req.Req.Park != nil) {
				// Group items by their owning partition so batches spanning
				// multiple partitions hosted by this QueueGroup confirm cleanly.
				type partBatch struct {
					partID  partition.PartitionID
					epoch   partition.OwnershipEpoch
					indices []int
					items   []stqueue.ConfirmLeaseReq
					park    *stqueue.ConfirmLeasePark
				}
				byPart := make(map[partition.PartitionID]*partBatch, 2)
				var order []partition.PartitionID
				for i := range v2Items {
					var (
						pid partition.PartitionID
						ep  partition.OwnershipEpoch
					)
					if hasLogicalLeaseToken(v2Items[i].LogicalToken) && v2Items[i].LogicalToken.PartitionID.Valid() {
						pid = v2Items[i].LogicalToken.PartitionID
						ep = n.resolveQueueGroupPartitionEpoch(effHdr, ms.queueGroup, pid, 0)
					} else if rpid, rep, ok := ms.queueGroup.ResolvePartitionForLease(ctx, v2Items[i].ItemIDHash, v2Items[i].LeaseToken); ok {
						pid = rpid
						ep = n.resolveQueueGroupPartitionEpoch(effHdr, ms.queueGroup, pid, rep)
					} else {
						pid, ep = partID, epoch
					}
					pb := byPart[pid]
					if pb == nil {
						pb = &partBatch{partID: pid, epoch: ep}
						byPart[pid] = pb
						order = append(order, pid)
					}
					pb.indices = append(pb.indices, i)
					pb.items = append(pb.items, v2Items[i])
				}
				if req.Req.Park != nil {
					parkPID, parkEp, parkErr := n.resolveQueueGroupPartitionForScope(req.Header, ms.queueGroup, req.Req.Park.Pointer.Scope.L4)
					if parkErr != nil {
						err = parkErr
					} else {
						pb := byPart[parkPID]
						if pb == nil {
							pb = &partBatch{partID: parkPID, epoch: parkEp}
							byPart[parkPID] = pb
							order = append(order, parkPID)
						}
						pb.park = req.Req.Park
					}
				}
				if err == nil && len(order) == 1 {
					pb := byPart[order[0]]
					partID, epoch = pb.partID, pb.epoch
					v2Req := req.Req
					v2Req.Items = pb.items
					v2Req.Park = pb.park
					res, err = ms.queueGroup.ConfirmLeaseBatch(ctx, partID, epoch, v2Req)
				} else if err == nil {
					type partOutcome struct {
						res stqueue.ConfirmLeaseBatchResp
						err error
					}
					outcomes := make([]partOutcome, len(order))
					var wg sync.WaitGroup
					wg.Add(len(order))
					for bi, pid := range order {
						pb := byPart[pid]
						go func(idx int, b *partBatch) {
							defer wg.Done()
							subRes, subErr := ms.queueGroup.ConfirmLeaseBatch(ctx, b.partID, b.epoch, stqueue.ConfirmLeaseBatchReq{
								Items: b.items,
								Park:  b.park,
							})
							outcomes[idx] = partOutcome{res: subRes, err: subErr}
						}(bi, pb)
					}
					wg.Wait()

					anyCommitted := false
					for bi := range outcomes {
						if outcomes[bi].err == nil {
							anyCommitted = true
							break
						}
					}
					if !anyCommitted {
						errs := make([]error, len(outcomes))
						for bi := range outcomes {
							errs[bi] = outcomes[bi].err
						}
						failed := batchFailureIndex(errs)
						pb := byPart[order[failed]]
						partID, epoch = pb.partID, pb.epoch
						err = errs[failed]
						res = stqueue.ConfirmLeaseBatchResp{}
					} else {
						res.Results = make([]stqueue.ConfirmLeaseItemResult, len(v2Items))
						for bi, pid := range order {
							pb := byPart[pid]
							if outcomes[bi].err != nil {
								mappedSubErr := n.mapQueueGroupRPCErr(req.Header.ShardID, pb.partID, pb.epoch, outcomes[bi].err)
								for _, origIdx := range pb.indices {
									res.Results[origIdx] = stqueue.ConfirmLeaseItemResult{Err: mappedSubErr}
								}
								continue
							}
							subRes := outcomes[bi].res
							for j, origIdx := range pb.indices {
								if j < len(subRes.Results) {
									res.Results[origIdx] = subRes.Results[j]
								}
							}
						}
					}
				}
			} else {
				v2Req := req.Req
				v2Req.Items = v2Items
				res, err = ms.queueGroup.ConfirmLeaseBatch(ctx, partID, epoch, v2Req)
			}
		}
		if err == nil {
			if rErr := recheckRead(ms, termBefore, nil); rErr != nil {
				err = rErr
				res = stqueue.ConfirmLeaseBatchResp{}
			}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		out.wireErr = err
		wireResp := QueueConfirmLeaseBatchResp{
			Err: EncodeWireError(err),
		}
		if err == nil && len(res.Results) > 0 {
			wireResp.Results = make([]QueueConfirmLeaseBatchItemResp, len(res.Results))
			for i := range res.Results {
				wireResp.Results[i] = QueueConfirmLeaseBatchItemResp{
					Err:              EncodeWireError(res.Results[i].Err),
					LeaseExpiresAtMS: res.Results[i].LeaseExpiresAtMS,
				}
			}
		}
		b, bp, encErr := encodeQueueConfirmLeaseBatchRespMaybePooled(poolResp, wireResp)
		out.respBP = bp
		return msgID, b, out, encErr

	case MsgQueueAckLeaseBatch:
		req, err := DecodeQueueAckLeaseBatchReq(payload)
		if err != nil {
			b, encErr := EncodeQueueAckLeaseBatchResp(QueueAckLeaseBatchResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		var firstItem [16]byte
		if len(req.Req.Items) > 0 {
			firstItem = [16]byte(req.Req.Items[0].ItemIDHash)
		}
		out := newQueueOutcome(zero16, firstItem, int64(len(payload)))
		effHdr := req.Header
		if effHdr.PartitionID == 0 {
			var singlePID partition.PartitionID
			samePID := true
			for i := range req.Req.Items {
				lt := req.Req.Items[i].LogicalToken
				if !hasLogicalLeaseToken(lt) || !lt.PartitionID.Valid() {
					samePID = false
					break
				}
				if singlePID == 0 {
					singlePID = lt.PartitionID
				} else if singlePID != lt.PartitionID {
					samePID = false
					break
				}
			}
			if samePID && singlePID.Valid() {
				effHdr.PartitionID = singlePID
			}
		}
		ms, tbl, _, err := n.validateQueueShardDirect(effHdr, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueAckLeaseBatchResp(QueueAckLeaseBatchResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		if len(req.Req.Items) > stqueue.MaxLeaseBatchItems {
			err = stqueue.ErrInvalidArg
			out.wireErr = err
			b, encErr := EncodeQueueAckLeaseBatchResp(QueueAckLeaseBatchResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		v2Items := make([]stqueue.AckLeaseReq, len(req.Req.Items))
		for i := range req.Req.Items {
			v2Items[i] = req.Req.Items[i]
			if hasLogicalLeaseToken(req.Req.Items[i].LogicalToken) {
				v2Items[i].LeaseToken = req.Req.Items[i].LogicalToken.Token
				continue
			}
			tok := req.Req.Items[i].LeaseToken
			if tok != 0 {
				if tokenShard := stqueue.ShardIDFromLeaseToken(tok); tokenShard != req.Header.ShardID {
					var tableVer uint64
					if tbl != nil {
						tableVer = tbl.Version
					}
					err = &WrongShardError{
						ShardID:         req.Header.ShardID,
						ExpectedShardID: tokenShard,
						TableVersion:    tableVer,
						Reason:          "queue lease token shard prefix mismatches header shard",
					}
					out.wireErr = err
					b, encErr := EncodeQueueAckLeaseBatchResp(QueueAckLeaseBatchResp{Err: EncodeWireError(err)})
					return msgID, b, out, encErr
				}
			}
			v2Items[i].LeaseToken = queueTokenFromWire(tok)
		}
		var firstKey stqueue.ItemKey
		var firstRawTok uint64
		for i := range v2Items {
			if v2Items[i].LeaseToken != 0 {
				firstKey = v2Items[i].ItemIDHash
				firstRawTok = v2Items[i].LeaseToken
				break
			}
		}
		partID, epoch, err := n.resolveQueueGroupPartitionForLease(ctx, effHdr, ms.queueGroup, firstKey, firstRawTok)
		var res stqueue.AckLeaseBatchResp
		if err == nil {
			if effHdr.PartitionID == 0 && len(v2Items) > 1 {
				type partBatch struct {
					partID  partition.PartitionID
					epoch   partition.OwnershipEpoch
					indices []int
					items   []stqueue.AckLeaseReq
				}
				byPart := make(map[partition.PartitionID]*partBatch, 2)
				var order []partition.PartitionID
				for i := range v2Items {
					var (
						pid partition.PartitionID
						ep  partition.OwnershipEpoch
					)
					if hasLogicalLeaseToken(v2Items[i].LogicalToken) && v2Items[i].LogicalToken.PartitionID.Valid() {
						pid = v2Items[i].LogicalToken.PartitionID
						ep = n.resolveQueueGroupPartitionEpoch(effHdr, ms.queueGroup, pid, 0)
					} else if rpid, rep, ok := ms.queueGroup.ResolvePartitionForLease(ctx, v2Items[i].ItemIDHash, v2Items[i].LeaseToken); ok {
						pid = rpid
						ep = n.resolveQueueGroupPartitionEpoch(effHdr, ms.queueGroup, pid, rep)
					} else {
						pid, ep = partID, epoch
					}
					pb := byPart[pid]
					if pb == nil {
						pb = &partBatch{partID: pid, epoch: ep}
						byPart[pid] = pb
						order = append(order, pid)
					}
					pb.indices = append(pb.indices, i)
					pb.items = append(pb.items, v2Items[i])
				}
				if len(order) == 1 {
					pb := byPart[order[0]]
					partID, epoch = pb.partID, pb.epoch
					v2Req := req.Req
					v2Req.Items = pb.items
					res, err = ms.queueGroup.AckLeaseBatch(ctx, partID, epoch, v2Req)
				} else {
					type partOutcome struct {
						res stqueue.AckLeaseBatchResp
						err error
					}
					outcomes := make([]partOutcome, len(order))
					var wg sync.WaitGroup
					wg.Add(len(order))
					for bi, pid := range order {
						pb := byPart[pid]
						go func(idx int, b *partBatch) {
							defer wg.Done()
							subRes, subErr := ms.queueGroup.AckLeaseBatch(ctx, b.partID, b.epoch, stqueue.AckLeaseBatchReq{Items: b.items})
							outcomes[idx] = partOutcome{res: subRes, err: subErr}
						}(bi, pb)
					}
					wg.Wait()

					anyCommitted := false
					for bi := range outcomes {
						if outcomes[bi].err == nil {
							anyCommitted = true
							break
						}
					}
					if !anyCommitted {
						errs := make([]error, len(outcomes))
						for bi := range outcomes {
							errs[bi] = outcomes[bi].err
						}
						failed := batchFailureIndex(errs)
						pb := byPart[order[failed]]
						partID, epoch = pb.partID, pb.epoch
						err = errs[failed]
						res = stqueue.AckLeaseBatchResp{}
					} else {
						res.Results = make([]stqueue.AckLeaseItemResult, len(v2Items))
						for bi, pid := range order {
							pb := byPart[pid]
							if outcomes[bi].err != nil {
								mappedSubErr := n.mapQueueGroupRPCErr(req.Header.ShardID, pb.partID, pb.epoch, outcomes[bi].err)
								for _, origIdx := range pb.indices {
									res.Results[origIdx] = stqueue.AckLeaseItemResult{Err: mappedSubErr}
								}
								continue
							}
							subRes := outcomes[bi].res
							for j, origIdx := range pb.indices {
								if j < len(subRes.Results) {
									res.Results[origIdx] = subRes.Results[j]
								}
							}
						}
					}
				}
			} else {
				v2Req := req.Req
				v2Req.Items = v2Items
				res, err = ms.queueGroup.AckLeaseBatch(ctx, partID, epoch, v2Req)
			}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		out.wireErr = err
		wireResp := QueueAckLeaseBatchResp{
			Err: EncodeWireError(err),
		}
		if err == nil && len(res.Results) > 0 {
			wireResp.Results = make([]QueueAckLeaseBatchItemResp, len(res.Results))
			for i := range res.Results {
				wireResp.Results[i] = QueueAckLeaseBatchItemResp{
					Err: EncodeWireError(res.Results[i].Err),
				}
			}
		}
		b, bp, encErr := encodeQueueAckLeaseBatchRespMaybePooled(poolResp, wireResp)
		out.respBP = bp
		return msgID, b, out, encErr

	default:
		err := fmt.Errorf("%w: unsupported queue client msgID %d", ErrInvalidMessage, msgID)
		return msgID, EncodeErrorResp(err), queueDecodeErrOutcome(err), nil
	}
}

// isEnqueueBatchShardErr reports whether an enqueue error represents a shard,
// replication, overload, or context failure rather than a per-item logical
// rejection (such as duplicate, singleton conflict, canceled, or invalid arg).
func isEnqueueBatchShardErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, stqueue.ErrDuplicateItem) ||
		errors.Is(err, stqueue.ErrIdempotentDuplicate) ||
		errors.Is(err, stqueue.ErrSingletonExists) ||
		errors.Is(err, stqueue.ErrCanceled) ||
		errors.Is(err, stqueue.ErrInvalidArg) {
		return false
	}
	return true
}

// enqueueBatchUnattemptedTailErr returns a retryable non-unknown error for
// unattempted tail items after an earlier item failed with
// ErrMutationOutcomeUnknown, so callers can safely retry the unattempted tail.
func (n *Node) enqueueBatchUnattemptedTailErr(ctx context.Context, ms *mountedShard, shardID uint32) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if ms != nil && ms.replica != nil {
		if pwErr := ms.replica.CheckPrimaryWrite(); pwErr != nil {
			return pwErr
		}
	}
	return n.mapFencedError(shardID, stqueue.ErrFenced)
}

func wakeGroupScope(req stqueue.WakeGroupReq) [16]byte {
	var zero [16]byte
	if req.Pointer != nil && req.Pointer.Scope.L4 != zero {
		return req.Pointer.Scope.L4
	}
	return req.GroupScope
}

func truncatePeekPointerItems(items []stqueue.StoredItem, maxBytes int) ([]stqueue.StoredItem, bool) {
	if len(items) <= 1 {
		return items, false
	}
	total := queuePeekPointerRespHeaderBytes
	for i := range items {
		sz := queueStoredItemWireSize(&items[i])
		if i >= 1 && total+sz > maxBytes {
			return items[:i], true
		}
		total += sz
	}
	return items, false
}

func truncateListPointers(ptrs []stqueue.PointerSummary, maxBytes int) ([]stqueue.PointerSummary, bool) {
	if len(ptrs) <= 1 {
		return ptrs, false
	}
	total := queueListPointersRespHeaderBytes
	for i := range ptrs {
		if i >= 1 && total+queuePointerSummaryWireSize > maxBytes {
			return ptrs[:i], true
		}
		total += queuePointerSummaryWireSize
	}
	return ptrs, false
}

func truncateReadyPointers(events []stqueue.ReadyEvent, maxBytes int) ([]stqueue.ReadyEvent, bool) {
	if len(events) <= 1 {
		return events, false
	}
	total := queueReadyPointersRespHeaderBytes
	for i := range events {
		if i >= 1 && total+queueReadyEventWireSize > maxBytes {
			return events[:i], true
		}
		total += queueReadyEventWireSize
	}
	return events, false
}

func filterListPointersCursor(ptrs []stqueue.PointerSummary, hasCursor bool, afterHash [16]byte) []stqueue.PointerSummary {
	if len(ptrs) == 0 {
		return ptrs
	}
	slices.SortFunc(ptrs, func(a, b stqueue.PointerSummary) int {
		ha := a.Pointer.PointerHash()
		hb := b.Pointer.PointerHash()
		return bytes.Compare(ha[:], hb[:])
	})
	if !hasCursor {
		return ptrs
	}
	idx := sort.Search(len(ptrs), func(i int) bool {
		h := ptrs[i].Pointer.PointerHash()
		return bytes.Compare(h[:], afterHash[:]) > 0
	})
	return ptrs[idx:]
}

func filterReadyPointersCursor(events []stqueue.ReadyEvent, hasCursor bool, afterHash [16]byte) []stqueue.ReadyEvent {
	if len(events) == 0 {
		return events
	}
	slices.SortFunc(events, func(a, b stqueue.ReadyEvent) int {
		ha := a.Pointer.PointerHash()
		hb := b.Pointer.PointerHash()
		return bytes.Compare(ha[:], hb[:])
	})
	if !hasCursor {
		return events
	}
	idx := sort.Search(len(events), func(i int) bool {
		h := events[i].Pointer.PointerHash()
		return bytes.Compare(h[:], afterHash[:]) > 0
	})
	return events[idx:]
}

func filterItemsByGroupCursor(items []stqueue.GroupJobSummary, hasCursor bool, afterKey stqueue.ItemKey) []stqueue.GroupJobSummary {
	if len(items) == 0 {
		return items
	}
	slices.SortFunc(items, func(a, b stqueue.GroupJobSummary) int {
		return bytes.Compare(a.ItemIDHash[:], b.ItemIDHash[:])
	})
	if !hasCursor {
		return items
	}
	idx := sort.Search(len(items), func(i int) bool {
		return bytes.Compare(items[i].ItemIDHash[:], afterKey[:]) > 0
	})
	return items[idx:]
}

func truncateItemsByGroup(items []stqueue.GroupJobSummary, maxBytes int) ([]stqueue.GroupJobSummary, bool) {
	if len(items) <= 1 {
		return items, false
	}
	total := queueItemsByGroupRespHeaderBytes
	for i := range items {
		if i >= 1 && total+queueGroupJobSummaryWireSize > maxBytes {
			return items[:i], true
		}
		total += queueGroupJobSummaryWireSize
	}
	return items, false
}

func trimTopKeySliceToBudget(entries []stqueue.TopKeyEntry, budget int) ([]stqueue.TopKeyEntry, int) {
	if len(entries) == 0 || budget <= 4 {
		return nil, 4
	}
	used := 4
	for i := range entries {
		sz := queueTopKeyEntryMinWireSize + len(entries[i].KeySample)
		if used+sz > budget {
			return entries[:i], used
		}
		used += sz
	}
	return entries, used
}

func trimBucketRankingSliceToBudget(entries []stqueue.BucketRankingEntry, budget int) ([]stqueue.BucketRankingEntry, int) {
	if len(entries) == 0 || budget <= 4 {
		return nil, 4
	}
	used := 4
	for i := range entries {
		sz, err := bucketRankingEntryWireSize(&entries[i])
		if err != nil || used+sz > budget {
			return entries[:i], used
		}
		used += sz
	}
	return entries, used
}

func boundBucketInspection(ins *stqueue.BucketInspection, maxBytes int) {
	if ins == nil || maxBytes <= 0 {
		return
	}
	// WireError(2) + Found(1) + BucketRankingEntry + Priority(2) + Paused(1)
	fixed := 2 + 1 + queueBucketRankingMinWireSize - 4 + len(ins.BurndownSource) + 2 + 1
	budget := maxBytes - fixed
	if budget < 4 {
		ins.TopKeys = nil
		return
	}
	ins.TopKeys, _ = trimTopKeySliceToBudget(ins.TopKeys, budget)
}

func boundClientDeathSnapshot(snap *stqueue.ClientDeathSnapshot, maxBytes int) {
	if snap == nil || maxBytes <= 0 {
		return
	}
	// Reserve header (WireError(2) + 4 slice counts = 18 bytes).
	rem := maxBytes - 2
	if rem < 16 {
		snap.TopDeadClients = nil
		snap.TopProvisionalDeathClients = nil
		snap.TopZombieClients = nil
		snap.Clients = nil
		return
	}
	var used int
	snap.TopDeadClients, used = trimTopKeySliceToBudget(snap.TopDeadClients, max(rem/4, 4))
	rem -= used
	snap.TopProvisionalDeathClients, used = trimTopKeySliceToBudget(snap.TopProvisionalDeathClients, max(rem/3, 4))
	rem -= used
	snap.TopZombieClients, used = trimTopKeySliceToBudget(snap.TopZombieClients, max(rem/2, 4))
	rem -= used
	if rem <= 4 {
		snap.Clients = nil
		return
	}
	used = 4
	for i := range snap.Clients {
		sz := queueClientDeathEntryMinWireSize + len(snap.Clients[i].ClientID)
		if used+sz > rem {
			snap.Clients = snap.Clients[:i]
			return
		}
		used += sz
	}
}

func boundTelemetrySnapshot(s *stqueue.TopKSnapshot, maxBytes int, includeLatency bool) {
	if s == nil || maxBytes <= 0 {
		return
	}
	// Fixed header size of QueueTelemetrySnapshotResp (WireError(2) + fixed scalars + HLL + histograms + 10 slice counts).
	fixed := 2 + 8 + stqueue.HLLRegisters + 8*5 + 5*16*8 + 10*4
	if includeLatency {
		fixed += queueLatencyHeaderWireSize
	}
	if maxBytes <= fixed {
		s.TopAccounts = nil
		s.TopEnvs = nil
		s.TopFunctions = nil
		s.TopHotKeys = nil
		s.TopDeadClients = nil
		s.TopBucketsByDepth = nil
		s.TopBucketsByCardinality = nil
		s.TopBucketsByBurndown = nil
		s.EnvLittlesLaw = nil
		s.FunctionLittlesLaw = nil
		s.LatencyPartial = s.LatencyPartial || len(s.Latency) > 0
		s.Latency = nil
		return
	}
	rem := maxBytes - fixed

	trimFixed := func(n, elemSize int) int {
		if n <= 0 || elemSize <= 0 || rem <= 0 {
			return 0
		}
		maxN := rem / elemSize
		if n > maxN {
			n = maxN
		}
		rem -= n * elemSize
		return n
	}

	s.TopAccounts = s.TopAccounts[:trimFixed(len(s.TopAccounts), queueAccountTrafficWireSize)]
	s.TopEnvs = s.TopEnvs[:trimFixed(len(s.TopEnvs), queueEnvTrafficWireSize)]
	s.TopFunctions = s.TopFunctions[:trimFixed(len(s.TopFunctions), queueFunctionTrafficWireSize)]
	s.TopHotKeys = s.TopHotKeys[:trimFixed(len(s.TopHotKeys), queueHotKeyTrafficWireSize)]

	usedClients := 0
	for i := range s.TopDeadClients {
		sz := queueClientTrafficMinWireSize + len(s.TopDeadClients[i].ClientID)
		if usedClients+sz > rem {
			s.TopDeadClients = s.TopDeadClients[:i]
			break
		}
		usedClients += sz
	}
	rem -= usedClients

	var used int
	s.TopBucketsByDepth, used = trimBucketRankingSliceToBudget(s.TopBucketsByDepth, rem+4)
	rem -= max(used-4, 0)
	s.TopBucketsByCardinality, used = trimBucketRankingSliceToBudget(s.TopBucketsByCardinality, rem+4)
	rem -= max(used-4, 0)
	s.TopBucketsByBurndown, used = trimBucketRankingSliceToBudget(s.TopBucketsByBurndown, rem+4)
	rem -= max(used-4, 0)

	s.EnvLittlesLaw = s.EnvLittlesLaw[:trimFixed(len(s.EnvLittlesLaw), queueLittlesLawWireSize)]
	s.FunctionLittlesLaw = s.FunctionLittlesLaw[:trimFixed(len(s.FunctionLittlesLaw), queueLittlesLawWireSize)]
	if n := trimFixed(len(s.Latency), queueScopeLatencyWireSize); n < len(s.Latency) {
		s.LatencyPartial = true
		s.Latency = s.Latency[:n]
	}
}
