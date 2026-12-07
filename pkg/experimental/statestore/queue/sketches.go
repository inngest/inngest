package queue

import (
	"math"
	"math/bits"
	"sort"
)

const (
	// HLLPrecision is p=12 (4096 registers, ~1.6% standard error).
	HLLPrecision = 12
	// HLLRegisters is 2^12 = 4096 registers per HLL sketch.
	HLLRegisters = 1 << HLLPrecision

	// TopKCapacity is the Space-Saving Top-K tracker capacity per active group.
	TopKCapacity = 64

	// DepthHistBins is the number of log-scale bucket depth histogram bins.
	DepthHistBins = 16
)

// hllAlphaM is the bias correction constant for m = 4096 registers.
const hllAlphaM = 0.7213 / (1.0 + 1.079/float64(HLLRegisters))

// hllInvPow2 precomputes 2^(-i) for i in [0..63] so HLL estimation avoids
// per-register math.Ldexp calls (~20x faster).
var hllInvPow2 [64]float64

func init() {
	for i := range hllInvPow2 {
		hllInvPow2[i] = math.Ldexp(1.0, -i)
	}
}

// HLL implements a HyperLogLog cardinality sketch with p=12 (4096 byte
// registers) supporting element-wise max Merge across nodes.
type HLL struct {
	Regs [HLLRegisters]uint8
}

// AddHash observes a 64-bit uniformly hashed value.
func (h *HLL) AddHash(hash uint64) {
	_ = h.addHashChanged(hash)
}

func (h *HLL) addHashChanged(hash uint64) bool {
	idx := hash >> (64 - HLLPrecision)
	// Keep the remaining 52 bits shifted left, set sentinel bit at bit 11 so
	// rho is strictly in [1..53].
	w := (hash << HLLPrecision) | (uint64(1) << (HLLPrecision - 1))
	rho := uint8(bits.LeadingZeros64(w) + 1)
	if rho > h.Regs[idx] {
		h.Regs[idx] = rho
		return true
	}
	return false
}

// Estimate returns the estimated distinct cardinality.
func (h *HLL) Estimate() float64 {
	return estimateHLLRegs(&h.Regs)
}

// Merge folds other into h via element-wise max.
func (h *HLL) Merge(other *HLL) {
	for i := 0; i < HLLRegisters; i++ {
		if other.Regs[i] > h.Regs[i] {
			h.Regs[i] = other.Regs[i]
		}
	}
}

func estimateHLLRegs(regs *[HLLRegisters]uint8) float64 {
	var sum float64
	var zeros int
	for i := 0; i < HLLRegisters; i++ {
		v := regs[i]
		if v == 0 {
			zeros++
		}
		if int(v) < len(hllInvPow2) {
			sum += hllInvPow2[v]
		} else {
			sum += math.Ldexp(1.0, -int(v))
		}
	}
	m := float64(HLLRegisters)
	est := hllAlphaM * m * m / sum
	// Small-range linear counting correction.
	if est <= 2.5*m && zeros > 0 {
		return m * math.Log(m/float64(zeros))
	}
	return est
}

// RotatingHLL maintains a cur/prev rotating HyperLogLog window so rolling
// cardinality estimates never drop to zero on rotation.
type RotatingHLL struct {
	Cur     HLL
	Prev    HLL
	hasPrev bool
}

// AddHash records hash into the current window.
func (r *RotatingHLL) AddHash(hash uint64) {
	r.Cur.AddHash(hash)
}

func (r *RotatingHLL) addHashChanged(hash uint64) bool {
	return r.Cur.addHashChanged(hash)
}

// Rotate moves Cur to Prev and clears Cur.
func (r *RotatingHLL) Rotate() {
	r.Prev = r.Cur
	clear(r.Cur.Regs[:])
	r.hasPrev = true
}

// Estimate returns the combined distinct cardinality across Cur U Prev.
func (r *RotatingHLL) Estimate() float64 {
	if !r.hasPrev {
		return estimateHLLRegs(&r.Cur.Regs)
	}
	var combined [HLLRegisters]uint8
	for i := 0; i < HLLRegisters; i++ {
		combined[i] = max(r.Cur.Regs[i], r.Prev.Regs[i])
	}
	return estimateHLLRegs(&combined)
}

// SpaceSavingTopK tracks the Top-64 heaviest keys using the Space-Saving
// heavy-hitter algorithm (exact guarantee: Count - Error <= trueCount <= Count).
type SpaceSavingTopK struct {
	entries []TopKeyEntry
}

// Observe increments keyHash's count by weight (defaults to 1 when weight == 0).
func (s *SpaceSavingTopK) Observe(keyHash uint64, keySample []byte, weight uint64) {
	if weight == 0 {
		weight = 1
	}
	for i := range s.entries {
		if s.entries[i].KeyHash == keyHash {
			s.entries[i].Count += weight
			if len(s.entries[i].KeySample) == 0 && len(keySample) > 0 {
				s.entries[i].KeySample = append([]byte(nil), keySample...)
			}
			return
		}
	}
	var sampleCopy []byte
	if len(keySample) > 0 {
		sampleCopy = make([]byte, len(keySample))
		copy(sampleCopy, keySample)
	}
	if len(s.entries) < TopKCapacity {
		s.entries = append(s.entries, TopKeyEntry{
			KeyHash:   keyHash,
			KeySample: sampleCopy,
			Count:     weight,
			Error:     0,
		})
		return
	}
	// Replace the minimum-count entry.
	minIdx := 0
	for i := 1; i < len(s.entries); i++ {
		if s.entries[i].Count < s.entries[minIdx].Count {
			minIdx = i
		}
	}
	minCount := s.entries[minIdx].Count
	s.entries[minIdx] = TopKeyEntry{
		KeyHash:   keyHash,
		KeySample: sampleCopy,
		Count:     minCount + weight,
		Error:     minCount,
	}
}

// TopK returns up to n heaviest entries sorted descending by Count.
func (s *SpaceSavingTopK) TopK(n int) []TopKeyEntry {
	if len(s.entries) == 0 {
		return nil
	}
	cp := make([]TopKeyEntry, len(s.entries))
	for i, e := range s.entries {
		cp[i] = TopKeyEntry{
			KeyHash: e.KeyHash,
			Count:   e.Count,
			Error:   e.Error,
		}
		if len(e.KeySample) > 0 {
			cp[i].KeySample = make([]byte, len(e.KeySample))
			copy(cp[i].KeySample, e.KeySample)
		}
	}
	sort.Slice(cp, func(i, j int) bool {
		if cp[i].Count != cp[j].Count {
			return cp[i].Count > cp[j].Count
		}
		return cp[i].KeyHash < cp[j].KeyHash
	})
	if n > 0 && n < len(cp) {
		cp = cp[:n]
	}
	return cp
}

// Merge merges other's heavy-hitter entries into s and retains Top-64.
func (s *SpaceSavingTopK) Merge(other []TopKeyEntry) {
	if len(other) == 0 {
		return
	}
	byKey := make(map[uint64]TopKeyEntry, len(s.entries)+len(other))
	for _, e := range s.entries {
		byKey[e.KeyHash] = e
	}
	for _, e := range other {
		if cur, ok := byKey[e.KeyHash]; ok {
			cur.Count += e.Count
			cur.Error += e.Error
			if len(cur.KeySample) == 0 && len(e.KeySample) > 0 {
				cur.KeySample = append([]byte(nil), e.KeySample...)
			}
			byKey[e.KeyHash] = cur
		} else {
			cp := e
			if len(e.KeySample) > 0 {
				cp.KeySample = append([]byte(nil), e.KeySample...)
			}
			byKey[e.KeyHash] = cp
		}
	}
	merged := make([]TopKeyEntry, 0, len(byKey))
	for _, e := range byKey {
		merged = append(merged, e)
	}
	sort.Slice(merged, func(i, j int) bool {
		if merged[i].Count != merged[j].Count {
			return merged[i].Count > merged[j].Count
		}
		return merged[i].KeyHash < merged[j].KeyHash
	})
	if len(merged) > TopKCapacity {
		merged = merged[:TopKCapacity]
	}
	s.entries = merged
}

// DepthHistogram is a 16-bin log-scale histogram of per-bucket BacklogSize:
//
//	bin 0: 0, bin 1: 1, bin 2: 2..3, bin 3: 4..7, ..., bin 15: >= 16384.
type DepthHistogram struct {
	Bins [DepthHistBins]uint64
}

func depthHistBin(depth int64) int {
	if depth <= 0 {
		return 0
	}
	b := bits.Len64(uint64(depth))
	if b >= DepthHistBins {
		return DepthHistBins - 1
	}
	return b
}

// UpdateDepth moves one bucket's count from oldDepth's bin to newDepth's bin.
func (d *DepthHistogram) UpdateDepth(oldDepth, newDepth int64) {
	if oldDepth == newDepth {
		return
	}
	if oldDepth > 0 {
		ob := depthHistBin(oldDepth)
		if d.Bins[ob] > 0 {
			d.Bins[ob]--
		}
	}
	if newDepth > 0 {
		nb := depthHistBin(newDepth)
		d.Bins[nb]++
	}
}

// Merge sums other's histogram bins into d.
func (d *DepthHistogram) Merge(other [DepthHistBins]uint64) {
	for i := 0; i < DepthHistBins; i++ {
		d.Bins[i] += other[i]
	}
}

const (
	maxSketchGroups   = 1024
	maxTrackedClients = 4096
)

type groupSketch struct {
	scope         [16]byte
	hll           RotatingHLL
	topK          SpaceSavingTopK
	hist          DepthHistogram
	backlog       int64
	totalObserved uint64

	// Cached HLL estimate so TelemetrySnapshot skips clean groups and computes
	// dirty groups strictly outside telemetryTracker.mu.
	cachedEst float64
	hllGen    uint64
	estDirty  bool

	// Intrusive idle-only LRU pointers (linked iff backlog <= 0).
	// idleGroupHead = MRU idle, idleGroupTail = LRU idle (O(1) eviction victim).
	idlePrev *groupSketch
	idleNext *groupSketch
	inIdle   bool
}

// MergeGroupSketches merges per-node GroupSketchesSnapshots into a cluster-wide
// aggregate (element-wise max HLL, merged Top-64, summed depth histogram & backlog).
func MergeGroupSketches(snaps ...GroupSketchesSnapshot) GroupSketchesSnapshot {
	var out GroupSketchesSnapshot
	if len(snaps) == 0 {
		return out
	}
	out.GroupScope = snaps[0].GroupScope
	var topK SpaceSavingTopK
	var hist DepthHistogram
	for i := range snaps {
		s := &snaps[i]
		for j := 0; j < HLLRegisters; j++ {
			if s.HLLCur[j] > out.HLLCur[j] {
				out.HLLCur[j] = s.HLLCur[j]
			}
			if s.HLLPrev[j] > out.HLLPrev[j] {
				out.HLLPrev[j] = s.HLLPrev[j]
			}
		}
		topK.Merge(s.TopKeys)
		out.TotalObserved += s.TotalObserved
		hist.Merge(s.DepthHistogram)
		out.BacklogSize += s.BacklogSize
	}
	var combined [HLLRegisters]uint8
	for j := 0; j < HLLRegisters; j++ {
		combined[j] = max(out.HLLCur[j], out.HLLPrev[j])
	}
	out.EstimatedUniqueKeys = estimateHLLRegs(&combined)
	out.TopKeys = topK.TopK(TopKCapacity)
	out.DepthHistogram = hist.Bins
	return out
}

// MergeClientDeathSnapshots merges per-shard / per-node ClientDeathSnapshots
// into a cluster-wide ranking of dead, provisional-expiring, and zombie clients.
func MergeClientDeathSnapshots(snaps ...ClientDeathSnapshot) ClientDeathSnapshot {
	var topDead, topProv, topZombie SpaceSavingTopK
	byClient := make(map[string]ClientDeathEntry)
	for i := range snaps {
		s := &snaps[i]
		topDead.Merge(s.TopDeadClients)
		topProv.Merge(s.TopProvisionalDeathClients)
		topZombie.Merge(s.TopZombieClients)
		for _, cl := range s.Clients {
			cur := byClient[cl.ClientID]
			cur.ClientID = cl.ClientID
			cur.ConfirmedDeaths += cl.ConfirmedDeaths
			cur.ProvisionalDeaths += cl.ProvisionalDeaths
			cur.StaleTokenRejects += cl.StaleTokenRejects
			cur.ActiveLeases += cl.ActiveLeases
			if cl.LastDeathAtMS > cur.LastDeathAtMS {
				cur.LastDeathAtMS = cl.LastDeathAtMS
			}
			byClient[cl.ClientID] = cur
		}
	}
	clients := make([]ClientDeathEntry, 0, len(byClient))
	for _, cl := range byClient {
		clients = append(clients, cl)
	}
	sort.Slice(clients, func(i, j int) bool {
		if clients[i].ConfirmedDeaths != clients[j].ConfirmedDeaths {
			return clients[i].ConfirmedDeaths > clients[j].ConfirmedDeaths
		}
		if clients[i].StaleTokenRejects != clients[j].StaleTokenRejects {
			return clients[i].StaleTokenRejects > clients[j].StaleTokenRejects
		}
		return clients[i].ClientID < clients[j].ClientID
	})
	return ClientDeathSnapshot{
		TopDeadClients:             topDead.TopK(TopKCapacity),
		TopProvisionalDeathClients: topProv.TopK(TopKCapacity),
		TopZombieClients:           topZombie.TopK(TopKCapacity),
		Clients:                    clients,
	}
}
