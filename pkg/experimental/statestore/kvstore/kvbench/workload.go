// Package kvbench provides a deterministic, reusable loop lifecycle workload
// generator, latency/throughput reporting, local Table runners, and a counting
// Pebble VFS wrapper for benchmarking kvengine.Table and future cluster clients.
package kvbench

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// Runner is the minimal KV operation interface exercised by the loop lifecycle
// workload generator. *kvengine.Table satisfies Runner directly, and future
// cluster clients can wrap their RPC methods behind the same interface.
type Runner interface {
	Get(ctx context.Context, k kvstore.Key, dst []byte) (kvstore.Meta, []byte, error)
	Set(ctx context.Context, req kvstore.SetReq) (kvstore.Meta, error)
	Delete(ctx context.Context, req kvstore.DeleteReq) error
	Extend(ctx context.Context, k kvstore.Key, expiresAtMS int64) error
	Push(ctx context.Context, req kvstore.PushReq) (bool, error)
	Peek(ctx context.Context, k kvstore.Key, limit int, maxSeq uint64) ([]kvstore.Item, error)
	Stat(ctx context.Context, k kvstore.Key) (kvstore.ListStat, error)
	Remove(ctx context.Context, req kvstore.RemoveReq) error
	Clear(ctx context.Context, k kvstore.Key) error
}

var _ Runner = (*kvengine.Table)(nil)

// SizeMode controls how loop state value sizes are chosen.
type SizeMode int

const (
	// SizeModeMixed draws from a realistic loop state distribution with a
	// 2 KiB median, 512 KiB p99, and 8 MiB maximum.
	SizeModeMixed SizeMode = iota
	// SizeModeFixed uses Config.FixedSize for every loop state write.
	SizeModeFixed
)

// sizeBucket defines one cumulative probability band (in basis points out of
// 10,000) for SizeModeMixed.
type sizeBucket struct {
	cumBPS int
	size   int
}

// mixedSizeBuckets produces an exact 2 KiB median (50th percentile falls in
// [4500, 7000)), 512 KiB p99 (99th percentile falls in [9800, 9950)), and
// 8 MiB maximum (top 0.1%). Mean value size is ~33.2 KiB.
var mixedSizeBuckets = []sizeBucket{
	{cumBPS: 2000, size: 512},
	{cumBPS: 4500, size: 1 << 10},
	{cumBPS: 7000, size: 2 << 10},
	{cumBPS: 8500, size: 8 << 10},
	{cumBPS: 9500, size: 32 << 10},
	{cumBPS: 9800, size: 128 << 10},
	{cumBPS: 9950, size: 512 << 10},
	{cumBPS: 9990, size: 2 << 20},
	{cumBPS: 10000, size: 8 << 20},
}

// DrawMixedSize maps a uniform basis-point draw in [0, 10000) to its mixed
// workload value size.
func DrawMixedSize(bps int) int {
	for _, b := range mixedSizeBuckets {
		if bps < b.cumBPS {
			return b.size
		}
	}
	return mixedSizeBuckets[len(mixedSizeBuckets)-1].size
}

const (
	// DefaultExtendsPerRun is the default number of Extend calls per loop run.
	DefaultExtendsPerRun = 4
	// DefaultInboxItemBytes is the default payload size of an inbox message.
	DefaultInboxItemBytes = 1 << 10
	// DefaultBaseTTL is the initial TTL set on loop state and inbox entries.
	DefaultBaseTTL = 10 * time.Minute
	// DefaultNumTenants is the default number of distinct tenants.
	DefaultNumTenants = 64
	// payloadSlopBytes is extra pre-generated template capacity so consecutive
	// slices at rotating offsets carry distinct bytes with zero allocations.
	payloadSlopBytes = 64 << 10
)

// PayloadPool contains pre-generated semi-compressible JSON-like payload templates
// per size bucket so hot-path workload execution allocates zero bytes for values.
type PayloadPool struct {
	mu    sync.RWMutex
	pools map[int][]byte
	seed  uint64
}

// NewPayloadPool constructs a deterministic PayloadPool pre-populated with all
// mixed distribution buckets plus any extra sizes requested.
func NewPayloadPool(seed uint64, extraSizes ...int) *PayloadPool {
	p := &PayloadPool{
		pools: make(map[int][]byte, len(mixedSizeBuckets)+len(extraSizes)+1),
		seed:  seed,
	}
	for _, b := range mixedSizeBuckets {
		p.ensure(b.size)
	}
	p.ensure(DefaultInboxItemBytes)
	for _, sz := range extraSizes {
		if sz > 0 {
			p.ensure(sz)
		}
	}
	return p
}

func (p *PayloadPool) ensure(size int) []byte {
	p.mu.RLock()
	buf := p.pools[size]
	p.mu.RUnlock()
	if buf != nil {
		return buf
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if buf = p.pools[size]; buf != nil {
		return buf
	}
	buf = GenerateJSONPayload(p.seed^uint64(size)*0x9e3779b97f4a7c15, size+payloadSlopBytes)
	p.pools[size] = buf
	return buf
}

// Slice returns a read-only slice of exact length size from the pre-generated
// template buffer at a deterministic offset derived from seq. It does not
// allocate once size has been prepared.
func (p *PayloadPool) Slice(size int, seq uint64) []byte {
	if size <= 0 {
		return nil
	}
	buf := p.ensure(size)
	off := int((seq * 4099) % payloadSlopBytes)
	return buf[off : off+size : off+size]
}

const base64Alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"

// GenerateJSONPayload builds a deterministic JSON-like byte slice of length n
// mixing repeated JSON structural keys with high-entropy base64url tokens so
// Snappy compression achieves a realistic ~1.3-1.4x ratio.
func GenerateJSONPayload(seed uint64, n int) []byte {
	if n <= 0 {
		return nil
	}
	out := make([]byte, n)
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))

	// Each record mixes ~66 bytes of repeated JSON structure with ~116 bytes of
	// random base64url payload data so Snappy compresses structural tokens
	// while leaving payload entropy intact (~1.3-1.4x overall ratio).
	const (
		prefix = `{"step":"run_step","status":"completed","attempt":1,"payload":"`
		suffix = `"},`
		tokLen = 116
	)

	pos := 0
	for pos < n {
		k := copy(out[pos:], prefix)
		pos += k
		rem := n - pos
		if rem <= 0 {
			break
		}
		tok := tokLen
		if rem < tok {
			tok = rem
		}
		var r uint64
		bitsLeft := 0
		for i := 0; i < tok; i++ {
			if bitsLeft < 6 {
				r = rng.Uint64()
				bitsLeft = 64
			}
			out[pos+i] = base64Alphabet[r&63]
			r >>= 6
			bitsLeft -= 6
		}
		pos += tok
		if pos < n {
			pos += copy(out[pos:], suffix)
		}
	}
	return out
}

// OpKind identifies an individual KV operation tracked in latency histograms.
type OpKind int

const (
	OpGet OpKind = iota
	OpExtend
	OpSet
	OpPush
	OpStat
	OpRemove
	OpPeek
	OpDelete
	OpClear
	opKindCount
)

// String returns the short name of the operation.
func (k OpKind) String() string {
	switch k {
	case OpGet:
		return "Get"
	case OpExtend:
		return "Extend"
	case OpSet:
		return "Set"
	case OpPush:
		return "Push"
	case OpStat:
		return "Stat"
	case OpRemove:
		return "Remove"
	case OpPeek:
		return "Peek"
	case OpDelete:
		return "Delete"
	case OpClear:
		return "Clear"
	default:
		return fmt.Sprintf("Op(%d)", int(k))
	}
}

// LatencySummary summarizes observed latencies for one operation kind.
type LatencySummary struct {
	Count int
	Min   time.Duration
	P50   time.Duration
	P99   time.Duration
	P999  time.Duration
	Max   time.Duration
	Mean  time.Duration
}

// LatencyRecorder records exact operation durations in nanoseconds. It is not
// safe for concurrent use; parallel workers should each own a recorder and
// combine results with Merge.
type LatencyRecorder struct {
	samples []int64
	sumNS   int64
}

// NewLatencyRecorder returns a LatencyRecorder pre-allocated for capHint ops.
func NewLatencyRecorder(capHint int) LatencyRecorder {
	if capHint < 0 {
		capHint = 0
	}
	return LatencyRecorder{
		samples: make([]int64, 0, capHint),
	}
}

// Record adds one latency observation.
func (r *LatencyRecorder) Record(d time.Duration) {
	ns := d.Nanoseconds()
	r.samples = append(r.samples, ns)
	r.sumNS += ns
}

// Merge appends all observations from other into r.
func (r *LatencyRecorder) Merge(other *LatencyRecorder) {
	r.samples = append(r.samples, other.samples...)
	r.sumNS += other.sumNS
}

// Summary computes exact Min, P50, P99, P999, Max, and Mean without mutating
// the recorded order.
func (r *LatencyRecorder) Summary() LatencySummary {
	n := len(r.samples)
	if n == 0 {
		return LatencySummary{}
	}
	cp := make([]int64, n)
	copy(cp, r.samples)
	slices.Sort(cp)
	pct := func(p float64) time.Duration {
		idx := int(math.Ceil(p*float64(n))) - 1
		if idx < 0 {
			idx = 0
		}
		if idx >= n {
			idx = n - 1
		}
		return time.Duration(cp[idx])
	}
	return LatencySummary{
		Count: n,
		Min:   time.Duration(cp[0]),
		P50:   pct(0.50),
		P99:   pct(0.99),
		P999:  pct(0.999),
		Max:   time.Duration(cp[n-1]),
		Mean:  time.Duration(r.sumNS / int64(n)),
	}
}

// Stats aggregates loop run counts, logical byte volumes, and per-operation
// latency recorders.
type Stats struct {
	Runs         int64
	BytesRead    int64
	BytesWritten int64
	Conflicts    int64
	Ops          [opKindCount]LatencyRecorder
}

// NewStats returns a Stats pre-allocated for expectedRuns loop runs.
func NewStats(expectedRuns, extendsPerRun int) *Stats {
	if extendsPerRun <= 0 {
		extendsPerRun = DefaultExtendsPerRun
	}
	s := &Stats{}
	if expectedRuns > 0 {
		s.Ops[OpGet] = NewLatencyRecorder(expectedRuns)
		s.Ops[OpExtend] = NewLatencyRecorder(expectedRuns * extendsPerRun)
		s.Ops[OpSet] = NewLatencyRecorder(expectedRuns)
		s.Ops[OpPush] = NewLatencyRecorder(expectedRuns)
		s.Ops[OpStat] = NewLatencyRecorder(expectedRuns)
		s.Ops[OpRemove] = NewLatencyRecorder(expectedRuns)
	}
	return s
}

// Merge folds other into s.
func (s *Stats) Merge(other *Stats) {
	s.Runs += other.Runs
	s.BytesRead += other.BytesRead
	s.BytesWritten += other.BytesWritten
	s.Conflicts += other.Conflicts
	for i := range s.Ops {
		s.Ops[i].Merge(&other.Ops[i])
	}
}

// TotalOps returns the total number of individual KV operations recorded.
func (s *Stats) TotalOps() int64 {
	var total int64
	for i := range s.Ops {
		total += int64(len(s.Ops[i].samples))
	}
	return total
}

// Config configures a loop lifecycle Workload.
type Config struct {
	// Seed makes key selection, value sizes, and payloads deterministic.
	Seed uint64
	// NumLoops is the number of distinct loop entities in the working set.
	NumLoops int
	// NumTenants is the number of distinct tenants keys are spread across.
	NumTenants int
	// ExtendsPerRun is the number of Extend calls per loop run (default 4).
	ExtendsPerRun int
	// SizeMode selects mixed distribution vs fixed value size.
	SizeMode SizeMode
	// FixedSize is the value size in bytes when SizeMode == SizeModeFixed.
	FixedSize int
	// InboxItemBytes is the size of each inbox message pushed per run.
	InboxItemBytes int
	// BaseTTL is the loop state and inbox TTL (default 10m).
	BaseTTL time.Duration
	// Clock supplies wall time for computing absolute Extend deadlines.
	// Defaults to sys.NewRealClock().
	Clock sys.Clock
	// RecordLatencies controls whether per-op timestamps are recorded.
	// Defaults to true when using NewWorkload; disable in tight alloc microbenches
	// only if desired (recording itself is 0-alloc when pre-sized).
	RecordLatencies bool
}

// DefaultConfig returns a Config with realistic mixed loop lifecycle defaults.
func DefaultConfig() Config {
	return Config{
		Seed:            42,
		NumLoops:        1024,
		NumTenants:      DefaultNumTenants,
		ExtendsPerRun:   DefaultExtendsPerRun,
		SizeMode:        SizeModeMixed,
		InboxItemBytes:  DefaultInboxItemBytes,
		BaseTTL:         DefaultBaseTTL,
		RecordLatencies: true,
	}
}

func (c Config) withDefaults() Config {
	if c.NumLoops <= 0 {
		c.NumLoops = 1024
	}
	if c.NumTenants <= 0 {
		c.NumTenants = DefaultNumTenants
	}
	if c.ExtendsPerRun <= 0 {
		c.ExtendsPerRun = DefaultExtendsPerRun
	}
	if c.SizeMode == SizeModeFixed && c.FixedSize <= 0 {
		c.FixedSize = 512
	}
	if c.InboxItemBytes <= 0 {
		c.InboxItemBytes = DefaultInboxItemBytes
	}
	if c.BaseTTL <= 0 {
		c.BaseTTL = DefaultBaseTTL
	}
	if c.Clock == nil {
		c.Clock = sys.NewRealClock()
	}
	return c
}

type loopEntity struct {
	stateKey kvstore.Key
	inboxKey kvstore.Key
	size     int
}

// Workload generates deterministic loop lifecycle traffic against any Runner.
// Each worker should obtain its own Worker via NewWorker so concurrent runs
// require no shared locks.
type Workload struct {
	cfg      Config
	pool     *PayloadPool
	loops    []loopEntity
	itemIDs  []string
	maxValue int
}

// NewWorkload constructs a deterministic Workload from cfg.
func NewWorkload(cfg Config) (*Workload, error) {
	cfg = cfg.withDefaults()
	var extra []int
	if cfg.SizeMode == SizeModeFixed {
		extra = append(extra, cfg.FixedSize)
	}
	if cfg.InboxItemBytes > 0 {
		extra = append(extra, cfg.InboxItemBytes)
	}
	pool := NewPayloadPool(cfg.Seed, extra...)

	rng := rand.New(rand.NewPCG(cfg.Seed, cfg.Seed^0x517cc1b727220a95))
	loops := make([]loopEntity, cfg.NumLoops)
	maxVal := 0
	for i := range loops {
		var tenant [32]byte
		binary.BigEndian.PutUint64(tenant[:8], uint64(i%cfg.NumTenants)+1)
		name := fmt.Sprintf("loop-%012d", i)
		sk, err := kvstore.NewKey(tenant, kvstore.KindValue, "loop_state", name)
		if err != nil {
			return nil, fmt.Errorf("kvbench: build state key %d: %w", i, err)
		}
		ik, err := kvstore.NewKey(tenant, kvstore.KindList, "loop_inbox", name)
		if err != nil {
			return nil, fmt.Errorf("kvbench: build inbox key %d: %w", i, err)
		}
		sz := cfg.FixedSize
		if cfg.SizeMode == SizeModeMixed {
			sz = DrawMixedSize(rng.IntN(10000))
		}
		if sz > maxVal {
			maxVal = sz
		}
		loops[i] = loopEntity{
			stateKey: sk,
			inboxKey: ik,
			size:     sz,
		}
	}

	// Pre-allocate a ring of valid inbox item IDs to keep RunOne allocation-free.
	const idRingSize = 64
	itemIDs := make([]string, idRingSize)
	for i := range itemIDs {
		itemIDs[i] = "msg-" + strconv.Itoa(i)
	}

	return &Workload{
		cfg:      cfg,
		pool:     pool,
		loops:    loops,
		itemIDs:  itemIDs,
		maxValue: maxVal,
	}, nil
}

// Config returns the resolved workload configuration.
func (w *Workload) Config() Config { return w.cfg }

// Pool returns the workload's pre-generated PayloadPool.
func (w *Workload) Pool() *PayloadPool { return w.pool }

// LoopCount returns the number of loops in the working set.
func (w *Workload) LoopCount() int { return len(w.loops) }

// LoopKeys returns the state and inbox keys and assigned state value size for
// loop index idx.
func (w *Workload) LoopKeys(idx int) (stateKey, inboxKey kvstore.Key, size int) {
	e := w.loops[idx]
	return e.stateKey, e.inboxKey, e.size
}

// Seed initializes every loop's state key in r with version 1 and BaseTTL so
// subsequent lifecycle runs execute full Get -> k*Extend -> CAS Set sequences.
func (w *Workload) Seed(ctx context.Context, r Runner) error {
	for i := range w.loops {
		e := &w.loops[i]
		val := w.pool.Slice(e.size, uint64(i))
		if _, err := r.Set(ctx, kvstore.SetReq{
			Key:   e.stateKey,
			Value: val,
			TTL:   w.cfg.BaseTTL,
		}); err != nil {
			return fmt.Errorf("kvbench: seed loop %d: %w", i, err)
		}
	}
	return nil
}

// Worker executes loop lifecycle runs sequentially with private reusable
// buffers and its own PRNG and Stats.
type Worker struct {
	w         *Workload
	rng       *rand.Rand
	getBuf    []byte
	removeIDs []string
	seq       uint64
	stats     *Stats
}

// NewWorker creates a Worker for workerID. Pass expectedRuns > 0 to pre-size
// latency slices so RunOne performs zero latency-buffer allocations.
func (w *Workload) NewWorker(workerID uint64, expectedRuns int) *Worker {
	return &Worker{
		w:         w,
		rng:       rand.New(rand.NewPCG(w.cfg.Seed^0xa0761d6478bd642f+workerID+1, workerID*0x9e3779b97f4a7c15+1)),
		getBuf:    make([]byte, 0, w.maxValue),
		removeIDs: make([]string, 1),
		stats:     NewStats(expectedRuns, w.cfg.ExtendsPerRun),
	}
}

// Stats returns the worker's accumulated Stats.
func (wk *Worker) Stats() *Stats { return wk.stats }

// RunOne executes one deterministic loop lifecycle run against r:
//  1. Get loop state
//  2. k Extend calls (with increasing TTL so each stages a meta-only write)
//  3. CAS Set loop state with Expected = version from Get
//  4. Push one item to the loop inbox
//  5. Stat the loop inbox
//  6. Remove the pushed item from the loop inbox
//
// For single-worker runs, every loop is selected uniformly at random from the
// deterministic PRNG stream. When multiple workers share a Runner concurrently,
// pass a disjoint loop range via RunOneOnLoop to avoid artificial CAS conflicts
// on the same key (or tolerate conflicts via ErrConflict retry).
func (wk *Worker) RunOne(ctx context.Context, r Runner) error {
	idx := wk.rng.IntN(len(wk.w.loops))
	return wk.RunOneOnLoop(ctx, r, idx)
}

// RunOneOnLoop executes one complete loop lifecycle run on loop index idx.
func (wk *Worker) RunOneOnLoop(ctx context.Context, r Runner, idx int) error {
	e := &wk.w.loops[idx]
	cfg := wk.w.cfg
	rec := cfg.RecordLatencies
	wk.seq++

	// 1. Get state.
	var t0 time.Time
	if rec {
		t0 = time.Now()
	}
	meta, val, err := r.Get(ctx, e.stateKey, wk.getBuf[:0])
	if rec {
		wk.stats.Ops[OpGet].Record(time.Since(t0))
	}
	wk.getBuf = val[:0]
	var expected uint64
	switch {
	case err == nil:
		expected = meta.Version
		wk.stats.BytesRead += int64(len(val))
	case errors.Is(err, kvstore.ErrNotFound):
		expected = 0
	default:
		return fmt.Errorf("kvbench: get loop %d: %w", idx, err)
	}

	// 2. k Extend calls (only when the key already exists). Each call raises
	// the TTL by an additional minute so Table.Extend always stages a real
	// meta-only update rather than short-circuiting as a no-op.
	if expected > 0 {
		for j := 0; j < cfg.ExtendsPerRun; j++ {
			ttl := cfg.BaseTTL + time.Duration(j+1)*time.Minute
			expiresAtMS := cfg.Clock.NowMS() + ttl.Milliseconds()
			if rec {
				t0 = time.Now()
			}
			err := r.Extend(ctx, e.stateKey, expiresAtMS)
			if rec {
				wk.stats.Ops[OpExtend].Record(time.Since(t0))
			}
			if err != nil {
				return fmt.Errorf("kvbench: extend loop %d (#%d): %w", idx, j, err)
			}
		}
	}

	// 3. CAS Set state with Expected = version from Get.
	newVal := wk.w.pool.Slice(e.size, wk.seq)
	exp := expected
	if rec {
		t0 = time.Now()
	}
	_, err = r.Set(ctx, kvstore.SetReq{
		Key:      e.stateKey,
		Value:    newVal,
		Expected: &exp,
		TTL:      cfg.BaseTTL,
	})
	if rec {
		wk.stats.Ops[OpSet].Record(time.Since(t0))
	}
	if errors.Is(err, kvstore.ErrConflict) {
		wk.stats.Conflicts++
	} else if err != nil {
		return fmt.Errorf("kvbench: set loop %d: %w", idx, err)
	} else {
		wk.stats.BytesWritten += int64(len(newVal))
	}

	// 4. Inbox Push.
	itemID := wk.w.itemIDs[wk.seq%uint64(len(wk.w.itemIDs))]
	inboxVal := wk.w.pool.Slice(cfg.InboxItemBytes, wk.seq)
	if rec {
		t0 = time.Now()
	}
	added, err := r.Push(ctx, kvstore.PushReq{
		Key: e.inboxKey,
		Item: kvstore.Item{
			ID:    itemID,
			Value: inboxVal,
		},
		Overwrite: true,
		MaxItems:  1000,
		MaxBytes:  4 << 20,
		TTL:       cfg.BaseTTL,
	})
	if rec {
		wk.stats.Ops[OpPush].Record(time.Since(t0))
	}
	if err != nil {
		return fmt.Errorf("kvbench: push inbox %d: %w", idx, err)
	}
	if added {
		wk.stats.BytesWritten += int64(len(inboxVal))
	}

	// 5. Inbox Stat.
	if rec {
		t0 = time.Now()
	}
	if _, err := r.Stat(ctx, e.inboxKey); err != nil {
		return fmt.Errorf("kvbench: stat inbox %d: %w", idx, err)
	}
	if rec {
		wk.stats.Ops[OpStat].Record(time.Since(t0))
	}

	// 6. Inbox Remove.
	wk.removeIDs[0] = itemID
	if rec {
		t0 = time.Now()
	}
	if err := r.Remove(ctx, kvstore.RemoveReq{
		Key: e.inboxKey,
		IDs: wk.removeIDs,
		TTL: cfg.BaseTTL,
	}); err != nil {
		return fmt.Errorf("kvbench: remove inbox %d: %w", idx, err)
	}
	if rec {
		wk.stats.Ops[OpRemove].Record(time.Since(t0))
	}

	wk.stats.Runs++
	return nil
}

// LocalLog is a standalone kvengine.Log implementation for no-cluster Table
// benchmarks. When WAL is nil it operates purely in memory while counting
// logical WAL payload bytes; when WAL is non-nil it writes every record through
// the real segmented WAL with AppendStaged and WaitDurable.
type LocalLog struct {
	wal     *wal.WAL
	shardID uint32
	term    uint64

	nextLSN   atomic.Uint64
	committed atomic.Uint64
	walBytes  atomic.Int64
	staged    atomic.Int64

	committer kvengine.Committer

	mu   sync.Mutex
	cond *sync.Cond
}

// LocalLogOptions configures a LocalLog.
type LocalLogOptions struct {
	// WAL is optional. When non-nil, records are written durably through it.
	WAL *wal.WAL
	// ShardID stamped into WAL records when WAL is non-nil.
	ShardID uint32
	// Term stamped into WAL records when WAL is non-nil (defaults to 1).
	Term uint64
}

// NewLocalLog constructs a LocalLog. Call BindCommitter with the *kvengine.Table
// after NewTable so Finish drives Table.Commit.
func NewLocalLog(opts LocalLogOptions) *LocalLog {
	if opts.Term == 0 {
		opts.Term = 1
	}
	l := &LocalLog{
		wal:     opts.WAL,
		shardID: opts.ShardID,
		term:    opts.Term,
	}
	l.cond = sync.NewCond(&l.mu)
	return l
}

// BindCommitter attaches the Table whose Commit method is invoked as records
// become durable.
func (l *LocalLog) BindCommitter(c kvengine.Committer) {
	l.committer = c
}

// Stage implements kvengine.Log.
func (l *LocalLog) Stage(payload []byte) (kvengine.Staged, error) {
	l.walBytes.Add(int64(len(payload)))
	l.staged.Add(1)
	if l.wal != nil {
		sa, err := l.wal.AppendStaged(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: l.shardID,
			Term:    l.term,
			Payload: payload,
		}, false)
		if err != nil {
			return kvengine.Staged{}, err
		}
		return kvengine.Staged{
			LSN:    sa.LSN,
			Append: sa,
		}, nil
	}
	lsn := l.nextLSN.Add(1)
	return kvengine.Staged{LSN: lsn}, nil
}

// Finish implements kvengine.Log.
func (l *LocalLog) Finish(ctx context.Context, s kvengine.Staged) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if l.wal != nil {
		if err := l.wal.WaitDurable(s.Append); err != nil {
			return err
		}
	}
	l.advanceCommitted(s.LSN)
	if l.committer != nil {
		if err := l.committer.Commit(s.LSN); err != nil {
			return err
		}
	}
	return nil
}

// WaitCommitted implements kvengine.Log.
func (l *LocalLog) WaitCommitted(ctx context.Context, lsn uint64) error {
	if l.committed.Load() >= lsn {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for l.committed.Load() < lsn {
		if err := ctx.Err(); err != nil {
			return err
		}
		l.cond.Wait()
	}
	return nil
}

func (l *LocalLog) advanceCommitted(lsn uint64) {
	for {
		cur := l.committed.Load()
		if lsn <= cur {
			return
		}
		if l.committed.CompareAndSwap(cur, lsn) {
			l.mu.Lock()
			l.cond.Broadcast()
			l.mu.Unlock()
			return
		}
	}
}

// WALBytes returns the total logical payload bytes passed to Stage.
func (l *LocalLog) WALBytes() int64 { return l.walBytes.Load() }

// StagedCount returns the number of records staged.
func (l *LocalLog) StagedCount() int64 { return l.staged.Load() }

// ResetCounters zeros WALBytes and StagedCount (useful after seeding).
func (l *LocalLog) ResetCounters() {
	l.walBytes.Store(0)
	l.staged.Store(0)
}

// TableRunner wraps a *kvengine.Table and its LocalLog (plus optional *wal.WAL)
// and implements Runner.
type TableRunner struct {
	table *kvengine.Table
	log   *LocalLog
	wal   *wal.WAL
}

// TableRunnerOptions configures a TableRunner.
type TableRunnerOptions struct {
	Engine          kvengine.Engine
	Clock           sys.Clock
	OverlayBytes    int64
	ApplyBatchBytes int
	// WALDir, if non-empty, opens a real segmented wal.WAL in that directory.
	WALDir   string
	WALDelay time.Duration
	WALLZ4   bool
}

// NewTableRunner creates a TableRunner backed by opts.Engine.
func NewTableRunner(opts TableRunnerOptions) (*TableRunner, error) {
	clk := opts.Clock
	if clk == nil {
		clk = sys.NewRealClock()
	}
	var w *wal.WAL
	if opts.WALDir != "" {
		fs, err := sys.NewOSFileStore(opts.WALDir)
		if err != nil {
			return nil, fmt.Errorf("kvbench: open WAL dir: %w", err)
		}
		w, err = wal.Open(fs,
			wal.WithClock(clk),
			wal.WithWALDelay(opts.WALDelay),
			wal.WithLZ4(opts.WALLZ4),
		)
		if err != nil {
			return nil, fmt.Errorf("kvbench: open WAL: %w", err)
		}
	}
	ll := NewLocalLog(LocalLogOptions{WAL: w, ShardID: 1, Term: 1})
	tbl, err := kvengine.NewTable(kvengine.TableOptions{
		Engine:          opts.Engine,
		Log:             ll,
		Clock:           clk,
		OverlayBytes:    opts.OverlayBytes,
		ApplyBatchBytes: opts.ApplyBatchBytes,
	})
	if err != nil {
		if w != nil {
			_ = w.Close()
		}
		return nil, err
	}
	ll.BindCommitter(tbl)
	return &TableRunner{
		table: tbl,
		log:   ll,
		wal:   w,
	}, nil
}

// Table returns the underlying *kvengine.Table.
func (tr *TableRunner) Table() *kvengine.Table { return tr.table }

// Log returns the underlying *LocalLog.
func (tr *TableRunner) Log() *LocalLog { return tr.log }

// WAL returns the underlying *wal.WAL, or nil if running with an in-memory log.
func (tr *TableRunner) WAL() *wal.WAL { return tr.wal }

// Close closes the underlying WAL if one was opened. It does not close the
// caller-supplied Engine.
func (tr *TableRunner) Close() error {
	if tr.wal != nil {
		return tr.wal.Close()
	}
	return nil
}

func (tr *TableRunner) Get(ctx context.Context, k kvstore.Key, dst []byte) (kvstore.Meta, []byte, error) {
	return tr.table.Get(ctx, k, dst)
}

func (tr *TableRunner) Set(ctx context.Context, req kvstore.SetReq) (kvstore.Meta, error) {
	return tr.table.Set(ctx, req)
}

func (tr *TableRunner) Delete(ctx context.Context, req kvstore.DeleteReq) error {
	return tr.table.Delete(ctx, req)
}

func (tr *TableRunner) Extend(ctx context.Context, k kvstore.Key, expiresAtMS int64) error {
	return tr.table.Extend(ctx, k, expiresAtMS)
}

func (tr *TableRunner) Push(ctx context.Context, req kvstore.PushReq) (bool, error) {
	return tr.table.Push(ctx, req)
}

func (tr *TableRunner) Peek(ctx context.Context, k kvstore.Key, limit int, maxSeq uint64) ([]kvstore.Item, error) {
	return tr.table.Peek(ctx, k, limit, maxSeq)
}

func (tr *TableRunner) Stat(ctx context.Context, k kvstore.Key) (kvstore.ListStat, error) {
	return tr.table.Stat(ctx, k)
}

func (tr *TableRunner) Remove(ctx context.Context, req kvstore.RemoveReq) error {
	return tr.table.Remove(ctx, req)
}

func (tr *TableRunner) Clear(ctx context.Context, k kvstore.Key) error {
	return tr.table.Clear(ctx, k)
}

// CountingFS wraps a Pebble vfs.FS to record ground-truth physical bytes
// written and read across SST, blob, and metadata files.
type CountingFS struct {
	inner vfs.FS

	writtenTotal atomic.Int64
	writtenSST   atomic.Int64
	writtenBlob  atomic.Int64
	writtenOther atomic.Int64
	writeOps     atomic.Int64
	readTotal    atomic.Int64
	readOps      atomic.Int64
	syncOps      atomic.Int64
}

// VFSStats is a point-in-time snapshot of CountingFS counters.
type VFSStats struct {
	WrittenTotal int64
	WrittenSST   int64
	WrittenBlob  int64
	WrittenOther int64
	WriteOps     int64
	ReadTotal    int64
	ReadOps      int64
	SyncOps      int64
}

// NewCountingFS wraps inner (or vfs.Default when inner is nil).
func NewCountingFS(inner vfs.FS) *CountingFS {
	if inner == nil {
		inner = vfs.Default
	}
	return &CountingFS{inner: inner}
}

// Stats returns the current counters.
func (c *CountingFS) Stats() VFSStats {
	return VFSStats{
		WrittenTotal: c.writtenTotal.Load(),
		WrittenSST:   c.writtenSST.Load(),
		WrittenBlob:  c.writtenBlob.Load(),
		WrittenOther: c.writtenOther.Load(),
		WriteOps:     c.writeOps.Load(),
		ReadTotal:    c.readTotal.Load(),
		ReadOps:      c.readOps.Load(),
		SyncOps:      c.syncOps.Load(),
	}
}

// Reset zeros all counters.
func (c *CountingFS) Reset() {
	c.writtenTotal.Store(0)
	c.writtenSST.Store(0)
	c.writtenBlob.Store(0)
	c.writtenOther.Store(0)
	c.writeOps.Store(0)
	c.readTotal.Store(0)
	c.readOps.Store(0)
	c.syncOps.Store(0)
}

type fileClass uint8

const (
	fileOther fileClass = iota
	fileSST
	fileBlob
)

func classifyPath(name string) fileClass {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".sst":
		return fileSST
	case ".blob":
		return fileBlob
	default:
		return fileOther
	}
}

func (c *CountingFS) wrapFile(name string, f vfs.File, err error) (vfs.File, error) {
	if err != nil || f == nil {
		return f, err
	}
	return &countingFile{
		File:  f,
		fs:    c,
		class: classifyPath(name),
	}, nil
}

func (c *CountingFS) Create(name string, category vfs.DiskWriteCategory) (vfs.File, error) {
	f, err := c.inner.Create(name, category)
	return c.wrapFile(name, f, err)
}

func (c *CountingFS) Link(oldname, newname string) error {
	return c.inner.Link(oldname, newname)
}

func (c *CountingFS) Open(name string, opts ...vfs.OpenOption) (vfs.File, error) {
	f, err := c.inner.Open(name, opts...)
	return c.wrapFile(name, f, err)
}

func (c *CountingFS) OpenReadWrite(name string, category vfs.DiskWriteCategory, opts ...vfs.OpenOption) (vfs.File, error) {
	f, err := c.inner.OpenReadWrite(name, category, opts...)
	return c.wrapFile(name, f, err)
}

func (c *CountingFS) OpenDir(name string) (vfs.File, error) {
	return c.inner.OpenDir(name)
}

func (c *CountingFS) Remove(name string) error { return c.inner.Remove(name) }

func (c *CountingFS) RemoveAll(name string) error { return c.inner.RemoveAll(name) }

func (c *CountingFS) Rename(oldname, newname string) error {
	return c.inner.Rename(oldname, newname)
}

func (c *CountingFS) ReuseForWrite(oldname, newname string, category vfs.DiskWriteCategory) (vfs.File, error) {
	f, err := c.inner.ReuseForWrite(oldname, newname, category)
	return c.wrapFile(newname, f, err)
}

func (c *CountingFS) MkdirAll(dir string, perm os.FileMode) error {
	return c.inner.MkdirAll(dir, perm)
}

func (c *CountingFS) Lock(name string) (io.Closer, error) { return c.inner.Lock(name) }

func (c *CountingFS) List(dir string) ([]string, error) { return c.inner.List(dir) }

func (c *CountingFS) Stat(name string) (vfs.FileInfo, error) { return c.inner.Stat(name) }

func (c *CountingFS) PathBase(path string) string { return c.inner.PathBase(path) }

func (c *CountingFS) PathJoin(elem ...string) string { return c.inner.PathJoin(elem...) }

func (c *CountingFS) PathDir(path string) string { return c.inner.PathDir(path) }

func (c *CountingFS) GetDiskUsage(path string) (vfs.DiskUsage, error) {
	return c.inner.GetDiskUsage(path)
}

func (c *CountingFS) Unwrap() vfs.FS { return c.inner }

type countingFile struct {
	vfs.File
	fs    *CountingFS
	class fileClass
}

func (f *countingFile) recordWrite(n int) {
	if n <= 0 {
		return
	}
	f.fs.writeOps.Add(1)
	f.fs.writtenTotal.Add(int64(n))
	switch f.class {
	case fileSST:
		f.fs.writtenSST.Add(int64(n))
	case fileBlob:
		f.fs.writtenBlob.Add(int64(n))
	default:
		f.fs.writtenOther.Add(int64(n))
	}
}

func (f *countingFile) Write(p []byte) (int, error) {
	n, err := f.File.Write(p)
	f.recordWrite(n)
	return n, err
}

func (f *countingFile) WriteAt(p []byte, off int64) (int, error) {
	n, err := f.File.WriteAt(p, off)
	f.recordWrite(n)
	return n, err
}

func (f *countingFile) Read(p []byte) (int, error) {
	n, err := f.File.Read(p)
	if n > 0 {
		f.fs.readOps.Add(1)
		f.fs.readTotal.Add(int64(n))
	}
	return n, err
}

func (f *countingFile) ReadAt(p []byte, off int64) (int, error) {
	n, err := f.File.ReadAt(p, off)
	if n > 0 {
		f.fs.readOps.Add(1)
		f.fs.readTotal.Add(int64(n))
	}
	return n, err
}

func (f *countingFile) Sync() error {
	f.fs.syncOps.Add(1)
	return f.File.Sync()
}

func (f *countingFile) SyncData() error {
	f.fs.syncOps.Add(1)
	return f.File.SyncData()
}

func (f *countingFile) SyncTo(length int64) (bool, error) {
	f.fs.syncOps.Add(1)
	return f.File.SyncTo(length)
}
