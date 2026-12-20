package payload_test

import (
	"bytes"
	"container/list"
	"encoding/binary"
	"io"
	"math"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	cold "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	payloadSize = 1229
	batch       = 32
	window      = 64 << 10
	slots       = window / payloadSize
	windows     = cold.BlockSize / window
	startMS     = 1800000000000
)

func check(t *testing.T, err error) {
	if err != nil {
		t.Helper()
		t.Fatal(err)
	}
}

func setting(t *testing.T, name string, fallback int) int {
	if s := os.Getenv(name); s != "" {
		v, err := strconv.Atoi(s)
		if err != nil || v <= 0 {
			t.Fatalf("invalid %s=%s", name, s)
		}
		return v
	}
	return fallback
}

type meter struct {
	sys.FileStore
	read, written, ops int64
}
type file struct {
	sys.File
	m *meter
}

func (m *meter) Open(name string) (sys.File, error) {
	f, err := m.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &file{f, m}, nil
}
func (f *file) Pread(p []byte, off int64) (int, error) {
	n, err := f.File.Pread(p, off)
	f.m.read += int64(n)
	f.m.ops += int64((n + (256 << 10) - 1) / (256 << 10))
	return n, err
}
func (f *file) Pwrite(p []byte, off int64) (int, error) {
	n, err := f.File.Pwrite(p, off)
	f.m.written += int64(n)
	return n, err
}
func store(t *testing.T) *meter {
	fs, err := sys.NewOSFileStore(t.TempDir())
	check(t, err)
	return &meter{FileStore: fs}
}

// a payload stays within one read window.  the unused bytes count toward write amplification.
type stream struct {
	tail    []byte
	segment int64
	used    int
}
type cached struct {
	off  int64
	data []byte
}
type logStore struct {
	f            sys.File
	streams      []stream
	next         int64
	cache        map[int64]*list.Element
	lru          list.List
	cacheWindows int
}

func (s *logStore) seal(st *stream) error {
	if st.used == 0 {
		return nil
	}
	size := ((st.used + slots - 1) / slots) * window
	n, err := s.f.Pwrite(st.tail[:size], st.segment)
	if err != nil {
		return err
	}
	if n != size {
		return io.ErrShortWrite
	}
	st.used = 0
	return nil
}
func (s *logStore) append(lane int, p []byte) (int64, error) {
	st := &s.streams[lane]
	if st.used == slots*windows {
		if err := s.seal(st); err != nil {
			return 0, err
		}
	}
	if st.used == 0 {
		st.segment = s.next
		s.next += cold.BlockSize
		if st.tail == nil {
			st.tail = make([]byte, cold.BlockSize)
		} else {
			clear(st.tail)
		}
	}
	at := st.used/slots*window + st.used%slots*payloadSize
	copy(st.tail[at:], p)
	st.used++
	return st.segment + int64(at), nil
}
func (s *logStore) read(at int64) ([]byte, error) {
	off := at / window * window
	e := s.cache[off]
	if e == nil {
		var data []byte
		limit := s.cacheWindows
		if limit == 0 {
			limit = 64
		}
		if s.lru.Len() >= limit {
			last := s.lru.Back()
			prev := s.lru.Remove(last).(cached)
			delete(s.cache, prev.off)
			data = prev.data
		} else {
			data = make([]byte, window)
		}
		n, err := s.f.Pread(data, off)
		if err != nil {
			return nil, err
		}
		if n != window {
			return nil, io.ErrUnexpectedEOF
		}
		e = s.lru.PushFront(cached{off, data})
		s.cache[off] = e
	} else {
		s.lru.MoveToFront(e)
	}
	return e.Value.(cached).data[at-off : at-off+payloadSize], nil
}

func makeBatch(buf []byte, items []cold.ColdItem, first, ptr int, at int64) {
	for j := range items {
		seq := uint64(first + j + 1)
		id := cold.ItemKeyFromUint64(seq)
		p := buf[j*payloadSize : (j+1)*payloadSize]
		binary.BigEndian.PutUint64(p, seq)
		binary.BigEndian.PutUint64(p[len(p)-8:], ^seq)
		items[j] = cold.ColdItem{ItemIDHash: id, GroupID: id, PointerHash: cold.PointerHashFromUint64(uint64(ptr + 1)), ItemID: id[:], EnqueueLSN: seq, AtMS: at, Payload: p}
	}
}

func TestPlacement(t *testing.T) {
	n := setting(t, "JOBS", 4097)
	pointers := setting(t, "POINTERS", 4)
	for _, work := range []string{"cron", "elephant", "mixed"} {
		for _, version := range []string{"current", "immutable"} {
			t.Run(work+"/"+version, func(t *testing.T) { run(t, work, version, n, pointers) })
		}
	}
}

func run(t *testing.T, work, version string, n, pointers int) {
	ctx := t.Context()
	m := store(t)
	clk := sim.NewSimClock(time.UnixMilli(startMS))
	future := work == "cron"
	heavy := work == "elephant"
	var old *cold.ODirectFIFOWheelStore
	var log *logStore
	var refs []int64
	if version == "current" {
		var err error
		old, err = cold.Open(cold.Options{FS: m, Clock: clk, SyncIO: true, MaxDedicatedBuffers: pointers})
		check(t, err)
		defer func() { check(t, old.Close()) }()
	} else {
		f, err := m.Open("payloads")
		check(t, err)
		defer func() { check(t, f.Close()) }()
		lanes := 1
		if heavy {
			lanes = pointers
		}
		log = &logStore{f: f, streams: make([]stream, lanes), cache: make(map[int64]*list.Element)}
		refs = make([]int64, n)
	}
	start := time.Now()
	items := make([]cold.ColdItem, batch)
	buf := bytes.Repeat([]byte{0x69}, batch*payloadSize)
	now := int64(startMS)
	for i := 0; i < n; i += batch {
		ptr := i / batch % pointers
		if heavy {
			at := startMS + int64(i)*21600000/int64(n)
			clk.Advance(time.Duration(at-now) * time.Millisecond)
			now = at
		}
		due := now
		if future {
			due += 95000
		}
		chunk := items[:min(batch, n-i)]
		makeBatch(buf, chunk, i, ptr, due)
		if old != nil {
			var err error
			if future {
				_, err = old.PutFuture(1, chunk)
			} else {
				_, err = old.AppendFIFO(1, chunk[0].PointerHash, cold.LaneNormal, false, chunk)
			}
			check(t, err)
		} else {
			lane := 0
			if heavy {
				lane = ptr
			}
			for j, it := range chunk {
				ref, err := log.append(lane, it.Payload)
				check(t, err)
				refs[i+j] = ref
			}
		}
	}
	if old != nil {
		check(t, old.FlushUpTo(ctx, 1, math.MaxUint64))
	} else {
		for i := range log.streams {
			check(t, log.seal(&log.streams[i]))
		}
		check(t, log.f.Fdatasync())
		log.streams = nil
	}
	ingest := time.Since(start)
	if future {
		clk.Advance(96 * time.Second)
	}
	seen := make([]bool, n)
	count := 0
	verify := func(p []byte, id uint64) {
		if id == 0 || id > uint64(n) || seen[id-1] || len(p) != payloadSize || binary.BigEndian.Uint64(p) != id || binary.BigEndian.Uint64(p[len(p)-8:]) != ^id {
			t.Fatalf("bad or duplicate payload %d", id)
		}
		seen[id-1] = true
		count++
	}
	var elapsed []time.Duration
	var first time.Duration
	var pace time.Time
	base := m.read
	drain := time.Now()
	measure := func(beg time.Time, ops int64) {
		if heavy && m.ops > ops {
			if pace.Before(beg) {
				pace = beg
			}
			pace = pace.Add(time.Duration(m.ops-ops) * time.Second / 16000)
			if wait := time.Until(pace); wait > 0 {
				time.Sleep(wait)
			}
		}
		if first == 0 {
			first = time.Since(drain)
		}
		elapsed = append(elapsed, time.Since(beg))
	}
	if future && old != nil {
		for count < n {
			before := count
			beg := time.Now()
			_, _, err := old.AdvanceWheel(ctx, 1, clk.NowMS(), cold.CascadeBudget{MaxItems: 4096}, nil, func(b []cold.ColdItem, _ bool) error {
				if first == 0 {
					first = time.Since(drain)
				}
				for _, it := range b {
					verify(it.Payload, binary.BigEndian.Uint64(it.ItemIDHash[8:]))
				}
				return nil
			})
			check(t, err)
			if count == before {
				t.Fatal("no wheel progress")
			}
			measure(beg, 0)
		}
	} else {
		var dst []cold.ColdItem
		pass := batch
		stride := batch * pointers
		groups := pointers
		if future {
			pass = 4096
			stride = pass
			groups = 1
		}
		for ptr := 0; ptr < groups; ptr++ {
			for i := ptr * batch; i < n; i += stride {
				beg, ops := time.Now(), m.ops
				size := min(pass, n-i)
				if old != nil {
					dst = dst[:0]
					for len(dst) < size {
						prev := len(dst)
						_, err := old.PopFIFO(ctx, 1, cold.PointerHashFromUint64(uint64(ptr+1)), cold.LaneNormal, size-prev, 0, nil, &dst)
						check(t, err)
						if len(dst) <= prev {
							t.Fatalf("no FIFO progress at %d", i)
						}
					}
					for j, it := range dst {
						verify(it.Payload, uint64(i+j+1))
					}
				} else {
					for j, ref := range refs[i : i+size] {
						p, err := log.read(ref)
						if first == 0 && future {
							first = time.Since(drain)
						}
						check(t, err)
						verify(p, uint64(i+j+1))
					}
				}
				measure(beg, ops)
			}
		}
	}
	duration := time.Since(drain)
	if count != n {
		t.Fatalf("expected %d deliveries, got %d", n, count)
	}
	slices.Sort(elapsed)
	size := float64(n) * payloadSize
	p99 := elapsed[(len(elapsed)*99-1)/100]
	t.Logf("work=%s version=%s jobs=%d pointers=%d ingest_jobs_s=%.1f first_ms=%.3f drain_ms=%.2f pass_p99_ms=%.3f cold_wa=%.3f drain_ra=%.3f read_bytes=%d written_bytes=%d", work, version, n, pointers, float64(n)/ingest.Seconds(), float64(first)/1e6, float64(duration)/1e6, float64(p99)/1e6, float64(m.written)/size, float64(m.read-base)/size, m.read-base, m.written)
}

func TestHot(t *testing.T) {
	m := store(t)
	clk := sim.NewSimClock(time.UnixMilli(startMS))
	cq, err := cold.Open(cold.Options{FS: m, Clock: clk, SyncIO: true})
	check(t, err)
	defer cq.Close()
	idx, err := engine.OpenPebbleColdIndex(engine.PebbleColdIndexOptions{Dir: t.TempDir()})
	check(t, err)
	defer idx.Close()
	log := engine.NewLocalLog()
	tbl, err := engine.NewTable(engine.TableOptions{VShard: 1, Clock: clk, Cold: cq, ColdIndex: idx, Log: log})
	check(t, err)
	defer tbl.Close()
	log.BindTable(tbl)
	epoch, written := idx.MaxWrittenEpoch(), m.written
	var ptr queue.PointerKey
	ptr.Scope.L4[0] = 1
	payload := make([]byte, payloadSize)
	n := setting(t, "HOT_JOBS", 256)
	start := time.Now()
	for i := 1; i <= n; i++ {
		id := cold.ItemKeyFromUint64(uint64(i))
		_, err = tbl.Enqueue(t.Context(), queue.EnqueueReq{Pointer: ptr, GroupID: id, ItemID: id[:], Payload: payload, AtMS: startMS})
		check(t, err)
		resp, err := tbl.ClaimBatch(t.Context(), queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 1000})
		check(t, err)
		if len(resp.Items) != 1 {
			t.Fatalf("claim %d failed", i)
		}
		it := resp.Items[0]
		check(t, tbl.ExtendLease(t.Context(), queue.ExtendLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken, NewLeaseTTLMS: 30000}))
		check(t, tbl.AckLease(t.Context(), queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}))
	}
	t.Logf("hot_jobs=%d jobs_s=%.1f cold_write_bytes=%d cold_index_epoch_delta=%d", n, float64(n)/time.Since(start).Seconds(), m.written-written, idx.MaxWrittenEpoch()-epoch)
	if m.written != written || idx.MaxWrittenEpoch() != epoch {
		t.Fatal("cold write during hot workload")
	}
}
