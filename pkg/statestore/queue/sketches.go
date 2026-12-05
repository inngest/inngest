package queue

import (
	"math"
	"math/bits"
	"sort"
	"sync"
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

// HLL implements a HyperLogLog cardinality sketch with p=12 (4096 byte
// registers) supporting element-wise max Merge across nodes.
type HLL struct {
	Regs [HLLRegisters]uint8
}

// AddHash observes a 64-bit uniformly hashed value.
func (h *HLL) AddHash(hash uint64) {
	idx := hash >> (64 - HLLPrecision)
	// Keep the remaining 52 bits shifted left, set sentinel bit at bit 11 so
	// rho is strictly in [1..53].
	w := (hash << HLLPrecision) | (uint64(1) << (HLLPrecision - 1))
	rho := uint8(bits.LeadingZeros64(w) + 1)
	if rho > h.Regs[idx] {
		h.Regs[idx] = rho
	}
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
		sum += math.Ldexp(1.0, -int(v))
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
	Cur  HLL
	Prev HLL
}

// AddHash records hash into the current window.
func (r *RotatingHLL) AddHash(hash uint64) {
	r.Cur.AddHash(hash)
}

// Rotate moves Cur to Prev and clears Cur.
func (r *RotatingHLL) Rotate() {
	r.Prev = r.Cur
	clear(r.Cur.Regs[:])
}

// Estimate returns the combined distinct cardinality across Cur U Prev.
func (r *RotatingHLL) Estimate() float64 {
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

const maxSketchGroups = 1024

type groupSketch struct {
	scope   [16]byte
	hll     RotatingHLL
	topK    SpaceSavingTopK
	hist    DepthHistogram
	backlog int64

	// Intrusive LRU pointers (lruHead = MRU, lruTail = LRU).
	prev *groupSketch
	next *groupSketch
}

// sketchRegistry manages per-GroupScope observability sketches in DRAM (0 WAL/NVMe).
// Bounded to maxSketchGroups entries via LRU eviction of idle (backlog == 0) groups.
type sketchRegistry struct {
	mu      sync.Mutex
	groups  map[[16]byte]*groupSketch
	lruHead *groupSketch
	lruTail *groupSketch
}

func newSketchRegistry() *sketchRegistry {
	return &sketchRegistry{
		groups: make(map[[16]byte]*groupSketch),
	}
}

func (r *sketchRegistry) unlinkLocked(gs *groupSketch) {
	if gs.prev != nil {
		gs.prev.next = gs.next
	} else if r.lruHead == gs {
		r.lruHead = gs.next
	}
	if gs.next != nil {
		gs.next.prev = gs.prev
	} else if r.lruTail == gs {
		r.lruTail = gs.prev
	}
	gs.prev = nil
	gs.next = nil
}

func (r *sketchRegistry) pushFrontLocked(gs *groupSketch) {
	gs.prev = nil
	gs.next = r.lruHead
	if r.lruHead != nil {
		r.lruHead.prev = gs
	} else {
		r.lruTail = gs
	}
	r.lruHead = gs
}

func (r *sketchRegistry) moveToFrontLocked(gs *groupSketch) {
	if r.lruHead == gs {
		return
	}
	r.unlinkLocked(gs)
	r.pushFrontLocked(gs)
}

func (r *sketchRegistry) getOrCreateLocked(scope [16]byte) *groupSketch {
	if gs, ok := r.groups[scope]; ok {
		r.moveToFrontLocked(gs)
		return gs
	}
	if len(r.groups) >= maxSketchGroups {
		// Evict least-recently-used idle (backlog == 0) group sketch.
		var victim *groupSketch
		for cur := r.lruTail; cur != nil; cur = cur.prev {
			if cur.backlog <= 0 {
				victim = cur
				break
			}
		}
		if victim == nil {
			return nil
		}
		r.unlinkLocked(victim)
		delete(r.groups, victim.scope)
	}
	gs := &groupSketch{scope: scope}
	r.groups[scope] = gs
	r.pushFrontLocked(gs)
	return gs
}

// ObserveEnqueue records a key hash and sample into the group's HLL and Top-K sketches.
func (r *sketchRegistry) ObserveEnqueue(scope [16]byte, keyHash uint64, keySample []byte) {
	r.mu.Lock()
	if gs := r.getOrCreateLocked(scope); gs != nil {
		gs.hll.AddHash(keyHash)
		gs.topK.Observe(keyHash, keySample, 1)
	}
	r.mu.Unlock()
}

// UpdateBucketDepth adjusts the group's log-scale depth histogram and total backlog.
func (r *sketchRegistry) UpdateBucketDepth(scope [16]byte, oldDepth, newDepth int64) {
	if oldDepth == newDepth {
		return
	}
	r.mu.Lock()
	gs, ok := r.groups[scope]
	if !ok {
		if newDepth <= 0 {
			r.mu.Unlock()
			return
		}
		gs = r.getOrCreateLocked(scope)
		if gs == nil {
			r.mu.Unlock()
			return
		}
		gs.hist.UpdateDepth(0, newDepth)
		gs.backlog = newDepth
		r.mu.Unlock()
		return
	}
	r.moveToFrontLocked(gs)
	gs.hist.UpdateDepth(oldDepth, newDepth)
	gs.backlog += newDepth - oldDepth
	if gs.backlog < 0 {
		gs.backlog = 0
	}
	r.mu.Unlock()
}

// RotateHLL rotates Cur -> Prev for all active groups (e.g. on periodic window tick).
func (r *sketchRegistry) RotateHLL() {
	r.mu.Lock()
	for _, gs := range r.groups {
		gs.hll.Rotate()
	}
	r.mu.Unlock()
}

// Snapshot returns a copy of the sketches for groupScope.
func (r *sketchRegistry) Snapshot(groupScope [16]byte) (GroupSketchesSnapshot, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	gs, ok := r.groups[groupScope]
	if !ok {
		return GroupSketchesSnapshot{}, false
	}
	return GroupSketchesSnapshot{
		GroupScope:          groupScope,
		HLLCur:              gs.hll.Cur.Regs,
		HLLPrev:             gs.hll.Prev.Regs,
		EstimatedUniqueKeys: gs.hll.Estimate(),
		TopKeys:             gs.topK.TopK(TopKCapacity),
		DepthHistogram:      gs.hist.Bins,
		BacklogSize:         gs.backlog,
	}, true
}

// Clear drops all DRAM sketches.
func (r *sketchRegistry) Clear() {
	r.mu.Lock()
	clear(r.groups)
	r.lruHead = nil
	r.lruTail = nil
	r.mu.Unlock()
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

const maxTrackedClients = 4096

// clientDeathTracker tracks bounded DRAM telemetry around client death,
// provisional lease expiry, and zombie stale-token rejections (0 NVMe/WAL).
type clientDeathTracker struct {
	mu                 sync.Mutex
	topDead            SpaceSavingTopK
	topProvisionalDead SpaceSavingTopK
	topZombie          SpaceSavingTopK
	clients            map[string]*ClientDeathEntry
}

func newClientDeathTracker() *clientDeathTracker {
	return &clientDeathTracker{
		clients: make(map[string]*ClientDeathEntry),
	}
}

func (c *clientDeathTracker) getOrCreateLocked(clientID string) *ClientDeathEntry {
	if ent, ok := c.clients[clientID]; ok {
		return ent
	}
	if len(c.clients) >= maxTrackedClients {
		// Evict an idle entry (ActiveLeases == 0) with the oldest LastDeathAtMS.
		var evictKey string
		var evictTS int64 = math.MaxInt64
		for k, v := range c.clients {
			if v.ActiveLeases <= 0 && v.LastDeathAtMS <= evictTS {
				evictKey = k
				evictTS = v.LastDeathAtMS
			}
		}
		if evictKey != "" {
			delete(c.clients, evictKey)
		} else {
			return nil
		}
	}
	ent := &ClientDeathEntry{ClientID: clientID}
	c.clients[clientID] = ent
	return ent
}

func (c *clientDeathTracker) AdjustActive(clientID string, delta int64) {
	if clientID == "" || delta == 0 {
		return
	}
	c.mu.Lock()
	if ent := c.getOrCreateLocked(clientID); ent != nil {
		ent.ActiveLeases += delta
		if ent.ActiveLeases < 0 {
			ent.ActiveLeases = 0
		}
	}
	c.mu.Unlock()
}

func (c *clientDeathTracker) RecordConfirmedDeath(clientID string, nowMS int64) {
	if clientID == "" {
		return
	}
	b := []byte(clientID)
	h := HashItemID(b)
	c.mu.Lock()
	c.topDead.Observe(h, b, 1)
	if ent := c.getOrCreateLocked(clientID); ent != nil {
		ent.ConfirmedDeaths++
		if nowMS > ent.LastDeathAtMS {
			ent.LastDeathAtMS = nowMS
		}
	}
	c.mu.Unlock()
}

func (c *clientDeathTracker) RecordProvisionalDeath(clientID string, nowMS int64) {
	if clientID == "" {
		return
	}
	b := []byte(clientID)
	h := HashItemID(b)
	c.mu.Lock()
	c.topProvisionalDead.Observe(h, b, 1)
	if ent := c.getOrCreateLocked(clientID); ent != nil {
		ent.ProvisionalDeaths++
		if nowMS > ent.LastDeathAtMS {
			ent.LastDeathAtMS = nowMS
		}
	}
	c.mu.Unlock()
}

func (c *clientDeathTracker) RecordStaleTokenReject(clientID string, nowMS int64) {
	if clientID == "" {
		return
	}
	b := []byte(clientID)
	h := HashItemID(b)
	c.mu.Lock()
	c.topZombie.Observe(h, b, 1)
	if ent := c.getOrCreateLocked(clientID); ent != nil {
		ent.StaleTokenRejects++
		if nowMS > ent.LastDeathAtMS {
			ent.LastDeathAtMS = nowMS
		}
	}
	c.mu.Unlock()
}

func (c *clientDeathTracker) Snapshot() ClientDeathSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	clients := make([]ClientDeathEntry, 0, len(c.clients))
	for _, ent := range c.clients {
		clients = append(clients, *ent)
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
		TopDeadClients:             c.topDead.TopK(TopKCapacity),
		TopProvisionalDeathClients: c.topProvisionalDead.TopK(TopKCapacity),
		TopZombieClients:           c.topZombie.TopK(TopKCapacity),
		Clients:                    clients,
	}
}

func (c *clientDeathTracker) Clear() {
	c.mu.Lock()
	c.topDead = SpaceSavingTopK{}
	c.topProvisionalDead = SpaceSavingTopK{}
	c.topZombie = SpaceSavingTopK{}
	clear(c.clients)
	c.mu.Unlock()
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
