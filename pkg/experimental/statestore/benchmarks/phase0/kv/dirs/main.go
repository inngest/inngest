package main

import (
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	setupTimeout  = 60 * time.Second
	verifyTimeout = 30 * time.Second
	rpcTimeout    = 5 * time.Second
)

type config struct {
	seeds                                               string
	duration                                            time.Duration
	writers, readers, dirs, names, page, bytes, clients int
}

func main() {
	var c config
	flag.StringVar(&c.seeds, "seeds", "", "comma-separated RPC addresses")
	flag.DurationVar(&c.duration, "duration", 30*time.Second, "write and range measurement window")
	flag.IntVar(&c.writers, "writers", 2048, "concurrent KVSet workers")
	flag.IntVar(&c.readers, "readers", 24, "concurrent keys-only KVRange workers, zero for write only")
	flag.IntVar(&c.dirs, "dirs", 0, "directory count, zero for one per KV shard")
	flag.IntVar(&c.names, "names", 32768, "preloaded names per directory")
	flag.IntVar(&c.page, "page", 64, "rows per measured page")
	flag.IntVar(&c.bytes, "bytes", 1024, "value size")
	flag.IntVar(&c.clients, "clients", 16, "independent RPC transports")
	flag.Parse()
	if c.seeds == "" || c.duration <= 0 || c.duration > time.Hour || c.writers < 1 || c.writers > 65536 ||
		c.readers < 0 || c.readers > 65536 || c.dirs < 0 || c.dirs > 4096 || c.names < 1 || c.names > 10000000 ||
		c.bytes < 16 || c.bytes > kvstore.MaxValueBytes || c.page < 1 || c.page > kvstore.MaxRangeLimit ||
		c.clients < 1 || c.clients > 256 || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	// a stuck transport close must not keep the load generator running.
	timer := time.AfterFunc(setupTimeout+c.duration+rpcTimeout+verifyTimeout+10*time.Second, func() {
		fmt.Fprintln(os.Stderr, "KVDIRS timeout during setup, measurement, verification or close")
		os.Exit(2)
	})
	if err := run(c); err != nil {
		fmt.Fprintln(os.Stderr, "KVDIRS failed", err)
		os.Exit(1)
	}
	timer.Stop()
}

type workload struct {
	config
	peers        []*cluster.Client
	directories  []kvstore.Key
	namesByIndex []string
	versions     []uint64
}

func run(c config) error {
	setup, cancel := context.WithTimeout(context.Background(), setupTimeout)
	defer cancel()
	w := workload{config: c}
	var table *cluster.Table
	for range c.clients {
		tr := tcp.New(tcp.Config{ControlStreamsPerNode: 8, BulkStreamsPerNode: 4, DialTimeout: rpcTimeout, ReadTimeout: rpcTimeout, WriteTimeout: rpcTimeout})
		defer tr.Close()
		client, err := cluster.NewClient(cluster.ClientConfig{Seeds: strings.Split(c.seeds, ","), Transport: tr, Clock: sys.NewRealClock()})
		if err != nil {
			return err
		}
		defer client.Close()
		table, err = client.RefreshTable(setup)
		if err != nil {
			return fmt.Errorf("routing: %w", err)
		}
		w.peers = append(w.peers, client)
	}
	if len(table.KVShardIDs) == 0 {
		return cluster.ErrShardNotFound
	}
	if w.dirs == 0 {
		w.dirs = len(table.KVShardIDs)
	}
	total := w.dirs * w.names
	if total < c.writers || total > 100000000 {
		return fmt.Errorf("need between %d and 100000000 total keys, got %d", c.writers, total)
	}
	var tenant [32]byte
	tag := time.Now().UnixNano()
	binary.BigEndian.PutUint64(tenant[:], uint64(tag))
	// separate directories route to separate shards before any shard
	// gets a second directory.  this keeps runs comparable across WAL counts.
	w.directories = make([]kvstore.Key, w.dirs)
	next := make(map[uint32]int)
	for i, id := range table.KVShardIDs {
		next[id] = i
	}
	for i, found := 0, 0; found < w.dirs; i++ {
		if i >= 1000000 || setup.Err() != nil {
			return fmt.Errorf("placed %d of %d directories", found, w.dirs)
		}
		key, err := kvstore.DirRouteKey(tenant, kvstore.KindValue, "p0dirs", fmt.Sprintf("d%d", i))
		if err != nil {
			return err
		}
		row, ok := table.RouteKVKey(key)
		if !ok {
			return cluster.ErrShardNotFound
		}
		slot, exists := next[row.ShardID]
		if !exists || slot >= w.dirs {
			continue
		}
		w.directories[slot] = key
		next[row.ShardID] += len(table.KVShardIDs)
		found++
	}
	w.versions = make([]uint64, total)
	w.namesByIndex = make([]string, w.names)
	for i := range w.names {
		w.namesByIndex[i] = fmt.Sprintf("k%08d", i)
	}
	fmt.Printf("KVDIRS setup tag=%d dirs=%d names=%d keys=%d writers=%d readers=%d clients=%d bytes=%d page=%d duration=%s\n", tag, w.dirs, c.names, total, c.writers, c.readers, c.clients, c.bytes, c.page, c.duration)
	start := time.Now()
	if err := parallel(setup, c.writers, func(ctx context.Context, i int) error {
		return w.write(ctx, i, time.Time{}, nil)
	}); err != nil {
		return fmt.Errorf("prefill: %w", err)
	}
	cancel()
	fmt.Printf("KVDIRS prefilled=%d elapsed_s=%.3f\n", total, time.Since(start).Seconds())
	loadErr := w.measure()
	verify, stop := context.WithTimeout(context.Background(), verifyTimeout)
	defer stop()
	start = time.Now()
	err := parallel(verify, w.dirs, func(ctx context.Context, d int) error {
		return w.scan(ctx, d, time.Time{}, nil)
	})
	if err != nil {
		return errors.Join(loadErr, fmt.Errorf("verification: %w", err))
	}
	fmt.Printf("KVDIRS verified=%d dirs=%d elapsed_s=%.3f\n", total, w.dirs, time.Since(start).Seconds())
	return loadErr
}

func parallel(ctx context.Context, n int, work func(context.Context, int) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	var first error
	var once sync.Once
	for i := range n {
		wg.Go(func() {
			if err := work(ctx, i); err != nil {
				once.Do(func() { first = err; cancel() })
			}
		})
	}
	wg.Wait()
	return first
}

func (w *workload) key(d, n int) kvstore.Key {
	k := w.directories[d]
	k.NameLen = uint8(copy(k.Name[:], w.namesByIndex[n]))
	return k
}

func (w *workload) write(ctx context.Context, worker int, end time.Time, stats *samples) error {
	cl := w.peers[worker%len(w.peers)]
	rng := rand.New(rand.NewPCG(123, uint64(worker+1)))
	value := make([]byte, w.bytes)
	for i := 16; i+8 <= len(value); i += 8 {
		binary.LittleEndian.PutUint64(value[i:], rng.Uint64())
	}
	// one writer owns each key.  the final scan can check its exact
	// acknowledged version without putting locks on the measured path.
	count := 1 + (len(w.versions)-1-worker)/w.writers
	for i := 0; ctx.Err() == nil; i++ {
		pick := i
		if stats == nil {
			if i == count {
				return nil
			}
		} else {
			if !time.Now().Before(end) {
				return nil
			}
			pick = rng.IntN(count)
		}
		index := worker + pick*w.writers
		key := w.key(index%w.dirs, index/w.dirs)
		binary.LittleEndian.PutUint64(value, uint64(index))
		binary.LittleEndian.PutUint64(value[8:], uint64(i+1))
		call, cancel := context.WithTimeout(ctx, rpcTimeout)
		start := time.Now()
		meta, err := cl.KVSet(call, kvstore.SetReq{Key: key, Value: value})
		elapsed := time.Since(start)
		cancel()
		if err == nil && meta.Version <= w.versions[index] {
			err = fmt.Errorf("key %d version %d after %d", index, meta.Version, w.versions[index])
		}
		if err == nil {
			w.versions[index] = meta.Version
		}
		if stats != nil {
			stats.record(elapsed, err)
		} else if err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (w *workload) scan(ctx context.Context, worker int, end time.Time, stats *samples) error {
	cl := w.peers[worker%len(w.peers)]
	d := worker % w.dirs
	reverse := stats != nil && (worker/w.dirs)%2 != 0
	limit := w.page
	if stats == nil {
		limit = kvstore.MaxRangeLimit
	}
	for ctx.Err() == nil {
		dir := w.directories[d]
		req := kvstore.RangeReq{Tenant: dir.Tenant, Kind: dir.Kind, Namespace: dir.Namespace(), Directory: dir.Directory(), KeysOnly: true, Limit: limit, Reverse: reverse}
		for offset := 0; offset < w.names; {
			if err := ctx.Err(); err != nil {
				return err
			}
			if stats != nil && !time.Now().Before(end) {
				return nil
			}
			call, cancel := context.WithTimeout(ctx, rpcTimeout)
			start := time.Now()
			page, err := cl.KVRange(call, req)
			elapsed := time.Since(start)
			cancel()
			if err == nil {
				err = w.checkPage(d, offset, req, page, stats == nil)
			}
			if stats != nil {
				stats.record(elapsed, err)
				if err != nil {
					continue
				}
			} else if err != nil {
				return fmt.Errorf("dir %d offset %d: %w", d, offset, err)
			}
			offset += len(page.Entries)
			req.After = page.NextCursor
		}
		if stats == nil {
			return nil
		}
		d = (d + 1) % w.dirs
		reverse = !reverse
	}
	return ctx.Err()
}

func (w *workload) checkPage(d, offset int, req kvstore.RangeReq, page kvstore.RangeResp, verify bool) error {
	want := min(req.Limit, w.names-offset)
	if len(page.Entries) != want {
		return fmt.Errorf("dir %d offset %d rows=%d want=%d", d, offset, len(page.Entries), want)
	}
	var cursor string
	for i, e := range page.Entries {
		n := offset + i
		if req.Reverse {
			n = w.names - 1 - n
		}
		if e.Key != w.key(d, n) {
			return fmt.Errorf("dir %d row %d key %q want %q", d, offset+i, e.Key.PartName(), w.namesByIndex[n])
		}
		if verify && e.Meta.Version != w.versions[n*w.dirs+d] {
			return fmt.Errorf("dir %d name %d version %d want %d", d, n, e.Meta.Version, w.versions[n*w.dirs+d])
		}
		if offset+want < w.names {
			cursor = w.namesByIndex[n]
		}
	}
	if page.HasMore != (cursor != "") || page.NextCursor != cursor {
		return fmt.Errorf("dir %d offset %d more=%t cursor=%q want=%q", d, offset, page.HasMore, page.NextCursor, cursor)
	}
	return nil
}

type samples struct {
	us       []uint32
	failures int
	first    error
}

func (s *samples) record(elapsed time.Duration, err error) {
	if err != nil {
		s.failures++
		if s.first == nil {
			s.first = err
		}
		return
	}
	s.us = append(s.us, uint32(elapsed.Microseconds()))
}

func report(op string, workers []samples, elapsed time.Duration) error {
	var first error
	var total, failed int
	for _, s := range workers {
		total += len(s.us)
		failed += s.failures
		if first == nil {
			first = s.first
		}
	}
	us := make([]uint32, 0, total)
	for _, s := range workers {
		us = append(us, s.us...)
	}
	slices.Sort(us)
	pct := func(p int) float64 {
		if total == 0 {
			return 0
		}
		return float64(us[(total*p-1)/100]) / 1000
	}
	fmt.Printf("KVDIRS op=%s workers=%d ok=%d errors=%d elapsed_s=%.6f ops_s=%.1f p50_ms=%.3f p99_ms=%.3f\n", op, len(workers), total, failed, elapsed.Seconds(), float64(total)/elapsed.Seconds(), pct(50), pct(99))
	if failed != 0 {
		return fmt.Errorf("%s had %d errors, first: %w", op, failed, first)
	}
	if len(workers) > 0 && total == 0 {
		return fmt.Errorf("no %s samples", op)
	}
	return nil
}

func (w *workload) measure() error {
	all := make([]samples, w.writers+w.readers)
	ready := make(chan struct{})
	var wg sync.WaitGroup
	var end time.Time
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for i := range all {
		wg.Go(func() {
			<-ready
			if i < w.writers {
				_ = w.write(ctx, i, end, &all[i])
			} else {
				_ = w.scan(ctx, i-w.writers, end, &all[i])
			}
		})
	}
	start := time.Now()
	end = start.Add(w.duration)
	fmt.Printf("KVDIRS begin=%s\n", start.UTC().Format(time.RFC3339Nano))
	close(ready)
	wg.Wait()
	elapsed := time.Since(start)
	return errors.Join(report("set", all[:w.writers], elapsed), report("range", all[w.writers:], elapsed))
}
