package queuev2

import (
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/desc"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	checkpointMagic   uint32 = 0x51563243 // "QV2C"
	checkpointVersion uint16 = 3
	maxPreallocCap           = 256
)

var crc32cTable = crc32.MakeTable(crc32.Castagnoli)

// Checkpoint flushes and syncs coldstore, prunes superseded single-item delete
// tombstones, persists StoreMeta (AppliedWALSeq, NextQueueID), encodes all hot
// descriptors, hot Arena payloads, active logical InProg leases, cancel
// tombstones, groupPtrs, and scope/pointer settings into a CRC32C-verified
// snapshot, and atomically writes it to cfg.FS when configured.
//
// When cfg.FS is nil, callers managing external persistence should call
// AckCheckpointPersisted(info.CheckpointSeq, info.CheckpointWALSeq) after
// durably storing info.Data so WALReclaimFloor can advance safely.
func (p *Partition) Checkpoint(ctx context.Context) (CheckpointInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return CheckpointInfo{}, err
	}

	p.coldGateMu.Lock()
	defer p.coldGateMu.Unlock()

	p.commitMu.Lock()
	if p.closed {
		p.commitMu.Unlock()
		return CheckpointInfo{}, queue.ErrClosed
	}

	appliedSeq := p.appliedSeq
	appliedWALSeq := p.lastAppliedWALSeq
	if appliedWALSeq == 0 {
		appliedWALSeq = uint64(appliedSeq)
	}
	nextQID := p.qidSeq.HighWater()
	epoch := p.ownershipEpoch

	// Step 1: Flush & sync coldstore segments and pending SSTs first so all
	// cold deletes up to appliedSeq are durable before pruning 0x7C|0x05 tombstones.
	if err := p.cold.FlushAndSync(ctx); err != nil {
		p.commitMu.Unlock()
		return CheckpointInfo{}, err
	}
	if _, err := p.cold.FlushPendingSST(ctx); err != nil {
		p.commitMu.Unlock()
		return CheckpointInfo{}, err
	}

	// Prune transient cold-ack replay tombstones already reflected in durable Pebble state.
	// Explicit CancelItem tombstones (0x7C|0x05) remain intact to fence post-cancel re-enqueues.
	prunedKeys := p.tracker.pruneColdAckTombstonesUpTo(uint64(appliedSeq))
	if p.index != nil && len(prunedKeys) > 0 {
		if err := p.cold.ApplyMetaBatch(ctx, appliedWALSeq, func(w coldstore.IndexWriter) error {
			var kBuf [itemDeleteKeyLen]byte
			for _, k := range prunedKeys {
				if err := w.Delete(encodeColdAckKey(&kBuf, k)); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			p.commitMu.Unlock()
			return CheckpointInfo{}, err
		}
	}

	if err := p.cold.SetStoreMeta(ctx, coldstore.StoreMeta{
		AppliedWALSeq: uint64(appliedSeq),
		NextQueueID:   nextQID,
	}); err != nil {
		p.commitMu.Unlock()
		return CheckpointInfo{}, err
	}
	if err := p.cold.FlushIndex(ctx); err != nil {
		p.commitMu.Unlock()
		return CheckpointInfo{}, err
	}

	// Step 2: Encode full hot descriptor, Arena payload, inProg, and tracker state.
	data, err := p.encodeCheckpointLocked(appliedSeq, appliedWALSeq, nextQID, epoch)
	if err != nil {
		p.commitMu.Unlock()
		return CheckpointInfo{}, err
	}

	// Step 3: Persist atomically to FS when configured. Only advance durable
	// checkpointSeq / clear minUncheckpointedWALSeq once durable on disk.
	if p.cfg.FS != nil {
		if err := writeCheckpointFileAtomic(p.cfg.FS, p.cfg.CheckpointPath, data); err != nil {
			p.commitMu.Unlock()
			return CheckpointInfo{}, err
		}
		if appliedSeq > p.checkpointSeq {
			p.checkpointSeq = appliedSeq
		}
		if appliedWALSeq > p.checkpointWALSeq {
			p.checkpointWALSeq = appliedWALSeq
		}
		p.minUncheckpointedWALSeq = 0
	}
	p.commitMu.Unlock()

	return CheckpointInfo{
		CheckpointSeq:    appliedSeq,
		CheckpointWALSeq: appliedWALSeq,
		NextQueueID:      nextQID,
		OwnershipEpoch:   epoch,
		Data:             data,
	}, nil
}

// AckCheckpointPersisted marks an externally persisted checkpoint (when cfg.FS
// is nil) as durable so CheckpointSeq and WALReclaimFloor can advance safely.
func (p *Partition) AckCheckpointPersisted(ckptSeq partition.PartitionSeq, ckptWALSeq uint64) {
	p.commitMu.Lock()
	defer p.commitMu.Unlock()
	if ckptSeq > p.checkpointSeq {
		p.checkpointSeq = ckptSeq
	}
	if ckptWALSeq > p.checkpointWALSeq {
		p.checkpointWALSeq = ckptWALSeq
	}
	if p.minUncheckpointedWALSeq != 0 && p.minUncheckpointedWALSeq <= ckptWALSeq {
		if p.lastAppliedWALSeq <= ckptWALSeq {
			p.minUncheckpointedWALSeq = 0
		} else {
			p.minUncheckpointedWALSeq = ckptWALSeq + 1
		}
	}
}

// RestoreFromCheckpoint verifies CRC32C and loads a serialized checkpoint into
// p, replacing all in-memory hot descriptors, Arena payloads, active leases,
// and tracker state so subsequent WAL replay resumes strictly from CheckpointSeq+1.
func (p *Partition) RestoreFromCheckpoint(ctx context.Context, data []byte) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(data) < 4+2+8+8+8+8+8+4 {
		return fmt.Errorf("%w: truncated checkpoint header", ErrCorruptCheckpoint)
	}
	bodyLen := len(data) - 4
	wantCRC := binary.BigEndian.Uint32(data[bodyLen:])
	gotCRC := crc32.Checksum(data[:bodyLen], crc32cTable)
	if gotCRC != wantCRC {
		return fmt.Errorf("%w: crc mismatch got=0x%x want=0x%x", ErrCorruptCheckpoint, gotCRC, wantCRC)
	}

	b := data[:bodyLen]
	pos := 0
	readU8 := func() (uint8, error) {
		if pos+1 > len(b) {
			return 0, fmt.Errorf("%w: short u8", ErrCorruptCheckpoint)
		}
		v := b[pos]
		pos++
		return v, nil
	}
	readU16 := func() (uint16, error) {
		if pos+2 > len(b) {
			return 0, fmt.Errorf("%w: short u16", ErrCorruptCheckpoint)
		}
		v := binary.BigEndian.Uint16(b[pos : pos+2])
		pos += 2
		return v, nil
	}
	readU32 := func() (uint32, error) {
		if pos+4 > len(b) {
			return 0, fmt.Errorf("%w: short u32", ErrCorruptCheckpoint)
		}
		v := binary.BigEndian.Uint32(b[pos : pos+4])
		pos += 4
		return v, nil
	}
	readU64 := func() (uint64, error) {
		if pos+8 > len(b) {
			return 0, fmt.Errorf("%w: short u64", ErrCorruptCheckpoint)
		}
		v := binary.BigEndian.Uint64(b[pos : pos+8])
		pos += 8
		return v, nil
	}
	readBytes := func() ([]byte, error) {
		n, err := readU32()
		if err != nil {
			return nil, err
		}
		if int64(n) > int64(len(b)-pos) {
			return nil, fmt.Errorf("%w: short bytes len=%d", ErrCorruptCheckpoint, n)
		}
		if n == 0 {
			return nil, nil
		}
		cp := make([]byte, n)
		copy(cp, b[pos:pos+int(n)])
		pos += int(n)
		return cp, nil
	}

	magic, err := readU32()
	if err != nil || magic != checkpointMagic {
		return fmt.Errorf("%w: bad magic", ErrCorruptCheckpoint)
	}
	ver, err := readU16()
	if err != nil || (ver != 2 && ver != checkpointVersion) {
		return fmt.Errorf("%w: unsupported version %d", ErrCorruptCheckpoint, ver)
	}
	partID, err := readU64()
	if err != nil {
		return err
	}
	if partition.PartitionID(partID) != p.partID {
		return partition.ErrWrongPartition
	}
	epochU, err := readU64()
	if err != nil {
		return err
	}
	ckptSeqU, err := readU64()
	if err != nil {
		return err
	}
	ckptWALSeqU, err := readU64()
	if err != nil {
		return err
	}
	nextQID, err := readU64()
	if err != nil {
		return err
	}

	type ckptHotItem struct {
		item desc.HotItem
		raw  []byte
	}
	type ckptDesc struct {
		ptr         queue.PointerKey
		qid         uint64
		flags       uint16
		coldCount   uint32
		coldMinAtMS int64
		coldHeadSeq uint64
		parked      bool
		parkWakeAt  int64
		hotItems    []ckptHotItem
	}

	descCount, err := readU32()
	if err != nil {
		return err
	}
	descs := make([]ckptDesc, 0, min(int(descCount), maxPreallocCap))
	for i := uint32(0); i < descCount; i++ {
		if pos+queue.PointerKeyWireLen > len(b) {
			return fmt.Errorf("%w: short pointer", ErrCorruptCheckpoint)
		}
		ptr := queue.DecodePointerKey(b[pos : pos+queue.PointerKeyWireLen])
		pos += queue.PointerKeyWireLen
		qid, err := readU64()
		if err != nil {
			return err
		}
		flags, err := readU16()
		if err != nil {
			return err
		}
		coldCnt, err := readU32()
		if err != nil {
			return err
		}
		coldMinU, err := readU64()
		if err != nil {
			return err
		}
		coldHeadSeq, err := readU64()
		if err != nil {
			return err
		}
		parkedB, err := readU8()
		if err != nil {
			return err
		}
		parkWakeU, err := readU64()
		if err != nil {
			return err
		}
		hotCnt, err := readU32()
		if err != nil {
			return err
		}
		hotItems := make([]ckptHotItem, 0, min(int(hotCnt), maxPreallocCap))
		for j := uint32(0); j < hotCnt; j++ {
			atU, err := readU64()
			if err != nil {
				return err
			}
			enqSeq, err := readU64()
			if err != nil {
				return err
			}
			mutSeq, err := readU64()
			if err != nil {
				return err
			}
			if pos+32 > len(b) {
				return fmt.Errorf("%w: short hot item keys", ErrCorruptCheckpoint)
			}
			var ik queue.ItemKey
			var gid [16]byte
			copy(ik[:], b[pos:pos+16])
			pos += 16
			copy(gid[:], b[pos:pos+16])
			pos += 16
			fl, err := readU8()
			if err != nil {
				return err
			}
			att, err := readU8()
			if err != nil {
				return err
			}
			scav, err := readU8()
			if err != nil {
				return err
			}
			pexp, err := readU8()
			if err != nil {
				return err
			}
			raw, err := readBytes()
			if err != nil {
				return err
			}
			hotItems = append(hotItems, ckptHotItem{
				item: desc.HotItem{
					AtMS:                int64(atU),
					EnqueueSeq:          enqSeq,
					LastMutSeq:          mutSeq,
					ItemKey:             ik,
					GroupID:             gid,
					Flags:               fl,
					Attempt:             att,
					ScavengeCount:       scav,
					ProvisionalExpiries: pexp,
				},
				raw: raw,
			})
		}
		descs = append(descs, ckptDesc{
			ptr:         ptr,
			qid:         qid,
			flags:       flags,
			coldCount:   coldCnt,
			coldMinAtMS: int64(coldMinU),
			coldHeadSeq: coldHeadSeq,
			parked:      parkedB != 0,
			parkWakeAt:  int64(parkWakeU),
			hotItems:    hotItems,
		})
	}

	type ckptInProg struct {
		entry InProgEntry
		raw   []byte
	}
	ipCount, err := readU32()
	if err != nil {
		return err
	}
	inProgs := make([]ckptInProg, 0, min(int(ipCount), maxPreallocCap))
	for i := uint32(0); i < ipCount; i++ {
		qid, err := readU64()
		if err != nil {
			return err
		}
		if pos+queue.PointerKeyWireLen+32 > len(b) {
			return fmt.Errorf("%w: short inprog", ErrCorruptCheckpoint)
		}
		ptr := queue.DecodePointerKey(b[pos : pos+queue.PointerKeyWireLen])
		pos += queue.PointerKeyWireLen
		var ik queue.ItemKey
		var gid [16]byte
		copy(ik[:], b[pos:pos+16])
		pos += 16
		copy(gid[:], b[pos:pos+16])
		pos += 16
		enqSeq, err := readU64()
		if err != nil {
			return err
		}
		mutSeq, err := readU64()
		if err != nil {
			return err
		}
		atU, err := readU64()
		if err != nil {
			return err
		}
		flags, err := readU16()
		if err != nil {
			return err
		}
		att, err := readU32()
		if err != nil {
			return err
		}
		scav, err := readU32()
		if err != nil {
			return err
		}
		pexp, err := readU32()
		if err != nil {
			return err
		}
		encLen, err := readU32()
		if err != nil {
			return err
		}
		if pos+queue.LogicalLeaseTokenWireSize > len(b) {
			return fmt.Errorf("%w: short inprog token", ErrCorruptCheckpoint)
		}
		tok, err := queue.DecodeLogicalLeaseToken(b[pos : pos+queue.LogicalLeaseTokenWireSize])
		if err != nil {
			return fmt.Errorf("%w: %w", ErrCorruptCheckpoint, err)
		}
		pos += queue.LogicalLeaseTokenWireSize
		var provTok uint64
		if ver >= 3 {
			provTok, err = readU64()
			if err != nil {
				return err
			}
		}
		claimedU, err := readU64()
		if err != nil {
			return err
		}
		expU, err := readU64()
		if err != nil {
			return err
		}
		cidBytes, err := readBytes()
		if err != nil {
			return err
		}
		isColdB, err := readU8()
		if err != nil {
			return err
		}
		if ver >= 3 && isColdB&^0x03 != 0 {
			return fmt.Errorf("%w: unknown inprog flags 0x%x", ErrCorruptCheckpoint, isColdB)
		}
		raw, err := readBytes()
		if err != nil {
			return err
		}
		inProgs = append(inProgs, ckptInProg{
			entry: InProgEntry{
				QueueID:             qid,
				Pointer:             ptr,
				ItemKey:             ik,
				EnqueueSeq:          enqSeq,
				LastMutSeq:          mutSeq,
				GroupID:             gid,
				AtMS:                int64(atU),
				Flags:               flags,
				Attempt:             att,
				ScavengeCount:       scav,
				ProvisionalExpiries: pexp,
				EncodedLen:          encLen,
				Token:               tok,
				ProvToken:           provTok,
				ClaimedAtMS:         int64(claimedU),
				LeaseExpiresAtMS:    int64(expU),
				ClientID:            string(cidBytes),
				IsCold:              isColdB&0x01 != 0,
				BodyDirty:           ver >= 3 && isColdB&0x02 != 0,
			},
			raw: raw,
		})
	}

	itemCancelCnt, err := readU32()
	if err != nil {
		return err
	}
	itemCancels := make(map[queue.ItemKey]uint64, min(int(itemCancelCnt), maxPreallocCap))
	for i := uint32(0); i < itemCancelCnt; i++ {
		if pos+16 > len(b) {
			return fmt.Errorf("%w: short item cancel", ErrCorruptCheckpoint)
		}
		var ik queue.ItemKey
		copy(ik[:], b[pos:pos+16])
		pos += 16
		seq, err := readU64()
		if err != nil {
			return err
		}
		itemCancels[ik] = seq
	}

	groupCancelCnt, err := readU32()
	if err != nil {
		return err
	}
	groupCancels := make(map[[16]byte]uint64, min(int(groupCancelCnt), maxPreallocCap))
	for i := uint32(0); i < groupCancelCnt; i++ {
		if pos+16 > len(b) {
			return fmt.Errorf("%w: short group cancel", ErrCorruptCheckpoint)
		}
		var gid [16]byte
		copy(gid[:], b[pos:pos+16])
		pos += 16
		seq, err := readU64()
		if err != nil {
			return err
		}
		groupCancels[gid] = seq
	}

	bulkCancelCnt, err := readU32()
	if err != nil {
		return err
	}
	bulkCancels := make([]bulkCancelRule, 0, min(int(bulkCancelCnt), maxPreallocCap))
	for i := uint32(0); i < bulkCancelCnt; i++ {
		if pos+16 > len(b) {
			return fmt.Errorf("%w: short bulk cancel", ErrCorruptCheckpoint)
		}
		var sid [16]byte
		copy(sid[:], b[pos:pos+16])
		pos += 16
		stU, err := readU64()
		if err != nil {
			return err
		}
		enU, err := readU64()
		if err != nil {
			return err
		}
		mseq, err := readU64()
		if err != nil {
			return err
		}
		bulkCancels = append(bulkCancels, bulkCancelRule{
			ScopeL4: sid,
			StartMS: int64(stU),
			EndMS:   int64(enU),
			MaxSeq:  mseq,
		})
	}

	prioCnt, err := readU32()
	if err != nil {
		return err
	}
	type ckptScopePrio struct {
		k scopeKey
		v scopePriorityEntry
	}
	scopePrios := make([]ckptScopePrio, 0, min(int(prioCnt), maxPreallocCap))
	for i := uint32(0); i < prioCnt; i++ {
		lvl, err := readU8()
		if err != nil {
			return err
		}
		if pos+16 > len(b) {
			return fmt.Errorf("%w: short scope prio", ErrCorruptCheckpoint)
		}
		var sid [16]byte
		copy(sid[:], b[pos:pos+16])
		pos += 16
		pr, err := readU16()
		if err != nil {
			return err
		}
		vr, err := readU64()
		if err != nil {
			return err
		}
		ex, err := readU8()
		if err != nil {
			return err
		}
		scopePrios = append(scopePrios, ckptScopePrio{
			k: scopeKey{level: lvl, scopeID: sid},
			v: scopePriorityEntry{priority: pr, version: vr, explicit: ex != 0},
		})
	}

	ptrPrioCnt, err := readU32()
	if err != nil {
		return err
	}
	type ckptPtrPrio struct {
		ptr queue.PointerKey
		v   scopePriorityEntry
	}
	ptrPrios := make([]ckptPtrPrio, 0, min(int(ptrPrioCnt), maxPreallocCap))
	for i := uint32(0); i < ptrPrioCnt; i++ {
		if pos+queue.PointerKeyWireLen > len(b) {
			return fmt.Errorf("%w: short ptr prio", ErrCorruptCheckpoint)
		}
		ptr := queue.DecodePointerKey(b[pos : pos+queue.PointerKeyWireLen])
		pos += queue.PointerKeyWireLen
		pr, err := readU16()
		if err != nil {
			return err
		}
		vr, err := readU64()
		if err != nil {
			return err
		}
		ex, err := readU8()
		if err != nil {
			return err
		}
		ptrPrios = append(ptrPrios, ckptPtrPrio{
			ptr: ptr,
			v:   scopePriorityEntry{priority: pr, version: vr, explicit: ex != 0},
		})
	}

	pauseCnt, err := readU32()
	if err != nil {
		return err
	}
	type ckptScopePause struct {
		k scopeKey
		v scopePauseEntry
	}
	scopePauses := make([]ckptScopePause, 0, min(int(pauseCnt), maxPreallocCap))
	for i := uint32(0); i < pauseCnt; i++ {
		lvl, err := readU8()
		if err != nil {
			return err
		}
		if pos+16 > len(b) {
			return fmt.Errorf("%w: short scope pause", ErrCorruptCheckpoint)
		}
		var sid [16]byte
		copy(sid[:], b[pos:pos+16])
		pos += 16
		pb, err := readU8()
		if err != nil {
			return err
		}
		vr, err := readU64()
		if err != nil {
			return err
		}
		scopePauses = append(scopePauses, ckptScopePause{
			k: scopeKey{level: lvl, scopeID: sid},
			v: scopePauseEntry{paused: pb != 0, version: vr},
		})
	}

	groupPtrsCnt, err := readU32()
	if err != nil {
		return err
	}
	groupPtrs := make(map[[16]byte]map[queue.PointerKey]struct{}, min(int(groupPtrsCnt), maxPreallocCap))
	for i := uint32(0); i < groupPtrsCnt; i++ {
		if pos+16 > len(b) {
			return fmt.Errorf("%w: short groupPtrs key", ErrCorruptCheckpoint)
		}
		var gid [16]byte
		copy(gid[:], b[pos:pos+16])
		pos += 16
		pCnt, err := readU32()
		if err != nil {
			return err
		}
		pm := make(map[queue.PointerKey]struct{}, min(int(pCnt), maxPreallocCap))
		for j := uint32(0); j < pCnt; j++ {
			if pos+queue.PointerKeyWireLen > len(b) {
				return fmt.Errorf("%w: short groupPtrs ptr", ErrCorruptCheckpoint)
			}
			ptr := queue.DecodePointerKey(b[pos : pos+queue.PointerKeyWireLen])
			pos += queue.PointerKeyWireLen
			pm[ptr] = struct{}{}
		}
		groupPtrs[gid] = pm
	}

	pointerCancels := make(map[queue.PointerKey]uint64)
	var seenEntries []seenRingEntry
	var seenMaxSec uint32
	var runSnaps []trackedRunSnapshot
	var lastAppliedNowMS int64

	if ver >= 3 {
		ptrCancelCnt, err := readU32()
		if err != nil {
			return err
		}
		pointerCancels = make(map[queue.PointerKey]uint64, min(int(ptrCancelCnt), maxPreallocCap))
		for i := uint32(0); i < ptrCancelCnt; i++ {
			if pos+queue.PointerKeyWireLen > len(b) {
				return fmt.Errorf("%w: short pointer cancel", ErrCorruptCheckpoint)
			}
			ptr := queue.DecodePointerKey(b[pos : pos+queue.PointerKeyWireLen])
			pos += queue.PointerKeyWireLen
			seq, err := readU64()
			if err != nil {
				return err
			}
			pointerCancels[ptr] = seq
		}

		seenMaxSec, err = readU32()
		if err != nil {
			return err
		}
		seenCnt, err := readU32()
		if err != nil {
			return err
		}
		seenEntries = make([]seenRingEntry, 0, min(int(seenCnt), maxPreallocCap))
		for i := uint32(0); i < seenCnt; i++ {
			if pos+16 > len(b) {
				return fmt.Errorf("%w: short seen ring entry", ErrCorruptCheckpoint)
			}
			var ik queue.ItemKey
			copy(ik[:], b[pos:pos+16])
			pos += 16
			expSec, err := readU32()
			if err != nil {
				return err
			}
			seenEntries = append(seenEntries, seenRingEntry{ItemKey: ik, ExpSec: expSec})
		}

		runCnt, err := readU32()
		if err != nil {
			return err
		}
		runSnaps = make([]trackedRunSnapshot, 0, min(int(runCnt), maxPreallocCap))
		for i := uint32(0); i < runCnt; i++ {
			if pos+16+64 > len(b) {
				return fmt.Errorf("%w: short tracked run header", ErrCorruptCheckpoint)
			}
			var rs trackedRunSnapshot
			copy(rs.GroupID[:], b[pos:pos+16])
			pos += 16
			copy(rs.Scope.L1[:], b[pos:pos+16])
			pos += 16
			copy(rs.Scope.L2[:], b[pos:pos+16])
			pos += 16
			copy(rs.Scope.L3[:], b[pos:pos+16])
			pos += 16
			copy(rs.Scope.L4[:], b[pos:pos+16])
			pos += 16
			rFlags, err := readU8()
			if err != nil {
				return err
			}
			if rFlags&^0x0F != 0 {
				return fmt.Errorf("%w: unknown run flags 0x%x", ErrCorruptCheckpoint, rFlags)
			}
			rs.FinalizeOnEmpty = rFlags&1 != 0
			rs.Finalizing = rFlags&2 != 0
			rs.SawEnqueueWhileFinalizing = rFlags&4 != 0
			rs.HasSingleton = rFlags&8 != 0
			if rs.HasSingleton {
				if pos+16 > len(b) {
					return fmt.Errorf("%w: short tracked run singleton key", ErrCorruptCheckpoint)
				}
				copy(rs.SingletonKey[:], b[pos:pos+16])
				pos += 16
			}
			itemCnt, err := readU32()
			if err != nil {
				return err
			}
			rs.Items = make([]trackedRunSnapshotItem, 0, min(int(itemCnt), maxPreallocCap))
			for j := uint32(0); j < itemCnt; j++ {
				if pos+32 > len(b) {
					return fmt.Errorf("%w: short tracked run item", ErrCorruptCheckpoint)
				}
				var it trackedRunSnapshotItem
				copy(it.ItemKey[:], b[pos:pos+16])
				pos += 16
				copy(it.PointerHash[:], b[pos:pos+16])
				pos += 16
				rs.Items = append(rs.Items, it)
			}
			runSnaps = append(runSnaps, rs)
		}

		lastNowU, err := readU64()
		if err != nil {
			return err
		}
		lastAppliedNowMS = int64(lastNowU)
	}

	if pos != len(b) {
		return fmt.Errorf("%w: trailing %d bytes in checkpoint", ErrCorruptCheckpoint, len(b)-pos)
	}

	// Apply decoded state under coldGateMu -> commitMu.
	p.coldGateMu.Lock()
	defer p.coldGateMu.Unlock()
	p.commitMu.Lock()
	defer p.commitMu.Unlock()

	// Abort any stale deferred-apply queue entries cleanly.
	for _, q := range p.pendingQueue {
		if !q.aborted {
			q.aborted = true
			q.err = queue.ErrFenced
			q.closeDoneLocked()
		}
	}
	p.pendingQueue = nil

	p.clearAllProvisionalsLocked()
	for _, oldIP := range p.inProg.Clear() {
		if oldIP.HotHandle != 0 {
			p.arena.Free(oldIP.HotHandle)
		}
	}
	for i := range p.stripes {
		st := &p.stripes[i]
		st.mu.Lock()
		for qid := range st.liveQIDs {
			if h, _, ok := st.store.LookupByID(qid); ok {
				_ = st.store.ForEachHot(h, func(it desc.HotItem) bool {
					if it.PayloadRef != 0 {
						p.arena.Free(ArenaHandle(it.PayloadRef))
					}
					return true
				})
			}
		}
		st.store = desc.NewStore()
		st.liveQIDs = make(map[uint64]struct{})
		st.mu.Unlock()
	}

	// Track newly allocated handles so any fatal error frees them without leaks
	// or double-frees on subsequent Close().
	var allocHandles []ArenaHandle
	restoreOK := false
	defer func() {
		if !restoreOK {
			p.inProg.Clear()
			for i := range p.stripes {
				st := &p.stripes[i]
				st.mu.Lock()
				st.store = desc.NewStore()
				st.liveQIDs = make(map[uint64]struct{})
				st.mu.Unlock()
			}
			for _, h := range allocHandles {
				p.arena.Free(h)
			}
		}
	}()

	p.tracker.mu.Lock()
	p.tracker.itemCancels = itemCancels
	p.tracker.groupCancels = groupCancels
	p.tracker.bulkCancels = bulkCancels
	p.tracker.pointerCancels = pointerCancels
	p.tracker.groupPtrs = groupPtrs
	clear(p.tracker.scopePtrs)
	clear(p.tracker.scopePriorities)
	clear(p.tracker.pointerPriorities)
	clear(p.tracker.scopePauses)
	for _, sp := range scopePrios {
		p.tracker.scopePriorities[sp.k] = sp.v
	}
	for _, pp := range ptrPrios {
		p.tracker.pointerPriorities[pp.ptr] = pp.v
	}
	for _, sp := range scopePauses {
		p.tracker.scopePauses[sp.k] = sp.v
	}
	p.tracker.mu.Unlock()

	for _, cd := range descs {
		st := &p.stripes[cd.ptr.StripeIndex()]
		st.mu.Lock()
		h, d, err := st.store.Create(cd.ptr, cd.qid)
		if err != nil {
			st.mu.Unlock()
			return err
		}
		st.liveQIDs[cd.qid] = struct{}{}
		if cd.flags != 0 {
			_ = st.store.SetFlag(h, cd.flags)
		}
		if cd.parked {
			_ = st.store.SetFlag(h, desc.FlagParked)
			_ = st.store.SetParkSide(h, desc.ParkSide{WakeAtMS: cd.parkWakeAt})
		}
		if cd.coldCount > 0 {
			_ = st.store.SetColdState(h, cd.coldCount, cd.coldMinAtMS, cd.coldHeadSeq)
		}

		type spillOnRestore struct {
			item desc.HotItem
			raw  []byte
		}
		var spilled []spillOnRestore

		for _, hi := range cd.hotItems {
			ah, aerr := p.arena.Alloc(cd.ptr.Scope.L1, hi.raw)
			if aerr != nil {
				// If Arena cap shrank across restart, spill item cleanly to cold.
				spilled = append(spilled, spillOnRestore{item: hi.item, raw: hi.raw})
				continue
			}
			allocHandles = append(allocHandles, ah)
			item := hi.item
			item.PayloadRef = uint64(ah)
			if perr := st.store.PushHot(h, item); perr != nil {
				st.mu.Unlock()
				return perr
			}
			p.tracker.notePointer(cd.ptr, item.GroupID)
		}
		st.store.TouchLRU(h)
		st.mu.Unlock()

		for _, sp := range spilled {
			body, derr := decodeItemBody(sp.raw)
			if derr != nil {
				return derr
			}
			if _, serr := p.cold.PutDirectCold(ctx, coldstore.SpillEntry{
				QueueID:     cd.qid,
				AtMS:        sp.item.AtMS,
				ItemKey:     sp.item.ItemKey,
				EnqueueSeq:  sp.item.EnqueueSeq,
				WALSeq:      ckptWALSeqU,
				Attempt:     uint16(min(body.Attempt, math.MaxUint16)),
				Flags:       body.Flags,
				EncodedLen:  uint32(len(sp.raw)),
				GroupIDHash: groupIDHash64(body.GroupID),
				Payload:     sp.raw,
			}); serr != nil {
				return serr
			}
			st.mu.Lock()
			if h2, d2, ok := st.store.LookupByID(cd.qid); ok {
				coldCnt := d2.ColdCount() + 1
				coldMin, coldHeadSeq, hasCold := st.store.ColdMeta(h2)
				if !hasCold || sp.item.AtMS < coldMin {
					coldMin = sp.item.AtMS
					coldHeadSeq = sp.item.EnqueueSeq
				}
				_ = st.store.SetColdState(h2, coldCnt, coldMin, coldHeadSeq)
			}
			st.mu.Unlock()
			p.tracker.notePointer(cd.ptr, sp.item.GroupID)
		}
		_ = d
		p.tracker.notePointer(cd.ptr, [16]byte{})
	}

	for _, ip := range inProgs {
		e := ip.entry
		if !e.IsCold && len(ip.raw) > 0 {
			ah, aerr := p.arena.Alloc(e.Pointer.Scope.L1, ip.raw)
			if aerr != nil {
				// Spill hot leased item to coldstore if Arena cap shrank across restart.
				body, derr := decodeItemBody(ip.raw)
				if derr != nil {
					return derr
				}
				if _, serr := p.cold.PutDirectCold(ctx, coldstore.SpillEntry{
					QueueID:     e.QueueID,
					AtMS:        e.AtMS,
					ItemKey:     e.ItemKey,
					EnqueueSeq:  e.EnqueueSeq,
					WALSeq:      ckptWALSeqU,
					Attempt:     uint16(min(body.Attempt, math.MaxUint16)),
					Flags:       body.Flags,
					EncodedLen:  uint32(len(ip.raw)),
					GroupIDHash: groupIDHash64(body.GroupID),
					Payload:     ip.raw,
				}); serr != nil {
					return serr
				}
				e.IsCold = true
				e.HotHandle = 0
			} else {
				allocHandles = append(allocHandles, ah)
				e.HotHandle = ah
			}
		}
		p.inProg.Put(e)
		p.tracker.notePointer(e.Pointer, e.GroupID)

		st := &p.stripes[e.Pointer.StripeIndex()]
		st.mu.Lock()
		if h, _, ok := st.store.LookupByPointer(e.Pointer); ok {
			_, _ = st.store.AddInProg(h, 1)
		}
		st.mu.Unlock()
	}

	p.seen.Restore(seenEntries, seenMaxSec)
	p.runs.Restore(runSnaps)
	p.lastAppliedNowMS = lastAppliedNowMS

	if partition.OwnershipEpoch(epochU) > p.ownershipEpoch {
		p.ownershipEpoch = partition.OwnershipEpoch(epochU)
		p.epochAtomic.Store(epochU)
	}
	ckptSeq := partition.PartitionSeq(ckptSeqU)
	p.checkpointSeq = ckptSeq
	p.checkpointWALSeq = ckptWALSeqU
	p.lastAppliedWALSeq = ckptWALSeqU
	p.appliedSeq = ckptSeq
	p.committedSeq = ckptSeq
	p.stagedSeq = ckptSeq
	p.seq.Reset(ckptSeq)
	p.qidSeq.Restore(nextQID)
	p.minUncheckpointedWALSeq = 0
	restoreOK = true
	return nil
}

func (p *Partition) encodeCheckpointLocked(
	appliedSeq partition.PartitionSeq,
	appliedWALSeq uint64,
	nextQID uint64,
	epoch partition.OwnershipEpoch,
) ([]byte, error) {
	var out []byte
	out = binary.BigEndian.AppendUint32(out, checkpointMagic)
	out = binary.BigEndian.AppendUint16(out, checkpointVersion)
	out = binary.BigEndian.AppendUint64(out, uint64(p.partID))
	out = binary.BigEndian.AppendUint64(out, uint64(epoch))
	out = binary.BigEndian.AppendUint64(out, uint64(appliedSeq))
	out = binary.BigEndian.AppendUint64(out, appliedWALSeq)
	out = binary.BigEndian.AppendUint64(out, nextQID)

	type descSnap struct {
		ptr         queue.PointerKey
		qid         uint64
		flags       uint16
		coldCount   uint32
		coldMinAtMS int64
		coldHeadSeq uint64
		parked      bool
		parkWakeAt  int64
		hotItems    []struct {
			item desc.HotItem
			raw  []byte
		}
	}
	var descs []descSnap
	for i := range p.stripes {
		st := &p.stripes[i]
		st.mu.Lock()
		for qid := range st.liveQIDs {
			h, d, ok := st.store.LookupByID(qid)
			if !ok {
				continue
			}
			ptr, ok := st.store.PointerKeyFor(d)
			if !ok {
				continue
			}
			coldMin, coldHeadSeq, hasCold := st.store.ColdMeta(h)
			if !hasCold {
				coldMin = desc.EmptyWatermarkMS
			}
			parked := d.HasFlag(desc.FlagParked)
			var wakeAt int64
			if parked {
				if ps, has := st.store.GetParkSide(h); has {
					wakeAt = ps.WakeAtMS
				}
			}
			ds := descSnap{
				ptr:         ptr,
				qid:         qid,
				flags:       d.Flags(),
				coldCount:   d.ColdCount(),
				coldMinAtMS: coldMin,
				coldHeadSeq: coldHeadSeq,
				parked:      parked,
				parkWakeAt:  wakeAt,
			}
			_ = st.store.ForEachHot(h, func(it desc.HotItem) bool {
				raw, ok := p.arena.BytesCopy(ArenaHandle(it.PayloadRef))
				if ok {
					ds.hotItems = append(ds.hotItems, struct {
						item desc.HotItem
						raw  []byte
					}{item: it, raw: raw})
				}
				return true
			})
			descs = append(descs, ds)
		}
		st.mu.Unlock()
	}

	out = binary.BigEndian.AppendUint32(out, uint32(len(descs)))
	var ptrBuf [queue.PointerKeyWireLen]byte
	for _, ds := range descs {
		ds.ptr.EncodeCanonical(&ptrBuf)
		out = append(out, ptrBuf[:]...)
		out = binary.BigEndian.AppendUint64(out, ds.qid)
		out = binary.BigEndian.AppendUint16(out, ds.flags)
		out = binary.BigEndian.AppendUint32(out, ds.coldCount)
		out = binary.BigEndian.AppendUint64(out, uint64(ds.coldMinAtMS))
		out = binary.BigEndian.AppendUint64(out, ds.coldHeadSeq)
		if ds.parked {
			out = append(out, 1)
		} else {
			out = append(out, 0)
		}
		out = binary.BigEndian.AppendUint64(out, uint64(ds.parkWakeAt))
		out = binary.BigEndian.AppendUint32(out, uint32(len(ds.hotItems)))
		for _, hi := range ds.hotItems {
			out = binary.BigEndian.AppendUint64(out, uint64(hi.item.AtMS))
			out = binary.BigEndian.AppendUint64(out, hi.item.EnqueueSeq)
			out = binary.BigEndian.AppendUint64(out, hi.item.LastMutSeq)
			out = append(out, hi.item.ItemKey[:]...)
			out = append(out, hi.item.GroupID[:]...)
			out = append(out, hi.item.Flags, hi.item.Attempt, hi.item.ScavengeCount, hi.item.ProvisionalExpiries)
			out = appendBytes32(out, hi.raw)
		}
	}

	ips := p.inProg.SnapshotAll()
	out = binary.BigEndian.AppendUint32(out, uint32(len(ips)))
	for _, e := range ips {
		out = binary.BigEndian.AppendUint64(out, e.QueueID)
		e.Pointer.EncodeCanonical(&ptrBuf)
		out = append(out, ptrBuf[:]...)
		out = append(out, e.ItemKey[:]...)
		out = append(out, e.GroupID[:]...)
		out = binary.BigEndian.AppendUint64(out, e.EnqueueSeq)
		out = binary.BigEndian.AppendUint64(out, e.LastMutSeq)
		out = binary.BigEndian.AppendUint64(out, uint64(e.AtMS))
		out = binary.BigEndian.AppendUint16(out, e.Flags)
		out = binary.BigEndian.AppendUint32(out, e.Attempt)
		out = binary.BigEndian.AppendUint32(out, e.ScavengeCount)
		out = binary.BigEndian.AppendUint32(out, e.ProvisionalExpiries)
		out = binary.BigEndian.AppendUint32(out, e.EncodedLen)
		var err error
		out, err = queue.AppendLogicalLeaseToken(out, e.Token)
		if err != nil {
			return nil, err
		}
		out = binary.BigEndian.AppendUint64(out, e.ProvToken)
		out = binary.BigEndian.AppendUint64(out, uint64(e.ClaimedAtMS))
		out = binary.BigEndian.AppendUint64(out, uint64(e.LeaseExpiresAtMS))
		out = appendBytes32(out, []byte(e.ClientID))
		var ipFlags uint8
		if e.IsCold {
			ipFlags |= 0x01
		}
		if e.BodyDirty {
			ipFlags |= 0x02
		}
		out = append(out, ipFlags)
		if e.IsCold {
			out = appendBytes32(out, nil)
		} else {
			raw, _ := p.arena.BytesCopy(e.HotHandle)
			out = appendBytes32(out, raw)
		}
	}

	p.tracker.mu.Lock()
	out = binary.BigEndian.AppendUint32(out, uint32(len(p.tracker.itemCancels)))
	for k, seq := range p.tracker.itemCancels {
		out = append(out, k[:]...)
		out = binary.BigEndian.AppendUint64(out, seq)
	}
	out = binary.BigEndian.AppendUint32(out, uint32(len(p.tracker.groupCancels)))
	for gid, seq := range p.tracker.groupCancels {
		out = append(out, gid[:]...)
		out = binary.BigEndian.AppendUint64(out, seq)
	}
	out = binary.BigEndian.AppendUint32(out, uint32(len(p.tracker.bulkCancels)))
	for _, r := range p.tracker.bulkCancels {
		out = append(out, r.ScopeL4[:]...)
		out = binary.BigEndian.AppendUint64(out, uint64(r.StartMS))
		out = binary.BigEndian.AppendUint64(out, uint64(r.EndMS))
		out = binary.BigEndian.AppendUint64(out, r.MaxSeq)
	}
	out = binary.BigEndian.AppendUint32(out, uint32(len(p.tracker.scopePriorities)))
	for k, v := range p.tracker.scopePriorities {
		out = append(out, k.level)
		out = append(out, k.scopeID[:]...)
		out = binary.BigEndian.AppendUint16(out, v.priority)
		out = binary.BigEndian.AppendUint64(out, v.version)
		if v.explicit {
			out = append(out, 1)
		} else {
			out = append(out, 0)
		}
	}
	out = binary.BigEndian.AppendUint32(out, uint32(len(p.tracker.pointerPriorities)))
	for ptr, v := range p.tracker.pointerPriorities {
		ptr.EncodeCanonical(&ptrBuf)
		out = append(out, ptrBuf[:]...)
		out = binary.BigEndian.AppendUint16(out, v.priority)
		out = binary.BigEndian.AppendUint64(out, v.version)
		if v.explicit {
			out = append(out, 1)
		} else {
			out = append(out, 0)
		}
	}
	out = binary.BigEndian.AppendUint32(out, uint32(len(p.tracker.scopePauses)))
	for k, v := range p.tracker.scopePauses {
		out = append(out, k.level)
		out = append(out, k.scopeID[:]...)
		if v.paused {
			out = append(out, 1)
		} else {
			out = append(out, 0)
		}
		out = binary.BigEndian.AppendUint64(out, v.version)
	}
	out = binary.BigEndian.AppendUint32(out, uint32(len(p.tracker.groupPtrs)))
	for gid, pm := range p.tracker.groupPtrs {
		out = append(out, gid[:]...)
		out = binary.BigEndian.AppendUint32(out, uint32(len(pm)))
		for ptr := range pm {
			ptr.EncodeCanonical(&ptrBuf)
			out = append(out, ptrBuf[:]...)
		}
	}
	out = binary.BigEndian.AppendUint32(out, uint32(len(p.tracker.pointerCancels)))
	for ptr, seq := range p.tracker.pointerCancels {
		ptr.EncodeCanonical(&ptrBuf)
		out = append(out, ptrBuf[:]...)
		out = binary.BigEndian.AppendUint64(out, seq)
	}
	p.tracker.mu.Unlock()

	seenEntries, seenMaxSec := p.seen.Snapshot()
	out = binary.BigEndian.AppendUint32(out, seenMaxSec)
	out = binary.BigEndian.AppendUint32(out, uint32(len(seenEntries)))
	for _, ent := range seenEntries {
		out = append(out, ent.ItemKey[:]...)
		out = binary.BigEndian.AppendUint32(out, ent.ExpSec)
	}

	runSnaps := p.runs.Snapshot()
	out = binary.BigEndian.AppendUint32(out, uint32(len(runSnaps)))
	for _, rs := range runSnaps {
		out = append(out, rs.GroupID[:]...)
		out = append(out, rs.Scope.L1[:]...)
		out = append(out, rs.Scope.L2[:]...)
		out = append(out, rs.Scope.L3[:]...)
		out = append(out, rs.Scope.L4[:]...)
		var rFlags uint8
		if rs.FinalizeOnEmpty {
			rFlags |= 1
		}
		if rs.Finalizing {
			rFlags |= 2
		}
		if rs.SawEnqueueWhileFinalizing {
			rFlags |= 4
		}
		if rs.HasSingleton {
			rFlags |= 8
		}
		out = append(out, rFlags)
		if rs.HasSingleton {
			out = append(out, rs.SingletonKey[:]...)
		}
		out = binary.BigEndian.AppendUint32(out, uint32(len(rs.Items)))
		for _, it := range rs.Items {
			out = append(out, it.ItemKey[:]...)
			out = append(out, it.PointerHash[:]...)
		}
	}
	out = binary.BigEndian.AppendUint64(out, uint64(p.lastAppliedNowMS))

	crc := crc32.Checksum(out, crc32cTable)
	out = binary.BigEndian.AppendUint32(out, crc)
	return out, nil
}

// reconcileColdCounts refreshes ColdCount and ColdMinAtMS on restored pointers
// from durable coldstore eligibility records (paginated with no hard limit),
// zeroes stale ColdCount on pointers absent from coldstore, deduplicates any
// hot+cold overlap left by a crash during arena spill, and advances p.seq's
// floor past maxColdEnqueueSeq so PartitionSeq never rewinds across restart.
func (p *Partition) reconcileColdCounts(ctx context.Context) error {
	p.coldGateMu.Lock()
	defer p.coldGateMu.Unlock()
	p.commitMu.Lock()
	defer p.commitMu.Unlock()

	type agg struct {
		count   uint32
		minAtMS int64
		headSeq uint64
	}
	byQID := make(map[uint64]agg)
	var maxColdSeq uint64

	const pageSize = 4096
	var afterAtMS int64
	var afterQID uint64
	hasCursor := false
	for {
		eligs, err := p.cold.ScanDueEligibilityAfter(ctx, afterAtMS, afterQID, hasCursor, math.MaxInt64, pageSize)
		if err != nil {
			return err
		}
		if len(eligs) == 0 {
			break
		}
		for _, el := range eligs {
			if el.MaxEnqueueSeq > maxColdSeq {
				maxColdSeq = el.MaxEnqueueSeq
			}
			cur, exists := byQID[el.QueueID]
			if !exists {
				cur = agg{count: el.Count, minAtMS: el.AtMS, headSeq: el.MinEnqueueSeq}
			} else {
				cur.count += el.Count
				if el.AtMS < cur.minAtMS {
					cur.minAtMS = el.AtMS
					cur.headSeq = el.MinEnqueueSeq
				}
			}
			byQID[el.QueueID] = cur
		}
		last := eligs[len(eligs)-1]
		afterAtMS = last.AtMS
		afterQID = last.QueueID
		hasCursor = true
		if len(eligs) < pageSize {
			break
		}
	}

	if maxColdSeq > 0 {
		p.seq.AdvanceFloor(partition.PartitionSeq(maxColdSeq))
	}

	// Subtract actively leased cold items per QueueID since leased cold items
	// stay in coldstore until Ack/Cancel.
	leasedColdByQID := make(map[uint64]uint32)
	for _, ip := range p.inProg.SnapshotAll() {
		if ip.IsCold {
			leasedColdByQID[ip.QueueID]++
		}
	}

	// Walk all restored live descriptors: deduplicate any hot+cold overlap left
	// by a crash mid-spill, update live ColdCount/ColdMinAtMS, and zero stale
	// ColdCount for any pointer absent from coldstore.
	for i := range p.stripes {
		st := &p.stripes[i]
		type dupCold struct {
			qid        uint64
			atMS       int64
			itemKey    queue.ItemKey
			enqueueSeq uint64
		}
		var dups []dupCold

		st.mu.Lock()
		for qid := range st.liveQIDs {
			h, d, ok := st.store.LookupByID(qid)
			if !ok {
				continue
			}
			a, hasCold := byQID[qid]
			if !hasCold {
				if d.ColdCount() > 0 {
					_ = st.store.SetColdState(h, 0, desc.EmptyWatermarkMS, 0)
				}
				continue
			}

			// Check for any restored hot items duplicated in coldstore (e.g., crash mid-TryReclaimBytes)
			// on both Primary and Follower during Open/RestoreFromCheckpoint recovery.
			if d.HotLen() > 0 {
				_ = st.store.ForEachHot(h, func(it desc.HotItem) bool {
					if p.cold.HasItem(qid, it.ItemKey) {
						dups = append(dups, dupCold{
							qid:        qid,
							atMS:       it.AtMS,
							itemKey:    it.ItemKey,
							enqueueSeq: it.EnqueueSeq,
						})
					}
					return true
				})
			}

			netCold := a.count
			if leased := leasedColdByQID[qid]; netCold > leased {
				netCold -= leased
			} else {
				netCold = 0
			}
			minAt := a.minAtMS
			headSeq := a.headSeq
			if netCold == 0 {
				minAt = desc.EmptyWatermarkMS
				headSeq = 0
			}
			_ = st.store.SetColdState(h, netCold, minAt, headSeq)
		}
		st.mu.Unlock()

		for _, dup := range dups {
			if ci, found, err := p.cold.LookupExactItem(ctx, dup.qid, dup.itemKey, dup.enqueueSeq); err == nil && found {
				_ = p.cold.DeleteItemWithWALSeq(ctx, dup.qid, ci.AtMS, ci.ItemKey, ci.EnqueueSeq, 0)
				st.mu.Lock()
				if h, d, ok := st.store.LookupByID(dup.qid); ok && d.ColdCount() > 0 {
					cm, chs, has := st.store.ColdMeta(h)
					if !has {
						cm = desc.EmptyWatermarkMS
					}
					nc := d.ColdCount() - 1
					if nc == 0 {
						cm = desc.EmptyWatermarkMS
						chs = 0
					}
					_ = st.store.SetColdState(h, nc, cm, chs)
				}
				st.mu.Unlock()
			}
		}
	}
	return nil
}

func writeCheckpointFileAtomic(fs sys.FileStore, name string, data []byte) error {
	total := 4 + len(data)
	padded := ((total + coldlog.PageSize - 1) / coldlog.PageSize) * coldlog.PageSize
	buf := make([]byte, padded)
	binary.BigEndian.PutUint32(buf[0:4], uint32(len(data)))
	copy(buf[4:total], data)

	tmp := name + ".tmp"
	f, err := fs.Open(tmp)
	if err != nil {
		return err
	}
	if err := f.Truncate(0); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Pwrite(buf, 0); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Fdatasync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := fs.Rename(tmp, name); err != nil {
		return err
	}
	return fs.SyncDir()
}

func readCheckpointFile(fs sys.FileStore, name string) ([]byte, bool, error) {
	names, err := fs.List()
	if err != nil {
		return nil, false, err
	}
	found := false
	for _, n := range names {
		if n == name {
			found = true
			break
		}
	}
	if !found {
		return nil, false, nil
	}
	f, err := fs.Open(name)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = f.Close() }()
	sz, err := f.Size()
	if err != nil {
		return nil, false, err
	}
	if sz < 4 {
		return nil, false, fmt.Errorf("%w: truncated checkpoint file size=%d", ErrCorruptCheckpoint, sz)
	}
	readLen := ((int(sz) + coldlog.PageSize - 1) / coldlog.PageSize) * coldlog.PageSize
	buf := make([]byte, readLen)
	n, err := f.Pread(buf, 0)
	if err != nil && int64(n) < sz {
		return nil, false, err
	}
	dataLen := int(binary.BigEndian.Uint32(buf[0:4]))
	if dataLen < 0 || 4+dataLen > int(sz) {
		return nil, false, fmt.Errorf("%w: invalid checkpoint length %d (file size %d)", ErrCorruptCheckpoint, dataLen, sz)
	}
	out := make([]byte, dataLen)
	copy(out, buf[4:4+dataLen])
	return out, true, nil
}
