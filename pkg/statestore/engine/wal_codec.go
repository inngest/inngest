package engine

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"time"

	"github.com/inngest/inngest/pkg/execution/state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/cold"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/oklog/ulid/v2"
)

const (
	walPayloadVersion uint8 = 1

	subRecSubPut       uint8 = 1
	subRecSubSetStatus uint8 = 2

	mailboxSubSaveItem    uint8 = 1
	mailboxSubRecordWait  uint8 = 2
	mailboxSubTimeoutWait uint8 = 3
	mailboxSubClose       uint8 = 4
	mailboxSubDeleteWait  uint8 = 5
)

// --- Compact binary WAL helpers ---

func appendStateID(dst []byte, id statev2.ID) []byte {
	dst = append(dst, id.RunID[:]...)
	dst = append(dst, id.FunctionID[:]...)
	dst = append(dst, id.Tenant.AppID[:]...)
	dst = append(dst, id.Tenant.EnvID[:]...)
	dst = append(dst, id.Tenant.AccountID[:]...)
	return dst
}

func readStateID(src []byte, off int) (statev2.ID, int, error) {
	if len(src)-off < 80 {
		return statev2.ID{}, off, ErrCorruptFrame
	}
	var id statev2.ID
	copy(id.RunID[:], src[off:off+16])
	copy(id.FunctionID[:], src[off+16:off+32])
	copy(id.Tenant.AppID[:], src[off+32:off+48])
	copy(id.Tenant.EnvID[:], src[off+48:off+64])
	copy(id.Tenant.AccountID[:], src[off+64:off+80])
	return id, off + 80, nil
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

type walCreateStep struct {
	ID  string
	Raw []byte
	Tag string
}

func encodeWALCreateRun(
	nowMS int64,
	id statev2.ID,
	hdr *hotRunHeader,
	metaAux []byte,
	encodedEvents []byte,
	encodedStepInputs []byte,
	steps []walCreateStep,
	gen uint32,
) ([]byte, error) {
	buf := make([]byte, 0, 164+len(metaAux)+len(encodedEvents)+len(encodedStepInputs))
	buf = append(buf, walPayloadVersion)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendStateID(buf, id)
	buf = appendUint16(buf, hdr.Flags)
	buf = appendUint64(buf, uint64(hdr.FunctionVersion))
	buf = appendUint64(buf, uint64(hdr.RequestVersion))
	buf = appendUint64(buf, uint64(hdr.MetadataSize))
	buf = appendUint64(buf, uint64(hdr.StartedAtMS))
	buf = appendUint64(buf, uint64(hdr.ScheduledAtMS))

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
	buf = appendUint32(buf, uint32(len(steps)))
	for _, st := range steps {
		if buf, err = appendString16(buf, st.ID); err != nil {
			return nil, err
		}
		if buf, err = appendBytes32(buf, st.Raw); err != nil {
			return nil, err
		}
		if buf, err = appendString16(buf, st.Tag); err != nil {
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
	Keys            statestore.RecordKeys
	State           statev2.CreateState
	ItemTags        map[string]string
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
	id, off, err := readStateID(src, off)
	if err != nil {
		return decodedWALCreateRun{}, err
	}
	flags, off, err := readUint16(src, off)
	if err != nil {
		return decodedWALCreateRun{}, err
	}
	fnVer, off, err := readUint64(src, off)
	if err != nil {
		return decodedWALCreateRun{}, err
	}
	reqVer, off, err := readUint64(src, off)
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
	scheduledAtMS, off, err := readUint64(src, off)
	if err != nil {
		return decodedWALCreateRun{}, err
	}

	metaAux, off, err := readBytes32(src, off)
	if err != nil {
		return decodedWALCreateRun{}, err
	}
	encEvents, off, err := readBytes32(src, off)
	if err != nil {
		return decodedWALCreateRun{}, err
	}
	encStepInputs, off, err := readBytes32(src, off)
	if err != nil {
		return decodedWALCreateRun{}, err
	}
	nSteps, off, err := readUint32(src, off)
	if err != nil {
		return decodedWALCreateRun{}, err
	}

	cfg := statev2.Config{
		FunctionVersion: int(int64(fnVer)),
		RequestVersion:  int(int64(reqVer)),
		HasAI:           flags&hdrFlagHasAI != 0,
		ForceStepPlan:   flags&hdrFlagForceStepPlan != 0,
	}
	if flags&hdrFlagStartedAtSet != 0 {
		cfg.StartedAt = time.UnixMilli(int64(startedAtMS)).UTC()
	}
	if flags&hdrFlagScheduledAtSet != 0 {
		cfg.ScheduledAt = time.UnixMilli(int64(scheduledAtMS)).UTC()
	}
	var auxKeys metaAuxKeys
	if len(metaAux) > 0 {
		if err := decodeMetaAux(metaAux, &cfg); err != nil {
			return decodedWALCreateRun{}, err
		}
		if auxKeys, err = extractMetaAuxKeys(metaAux); err != nil {
			return decodedWALCreateRun{}, err
		}
	}
	idemExpiresAtMS := auxKeys.IdemExpiresAtMS
	statev2.InitConfig(&cfg)

	evts, err := decodeEvents(encEvents)
	if err != nil {
		return decodedWALCreateRun{}, err
	}

	var stepInputs []state.MemoizedStep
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
		stepInputs = make([]state.MemoizedStep, 0, len(keys))
		for _, k := range keys {
			raw := siMap[k]
			if len(raw) == 0 {
				raw = []byte("null")
			}
			stepInputs = append(stepInputs, state.MemoizedStep{
				ID:   k,
				Data: json.RawMessage(raw),
			})
		}
	}

	var steps []state.MemoizedStep
	var itemTags map[string]string
	if nSteps > 0 {
		if uint64(nSteps)*8 > uint64(len(src)-off) {
			return decodedWALCreateRun{}, ErrCorruptFrame
		}
		steps = make([]state.MemoizedStep, 0, nSteps)
		for i := uint32(0); i < nSteps; i++ {
			sid, nextOff, err := readStr16(src, off)
			if err != nil {
				return decodedWALCreateRun{}, err
			}
			raw, nextOff, err := readBytes32(src, nextOff)
			if err != nil {
				return decodedWALCreateRun{}, err
			}
			tag, nextOff, err := readStr16(src, nextOff)
			if err != nil {
				return decodedWALCreateRun{}, err
			}
			off = nextOff
			if len(raw) == 0 {
				raw = []byte("null")
			}
			steps = append(steps, state.MemoizedStep{
				ID:   sid,
				Data: json.RawMessage(raw),
			})
			if tag != "" {
				if itemTags == nil {
					itemTags = make(map[string]string)
				}
				itemTags[sid] = tag
			}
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
		IdemExpiresAtMS: idemExpiresAtMS,
		Keys: statestore.RecordKeys{
			LocalKeys: auxKeys.LocalKeys,
			GlobalKey: auxKeys.GlobalKey,
		},
		ItemTags: itemTags,
		State: statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: cfg,
				Metrics: statev2.RunMetrics{
					MetadataSize: int(int64(mdSize)),
				},
			},
			Events:     evts,
			Steps:      steps,
			StepInputs: stepInputs,
		},
	}, nil
}

// --- RecSaveStep ---

func encodeWALSaveStep(nowMS int64, id statev2.ID, stepID string, data []byte, metadataSizeDelta int64, itemTag string) ([]byte, error) {
	buf := make([]byte, 0, 110+len(stepID)+len(data)+len(itemTag))
	buf = append(buf, walPayloadVersion)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendStateID(buf, id)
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
	ID                statev2.ID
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
	id, off, err := readStateID(src, off)
	if err != nil {
		return decodedWALSaveStep{}, err
	}
	stepID, off, err := readStr16(src, off)
	if err != nil {
		return decodedWALSaveStep{}, err
	}
	data, off, err := readBytes32(src, off)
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

func encodeWALSavePending(nowMS int64, id statev2.ID, pending []string) ([]byte, error) {
	buf := make([]byte, 0, 96+len(pending)*16)
	buf = append(buf, walPayloadVersion)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendStateID(buf, id)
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
	ID      statev2.ID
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
	id, off, err := readStateID(src, off)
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

func encodeWALUpdateMeta(nowMS int64, id statev2.ID, cfg statev2.MutableConfig) []byte {
	buf := make([]byte, 0, 112)
	buf = append(buf, walPayloadVersion)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendStateID(buf, id)
	buf = appendUint64(buf, uint64(int64(cfg.RequestVersion)))
	var flags byte
	if cfg.ForceStepPlan {
		flags |= 1 << 0
	}
	if cfg.HasAI {
		flags |= 1 << 1
	}
	var startedAtMS int64
	if !cfg.StartedAt.IsZero() {
		flags |= 1 << 2
		startedAtMS = cfg.StartedAt.UnixMilli()
	}
	buf = append(buf, flags)
	buf = appendUint64(buf, uint64(startedAtMS))
	return buf
}

type decodedWALUpdateMeta struct {
	NowMS  int64
	ID     statev2.ID
	Config statev2.MutableConfig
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
	id, off, err := readStateID(src, off)
	if err != nil {
		return decodedWALUpdateMeta{}, err
	}
	reqVer, off, err := readUint64(src, off)
	if err != nil {
		return decodedWALUpdateMeta{}, err
	}
	if len(src)-off < 1 {
		return decodedWALUpdateMeta{}, ErrCorruptFrame
	}
	flags := src[off]
	off++
	startedU, _, err := readUint64(src, off)
	if err != nil {
		return decodedWALUpdateMeta{}, err
	}
	cfg := statev2.MutableConfig{
		RequestVersion: int(int64(reqVer)),
		ForceStepPlan:  flags&(1<<0) != 0,
		HasAI:          flags&(1<<1) != 0,
	}
	if flags&(1<<2) != 0 {
		cfg.StartedAt = time.UnixMilli(int64(startedU)).UTC()
	}
	return decodedWALUpdateMeta{
		NowMS:  int64(nowU),
		ID:     id,
		Config: cfg,
	}, nil
}

// --- RecIncrementMetaSize ---

func encodeWALIncrementMetaSize(nowMS int64, id statev2.ID, delta int) []byte {
	buf := make([]byte, 0, 97)
	buf = append(buf, walPayloadVersion)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendStateID(buf, id)
	buf = appendUint64(buf, uint64(int64(delta)))
	return buf
}

type decodedWALIncrementMetaSize struct {
	NowMS int64
	ID    statev2.ID
	Delta int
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
	id, off, err := readStateID(src, off)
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
		Delta: int(int64(deltaU)),
	}, nil
}

// --- RecDeleteRun ---

// walDeleteTomb is one idempotency tombstone written by a live Delete.
type walDeleteTomb struct {
	Key         idemKey
	ExpiresAtMS int64
}

const walDeleteTombSize = 16 + 8

func encodeWALDeleteRun(
	nowMS int64,
	id statev2.ID,
	isMigration bool,
	gen uint32,
	tombs []walDeleteTomb,
	globalKey statestore.GlobalKeyRef,
	idemExpiresAtMS int64,
	prevGlobalKeys []statestore.GlobalKeyRef,
) []byte {
	buf := make([]byte, 0, 96+len(tombs)*walDeleteTombSize+4+len(globalKey.Namespace)+len(globalKey.Key)+8+2+len(prevGlobalKeys)*48)
	buf = append(buf, walPayloadVersion)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendStateID(buf, id)
	var flags byte
	if isMigration {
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
				validPrev := make([]statestore.GlobalKeyRef, 0, len(prevGlobalKeys))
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
	ID              statev2.ID
	Generation      uint32
	IsMigration     bool
	Tombs           []walDeleteTomb
	GlobalKey       statestore.GlobalKeyRef
	IdemExpiresAtMS int64
	PrevGlobalKeys  []statestore.GlobalKeyRef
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
	id, off, err := readStateID(src, off)
	if err != nil {
		return decodedWALDeleteRun{}, err
	}
	if len(src)-off < 1 {
		return decodedWALDeleteRun{}, ErrCorruptFrame
	}
	isMig := src[off]&(1<<0) != 0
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
	var globalKey statestore.GlobalKeyRef
	var idemExpMS int64
	var prevGlobalKeys []statestore.GlobalKeyRef
	if len(src)-off >= 2 {
		if ns, nextOff, nsErr := readStr16(src, off); nsErr == nil {
			off = nextOff
			if k, nextOff2, kErr := readStr16(src, off); kErr == nil {
				globalKey = statestore.GlobalKeyRef{Namespace: ns, Key: k}
				off = nextOff2
				if len(src)-off >= 8 {
					if expU, nextOff3, eErr := readUint64(src, off); eErr == nil {
						idemExpMS = int64(expU)
						off = nextOff3
						if len(src)-off >= 2 {
							if nPrev, nextOff4, pErr := readUint16(src, off); pErr == nil && nPrev > 0 {
								off = nextOff4
								prev := make([]statestore.GlobalKeyRef, 0, nPrev)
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
									prev = append(prev, statestore.GlobalKeyRef{Namespace: pns, Key: pk})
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
		IsMigration:     isMig,
		Tombs:           tombs,
		GlobalKey:       globalKey,
		IdemExpiresAtMS: idemExpMS,
		PrevGlobalKeys:  prevGlobalKeys,
	}, nil
}

// --- RecDeferOp (SubRecord operations) ---

func encodeWALPutSubRecord(nowMS int64, id statev2.ID, req statestore.PutSubRecordReq) ([]byte, error) {
	r := req.Record
	buf := make([]byte, 0, 148+len(r.Label)+len(r.Key)+len(r.Payload)+len(r.Meta))
	buf = append(buf, walPayloadVersion, subRecSubPut)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendStateID(buf, id)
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

func encodeWALSetSubRecordStatus(nowMS int64, id statev2.ID, key string, status uint8, dropPayload bool) ([]byte, error) {
	buf := make([]byte, 0, 102+len(key))
	buf = append(buf, walPayloadVersion, subRecSubSetStatus)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendStateID(buf, id)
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
	ID          statev2.ID
	PutReq      statestore.PutSubRecordReq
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
	id, off, err := readStateID(src, off)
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
			m, n2, err := readBytes32(src, nextOff)
			if err != nil {
				return decodedWALSubRecordOp{}, err
			}
			meta = m
			nextOff = n2
		}
		payload, nextOff, err := readBytes32(src, nextOff)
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
		res.PutReq = statestore.PutSubRecordReq{
			Record: statestore.SubRecord{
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

func encodeWALSaveMailboxItem(nowMS int64, id statev2.ID, req statestore.MailboxAppendReq) ([]byte, error) {
	buf := make([]byte, 0, 130+len(req.Mailbox)+len(req.ItemID)+len(req.Value)+len(req.ItemTag))
	buf = append(buf, walPayloadVersion, mailboxSubSaveItem)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendStateID(buf, id)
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

func encodeWALRecordMailboxWait(nowMS int64, id statev2.ID, wait statestore.MailboxWait) ([]byte, error) {
	ist := newStoredMailboxState()
	ist.Waits[wait.Mailbox] = wait
	enc, err := encodeMailboxState(ist)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, 0, 96+len(enc))
	buf = append(buf, walPayloadVersion, mailboxSubRecordWait)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendStateID(buf, id)
	if buf, err = appendBytes32(buf, enc); err != nil {
		return nil, err
	}
	return buf, nil
}

func encodeWALTimeoutMailboxWait(nowMS int64, id statev2.ID, mailbox, waitID string, data []byte) ([]byte, error) {
	buf := make([]byte, 0, 108+len(mailbox)+len(waitID)+len(data))
	buf = append(buf, walPayloadVersion, mailboxSubTimeoutWait)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendStateID(buf, id)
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

func encodeWALCloseMailbox(nowMS int64, id statev2.ID, closing statestore.MailboxClose) ([]byte, error) {
	buf := make([]byte, 0, 100+len(closing.Mailbox)+len(closing.ItemID))
	buf = append(buf, walPayloadVersion, mailboxSubClose)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendStateID(buf, id)
	var err error
	if buf, err = appendString16(buf, closing.Mailbox); err != nil {
		return nil, err
	}
	if buf, err = appendString16(buf, closing.ItemID); err != nil {
		return nil, err
	}
	return buf, nil
}

func encodeWALDeleteMailboxWait(nowMS int64, id statev2.ID, mailbox, waitID string) ([]byte, error) {
	buf := make([]byte, 0, 100+len(mailbox)+len(waitID))
	buf = append(buf, walPayloadVersion, mailboxSubDeleteWait)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendStateID(buf, id)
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
	ID      statev2.ID
	Append  statestore.MailboxAppendReq
	Wait    statestore.MailboxWait
	Closing statestore.MailboxClose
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
	id, off, err := readStateID(src, off)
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
		val, nextOff, err := readBytes32(src, nextOff)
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
		res.Append = statestore.MailboxAppendReq{
			Mailbox:      mailbox,
			ItemID:       itemID,
			Value:        val,
			ItemTag:      itemTag,
			MaxItems:     int(int64(maxItems)),
			MaxStateSize: int(int64(maxStateSize)),
		}
		return res, nil
	case mailboxSubRecordWait:
		enc, _, err := readBytes32(src, off)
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
		data, _, err := readBytes32(src, nextOff)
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
		res.Closing = statestore.MailboxClose{Mailbox: mailbox, ItemID: itemID}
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
	s statev2.MigrateState,
	subRecords []statestore.SubRecord,
	mailboxWaits statestore.MailboxWaitSet,
	itemTags map[string]string,
	metaAux []byte,
	encodedEvents []byte,
	encodedStepInputs []byte,
	idemFlags uint16,
	gen uint32,
) ([]byte, error) {
	flags := idemFlags & hdrFlagHasLiveIdem
	if s.Metadata.Config.HasAI {
		flags |= hdrFlagHasAI
	}
	if s.Metadata.Config.ForceStepPlan {
		flags |= hdrFlagForceStepPlan
	}
	var startedAtMS, scheduledAtMS int64
	if !s.Metadata.Config.StartedAt.IsZero() {
		flags |= hdrFlagStartedAtSet
		startedAtMS = s.Metadata.Config.StartedAt.UnixMilli()
	}
	if !s.Metadata.Config.ScheduledAt.IsZero() {
		flags |= hdrFlagScheduledAtSet
		scheduledAtMS = s.Metadata.Config.ScheduledAt.UnixMilli()
	}

	buf := make([]byte, 0, 256+len(metaAux)+len(encodedEvents)+len(encodedStepInputs))
	buf = append(buf, walPayloadVersion)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendStateID(buf, s.Metadata.ID)
	buf = appendUint16(buf, flags)
	buf = appendUint64(buf, uint64(int64(s.Metadata.Config.FunctionVersion)))
	buf = appendUint64(buf, uint64(int64(s.Metadata.Config.RequestVersion)))
	buf = appendUint64(buf, uint64(int64(s.Metadata.Metrics.EventSize)))
	buf = appendUint64(buf, uint64(int64(s.Metadata.Metrics.StateSize)))
	buf = appendUint64(buf, uint64(int64(s.Metadata.Metrics.StepCount)))
	buf = appendUint64(buf, uint64(int64(s.Metadata.Metrics.MetadataSize)))
	buf = appendUint64(buf, uint64(startedAtMS))
	buf = appendUint64(buf, uint64(scheduledAtMS))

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

	// Steps sorted by key for determinism.
	stepKeys := make([]string, 0, len(s.Steps))
	for k := range s.Steps {
		stepKeys = append(stepKeys, k)
	}
	sort.Strings(stepKeys)
	buf = appendUint32(buf, uint32(len(stepKeys)))
	for _, k := range stepKeys {
		if buf, err = appendString16(buf, k); err != nil {
			return nil, err
		}
		if buf, err = appendBytes32(buf, s.Steps[k]); err != nil {
			return nil, err
		}
	}

	// Stack
	buf = appendUint32(buf, uint32(len(s.Stack)))
	for _, sid := range s.Stack {
		if buf, err = appendString16(buf, sid); err != nil {
			return nil, err
		}
	}

	// PendingSteps
	buf = appendUint32(buf, uint32(len(s.PendingSteps)))
	for _, pid := range s.PendingSteps {
		if buf, err = appendString16(buf, pid); err != nil {
			return nil, err
		}
	}

	// SubRecords sorted by key
	sortedSubs := make([]statestore.SubRecord, len(subRecords))
	copy(sortedSubs, subRecords)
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

	// MailboxWaits + ItemTags
	var encMailbox []byte
	if len(mailboxWaits.Waits) > 0 || len(mailboxWaits.Closed) > 0 || len(mailboxWaits.Answered) > 0 || len(itemTags) > 0 {
		ist := newStoredMailboxState()
		for _, w := range mailboxWaits.Waits {
			ist.Waits[w.Mailbox] = cloneMailboxWait(w)
		}
		for _, mb := range mailboxWaits.Closed {
			ist.Closed[mb] = "1"
		}
		for _, a := range mailboxWaits.Answered {
			ist.Answered[mailboxAnswerKey(a.Mailbox, a.WaitID)] = a
		}
		for k, v := range itemTags {
			if v != "" {
				ist.ItemTags[k] = v
			}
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
	NowMS        int64
	Generation   uint32
	Keys         statestore.RecordKeys
	State        statev2.MigrateState
	SubRecords   []statestore.SubRecord
	MailboxWaits statestore.MailboxWaitSet
	ItemTags     map[string]string
	Idem         migrateIdem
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
	id, off, err := readStateID(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}
	flags, off, err := readUint16(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}
	fnVer, off, err := readUint64(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}
	reqVer, off, err := readUint64(src, off)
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
	scheduledAtMS, off, err := readUint64(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}

	metaAux, off, err := readBytes32(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}
	encEvents, off, err := readBytes32(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}
	encStepInputs, off, err := readBytes32(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}

	cfg := statev2.Config{
		FunctionVersion: int(int64(fnVer)),
		RequestVersion:  int(int64(reqVer)),
		HasAI:           flags&hdrFlagHasAI != 0,
		ForceStepPlan:   flags&hdrFlagForceStepPlan != 0,
	}
	if flags&hdrFlagStartedAtSet != 0 {
		cfg.StartedAt = time.UnixMilli(int64(startedAtMS)).UTC()
	}
	if flags&hdrFlagScheduledAtSet != 0 {
		cfg.ScheduledAt = time.UnixMilli(int64(scheduledAtMS)).UTC()
	}
	var auxKeys metaAuxKeys
	if len(metaAux) > 0 {
		if err := decodeMetaAux(metaAux, &cfg); err != nil {
			return decodedWALMigrateRun{}, err
		}
		if auxKeys, err = extractMetaAuxKeys(metaAux); err != nil {
			return decodedWALMigrateRun{}, err
		}
	}
	statev2.InitConfig(&cfg)

	evts, err := decodeEvents(encEvents)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}
	var stepInputs map[string]json.RawMessage
	if len(encStepInputs) > 0 {
		stepInputs, err = decodeStepInputs(encStepInputs)
		if err != nil {
			return decodedWALMigrateRun{}, err
		}
	}

	nSteps, off, err := readUint32(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}
	var steps map[string]json.RawMessage
	if nSteps > 0 {
		if uint64(nSteps)*6 > uint64(len(src)-off) {
			return decodedWALMigrateRun{}, ErrCorruptFrame
		}
		steps = make(map[string]json.RawMessage, nSteps)
		for i := uint32(0); i < nSteps; i++ {
			k, nextOff, err := readStr16(src, off)
			if err != nil {
				return decodedWALMigrateRun{}, err
			}
			v, nextOff, err := readBytes32(src, nextOff)
			if err != nil {
				return decodedWALMigrateRun{}, err
			}
			off = nextOff
			steps[k] = v
		}
	}

	nStack, off, err := readUint32(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}
	var stack []string
	if nStack > 0 {
		if uint64(nStack)*2 > uint64(len(src)-off) {
			return decodedWALMigrateRun{}, ErrCorruptFrame
		}
		stack = make([]string, 0, nStack)
		for i := uint32(0); i < nStack; i++ {
			s, nextOff, err := readStr16(src, off)
			if err != nil {
				return decodedWALMigrateRun{}, err
			}
			off = nextOff
			stack = append(stack, s)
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
	var subRecords []statestore.SubRecord
	if nSubs > 0 {
		// each sub-record has two string lengths (4), a status (1), a meta flag (1),
		// and a payload length (4) = 10 bytes minimum.
		if uint64(nSubs)*10 > uint64(len(src)-off) {
			return decodedWALMigrateRun{}, ErrCorruptFrame
		}
		subRecords = make([]statestore.SubRecord, 0, nSubs)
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
				m, n2, err := readBytes32(src, nextOff)
				if err != nil {
					return decodedWALMigrateRun{}, err
				}
				meta = m
				nextOff = n2
			}
			payload, nextOff, err := readBytes32(src, nextOff)
			if err != nil {
				return decodedWALMigrateRun{}, err
			}
			off = nextOff
			subRecords = append(subRecords, statestore.SubRecord{
				Key:     key,
				Label:   label,
				Status:  status,
				Meta:    meta,
				Payload: payload,
			})
		}
	}

	encMailbox, off, err := readBytes32(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}
	var mailboxWaits statestore.MailboxWaitSet
	var itemTags map[string]string
	if len(encMailbox) > 0 {
		ist, err := decodeMailboxState(encMailbox)
		if err != nil {
			return decodedWALMigrateRun{}, err
		}
		mailboxWaits = storedMailboxToWaitSet(ist)
		if len(ist.ItemTags) > 0 {
			itemTags = ist.ItemTags
		}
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
		Keys: statestore.RecordKeys{
			LocalKeys: auxKeys.LocalKeys,
			GlobalKey: auxKeys.GlobalKey,
		},
		SubRecords:   subRecords,
		MailboxWaits: mailboxWaits,
		ItemTags:     itemTags,
		Idem: migrateIdem{
			prevLocalKeys:  auxKeys.PrevLocalKeys,
			prevGlobalKeys: auxKeys.PrevGlobalKeys,
			hasLive:        flags&hdrFlagHasLiveIdem != 0,
			expiresAtMS:    auxKeys.IdemExpiresAtMS,
		},
		State: statev2.MigrateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: cfg,
				Metrics: statev2.RunMetrics{
					EventSize:    int(int64(eventSize)),
					StateSize:    int(int64(stateSize)),
					StepCount:    int(int64(stepCount)),
					MetadataSize: int(int64(mdSize)),
				},
			},
			Events:       evts,
			Steps:        steps,
			StepInputs:   stepInputs,
			Stack:        stack,
			PendingSteps: pending,
		},
	}, nil
}

// --- RecClaimFinalization & RecReleaseFinalization ---

func encodeWALClaimFinalization(ck claimKey, token uint64, expiresAtMS int64) []byte {
	buf := make([]byte, 1+16+8+8)
	buf[0] = walPayloadVersion
	copy(buf[1:17], ck[:])
	binary.LittleEndian.PutUint64(buf[17:25], token)
	binary.LittleEndian.PutUint64(buf[25:33], uint64(expiresAtMS))
	return buf
}

func decodeWALClaimFinalization(src []byte) (claimKey, uint64, int64, error) {
	if len(src) != 33 || src[0] != walPayloadVersion {
		return claimKey{}, 0, 0, ErrCorruptFrame
	}
	var ck claimKey
	copy(ck[:], src[1:17])
	token := binary.LittleEndian.Uint64(src[17:25])
	expiresAtMS := int64(binary.LittleEndian.Uint64(src[25:33]))
	return ck, token, expiresAtMS, nil
}

func encodeWALReleaseFinalization(ck claimKey, token uint64) []byte {
	buf := make([]byte, 1+16+8)
	buf[0] = walPayloadVersion
	copy(buf[1:17], ck[:])
	binary.LittleEndian.PutUint64(buf[17:25], token)
	return buf
}

func decodeWALReleaseFinalization(src []byte) (claimKey, uint64, error) {
	if len(src) != 25 || src[0] != walPayloadVersion {
		return claimKey{}, 0, ErrCorruptFrame
	}
	var ck claimKey
	copy(ck[:], src[1:17])
	token := binary.LittleEndian.Uint64(src[17:25])
	return ck, token, nil
}

// --- RecCheckpoint (24h active claims & idempotency tombstones) ---

const maxCheckpointEntriesPerRecord = 4096

type walCheckpointClaim struct {
	KeyDigest   claimKey
	Token       uint64
	ExpiresAtMS int64
}

type walCheckpointIdem struct {
	KeyDigest   idemKey
	RunID       ulid.ULID
	ExpiresAtMS int64
	IsTombstone bool
	WALLSN      uint64 // in-memory only; not serialized into RecCheckpoint
}

func encodeWALCheckpoint(claims []walCheckpointClaim, idems []walCheckpointIdem) []byte {
	buf := make([]byte, 0, 1+4+4+len(claims)*32+len(idems)*41)
	buf = append(buf, walPayloadVersion)
	buf = appendUint32(buf, uint32(len(claims)))
	for _, c := range claims {
		buf = append(buf, c.KeyDigest[:]...)
		buf = appendUint64(buf, c.Token)
		buf = appendUint64(buf, uint64(c.ExpiresAtMS))
	}
	buf = appendUint32(buf, uint32(len(idems)))
	for _, id := range idems {
		buf = append(buf, id.KeyDigest[:]...)
		buf = append(buf, id.RunID[:]...)
		buf = appendUint64(buf, uint64(id.ExpiresAtMS))
		if id.IsTombstone {
			buf = append(buf, 1)
		} else {
			buf = append(buf, 0)
		}
	}
	return buf
}

func decodeWALCheckpoint(src []byte) ([]walCheckpointClaim, []walCheckpointIdem, error) {
	if len(src) == 0 {
		return nil, nil, nil
	}
	if src[0] != walPayloadVersion {
		return nil, nil, ErrCorruptFrame
	}
	off := 1
	nClaims, off, err := readUint32(src, off)
	if err != nil {
		return nil, nil, err
	}
	if uint64(nClaims)*32 > uint64(len(src)-off) {
		return nil, nil, ErrCorruptFrame
	}
	var claims []walCheckpointClaim
	if nClaims > 0 {
		claims = make([]walCheckpointClaim, nClaims)
		for i := uint32(0); i < nClaims; i++ {
			copy(claims[i].KeyDigest[:], src[off:off+16])
			claims[i].Token = binary.LittleEndian.Uint64(src[off+16 : off+24])
			claims[i].ExpiresAtMS = int64(binary.LittleEndian.Uint64(src[off+24 : off+32]))
			off += 32
		}
	}
	nIdems, off, err := readUint32(src, off)
	if err != nil {
		return nil, nil, err
	}
	if uint64(nIdems)*41 > uint64(len(src)-off) {
		return nil, nil, ErrCorruptFrame
	}
	var idems []walCheckpointIdem
	if nIdems > 0 {
		idems = make([]walCheckpointIdem, nIdems)
		for i := uint32(0); i < nIdems; i++ {
			copy(idems[i].KeyDigest[:], src[off:off+16])
			copy(idems[i].RunID[:], src[off+16:off+32])
			idems[i].ExpiresAtMS = int64(binary.LittleEndian.Uint64(src[off+32 : off+40]))
			idems[i].IsTombstone = src[off+40] != 0
			off += 41
		}
	}
	return claims, idems, nil
}

// --- Engine WAL Integration & Public API ---

func (e *Engine) recordFirstUnflushedLSNLocked(sp *indexSprig, slot uint32, lsn uint64) {
	if lsn == 0 {
		return
	}
	sm := &sp.syncMeta[slot]
	if sm.FirstUnflushedLSN == 0 {
		sm.FirstUnflushedLSN = lsn
	}
	if lsn > sm.LastMutLSN {
		sm.LastMutLSN = lsn
	}
}

// recordInFlightLSNLocked raises the slot's InFlightLSN to lsn.  WAL replay
// and follower apply set it too.  after a restart, a read of a run with a
// replayed record above the commit point then waits until that record commits.
func (e *Engine) recordInFlightLSNLocked(_ *replayCtx, sp *indexSprig, slot uint32, lsn uint64) {
	if lsn == 0 {
		return
	}
	sm := &sp.syncMeta[slot]
	if lsn > sm.InFlightLSN {
		sm.InFlightLSN = lsn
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
			limit := int(sp.bumpSlot)
			if limit > len(sp.entries) {
				limit = len(sp.entries)
			}
			for slot := 0; slot < limit; slot++ {
				ent := &sp.entries[slot]
				if ent.TierState == TierHot || ent.TierState == TierColdWithHotDelta || ent.TierState == TierFlushing {
					if lsn := sp.syncMeta[slot].FirstUnflushedLSN; lsn > 0 && lsn < minLSN {
						minLSN = lsn
					}
				} else if ent.TierState == TierTombstone {
					sm := &sp.syncMeta[slot]
					if sm.coldTombState() == coldTombPending && sm.DeleteLSN > 0 && sm.DeleteLSN < minLSN {
						minLSN = sm.DeleteLSN
					}
					// a truncate can still remove a Delete record above
					// snapshotLSN.  the WAL from FirstUnflushedLSN then
					// rebuilds the run's committed hot state.
					if sm.DeleteLSN > snapshotLSN && sm.FirstUnflushedLSN > 0 && sm.FirstUnflushedLSN < minLSN {
						minLSN = sm.FirstUnflushedLSN
					}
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

	e.pendingClaimReleaseMu.Lock()
	for lsn := range e.pendingClaimReleases {
		if lsn > 0 && lsn < minLSN {
			minLSN = lsn
		}
	}
	e.pendingClaimReleaseMu.Unlock()

	return minLSN
}

type stagedCheckpointChunk struct {
	sa     wal.StagedAppend
	claims []walCheckpointClaim
	idems  []walCheckpointIdem
}

// stageAuxCheckpointLocked snapshots any unexpired 24h FinalizationClaims and
// 24h idempotency tombstones backed by WAL LSNs < cutoffLSN and stages
// RecCheckpoint record(s) into the WAL WITHOUT blocking on Fdatasync. Caller
// MUST hold e.walCkptMu.Lock(), release e.walCkptMu.Unlock(), and then call
// e.wal.WaitDurable(chunk.sa) completely off walCkptMu so concurrent Delete,
// Migrate, and ClaimFinalization operations never stall behind disk Fdatasync.
func (e *Engine) stageAuxCheckpointLocked(cutoffLSN uint64) ([]stagedCheckpointChunk, error) {
	if cutoffLSN == 0 {
		return nil, nil
	}
	nowMS := e.sweepCutoffMS()

	claims := e.claims.collectExpiringBeforeLSN(cutoffLSN, nowMS)
	idems := e.idem.collectTombstonesBeforeLSN(cutoffLSN, nowMS)
	if len(claims) == 0 && len(idems) == 0 {
		return nil, nil
	}

	// Coordinate with Fence() via stageMu so RecCheckpoint can never advance
	// the shard's WAL LSN or PrefixHash after Fence() returns.
	e.stageMu.RLock(0)
	defer e.stageMu.RUnlock(0)
	if e.fenced.Load() {
		return nil, ErrFenced
	}

	var chunks []stagedCheckpointChunk
	term := e.term.Load()
	ci, ii := 0, 0
	for ci < len(claims) || ii < len(idems) {
		cEnd := ci + maxCheckpointEntriesPerRecord
		if cEnd > len(claims) {
			cEnd = len(claims)
		}
		rem := maxCheckpointEntriesPerRecord - (cEnd - ci)
		iEnd := ii + rem
		if iEnd > len(idems) {
			iEnd = len(idems)
		}
		cSlice := claims[ci:cEnd]
		iSlice := idems[ii:iEnd]
		payload := encodeWALCheckpoint(cSlice, iSlice)
		sa, wErr := e.wal.AppendStaged(wal.Record{
			Type:    wal.RecCheckpoint,
			ShardID: e.shardID,
			Term:    term,
			Payload: payload,
		}, true)
		if wErr != nil {
			return chunks, wErr
		}
		chunks = append(chunks, stagedCheckpointChunk{
			sa:     sa,
			claims: cSlice,
			idems:  iSlice,
		})
		ci = cEnd
		ii = iEnd
	}
	return chunks, nil
}

// spillReclaimAuxUnlocked durably persists aux entries whose backing WAL
// segment is about to be reclaimed into immutable NVMe aux-*.seg files, then
// removes exact matches from hot mmap so they never need WAL RecCheckpoint
// carry-forward. Caller must NOT hold walCkptMu.
func (e *Engine) spillReclaimAuxUnlocked(idems []walCheckpointIdem, claims []walCheckpointClaim) error {
	// Always serialize behind auxSpillMu even when idems and claims are empty
	// so any in-flight SpillAux / spillClaimStripeIfConfigured finishes writing
	// IsReleased overrides before ReclaimWAL deletes obsolete WAL segments.
	e.auxSpillMu.Lock()
	defer e.auxSpillMu.Unlock()
	if len(idems) == 0 && len(claims) == 0 {
		return nil
	}

	commitTracking := e.commitTrackingEnabled.Load()
	var committedLSN uint64
	if commitTracking {
		committedLSN = e.committedLSN.Load()
	}

	if len(idems) > 0 {
		spilled := make([]spilledIdemEntry, 0, len(idems))
		var maxIdemLSN uint64
		for _, id := range idems {
			if commitTracking && id.WALLSN > committedLSN {
				continue
			}
			if id.WALLSN > maxIdemLSN {
				maxIdemLSN = id.WALLSN
			}
			spilled = append(spilled, spilledIdemEntry{
				Key:         id.KeyDigest,
				RunID:       id.RunID,
				ExpiresAtMS: id.ExpiresAtMS,
				IsTombstone: id.IsTombstone,
			})
		}
		if len(spilled) > 0 {
			if commitTracking {
				if err := e.persistCommittedBeforeAuxWrite(maxIdemLSN, committedLSN); err != nil {
					return err
				}
			}
			if err := e.auxSpill.SpillIdem(spilled); err != nil {
				return err
			}
			if maxIdemLSN > 0 {
				advanceAtomicMax(&e.auxSpillMaxLSN, maxIdemLSN)
			}
			for _, cand := range spilled {
				st := e.idem.stripeForKey(cand.Key)
				st.mu.Lock()
				if len(st.slots) > 0 {
					if slot := st.findSlotLocked(cand.Key); slot != NilSlot {
						cur := &st.slots[slot]
						if cur.occupied &&
							cur.keyDigest == cand.Key &&
							cur.runID == cand.RunID &&
							cur.expiresAtMS == cand.ExpiresAtMS &&
							cur.isTombstone == cand.IsTombstone {
							st.freeSlotLocked(slot)
						}
					}
				}
				st.mu.Unlock()
			}
		}
	}

	if len(claims) > 0 {
		// Re-verify each candidate under st.mu and mark spilling=true so a
		// claim released between collectExpiringBeforeLSN and auxSpillMu.Lock
		// is skipped, and any concurrent Release during SpillClaims triggers
		// an IsReleased:true override via commitSpilledClaimsLocked.
		spilled := make([]spilledClaimEntry, 0, len(claims))
		var maxClaimLSN uint64
		for _, cl := range claims {
			st := e.claims.stripeFor(cl.KeyDigest)
			st.mu.Lock()
			if len(st.slots) > 0 {
				if slot := st.findSlotLocked(cl.KeyDigest); slot != NilSlot {
					cur := &st.slots[slot]
					if cur.occupied &&
						!cur.released &&
						cur.keyDigest == cl.KeyDigest &&
						cur.token == cl.Token &&
						cur.expiresAtMS == cl.ExpiresAtMS &&
						(!commitTracking || cur.walLSN <= committedLSN) {
						cur.spilling = true
						if cur.walLSN > maxClaimLSN {
							maxClaimLSN = cur.walLSN
						}
						spilled = append(spilled, spilledClaimEntry{
							Key:         cl.KeyDigest,
							Token:       cl.Token,
							ExpiresAtMS: cl.ExpiresAtMS,
							IsReleased:  false,
						})
					}
				}
			}
			st.mu.Unlock()
		}
		if len(spilled) > 0 {
			if commitTracking {
				if err := e.persistCommittedBeforeAuxWrite(maxClaimLSN, committedLSN); err != nil {
					e.rollbackSpillingClaims(spilled)
					return err
				}
			}
			if _, _, err := e.commitSpilledClaimsLocked(spilled, nil); err != nil {
				return err
			}
			if maxClaimLSN > 0 {
				advanceAtomicMax(&e.auxSpillMaxLSN, maxClaimLSN)
			}
		}
	}

	return nil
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
// cold run to resurrect on crash recovery. Any unexpired 24h finalization
// claims or 24h idempotency tombstones backed by WAL segments about to be
// reclaimed are staged under walCkptMu.Lock(), flushed durably via WaitDurable
// completely OFF walCkptMu (so concurrent Delete, Migrate, and ClaimFinalization
// never stall behind disk Fdatasync), and then old segments are reclaimed.
//
// after the aux entries are durable, the cutoff goes to wal.SetCheckpoint.
// recovery replays from that LSN, so the segments that keepReplayBytes keeps
// for followers add no replay work and no hot memory at startup.
func (e *Engine) ReclaimWAL(keepReplayBytes int64) (int, error) {
	if e.snapshotInstalling.Load() || e.fenced.Load() {
		return 0, nil
	}
	// a replayed release keeps its record pinned until it is applied.
	if err := e.applyCommittedClaimReleases(); err != nil {
		return 0, err
	}
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return 0, ErrEngineClosed
	}
	if e.wal == nil || e.snapshotInstalling.Load() || e.fenced.Load() {
		return 0, nil
	}
	e.reclaimMu.Lock()
	defer e.reclaimMu.Unlock()
	if e.snapshotInstalling.Load() || e.fenced.Load() {
		return 0, nil
	}

	if e.auxSpill != nil && e.hasPendingClaimReleaseOverrides() {
		e.auxSpillMu.Lock()
		err := e.drainPendingClaimReleaseOverridesLocked()
		e.auxSpillMu.Unlock()
		if err != nil {
			return 0, err
		}
	}
	if e.cold != nil && !e.cold.Halted() && e.hasUnpersistedColdDeletes() {
		if err := e.flushColdTombstonesUnlocked(true); err != nil {
			return 0, err
		}
	}
	reclaimPass := func(keepBytes int64, minRequiredCP uint64) (reclaimed int, wroteCkpt bool, ckptLSN uint64, err error) {
		e.walCkptMu.Lock()
		if e.snapshotInstalling.Load() || e.fenced.Load() {
			e.walCkptMu.Unlock()
			return 0, false, 0, nil
		}

		// Snapshot per-shard reset generations BEFORE computing reclaimCutoff so
		// any concurrent RecShardReset or RecShardTruncate invalidates this
		// pass's checkpoint write and segment reclamation.
		walResetGen := e.wal.ShardResetGen(e.shardID)
		var coordResetGen uint64
		if e.walCoord != nil {
			coordResetGen = e.walCoord.ShardResetGen(e.shardID)
		}

		commitAndReclaim := func(cutoff uint64) (int, error) {
			if e.fenced.Load() || e.snapshotInstalling.Load() {
				return 0, nil
			}
			if e.wal.ShardResetGen(e.shardID) != walResetGen {
				return 0, nil
			}
			if e.walCoord != nil {
				e.walCoord.UpdateCheckpointGuarded(e.shardID, cutoff, coordResetGen)
				return 0, nil
			}
			expectedGens := map[uint32]uint64{e.shardID: walResetGen}
			if err := e.wal.WriteCheckpointsGuarded(
				map[uint32]uint64{e.shardID: cutoff},
				expectedGens,
				func(_ uint32, lsn uint64) (uint64, bool) {
					if e.fenced.Load() || e.snapshotInstalling.Load() {
						return 0, false
					}
					return lsn, true
				},
			); err != nil {
				return 0, err
			}
			if e.fenced.Load() || e.snapshotInstalling.Load() || e.wal.ShardResetGen(e.shardID) != walResetGen {
				return 0, nil
			}
			return e.wal.ReclaimGuarded(func(shardID uint32) uint64 {
				if shardID == e.shardID {
					if e.fenced.Load() || e.snapshotInstalling.Load() {
						return 0
					}
					return cutoff
				}
				return math.MaxUint64
			}, keepBytes, expectedGens)
		}

		st := e.wal.Stats()
		if st.SealedSegments == 0 && e.walCoord == nil {
			e.walCkptMu.Unlock()
			return 0, false, 0, nil
		}
		cpLSN := e.checkpointLSNUnlocked()
		if minRequiredCP > 0 && cpLSN <= minRequiredCP {
			e.walCkptMu.Unlock()
			return 0, false, 0, nil
		}
		reclaimCutoff := cpLSN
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
			e.walCkptMu.Unlock()
			return 0, false, 0, nil
		}
		if e.auxSpill != nil {
			// When NVMe auxSpill is configured, spill aux entries backed by
			// segments about to be reclaimed directly to immutable NVMe
			// aux-*.seg files instead of carrying them forward as WAL
			// RecCheckpoint records (eliminating WAL write-doubling and
			// keeping WAL replay compact).
			nowMS := e.sweepCutoffMS()
			claims := e.claims.collectExpiringBeforeLSN(reclaimCutoff, nowMS)
			idems := e.idem.collectTombstonesBeforeLSN(reclaimCutoff, nowMS)
			e.walCkptMu.Unlock()

			if err := e.spillReclaimAuxUnlocked(idems, claims); err != nil {
				return 0, false, 0, err
			}
			reclaimed, err = commitAndReclaim(reclaimCutoff)
			return reclaimed, false, 0, err
		}

		// When commit tracking is enabled without an aux spill store, do not
		// stage un-replicated RecCheckpoint records that would bypass
		// replication hooks and diverge WAL prefix hashes. Instead keep active
		// claims and idempotency tombstones pinned in the WAL.
		if e.commitTrackingEnabled.Load() {
			nowMS := e.sweepCutoffMS()
			reclaimCutoff = e.claims.minActiveClaimLSN(reclaimCutoff, nowMS)
			reclaimCutoff = e.idem.minTombstoneLSN(reclaimCutoff, nowMS)
			e.walCkptMu.Unlock()
			if reclaimCutoff == 0 {
				return 0, false, 0, nil
			}
			reclaimed, err = commitAndReclaim(reclaimCutoff)
			return reclaimed, false, 0, err
		}

		chunks, stageErr := e.stageAuxCheckpointLocked(reclaimCutoff)
		// Release walCkptMu BEFORE waiting for WAL Fdatasync so concurrent
		// Delete, Migrate, and ClaimFinalization never stall behind disk I/O.
		e.walCkptMu.Unlock()

		var waitErr error
		for _, ch := range chunks {
			if wErr := e.wal.WaitDurable(ch.sa); wErr != nil && waitErr == nil {
				waitErr = wErr
			}
		}
		if stageErr != nil {
			return 0, false, 0, stageErr
		}
		if waitErr != nil {
			return 0, false, 0, waitErr
		}
		for _, ch := range chunks {
			wroteCkpt = true
			ckptLSN = ch.sa.LSN
			e.advanceAppliedLSN(ch.sa.LSN)
			e.claims.advanceCheckpointedLSN(ch.claims, ch.sa.LSN)
			e.idem.advanceCheckpointedLSN(ch.idems, ch.sa.LSN)
		}
		reclaimed, err = commitAndReclaim(reclaimCutoff)
		return reclaimed, wroteCkpt, ckptLSN, err
	}

	reclaimed, wroteCkpt, ckptLSN, err := reclaimPass(keepReplayBytes, 0)
	if err != nil {
		return reclaimed, err
	}

	// Edge case: if writing RecCheckpoint pushed the active WAL segment over
	// segmentBytes and rotated it to sealed while no live run pins it, roll the
	// checkpoint once into the fresh active segment so zero sealed segments
	// remain pinned at quiescence.
	if wroteCkpt && keepReplayBytes == 0 && e.wal.PinnedSegments() > 0 && e.wal.Stats().SealedSegments == 1 {
		extra, _, _, rErr := reclaimPass(0, ckptLSN)
		reclaimed += extra
		if rErr != nil {
			return reclaimed, rErr
		}
	}

	return reclaimed, nil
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

type coldRecoveredIdem struct {
	RunID       ulid.ULID
	KeyDigest   idemKey
	ExpiresAtMS int64
}

func (e *Engine) recoverFromDisk() error {
	// with the install.inprogress marker, each open deletes the cold blocks and
	// aux segments, resets the shard WAL to LSN 0 and reports NeedsCatchup.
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
		if e.auxSpill != nil {
			if err := e.auxSpill.Wipe(); err != nil {
				return fmt.Errorf("engine: wipe partial aux spill: %w", err)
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
		e.needsCatchup.Store(true)
		return nil
	}

	var coldFlushedLSN map[ulid.ULID]uint64
	var hasColdTombstones bool
	var coldIdems []coldRecoveredIdem
	if e.cold != nil {
		var err error
		coldFlushedLSN, hasColdTombstones, coldIdems, err = e.recoverFromCold()
		if err != nil {
			return fmt.Errorf("engine: cold recovery: %w", err)
		}
	}
	// with commit tracking a cold block or an aux segment contains only
	// records that were in the WAL, so cold blocks or aux segments with no WAL
	// state for the shard, or a WAL state at LSN 0, mean the WAL was lost or
	// reset.  a FileStore cannot move the cold and aux directories, so the
	// install marker path deletes them and the replica needs a full catchup.
	flsn := e.coldMaxFlushedLSN.Load()
	var auxSegs int
	if e.auxSpill != nil {
		st := e.auxSpill.Stats()
		auxSegs = st.IdemSegments + st.ClaimSegments
	}
	var coldBlocks int64
	if e.cold != nil {
		coldBlocks = e.cold.Stats().AllocatedColdBlocks
	}
	if (flsn > 0 || auxSegs > 0 || coldBlocks > 0 || hasColdTombstones) && e.wal != nil && e.commitTrackingEnabled.Load() {
		if st, ok := e.wal.ShardState(e.shardID); !ok || st.DurableLSN == 0 {
			slog.Error("statestore: local data ahead of the WAL is deleted", "cause", "wal_lost_or_damaged", "fork", false,
				"shard_id", e.shardID, "snapshot_lsn", flsn, "wal_durable_lsn", 0, "cold_blocks", coldBlocks, "aux_segments", auxSegs)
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
	var deletedInWAL map[ulid.ULID]struct{}
	if e.wal != nil {
		var err error
		deletedInWAL, err = e.replayFromWAL(coldFlushedLSN)
		if err != nil {
			return fmt.Errorf("engine: wal replay: %w", err)
		}
	}

	// Restore cold-recovered idempotency keys AFTER replayFromWAL so a key
	// tombstoned or reused by a newer WAL record is never shadowed or blocked
	// during WAL replay.
	if err := e.restoreColdRecoveredIdems(coldIdems, deletedInWAL); err != nil {
		return err
	}

	// Retain cold-flushed LSNs above the shard's current durable WAL LSN so a
	// follower that restarts after ResetFromColdSnapshot before replaying
	// post-snapshot WAL records never double-applies non-idempotent mutations
	// already captured in cold blocks.
	e.retainCatchupColdDedup(e.shardDurableLSN(), coldFlushedLSN)
	return nil
}

func (e *Engine) restoreColdRecoveredIdems(coldIdems []coldRecoveredIdem, deletedInWAL map[ulid.ULID]struct{}) error {
	if len(coldIdems) == 0 {
		return nil
	}
	// coldIdems is ordered by ascending ExpiresAtMS; scan newest-first so if a
	// key was reused after an earlier run's 24h expiry, the newest live run
	// wins over an older expired cold run sharing the same KeyDigest.
	var pending []coldRecoveredIdem
	seen := make(map[idemKey]struct{}, len(coldIdems))
	for i := len(coldIdems) - 1; i >= 0; i-- {
		ci := coldIdems[i]
		if ci.ExpiresAtMS <= 0 {
			continue
		}
		// Skip runs whose pre-delete cold snapshot was superseded by a WAL
		// delete; any post-delete Create or Migrate in WAL already restored
		// the replacement keys.
		if deletedInWAL != nil {
			if _, deleted := deletedInWAL[ci.RunID]; deleted {
				continue
			}
		}
		ent, found := e.index.Lookup(ci.RunID)
		if !found || !ent.IsLive() {
			continue
		}
		if _, dup := seen[ci.KeyDigest]; dup {
			continue
		}
		seen[ci.KeyDigest] = struct{}{}
		// Skip if already covered (same run or newer run) in hot idemStore.
		st := e.idem.stripeForKey(ci.KeyDigest)
		st.mu.Lock()
		alreadyHot := false
		if len(st.slots) > 0 {
			if slot := st.findSlotLocked(ci.KeyDigest); slot != NilSlot {
				hotEnt := &st.slots[slot]
				if hotEnt.runID == ci.RunID || hotEnt.expiresAtMS >= ci.ExpiresAtMS {
					alreadyHot = true
				}
			}
		}
		st.mu.Unlock()
		if alreadyHot {
			continue
		}
		pending = append(pending, ci)
	}
	// Restore FIFO order (oldest first) when inserting into hot idemStore.
	for l, r := 0, len(pending)-1; l < r; l, r = l+1, r-1 {
		pending[l], pending[r] = pending[r], pending[l]
	}

	// Probe auxSpill once in sorted page-cached order so keys already
	// durable in auxSpill (same run or newer run) are neither re-inserted
	// into hot RAM nor re-spilled on restart.
	var inSpill []bool
	if e.auxSpill != nil && len(pending) > 0 {
		var err error
		inSpill, err = e.auxSpill.BatchHasIdemCovering(pending)
		if err != nil {
			return fmt.Errorf("engine: cold idem recovery aux spill lookup: %w", err)
		}
	}

	for i, ci := range pending {
		if i < len(inSpill) && inSpill[i] {
			continue
		}
		if err := e.restoreIdemWithSpill(ci.KeyDigest, ci.RunID, false, ci.ExpiresAtMS, 0, 0); err != nil {
			return fmt.Errorf("engine: cold idem recovery restore: %w", err)
		}
	}
	return nil
}

func (e *Engine) recoverFromCold() (map[ulid.ULID]uint64, bool, []coldRecoveredIdem, error) {
	rec, err := e.cold.Recover()
	if err != nil {
		return nil, false, nil, err
	}

	// 1. Re-populate recovered live cold runs FIRST (oldest idempotency expiry
	// first) so deferred cold idem restoration preserves FIFO expiration order.
	// each run comes from the summary in its block footer.  the runs whose
	// summary is missing or names more keys than it stores read their metadata
	// in one coalesced batch.
	type recoveredLive struct {
		rr  cold.RecoveredRun
		sum coldSummary
		cm  *decodedColdMeta // only for runs that read their metadata
	}
	lives := make([]recoveredLive, 0, len(rec.LiveRuns))
	var metaIdx []int
	for _, rr := range rec.LiveRuns {
		sum, ok := decodeColdSummary(&rr.Summary)
		if !ok || sum.readMeta {
			metaIdx = append(metaIdx, len(lives))
		}
		lives = append(lives, recoveredLive{
			rr:  rr,
			sum: sum,
		})
	}
	if len(metaIdx) > 0 {
		locs := make([]cold.ColdLoc, len(metaIdx))
		for i, li := range metaIdx {
			locs[i] = lives[li].rr.Loc
		}
		rawMetas, err := e.cold.ReadMetadataBatch(locs)
		if err != nil {
			return nil, false, nil, fmt.Errorf("read cold metadata batch (%d runs): %w", len(locs), err)
		}
		if len(rawMetas) != len(locs) {
			return nil, false, nil, fmt.Errorf("read cold metadata batch: got %d entries, want %d", len(rawMetas), len(locs))
		}
		for i, li := range metaIdx {
			item := &lives[li]
			if rawMetas[i] == nil {
				return nil, false, nil, fmt.Errorf("read cold metadata for %s: nil metadata", item.rr.RunID)
			}
			cm, err := decodeColdMetaBytes(rawMetas[i].MetaBytes)
			if err != nil {
				return nil, false, nil, fmt.Errorf("decode cold metadata for %s: %w", item.rr.RunID, err)
			}
			auxKeys, err := extractMetaAuxKeys(cm.MetaAux)
			if err != nil {
				return nil, false, nil, fmt.Errorf("decode cold metadata aux for %s: %w", item.rr.RunID, err)
			}
			item.cm = cm
			item.sum = newColdSummary(item.rr.RunID, cm, auxKeys, e.keyTTL.Milliseconds())
		}
		e.recovery.coldMetaReads += len(metaIdx)
	}

	sort.Slice(lives, func(i, j int) bool {
		if lives[i].sum.idemExpiresAtMS != lives[j].sum.idemExpiresAtMS {
			return lives[i].sum.idemExpiresAtMS < lives[j].sum.idemExpiresAtMS
		}
		return lives[i].rr.RunID.Compare(lives[j].rr.RunID) < 0
	})

	coldFlushedLSN := make(map[ulid.ULID]uint64, len(lives))
	var coldIdems []coldRecoveredIdem
	for _, item := range lives {
		rr := item.rr
		sum := &item.sum

		sp, bi, ok := e.index.tryLockSprig(rr.RunID)
		if !ok {
			return nil, false, nil, ErrEngineClosed
		}
		slot, err := sp.allocSlotLocked(0, e.index.tombstoneTTLSec)
		if err != nil {
			sp.mu.Unlock()
			return nil, false, nil, err
		}
		gen := rr.Generation
		if gen == 0 {
			gen = 1
		}
		sp.insertNewLocked(bi, slot, RunIndexEntry{
			RunID:          rr.RunID,
			ColdLoc:        uint64(rr.Loc),
			Generation:     gen,
			StateSize:      sum.stateSize,
			LastTouchSec:   sum.lastTouchSec,
			MetadataSize:   sum.metadataSize,
			StepCount:      sum.stepCount,
			ReqVersion:     sum.reqVersion,
			TierState:      TierCold,
			Flags:          sum.flags,
			DeferCount:     sum.deferCount,
			PendingCount:   sum.pendingCount,
			StartedAtDelta: sum.startedAtDelta,
		})
		sp.syncMeta[slot].setColdBlockVer(gen)
		if sum.flushedLSN > 0 {
			sp.syncMeta[slot].LastMutLSN = sum.flushedLSN
		}
		sp.liveCount.Store(sp.liveCount.Load() + 1)
		sp.mu.Unlock()
		if sum.flushedLSN > 0 {
			coldFlushedLSN[rr.RunID] = sum.flushedLSN
			advanceAtomicMax(&e.coldMaxFlushedLSN, sum.flushedLSN)
		}

		// Defer 24h idempotency key restoration until AFTER replayFromWAL.
		expMS := sum.idemExpiresAtMS
		if expMS <= 0 {
			continue
		}
		if !sum.readMeta {
			if sum.hasIdem {
				coldIdems = append(coldIdems, coldRecoveredIdem{
					RunID:       rr.RunID,
					KeyDigest:   sum.idemKey,
					ExpiresAtMS: expMS,
				})
			}
			continue
		}
		cm := item.cm
		auxKeys, _ := extractMetaAuxKeys(cm.MetaAux)
		if cm.HdrFlags&hdrFlagMigrated == 0 || cm.HdrFlags&hdrFlagHasLiveIdem != 0 {
			for _, lk := range auxKeys.LocalKeys {
				coldIdems = append(coldIdems, coldRecoveredIdem{
					RunID:       rr.RunID,
					KeyDigest:   idemKey(lk),
					ExpiresAtMS: expMS,
				})
			}
		}
		for _, pk := range auxKeys.PrevLocalKeys {
			coldIdems = append(coldIdems, coldRecoveredIdem{
				RunID:       rr.RunID,
				KeyDigest:   idemKey(pk),
				ExpiresAtMS: expMS,
			})
		}
	}

	// 2. Track recovered cold tombstones WITHOUT inserting them into RunIndex
	// slots so reopening with the exact same WithMaxRuns never hits ErrIndexFull
	// even after millions of historical cold deletes.
	hasColdTombstones := false
	spPtr := e.index.sprigs.Load()
	for runID := range rec.Tombstones {
		if _, isLive := rec.LiveRuns[runID]; isLive {
			continue
		}
		hasColdTombstones = true
		if spPtr != nil {
			sprigs := *spPtr
			si := e.index.SprigFor(runID)
			sprigs[si].earlyTombEvicted.Store(true)
		}
	}

	return coldFlushedLSN, hasColdTombstones, coldIdems, nil
}

type claimReleaseKey struct {
	ck    claimKey
	token uint64
}

func (e *Engine) replayFromWAL(
	coldFlushedLSN map[ulid.ULID]uint64,
) (map[ulid.ULID]struct{}, error) {
	e.replayActive.Add(1)
	defer e.replayActive.Add(-1)
	e.inWALRecovery.Store(true)
	defer e.inWALRecovery.Store(false)

	ctx := context.Background()
	releasedClaims := make(map[claimReleaseKey]struct{})
	deletedInWAL := make(map[ulid.ULID]struct{})

	replayRec := func(rec wal.Record) error {
		if rec.ShardID != e.shardID {
			return nil
		}
		e.recovery.walRecords++
		e.recovery.peakHotBytes = max(e.recovery.peakHotBytes, e.alloc.AllocatedBytes())
		return e.applyWALRecord(ctx, rec, coldFlushedLSN, releasedClaims, deletedInWAL, true, false)
	}
	// records below the checkpoint are durable in cold, in the spill store or
	// in later RecCheckpoint records.  replaying them again rebuilds runs that
	// were flushed and deleted long ago, which can fill the slab arena.
	err := e.wal.ReplayShard(e.shardID, e.wal.Checkpoint(e.shardID), replayRec)
	e.recovery.peakHotBytes = max(e.recovery.peakHotBytes, e.alloc.AllocatedBytes())
	return deletedInWAL, err
}
