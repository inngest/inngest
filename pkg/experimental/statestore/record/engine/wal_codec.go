package engine

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

const (
	walPayloadVersion uint8 = 2

	// 1-byte sub-opcodes prefixed onto every wal.RecRunOp payload.
	runWALOpCreate            uint8 = 1
	runWALOpSaveStep          uint8 = 2
	runWALOpUpdateMeta        uint8 = 3
	runWALOpSavePending       uint8 = 4
	runWALOpDeleteRun         uint8 = 5
	runWALOpDeferOp           uint8 = 6
	runWALOpInboxOp           uint8 = 7
	runWALOpMigrateRun        uint8 = 8
	runWALOpIncrementMetaSize uint8 = 9

	subRecSubPut       uint8 = 1
	subRecSubSetStatus uint8 = 2

	mailboxSubSaveItem    uint8 = 1
	mailboxSubRecordWait  uint8 = 2
	mailboxSubTimeoutWait uint8 = 3
	mailboxSubClose       uint8 = 4
	mailboxSubDeleteWait  uint8 = 5
)

// --- Compact binary WAL helpers ---

func appendRunID(dst []byte, id ulid.ULID) []byte {
	return append(dst, id[:]...)
}

func readRunID(src []byte, off int) (ulid.ULID, int, error) {
	if len(src)-off < 16 {
		return ulid.ULID{}, off, ErrCorruptFrame
	}
	var id ulid.ULID
	copy(id[:], src[off:off+16])
	return id, off + 16, nil
}

func readStr16(src []byte, off int) (string, int, error) {
	if len(src)-off < 2 {
		return "", off, ErrCorruptFrame
	}
	n := int(binary.LittleEndian.Uint16(src[off : off+2]))
	off += 2
	if n > len(src)-off {
		return "", off, ErrCorruptFrame
	}
	return string(src[off : off+n]), off + n, nil
}

func readBytes32(src []byte, off int) ([]byte, int, error) {
	if len(src)-off < 4 {
		return nil, off, ErrCorruptFrame
	}
	n := uint64(binary.LittleEndian.Uint32(src[off : off+4]))
	off += 4
	if n > uint64(len(src)-off) {
		return nil, off, ErrCorruptFrame
	}
	if n == 0 {
		return nil, off, nil
	}
	cp := make([]byte, int(n))
	copy(cp, src[off:off+int(n)])
	return cp, off + int(n), nil
}

// readBytes32View returns a zero-copy 3-index subslice of src without
// allocating. Callers must ensure src remains immutable for the lifetime of the
// returned slice (or clone the source payload once before decoding).
func readBytes32View(src []byte, off int) ([]byte, int, error) {
	if len(src)-off < 4 {
		return nil, off, ErrCorruptFrame
	}
	n := uint64(binary.LittleEndian.Uint32(src[off : off+4]))
	off += 4
	if n > uint64(len(src)-off) {
		return nil, off, ErrCorruptFrame
	}
	if n == 0 {
		return nil, off, nil
	}
	end := off + int(n)
	return src[off:end:end], end, nil
}

func readUint64(src []byte, off int) (uint64, int, error) {
	if len(src)-off < 8 {
		return 0, off, ErrCorruptFrame
	}
	return binary.LittleEndian.Uint64(src[off : off+8]), off + 8, nil
}

func readUint32(src []byte, off int) (uint32, int, error) {
	if len(src)-off < 4 {
		return 0, off, ErrCorruptFrame
	}
	return binary.LittleEndian.Uint32(src[off : off+4]), off + 4, nil
}

func readUint16(src []byte, off int) (uint16, int, error) {
	if len(src)-off < 2 {
		return 0, off, ErrCorruptFrame
	}
	return binary.LittleEndian.Uint16(src[off : off+2]), off + 2, nil
}

// --- RecCreateRun ---

func encodeWALCreateRun(
	nowMS int64,
	id ulid.ULID,
	hdr *hotRunHeader,
	metaAux []byte,
	encodedEvents []byte,
	encodedStepInputs []byte,
	items []record.KeyedBlob,
	gen uint32,
) ([]byte, error) {
	flags := hdr.Flags
	hasQueueRoute := hdr.QueueRoutingKey != [16]byte{}
	if hasQueueRoute {
		flags |= hdrFlagHasQueueRoute
	} else {
		flags &^= hdrFlagHasQueueRoute
	}
	extraRoute := 0
	if hasQueueRoute {
		extraRoute = 16
	}
	buf := make([]byte, 0, 97+extraRoute+len(metaAux)+len(encodedEvents)+len(encodedStepInputs))
	buf = append(buf, runWALOpCreate, walPayloadVersion)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendRunID(buf, id)
	buf = appendUint16(buf, flags)
	buf = append(buf, hdr.UserFlags)
	buf = appendUint64(buf, uint64(hdr.AuxVersion))
	buf = appendUint64(buf, uint64(hdr.MetadataSize))
	buf = appendUint64(buf, uint64(hdr.StartedAtMS))
	buf = appendUint32(buf, hdr.EventSize)

	var err error
	if buf, err = appendBytes32(buf, metaAux); err != nil {
		return nil, err
	}
	if buf, err = appendBytes32(buf, encodedEvents); err != nil {
		return nil, err
	}
	if buf, err = appendBytes32(buf, encodedStepInputs); err != nil {
		return nil, err
	}
	buf = appendUint32(buf, uint32(len(items)))
	for _, it := range items {
		if buf, err = appendString16(buf, it.ID); err != nil {
			return nil, err
		}
		if buf, err = appendBytes32(buf, it.Data); err != nil {
			return nil, err
		}
		if buf, err = appendString16(buf, it.Tag); err != nil {
			return nil, err
		}
	}
	buf = appendUint32(buf, gen)
	if hasQueueRoute {
		buf = append(buf, hdr.QueueRoutingKey[:]...)
	}
	return buf, nil
}

type decodedWALCreateRun struct {
	NowMS           int64
	Generation      uint32
	IdemExpiresAtMS int64
	Req             record.CreateRecordReq
}

func decodeWALCreateRun(src []byte) (decodedWALCreateRun, error) {
	if len(src) < 2 || src[0] != runWALOpCreate || src[1] != walPayloadVersion {
		return decodedWALCreateRun{}, ErrCorruptFrame
	}
	off := 2
	nowU, off, err := readUint64(src, off)
	if err != nil {
		return decodedWALCreateRun{}, err
	}
	id, off, err := readRunID(src, off)
	if err != nil {
		return decodedWALCreateRun{}, err
	}
	flags, off, err := readUint16(src, off)
	if err != nil {
		return decodedWALCreateRun{}, err
	}
	if len(src)-off < 1 {
		return decodedWALCreateRun{}, ErrCorruptFrame
	}
	userFlags := src[off]
	off++
	auxVer, off, err := readUint64(src, off)
	if err != nil {
		return decodedWALCreateRun{}, err
	}
	mdSize, off, err := readUint64(src, off)
	if err != nil {
		return decodedWALCreateRun{}, err
	}
	startedAtMS, off, err := readUint64(src, off)
	if err != nil {
		return decodedWALCreateRun{}, err
	}
	eventSize, off, err := readUint32(src, off)
	if err != nil {
		return decodedWALCreateRun{}, err
	}

	metaAux, off, err := readBytes32View(src, off)
	if err != nil {
		return decodedWALCreateRun{}, err
	}
	encEvents, off, err := readBytes32View(src, off)
	if err != nil {
		return decodedWALCreateRun{}, err
	}
	encStepInputs, off, err := readBytes32View(src, off)
	if err != nil {
		return decodedWALCreateRun{}, err
	}
	nItems, off, err := readUint32(src, off)
	if err != nil {
		return decodedWALCreateRun{}, err
	}

	var auxKeys metaAuxKeys
	var metaBody []byte
	if len(metaAux) > 0 {
		if auxKeys, err = extractMetaAuxKeys(metaAux); err != nil {
			return decodedWALCreateRun{}, err
		}
		if metaBody, err = decodeMetaAuxBody(metaAux); err != nil {
			return decodedWALCreateRun{}, err
		}
	}

	evts, err := decodeEvents(encEvents)
	if err != nil {
		return decodedWALCreateRun{}, err
	}

	var itemInputs []record.KeyedBlob
	if len(encStepInputs) > 0 {
		siMap, err := decodeStepInputs(encStepInputs)
		if err != nil {
			return decodedWALCreateRun{}, err
		}
		keys := make([]string, 0, len(siMap))
		for k := range siMap {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		itemInputs = make([]record.KeyedBlob, 0, len(keys))
		for _, k := range keys {
			itemInputs = append(itemInputs, record.KeyedBlob{
				ID:   k,
				Data: siMap[k],
			})
		}
	}

	var items []record.KeyedBlob
	if nItems > 0 {
		if uint64(nItems)*8 > uint64(len(src)-off) {
			return decodedWALCreateRun{}, ErrCorruptFrame
		}
		items = make([]record.KeyedBlob, 0, nItems)
		for i := uint32(0); i < nItems; i++ {
			sid, nextOff, err := readStr16(src, off)
			if err != nil {
				return decodedWALCreateRun{}, err
			}
			raw, nextOff, err := readBytes32View(src, nextOff)
			if err != nil {
				return decodedWALCreateRun{}, err
			}
			tag, nextOff, err := readStr16(src, nextOff)
			if err != nil {
				return decodedWALCreateRun{}, err
			}
			off = nextOff
			items = append(items, record.KeyedBlob{
				ID:   sid,
				Data: raw,
				Tag:  tag,
			})
		}
	}

	var gen uint32
	if len(src)-off >= 4 {
		gen, off, err = readUint32(src, off)
		if err != nil {
			return decodedWALCreateRun{}, err
		}
	}
	var queueRoutingKey [16]byte
	if flags&hdrFlagHasQueueRoute != 0 {
		if len(src)-off < 16 {
			return decodedWALCreateRun{}, ErrCorruptFrame
		}
		copy(queueRoutingKey[:], src[off:off+16])
		off += 16
	}

	return decodedWALCreateRun{
		NowMS:           int64(nowU),
		Generation:      gen,
		IdemExpiresAtMS: auxKeys.IdemExpiresAtMS,
		Req: record.CreateRecordReq{
			ID: id,
			Meta: record.RecordMeta{
				ID:              id,
				Body:            metaBody,
				MetaSize:        int64(mdSize),
				AuxVersion:      int64(auxVer),
				UserFlags:       userFlags,
				StartedAtSet:    flags&hdrFlagStartedAtSet != 0,
				StartedAtMS:     int64(startedAtMS),
				QueueRoutingKey: queueRoutingKey,
			},
			Events:     evts,
			EventSize:  int(eventSize),
			Items:      items,
			ItemInputs: itemInputs,
			Keys: record.RecordKeys{
				LocalKeys: auxKeys.LocalKeys,
				GlobalKey: auxKeys.GlobalKey,
			},
		},
	}, nil
}

// --- RecSaveStep ---

func encodeWALSaveStep(nowMS int64, id ulid.ULID, stepID string, data []byte, metadataSizeDelta int64, itemTag string) ([]byte, error) {
	buf := make([]byte, 0, 49+len(stepID)+len(data)+len(itemTag))
	buf = append(buf, runWALOpSaveStep, walPayloadVersion)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendRunID(buf, id)
	var err error
	if buf, err = appendString16(buf, stepID); err != nil {
		return nil, err
	}
	if buf, err = appendBytes32(buf, data); err != nil {
		return nil, err
	}
	buf = appendUint64(buf, uint64(metadataSizeDelta))
	if buf, err = appendString16(buf, itemTag); err != nil {
		return nil, err
	}
	return buf, nil
}

type decodedWALSaveStep struct {
	NowMS             int64
	ID                ulid.ULID
	StepID            string
	Data              []byte
	MetadataSizeDelta int64
	ItemTag           string
}

func decodeWALSaveStep(src []byte) (decodedWALSaveStep, error) {
	if len(src) < 2 || src[0] != runWALOpSaveStep || src[1] != walPayloadVersion {
		return decodedWALSaveStep{}, ErrCorruptFrame
	}
	off := 2
	nowU, off, err := readUint64(src, off)
	if err != nil {
		return decodedWALSaveStep{}, err
	}
	id, off, err := readRunID(src, off)
	if err != nil {
		return decodedWALSaveStep{}, err
	}
	stepID, off, err := readStr16(src, off)
	if err != nil {
		return decodedWALSaveStep{}, err
	}
	data, off, err := readBytes32View(src, off)
	if err != nil {
		return decodedWALSaveStep{}, err
	}
	mdDelta, off, err := readUint64(src, off)
	if err != nil {
		return decodedWALSaveStep{}, err
	}
	var itemTag string
	if len(src)-off >= 2 {
		itemTag, _, err = readStr16(src, off)
		if err != nil {
			return decodedWALSaveStep{}, err
		}
	}
	return decodedWALSaveStep{
		NowMS:             int64(nowU),
		ID:                id,
		StepID:            stepID,
		Data:              data,
		MetadataSizeDelta: int64(mdDelta),
		ItemTag:           itemTag,
	}, nil
}

// --- RecSavePending ---

func encodeWALSavePending(nowMS int64, id ulid.ULID, pending []string) ([]byte, error) {
	buf := make([]byte, 0, 33+len(pending)*16)
	buf = append(buf, runWALOpSavePending, walPayloadVersion)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendRunID(buf, id)
	buf = appendUint32(buf, uint32(len(pending)))
	var err error
	for _, p := range pending {
		if buf, err = appendString16(buf, p); err != nil {
			return nil, err
		}
	}
	return buf, nil
}

type decodedWALSavePending struct {
	NowMS   int64
	ID      ulid.ULID
	Pending []string
}

func decodeWALSavePending(src []byte) (decodedWALSavePending, error) {
	if len(src) < 2 || src[0] != runWALOpSavePending || src[1] != walPayloadVersion {
		return decodedWALSavePending{}, ErrCorruptFrame
	}
	off := 2
	nowU, off, err := readUint64(src, off)
	if err != nil {
		return decodedWALSavePending{}, err
	}
	id, off, err := readRunID(src, off)
	if err != nil {
		return decodedWALSavePending{}, err
	}
	n, off, err := readUint32(src, off)
	if err != nil {
		return decodedWALSavePending{}, err
	}
	if uint64(n)*2 > uint64(len(src)-off) {
		return decodedWALSavePending{}, ErrCorruptFrame
	}
	pending := make([]string, 0, n)
	for i := uint32(0); i < n; i++ {
		s, nextOff, err := readStr16(src, off)
		if err != nil {
			return decodedWALSavePending{}, err
		}
		off = nextOff
		pending = append(pending, s)
	}
	return decodedWALSavePending{
		NowMS:   int64(nowU),
		ID:      id,
		Pending: pending,
	}, nil
}

// --- RecUpdateMeta ---

const (
	walMetaPatchAuxVersion  byte = 1 << 0
	walMetaPatchStartedAtMS byte = 1 << 1
	walMetaPatchReplaceBody byte = 1 << 2
)

func encodeWALUpdateMeta(nowMS int64, id ulid.ULID, patch record.MetaPatch) ([]byte, error) {
	buf := make([]byte, 0, 49+len(patch.Body))
	buf = append(buf, runWALOpUpdateMeta, walPayloadVersion)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendRunID(buf, id)
	var flags byte
	if patch.AuxVersion != nil {
		flags |= walMetaPatchAuxVersion
	}
	if patch.StartedAtMS != nil {
		flags |= walMetaPatchStartedAtMS
	}
	if patch.ReplaceBody {
		flags |= walMetaPatchReplaceBody
	}
	buf = append(buf, flags, patch.UserFlagsMask, patch.UserFlagsVal)
	if patch.AuxVersion != nil {
		buf = appendUint64(buf, uint64(*patch.AuxVersion))
	}
	if patch.StartedAtMS != nil {
		buf = appendUint64(buf, uint64(*patch.StartedAtMS))
	}
	if patch.ReplaceBody {
		var err error
		if buf, err = appendBytes32(buf, patch.Body); err != nil {
			return nil, err
		}
	}
	return buf, nil
}

type decodedWALUpdateMeta struct {
	NowMS int64
	ID    ulid.ULID
	Patch record.MetaPatch
}

func decodeWALUpdateMeta(src []byte) (decodedWALUpdateMeta, error) {
	if len(src) < 2 || src[0] != runWALOpUpdateMeta || src[1] != walPayloadVersion {
		return decodedWALUpdateMeta{}, ErrCorruptFrame
	}
	off := 2
	nowU, off, err := readUint64(src, off)
	if err != nil {
		return decodedWALUpdateMeta{}, err
	}
	id, off, err := readRunID(src, off)
	if err != nil {
		return decodedWALUpdateMeta{}, err
	}
	if len(src)-off < 3 {
		return decodedWALUpdateMeta{}, ErrCorruptFrame
	}
	flags := src[off]
	patch := record.MetaPatch{
		UserFlagsMask: src[off+1],
		UserFlagsVal:  src[off+2],
		ReplaceBody:   flags&walMetaPatchReplaceBody != 0,
	}
	off += 3
	if flags&walMetaPatchAuxVersion != 0 {
		u, nextOff, err := readUint64(src, off)
		if err != nil {
			return decodedWALUpdateMeta{}, err
		}
		v := int64(u)
		patch.AuxVersion = &v
		off = nextOff
	}
	if flags&walMetaPatchStartedAtMS != 0 {
		u, nextOff, err := readUint64(src, off)
		if err != nil {
			return decodedWALUpdateMeta{}, err
		}
		v := int64(u)
		patch.StartedAtMS = &v
		off = nextOff
	}
	if flags&walMetaPatchReplaceBody != 0 {
		body, _, err := readBytes32View(src, off)
		if err != nil {
			return decodedWALUpdateMeta{}, err
		}
		patch.Body = body
	}
	return decodedWALUpdateMeta{
		NowMS: int64(nowU),
		ID:    id,
		Patch: patch,
	}, nil
}

// --- RecIncrementMetaSize ---

func encodeWALIncrementMetaSize(nowMS int64, id ulid.ULID, delta int64) []byte {
	buf := make([]byte, 0, 34)
	buf = append(buf, runWALOpIncrementMetaSize, walPayloadVersion)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendRunID(buf, id)
	buf = appendUint64(buf, uint64(delta))
	return buf
}

type decodedWALIncrementMetaSize struct {
	NowMS int64
	ID    ulid.ULID
	Delta int64
}

func decodeWALIncrementMetaSize(src []byte) (decodedWALIncrementMetaSize, error) {
	if len(src) < 2 || src[0] != runWALOpIncrementMetaSize || src[1] != walPayloadVersion {
		return decodedWALIncrementMetaSize{}, ErrCorruptFrame
	}
	off := 2
	nowU, off, err := readUint64(src, off)
	if err != nil {
		return decodedWALIncrementMetaSize{}, err
	}
	id, off, err := readRunID(src, off)
	if err != nil {
		return decodedWALIncrementMetaSize{}, err
	}
	deltaU, _, err := readUint64(src, off)
	if err != nil {
		return decodedWALIncrementMetaSize{}, err
	}
	return decodedWALIncrementMetaSize{
		NowMS: int64(nowU),
		ID:    id,
		Delta: int64(deltaU),
	}, nil
}

// --- RecDeleteRun ---

// walDeleteTomb is a legacy local idempotency tombstone entry preserved in
// RecDeleteRun wire decoding for backward compatibility.
type walDeleteTomb struct {
	Key         record.Key128
	ExpiresAtMS int64
}

const walDeleteTombSize = 16 + 8

func encodeWALDeleteRun(
	nowMS int64,
	id ulid.ULID,
	skipOutbox bool,
	gen uint32,
	tombs []walDeleteTomb,
	globalKey record.GlobalKeyRef,
	idemExpiresAtMS int64,
	prevGlobalKeys []record.GlobalKeyRef,
) []byte {
	buf := make([]byte, 0, 49+len(tombs)*walDeleteTombSize+4+len(globalKey.Namespace)+len(globalKey.Key)+8+2+len(prevGlobalKeys)*48)
	buf = append(buf, runWALOpDeleteRun, walPayloadVersion)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendRunID(buf, id)
	var flags byte
	if skipOutbox {
		flags |= 1 << 0
	}
	buf = append(buf, flags)
	buf = appendUint32(buf, gen)
	buf = appendUint16(buf, uint16(len(tombs)))
	for _, tb := range tombs {
		buf = append(buf, tb.Key[:]...)
		buf = appendUint64(buf, uint64(tb.ExpiresAtMS))
	}
	if globalKey.Key != "" || idemExpiresAtMS > 0 || len(prevGlobalKeys) > 0 {
		if len(globalKey.Namespace) <= math.MaxUint16 && len(globalKey.Key) <= math.MaxUint16 {
			buf = appendUint16(buf, uint16(len(globalKey.Namespace)))
			buf = append(buf, globalKey.Namespace...)
			buf = appendUint16(buf, uint16(len(globalKey.Key)))
			buf = append(buf, globalKey.Key...)
			buf = appendUint64(buf, uint64(idemExpiresAtMS))
			if len(prevGlobalKeys) > 0 {
				validPrev := make([]record.GlobalKeyRef, 0, len(prevGlobalKeys))
				for _, pk := range prevGlobalKeys {
					if pk.Key != "" && len(pk.Namespace) <= math.MaxUint16 && len(pk.Key) <= math.MaxUint16 {
						validPrev = append(validPrev, pk)
					}
				}
				if len(validPrev) > 0 && len(validPrev) <= math.MaxUint16 {
					buf = appendUint16(buf, uint16(len(validPrev)))
					for _, pk := range validPrev {
						buf = appendUint16(buf, uint16(len(pk.Namespace)))
						buf = append(buf, pk.Namespace...)
						buf = appendUint16(buf, uint16(len(pk.Key)))
						buf = append(buf, pk.Key...)
					}
				}
			}
		}
	}
	return buf
}

type decodedWALDeleteRun struct {
	NowMS           int64
	ID              ulid.ULID
	Generation      uint32
	SkipOutbox      bool
	Tombs           []walDeleteTomb
	GlobalKey       record.GlobalKeyRef
	IdemExpiresAtMS int64
	PrevGlobalKeys  []record.GlobalKeyRef
}

func decodeWALDeleteRun(src []byte) (decodedWALDeleteRun, error) {
	if len(src) < 2 || src[0] != runWALOpDeleteRun || src[1] != walPayloadVersion {
		return decodedWALDeleteRun{}, ErrCorruptFrame
	}
	off := 2
	nowU, off, err := readUint64(src, off)
	if err != nil {
		return decodedWALDeleteRun{}, err
	}
	id, off, err := readRunID(src, off)
	if err != nil {
		return decodedWALDeleteRun{}, err
	}
	if len(src)-off < 1 {
		return decodedWALDeleteRun{}, ErrCorruptFrame
	}
	skipOutbox := src[off]&(1<<0) != 0
	off++
	gen, off, err := readUint32(src, off)
	if err != nil {
		return decodedWALDeleteRun{}, err
	}
	nTombs, off, err := readUint16(src, off)
	if err != nil {
		return decodedWALDeleteRun{}, err
	}
	if int(nTombs)*walDeleteTombSize > len(src)-off {
		return decodedWALDeleteRun{}, ErrCorruptFrame
	}
	var tombs []walDeleteTomb
	if nTombs > 0 {
		tombs = make([]walDeleteTomb, nTombs)
		for i := range tombs {
			copy(tombs[i].Key[:], src[off:off+16])
			tombs[i].ExpiresAtMS = int64(binary.LittleEndian.Uint64(src[off+16 : off+24]))
			off += walDeleteTombSize
		}
	}
	var globalKey record.GlobalKeyRef
	var idemExpMS int64
	var prevGlobalKeys []record.GlobalKeyRef
	if len(src)-off >= 2 {
		if ns, nextOff, nsErr := readStr16(src, off); nsErr == nil {
			off = nextOff
			if k, nextOff2, kErr := readStr16(src, off); kErr == nil {
				globalKey = record.GlobalKeyRef{Namespace: ns, Key: k}
				off = nextOff2
				if len(src)-off >= 8 {
					if expU, nextOff3, eErr := readUint64(src, off); eErr == nil {
						idemExpMS = int64(expU)
						off = nextOff3
						if len(src)-off >= 2 {
							if nPrev, nextOff4, pErr := readUint16(src, off); pErr == nil && nPrev > 0 {
								off = nextOff4
								if int(nPrev)*4 > len(src)-off {
									return decodedWALDeleteRun{}, ErrCorruptFrame
								}
								prev := make([]record.GlobalKeyRef, 0, nPrev)
								okPrev := true
								for i := uint16(0); i < nPrev; i++ {
									pns, n5, sErr := readStr16(src, off)
									if sErr != nil {
										okPrev = false
										break
									}
									pk, n6, sErr := readStr16(src, n5)
									if sErr != nil {
										okPrev = false
										break
									}
									off = n6
									prev = append(prev, record.GlobalKeyRef{Namespace: pns, Key: pk})
								}
								if okPrev {
									prevGlobalKeys = prev
								}
							}
						}
					}
				}
			}
		}
	}
	return decodedWALDeleteRun{
		NowMS:           int64(nowU),
		ID:              id,
		Generation:      gen,
		SkipOutbox:      skipOutbox,
		Tombs:           tombs,
		GlobalKey:       globalKey,
		IdemExpiresAtMS: idemExpMS,
		PrevGlobalKeys:  prevGlobalKeys,
	}, nil
}

// --- RecDeferOp (SubRecord operations) ---

func encodeWALPutSubRecord(nowMS int64, id ulid.ULID, req record.PutSubRecordReq) ([]byte, error) {
	r := req.Record
	buf := make([]byte, 0, 85+len(r.Label)+len(r.Key)+len(r.Payload)+len(r.Meta))
	buf = append(buf, runWALOpDeferOp, walPayloadVersion, subRecSubPut)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendRunID(buf, id)
	var err error
	if buf, err = appendString16(buf, r.Label); err != nil {
		return nil, err
	}
	if buf, err = appendString16(buf, r.Key); err != nil {
		return nil, err
	}
	buf = append(buf, r.Status)
	if len(r.Meta) > 0 {
		buf = append(buf, 1)
		if buf, err = appendBytes32(buf, r.Meta); err != nil {
			return nil, err
		}
	} else {
		buf = append(buf, 0)
	}
	if buf, err = appendBytes32(buf, r.Payload); err != nil {
		return nil, err
	}
	buf = appendUint64(buf, uint64(int64(req.MaxCount)))
	buf = appendUint64(buf, uint64(req.MaxAggPayload))
	buf = append(buf, req.OverflowStatus)
	if req.RejectOnOverflow {
		buf = append(buf, 1)
	} else {
		buf = append(buf, 0)
	}
	return buf, nil
}

func encodeWALSetSubRecordStatus(nowMS int64, id ulid.ULID, key string, status uint8, dropPayload bool) ([]byte, error) {
	buf := make([]byte, 0, 39+len(key))
	buf = append(buf, runWALOpDeferOp, walPayloadVersion, subRecSubSetStatus)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendRunID(buf, id)
	var err error
	if buf, err = appendString16(buf, key); err != nil {
		return nil, err
	}
	buf = append(buf, status)
	if dropPayload {
		buf = append(buf, 1)
	} else {
		buf = append(buf, 0)
	}
	return buf, nil
}

type decodedWALSubRecordOp struct {
	SubOp       uint8
	NowMS       int64
	ID          ulid.ULID
	PutReq      record.PutSubRecordReq
	Key         string
	Status      uint8
	DropPayload bool
}

func decodeWALSubRecordOp(src []byte) (decodedWALSubRecordOp, error) {
	if len(src) < 3 || src[0] != runWALOpDeferOp || src[1] != walPayloadVersion {
		return decodedWALSubRecordOp{}, ErrCorruptFrame
	}
	subOp := src[2]
	off := 3
	nowU, off, err := readUint64(src, off)
	if err != nil {
		return decodedWALSubRecordOp{}, err
	}
	id, off, err := readRunID(src, off)
	if err != nil {
		return decodedWALSubRecordOp{}, err
	}
	res := decodedWALSubRecordOp{
		SubOp: subOp,
		NowMS: int64(nowU),
		ID:    id,
	}
	switch subOp {
	case subRecSubPut:
		label, nextOff, err := readStr16(src, off)
		if err != nil {
			return decodedWALSubRecordOp{}, err
		}
		key, nextOff, err := readStr16(src, nextOff)
		if err != nil {
			return decodedWALSubRecordOp{}, err
		}
		if len(src)-nextOff < 2 {
			return decodedWALSubRecordOp{}, ErrCorruptFrame
		}
		status := src[nextOff]
		nextOff++
		hasMeta := src[nextOff] != 0
		nextOff++
		var meta []byte
		if hasMeta {
			m, n2, err := readBytes32View(src, nextOff)
			if err != nil {
				return decodedWALSubRecordOp{}, err
			}
			meta = m
			nextOff = n2
		}
		payload, nextOff, err := readBytes32View(src, nextOff)
		if err != nil {
			return decodedWALSubRecordOp{}, err
		}
		maxCountU, nextOff, err := readUint64(src, nextOff)
		if err != nil {
			return decodedWALSubRecordOp{}, err
		}
		maxAggU, nextOff, err := readUint64(src, nextOff)
		if err != nil {
			return decodedWALSubRecordOp{}, err
		}
		if len(src)-nextOff < 2 {
			return decodedWALSubRecordOp{}, ErrCorruptFrame
		}
		overflowStatus := src[nextOff]
		rejectOnOverflow := src[nextOff+1] != 0
		res.PutReq = record.PutSubRecordReq{
			Record: record.SubRecord{
				Key:     key,
				Label:   label,
				Status:  status,
				Meta:    meta,
				Payload: payload,
			},
			MaxCount:         int(int64(maxCountU)),
			MaxAggPayload:    int64(maxAggU),
			OverflowStatus:   overflowStatus,
			RejectOnOverflow: rejectOnOverflow,
		}
		return res, nil
	case subRecSubSetStatus:
		key, nextOff, err := readStr16(src, off)
		if err != nil {
			return decodedWALSubRecordOp{}, err
		}
		if len(src)-nextOff < 2 {
			return decodedWALSubRecordOp{}, ErrCorruptFrame
		}
		res.Key = key
		res.Status = src[nextOff]
		res.DropPayload = src[nextOff+1] != 0
		return res, nil
	default:
		return decodedWALSubRecordOp{}, ErrCorruptFrame
	}
}

// --- RecInboxOp (Mailbox operations) ---

func encodeWALSaveMailboxItem(nowMS int64, id ulid.ULID, req record.MailboxAppendReq) ([]byte, error) {
	buf := make([]byte, 0, 67+len(req.Mailbox)+len(req.ItemID)+len(req.Value)+len(req.ItemTag))
	buf = append(buf, runWALOpInboxOp, walPayloadVersion, mailboxSubSaveItem)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendRunID(buf, id)
	var err error
	if buf, err = appendString16(buf, req.Mailbox); err != nil {
		return nil, err
	}
	if buf, err = appendString16(buf, req.ItemID); err != nil {
		return nil, err
	}
	if buf, err = appendBytes32(buf, req.Value); err != nil {
		return nil, err
	}
	if buf, err = appendString16(buf, req.ItemTag); err != nil {
		return nil, err
	}
	buf = appendUint64(buf, uint64(int64(req.MaxItems)))
	buf = appendUint64(buf, uint64(int64(req.MaxStateSize)))
	return buf, nil
}

func encodeWALRecordMailboxWait(nowMS int64, id ulid.ULID, wait record.MailboxWait) ([]byte, error) {
	ist := newStoredMailboxState()
	ist.Waits[wait.Mailbox] = wait
	enc, err := encodeMailboxState(ist)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, 0, 33+len(enc))
	buf = append(buf, runWALOpInboxOp, walPayloadVersion, mailboxSubRecordWait)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendRunID(buf, id)
	if buf, err = appendBytes32(buf, enc); err != nil {
		return nil, err
	}
	return buf, nil
}

func encodeWALTimeoutMailboxWait(nowMS int64, id ulid.ULID, mailbox, waitID string, data []byte) ([]byte, error) {
	buf := make([]byte, 0, 45+len(mailbox)+len(waitID)+len(data))
	buf = append(buf, runWALOpInboxOp, walPayloadVersion, mailboxSubTimeoutWait)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendRunID(buf, id)
	var err error
	if buf, err = appendString16(buf, mailbox); err != nil {
		return nil, err
	}
	if buf, err = appendString16(buf, waitID); err != nil {
		return nil, err
	}
	if buf, err = appendBytes32(buf, data); err != nil {
		return nil, err
	}
	return buf, nil
}

func encodeWALCloseMailbox(nowMS int64, id ulid.ULID, closing record.MailboxClose) ([]byte, error) {
	buf := make([]byte, 0, 37+len(closing.Mailbox)+len(closing.ItemID))
	buf = append(buf, runWALOpInboxOp, walPayloadVersion, mailboxSubClose)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendRunID(buf, id)
	var err error
	if buf, err = appendString16(buf, closing.Mailbox); err != nil {
		return nil, err
	}
	if buf, err = appendString16(buf, closing.ItemID); err != nil {
		return nil, err
	}
	return buf, nil
}

func encodeWALDeleteMailboxWait(nowMS int64, id ulid.ULID, mailbox, waitID string) ([]byte, error) {
	buf := make([]byte, 0, 37+len(mailbox)+len(waitID))
	buf = append(buf, runWALOpInboxOp, walPayloadVersion, mailboxSubDeleteWait)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendRunID(buf, id)
	var err error
	if buf, err = appendString16(buf, mailbox); err != nil {
		return nil, err
	}
	if buf, err = appendString16(buf, waitID); err != nil {
		return nil, err
	}
	return buf, nil
}

type decodedWALMailboxOp struct {
	SubOp   uint8
	NowMS   int64
	ID      ulid.ULID
	Append  record.MailboxAppendReq
	Wait    record.MailboxWait
	Closing record.MailboxClose
	Mailbox string
	WaitID  string
	Data    []byte
}

func decodeWALMailboxOp(src []byte) (decodedWALMailboxOp, error) {
	if len(src) < 3 || src[0] != runWALOpInboxOp || src[1] != walPayloadVersion {
		return decodedWALMailboxOp{}, ErrCorruptFrame
	}
	subOp := src[2]
	off := 3
	nowU, off, err := readUint64(src, off)
	if err != nil {
		return decodedWALMailboxOp{}, err
	}
	id, off, err := readRunID(src, off)
	if err != nil {
		return decodedWALMailboxOp{}, err
	}
	res := decodedWALMailboxOp{
		SubOp: subOp,
		NowMS: int64(nowU),
		ID:    id,
	}
	switch subOp {
	case mailboxSubSaveItem:
		mailbox, nextOff, err := readStr16(src, off)
		if err != nil {
			return decodedWALMailboxOp{}, err
		}
		itemID, nextOff, err := readStr16(src, nextOff)
		if err != nil {
			return decodedWALMailboxOp{}, err
		}
		val, nextOff, err := readBytes32View(src, nextOff)
		if err != nil {
			return decodedWALMailboxOp{}, err
		}
		itemTag, nextOff, err := readStr16(src, nextOff)
		if err != nil {
			return decodedWALMailboxOp{}, err
		}
		maxItems, nextOff, err := readUint64(src, nextOff)
		if err != nil {
			return decodedWALMailboxOp{}, err
		}
		maxStateSize, _, err := readUint64(src, nextOff)
		if err != nil {
			return decodedWALMailboxOp{}, err
		}
		res.Append = record.MailboxAppendReq{
			Mailbox:      mailbox,
			ItemID:       itemID,
			Value:        val,
			ItemTag:      itemTag,
			MaxItems:     int(int64(maxItems)),
			MaxStateSize: int(int64(maxStateSize)),
		}
		return res, nil
	case mailboxSubRecordWait:
		enc, _, err := readBytes32View(src, off)
		if err != nil {
			return decodedWALMailboxOp{}, err
		}
		ist, err := decodeMailboxState(enc)
		if err != nil || len(ist.Waits) != 1 {
			return decodedWALMailboxOp{}, ErrCorruptFrame
		}
		for _, w := range ist.Waits {
			res.Wait = w
		}
		return res, nil
	case mailboxSubTimeoutWait:
		mailbox, nextOff, err := readStr16(src, off)
		if err != nil {
			return decodedWALMailboxOp{}, err
		}
		waitID, nextOff, err := readStr16(src, nextOff)
		if err != nil {
			return decodedWALMailboxOp{}, err
		}
		data, _, err := readBytes32View(src, nextOff)
		if err != nil {
			return decodedWALMailboxOp{}, err
		}
		res.Mailbox = mailbox
		res.WaitID = waitID
		res.Data = data
		return res, nil
	case mailboxSubClose:
		mailbox, nextOff, err := readStr16(src, off)
		if err != nil {
			return decodedWALMailboxOp{}, err
		}
		itemID, _, err := readStr16(src, nextOff)
		if err != nil {
			return decodedWALMailboxOp{}, err
		}
		res.Closing = record.MailboxClose{Mailbox: mailbox, ItemID: itemID}
		return res, nil
	case mailboxSubDeleteWait:
		mailbox, nextOff, err := readStr16(src, off)
		if err != nil {
			return decodedWALMailboxOp{}, err
		}
		waitID, _, err := readStr16(src, nextOff)
		if err != nil {
			return decodedWALMailboxOp{}, err
		}
		res.Mailbox = mailbox
		res.WaitID = waitID
		return res, nil
	default:
		return decodedWALMailboxOp{}, ErrCorruptFrame
	}
}

// --- RecMigrateRun ---

func encodeWALMigrateRun(
	nowMS int64,
	req record.CreateRecordReq,
	metaAux []byte,
	encodedEvents []byte,
	encodedStepInputs []byte,
	idemFlags uint16,
	gen uint32,
) ([]byte, error) {
	flags := idemFlags & hdrFlagHasLiveIdem
	if req.Meta.StartedAtSet {
		flags |= hdrFlagStartedAtSet
	}
	hasQueueRoute := req.Meta.QueueRoutingKey != [16]byte{}
	if hasQueueRoute {
		flags |= hdrFlagHasQueueRoute
	}

	extraRoute := 0
	if hasQueueRoute {
		extraRoute = 16
	}
	buf := make([]byte, 0, 161+extraRoute+len(metaAux)+len(encodedEvents)+len(encodedStepInputs))
	buf = append(buf, runWALOpMigrateRun, walPayloadVersion)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendRunID(buf, req.ID)
	buf = appendUint16(buf, flags)
	buf = append(buf, req.Meta.UserFlags)
	buf = appendUint64(buf, uint64(req.Meta.AuxVersion))
	buf = appendUint64(buf, uint64(int64(req.Meta.EventSize)))
	buf = appendUint64(buf, uint64(int64(req.Meta.StateSize)))
	buf = appendUint64(buf, uint64(int64(req.Meta.StepCount)))
	buf = appendUint64(buf, uint64(req.Meta.MetaSize))
	buf = appendUint64(buf, uint64(req.Meta.StartedAtMS))
	buf = appendUint32(buf, uint32(max(req.EventSize, 0)))

	var err error
	if buf, err = appendBytes32(buf, metaAux); err != nil {
		return nil, err
	}
	if buf, err = appendBytes32(buf, encodedEvents); err != nil {
		return nil, err
	}
	if buf, err = appendBytes32(buf, encodedStepInputs); err != nil {
		return nil, err
	}

	// Items sorted by ID for deterministic WAL bytes.
	sortedItems := make([]record.KeyedBlob, len(req.Items))
	copy(sortedItems, req.Items)
	sort.Slice(sortedItems, func(i, j int) bool { return sortedItems[i].ID < sortedItems[j].ID })
	buf = appendUint32(buf, uint32(len(sortedItems)))
	for _, it := range sortedItems {
		if buf, err = appendString16(buf, it.ID); err != nil {
			return nil, err
		}
		if buf, err = appendBytes32(buf, it.Data); err != nil {
			return nil, err
		}
		if buf, err = appendString16(buf, it.Tag); err != nil {
			return nil, err
		}
	}

	// Order
	buf = appendUint32(buf, uint32(len(req.Order)))
	for _, sid := range req.Order {
		if buf, err = appendString16(buf, sid); err != nil {
			return nil, err
		}
	}

	// Pending
	buf = appendUint32(buf, uint32(len(req.Pending)))
	for _, pid := range req.Pending {
		if buf, err = appendString16(buf, pid); err != nil {
			return nil, err
		}
	}

	// SubRecords sorted by key
	sortedSubs := make([]record.SubRecord, len(req.SubRecords))
	copy(sortedSubs, req.SubRecords)
	sort.Slice(sortedSubs, func(i, j int) bool { return sortedSubs[i].Key < sortedSubs[j].Key })
	buf = appendUint32(buf, uint32(len(sortedSubs)))
	for _, sr := range sortedSubs {
		if buf, err = appendString16(buf, sr.Label); err != nil {
			return nil, err
		}
		if buf, err = appendString16(buf, sr.Key); err != nil {
			return nil, err
		}
		buf = append(buf, sr.Status)
		if len(sr.Meta) > 0 {
			buf = append(buf, 1)
			if buf, err = appendBytes32(buf, sr.Meta); err != nil {
				return nil, err
			}
		} else {
			buf = append(buf, 0)
		}
		if buf, err = appendBytes32(buf, sr.Payload); err != nil {
			return nil, err
		}
	}

	// MailboxWaits (item tags are already carried per item above)
	var encMailbox []byte
	if len(req.MailboxWaits.Waits) > 0 || len(req.MailboxWaits.Closed) > 0 || len(req.MailboxWaits.Answered) > 0 {
		ist := newStoredMailboxState()
		for _, w := range req.MailboxWaits.Waits {
			ist.Waits[w.Mailbox] = cloneMailboxWait(w)
		}
		for _, mb := range req.MailboxWaits.Closed {
			ist.Closed[mb] = "1"
		}
		for _, a := range req.MailboxWaits.Answered {
			ist.Answered[mailboxAnswerKey(a.Mailbox, a.WaitID)] = a
		}
		encMailbox, err = encodeMailboxState(ist)
		if err != nil {
			return nil, err
		}
	}
	if buf, err = appendBytes32(buf, encMailbox); err != nil {
		return nil, err
	}
	buf = appendUint32(buf, gen)
	if hasQueueRoute {
		buf = append(buf, req.Meta.QueueRoutingKey[:]...)
	}
	return buf, nil
}

type decodedWALMigrateRun struct {
	NowMS      int64
	Generation uint32
	Req        record.CreateRecordReq
	Idem       migrateIdem
}

func decodeWALMigrateRun(src []byte) (decodedWALMigrateRun, error) {
	if len(src) < 2 || src[0] != runWALOpMigrateRun || src[1] != walPayloadVersion {
		return decodedWALMigrateRun{}, ErrCorruptFrame
	}
	off := 2
	nowU, off, err := readUint64(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}
	id, off, err := readRunID(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}
	flags, off, err := readUint16(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}
	if len(src)-off < 1 {
		return decodedWALMigrateRun{}, ErrCorruptFrame
	}
	userFlags := src[off]
	off++
	auxVer, off, err := readUint64(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}
	eventSize, off, err := readUint64(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}
	stateSize, off, err := readUint64(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}
	stepCount, off, err := readUint64(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}
	mdSize, off, err := readUint64(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}
	startedAtMS, off, err := readUint64(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}
	reqEventSize, off, err := readUint32(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}

	metaAux, off, err := readBytes32View(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}
	encEvents, off, err := readBytes32View(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}
	encStepInputs, off, err := readBytes32View(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}

	var auxKeys metaAuxKeys
	var metaBody []byte
	if len(metaAux) > 0 {
		if auxKeys, err = extractMetaAuxKeys(metaAux); err != nil {
			return decodedWALMigrateRun{}, err
		}
		if metaBody, err = decodeMetaAuxBody(metaAux); err != nil {
			return decodedWALMigrateRun{}, err
		}
	}

	evts, err := decodeEvents(encEvents)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}
	var itemInputs []record.KeyedBlob
	if len(encStepInputs) > 0 {
		siMap, err := decodeStepInputs(encStepInputs)
		if err != nil {
			return decodedWALMigrateRun{}, err
		}
		keys := make([]string, 0, len(siMap))
		for k := range siMap {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		itemInputs = make([]record.KeyedBlob, 0, len(keys))
		for _, k := range keys {
			itemInputs = append(itemInputs, record.KeyedBlob{
				ID:   k,
				Data: siMap[k],
			})
		}
	}

	nItems, off, err := readUint32(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}
	var items []record.KeyedBlob
	if nItems > 0 {
		if uint64(nItems)*8 > uint64(len(src)-off) {
			return decodedWALMigrateRun{}, ErrCorruptFrame
		}
		items = make([]record.KeyedBlob, 0, nItems)
		for i := uint32(0); i < nItems; i++ {
			k, nextOff, err := readStr16(src, off)
			if err != nil {
				return decodedWALMigrateRun{}, err
			}
			v, nextOff, err := readBytes32View(src, nextOff)
			if err != nil {
				return decodedWALMigrateRun{}, err
			}
			tag, nextOff, err := readStr16(src, nextOff)
			if err != nil {
				return decodedWALMigrateRun{}, err
			}
			off = nextOff
			items = append(items, record.KeyedBlob{
				ID:   k,
				Data: v,
				Tag:  tag,
			})
		}
	}

	nOrder, off, err := readUint32(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}
	var order []string
	if nOrder > 0 {
		if uint64(nOrder)*2 > uint64(len(src)-off) {
			return decodedWALMigrateRun{}, ErrCorruptFrame
		}
		order = make([]string, 0, nOrder)
		for i := uint32(0); i < nOrder; i++ {
			s, nextOff, err := readStr16(src, off)
			if err != nil {
				return decodedWALMigrateRun{}, err
			}
			off = nextOff
			order = append(order, s)
		}
	}

	nPend, off, err := readUint32(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}
	var pending []string
	if nPend > 0 {
		if uint64(nPend)*2 > uint64(len(src)-off) {
			return decodedWALMigrateRun{}, ErrCorruptFrame
		}
		pending = make([]string, 0, nPend)
		for i := uint32(0); i < nPend; i++ {
			s, nextOff, err := readStr16(src, off)
			if err != nil {
				return decodedWALMigrateRun{}, err
			}
			off = nextOff
			pending = append(pending, s)
		}
	}

	nSubs, off, err := readUint32(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}
	var subRecords []record.SubRecord
	if nSubs > 0 {
		if uint64(nSubs)*10 > uint64(len(src)-off) {
			return decodedWALMigrateRun{}, ErrCorruptFrame
		}
		subRecords = make([]record.SubRecord, 0, nSubs)
		for i := uint32(0); i < nSubs; i++ {
			label, nextOff, err := readStr16(src, off)
			if err != nil {
				return decodedWALMigrateRun{}, err
			}
			key, nextOff, err := readStr16(src, nextOff)
			if err != nil {
				return decodedWALMigrateRun{}, err
			}
			if len(src)-nextOff < 2 {
				return decodedWALMigrateRun{}, ErrCorruptFrame
			}
			status := src[nextOff]
			nextOff++
			hasMeta := src[nextOff] != 0
			nextOff++
			var meta []byte
			if hasMeta {
				m, n2, err := readBytes32View(src, nextOff)
				if err != nil {
					return decodedWALMigrateRun{}, err
				}
				meta = m
				nextOff = n2
			}
			payload, nextOff, err := readBytes32View(src, nextOff)
			if err != nil {
				return decodedWALMigrateRun{}, err
			}
			off = nextOff
			subRecords = append(subRecords, record.SubRecord{
				Key:     key,
				Label:   label,
				Status:  status,
				Meta:    meta,
				Payload: payload,
			})
		}
	}

	encMailbox, off, err := readBytes32View(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}
	var mailboxWaits record.MailboxWaitSet
	if len(encMailbox) > 0 {
		ist, err := decodeMailboxState(encMailbox)
		if err != nil {
			return decodedWALMigrateRun{}, err
		}
		mailboxWaits = storedMailboxToWaitSet(ist)
	}
	var gen uint32
	if len(src)-off >= 4 {
		gen, off, err = readUint32(src, off)
		if err != nil {
			return decodedWALMigrateRun{}, err
		}
	}
	var queueRoutingKey [16]byte
	if flags&hdrFlagHasQueueRoute != 0 {
		if len(src)-off < 16 {
			return decodedWALMigrateRun{}, ErrCorruptFrame
		}
		copy(queueRoutingKey[:], src[off:off+16])
		off += 16
	}

	return decodedWALMigrateRun{
		NowMS:      int64(nowU),
		Generation: gen,
		Idem: migrateIdem{
			prevKeys:    auxKeys.PrevKeys,
			hasLive:     flags&hdrFlagHasLiveIdem != 0,
			expiresAtMS: auxKeys.IdemExpiresAtMS,
		},
		Req: record.CreateRecordReq{
			ID: id,
			Meta: record.RecordMeta{
				ID:              id,
				Body:            metaBody,
				MetaSize:        int64(mdSize),
				AuxVersion:      int64(auxVer),
				UserFlags:       userFlags,
				StartedAtSet:    flags&hdrFlagStartedAtSet != 0,
				StartedAtMS:     int64(startedAtMS),
				EventSize:       int(int64(eventSize)),
				StateSize:       int(int64(stateSize)),
				StepCount:       int(int64(stepCount)),
				QueueRoutingKey: queueRoutingKey,
			},
			Events:       evts,
			EventSize:    int(reqEventSize),
			Items:        items,
			ItemInputs:   itemInputs,
			Order:        order,
			Pending:      pending,
			SubRecords:   subRecords,
			MailboxWaits: mailboxWaits,
			Keys: record.RecordKeys{
				LocalKeys: auxKeys.LocalKeys,
				GlobalKey: auxKeys.GlobalKey,
			},
			ReplaceIfExists: true,
		},
	}, nil
}

// --- Engine WAL Integration & Public API ---

func (e *Engine) recordFirstUnflushedLSNLocked(sp *indexSprig, slot uint32, ent *RunIndexEntry, lsn uint64, hint uint32) {
	if lsn == 0 {
		return
	}
	headChunk := e.slotHeadChunkLocked(ent, hint)
	if headChunk == nil {
		return
	}
	if hotHeadFirstUnflushedLSN(headChunk) == 0 {
		setHotHeadFirstUnflushedLSN(headChunk, lsn)
	}
	if lsn > hotHeadLastMutLSN(headChunk) {
		setHotHeadLastMutLSN(headChunk, lsn)
	}
}

// DurableLSN returns the highest LSN guaranteed Fdatasync'd to the WAL for this
// shard (or 0 if no WAL is configured).
func (e *Engine) DurableLSN() uint64 {
	if e.closed.Load() || e.rt == nil || !e.rt.HasWAL() {
		return 0
	}
	return e.rt.DurableLSN()
}

// CheckpointLSN computes the minimum FirstUnflushedLSN across all live hot,
// hot-delta, and flushing runs as well as any unpersisted cold-delete
// tombstones. If all runs are cold-flushed and no cold deletes are pending, it
// returns the shard's safe ceiling + 1 so all sealed WAL segments may be reclaimed.
func (e *Engine) CheckpointLSN() uint64 {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() || !e.hasWAL() {
		return 0
	}
	return e.checkpointLSNUnlocked()
}

func (e *Engine) checkpointLSNUnlocked() uint64 {
	if !e.hasWAL() {
		return 0
	}
	snapshotLSN := e.rt.DurableLSN()
	if applied := e.rt.AppliedLSN(); applied < snapshotLSN {
		snapshotLSN = applied
	}
	if e.applyingBatch.Load() > 0 {
		if base := e.applyBatchBaseLSN.Load(); base < snapshotLSN {
			snapshotLSN = base
		}
	}
	if e.rt.CommitTracking() {
		if committed := e.rt.CommittedLSN(); committed < snapshotLSN {
			snapshotLSN = committed
		}
	}
	return e.checkpointLSNWithCapLocked(snapshotLSN)
}

func (e *Engine) checkpointLSNWithCapLocked(snapshotLSN uint64) uint64 {
	if e.applyingBatch.Load() > 0 {
		if base := e.applyBatchBaseLSN.Load(); base < snapshotLSN {
			snapshotLSN = base
		}
	}
	minLSN := snapshotLSN + 1
	if snapshotLSN == math.MaxUint64 {
		minLSN = math.MaxUint64
	}

	spPtr := e.index.sprigs.Load()
	if spPtr != nil {
		sprigs := *spPtr
		for i := range sprigs {
			sp := &sprigs[i]
			sp.mu.RLock()
			for slot := range sp.hotSlots {
				if int(slot) >= len(sp.entries) {
					continue
				}
				ent := &sp.entries[slot]
				tier := ent.TierState()
				if tier == TierHot || tier == TierColdWithHotDelta || tier == TierFlushing {
					if lsn := e.slotFirstUnflushedLSNLocked(sp, slot, ent, uint32(i)); lsn > 0 && lsn < minLSN {
						minLSN = lsn
					}
				}
			}
			for slot, tm := range sp.tombMeta {
				if int(slot) >= len(sp.entries) {
					continue
				}
				ent := &sp.entries[slot]
				if ent.TierState() != TierTombstone {
					continue
				}
				if ent.ColdTombState() == coldTombPending && tm.DeleteLSN > 0 && tm.DeleteLSN < minLSN {
					minLSN = tm.DeleteLSN
				}
				// a truncate can still remove a Delete record above
				// snapshotLSN.  the WAL from FirstUnflushedLSN then
				// rebuilds the run's committed hot state.
				if tm.DeleteLSN > snapshotLSN && tm.FirstUnflushedLSN > 0 && tm.FirstUnflushedLSN < minLSN {
					minLSN = tm.FirstUnflushedLSN
				}
			}
			sp.mu.RUnlock()
		}
	}

	e.tombMu.Lock()
	for _, dels := range e.unpersistedColdDeletes {
		for _, del := range dels {
			if del.lsn > 0 && del.lsn < minLSN {
				minLSN = del.lsn
			}
		}
	}
	e.tombMu.Unlock()

	return minLSN
}

// FlushWAL forces an immediate Fdatasync of all pending buffered WAL records.
func (e *Engine) FlushWAL() error {
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if e.rt == nil {
		return nil
	}
	return mapRunShardErr(e.rt.FlushWAL())
}

// ReclaimWAL deletes obsolete sealed WAL segments older than CheckpointLSN
// while retaining at least keepReplayBytes of the newest sealed segments.
func (e *Engine) ReclaimWAL(keepReplayBytes int64) (int, error) {
	if e.closed.Load() {
		return 0, ErrEngineClosed
	}
	if e.rt == nil {
		return 0, nil
	}
	ctx := e.closeCtx
	if ctx == nil {
		ctx = context.Background()
	}
	e.drainCommittedOverlayBestEffort(ctx)
	prevCkpt := e.rt.CheckpointLSN()
	prevFloor := e.rt.ReclaimFloor()
	n, err := e.rt.ReclaimWALWithKeepReplay(ctx, keepReplayBytes)
	if err == nil && e.onWALCheckpointAdvance != nil && (e.rt.CheckpointLSN() > prevCkpt || e.rt.ReclaimFloor() > prevFloor) {
		e.onWALCheckpointAdvance()
	}
	return n, mapRunShardErr(err)
}

// ReclaimWALContext runs one context-aware WAL checkpoint and floor publication
// pass through shard.Runtime (used by node-level O(dirty) shared WAL reclaim).
func (e *Engine) ReclaimWALContext(ctx context.Context) error {
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if e.rt == nil {
		return nil
	}
	e.drainCommittedOverlayBestEffort(ctx)
	return mapRunShardErr(e.rt.ReclaimWAL(ctx))
}

// minSnapPinWALFloor returns the lowest WAL LSN that must be retained for any
// active snapshot pin (min(pin.snapLSN)+1, including LSN 1 when snapLSN == 0),
// or 0 when no snapshot pin is active.
func (e *Engine) minSnapPinWALFloor() uint64 {
	e.snapPinMu.Lock()
	defer e.snapPinMu.Unlock()
	var minFloor uint64
	for _, pin := range e.snapPins {
		if pin == nil || pin.released {
			continue
		}
		floor := pin.snapLSN + 1
		if pin.snapLSN == math.MaxUint64 {
			floor = math.MaxUint64
		}
		if minFloor == 0 || floor < minFloor {
			minFloor = floor
		}
	}
	return minFloor
}

// AppendTermBarrier writes a durable RecTermBarrier that starts term on the
// engine's WAL shard directly after its last record.
func (e *Engine) AppendTermBarrier(term uint64) (uint64, error) {
	if e.closed.Load() {
		return 0, ErrEngineClosed
	}
	if e.rt == nil {
		return 0, ErrEngineClosed
	}
	lsn, err := e.rt.AppendTermBarrier(term)
	return lsn, mapRunShardErr(err)
}

// SetWALDelay live-updates T_wal atomically. Negative durations clamp to 0.
// When switching to T_wal == 0, any previously buffered WAL records are flushed
// immediately so DurableLSN catches up before subsequent operations.
func (e *Engine) SetWALDelay(d time.Duration) {
	if d < 0 {
		d = 0
	}
	e.walDelayNS.Store(int64(d))
	if e.closed.Load() || e.rt == nil {
		return
	}
	e.rt.SetWALDelay(d)
}

// WALDelay returns the currently configured T_wal group-commit delay.
func (e *Engine) WALDelay() time.Duration {
	if e.hasWAL() {
		return e.rt.WALDelay()
	}
	return time.Duration(e.walDelayNS.Load())
}

// WALStats returns a point-in-time snapshot of WAL metrics (zero value if no
// WAL is configured).
func (e *Engine) WALStats() wal.Stats {
	if e.closed.Load() || e.rt == nil {
		return wal.Stats{}
	}
	return e.rt.WALStats()
}

// --- Authoritative Cold Recovery (invoked by runShardAdapter & RebuildFromWAL) ---

func (e *Engine) recoverFromCold() (map[ulid.ULID]uint64, bool, error) {
	var (
		hasWAL    = e.hasWAL()
		walDur    uint64
		walMinLSN uint64
	)
	if hasWAL {
		walDur = e.rt.DurableLSN()
		walMinLSN = e.rt.WALMinRetainedLSN()
	}
	flushed, hasTombs, _, err := e.recoverFromColdFiltered(hasWAL, walDur, walMinLSN)
	return flushed, hasTombs, err
}

func (e *Engine) recoverFromColdFiltered(
	trackDedup bool,
	walDur uint64,
	walMinLSN uint64,
) (map[ulid.ULID]uint64, bool, cold.RecoverStats, error) {
	return e.recoverFromColdWithFn(trackDedup, walDur, walMinLSN, e.cold.RecoverInto)
}

func (e *Engine) recoverFromColdFilteredForInstall(
	trackDedup bool,
	walDur uint64,
	walMinLSN uint64,
) (map[ulid.ULID]uint64, bool, cold.RecoverStats, error) {
	return e.recoverFromColdWithFn(trackDedup, walDur, walMinLSN, e.cold.RecoverInstalledSnapshotInto)
}

func (e *Engine) recoverFromColdWithFn(
	trackDedup bool,
	walDur uint64,
	walMinLSN uint64,
	recoverInto func(onLive func(cold.RecoveredRun) error, onTomb func(ulid.ULID, uint32) error) (cold.RecoverStats, error),
) (map[ulid.ULID]uint64, bool, cold.RecoverStats, error) {
	var (
		coldFlushedLSN    map[ulid.ULID]uint64
		legacyRuns        []cold.RecoveredRun
		hasColdTombstones bool
	)
	spPtr := e.index.sprigs.Load()

	insertRecovered := func(rr cold.RecoveredRun, sum *coldSummary) error {
		sp, bi, ok := e.index.tryLockSprig(rr.RunID)
		if !ok {
			return ErrEngineClosed
		}
		slot, deltaBytes, overdraftBytes, err := sp.allocSlotLockedWithOverdraft(0, e.index.tombstoneTTLSec, true)
		if err != nil {
			sp.mu.Unlock()
			return err
		}
		gen := rr.Generation
		if gen == 0 {
			gen = 1
		}
		ent := sp.insertNewLocked(bi, slot, makeRunIndexEntry(rr.RunID, uint64(rr.Loc), gen, TierCold, sum.hasInbox))
		sp.setColdVerOverrideLocked(slot, ent, gen)
		sp.liveCount.Store(sp.liveCount.Load() + 1)
		sp.mu.Unlock()
		if overdraftBytes > 0 {
			e.index.budget.warnReplayOverdraft(e.logger, e.clock.MonoNow(), "cold_recovery", e.shardID, deltaBytes, overdraftBytes)
		}
		if sum.flushedLSN > 0 {
			advanceAtomicMax(&e.coldMaxFlushedLSN, sum.flushedLSN)
			// Only retain coldFlushedLSN entries that could overlap a retained
			// WAL record during replay (>= walMinLSN) or survive catchup dedup
			// (> walDur). Historical cold runs strictly below both bounds can
			// never match any replayed or catchup WAL record, avoiding an O(runs)
			// Go-heap map allocation during startup recovery.
			if trackDedup && ((walMinLSN > 0 && sum.flushedLSN >= walMinLSN) || sum.flushedLSN > walDur) {
				if coldFlushedLSN == nil {
					coldFlushedLSN = make(map[ulid.ULID]uint64)
				}
				coldFlushedLSN[rr.RunID] = sum.flushedLSN
			}
		}
		return nil
	}

	// Stream recovered live runs directly into RunIndex without allocating an
	// intermediate map[ulid.ULID]cold.RecoveredRun or staging slice. Only legacy
	// blocks lacking a valid footer summary are deferred to one ReadMetadataBatch.
	stats, err := recoverInto(
		func(rr cold.RecoveredRun) error {
			sum, ok := decodeColdSummary(&rr.Summary)
			if !ok {
				legacyRuns = append(legacyRuns, rr)
				return nil
			}
			return insertRecovered(rr, &sum)
		},
		func(runID ulid.ULID, _ uint32) error {
			// Track recovered cold tombstones WITHOUT inserting them into RunIndex
			// slots so reopening with the exact same WithMaxRuns never hits
			// ErrIndexFull even after millions of historical cold deletes.
			hasColdTombstones = true
			if spPtr != nil {
				sprigs := *spPtr
				si := e.index.SprigFor(runID)
				sprigs[si].earlyTombEvicted.Store(true)
			}
			return nil
		},
	)
	if err != nil {
		return nil, false, stats, err
	}

	if len(legacyRuns) > 0 {
		locs := make([]cold.ColdLoc, len(legacyRuns))
		for i, rr := range legacyRuns {
			locs[i] = rr.Loc
		}
		rawMetas, err := e.cold.ReadMetadataBatch(locs)
		if err != nil {
			return nil, false, stats, fmt.Errorf("read cold metadata batch (%d runs): %w", len(locs), err)
		}
		if len(rawMetas) != len(locs) {
			return nil, false, stats, fmt.Errorf("read cold metadata batch: got %d entries, want %d", len(rawMetas), len(locs))
		}
		for i, rr := range legacyRuns {
			if rawMetas[i] == nil {
				return nil, false, stats, fmt.Errorf("read cold metadata for %s: nil metadata", rr.RunID)
			}
			cm, err := decodeColdMetaBytes(rawMetas[i].MetaBytes)
			if err != nil {
				return nil, false, stats, fmt.Errorf("decode cold metadata for %s: %w", rr.RunID, err)
			}
			sum := newColdSummary(cm)
			if err := insertRecovered(rr, &sum); err != nil {
				return nil, false, stats, err
			}
		}
		e.recovery.coldMetaReads += len(legacyRuns)
	}

	return coldFlushedLSN, hasColdTombstones, stats, nil
}
