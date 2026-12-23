package desc

import "unsafe"

// LeaseSide holds lazily allocated, pointer-free provisional and ready-event
// lease timestamps for a queue. Zero bytes are allocated when unused.
type LeaseSide struct {
	ProvisionalLeaseUntilMS int64
	LastReadyLeaseUntilMS   int64
}

// ParkSide holds lazily allocated, pointer-free parking timestamps for a queue.
// Zero bytes are allocated when unused.
type ParkSide struct {
	WakeAtMS         int64
	LastUnparkedAtMS int64
}

// TelemetrySide holds lazily allocated, pointer-free per-bucket execution EWMA
// and rolling completion-rate window counters. Zero bytes are allocated when
// unused.
type TelemetrySide struct {
	HasExecEMA bool
	EMAExecMS  float64
	AckWinIdx  int64
	AckWinCur  uint32
	AckWinPrev uint32
	LastAckMS  int64
}

// SketchSide holds lazily allocated, pointer-free per-bucket cardinality and
// fixed-size top-K heavy-hitter tracking state. It contains zero Go pointers
// so Go allocates its side-table buckets in noscan spans (zero scannable heap).
type SketchSide struct {
	FirstRawKeyHash   uint64
	FirstKeyCount     uint64
	HeavyKeyHash      [4]uint64
	HeavyKeyCount     [4]uint32
	FirstKeySample    [32]byte
	FirstKeySampleLen uint8
	// DistinctBitmap is a 56-bit linear-counting register packed into the
	// struct's alignment padding (zero pointers).
	DistinctBitmap    [7]byte
	HeavyKeySample    [4][32]byte
	HeavyKeySampleLen [4]uint8
	_                 [4]byte
}

// SetFirstKeySample copies up to len(FirstKeySample) bytes of sample into s.
func (s *SketchSide) SetFirstKeySample(sample []byte) {
	n := copy(s.FirstKeySample[:], sample)
	clear(s.FirstKeySample[n:])
	s.FirstKeySampleLen = uint8(n)
}

// FirstKeySampleSlice returns the populated prefix of FirstKeySample.
func (s *SketchSide) FirstKeySampleSlice() []byte {
	n := int(s.FirstKeySampleLen)
	if n > len(s.FirstKeySample) {
		n = len(s.FirstKeySample)
	}
	return s.FirstKeySample[:n]
}

// SetHeavyKeySample copies up to 32 bytes of sample into heavy slot idx.
func (s *SketchSide) SetHeavyKeySample(idx int, sample []byte) {
	if idx < 0 || idx >= len(s.HeavyKeySample) {
		return
	}
	n := copy(s.HeavyKeySample[idx][:], sample)
	clear(s.HeavyKeySample[idx][n:])
	s.HeavyKeySampleLen[idx] = uint8(n)
}

// HeavyKeySampleSlice returns the populated prefix of heavy slot idx's sample.
func (s *SketchSide) HeavyKeySampleSlice(idx int) []byte {
	if idx < 0 || idx >= len(s.HeavyKeySample) {
		return nil
	}
	n := int(s.HeavyKeySampleLen[idx])
	if n > len(s.HeavyKeySample[idx]) {
		n = len(s.HeavyKeySample[idx])
	}
	return s.HeavyKeySample[idx][:n]
}

// coldMetaSide preserves ColdMinAtMS, ColdHeadSeq, and ColdFloorMS for queues
// that hold hot items while cold items or a non-empty cold floor are present,
// so transitioning back to StateColdOnly is lossless with zero bytes for pure
// hot or pure cold-only queues.
type coldMetaSide struct {
	minAtMS     int64
	headSeq     uint64
	coldFloorMS int64
}

// sideMap is a lazily allocated map[K]V that releases its backing map back to
// nil on drain and shrinks when occupancy drops well below peak.
type sideMap[K comparable, V any] struct {
	m    map[K]V
	peak int
}

func (s *sideMap[K, V]) len() int {
	return len(s.m)
}

func (s *sideMap[K, V]) get(key K) (V, bool) {
	if s.m == nil {
		var zero V
		return zero, false
	}
	v, ok := s.m[key]
	return v, ok
}

func (s *sideMap[K, V]) has(key K) bool {
	if s.m == nil {
		return false
	}
	_, ok := s.m[key]
	return ok
}

func (s *sideMap[K, V]) set(key K, v V) {
	if s.m == nil {
		s.m = make(map[K]V)
	}
	s.m[key] = v
	if len(s.m) > s.peak {
		s.peak = len(s.m)
	}
}

func (s *sideMap[K, V]) del(key K) {
	if s.m == nil {
		return
	}
	delete(s.m, key)
	n := len(s.m)
	if n == 0 {
		s.m = nil
		s.peak = 0
		return
	}
	if s.peak >= 64 && n*4 <= s.peak {
		next := make(map[K]V, n)
		for k, v := range s.m {
			next[k] = v
		}
		s.m = next
		s.peak = n
	}
}

func (s *sideMap[K, V]) moveKey(oldKey, newKey K) {
	if s.m == nil {
		return
	}
	v, ok := s.m[oldKey]
	if !ok {
		return
	}
	delete(s.m, oldKey)
	s.m[newKey] = v
}

func (s *sideMap[K, V]) approxBytes() int64 {
	if s.m == nil {
		return 0
	}
	var zeroK K
	var zeroV V
	// Estimate Go map memory: 48B header + power-of-two buckets * (8 + 8*(sizeof(K)+sizeof(V))).
	buckets := (s.peak*10 + 64) / 65
	if buckets < 1 {
		buckets = 1
	}
	b := 1
	for b < buckets {
		b <<= 1
	}
	bucketSize := int64(8) + 8*(int64(unsafe.Sizeof(zeroK))+int64(unsafe.Sizeof(zeroV)))
	return 48 + int64(b)*bucketSize
}

type sideTables struct {
	lease     sideMap[uint32, LeaseSide]
	park      sideMap[uint32, ParkSide]
	telemetry sideMap[uint32, TelemetrySide]
	sketch    sideMap[uint32, SketchSide]
	coldMeta  sideMap[uint32, coldMetaSide]
}

func (st *sideTables) hasAny(slot uint32) bool {
	return st.lease.has(slot) ||
		st.park.has(slot) ||
		st.telemetry.has(slot) ||
		st.sketch.has(slot) ||
		st.coldMeta.has(slot)
}

func (st *sideTables) deleteAll(slot uint32) {
	st.lease.del(slot)
	st.park.del(slot)
	st.telemetry.del(slot)
	st.sketch.del(slot)
	st.coldMeta.del(slot)
}

func (st *sideTables) moveSlot(oldSlot, newSlot uint32) {
	st.lease.moveKey(oldSlot, newSlot)
	st.park.moveKey(oldSlot, newSlot)
	st.telemetry.moveKey(oldSlot, newSlot)
	st.sketch.moveKey(oldSlot, newSlot)
	st.coldMeta.moveKey(oldSlot, newSlot)
}

func (st *sideTables) entries() uint32 {
	return uint32(st.lease.len() + st.park.len() + st.telemetry.len() + st.sketch.len() + st.coldMeta.len())
}

func (st *sideTables) approxBytes() int64 {
	return st.lease.approxBytes() +
		st.park.approxBytes() +
		st.telemetry.approxBytes() +
		st.sketch.approxBytes() +
		st.coldMeta.approxBytes()
}
