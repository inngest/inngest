package engine

import (
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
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
	buf := make([]byte, 0, 96+len(metaAux)+len(encodedEvents)+len(encodedStepInputs))
	buf = append(buf, walPayloadVersion)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendRunID(buf, id)
	buf = appendUint16(buf, hdr.Flags)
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
	return buf, nil
}

type decodedWALCreateRun struct {
	NowMS           int64
	Generation      uint32
	IdemExpiresAtMS int64
	Req             record.CreateRecordReq
}

func decodeWALCreateRun(src []byte) (decodedWALCreateRun, error) {
	if len(src) < 1 || src[0] != walPayloadVersion {
		return decodedWALCreateRun{}, ErrCorruptFrame
	}
	off := 1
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
		gen, _, err = readUint32(src, off)
		if err != nil {
			return decodedWALCreateRun{}, err
		}
	}

	return decodedWALCreateRun{
		NowMS:           int64(nowU),
		Generation:      gen,
		IdemExpiresAtMS: auxKeys.IdemExpiresAtMS,
		Req: record.CreateRecordReq{
			ID: id,
			Meta: record.RecordMeta{
				ID:           id,
				Body:         metaBody,
				MetaSize:     int64(mdSize),
				AuxVersion:   int64(auxVer),
				UserFlags:    userFlags,
				StartedAtSet: flags&hdrFlagStartedAtSet != 0,
				StartedAtMS:  int64(startedAtMS),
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
	buf := make([]byte, 0, 48+len(stepID)+len(data)+len(itemTag))
	buf = append(buf, walPayloadVersion)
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
	if len(src) < 1 || src[0] != walPayloadVersion {
		return decodedWALSaveStep{}, ErrCorruptFrame
	}
	off := 1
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
	buf := make([]byte, 0, 32+len(pending)*16)
	buf = append(buf, walPayloadVersion)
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
	if len(src) < 1 || src[0] != walPayloadVersion {
		return decodedWALSavePending{}, ErrCorruptFrame
	}
	off := 1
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
	buf := make([]byte, 0, 48+len(patch.Body))
	buf = append(buf, walPayloadVersion)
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
	if len(src) < 1 || src[0] != walPayloadVersion {
		return decodedWALUpdateMeta{}, ErrCorruptFrame
	}
	off := 1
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
	buf := make([]byte, 0, 33)
	buf = append(buf, walPayloadVersion)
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
	if len(src) < 1 || src[0] != walPayloadVersion {
		return decodedWALIncrementMetaSize{}, ErrCorruptFrame
	}
	off := 1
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
	buf := make([]byte, 0, 48+len(tombs)*walDeleteTombSize+4+len(globalKey.Namespace)+len(globalKey.Key)+8+2+len(prevGlobalKeys)*48)
	buf = append(buf, walPayloadVersion)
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
	if len(src) < 1 || src[0] != walPayloadVersion {
		return decodedWALDeleteRun{}, ErrCorruptFrame
	}
	off := 1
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
	buf := make([]byte, 0, 84+len(r.Label)+len(r.Key)+len(r.Payload)+len(r.Meta))
	buf = append(buf, walPayloadVersion, subRecSubPut)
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
	buf := make([]byte, 0, 38+len(key))
	buf = append(buf, walPayloadVersion, subRecSubSetStatus)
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
	if len(src) < 2 || src[0] != walPayloadVersion {
		return decodedWALSubRecordOp{}, ErrCorruptFrame
	}
	subOp := src[1]
	off := 2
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
	buf := make([]byte, 0, 66+len(req.Mailbox)+len(req.ItemID)+len(req.Value)+len(req.ItemTag))
	buf = append(buf, walPayloadVersion, mailboxSubSaveItem)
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
	buf := make([]byte, 0, 32+len(enc))
	buf = append(buf, walPayloadVersion, mailboxSubRecordWait)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendRunID(buf, id)
	if buf, err = appendBytes32(buf, enc); err != nil {
		return nil, err
	}
	return buf, nil
}

func encodeWALTimeoutMailboxWait(nowMS int64, id ulid.ULID, mailbox, waitID string, data []byte) ([]byte, error) {
	buf := make([]byte, 0, 44+len(mailbox)+len(waitID)+len(data))
	buf = append(buf, walPayloadVersion, mailboxSubTimeoutWait)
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
	buf := make([]byte, 0, 36+len(closing.Mailbox)+len(closing.ItemID))
	buf = append(buf, walPayloadVersion, mailboxSubClose)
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
	buf := make([]byte, 0, 36+len(mailbox)+len(waitID))
	buf = append(buf, walPayloadVersion, mailboxSubDeleteWait)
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
	if len(src) < 2 || src[0] != walPayloadVersion {
		return decodedWALMailboxOp{}, ErrCorruptFrame
	}
	subOp := src[1]
	off := 2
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

	buf := make([]byte, 0, 160+len(metaAux)+len(encodedEvents)+len(encodedStepInputs))
	buf = append(buf, walPayloadVersion)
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
	return buf, nil
}

type decodedWALMigrateRun struct {
	NowMS      int64
	Generation uint32
	Req        record.CreateRecordReq
	Idem       migrateIdem
}

func decodeWALMigrateRun(src []byte) (decodedWALMigrateRun, error) {
	if len(src) < 1 || src[0] != walPayloadVersion {
		return decodedWALMigrateRun{}, ErrCorruptFrame
	}
	off := 1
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
		gen, _, err = readUint32(src, off)
		if err != nil {
			return decodedWALMigrateRun{}, err
		}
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
				ID:           id,
				Body:         metaBody,
				MetaSize:     int64(mdSize),
				AuxVersion:   int64(auxVer),
				UserFlags:    userFlags,
				StartedAtSet: flags&hdrFlagStartedAtSet != 0,
				StartedAtMS:  int64(startedAtMS),
				EventSize:    int(int64(eventSize)),
				StateSize:    int(int64(stateSize)),
				StepCount:    int(int64(stepCount)),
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

// recordInFlightLSNLocked raises the slot's InFlightLSN to lsn.  WAL replay
// and follower apply set it too.  after a restart, a read of a run with a
// replayed record above the commit point then waits until that record commits.
func (e *Engine) recordInFlightLSNLocked(_ *replayCtx, sp *indexSprig, slot uint32, ent *RunIndexEntry, lsn uint64, hint uint32) {
	if lsn == 0 {
		return
	}
	if ent.TierState() == TierTombstone {
		tm := sp.tombMetaLocked(slot)
		if lsn > tm.InFlightLSN {
			tm.InFlightLSN = lsn
			sp.setTombMetaLocked(slot, tm)
		}
		return
	}
	if headChunk := e.slotHeadChunkLocked(ent, hint); headChunk != nil {
		if lsn > hotHeadInFlightLSN(headChunk) {
			setHotHeadInFlightLSN(headChunk, lsn)
		}
	}
}

// DurableLSN returns the highest LSN guaranteed Fdatasync'd to the WAL for this
// shard (or 0 if no WAL is configured).
func (e *Engine) DurableLSN() uint64 {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() || e.wal == nil {
		return 0
	}
	if e.wal.PerShardLSN() {
		return e.wal.ShardDurableLSN(e.shardID)
	}
	return e.wal.DurableLSN()
}

// CheckpointLSN computes the minimum FirstUnflushedLSN across all live hot,
// hot-delta, and flushing runs as well as any unpersisted cold-delete
// tombstones. If all runs are cold-flushed and no cold deletes are pending, it
// returns the shard's LastLSN + 1 so all sealed WAL segments may be reclaimed.
func (e *Engine) CheckpointLSN() uint64 {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() || e.wal == nil {
		return 0
	}
	return e.checkpointLSNUnlocked()
}

func (e *Engine) checkpointLSNUnlocked() uint64 {
	if e.wal == nil {
		return 0
	}
	// Capture snapshotLSN BEFORE scanning any sprig or tombMu so concurrent
	// writes landing after a sprig is scanned can never have their LSN reclaimed.
	// Always cap at appliedLSN (and the pre-batch baseline while ApplyReplicated
	// is in progress) so checkpoints never advance past WAL records that are
	// durable on disk but not yet applied to in-memory state. Also cap at
	// committedLSN when commit tracking is active.
	snapshotLSN := e.shardDurableLSN()
	if applied := e.appliedLSN.Load(); applied < snapshotLSN {
		snapshotLSN = applied
	}
	if e.applyingBatch.Load() > 0 {
		if base := e.applyBatchBaseLSN.Load(); base < snapshotLSN {
			snapshotLSN = base
		}
	}
	if e.commitTrackingEnabled.Load() {
		if committed := e.committedLSN.Load(); committed < snapshotLSN {
			snapshotLSN = committed
		}
	}
	pMin := e.pendingMinLSN.Load()
	if pMin > 0 {
		if capLSN := pMin - 1; capLSN < snapshotLSN {
			snapshotLSN = capLSN
		}
	}
	minLSN := snapshotLSN + 1
	if pMin > 0 {
		if capLSN := pMin - 1; capLSN < minLSN {
			minLSN = capLSN
		}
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
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if e.wal == nil {
		return nil
	}
	return e.wal.Flush()
}

// ReclaimWAL deletes obsolete sealed WAL segments older than CheckpointLSN
// while retaining at least keepReplayBytes of the newest sealed segments.
//
// Any buffered cold-delete tombstones are flushed to the cold store first so
// reclaiming a WAL segment containing RecDeleteRun can never allow a deleted
// cold run to resurrect on crash recovery. The cutoff is then persisted via
// wal.WriteCheckpointsGuarded (or NodeWALCoordinator.UpdateCheckpointGuarded)
// so recovery replays from that LSN even when keepReplayBytes retains older
// segments for followers.
func (e *Engine) ReclaimWAL(keepReplayBytes int64) (int, error) {
	if e.needsCatchup.Load() {
		if e.walCoord != nil {
			e.lifecycleMu.RLock(0)
			if !e.closed.Load() && e.needsCatchup.Load() {
				e.releaseSharedWALForCatchup()
			}
			e.lifecycleMu.RUnlock(0)
		}
		return 0, nil
	}
	if e.persistencePaused() || e.fenced.Load() {
		return 0, nil
	}
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return 0, ErrEngineClosed
	}
	if e.wal == nil || e.persistencePaused() || e.fenced.Load() {
		return 0, nil
	}
	e.reclaimMu.Lock()
	defer e.reclaimMu.Unlock()
	if e.persistencePaused() || e.fenced.Load() {
		return 0, nil
	}

	if e.cold != nil && !e.cold.Halted() && e.hasUnpersistedColdDeletes() {
		if err := e.flushColdTombstonesUnlocked(true); err != nil {
			return 0, err
		}
	}
	if e.persistencePaused() || e.fenced.Load() {
		return 0, nil
	}

	// Snapshot per-shard reset generations BEFORE computing reclaimCutoff so
	// any concurrent RecShardReset or RecShardTruncate invalidates this
	// pass's checkpoint write and segment reclamation.
	walResetGen := e.wal.ShardResetGen(e.shardID)
	var coordResetGen uint64
	if e.walCoord != nil {
		coordResetGen = e.walCoord.ShardResetGen(e.shardID)
	}

	st := e.wal.Stats()
	if st.SealedSegments == 0 && e.walCoord == nil {
		return 0, nil
	}
	reclaimCutoff := e.checkpointLSNUnlocked()
	if e.wal.PerShardLSN() {
		if e.walCoord == nil {
			sealedMax := e.wal.ShardSealedMaxLSN(e.shardID)
			if sealedMax < math.MaxUint64 {
				if maxCutoff := sealedMax + 1; reclaimCutoff > maxCutoff {
					reclaimCutoff = maxCutoff
				}
			}
		} else {
			shardDur := e.wal.ShardDurableLSN(e.shardID)
			if shardDur < math.MaxUint64 {
				if maxCutoff := shardDur + 1; reclaimCutoff > maxCutoff {
					reclaimCutoff = maxCutoff
				}
			}
		}
	} else if st.SealedMaxLSN < math.MaxUint64 {
		if maxCutoff := st.SealedMaxLSN + 1; reclaimCutoff > maxCutoff {
			reclaimCutoff = maxCutoff
		}
	}
	if reclaimCutoff == 0 {
		return 0, nil
	}
	if pinFloor := e.minSnapPinWALFloor(); pinFloor > 0 && pinFloor < reclaimCutoff {
		reclaimCutoff = pinFloor
	}
	if e.fenced.Load() || e.persistencePaused() || e.wal.ShardResetGen(e.shardID) != walResetGen {
		return 0, nil
	}
	if e.walCoord != nil {
		e.walCoord.UpdateCheckpointGuarded(e.shardID, reclaimCutoff, coordResetGen)
		return 0, nil
	}
	expectedGens := map[uint32]uint64{e.shardID: walResetGen}
	if err := e.wal.WriteCheckpointsGuarded(
		map[uint32]uint64{e.shardID: reclaimCutoff},
		expectedGens,
		func(_ uint32, lsn uint64) (uint64, bool) {
			if e.fenced.Load() || e.persistencePaused() {
				return 0, false
			}
			if pinFloor := e.minSnapPinWALFloor(); pinFloor > 0 && pinFloor < lsn {
				lsn = pinFloor
			}
			return lsn, true
		},
	); err != nil {
		return 0, err
	}
	if e.fenced.Load() || e.persistencePaused() || e.wal.ShardResetGen(e.shardID) != walResetGen {
		return 0, nil
	}
	return e.wal.ReclaimGuarded(func(shardID uint32) uint64 {
		if shardID == e.shardID {
			if e.fenced.Load() || e.persistencePaused() {
				return 0
			}
			cutoff := reclaimCutoff
			if pinFloor := e.minSnapPinWALFloor(); pinFloor > 0 && pinFloor < cutoff {
				cutoff = pinFloor
			}
			return cutoff
		}
		return math.MaxUint64
	}, keepReplayBytes, expectedGens)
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
// engine's WAL shard directly after its last record.  the engine writes every
// later record at term.  term must be above the last term of the shard.
func (e *Engine) AppendTermBarrier(term uint64) (uint64, error) {
	// no other call writes to the WAL until the barrier is in.  a record
	// written between the read of the shard state and the barrier makes the
	// WAL reject the barrier.
	e.lifecycleMu.LockAll()
	defer e.lifecycleMu.UnlockAll()
	if e.closed.Load() {
		return 0, ErrEngineClosed
	}
	if e.wal == nil {
		e.term.Store(term)
		return 0, nil
	}
	if err := e.wal.Flush(); err != nil {
		return 0, err
	}
	prev, _ := e.wal.ShardState(e.shardID)
	lsn, err := e.wal.AppendTermBarrier(e.shardID, term, prev.LastTerm, prev.DurableLSN)
	if err != nil {
		return 0, err
	}
	e.term.Store(term)
	applyTarget := lsn
	if pMin := e.pendingMinLSN.Load(); pMin > 0 {
		if capLSN := pMin - 1; applyTarget > capLSN {
			applyTarget = capLSN
		}
	}
	e.advanceAppliedLSN(applyTarget)
	return lsn, nil
}

// SetWALDelay live-updates T_wal atomically. Negative durations clamp to 0.
// When switching to T_wal == 0, any previously buffered WAL records are flushed
// immediately so DurableLSN catches up before subsequent operations.
func (e *Engine) SetWALDelay(d time.Duration) {
	if d < 0 {
		d = 0
	}
	e.walDelayNS.Store(int64(d))
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() || e.wal == nil {
		return
	}
	e.wal.SetWALDelay(d)
	if d == 0 {
		_ = e.wal.Flush()
	}
}

// WALDelay returns the currently configured T_wal group-commit delay.
func (e *Engine) WALDelay() time.Duration {
	if e.wal != nil {
		return e.wal.WALDelay()
	}
	return time.Duration(e.walDelayNS.Load())
}

// WALStats returns a point-in-time snapshot of WAL metrics (zero value if no
// WAL is configured).
func (e *Engine) WALStats() wal.Stats {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() || e.wal == nil {
		return wal.Stats{}
	}
	return e.wal.Stats()
}

// --- Authoritative Cold + WAL Recovery (called once during New) ---

func (e *Engine) recoverFromDisk() error {
	// with the install.inprogress marker, each open deletes the cold blocks,
	// resets the shard WAL to LSN 0 and reports NeedsCatchup.
	// only ResetFromColdSnapshot removes the marker.  if an open removes it, a
	// second restart before the catchup reports an empty replica as electable.
	inProgress, err := e.hasInstallMarker()
	if err != nil {
		return fmt.Errorf("engine: check install marker: %w", err)
	}
	if inProgress {
		if e.cold != nil {
			if err := e.cold.Wipe(); err != nil {
				return fmt.Errorf("engine: wipe partial cold snapshot: %w", err)
			}
		}
		if e.walCoord != nil {
			e.walCoord.ResetShardCheckpoint(e.shardID, 0)
		}
		if e.wal != nil {
			if err := e.wal.AppendShardReset(e.shardID, 0, 0, 0); err != nil {
				return fmt.Errorf("engine: reset shard wal after interrupted install: %w", err)
			}
		}
		e.term.Store(0)
		e.committedLSN.Store(0)
		e.appliedLSN.Store(0)
		e.fenced.Store(true)
		e.needsCatchup.Store(true)
		e.releaseSharedWALForCatchup()
		return nil
	}

	var coldFlushedLSN map[ulid.ULID]uint64
	var hasColdTombstones bool
	if e.cold != nil {
		var err error
		coldFlushedLSN, hasColdTombstones, err = e.recoverFromCold()
		if err != nil {
			return fmt.Errorf("engine: cold recovery: %w", err)
		}
	}
	// with commit tracking a cold block contains only records that were in the
	// WAL, so cold blocks with no WAL state for the shard, or a WAL state at
	// LSN 0, mean the WAL was lost or reset.  a FileStore cannot move the cold
	// directory, so the install marker path deletes it and the replica needs a
	// full catchup.
	flsn := e.coldMaxFlushedLSN.Load()
	var coldBlocks int64
	if e.cold != nil {
		coldBlocks = e.cold.Stats().AllocatedColdBlocks
	}
	if (flsn > 0 || coldBlocks > 0 || hasColdTombstones) && e.wal != nil && e.commitTrackingEnabled.Load() {
		if st, ok := e.wal.ShardState(e.shardID); !ok || st.DurableLSN == 0 {
			slog.Error("statestore: local data ahead of the WAL is deleted", "cause", "wal_lost_or_damaged", "fork", false,
				"shard_id", e.shardID, "snapshot_lsn", flsn, "wal_durable_lsn", 0, "cold_blocks", coldBlocks)
			if err := e.writeInstallMarker(); err != nil {
				return err
			}
			if err := e.resetInMemoryStateAllLocked(); err != nil {
				return err
			}
			e.coldMaxFlushedLSN.Store(0)
			return e.recoverFromDisk()
		}
	}
	if e.wal != nil {
		if err := e.replayFromWAL(coldFlushedLSN); err != nil {
			return fmt.Errorf("engine: wal replay: %w", err)
		}
	}

	// Retain cold-flushed LSNs above the shard's current durable WAL LSN so a
	// follower that restarts after ResetFromColdSnapshot before replaying
	// post-snapshot WAL records never double-applies non-idempotent mutations
	// already captured in cold blocks.
	e.retainCatchupColdDedup(e.shardDurableLSN(), coldFlushedLSN)
	return nil
}

func (e *Engine) recoverFromCold() (map[ulid.ULID]uint64, bool, error) {
	var (
		hasWAL    = e.wal != nil
		walDur    uint64
		walMinLSN uint64
	)
	if hasWAL {
		walDur = e.shardDurableLSN()
		walMinLSN = e.wal.ShardMinRetainedLSN(e.shardID)
	}
	flushed, hasTombs, _, err := e.recoverFromColdFiltered(hasWAL, walDur, walMinLSN)
	return flushed, hasTombs, err
}

func (e *Engine) recoverFromColdFiltered(
	trackDedup bool,
	walDur uint64,
	walMinLSN uint64,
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
			e.index.budget.warnReplayOverdraft(e.clock.MonoNow(), "cold_recovery", e.shardID, deltaBytes, overdraftBytes)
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
	stats, err := e.cold.RecoverInto(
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

func (e *Engine) replayFromWAL(
	coldFlushedLSN map[ulid.ULID]uint64,
) error {
	e.replayActive.Add(1)
	defer e.replayActive.Add(-1)
	e.inWALRecovery.Store(true)
	defer e.inWALRecovery.Store(false)

	ctx := context.Background()

	replayRec := func(rec wal.Record) error {
		if rec.ShardID != e.shardID {
			return nil
		}
		e.recovery.walRecords++
		e.recovery.peakHotBytes = max(e.recovery.peakHotBytes, e.alloc.AllocatedBytes())
		return e.applyWALRecord(ctx, rec, coldFlushedLSN, true, false)
	}
	// records below the checkpoint are durable in cold. replaying them again
	// rebuilds runs that were flushed and deleted long ago, which can fill the
	// slab arena.
	err := e.wal.ReplayShard(e.shardID, e.wal.Checkpoint(e.shardID), replayRec)
	e.recovery.peakHotBytes = max(e.recovery.peakHotBytes, e.alloc.AllocatedBytes())
	return err
}
