package desc

import "unsafe"

// LeaseSide holds lazily allocated provisional and ready-event lease timestamps
// for a queue. Zero bytes are allocated for queues that never set lease times.
type LeaseSide struct {
	ProvisionalLeaseUntilMS int64
	LastReadyLeaseUntilMS   int64
}

// ParkSide holds lazily allocated parking timestamps for a queue.
// Zero bytes are allocated for queues that are never parked.
type ParkSide struct {
	WakeAtMS         int64
	LastUnparkedAtMS int64
}

// TelemetrySide holds lazily allocated per-bucket execution EWMA and rolling
// completion-rate window counters. Zero bytes are allocated when unused.
type TelemetrySide struct {
	HasExecEMA bool
	EMAExecMS  float64
	AckWinIdx  int64
	AckWinCur  uint32
	AckWinPrev uint32
	LastAckMS  int64
}

// SketchSide holds lazily allocated per-bucket cardinality and heavy-hitter
// tracking state. Zero bytes are allocated for queues that never populate it.
type SketchSide struct {
	FirstRawKeyHash uint64
	FirstKeyCount   uint64
	FirstKeySample  []byte
	HeavyHitters    any
}

// coldMetaSide preserves ColdMinAtMS and ColdHeadSeq for queues that hold both
// hot items and cold items simultaneously, so returning to StateColdOnly after
// draining hot items is lossless with zero bytes for pure-hot or cold-only queues.
type coldMetaSide struct {
	minAtMS int64
	headSeq uint64
}

// sideMap is a lazily allocated map[uint32]V that releases its backing map back
// to nil on drain and shrinks when occupancy drops well below peak.
type sideMap[V any] struct {
	m    map[uint32]V
	peak int
}

func (s *sideMap[V]) len() int {
	return len(s.m)
}

func (s *sideMap[V]) get(slot uint32) (V, bool) {
	if s.m == nil {
		var zero V
		return zero, false
	}
	v, ok := s.m[slot]
	return v, ok
}

func (s *sideMap[V]) has(slot uint32) bool {
	if s.m == nil {
		return false
	}
	_, ok := s.m[slot]
	return ok
}

func (s *sideMap[V]) set(slot uint32, v V) {
	if s.m == nil {
		s.m = make(map[uint32]V)
	}
	s.m[slot] = v
	if len(s.m) > s.peak {
		s.peak = len(s.m)
	}
}

func (s *sideMap[V]) del(slot uint32) {
	if s.m == nil {
		return
	}
	delete(s.m, slot)
	n := len(s.m)
	if n == 0 {
		s.m = nil
		s.peak = 0
		return
	}
	if s.peak >= 64 && n*4 <= s.peak {
		next := make(map[uint32]V, n)
		for k, v := range s.m {
			next[k] = v
		}
		s.m = next
		s.peak = n
	}
}

func (s *sideMap[V]) approxBytes() int64 {
	if s.m == nil {
		return 0
	}
	var zeroV V
	// Estimate Go map memory: 48B hmap header + ceil(peak/6.5) buckets * (8 + 8*(4 + sizeof(V))).
	buckets := (s.peak*10 + 64) / 65
	if buckets < 1 {
		buckets = 1
	}
	// Round buckets up to a power of two.
	b := 1
	for b < buckets {
		b <<= 1
	}
	bucketSize := int64(8) + 8*(int64(unsafe.Sizeof(uint32(0)))+int64(unsafe.Sizeof(zeroV)))
	return 48 + int64(b)*bucketSize
}

type sideTables struct {
	lease     sideMap[LeaseSide]
	park      sideMap[ParkSide]
	telemetry sideMap[TelemetrySide]
	sketch    sideMap[SketchSide]
	coldMeta  sideMap[coldMetaSide]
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
