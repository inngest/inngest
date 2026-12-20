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
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/admin"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

type config struct {
	seeds                                              []string
	workers, creates, clients, duplicates, rf, stripes int
}
type pool struct {
	clients    []*cluster.Client
	transports []*tcp.Transport
	admin      *admin.Client
	cfg        config
}

func (p *pool) close() {
	for _, c := range p.clients {
		_ = c.Close()
	}
	for _, tr := range p.transports {
		_ = tr.Close()
	}
}
func connect(ctx context.Context, cfg config) (*pool, error) {
	p := &pool{cfg: cfg}
	ok := false
	defer func() {
		if !ok {
			p.close()
		}
	}()
	for range cfg.clients {
		tr := tcp.New(tcp.Config{ControlStreamsPerNode: 8, BulkStreamsPerNode: 4, DialTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second})
		p.transports = append(p.transports, tr)
		c, err := cluster.NewClient(cluster.ClientConfig{Transport: tr, Seeds: cfg.seeds, Clock: sys.NewRealClock()})
		if err != nil {
			return nil, err
		}
		p.clients = append(p.clients, c)
		if _, err := c.RefreshTable(ctx); err != nil {
			return nil, err
		}
	}
	p.admin = admin.NewClient(p.transports[0], cfg.seeds...)
	ok = true
	return p, nil
}

type sample struct {
	boot           map[string]string
	records        map[string]int64
	total, batches int64
}

func (p *pool) snapshot(ctx context.Context) (sample, error) {
	out := sample{boot: map[string]string{}, records: map[string]int64{}}
	snap, err := p.admin.ClusterStatus(ctx, p.cfg.seeds)
	if err != nil {
		return out, err
	}
	if len(snap.NodeErrors) > 0 || snap.Table == nil || len(snap.Nodes) < p.cfg.rf {
		return out, fmt.Errorf("cluster status missing nodes %v", snap.NodeErrors)
	}
	kinds := map[cluster.ShardKind]int{}
	for _, row := range snap.Table.Shards {
		if row.Kind != cluster.ShardKindRun && row.Kind != cluster.ShardKindKV && row.Kind != cluster.ShardKindIdem {
			continue
		}
		if len(row.Replicas) != p.cfg.rf || len(row.InSync) != p.cfg.rf || row.Primary == "" {
			return out, fmt.Errorf("shard %d expected RF%d with all in sync, got primary %s replicas %v in_sync %v", row.ShardID, p.cfg.rf, row.Primary, row.Replicas, row.InSync)
		}
		kinds[row.Kind]++
	}
	if len(kinds) != 3 {
		return out, fmt.Errorf("missing run, KV or Idem shards %v", kinds)
	}
	for _, node := range snap.Nodes {
		if node.Status == nil {
			return out, fmt.Errorf("node %s not reachable", node.NodeID)
		}
		st := node.Status.Status
		if st.WAL.Halted || st.Closed || st.DiskFull || max(1, len(st.WALStripes)) != p.cfg.stripes {
			return out, fmt.Errorf("node %s unhealthy or stripes %d expected %d", node.NodeID, max(1, len(st.WALStripes)), p.cfg.stripes)
		}
		out.boot[node.NodeID] = st.BootID
		out.records[node.NodeID] = st.WAL.RecordsWritten
		out.total += st.WAL.RecordsWritten
		out.batches += st.WAL.BatchesWritten
	}
	return out, nil
}

func percentiles(lat []time.Duration) (float64, float64) {
	if len(lat) == 0 {
		return 0, 0
	}
	slices.Sort(lat)
	return float64(lat[(len(lat)*50-1)/100]) / 1e3, float64(lat[(len(lat)*99-1)/100]) / 1e3
}

func (p *pool) bench(ctx context.Context, v variant) error {
	cfg := p.cfg
	latency := make([]time.Duration, cfg.creates)
	var retry []time.Duration
	if cfg.duplicates > 0 {
		retry = make([]time.Duration, (cfg.creates+cfg.duplicates-1)/cfg.duplicates)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	before, err := p.snapshot(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("BEGIN mode=%s run=%s start=%s before=%v\n", v.mode, v.run, time.Now().UTC().Format(time.RFC3339Nano), before.records)
	var wg sync.WaitGroup
	var once sync.Once
	var first error
	fail := func(e error) { once.Do(func() { first = e; cancel() }) }
	begin := time.Now()
	for worker := range cfg.workers {
		wg.Go(func() {
			client := p.clients[worker%len(p.clients)]
			payload := make([]byte, 1024)
			for i := worker; i < cfg.creates && ctx.Err() == nil; i += cfg.workers {
				key := v.key("create-" + strconv.Itoa(i))
				candidate := id(key, 0)
				rng := rand.NewPCG(617, uint64(i))
				for j := 0; j < 512; j += 8 {
					binary.LittleEndian.PutUint64(payload[j:], rng.Uint64())
				}
				start := time.Now()
				got, newRun, err := v.create(ctx, client, key, candidate, payload)
				latency[i] = time.Since(start)
				if err != nil || !newRun || got.logical != candidate || got.deleted {
					fail(fmt.Errorf("%s expected fresh owner %s got %s created=%v deleted=%v err=%v", key, candidate, got.logical, newRun, got.deleted, err))
					return
				}
				if cfg.duplicates > 0 && i%cfg.duplicates == 0 {
					other := id(key, 1)
					start = time.Now()
					dup, created, err := v.create(ctx, client, key, other, payload)
					retry[i/cfg.duplicates] = time.Since(start)
					if err != nil || created || dup.logical != got.logical || dup.physical != got.physical || dup.deleted {
						fail(fmt.Errorf("%s unexpected duplicate %s created=%v deleted=%v err=%v", key, dup.logical, created, dup.deleted, err))
						return
					}
				}
			}
		})
	}
	wg.Wait()
	elapsed := time.Since(begin)
	if first != nil {
		return first
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	want := int64(cfg.rf * cfg.creates)
	if v.mode != "colocated" {
		want *= 2
	}
	deadline := time.Now().Add(10 * time.Second)
	var after sample
	for {
		time.Sleep(150 * time.Millisecond)
		after, err = p.snapshot(ctx)
		if err != nil {
			return err
		}
		if after.total-before.total >= want || time.Now().After(deadline) {
			break
		}
	}
	if len(after.boot) != len(before.boot) {
		return errors.New("node count changed")
	}
	for host, b := range before.boot {
		if after.boot[host] != b || after.records[host] < before.records[host] {
			return fmt.Errorf("node %s changed during run", host)
		}
	}
	fresh50, fresh99 := percentiles(latency)
	dup50, dup99 := percentiles(retry)
	records := after.total - before.total
	fmt.Printf("IDEMRF3 mode=%s run=%s marker_read=%t stripes=%d rf=%d workers=%d creates=%d duplicates=%d elapsed_s=%.6f runs_s=%.1f p50_us=%.1f p99_us=%.1f duplicate_p50_us=%.1f duplicate_p99_us=%.1f wal_records=%d expected_records=%d records_per_create=%.4f logical_records_per_create=%.4f wal_batches=%d\n",
		v.mode, v.run, v.guarded && v.mode == "colocated", cfg.stripes, cfg.rf, cfg.workers, cfg.creates, len(retry), elapsed.Seconds(), float64(cfg.creates)/elapsed.Seconds(), fresh50, fresh99, dup50, dup99, records, want, float64(records)/float64(cfg.creates), float64(records)/float64(cfg.creates*cfg.rf), after.batches-before.batches)
	fmt.Printf("END mode=%s after=%v\n", v.mode, after.records)
	if records < want {
		return fmt.Errorf("expected at least %d replicated records, observed %d", want, records)
	}
	return nil
}
func run() error {
	var cfg config
	seeds := flag.String("seeds", "", "comma-separated node RPC addresses")
	modes := flag.String("mode", "dedicated,kv,colocated", "comma-separated modes")
	phase := flag.String("phase", "bench", "bench, check, seed, verify or expiry")
	guard := flag.Bool("guard", false, "read colocated deletion markers before timed creates")
	name := flag.String("run", "", "unique trial key prefix")
	ttl := flag.Duration("ttl", 2*time.Hour, "must match node --key-ttl")
	flag.IntVar(&cfg.creates, "creates", 120000, "fresh creates per mode")
	flag.IntVar(&cfg.workers, "workers", 1024, "closed-loop workers")
	flag.IntVar(&cfg.clients, "clients", 8, "independent client transports")
	flag.IntVar(&cfg.duplicates, "duplicates", 4, "one duplicate check every N creates, zero disables")
	flag.IntVar(&cfg.rf, "rf", 3, "expected replication factor")
	flag.IntVar(&cfg.stripes, "stripes", 4, "expected WAL stripes per node")
	flag.Parse()
	if *name == "" || *seeds == "" || *ttl <= 0 || cfg.clients < 1 || cfg.workers < 1 || cfg.creates < 1 || cfg.duplicates < 0 || cfg.rf < 1 || cfg.stripes < 1 {
		return errors.New("set -run, -seeds and positive benchmark settings")
	}
	cfg.seeds = strings.Split(*seeds, ",")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	p, err := connect(ctx, cfg)
	if err != nil {
		return err
	}
	defer p.close()
	for _, mode := range strings.Split(*modes, ",") {
		v := variant{mode, *name, *ttl, *phase != "bench" || *guard}
		if *phase == "bench" {
			err = p.bench(ctx, v)
		} else {
			err = p.check(ctx, v, *phase)
		}
		if err != nil {
			return fmt.Errorf("%s phase %s: %w", mode, *phase, err)
		}
	}
	return nil
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
