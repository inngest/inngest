package payload_test

import (
	"cmp"
	"container/list"
	"encoding/binary"
	"fmt"
	"slices"
	"testing"
	"time"
)

const segmentRows = slots * windows

// each queue has increasing due times.  a short queue stops after four batches.
func owner(id int, skew bool) int {
	r := id / batch
	if !skew {
		return r % 64
	}
	if r%80 < 64 {
		return r % 80
	}
	return 64 + 16*(r/320) + r%80 - 64
}

func body(b []byte, id int) {
	binary.BigEndian.PutUint64(b, uint64(id+1))
	binary.BigEndian.PutUint64(b[len(b)-8:], ^uint64(id+1))
}

func validBody(b []byte, id int) bool {
	return len(b) == payloadSize && binary.BigEndian.Uint64(b) == uint64(id+1) && binary.BigEndian.Uint64(b[len(b)-8:]) == ^uint64(id+1)
}

func drop(id int) bool {
	x := uint32(id+1) * 0x9e3779b1
	x ^= x >> 16
	x *= 0x85ebca6b
	return x>>29 == 0
}

func TestMixed(t *testing.T) {
	n := setting(t, "MIXED_JOBS", 65537)
	for _, skew := range []bool{false, true} {
		for _, kib := range []int{-1, 0, 64, 128, 256} {
			t.Run(fmt.Sprintf("skew_%t/threshold_%d", skew, kib), func(t *testing.T) {
				runMixed(t, n, skew, kib)
			})
		}
	}
}

func runMixed(t *testing.T, n int, skew bool, kib int) {
	qcount := 64
	if skew {
		qcount += 16 * (1 + n/(320*batch))
	}
	queues := make([][]int, qcount)
	lanes := make([][]int, qcount+1)
	promoted := 0
	for start := 0; start < n; start += batch {
		q := owner(start, skew)
		lane := 0
		end := min(n, start+batch)
		if kib > 0 && (len(queues[q])+end-start)*payloadSize >= kib*1024 {
			lane = q + 1
			if len(lanes[lane]) == 0 {
				promoted++
			}
		}
		for i := start; i < end; i++ {
			queues[q] = append(queues[q], i)
			lanes[lane] = append(lanes[lane], i)
		}
	}
	m := store(t)
	f, err := m.Open("mixed")
	check(t, err)
	defer func() { check(t, f.Close()) }()
	log := &logStore{f: f, streams: make([]stream, 1)}
	refs := make([]int64, n)
	data := make([]byte, payloadSize)
	writeStart := time.Now()
	for lane, ids := range lanes {
		for block := range slices.Chunk(ids, segmentRows) {
			if lane == 0 && kib >= 0 {
				slices.SortFunc(block, func(i, j int) int {
					if d := cmp.Compare(owner(i, skew), owner(j, skew)); d != 0 {
						return d
					}
					return cmp.Compare(i, j)
				})
			}
			for _, id := range block {
				body(data, id)
				refs[id], err = log.append(0, data)
				check(t, err)
			}
			check(t, log.seal(&log.streams[0]))
			// short queues end in partial segments.  the next stream can use
			// the next aligned window without reserving a full segment.
			log.next = m.written
		}
	}
	check(t, f.Fdatasync())
	writeMS := time.Since(writeStart).Milliseconds()
	for _, cacheMB := range []int{4, 128} {
		log.lru.Init()
		log.cache = make(map[int64]*list.Element)
		log.cacheWindows = cacheMB * (1 << 20) / window
		before := m.read
		expected, live, transitions := 0, 0, 0
		var prev int64 = -1
		var samples []time.Duration
		for _, q := range queues {
			for group := range slices.Chunk(q, batch) {
				beg := time.Now()
				for _, id := range group {
					if drop(id) {
						continue
					}
					raw, err := log.read(refs[id])
					check(t, err)
					if !validBody(raw, id) {
						t.Fatalf("bad payload %d", id)
					}
					if refs[id]/window != prev {
						transitions++
						prev = refs[id] / window
					}
					live++
				}
				samples = append(samples, time.Since(beg))
			}
		}
		for i := 0; i < n; i++ {
			if !drop(i) {
				expected++
			}
		}
		if live == 0 || live != expected {
			t.Fatalf("drained %d want %d", live, expected)
		}
		slices.Sort(samples)
		t.Logf("mixed_jobs=%d skew=%t threshold_kib=%d promoted=%d queues=%d cache_mib=%d live=%d write_ms=%d cold_wa=%.4f drain_ra=%.4f read_bytes=%d transitions=%d p99_us=%.2f", n, skew, kib, promoted, len(queues), cacheMB, live, writeMS, float64(m.written)/float64(n*payloadSize), float64(m.read-before)/float64(live*payloadSize), m.read-before, transitions, float64(samples[(len(samples)*99-1)/100])/1e3)
	}
}
