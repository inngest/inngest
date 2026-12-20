// command walsweep measures independent WALs on the filesystem under TMPDIR.
// each run removes only its temporary directory after all WALs close.
package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

const (
	shards = 12
	chunk  = 40
)

type measuredStore struct {
	*sys.OSFileStore
	mu    sync.Mutex
	syncs []time.Duration
}

type measuredFile struct {
	sys.File
	store *measuredStore
}

func (s *measuredStore) Open(name string) (sys.File, error) {
	f, err := s.OSFileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &measuredFile{f, s}, nil
}

// Preallocate keeps the Linux allocation path active on the wrapped file.
func (f *measuredFile) Preallocate(n int64) error {
	if p, ok := f.File.(sys.Preallocator); ok {
		return p.Preallocate(n)
	}
	return nil
}

func (f *measuredFile) Fdatasync() error {
	start := time.Now()
	err := f.File.Fdatasync()
	elapsed := time.Since(start)
	f.store.mu.Lock()
	f.store.syncs = append(f.store.syncs, elapsed)
	f.store.mu.Unlock()
	return err
}

func corpus() [][]byte {
	rng := rand.New(rand.NewPCG(42, 17))
	payloads := make([][]byte, 4000)
	template := bytes.Repeat([]byte(`{"queue":"priority","task":"execute","state":"pending","attempt":1,"body":"sample"}`), 80)
	for i := range payloads {
		n := 128
		if i%10 == 9 {
			n = 6144
		} else if i%10 >= 6 {
			n = 1024
		}
		p := bytes.Clone(template[:n])
		for j := 0; j < 64+n/16; j += 8 {
			binary.LittleEndian.PutUint64(p[j:], rng.Uint64())
		}
		payloads[i] = p
	}
	return payloads
}

type stripe struct {
	w                *wal.WAL
	fs               *measuredStore
	primary, replica int
}

type counters struct {
	records, batches, raw, disk, lz4, samples int64
	syncs                                     []time.Duration
}

func (c *counters) add(st wal.Stats, times []time.Duration) {
	c.records += st.RecordsWritten
	c.batches += st.BatchesWritten
	c.raw += st.RawBytesWritten
	c.disk += st.DiskBytesWritten
	c.lz4 += st.LZ4Batches
	for _, n := range st.FsyncDurationBuckets {
		c.samples += int64(n)
	}
	c.syncs = append(c.syncs, times...)
}

func percentileUS(times []time.Duration, p int) float64 {
	if len(times) == 0 {
		return 0
	}
	return float64(times[(len(times)*p-1)/100]) / float64(time.Microsecond)
}

func ratio(a, b int64) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b)
}

func (c counters) report(elapsed time.Duration) string {
	slices.Sort(c.syncs)
	return fmt.Sprintf("records=%d records_s=%.1f batches=%d batches_s=%.1f rec_batch=%.2f raw_B_batch=%.1f disk_B_batch=%.1f raw_disk=%.3f lz4_pct=%.2f wal_fsync_samples=%d wal_fsync_s=%.1f fdatasync=%d fdatasync_s=%.1f sync_p50_us=%.1f sync_p99_us=%.1f",
		c.records, float64(c.records)/elapsed.Seconds(), c.batches, float64(c.batches)/elapsed.Seconds(),
		ratio(c.records, c.batches), ratio(c.raw, c.batches), ratio(c.disk, c.batches), ratio(c.raw, c.disk), 100*ratio(c.lz4, c.batches),
		c.samples, float64(c.samples)/elapsed.Seconds(), len(c.syncs), float64(len(c.syncs))/elapsed.Seconds(), percentileUS(c.syncs, 50), percentileUS(c.syncs, 99))
}

type source struct {
	batches   int
	lag, wait []time.Duration
	err       error
}

// produce keeps one writer per shard.  replica chunks force the same sync
// as AppendBatchStaged in shard/runtime_follower.go.  primaries use the
// group commit timer unless an append fills a batch.
func (s *source) produce(w *wal.WAL, id, rounds int, period time.Duration, start, stop time.Time, data [][]byte) error {
	var records [chunk]wal.Record
	for i := range records {
		records[i] = wal.Record{Type: wal.RecQueueOp, ShardID: uint32(id + 1), Term: 1}
	}
	due := start.Add(period * time.Duration(id) / shards)
	for n := range rounds {
		time.Sleep(time.Until(due))
		now := time.Now()
		if now.After(stop) {
			break
		}
		s.lag = append(s.lag, now.Sub(due))
		due = due.Add(period)
		for i := range records {
			records[i].Payload = data[((n*shards+id)*chunk+i)%len(data)]
		}
		if id%3 == 0 {
			for _, r := range records {
				if _, err := w.Append(r); err != nil {
					return err
				}
			}
		} else {
			sa, err := w.AppendBatchStaged(records[:], true)
			if err != nil {
				return err
			}
			if err = w.WaitDurable(sa); err != nil {
				return err
			}
			s.wait = append(s.wait, time.Since(now))
		}
		s.batches++
	}
	return nil
}

func run(k, rate int, duration time.Duration, data [][]byte) (total counters, err error) {
	rounds := int(duration.Seconds() * float64(rate) / (shards * chunk))
	if k < 1 || k > 64 || rate < 1 || rounds < 1 {
		return total, errors.New("invalid stripe count, rate or duration")
	}
	dir, err := os.MkdirTemp("", "walsweep-")
	if err != nil {
		return total, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	stripes := make([]stripe, k)
	for i := range stripes {
		fs, e := sys.NewOSFileStore(filepath.Join(dir, strconv.Itoa(i)))
		if e != nil {
			return total, e
		}
		store := &measuredStore{OSFileStore: fs}
		w, e := wal.Open(store, wal.WithPerShardLSN(true), wal.WithWALDelay(time.Millisecond), wal.WithLZ4(true), wal.WithDisableSync(false))
		if e != nil {
			return total, e
		}
		defer func() { err = errors.Join(err, w.Close()) }()
		stripes[i] = stripe{w: w, fs: store}
		store.syncs = nil
	}
	var sources [shards]source
	var wg sync.WaitGroup
	period := duration / time.Duration(rounds)
	start := time.Now().Add(5 * time.Millisecond)
	stop := start.Add(duration + duration/2)
	for id := range shards {
		st := &stripes[id%k]
		if id%3 == 0 {
			st.primary++
		} else {
			st.replica++
		}
		wg.Go(func() { src := &sources[id]; src.err = src.produce(st.w, id, rounds, period, start, stop, data) })
	}
	wg.Wait()
	for _, st := range stripes {
		if err = st.w.FlushSync(); err != nil {
			return total, err
		}
	}
	elapsed := max(time.Since(start), duration)
	var lag, wait []time.Duration
	for id, src := range sources {
		if src.err != nil {
			return total, src.err
		}
		if got, want := stripes[id%k].w.ShardDurableLSN(uint32(id+1)), uint64(src.batches*chunk); got != want {
			return total, fmt.Errorf("shard %d durable %d want %d", id+1, got, want)
		}
		lag = append(lag, src.lag...)
		wait = append(wait, src.wait...)
	}
	slices.Sort(lag)
	slices.Sort(wait)
	var peak int64
	active := 0
	for i, st := range stripes {
		stats := st.w.Stats()
		var c counters
		st.fs.mu.Lock()
		c.add(stats, st.fs.syncs)
		total.add(stats, st.fs.syncs)
		st.fs.mu.Unlock()
		if c.records > 0 {
			active++
		}
		peak = max(peak, c.records)
		fmt.Printf("STRIPE k=%d index=%d primary=%d replica=%d %s\n", k, i, st.primary, st.replica, c.report(elapsed))
	}
	if total.records != int64(len(lag)*chunk) {
		return total, fmt.Errorf("records %d want %d", total.records, len(lag)*chunk)
	}
	fmt.Printf("WALSWEEP k=%d active=%d max_mean=%.3f elapsed_s=%.4f target=%d complete=%t launch_p99_us=%.1f replica_p99_us=%.1f %s\n",
		k, active, ratio(peak*int64(k), total.records), elapsed.Seconds(), rounds*shards*chunk, len(lag) == rounds*shards, percentileUS(lag, 99), percentileUS(wait, 99), total.report(elapsed))
	return total, nil
}

func main() {
	duration := flag.Duration("duration", 6*time.Second, "offered duration per stripe count")
	rate := flag.Int("rate", 240000, "offered WAL records per second across 12 shards")
	ks := flag.String("stripes", "1,2,4,8,16", "comma-separated stripe counts")
	flag.Parse()
	fmt.Printf("PREFLIGHT temp=%s go=%s gomaxprocs=%d duration=%s rate=%d shards=12 primary=4 replica=8 chunk=40 delay=1ms lz4=true native_sync=true standalone=true\n", os.TempDir(), runtime.Version(), runtime.GOMAXPROCS(0), *duration, *rate)
	data := corpus()
	for _, field := range strings.Split(*ks, ",") {
		k, err := strconv.Atoi(field)
		if err != nil {
			log.Fatal(err)
		}
		if _, err = run(k, *rate, *duration, data); err != nil {
			log.Fatal(err)
		}
	}
}
