package topk

import (
	"cmp"
	"encoding/hex"
	"math"
	"math/bits"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultWindow is the duration of one half of the cur/prev sliding window,
	// giving a 5-10 minute effective rolling window.
	DefaultWindow = 5 * time.Minute

	// DefaultTopN is the default number of entries returned in each Top-K list.
	DefaultTopN = 20

	// MaxTopN caps the number of entries returned in each Top-K list.
	MaxTopN = 100

	// topKCapacity bounds every Space-Saving sketch to a fixed number of
	// tracked keys so memory never grows with tenant or key cardinality.
	topKCapacity = 64

	// hllP and hllM configure a 12-bit HyperLogLog (4096 registers = 4 KiB per
	// window, 8 KiB total for cur + prev).
	hllP = 12
	hllM = 1 << hllP

	// hllAlpha12 is the Flajolet et al. bias correction constant for m = 4096:
	// 0.7213 / (1 + 1.079 / 4096).
	hllAlpha12 = 0.7213 / (1.0 + 1.079/float64(hllM))

	fnvOffset64 = 14695981039346656037
	fnvPrime64  = 1099511628211
)

// PayloadBytesBinLabels are the human-readable labels for the 16 log-scale
// histogram bins in TopKSnapshot.PayloadBytesBins.
var PayloadBytesBinLabels = [16]string{
	"0B", "1-64B", "65-256B", "257B-1K", "1K-4K", "4K-16K", "16K-64K", "64K-256K",
	"256K-512K", "512K-1M", "1M-2M", "2M-4M", "4M-8M", "8M-16M", "16M-32M", ">32M",
}

// PayloadBytesBin returns the histogram bin index [0..15] corresponding to
// PayloadBytesBinLabels for a payload size in bytes.
func PayloadBytesBin(n int64) int {
	switch {
	case n <= 0:
		return 0
	case n <= 64:
		return 1
	case n <= 256:
		return 2
	case n <= 1<<10:
		return 3
	case n <= 1<<12:
		return 4
	case n <= 1<<14:
		return 5
	case n <= 1<<16:
		return 6
	case n <= 1<<18:
		return 7
	case n <= 1<<19:
		return 8
	case n <= 1<<20:
		return 9
	case n <= 1<<21:
		return 10
	case n <= 1<<22:
		return 11
	case n <= 1<<23:
		return 12
	case n <= 1<<24:
		return 13
	case n <= 1<<25:
		return 14
	default:
		return 15
	}
}

// Event is a zero-allocation value describing a single statestore operation
// recorded into a Tracker.
type Event struct {
	DurationUS uint64
	WatchID    string
	FunctionID string
	AppID      string
	Tenant     string // tenant/account identifier (e.g. UUID hex or formatted KV tenant)
	Namespace  string // optional namespace (e.g. KV key NS, or "run"/"idem")
	Key        string // optional key name (e.g. KV key Name, or run/idem key)
	ShardKind  string // "run", "idem", "kv"
	Op         string // "kv_get", "kv_set", "create_run", "idem_claim", etc.
	IsWrite    bool
	IsError    bool
	ErrReason  string // e.g. "overlay_full", "limit_exceeded", "too_large", "timeout"
	ReadBytes  int64
	WriteBytes int64
	KeyHash    uint64 // precomputed hash for HLL12 (computed via FNV-1a if 0)
}

// TrackerOptions configures a Tracker.
type TrackerOptions struct {
	// Window is the duration of one half of the cur/prev sliding window.
	// Values <= 0 default to DefaultWindow (5m), giving a 5-10m effective window.
	Window time.Duration

	// SampleRate records 1 in every SampleRate non-error events, scaling their
	// weights by SampleRate. Values <= 1 default to 1 (record every event).
	SampleRate int64

	// ErrorSampleRate records 1 in every ErrorSampleRate error events, scaling
	// their weights by ErrorSampleRate. Values <= 1 default to 1 (record every
	// error event).
	ErrorSampleRate int64

	// Now optionally seeds the start timestamp of the initial window. When zero,
	// the initial window starts at the timestamp of the first Record or Snapshot
	// call.
	Now time.Time
}

// TopKOptions configures (*Tracker).Snapshot and MergeTopK.
type TopKOptions struct {
	// IncludeLatency selects tenant histograms by default.  function and
	// app filters narrow the samples before the node merges the bins.
	IncludeLatency bool `json:"include_latency,omitempty"`
	// LatencyGroup keeps the app or function ID when merging RPC samples.
	LatencyGroup string `json:"latency_group,omitempty"`
	// WatchID selects only full samples for this watch so the result
	// excludes requests that preceded it in the current window.
	WatchID string `json:"watch_id,omitempty"`
	// TopN is the maximum number of entries returned in each Top-K list.
	// Values <= 0 default to DefaultTopN; values > MaxTopN are capped to MaxTopN.
	TopN int `json:"top_n,omitempty"`
	// Tenant filters all Top-K lists to that tenant when non-empty.
	Tenant string `json:"tenant,omitempty"`
	// FunctionID and AppID limit their respective rankings before the
	// top N cutoff.  the tenant totals still include every function and app.
	FunctionID string `json:"function_id,omitempty"`
	AppID      string `json:"app_id,omitempty"`
	// ShardKind filters all Top-K lists to that shard kind when non-empty.
	ShardKind string `json:"shard_kind,omitempty"`
	// SummaryOnly omits the per-tenant and hot-key heavy-hitter lists,
	// returning only aggregate totals, rates, cardinality, and payload bins.
	SummaryOnly bool `json:"summary_only,omitempty"`
}

// TenantTrafficEntry is one tenant (scoped by ShardKind) in a rolling Top-K
// traffic sketch. EstOps, EstWriteBytes, EstReadBytes, and EstErrors report
// guaranteed observed counts (so EstOps == EstReads + EstWrites is always true),
// and the corresponding *Error fields report the Space-Saving upper-bound
// error, so the true weight for the list's ranking dimension lies in
// [Est, Est + EstError]. Samples is the raw sample count observed since the
// entry entered the sketch.
type TenantTrafficEntry struct {
	FunctionID          string  `json:"function_id,omitempty"`
	AppID               string  `json:"app_id,omitempty"`
	Tenant              string  `json:"tenant"`
	ShardKind           string  `json:"shard_kind,omitempty"`
	EstOps              int64   `json:"est_ops"`
	EstOpsError         int64   `json:"est_ops_error"`
	EstReads            int64   `json:"est_reads"`
	EstWrites           int64   `json:"est_writes"`
	EstErrors           int64   `json:"est_errors"`
	EstErrorsError      int64   `json:"est_errors_error"`
	EstReadBytes        int64   `json:"est_read_bytes"`
	EstWriteBytes       int64   `json:"est_write_bytes"`
	EstWriteBytesError  int64   `json:"est_write_bytes_error"`
	EstReadBytesError   int64   `json:"est_read_bytes_error"`
	MaxPayloadBytes     int64   `json:"max_payload_bytes"`
	Samples             int64   `json:"samples"`
	EstRPS              float64 `json:"est_rps"`
	EstWriteRPS         float64 `json:"est_write_rps"`
	EstReadRPS          float64 `json:"est_read_rps"`
	EstErrorRPS         float64 `json:"est_error_rps"`
	EstWriteBytesPerSec float64 `json:"est_write_bytes_per_sec"`
	EstReadBytesPerSec  float64 `json:"est_read_bytes_per_sec"`
	LastErrReason       string  `json:"last_err_reason,omitempty"`
}

// HotKeyEntry is one hot key in the rolling Top-K traffic sketch. EstOps
// reports the guaranteed observed op count since the entry entered the sketch
// and EstOpsError reports the Space-Saving upper-bound error, so the true op
// count lies in [EstOps, EstOps + EstOpsError].
type HotKeyEntry struct {
	Tenant              string  `json:"tenant"`
	Namespace           string  `json:"namespace,omitempty"`
	Key                 string  `json:"key"`
	ShardKind           string  `json:"shard_kind,omitempty"`
	EstOps              int64   `json:"est_ops"`
	EstOpsError         int64   `json:"est_ops_error"`
	EstReadBytes        int64   `json:"est_read_bytes"`
	EstWriteBytes       int64   `json:"est_write_bytes"`
	EstErrors           int64   `json:"est_errors"`
	Samples             int64   `json:"samples"`
	EstRPS              float64 `json:"est_rps"`
	EstWriteBytesPerSec float64 `json:"est_write_bytes_per_sec"`
	EstReadBytesPerSec  float64 `json:"est_read_bytes_per_sec"`
}

// TopKSnapshot is a point-in-time snapshot of a tracker's (or merged trackers')
// rolling heavy hitters, unique key cardinality estimate, and payload-size
// distribution.
type TopKSnapshot struct {
	Latency          []LatencyEntry `json:"latency,omitempty"`
	Slowest          []LatencyEntry `json:"slowest,omitempty"`
	LatencySupported bool           `json:"latency_supported,omitempty"`
	LatencyPartial   bool           `json:"latency_partial,omitempty"`

	WindowSeconds       float64 `json:"window_seconds"`
	RollingUniqueKeys   uint64  `json:"rolling_unique_keys"`
	TotalOps            int64   `json:"total_ops"`
	TotalReads          int64   `json:"total_reads"`
	TotalWrites         int64   `json:"total_writes"`
	TotalErrors         int64   `json:"total_errors"`
	TotalReadBytes      int64   `json:"total_read_bytes"`
	TotalWriteBytes     int64   `json:"total_write_bytes"`
	EstRPS              float64 `json:"est_rps"`
	EstWriteBytesPerSec float64 `json:"est_write_bytes_per_sec"`
	EstReadBytesPerSec  float64 `json:"est_read_bytes_per_sec"`
	EstErrorRPS         float64 `json:"est_error_rps"`

	PayloadBytesBins [16]int64 `json:"payload_bytes_bins"`
	MaxPayloadBytes  int64     `json:"max_payload_bytes"`

	TopTenantsByOps        []TenantTrafficEntry `json:"top_tenants_by_ops"`
	TopTenantsByWriteBytes []TenantTrafficEntry `json:"top_tenants_by_write_bytes"`
	TopTenantsByReadBytes  []TenantTrafficEntry `json:"top_tenants_by_read_bytes"`
	TopTenantsByErrors     []TenantTrafficEntry `json:"top_tenants_by_errors"`
	TopFunctionsByOps      []TenantTrafficEntry `json:"top_functions_by_ops,omitempty"`
	TopAppsByOps           []TenantTrafficEntry `json:"top_apps_by_ops,omitempty"`
	TopHotKeys             []HotKeyEntry        `json:"top_hot_keys"`
}

type tenantKey struct {
	functionID string
	appID      string
	tenant     string
	shardKind  string
}

func (k tenantKey) matches(opts TopKOptions) bool {
	return (opts.Tenant == "" || k.tenant == opts.Tenant) &&
		(opts.ShardKind == "" || k.shardKind == opts.ShardKind) &&
		(k.functionID == "" || opts.FunctionID == "" || k.functionID == opts.FunctionID) &&
		(k.appID == "" || opts.AppID == "" || k.appID == opts.AppID)
}

type hotKey struct {
	tenant    string
	namespace string
	key       string
	shardKind string
}

type tenantDelta struct {
	ops           int64
	reads         int64
	writes        int64
	errors        int64
	readBytes     int64
	writeBytes    int64
	payloadBytes  int64
	lastErrReason string
}

type tenantEntry struct {
	key             tenantKey
	primary         int64
	primaryErr      int64
	ops             int64
	reads           int64
	writes          int64
	errors          int64
	readBytes       int64
	writeBytes      int64
	maxPayloadBytes int64
	samples         int64
	lastErrReason   string
}

// tenantSketch is a fixed-capacity Space-Saving heavy-hitter sketch with zero
// heap allocations on update.
type tenantSketch struct {
	entries [topKCapacity]tenantEntry
	n       int
}

func (s *tenantSketch) add(key tenantKey, primaryDelta int64, delta tenantDelta) {
	for i := 0; i < s.n; i++ {
		if s.entries[i].key == key {
			e := &s.entries[i]
			e.primary += primaryDelta
			e.ops += delta.ops
			e.reads += delta.reads
			e.writes += delta.writes
			e.errors += delta.errors
			e.readBytes += delta.readBytes
			e.writeBytes += delta.writeBytes
			if delta.payloadBytes > e.maxPayloadBytes {
				e.maxPayloadBytes = delta.payloadBytes
			}
			e.samples++
			if delta.lastErrReason != "" {
				e.lastErrReason = delta.lastErrReason
			}
			return
		}
	}
	if s.n < topKCapacity {
		s.entries[s.n] = tenantEntry{
			key:             key,
			primary:         primaryDelta,
			ops:             delta.ops,
			reads:           delta.reads,
			writes:          delta.writes,
			errors:          delta.errors,
			readBytes:       delta.readBytes,
			writeBytes:      delta.writeBytes,
			maxPayloadBytes: delta.payloadBytes,
			samples:         1,
			lastErrReason:   delta.lastErrReason,
		}
		s.n++
		return
	}
	minIdx := 0
	for i := 1; i < topKCapacity; i++ {
		if s.entries[i].primary < s.entries[minIdx].primary ||
			(s.entries[i].primary == s.entries[minIdx].primary && s.entries[i].samples < s.entries[minIdx].samples) {
			minIdx = i
		}
	}
	inherited := s.entries[minIdx].primary
	s.entries[minIdx] = tenantEntry{
		key:             key,
		primary:         inherited + primaryDelta,
		primaryErr:      inherited,
		ops:             delta.ops,
		reads:           delta.reads,
		writes:          delta.writes,
		errors:          delta.errors,
		readBytes:       delta.readBytes,
		writeBytes:      delta.writeBytes,
		maxPayloadBytes: delta.payloadBytes,
		samples:         1,
		lastErrReason:   delta.lastErrReason,
	}
}

type hotKeyEntry struct {
	key        hotKey
	primary    int64 // Space-Saving upper bound (ops + opsErr) used for eviction ordering
	ops        int64 // guaranteed observed ops since entry entered sketch
	opsErr     int64 // Space-Saving upper-bound error inherited on eviction
	readBytes  int64
	writeBytes int64
	errors     int64
	samples    int64
}

type hotKeySketch struct {
	entries [topKCapacity]hotKeyEntry
	n       int
}

func (s *hotKeySketch) add(key hotKey, opsDelta, readBytesDelta, writeBytesDelta, errorsDelta int64) {
	for i := 0; i < s.n; i++ {
		if s.entries[i].key == key {
			e := &s.entries[i]
			e.primary += opsDelta
			e.ops += opsDelta
			e.readBytes += readBytesDelta
			e.writeBytes += writeBytesDelta
			e.errors += errorsDelta
			e.samples++
			return
		}
	}
	if s.n < topKCapacity {
		s.entries[s.n] = hotKeyEntry{
			key:        key,
			primary:    opsDelta,
			ops:        opsDelta,
			readBytes:  readBytesDelta,
			writeBytes: writeBytesDelta,
			errors:     errorsDelta,
			samples:    1,
		}
		s.n++
		return
	}
	minIdx := 0
	for i := 1; i < topKCapacity; i++ {
		if s.entries[i].primary < s.entries[minIdx].primary ||
			(s.entries[i].primary == s.entries[minIdx].primary && s.entries[i].errors < s.entries[minIdx].errors) {
			minIdx = i
		}
	}
	inherited := s.entries[minIdx].primary
	s.entries[minIdx] = hotKeyEntry{
		key:        key,
		primary:    inherited + opsDelta,
		ops:        opsDelta,
		opsErr:     inherited,
		readBytes:  readBytesDelta,
		writeBytes: writeBytesDelta,
		errors:     errorsDelta,
		samples:    1,
	}
}

// hll12 is a 12-bit HyperLogLog (4096 registers) with linear counting for
// small cardinalities and zero allocations on update.
type hll12 struct {
	regs [hllM]uint8
}

func (h *hll12) add(hash uint64) {
	idx := hash >> (64 - hllP)
	// Set the bit right below the remaining (64-hllP) bits so LeadingZeros64
	// is bounded to [0, 64-hllP] and rho is in [1, 64-hllP+1].
	w := (hash << hllP) | (uint64(1) << (hllP - 1))
	rho := uint8(bits.LeadingZeros64(w)) + 1
	if rho > h.regs[idx] {
		h.regs[idx] = rho
	}
}

func (h *hll12) mergeFrom(other *hll12) {
	for i := range h.regs {
		if other.regs[i] > h.regs[i] {
			h.regs[i] = other.regs[i]
		}
	}
}

func (h *hll12) count() uint64 {
	var sum float64
	var zeros int
	for _, r := range h.regs {
		if r == 0 {
			zeros++
			sum += 1.0
		} else {
			sum += math.Ldexp(1.0, -int(r))
		}
	}
	est := hllAlpha12 * float64(hllM) * float64(hllM) / sum
	if est <= 2.5*float64(hllM) && zeros > 0 {
		est = float64(hllM) * math.Log(float64(hllM)/float64(zeros))
	}
	return uint64(math.Round(est))
}

func splitmix64(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

func fnvAddString(h uint64, s string) uint64 {
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= fnvPrime64
	}
	h ^= 0x1f
	h *= fnvPrime64
	return h
}

func hashEventKey(ev Event) uint64 {
	if ev.KeyHash != 0 {
		return splitmix64(ev.KeyHash)
	}
	h := uint64(fnvOffset64)
	h = fnvAddString(h, ev.ShardKind)
	h = fnvAddString(h, ev.Tenant)
	h = fnvAddString(h, ev.Namespace)
	h = fnvAddString(h, ev.Key)
	return splitmix64(h)
}

type windowState struct {
	timing              latencyWindow
	tenantsByOps        tenantSketch
	tenantsByWriteBytes tenantSketch
	tenantsByReadBytes  tenantSketch
	tenantsByErrors     tenantSketch
	functionsByOps      tenantSketch
	appsByOps           tenantSketch
	hotKeys             hotKeySketch
	hll                 hll12

	totalOps         int64
	totalReads       int64
	totalWrites      int64
	totalErrors      int64
	totalReadBytes   int64
	totalWriteBytes  int64
	payloadBytesBins [16]int64
	maxPayloadBytes  int64
}

func (w *windowState) reset() {
	w.timing.reset()
	*w = windowState{timing: w.timing}
}

// Tracker maintains bounded-memory rolling Top-K heavy hitters, unique key
// cardinality, and payload-size histograms over a two-bucket sliding window.
type Tracker struct {
	windowMS        int64
	sampleRate      int64
	errorSampleRate int64

	sampleSeq atomic.Uint64
	errSeq    atomic.Uint64

	mu          sync.Mutex
	initialized bool
	curStartMS  int64
	hasPrev     bool
	cur         *windowState
	prev        *windowState
}

// NewTracker constructs a Tracker with the provided options.
func NewTracker(opts TrackerOptions) *Tracker {
	window := opts.Window
	if window <= 0 {
		window = DefaultWindow
	}
	windowMS := int64(window / time.Millisecond)
	if windowMS <= 0 {
		windowMS = 1
	}
	sampleRate := opts.SampleRate
	if sampleRate < 1 {
		sampleRate = 1
	}
	errSampleRate := opts.ErrorSampleRate
	if errSampleRate < 1 {
		errSampleRate = 1
	}
	tr := &Tracker{
		windowMS:        windowMS,
		sampleRate:      sampleRate,
		errorSampleRate: errSampleRate,
		cur:             &windowState{},
		prev:            &windowState{},
	}
	if !opts.Now.IsZero() {
		tr.curStartMS = opts.Now.UnixMilli()
		tr.initialized = true
	}
	return tr
}

func (t *Tracker) rotateLocked(nowMS int64) {
	if !t.initialized {
		t.curStartMS = nowMS
		t.initialized = true
		return
	}
	elapsed := nowMS - t.curStartMS
	if elapsed < t.windowMS {
		return
	}
	if elapsed >= 2*t.windowMS {
		t.prev.reset()
		t.cur.reset()
		t.hasPrev = false
		t.curStartMS = nowMS
	} else {
		t.prev, t.cur = t.cur, t.prev
		t.cur.reset()
		t.hasPrev = true
		t.curStartMS += t.windowMS
	}
}

// ShouldSample decides lock-free whether an operation should be recorded into
// the Tracker. When selected, it returns the sample weight (> 0) and true;
// when skipped, it returns (0, false) without acquiring locks or reading a clock.
// Callers on hot paths can gate string formatting and clock reads behind
// ShouldSample and pass the returned weight to RecordSampled.
func (t *Tracker) ShouldSample(isError bool) (weight int64, ok bool) {
	if t == nil {
		return 0, false
	}
	if isError {
		if t.errorSampleRate <= 1 {
			return 1, true
		}
		if (t.errSeq.Add(1)-1)%uint64(t.errorSampleRate) != 0 {
			return 0, false
		}
		return t.errorSampleRate, true
	}
	if t.sampleRate <= 1 {
		return 1, true
	}
	if (t.sampleSeq.Add(1)-1)%uint64(t.sampleRate) != 0 {
		return 0, false
	}
	return t.sampleRate, true
}

// Record ingests a single statestore operation into the rolling window,
// applying the tracker's configured sampling rates.
// Safe for concurrent callers; performs zero heap allocations in steady state.
func (t *Tracker) Record(now time.Time, ev Event) {
	if t == nil {
		return
	}
	weight, ok := t.ShouldSample(ev.IsError)
	if !ok {
		return
	}
	t.recordWithWeight(now, ev, weight)
}

// RecordSampled ingests a pre-sampled statestore operation with the given
// positive sample weight (typically obtained from ShouldSample). If weight <= 0
// it defaults to 1. Safe for concurrent callers; performs zero heap allocations
// in steady state.
func (t *Tracker) RecordSampled(now time.Time, ev Event, weight int64) {
	if t == nil {
		return
	}
	if weight <= 0 {
		weight = 1
	}
	t.recordWithWeight(now, ev, weight)
}

func (t *Tracker) recordWithWeight(now time.Time, ev Event, weight int64) {
	if now.IsZero() {
		now = time.Now()
	}
	nowMS := now.UnixMilli()

	readBytes := max(ev.ReadBytes, 0)
	writeBytes := max(ev.WriteBytes, 0)
	payloadBytes := max(readBytes, writeBytes)
	bin := PayloadBytesBin(payloadBytes)

	opsDelta := weight
	var readsDelta, writesDelta, errorsDelta int64
	if ev.IsWrite {
		writesDelta = weight
	} else {
		readsDelta = weight
	}
	if ev.IsError {
		errorsDelta = weight
	}
	readBytesDelta := readBytes * weight
	writeBytesDelta := writeBytes * weight

	hasKey := ev.KeyHash != 0 || ev.Key != ""
	var keyHash uint64
	if hasKey {
		keyHash = hashEventKey(ev)
	}

	var lastErrReason string
	if ev.IsError {
		lastErrReason = ev.ErrReason
	}

	delta := tenantDelta{
		ops:           opsDelta,
		reads:         readsDelta,
		writes:        writesDelta,
		errors:        errorsDelta,
		readBytes:     readBytesDelta,
		writeBytes:    writeBytesDelta,
		payloadBytes:  payloadBytes,
		lastErrReason: lastErrReason,
	}

	t.mu.Lock()
	t.rotateLocked(nowMS)

	cur := t.cur
	cur.timing.observe(ev, weight, false)
	cur.totalOps += opsDelta
	cur.totalReads += readsDelta
	cur.totalWrites += writesDelta
	cur.totalErrors += errorsDelta
	cur.totalReadBytes += readBytesDelta
	cur.totalWriteBytes += writeBytesDelta
	cur.payloadBytesBins[bin] += weight
	if payloadBytes > cur.maxPayloadBytes {
		cur.maxPayloadBytes = payloadBytes
	}
	if hasKey {
		cur.hll.add(keyHash)
	}
	if ev.Tenant != "" {
		tk := tenantKey{tenant: ev.Tenant, shardKind: ev.ShardKind}
		cur.tenantsByOps.add(tk, opsDelta, delta)
		if writeBytesDelta > 0 {
			cur.tenantsByWriteBytes.add(tk, writeBytesDelta, delta)
		}
		if readBytesDelta > 0 {
			cur.tenantsByReadBytes.add(tk, readBytesDelta, delta)
		}
		if errorsDelta > 0 {
			cur.tenantsByErrors.add(tk, errorsDelta, delta)
		}
	}
	// separate sketches keep a busy tenant in the rankings even when
	// its calls span more functions than the sketch can hold.
	if ev.FunctionID != "" {
		cur.functionsByOps.add(tenantKey{tenant: ev.Tenant, shardKind: ev.ShardKind, functionID: ev.FunctionID}, opsDelta, delta)
	}
	if ev.AppID != "" {
		cur.appsByOps.add(tenantKey{tenant: ev.Tenant, shardKind: ev.ShardKind, appID: ev.AppID}, opsDelta, delta)
	}
	if ev.Key != "" {
		hk := hotKey{
			tenant:    ev.Tenant,
			namespace: ev.Namespace,
			key:       ev.Key,
			shardKind: ev.ShardKind,
		}
		cur.hotKeys.add(hk, opsDelta, readBytesDelta, writeBytesDelta, errorsDelta)
	}
	t.mu.Unlock()
}

func normalizeTopN(n int) int {
	if n <= 0 {
		return DefaultTopN
	}
	if n > MaxTopN {
		return MaxTopN
	}
	return n
}

type rankMode uint8

const (
	rankByOps rankMode = iota
	rankByWriteBytes
	rankByReadBytes
	rankByErrors
)

type tenantAccum struct {
	primaryErr      int64
	ops             int64
	reads           int64
	writes          int64
	errors          int64
	readBytes       int64
	writeBytes      int64
	maxPayloadBytes int64
	samples         int64
	lastErrReason   string
}

func buildTenantEntries(cur, prev *tenantSketch, hasPrev bool, mode rankMode, opts TopKOptions, topN int, windowSec float64) []TenantTrafficEntry {
	capHint := cur.n
	if hasPrev {
		capHint += prev.n
	}
	if capHint == 0 {
		return nil
	}

	accMap := make(map[tenantKey]tenantAccum, capHint)
	addSketch := func(ss *tenantSketch) {
		for i := 0; i < ss.n; i++ {
			e := ss.entries[i]
			if !e.key.matches(opts) {
				continue
			}
			a := accMap[e.key]
			a.primaryErr += e.primaryErr
			a.ops += e.ops
			a.reads += e.reads
			a.writes += e.writes
			a.errors += e.errors
			a.readBytes += e.readBytes
			a.writeBytes += e.writeBytes
			if e.maxPayloadBytes > a.maxPayloadBytes {
				a.maxPayloadBytes = e.maxPayloadBytes
			}
			a.samples += e.samples
			if e.lastErrReason != "" {
				a.lastErrReason = e.lastErrReason
			}
			accMap[e.key] = a
		}
	}

	// Process prev before cur so LastErrReason reflects the most recent window.
	if hasPrev {
		addSketch(prev)
	}
	addSketch(cur)

	if len(accMap) == 0 {
		return nil
	}

	out := make([]TenantTrafficEntry, 0, len(accMap))
	for k, a := range accMap {
		entry := TenantTrafficEntry{
			FunctionID:      k.functionID,
			AppID:           k.appID,
			Tenant:          k.tenant,
			ShardKind:       k.shardKind,
			EstOps:          a.ops,
			EstReads:        a.reads,
			EstWrites:       a.writes,
			EstErrors:       a.errors,
			EstReadBytes:    a.readBytes,
			EstWriteBytes:   a.writeBytes,
			MaxPayloadBytes: a.maxPayloadBytes,
			Samples:         a.samples,
			LastErrReason:   a.lastErrReason,
		}
		switch mode {
		case rankByOps:
			entry.EstOpsError = a.primaryErr
		case rankByWriteBytes:
			entry.EstWriteBytesError = a.primaryErr
		case rankByReadBytes:
			entry.EstReadBytesError = a.primaryErr
		case rankByErrors:
			entry.EstErrorsError = a.primaryErr
		}
		computeTenantRates(&entry, windowSec)
		out = append(out, entry)
	}

	sortTenantEntries(out, mode)
	if len(out) > topN {
		out = out[:topN]
	}
	return out
}

func computeTenantRates(e *TenantTrafficEntry, windowSec float64) {
	e.EstRPS = float64(e.EstOps) / windowSec
	e.EstWriteRPS = float64(e.EstWrites) / windowSec
	e.EstReadRPS = float64(e.EstReads) / windowSec
	e.EstErrorRPS = float64(e.EstErrors) / windowSec
	e.EstWriteBytesPerSec = float64(e.EstWriteBytes) / windowSec
	e.EstReadBytesPerSec = float64(e.EstReadBytes) / windowSec
}

func computeHotKeyRates(e *HotKeyEntry, windowSec float64) {
	e.EstRPS = float64(e.EstOps) / windowSec
	e.EstWriteBytesPerSec = float64(e.EstWriteBytes) / windowSec
	e.EstReadBytesPerSec = float64(e.EstReadBytes) / windowSec
}

// Snapshot returns a point-in-time snapshot of rolling heavy hitters, unique
// key cardinality, and payload-size histograms. Safe to call concurrently with
// Record.
func (t *Tracker) Snapshot(now time.Time, opts TopKOptions) TopKSnapshot {
	if t == nil {
		return TopKSnapshot{}
	}
	if now.IsZero() {
		now = time.Now()
	}
	topN := normalizeTopN(opts.TopN)
	nowMS := now.UnixMilli()

	// Copy out window state under the mutex so sorting and map assembly happen
	// without blocking Record.
	t.mu.Lock()
	t.rotateLocked(nowMS)

	elapsedMS := max(nowMS-t.curStartMS, 0)
	totalMS := elapsedMS
	hasPrev := t.hasPrev
	if hasPrev {
		totalMS += t.windowMS
	}

	cur := *t.cur
	var prev windowState
	if hasPrev {
		prev = *t.prev
	}
	var timings []LatencyEntry
	var partial bool
	if opts.IncludeLatency && !opts.SummaryOnly {
		timings, partial = cur.timing.copyMatching(timings, opts)
		if hasPrev {
			var prevPartial bool
			timings, prevPartial = prev.timing.copyMatching(timings, opts)
			partial = partial || prevPartial
		}
	}
	t.mu.Unlock()

	windowSec := float64(totalMS) / 1000.0
	if windowSec < 1.0 {
		windowSec = 1.0
	}

	mergedHLL := cur.hll
	snap := TopKSnapshot{
		WindowSeconds:    windowSec,
		TotalOps:         cur.totalOps,
		TotalReads:       cur.totalReads,
		TotalWrites:      cur.totalWrites,
		TotalErrors:      cur.totalErrors,
		TotalReadBytes:   cur.totalReadBytes,
		TotalWriteBytes:  cur.totalWriteBytes,
		PayloadBytesBins: cur.payloadBytesBins,
		MaxPayloadBytes:  cur.maxPayloadBytes,
	}
	if hasPrev {
		mergedHLL.mergeFrom(&prev.hll)
		snap.TotalOps += prev.totalOps
		snap.TotalReads += prev.totalReads
		snap.TotalWrites += prev.totalWrites
		snap.TotalErrors += prev.totalErrors
		snap.TotalReadBytes += prev.totalReadBytes
		snap.TotalWriteBytes += prev.totalWriteBytes
		for b := range snap.PayloadBytesBins {
			snap.PayloadBytesBins[b] += prev.payloadBytesBins[b]
		}
		if prev.maxPayloadBytes > snap.MaxPayloadBytes {
			snap.MaxPayloadBytes = prev.maxPayloadBytes
		}
	}

	snap.RollingUniqueKeys = mergedHLL.count()
	snap.EstRPS = float64(snap.TotalOps) / windowSec
	snap.EstWriteBytesPerSec = float64(snap.TotalWriteBytes) / windowSec
	snap.EstReadBytesPerSec = float64(snap.TotalReadBytes) / windowSec
	snap.EstErrorRPS = float64(snap.TotalErrors) / windowSec

	if opts.SummaryOnly {
		return snap
	}
	if opts.IncludeLatency {
		snap.LatencyPartial = partial
		snap.mergeLatency([]TopKSnapshot{{LatencySupported: true, Latency: timings}}, opts)
	}

	snap.TopTenantsByOps = buildTenantEntries(&cur.tenantsByOps, &prev.tenantsByOps, hasPrev, rankByOps, opts, topN, windowSec)
	snap.TopTenantsByWriteBytes = buildTenantEntries(&cur.tenantsByWriteBytes, &prev.tenantsByWriteBytes, hasPrev, rankByWriteBytes, opts, topN, windowSec)
	snap.TopTenantsByReadBytes = buildTenantEntries(&cur.tenantsByReadBytes, &prev.tenantsByReadBytes, hasPrev, rankByReadBytes, opts, topN, windowSec)
	snap.TopTenantsByErrors = buildTenantEntries(&cur.tenantsByErrors, &prev.tenantsByErrors, hasPrev, rankByErrors, opts, topN, windowSec)

	snap.TopFunctionsByOps = buildTenantEntries(&cur.functionsByOps, &prev.functionsByOps, hasPrev, rankByOps, opts, topN, windowSec)
	snap.TopAppsByOps = buildTenantEntries(&cur.appsByOps, &prev.appsByOps, hasPrev, rankByOps, opts, topN, windowSec)

	keyCap := cur.hotKeys.n
	if hasPrev {
		keyCap += prev.hotKeys.n
	}
	if keyCap > 0 {
		type keyTotals struct {
			ops        int64
			opsErr     int64
			readBytes  int64
			writeBytes int64
			errors     int64
			samples    int64
		}
		keyMap := make(map[hotKey]keyTotals, keyCap)
		addKeys := func(ss *hotKeySketch) {
			for i := 0; i < ss.n; i++ {
				e := ss.entries[i]
				if opts.Tenant != "" && e.key.tenant != opts.Tenant {
					continue
				}
				if opts.ShardKind != "" && e.key.shardKind != opts.ShardKind {
					continue
				}
				v := keyMap[e.key]
				v.ops += e.ops
				v.opsErr += e.opsErr
				v.readBytes += e.readBytes
				v.writeBytes += e.writeBytes
				v.errors += e.errors
				v.samples += e.samples
				keyMap[e.key] = v
			}
		}
		if hasPrev {
			addKeys(&prev.hotKeys)
		}
		addKeys(&cur.hotKeys)

		if len(keyMap) > 0 {
			snap.TopHotKeys = make([]HotKeyEntry, 0, len(keyMap))
			for k, v := range keyMap {
				entry := HotKeyEntry{
					Tenant:        k.tenant,
					Namespace:     k.namespace,
					Key:           k.key,
					ShardKind:     k.shardKind,
					EstOps:        v.ops,
					EstOpsError:   v.opsErr,
					EstReadBytes:  v.readBytes,
					EstWriteBytes: v.writeBytes,
					EstErrors:     v.errors,
					Samples:       v.samples,
				}
				computeHotKeyRates(&entry, windowSec)
				snap.TopHotKeys = append(snap.TopHotKeys, entry)
			}
			sortHotKeys(snap.TopHotKeys)
			if len(snap.TopHotKeys) > topN {
				snap.TopHotKeys = snap.TopHotKeys[:topN]
			}
		}
	}

	return snap
}

func mergeTenantList(dst map[tenantKey]*TenantTrafficEntry, src []TenantTrafficEntry, opts TopKOptions) {
	for _, e := range src {
		k := tenantKey{tenant: e.Tenant, shardKind: e.ShardKind, functionID: e.FunctionID, appID: e.AppID}
		if !k.matches(opts) {
			continue
		}
		cur := dst[k]
		if cur == nil {
			cp := e
			dst[k] = &cp
			continue
		}
		cur.EstOps += e.EstOps
		cur.EstOpsError += e.EstOpsError
		cur.EstReads += e.EstReads
		cur.EstWrites += e.EstWrites
		cur.EstErrors += e.EstErrors
		cur.EstErrorsError += e.EstErrorsError
		cur.EstReadBytes += e.EstReadBytes
		cur.EstReadBytesError += e.EstReadBytesError
		cur.EstWriteBytes += e.EstWriteBytes
		cur.EstWriteBytesError += e.EstWriteBytesError
		if e.MaxPayloadBytes > cur.MaxPayloadBytes {
			cur.MaxPayloadBytes = e.MaxPayloadBytes
		}
		cur.Samples += e.Samples
		if e.LastErrReason != "" {
			cur.LastErrReason = e.LastErrReason
		}
	}
}

func finalizeTenantList(m map[tenantKey]*TenantTrafficEntry, mode rankMode, topN int, rateWindow float64) []TenantTrafficEntry {
	if len(m) == 0 {
		return nil
	}
	out := make([]TenantTrafficEntry, 0, len(m))
	for _, e := range m {
		cp := *e
		computeTenantRates(&cp, rateWindow)
		out = append(out, cp)
	}
	sortTenantEntries(out, mode)
	if len(out) > topN {
		out = out[:topN]
	}
	return out
}

// MergeTopK merges multiple shard or node TopKSnapshots into a single combined
// snapshot filtered by opts and truncated to opts.TopN entries per list.
func MergeTopK(snaps []TopKSnapshot, opts TopKOptions) TopKSnapshot {
	if len(snaps) == 0 {
		return TopKSnapshot{}
	}
	topN := normalizeTopN(opts.TopN)

	var out TopKSnapshot
	byOps := make(map[tenantKey]*TenantTrafficEntry)
	byWriteBytes := make(map[tenantKey]*TenantTrafficEntry)
	byReadBytes := make(map[tenantKey]*TenantTrafficEntry)
	byErrors := make(map[tenantKey]*TenantTrafficEntry)
	functions := make(map[tenantKey]*TenantTrafficEntry)
	apps := make(map[tenantKey]*TenantTrafficEntry)
	hotKeys := make(map[hotKey]*HotKeyEntry)

	for i := range snaps {
		s := &snaps[i]
		if s.WindowSeconds > out.WindowSeconds {
			out.WindowSeconds = s.WindowSeconds
		}
		out.RollingUniqueKeys += s.RollingUniqueKeys
		out.TotalOps += s.TotalOps
		out.TotalReads += s.TotalReads
		out.TotalWrites += s.TotalWrites
		out.TotalErrors += s.TotalErrors
		out.TotalReadBytes += s.TotalReadBytes
		out.TotalWriteBytes += s.TotalWriteBytes
		for b := range out.PayloadBytesBins {
			out.PayloadBytesBins[b] += s.PayloadBytesBins[b]
		}
		if s.MaxPayloadBytes > out.MaxPayloadBytes {
			out.MaxPayloadBytes = s.MaxPayloadBytes
		}

		if opts.SummaryOnly {
			continue
		}

		mergeTenantList(byOps, s.TopTenantsByOps, opts)
		mergeTenantList(byWriteBytes, s.TopTenantsByWriteBytes, opts)
		mergeTenantList(byReadBytes, s.TopTenantsByReadBytes, opts)
		mergeTenantList(byErrors, s.TopTenantsByErrors, opts)
		mergeTenantList(functions, s.TopFunctionsByOps, opts)
		mergeTenantList(apps, s.TopAppsByOps, opts)

		for _, e := range s.TopHotKeys {
			if opts.Tenant != "" && e.Tenant != opts.Tenant {
				continue
			}
			if opts.ShardKind != "" && e.ShardKind != opts.ShardKind {
				continue
			}
			k := hotKey{
				tenant:    e.Tenant,
				namespace: e.Namespace,
				key:       e.Key,
				shardKind: e.ShardKind,
			}
			cur := hotKeys[k]
			if cur == nil {
				cp := e
				hotKeys[k] = &cp
				continue
			}
			cur.EstOps += e.EstOps
			cur.EstOpsError += e.EstOpsError
			cur.EstReadBytes += e.EstReadBytes
			cur.EstWriteBytes += e.EstWriteBytes
			cur.EstErrors += e.EstErrors
			cur.Samples += e.Samples
		}
	}

	rateWindow := out.WindowSeconds
	if rateWindow < 1.0 {
		rateWindow = 1.0
	}
	out.EstRPS = float64(out.TotalOps) / rateWindow
	out.EstWriteBytesPerSec = float64(out.TotalWriteBytes) / rateWindow
	out.EstReadBytesPerSec = float64(out.TotalReadBytes) / rateWindow
	out.EstErrorRPS = float64(out.TotalErrors) / rateWindow

	if opts.SummaryOnly {
		return out
	}
	if opts.IncludeLatency {
		out.mergeLatency(snaps, opts)
	}

	out.TopTenantsByOps = finalizeTenantList(byOps, rankByOps, topN, rateWindow)
	out.TopTenantsByWriteBytes = finalizeTenantList(byWriteBytes, rankByWriteBytes, topN, rateWindow)
	out.TopTenantsByReadBytes = finalizeTenantList(byReadBytes, rankByReadBytes, topN, rateWindow)
	out.TopTenantsByErrors = finalizeTenantList(byErrors, rankByErrors, topN, rateWindow)
	out.TopFunctionsByOps = finalizeTenantList(functions, rankByOps, topN, rateWindow)
	out.TopAppsByOps = finalizeTenantList(apps, rankByOps, topN, rateWindow)

	if len(hotKeys) > 0 {
		out.TopHotKeys = make([]HotKeyEntry, 0, len(hotKeys))
		for _, e := range hotKeys {
			cp := *e
			computeHotKeyRates(&cp, rateWindow)
			out.TopHotKeys = append(out.TopHotKeys, cp)
		}
		sortHotKeys(out.TopHotKeys)
		if len(out.TopHotKeys) > topN {
			out.TopHotKeys = out.TopHotKeys[:topN]
		}
	}

	return out
}

func compareObserved(aVal, aErr, aSamples, bVal, bErr, bSamples int64) int {
	// Rank by guaranteed observed count first so a quiet key that just evicted
	// a busy slot cannot outrank genuinely heavy keys. When observed counts tie,
	// break ties by the Space-Saving upper bound (val + err, equivalent to
	// comparing err without overflow risk) and then raw sample count.
	if c := cmp.Compare(bVal, aVal); c != 0 {
		return c
	}
	if c := cmp.Compare(bErr, aErr); c != 0 {
		return c
	}
	return cmp.Compare(bSamples, aSamples)
}

func sortTenantEntries(s []TenantTrafficEntry, mode rankMode) {
	slices.SortFunc(s, func(a, b TenantTrafficEntry) int {
		var c int
		switch mode {
		case rankByOps:
			c = compareObserved(a.EstOps, a.EstOpsError, a.Samples, b.EstOps, b.EstOpsError, b.Samples)
		case rankByWriteBytes:
			c = compareObserved(a.EstWriteBytes, a.EstWriteBytesError, a.Samples, b.EstWriteBytes, b.EstWriteBytesError, b.Samples)
		case rankByReadBytes:
			c = compareObserved(a.EstReadBytes, a.EstReadBytesError, a.Samples, b.EstReadBytes, b.EstReadBytesError, b.Samples)
		case rankByErrors:
			c = compareObserved(a.EstErrors, a.EstErrorsError, a.Samples, b.EstErrors, b.EstErrorsError, b.Samples)
		}
		if c != 0 {
			return c
		}
		if c := cmp.Compare(a.Tenant, b.Tenant); c != 0 {
			return c
		}
		if c := cmp.Compare(a.FunctionID, b.FunctionID); c != 0 {
			return c
		}
		if c := cmp.Compare(a.AppID, b.AppID); c != 0 {
			return c
		}
		return cmp.Compare(a.ShardKind, b.ShardKind)
	})
}

func sortHotKeys(s []HotKeyEntry) {
	slices.SortFunc(s, func(a, b HotKeyEntry) int {
		if c := compareObserved(a.EstOps, a.EstOpsError, a.Samples, b.EstOps, b.EstOpsError, b.Samples); c != 0 {
			return c
		}
		if c := cmp.Compare(b.EstErrors, a.EstErrors); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Tenant, b.Tenant); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Namespace, b.Namespace); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Key, b.Key); c != 0 {
			return c
		}
		return cmp.Compare(a.ShardKind, b.ShardKind)
	})
}

// FormatTenantBytes formats a 32-byte tenant identifier deterministically into
// a human-readable string:
//   - all-zero returns ""
//   - printable ASCII (with optional trailing zero padding) returns the trimmed string
//   - a 16-byte binary UUID in b[0:16] with zero-padded b[16:32] returns standard
//     lowercase hyphenated UUID format
//   - any other binary value returns lowercase hex with trailing zero padding stripped
func FormatTenantBytes(b [32]byte) string {
	end := len(b)
	for end > 0 && b[end-1] == 0 {
		end--
	}
	if end == 0 {
		return ""
	}

	allPrintable := true
	for i := 0; i < end; i++ {
		if b[i] < 0x20 || b[i] > 0x7e {
			allPrintable = false
			break
		}
	}
	if allPrintable {
		return string(b[:end])
	}

	if end <= 16 && (end == 16 || isRFC4122UUID(b[:16])) {
		return formatUUID16(b[:16])
	}

	return hex.EncodeToString(b[:end])
}

func isRFC4122UUID(b []byte) bool {
	ver := b[6] >> 4
	return ver >= 1 && ver <= 8 && (b[8]&0xc0) == 0x80
}

func formatUUID16(b []byte) string {
	var buf [36]byte
	hex.Encode(buf[0:8], b[0:4])
	buf[8] = '-'
	hex.Encode(buf[9:13], b[4:6])
	buf[13] = '-'
	hex.Encode(buf[14:18], b[6:8])
	buf[18] = '-'
	hex.Encode(buf[19:23], b[8:10])
	buf[23] = '-'
	hex.Encode(buf[24:36], b[10:16])
	return string(buf[:])
}
