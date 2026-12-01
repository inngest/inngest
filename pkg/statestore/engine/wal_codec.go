package engine

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore/cold"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/oklog/ulid/v2"
)

const (
	walPayloadVersion uint8 = 1

	deferSubSave         uint8 = 1
	deferSubSetStatus    uint8 = 2
	deferSubSaveRejected uint8 = 3

	inboxSubSaveMessage uint8 = 1
	inboxSubRecordWait  uint8 = 2
	inboxSubTimeoutWait uint8 = 3
	inboxSubClose       uint8 = 4
	inboxSubDeleteWait  uint8 = 5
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
	}
	buf = appendUint32(buf, gen)
	return buf, nil
}

type decodedWALCreateRun struct {
	NowMS           int64
	Generation      uint32
	IdemExpiresAtMS int64
	State           statev2.CreateState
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
	var idemExpiresAtMS int64
	if len(metaAux) > 0 {
		if err := decodeMetaAux(metaAux, &cfg); err != nil {
			return decodedWALCreateRun{}, err
		}
		_, _, idemExpiresAtMS, _ = extractMetaAuxIdem(metaAux)
	}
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
	if nSteps > 0 {
		if uint64(nSteps)*6 > uint64(len(src)-off) {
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
			off = nextOff
			if len(raw) == 0 {
				raw = []byte("null")
			}
			steps = append(steps, state.MemoizedStep{
				ID:   sid,
				Data: json.RawMessage(raw),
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

	if idemExpiresAtMS <= 0 {
		idemExpiresAtMS = int64(nowU) + consts.FunctionIdempotencyPeriod.Milliseconds()
	}

	return decodedWALCreateRun{
		NowMS:           int64(nowU),
		Generation:      gen,
		IdemExpiresAtMS: idemExpiresAtMS,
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

func encodeWALSaveStep(nowMS int64, id statev2.ID, stepID string, data []byte, metadataSizeDelta int64) ([]byte, error) {
	buf := make([]byte, 0, 108+len(stepID)+len(data))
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
	return buf, nil
}

type decodedWALSaveStep struct {
	NowMS             int64
	ID                statev2.ID
	StepID            string
	Data              []byte
	MetadataSizeDelta int64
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
	mdDelta, _, err := readUint64(src, off)
	if err != nil {
		return decodedWALSaveStep{}, err
	}
	return decodedWALSaveStep{
		NowMS:             int64(nowU),
		ID:                id,
		StepID:            stepID,
		Data:              data,
		MetadataSizeDelta: int64(mdDelta),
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

func encodeWALDeleteRun(nowMS int64, id statev2.ID, isMigration bool, gen uint32, tombs []walDeleteTomb) []byte {
	buf := make([]byte, 0, 96+len(tombs)*walDeleteTombSize)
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
	return buf
}

type decodedWALDeleteRun struct {
	NowMS       int64
	ID          statev2.ID
	Generation  uint32
	IsMigration bool
	Tombs       []walDeleteTomb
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
	return decodedWALDeleteRun{
		NowMS:       int64(nowU),
		ID:          id,
		Generation:  gen,
		IsMigration: isMig,
		Tombs:       tombs,
	}, nil
}

// --- RecDeferOp ---

func encodeWALSaveDefer(nowMS int64, id statev2.ID, d statev2.Defer) ([]byte, error) {
	buf := make([]byte, 0, 128+len(d.FnSlug)+len(d.HashedID)+len(d.Input)+len(d.Meta))
	buf = append(buf, walPayloadVersion, deferSubSave)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendStateID(buf, id)
	var err error
	if buf, err = appendString16(buf, d.FnSlug); err != nil {
		return nil, err
	}
	if buf, err = appendString16(buf, d.HashedID); err != nil {
		return nil, err
	}
	buf = appendUint64(buf, uint64(int64(d.ScheduleStatus)))
	if len(d.Meta) > 0 {
		buf = append(buf, 1)
		if buf, err = appendBytes32(buf, d.Meta); err != nil {
			return nil, err
		}
	} else {
		buf = append(buf, 0)
	}
	if buf, err = appendBytes32(buf, d.Input); err != nil {
		return nil, err
	}
	return buf, nil
}

func encodeWALSetDeferStatus(nowMS int64, id statev2.ID, hashedID string, status enums.DeferStatus) ([]byte, error) {
	buf := make([]byte, 0, 108+len(hashedID))
	buf = append(buf, walPayloadVersion, deferSubSetStatus)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendStateID(buf, id)
	var err error
	if buf, err = appendString16(buf, hashedID); err != nil {
		return nil, err
	}
	buf = appendUint64(buf, uint64(int64(status)))
	return buf, nil
}

func encodeWALSaveRejectedDefer(nowMS int64, id statev2.ID, fnSlug, hashedID string) ([]byte, error) {
	buf := make([]byte, 0, 100+len(fnSlug)+len(hashedID))
	buf = append(buf, walPayloadVersion, deferSubSaveRejected)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendStateID(buf, id)
	var err error
	if buf, err = appendString16(buf, fnSlug); err != nil {
		return nil, err
	}
	if buf, err = appendString16(buf, hashedID); err != nil {
		return nil, err
	}
	return buf, nil
}

type decodedWALDeferOp struct {
	SubOp    uint8
	NowMS    int64
	ID       statev2.ID
	Defer    statev2.Defer
	FnSlug   string
	HashedID string
	Status   enums.DeferStatus
}

func decodeWALDeferOp(src []byte) (decodedWALDeferOp, error) {
	if len(src) < 2 || src[0] != walPayloadVersion {
		return decodedWALDeferOp{}, ErrCorruptFrame
	}
	subOp := src[1]
	off := 2
	nowU, off, err := readUint64(src, off)
	if err != nil {
		return decodedWALDeferOp{}, err
	}
	id, off, err := readStateID(src, off)
	if err != nil {
		return decodedWALDeferOp{}, err
	}
	res := decodedWALDeferOp{
		SubOp: subOp,
		NowMS: int64(nowU),
		ID:    id,
	}
	switch subOp {
	case deferSubSave:
		fnSlug, nextOff, err := readStr16(src, off)
		if err != nil {
			return decodedWALDeferOp{}, err
		}
		hashedID, nextOff, err := readStr16(src, nextOff)
		if err != nil {
			return decodedWALDeferOp{}, err
		}
		statusU, nextOff, err := readUint64(src, nextOff)
		if err != nil {
			return decodedWALDeferOp{}, err
		}
		if len(src)-nextOff < 1 {
			return decodedWALDeferOp{}, ErrCorruptFrame
		}
		hasMeta := src[nextOff] != 0
		nextOff++
		var meta json.RawMessage
		if hasMeta {
			m, n2, err := readBytes32(src, nextOff)
			if err != nil {
				return decodedWALDeferOp{}, err
			}
			meta = m
			nextOff = n2
		}
		input, _, err := readBytes32(src, nextOff)
		if err != nil {
			return decodedWALDeferOp{}, err
		}
		res.Defer = statev2.Defer{
			FnSlug:         fnSlug,
			HashedID:       hashedID,
			ScheduleStatus: enums.DeferStatus(int64(statusU)),
			Input:          input,
			Meta:           meta,
		}
		return res, nil
	case deferSubSetStatus:
		hashedID, nextOff, err := readStr16(src, off)
		if err != nil {
			return decodedWALDeferOp{}, err
		}
		statusU, _, err := readUint64(src, nextOff)
		if err != nil {
			return decodedWALDeferOp{}, err
		}
		res.HashedID = hashedID
		res.Status = enums.DeferStatus(int64(statusU))
		return res, nil
	case deferSubSaveRejected:
		fnSlug, nextOff, err := readStr16(src, off)
		if err != nil {
			return decodedWALDeferOp{}, err
		}
		hashedID, _, err := readStr16(src, nextOff)
		if err != nil {
			return decodedWALDeferOp{}, err
		}
		res.FnSlug = fnSlug
		res.HashedID = hashedID
		return res, nil
	default:
		return decodedWALDeferOp{}, ErrCorruptFrame
	}
}

// --- RecInboxOp ---

func encodeWALSaveInboxMessage(nowMS int64, id statev2.ID, msg statev2.InboxMessage) ([]byte, error) {
	buf := make([]byte, 0, 128+len(msg.Inbox)+len(msg.StepID)+len(msg.Value))
	buf = append(buf, walPayloadVersion, inboxSubSaveMessage)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendStateID(buf, id)
	var err error
	if buf, err = appendString16(buf, msg.Inbox); err != nil {
		return nil, err
	}
	if buf, err = appendString16(buf, msg.StepID); err != nil {
		return nil, err
	}
	if buf, err = appendBytes32(buf, msg.Value); err != nil {
		return nil, err
	}
	buf = appendUint64(buf, uint64(int64(msg.MaxSteps)))
	buf = appendUint64(buf, uint64(int64(msg.MaxStateSize)))
	return buf, nil
}

func encodeWALRecordInboxWait(nowMS int64, id statev2.ID, wait statev2.InboxWait) ([]byte, error) {
	ist := newStoredInboxState()
	ist.Waits[wait.Inbox] = wait
	enc, err := encodeInboxState(ist)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, 0, 96+len(enc))
	buf = append(buf, walPayloadVersion, inboxSubRecordWait)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendStateID(buf, id)
	if buf, err = appendBytes32(buf, enc); err != nil {
		return nil, err
	}
	return buf, nil
}

func encodeWALTimeoutInboxWait(nowMS int64, id statev2.ID, inbox, waitID string, data []byte) ([]byte, error) {
	buf := make([]byte, 0, 108+len(inbox)+len(waitID)+len(data))
	buf = append(buf, walPayloadVersion, inboxSubTimeoutWait)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendStateID(buf, id)
	var err error
	if buf, err = appendString16(buf, inbox); err != nil {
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

func encodeWALCloseInbox(nowMS int64, id statev2.ID, closing statev2.InboxClose) ([]byte, error) {
	buf := make([]byte, 0, 100+len(closing.Inbox)+len(closing.StepID))
	buf = append(buf, walPayloadVersion, inboxSubClose)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendStateID(buf, id)
	var err error
	if buf, err = appendString16(buf, closing.Inbox); err != nil {
		return nil, err
	}
	if buf, err = appendString16(buf, closing.StepID); err != nil {
		return nil, err
	}
	return buf, nil
}

func encodeWALDeleteInboxWait(nowMS int64, id statev2.ID, inbox, waitID string) ([]byte, error) {
	buf := make([]byte, 0, 100+len(inbox)+len(waitID))
	buf = append(buf, walPayloadVersion, inboxSubDeleteWait)
	buf = appendUint64(buf, uint64(nowMS))
	buf = appendStateID(buf, id)
	var err error
	if buf, err = appendString16(buf, inbox); err != nil {
		return nil, err
	}
	if buf, err = appendString16(buf, waitID); err != nil {
		return nil, err
	}
	return buf, nil
}

type decodedWALInboxOp struct {
	SubOp   uint8
	NowMS   int64
	ID      statev2.ID
	Msg     statev2.InboxMessage
	Wait    statev2.InboxWait
	Closing statev2.InboxClose
	Inbox   string
	WaitID  string
	Data    []byte
}

func decodeWALInboxOp(src []byte) (decodedWALInboxOp, error) {
	if len(src) < 2 || src[0] != walPayloadVersion {
		return decodedWALInboxOp{}, ErrCorruptFrame
	}
	subOp := src[1]
	off := 2
	nowU, off, err := readUint64(src, off)
	if err != nil {
		return decodedWALInboxOp{}, err
	}
	id, off, err := readStateID(src, off)
	if err != nil {
		return decodedWALInboxOp{}, err
	}
	res := decodedWALInboxOp{
		SubOp: subOp,
		NowMS: int64(nowU),
		ID:    id,
	}
	switch subOp {
	case inboxSubSaveMessage:
		inbox, nextOff, err := readStr16(src, off)
		if err != nil {
			return decodedWALInboxOp{}, err
		}
		stepID, nextOff, err := readStr16(src, nextOff)
		if err != nil {
			return decodedWALInboxOp{}, err
		}
		val, nextOff, err := readBytes32(src, nextOff)
		if err != nil {
			return decodedWALInboxOp{}, err
		}
		maxSteps, nextOff, err := readUint64(src, nextOff)
		if err != nil {
			return decodedWALInboxOp{}, err
		}
		maxStateSize, _, err := readUint64(src, nextOff)
		if err != nil {
			return decodedWALInboxOp{}, err
		}
		res.Msg = statev2.InboxMessage{
			Inbox:        inbox,
			StepID:       stepID,
			Value:        val,
			MaxSteps:     int(int64(maxSteps)),
			MaxStateSize: int(int64(maxStateSize)),
		}
		return res, nil
	case inboxSubRecordWait:
		enc, _, err := readBytes32(src, off)
		if err != nil {
			return decodedWALInboxOp{}, err
		}
		ist, err := decodeInboxState(enc)
		if err != nil || len(ist.Waits) != 1 {
			return decodedWALInboxOp{}, ErrCorruptFrame
		}
		for _, w := range ist.Waits {
			res.Wait = w
		}
		return res, nil
	case inboxSubTimeoutWait:
		inbox, nextOff, err := readStr16(src, off)
		if err != nil {
			return decodedWALInboxOp{}, err
		}
		waitID, nextOff, err := readStr16(src, nextOff)
		if err != nil {
			return decodedWALInboxOp{}, err
		}
		data, _, err := readBytes32(src, nextOff)
		if err != nil {
			return decodedWALInboxOp{}, err
		}
		res.Inbox = inbox
		res.WaitID = waitID
		res.Data = data
		return res, nil
	case inboxSubClose:
		inbox, nextOff, err := readStr16(src, off)
		if err != nil {
			return decodedWALInboxOp{}, err
		}
		stepID, _, err := readStr16(src, nextOff)
		if err != nil {
			return decodedWALInboxOp{}, err
		}
		res.Closing = statev2.InboxClose{Inbox: inbox, StepID: stepID}
		return res, nil
	case inboxSubDeleteWait:
		inbox, nextOff, err := readStr16(src, off)
		if err != nil {
			return decodedWALInboxOp{}, err
		}
		waitID, _, err := readStr16(src, nextOff)
		if err != nil {
			return decodedWALInboxOp{}, err
		}
		res.Inbox = inbox
		res.WaitID = waitID
		return res, nil
	default:
		return decodedWALInboxOp{}, ErrCorruptFrame
	}
}

// --- RecMigrateRun ---

func encodeWALMigrateRun(
	nowMS int64,
	s statev2.MigrateState,
	metaAux []byte,
	encodedEvents []byte,
	encodedStepInputs []byte,
	idemFlags uint16,
	gen uint32,
) ([]byte, error) {
	flags := idemFlags & (hdrFlagHasLiveIdem | hdrFlagHasLiveImplicitIdem)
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

	// Defers sorted by key
	defKeys := make([]string, 0, len(s.Defers))
	for k := range s.Defers {
		defKeys = append(defKeys, k)
	}
	sort.Strings(defKeys)
	buf = appendUint32(buf, uint32(len(defKeys)))
	for _, k := range defKeys {
		d := s.Defers[k]
		if buf, err = appendString16(buf, k); err != nil {
			return nil, err
		}
		if buf, err = appendString16(buf, d.FnSlug); err != nil {
			return nil, err
		}
		if buf, err = appendString16(buf, d.HashedID); err != nil {
			return nil, err
		}
		buf = appendUint64(buf, uint64(int64(d.ScheduleStatus)))
		if len(d.Meta) > 0 {
			buf = append(buf, 1)
			if buf, err = appendBytes32(buf, d.Meta); err != nil {
				return nil, err
			}
		} else {
			buf = append(buf, 0)
		}
		if buf, err = appendBytes32(buf, d.Input); err != nil {
			return nil, err
		}
	}

	// InboxWaits
	var encInbox []byte
	if len(s.InboxWaits.Waits) > 0 || len(s.InboxWaits.Closed) > 0 || len(s.InboxWaits.Answered) > 0 {
		ist := newStoredInboxState()
		for _, w := range s.InboxWaits.Waits {
			ist.Waits[w.Inbox] = cloneInboxWait(w)
		}
		for _, inbox := range s.InboxWaits.Closed {
			ist.Closed[inbox] = "1"
		}
		for _, a := range s.InboxWaits.Answered {
			ist.Answered[inboxAnswerKey(a.Inbox, a.WaitID)] = a
		}
		encInbox, err = encodeInboxState(ist)
		if err != nil {
			return nil, err
		}
	}
	if buf, err = appendBytes32(buf, encInbox); err != nil {
		return nil, err
	}
	buf = appendUint32(buf, gen)
	return buf, nil
}

type decodedWALMigrateRun struct {
	NowMS      int64
	Generation uint32
	State      statev2.MigrateState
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
	var prevIdemKeys []string
	var idemExpiresAtMS int64
	if len(metaAux) > 0 {
		if err := decodeMetaAux(metaAux, &cfg); err != nil {
			return decodedWALMigrateRun{}, err
		}
		_, prevIdemKeys, idemExpiresAtMS, _ = extractMetaAuxIdem(metaAux)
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

	nDefers, off, err := readUint32(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}
	var defers map[string]statev2.Defer
	if nDefers > 0 {
		// each defer has three string lengths, a status, a meta flag and an
		// input length.
		if uint64(nDefers)*19 > uint64(len(src)-off) {
			return decodedWALMigrateRun{}, ErrCorruptFrame
		}
		defers = make(map[string]statev2.Defer, nDefers)
		for i := uint32(0); i < nDefers; i++ {
			k, nextOff, err := readStr16(src, off)
			if err != nil {
				return decodedWALMigrateRun{}, err
			}
			fnSlug, nextOff, err := readStr16(src, nextOff)
			if err != nil {
				return decodedWALMigrateRun{}, err
			}
			hashedID, nextOff, err := readStr16(src, nextOff)
			if err != nil {
				return decodedWALMigrateRun{}, err
			}
			statusU, nextOff, err := readUint64(src, nextOff)
			if err != nil {
				return decodedWALMigrateRun{}, err
			}
			if len(src)-nextOff < 1 {
				return decodedWALMigrateRun{}, ErrCorruptFrame
			}
			hasMeta := src[nextOff] != 0
			nextOff++
			var meta json.RawMessage
			if hasMeta {
				m, n2, err := readBytes32(src, nextOff)
				if err != nil {
					return decodedWALMigrateRun{}, err
				}
				meta = m
				nextOff = n2
			}
			input, nextOff, err := readBytes32(src, nextOff)
			if err != nil {
				return decodedWALMigrateRun{}, err
			}
			off = nextOff
			defers[k] = statev2.Defer{
				FnSlug:         fnSlug,
				HashedID:       hashedID,
				ScheduleStatus: enums.DeferStatus(int64(statusU)),
				Input:          input,
				Meta:           meta,
			}
		}
	}

	encInbox, off, err := readBytes32(src, off)
	if err != nil {
		return decodedWALMigrateRun{}, err
	}
	var inboxWaits statev2.InboxWaitSet
	if len(encInbox) > 0 {
		ist, err := decodeInboxState(encInbox)
		if err != nil {
			return decodedWALMigrateRun{}, err
		}
		inboxWaits = storedInboxToWaitSet(ist)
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
			prevKeys:    prevIdemKeys,
			hasLive:     flags&hdrFlagHasLiveIdem != 0,
			hasImplicit: flags&hdrFlagHasLiveImplicitIdem != 0,
			expiresAtMS: idemExpiresAtMS,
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
			Defers:       defers,
			InboxWaits:   inboxWaits,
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

// stageWAL stages a logical mutation record for runID into the WAL's in-memory
// pending batch without blocking on disk Fdatasync. During WAL replay it returns
// wal.StagedAppend{LSN: e.replayLSN} without writing. Callers holding engine
// locks (sp.mu, idemStripe.mu, claimStripe.mu, walCkptMu) MUST release them
// BEFORE calling waitWAL(sa).
func (e *Engine) stageWAL(runID ulid.ULID, recType wal.RecordType, payload []byte) (wal.StagedAppend, error) {
	if e.replaying {
		return wal.StagedAppend{LSN: e.replayLSN}, nil
	}
	if e.wal == nil {
		return wal.StagedAppend{}, nil
	}
	return e.wal.AppendStaged(wal.Record{
		Type:    recType,
		ShardID: e.shardID,
		Term:    e.term.Load(),
		Payload: payload,
	}, false)
}

// waitWAL waits for a previously staged WAL append to become durable on disk.
// Must be invoked AFTER releasing all engine locks so readers and writers are
// never stalled behind disk Fdatasync.
func (e *Engine) waitWAL(sa wal.StagedAppend) error {
	if e.replaying || e.wal == nil || sa.LSN == 0 {
		return nil
	}
	return e.wal.WaitDurable(sa)
}

func (e *Engine) recordFirstUnflushedLSNLocked(sp *indexSprig, slot uint32, lsn uint64) {
	if lsn == 0 {
		return
	}
	sm := &sp.syncMeta[slot]
	if sm.FirstUnflushedLSN == 0 {
		sm.FirstUnflushedLSN = lsn
	}
}

// DurableLSN returns the highest LSN guaranteed Fdatasync'd to the WAL (or 0 if
// no WAL is configured).
func (e *Engine) DurableLSN() uint64 {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() || e.wal == nil {
		return 0
	}
	return e.wal.DurableLSN()
}

// CheckpointLSN computes the minimum FirstUnflushedLSN across all live hot,
// hot-delta, and flushing runs as well as any unpersisted cold-delete
// tombstones. If all runs are cold-flushed and no cold deletes are pending, it
// returns wal.LastLSN() + 1 so all sealed WAL segments may be reclaimed.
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
	snapshotLSN := e.wal.LastLSN()
	minLSN := snapshotLSN + 1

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
				} else if ent.TierState == TierTombstone && sp.syncMeta[slot].ColdTargetBlock == coldTombPending {
					if lsn := sp.syncMeta[slot].DeleteLSN; lsn > 0 && lsn < minLSN {
						minLSN = lsn
					}
				}
			}
			sp.mu.RUnlock()
		}
	}

	e.tombMu.Lock()
	for _, del := range e.unpersistedColdDeletes {
		if del.lsn > 0 && del.lsn < minLSN {
			minLSN = del.lsn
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
	nowMS := e.nowMS()

	claims := e.claims.collectExpiringBeforeLSN(cutoffLSN, nowMS)
	idems := e.idem.collectTombstonesBeforeLSN(cutoffLSN, nowMS)
	if len(claims) == 0 && len(idems) == 0 {
		return nil, nil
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

	if len(idems) > 0 {
		spilled := make([]spilledIdemEntry, len(idems))
		for i, id := range idems {
			spilled[i] = spilledIdemEntry{
				Key:         id.KeyDigest,
				RunID:       id.RunID,
				ExpiresAtMS: id.ExpiresAtMS,
				IsTombstone: id.IsTombstone,
			}
		}
		if err := e.auxSpill.SpillIdem(spilled); err != nil {
			return err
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

	if len(claims) > 0 {
		// Re-verify each candidate under st.mu and mark spilling=true so a
		// claim released between collectExpiringBeforeLSN and auxSpillMu.Lock
		// is skipped, and any concurrent Release during SpillClaims triggers
		// an IsReleased:true override via commitSpilledClaimsLocked.
		spilled := make([]spilledClaimEntry, 0, len(claims))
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
						cur.expiresAtMS == cl.ExpiresAtMS {
						cur.spilling = true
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
			if _, _, err := e.commitSpilledClaimsLocked(spilled, nil); err != nil {
				return err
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
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return 0, ErrEngineClosed
	}
	if e.wal == nil {
		return 0, nil
	}
	e.reclaimMu.Lock()
	defer e.reclaimMu.Unlock()

	if e.cold != nil && !e.cold.Halted() && e.hasUnpersistedColdDeletes() {
		if err := e.flushColdTombstonesUnlocked(true); err != nil {
			return 0, err
		}
	}
	reclaimPass := func(keepBytes int64, minRequiredCP uint64) (reclaimed int, wroteCkpt bool, ckptLSN uint64, err error) {
		e.walCkptMu.Lock()

		st := e.wal.Stats()
		if st.SealedSegments == 0 {
			e.walCkptMu.Unlock()
			return 0, false, 0, nil
		}
		cpLSN := e.checkpointLSNUnlocked()
		if minRequiredCP > 0 && cpLSN <= minRequiredCP {
			e.walCkptMu.Unlock()
			return 0, false, 0, nil
		}
		reclaimCutoff := cpLSN
		if st.SealedMaxLSN < math.MaxUint64 {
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
			nowMS := e.nowMS()
			claims := e.claims.collectExpiringBeforeLSN(reclaimCutoff, nowMS)
			idems := e.idem.collectTombstonesBeforeLSN(reclaimCutoff, nowMS)
			e.walCkptMu.Unlock()

			if err := e.spillReclaimAuxUnlocked(idems, claims); err != nil {
				return 0, false, 0, err
			}
			if err := e.wal.SetCheckpoint(e.shardID, reclaimCutoff); err != nil {
				return 0, false, 0, err
			}
			reclaimed, err = e.wal.Reclaim(func(shardID uint32) uint64 {
				if shardID == e.shardID {
					return reclaimCutoff
				}
				return math.MaxUint64
			}, keepBytes)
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
			e.claims.advanceCheckpointedLSN(ch.claims, ch.sa.LSN)
			e.idem.advanceCheckpointedLSN(ch.idems, ch.sa.LSN)
		}
		if err := e.wal.SetCheckpoint(e.shardID, reclaimCutoff); err != nil {
			return 0, false, 0, err
		}
		reclaimed, err = e.wal.Reclaim(func(shardID uint32) uint64 {
			if shardID == e.shardID {
				return reclaimCutoff
			}
			return math.MaxUint64
		}, keepBytes)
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
	var coldFlushedLSN map[ulid.ULID]uint64
	var coldRecoveredTombGen map[ulid.ULID]uint32
	var coldIdems []coldRecoveredIdem
	if e.cold != nil {
		var err error
		coldFlushedLSN, coldRecoveredTombGen, coldIdems, err = e.recoverFromCold()
		if err != nil {
			return fmt.Errorf("engine: cold recovery: %w", err)
		}
	}
	var deletedInWAL map[ulid.ULID]struct{}
	if e.wal != nil {
		var err error
		deletedInWAL, err = e.replayFromWAL(coldFlushedLSN, coldRecoveredTombGen)
		if err != nil {
			return fmt.Errorf("engine: wal replay: %w", err)
		}
	}

	// Restore cold-recovered idempotency keys AFTER replayFromWAL so a key
	// tombstoned or reused by a newer WAL record is never shadowed or blocked
	// during WAL replay.
	if len(coldIdems) > 0 {
		realNowMS := e.clock.NowMS()
		var watermarkExpMS int64
		if e.auxSpill != nil {
			watermarkExpMS = e.auxSpill.IdemWatermarkExpMS()
		}
		var pending []coldRecoveredIdem
		var seen map[idemKey]struct{}
		for _, ci := range coldIdems {
			if ci.ExpiresAtMS <= realNowMS {
				continue
			}
			// Skip runs whose pre-delete cold snapshot was superseded by a WAL
			// delete; any post-delete Create or Migrate in WAL already restored
			// the replacement keys.
			if _, deleted := deletedInWAL[ci.RunID]; deleted {
				continue
			}
			ent, found := e.index.Lookup(ci.RunID)
			if !found || !ent.IsLive() {
				continue
			}
			// Keys at or below the durable spill watermark are already persisted
			// in auxSpill, so skip disk probes and keep them out of hot RAM.
			if watermarkExpMS > 0 && ci.ExpiresAtMS <= watermarkExpMS {
				continue
			}
			if seen == nil {
				seen = make(map[idemKey]struct{})
			}
			if _, dup := seen[ci.KeyDigest]; dup {
				continue
			}
			// Skip if already present (tombstoned or reused) in hot idemStore.
			st := e.idem.stripeForKey(ci.KeyDigest)
			st.mu.Lock()
			alreadyHot := st.getActiveLocked(ci.KeyDigest, realNowMS) != nil
			st.mu.Unlock()
			seen[ci.KeyDigest] = struct{}{}
			if alreadyHot {
				continue
			}
			pending = append(pending, ci)
		}

		// Probe auxSpill once in sorted page-cached order so keys already
		// durable in auxSpill (live or tombstoned) are neither re-inserted
		// into hot RAM nor re-spilled on restart.
		var inSpill []bool
		if e.auxSpill != nil && len(pending) > 0 {
			keys := make([]idemKey, len(pending))
			for i, ci := range pending {
				keys[i] = ci.KeyDigest
			}
			var err error
			inSpill, err = e.auxSpill.BatchHasIdem(keys, realNowMS)
			if err != nil {
				return fmt.Errorf("engine: cold idem recovery aux spill lookup: %w", err)
			}
		}

		for i, ci := range pending {
			if i < len(inSpill) && inSpill[i] {
				continue
			}
			if err := e.restoreIdemWithSpill(ci.KeyDigest, ci.RunID, false, ci.ExpiresAtMS, 0, realNowMS); err != nil {
				return fmt.Errorf("engine: cold idem recovery restore: %w", err)
			}
		}
	}
	return nil
}

func (e *Engine) recoverFromCold() (map[ulid.ULID]uint64, map[ulid.ULID]uint32, []coldRecoveredIdem, error) {
	rec, err := e.cold.Recover()
	if err != nil {
		return nil, nil, nil, err
	}
	nowMS := e.clock.NowMS()
	nowSec := uint32(max(nowMS/1000, 0))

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
			return nil, nil, nil, fmt.Errorf("read cold metadata batch (%d runs): %w", len(locs), err)
		}
		if len(rawMetas) != len(locs) {
			return nil, nil, nil, fmt.Errorf("read cold metadata batch: got %d entries, want %d", len(rawMetas), len(locs))
		}
		for i, li := range metaIdx {
			item := &lives[li]
			if rawMetas[i] == nil {
				return nil, nil, nil, fmt.Errorf("read cold metadata for %s: nil metadata", item.rr.RunID)
			}
			cm, err := decodeColdMetaBytes(rawMetas[i].MetaBytes)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("decode cold metadata for %s: %w", item.rr.RunID, err)
			}
			idemKeyStr, prevKeys, err := extractIdemAndPrevKeysFromMetaAux(cm.MetaAux)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("decode cold metadata aux for %s: %w", item.rr.RunID, err)
			}
			item.cm = cm
			item.sum = newColdSummary(item.rr.RunID, cm, idemKeyStr, prevKeys)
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
			return nil, nil, nil, ErrEngineClosed
		}
		slot, err := sp.allocSlotLocked(nowSec, e.index.tombstoneTTLSec)
		if err != nil {
			sp.mu.Unlock()
			return nil, nil, nil, err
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
		sp.liveCount.Store(sp.liveCount.Load() + 1)
		sp.mu.Unlock()
		if sum.flushedLSN > 0 {
			coldFlushedLSN[rr.RunID] = sum.flushedLSN
		}

		// Defer 24h idempotency key restoration until AFTER replayFromWAL.
		expMS := sum.idemExpiresAtMS
		if expMS <= 0 || nowMS >= expMS {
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
		idemKeyStr, prevKeys, _ := extractIdemAndPrevKeysFromMetaAux(cm.MetaAux)
		if cm.HdrFlags&hdrFlagMigrated == 0 || cm.HdrFlags&hdrFlagHasLiveIdem != 0 {
			coldIdems = append(coldIdems, coldRecoveredIdem{
				RunID:       rr.RunID,
				KeyDigest:   idemKeyForRun(cm.AccountID, cm.FunctionID, rr.RunID, idemKeyStr),
				ExpiresAtMS: expMS,
			})
		}
		if cm.HdrFlags&hdrFlagHasLiveImplicitIdem != 0 {
			coldIdems = append(coldIdems, coldRecoveredIdem{
				RunID:       rr.RunID,
				KeyDigest:   implicitIdemKey(cm.AccountID, cm.FunctionID, rr.RunID),
				ExpiresAtMS: expMS,
			})
		}
		for _, pk := range prevKeys {
			if pk != "" {
				coldIdems = append(coldIdems, coldRecoveredIdem{
					RunID:       rr.RunID,
					KeyDigest:   explicitIdemKey(cm.AccountID, pk),
					ExpiresAtMS: expMS,
				})
			}
		}
	}

	// 2. Track recovered cold tombstones WITHOUT inserting them into RunIndex
	// slots so reopening with the exact same WithMaxRuns never hits ErrIndexFull
	// even after millions of historical cold deletes.
	coldRecoveredTombGen := make(map[ulid.ULID]uint32, len(rec.Tombstones))
	spPtr := e.index.sprigs.Load()
	for runID, tombGen := range rec.Tombstones {
		if _, isLive := rec.LiveRuns[runID]; isLive {
			continue
		}
		if tombGen == 0 {
			tombGen = 1
		}
		coldRecoveredTombGen[runID] = tombGen
		if spPtr != nil {
			sprigs := *spPtr
			si := e.index.SprigFor(runID)
			sprigs[si].earlyTombEvicted.Store(true)
		}
	}

	return coldFlushedLSN, coldRecoveredTombGen, coldIdems, nil
}

type claimReleaseKey struct {
	ck    claimKey
	token uint64
}

func (e *Engine) replayFromWAL(
	coldFlushedLSN map[ulid.ULID]uint64,
	coldRecoveredTombGen map[ulid.ULID]uint32,
) (map[ulid.ULID]struct{}, error) {
	e.replaying = true
	defer func() {
		e.replaying = false
		e.replayNowMS = 0
		e.replayLSN = 0
		e.replayGen = 0
	}()

	ctx := context.Background()
	realNowMS := e.clock.NowMS()
	releasedClaims := make(map[claimReleaseKey]struct{})
	deletedInWAL := make(map[ulid.ULID]struct{})

	restoreDeleteTombstones := func(dec decodedWALDeleteRun, lsn uint64) error {
		for _, tb := range dec.Tombs {
			if realNowMS >= tb.ExpiresAtMS {
				continue
			}
			if err := e.restoreDeleteTombstoneWithSpill(tb.Key, dec.ID.RunID, tb.ExpiresAtMS, lsn, realNowMS); err != nil {
				return err
			}
		}
		return nil
	}

	replayRec := func(rec wal.Record) error {
		if rec.ShardID != e.shardID {
			return nil
		}
		e.replayLSN = rec.LSN
		e.recovery.walRecords++
		if rec.Term > e.term.Load() {
			e.term.Store(rec.Term)
		}
		e.recovery.peakHotBytes = max(e.recovery.peakHotBytes, e.alloc.AllocatedBytes())

		switch rec.Type {
		case wal.RecTermBarrier:
			tb, err := wal.DecodeTermBarrier(rec.Payload)
			if err != nil {
				return err
			}
			if tb.Term > e.term.Load() {
				e.term.Store(tb.Term)
			}
			return nil

		case wal.RecCheckpoint:
			claims, idems, err := decodeWALCheckpoint(rec.Payload)
			if err != nil {
				return err
			}
			for _, c := range claims {
				if _, released := releasedClaims[claimReleaseKey{ck: c.KeyDigest, token: c.Token}]; released {
					continue
				}
				if err := e.replayClaimWithSpill(c.KeyDigest, c.Token, c.ExpiresAtMS, rec.LSN, realNowMS); err != nil {
					return err
				}
			}
			for _, id := range idems {
				if err := e.restoreIdemWithSpill(id.KeyDigest, id.RunID, id.IsTombstone, id.ExpiresAtMS, rec.LSN, realNowMS); err != nil {
					return err
				}
			}
			return nil

		case wal.RecClaimFinalization:
			ck, token, expiresAtMS, err := decodeWALClaimFinalization(rec.Payload)
			if err != nil {
				return err
			}
			return e.replayClaimWithSpill(ck, token, expiresAtMS, rec.LSN, realNowMS)

		case wal.RecReleaseFinalization:
			ck, token, err := decodeWALReleaseFinalization(rec.Payload)
			if err != nil {
				return err
			}
			releasedClaims[claimReleaseKey{ck: ck, token: token}] = struct{}{}
			e.claims.replayRelease(ck, token)
			if e.auxSpill != nil && e.auxSpill.MayContainClaim(ck, realNowMS) {
				spilled, found, lErr := e.auxSpill.LookupClaim(ck, realNowMS)
				if lErr != nil {
					return lErr
				}
				if found && spilled.Token == token {
					if sErr := e.auxSpill.SpillClaims([]spilledClaimEntry{{
						Key:         ck,
						Token:       token,
						ExpiresAtMS: spilled.ExpiresAtMS,
						IsReleased:  true,
					}}); sErr != nil {
						return sErr
					}
				}
			}
			return nil

		case wal.RecCreateRun:
			dec, err := decodeWALCreateRun(rec.Payload)
			if err != nil {
				return err
			}
			runID := dec.State.Metadata.ID.RunID
			expiresAtMS := dec.IdemExpiresAtMS
			ik := idemKeyForRun(
				dec.State.Metadata.ID.Tenant.AccountID,
				dec.State.Metadata.ID.FunctionID,
				runID,
				dec.State.Metadata.Config.Idempotency,
			)
			if fLSN, ok := coldFlushedLSN[runID]; ok && rec.LSN <= fLSN {
				// Already reflected in the cold snapshot; recoverFromCold
				// already collected every live idempotency key for this run.
				return nil
			}
			// Skip pre-delete WAL RecCreateRun ONLY when a recovered cold
			// tombstone strictly dominates (or equals) this Create's Generation.
			// Once the corresponding RecDeleteRun replays in WAL, runID is
			// removed from coldRecoveredTombGen so any subsequent post-delete
			// RecCreateRun in WAL always replays and reuses any TierTombstone slot.
			if coldGen, isCold := coldRecoveredTombGen[runID]; isCold && dec.Generation <= coldGen {
				if realNowMS < expiresAtMS {
					if err := e.restoreIdemWithSpill(ik, runID, false, expiresAtMS, 0, realNowMS); err != nil {
						return err
					}
				}
				return nil
			}
			e.replayNowMS = dec.NowMS
			e.replayGen = dec.Generation
			e.replayIdemExpMS = expiresAtMS
			_, err = e.Create(ctx, dec.State)
			e.replayGen = 0
			e.replayIdemExpMS = 0
			if err != nil && !errors.Is(err, state.ErrIdentifierExists) && !errors.Is(err, state.ErrIdentifierTombstone) {
				return err
			}
			if err == nil && realNowMS < expiresAtMS {
				return e.restoreIdemWithSpill(ik, runID, false, expiresAtMS, 0, realNowMS)
			}
			return nil

		case wal.RecSaveStep:
			dec, err := decodeWALSaveStep(rec.Payload)
			if err != nil {
				return err
			}
			if fLSN, ok := coldFlushedLSN[dec.ID.RunID]; ok && rec.LSN <= fLSN {
				return nil
			}
			e.replayNowMS = dec.NowMS
			sctx := ctx
			if dec.MetadataSizeDelta > 0 {
				sctx = state.WithMetadataSizeDelta(ctx, int(dec.MetadataSizeDelta))
			}
			_, err = e.SaveStep(sctx, dec.ID, dec.StepID, dec.Data)
			if err != nil &&
				!statev2.IsRunNotFound(err) &&
				!errors.Is(err, statev2.ErrIdempotentResponse) &&
				!errors.Is(err, statev2.ErrDuplicateResponse) {
				return err
			}
			return nil

		case wal.RecSavePending:
			dec, err := decodeWALSavePending(rec.Payload)
			if err != nil {
				return err
			}
			if fLSN, ok := coldFlushedLSN[dec.ID.RunID]; ok && rec.LSN <= fLSN {
				return nil
			}
			e.replayNowMS = dec.NowMS
			return e.SavePending(ctx, dec.ID, dec.Pending)

		case wal.RecUpdateMeta:
			dec, err := decodeWALUpdateMeta(rec.Payload)
			if err != nil {
				return err
			}
			if fLSN, ok := coldFlushedLSN[dec.ID.RunID]; ok && rec.LSN <= fLSN {
				return nil
			}
			e.replayNowMS = dec.NowMS
			err = e.UpdateMetadata(ctx, dec.ID, dec.Config)
			if err != nil && !statev2.IsRunNotFound(err) {
				return err
			}
			return nil

		case wal.RecIncrementMetaSize:
			dec, err := decodeWALIncrementMetaSize(rec.Payload)
			if err != nil {
				return err
			}
			if fLSN, ok := coldFlushedLSN[dec.ID.RunID]; ok && rec.LSN <= fLSN {
				return nil
			}
			e.replayNowMS = dec.NowMS
			err = e.IncrementMetadataSize(ctx, dec.ID, dec.Delta)
			if err != nil && !statev2.IsRunNotFound(err) {
				return err
			}
			return nil

		case wal.RecDeleteRun:
			dec, err := decodeWALDeleteRun(rec.Payload)
			if err != nil {
				return err
			}
			// Once the WAL replays the delete at or above the recovered cold
			// tombstone generation, WAL now drives runID's state in strict LSN
			// order, so any subsequent RecCreateRun in WAL must replay cleanly.
			if coldGen, isCold := coldRecoveredTombGen[dec.ID.RunID]; isCold && (dec.Generation == 0 || dec.Generation >= coldGen) {
				delete(coldRecoveredTombGen, dec.ID.RunID)
			}
			if fLSN, ok := coldFlushedLSN[dec.ID.RunID]; ok && rec.LSN <= fLSN {
				// A newer live version of dec.ID.RunID was flushed to cold (e.g.
				// Delete -> Migrate/Create -> FlushRun). Do NOT delete the live
				// run, but still restore any unexpired key tombstones from this delete.
				return restoreDeleteTombstones(dec, rec.LSN)
			}
			// Mark runID as deleted after its cold snapshot so recoverFromDisk
			// ignores stale pre-delete cold idempotency keys even if a later
			// WAL Create or Migrate reuses runID.
			deletedInWAL[dec.ID.RunID] = struct{}{}
			e.replayNowMS = dec.NowMS
			// If already tombstoned or absent from RunIndex (e.g. cold-tombstoned
			// run, or hot Create/Migrate below the WAL checkpoint), restore
			// DeleteLSN, Generation, and 24h idempotency tombstones without
			// allocating any hot slabs.
			if sp, bi, ok := e.index.tryLockSprig(dec.ID.RunID); ok {
				slot, ent, found := sp.findLocked(bi, dec.ID.RunID)
				if !found || ent.TierState == TierTombstone {
					delSec := uint32(max(dec.NowMS/1000, 0))
					if found {
						sp.syncMeta[slot].DeleteLSN = rec.LSN
						if dec.Generation > ent.Generation {
							ent.Generation = dec.Generation
						}
						ent.LastTouchSec = delSec
						sp.repositionTombstoneLocked(slot)
					} else {
						sp.earlyTombEvicted.Store(true)
					}
					sp.mu.Unlock()
					return restoreDeleteTombstones(dec, rec.LSN)
				}
				sp.mu.Unlock()
			}
			var opts []statev2.DeleteOption
			if dec.IsMigration {
				opts = append(opts, statev2.WithIsMigration())
			}
			e.replayGen = dec.Generation
			err = e.Delete(ctx, dec.ID, opts...)
			e.replayGen = 0
			if err != nil {
				return err
			}
			// Always restore all tombstones recorded in dec (covers cases where
			// a pre-delete Migrate over a cold run is below the WAL checkpoint).
			return restoreDeleteTombstones(dec, rec.LSN)

		case wal.RecDeferOp:
			dec, err := decodeWALDeferOp(rec.Payload)
			if err != nil {
				return err
			}
			if fLSN, ok := coldFlushedLSN[dec.ID.RunID]; ok && rec.LSN <= fLSN {
				return nil
			}
			e.replayNowMS = dec.NowMS
			switch dec.SubOp {
			case deferSubSave:
				err = e.SaveDefer(ctx, dec.ID, dec.Defer)
				if err != nil &&
					!statev2.IsRunNotFound(err) &&
					!errors.Is(err, statev2.ErrDeferLimitExceeded) &&
					!errors.Is(err, statev2.ErrDeferInputAggregateExceeded) {
					return err
				}
			case deferSubSetStatus:
				err = e.SetDeferStatus(ctx, dec.ID, dec.HashedID, dec.Status)
				if err != nil && !statev2.IsRunNotFound(err) && !errors.Is(err, errDeferNotFound) {
					return err
				}
			case deferSubSaveRejected:
				err = e.SaveRejectedDefer(ctx, dec.ID, dec.FnSlug, dec.HashedID)
				if err != nil && !statev2.IsRunNotFound(err) && !errors.Is(err, statev2.ErrDeferLimitExceeded) {
					return err
				}
			}
			return nil

		case wal.RecInboxOp:
			dec, err := decodeWALInboxOp(rec.Payload)
			if err != nil {
				return err
			}
			if fLSN, ok := coldFlushedLSN[dec.ID.RunID]; ok && rec.LSN <= fLSN {
				return nil
			}
			e.replayNowMS = dec.NowMS
			switch dec.SubOp {
			case inboxSubSaveMessage:
				_, err = e.SaveInboxMessage(ctx, dec.ID, dec.Msg)
				if err != nil &&
					!statev2.IsRunNotFound(err) &&
					!errors.Is(err, statev2.ErrInboxClosed) &&
					!errors.Is(err, statev2.ErrDuplicateResponse) &&
					!errors.Is(err, statev2.ErrInboxStepsFull) &&
					!errors.Is(err, statev2.ErrInboxStateFull) {
					return err
				}
			case inboxSubRecordWait:
				_, err = e.RecordInboxWait(ctx, dec.ID, dec.Wait)
				if err != nil && !statev2.IsRunNotFound(err) {
					return err
				}
			case inboxSubTimeoutWait:
				_, err = e.TimeoutInboxWait(ctx, dec.ID, dec.Inbox, dec.WaitID, dec.Data)
				if err != nil && !statev2.IsRunNotFound(err) {
					return err
				}
			case inboxSubClose:
				_, _, err = e.CloseInbox(ctx, dec.ID, dec.Closing)
				if err != nil && !statev2.IsRunNotFound(err) {
					return err
				}
			case inboxSubDeleteWait:
				err = e.DeleteInboxWait(ctx, dec.ID, dec.Inbox, dec.WaitID)
				if err != nil && !statev2.IsRunNotFound(err) {
					return err
				}
			}
			return nil

		case wal.RecMigrateRun:
			dec, err := decodeWALMigrateRun(rec.Payload)
			if err != nil {
				return err
			}
			runID := dec.State.Metadata.ID.RunID
			if fLSN, ok := coldFlushedLSN[runID]; ok && rec.LSN <= fLSN {
				return nil
			}
			if coldGen, isCold := coldRecoveredTombGen[runID]; isCold && (dec.Generation == 0 || dec.Generation > coldGen) {
				delete(coldRecoveredTombGen, runID)
			}
			e.replayNowMS = dec.NowMS
			e.replayGen = dec.Generation
			err = e.migrateInternal(ctx, dec.State, dec.Idem)
			e.replayGen = 0
			if err != nil {
				return err
			}
			expiresAtMS := dec.Idem.expiresAtMS
			if expiresAtMS <= 0 {
				createdMS := runCreatedAtMS(runID, uint32(max(dec.NowMS/1000, 0)))
				expiresAtMS = createdMS + consts.FunctionIdempotencyPeriod.Milliseconds()
			}
			if realNowMS >= expiresAtMS {
				return nil
			}
			md := dec.State.Metadata
			if dec.Idem.hasLive {
				ik := idemKeyForRun(md.ID.Tenant.AccountID, md.ID.FunctionID, runID, md.Config.Idempotency)
				if err := e.restoreIdemWithSpill(ik, runID, false, expiresAtMS, 0, realNowMS); err != nil {
					return err
				}
			}
			if dec.Idem.hasImplicit {
				ik := implicitIdemKey(md.ID.Tenant.AccountID, md.ID.FunctionID, runID)
				if err := e.restoreIdemWithSpill(ik, runID, false, expiresAtMS, 0, realNowMS); err != nil {
					return err
				}
			}
			for _, pk := range dec.Idem.prevKeys {
				if pk == "" {
					continue
				}
				if err := e.restoreIdemWithSpill(explicitIdemKey(md.ID.Tenant.AccountID, pk), runID, false, expiresAtMS, 0, realNowMS); err != nil {
					return err
				}
			}
			return nil

		default:
			return nil
		}
	}
	// records below the checkpoint are durable in cold, in the spill store or
	// in later RecCheckpoint records.  replaying them again rebuilds runs that
	// were flushed and deleted long ago, which can fill the slab arena.
	err := e.wal.ReplayShard(e.shardID, e.wal.Checkpoint(e.shardID), replayRec)
	e.recovery.peakHotBytes = max(e.recovery.peakHotBytes, e.alloc.AllocatedBytes())
	return deletedInWAL, err
}
