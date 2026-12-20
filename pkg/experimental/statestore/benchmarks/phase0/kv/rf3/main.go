package main

import (
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

const (
	readers = 64
	items   = 4096
	other   = "other"
)

type config struct {
	rounds, workers int
	mode            string
	timeout, settle time.Duration
}

func connect(ctx context.Context, seeds []string, streams int) (*cluster.Client, func(), error) {
	tr := tcp.New(tcp.Config{
		ControlStreamsPerNode: streams, BulkStreamsPerNode: 1,
		DialTimeout: 3 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 15 * time.Second,
	})
	c, err := cluster.NewClient(cluster.ClientConfig{Seeds: seeds, Transport: tr})
	if err != nil {
		tr.Close()
		return nil, nil, err
	}
	closeClient := func() { c.Close(); tr.Close() }
	if _, err := c.RefreshTable(ctx); err != nil {
		closeClient()
		return nil, nil, err
	}
	return c, closeClient, nil
}

func push(ctx context.Context, c *cluster.Client, k kvstore.Key, id string, value uint64, overwrite bool) error {
	b := binary.BigEndian.AppendUint64(nil, value)
	ok, err := c.KVListPush(ctx, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: id, Value: b}, Overwrite: overwrite})
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("push %q returned false", id)
	}
	return nil
}

func preload(ctx context.Context, c *cluster.Client, k kvstore.Key, ids []string, workers int) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := push(ctx, c, k, other, 0, false); err != nil {
		return err
	}
	var wg sync.WaitGroup
	var once sync.Once
	var firstErr error
	var completed atomic.Int64
	begin := time.Now()
	for worker := range workers {
		wg.Go(func() {
			for i := worker; i < len(ids) && ctx.Err() == nil; i += workers {
				if err := push(ctx, c, k, ids[i], uint64(i), false); err != nil {
					once.Do(func() { firstErr = err; cancel() })
					return
				}
				if n := completed.Add(1); n%1024 == 0 {
					fmt.Printf("phase=preload key=%s pushed=%d elapsed_s=%.3f\n", k.PartName(), n, time.Since(begin).Seconds())
				}
			}
		})
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

type result struct {
	elapsed time.Duration
	err     error
}

func millis(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func quantile(d []time.Duration, pct int) float64 {
	if len(d) == 0 {
		return -1
	}
	return millis(d[(len(d)*pct+99)/100-1])
}

// the writer uses its own TCP streams so it can make progress while all
// remove calls wait for the same list.
func burst(parent context.Context, c, writer *cluster.Client, k kvstore.Key, ids []string, timeout time.Duration, label string) (int64, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	start, stop := make(chan struct{}), make(chan struct{})
	removes := make(chan result, readers)
	var ready sync.WaitGroup
	ready.Add(readers)
	for range readers {
		go func() {
			ready.Done()
			<-start
			began := time.Now()
			err := c.KVListRemove(ctx, kvstore.RemoveReq{Key: k, IDs: ids})
			removes <- result{time.Since(began), err}
		}()
	}
	var pushes atomic.Int64
	var pushTimes []time.Duration
	var pushErr error
	var writerDone sync.WaitGroup
	if writer != nil {
		ready.Add(1)
		writerDone.Go(func() {
			ready.Done()
			<-start
			for seq := uint64(1); ; seq++ {
				select {
				case <-stop:
					return
				case <-ctx.Done():
					return
				default:
				}
				began := time.Now()
				if err := push(ctx, writer, k, other, seq, true); err != nil {
					pushErr = err
					return
				}
				pushTimes = append(pushTimes, time.Since(began))
				pushes.Add(1)
			}
		})
	}
	ready.Wait()
	begin := time.Now()
	close(start)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var removeTimes []time.Duration
	var firstErr error
	finished := 0
	for finished < readers {
		select {
		case r := <-removes:
			finished++
			if r.err == nil {
				removeTimes = append(removeTimes, r.elapsed)
			} else if firstErr == nil {
				firstErr = r.err
			}
		case <-tick.C:
			fmt.Printf("phase=progress %s elapsed_s=%.3f finished=%d success=%d outstanding=%d pushes=%d\n", label, time.Since(begin).Seconds(), finished, len(removeTimes), readers-finished, pushes.Load())
		}
	}
	close(stop)
	elapsed := time.Since(begin)
	overlap := pushes.Load()
	writerDone.Wait()
	slices.Sort(removeTimes)
	slices.Sort(pushTimes)
	if writer != nil && len(pushTimes) == 0 && pushErr == nil {
		pushErr = errors.New("no concurrent push completed")
	}
	fmt.Printf("phase=burst %s elapsed_ms=%.3f success=%d errors=%d remove_p50_ms=%.3f remove_p95_ms=%.3f remove_p99_ms=%.3f pushes=%d pushes_before_last_remove=%d push_p50_ms=%.3f push_p99_ms=%.3f remove_error=%q push_error=%q\n",
		label, millis(elapsed), len(removeTimes), readers-len(removeTimes), quantile(removeTimes, 50), quantile(removeTimes, 95), quantile(removeTimes, 99), len(pushTimes), overlap, quantile(pushTimes, 50), quantile(pushTimes, 99), fmt.Sprint(firstErr), fmt.Sprint(pushErr))
	return pushes.Load(), errors.Join(firstErr, pushErr)
}

func trial(parent context.Context, c, writer *cluster.Client, cfg config, k kvstore.Key, ids []string, label string) error {
	ctx, cancel := context.WithTimeout(parent, 20*time.Second)
	defer cancel()
	table, err := c.RefreshTable(ctx)
	if err != nil {
		return err
	}
	row, ok := table.RouteKVKey(k)
	if !ok || row.Primary == "" || len(row.Replicas) != 3 || len(row.InSync) != 3 {
		return fmt.Errorf("need a healthy RF3 KV shard, got %+v", row)
	}
	fmt.Printf("phase=begin %s utc=%s key=%s shard=%d primary=%s\n", label, time.Now().UTC().Format(time.RFC3339Nano), k.PartName(), row.ShardID, row.Primary)
	if err := preload(ctx, c, k, ids, cfg.workers); err != nil {
		return fmt.Errorf("preload: %w", err)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(cfg.settle):
	}
	// the first item survives every removal.  overwrites must preserve
	// its arrival sequence and leave the list's high watermark unchanged.
	check := c
	if writer != nil {
		check = writer
	}
	before, err := check.KVListStat(ctx, k)
	if err != nil {
		return err
	}
	if before.Count != items+1 || before.Bytes != (items+1)*8 {
		return fmt.Errorf("wrong preload stat %+v", before)
	}
	first, err := check.KVListPeek(ctx, k, 1, ^uint64(0))
	if err != nil {
		return err
	}
	if len(first) != 1 || first[0].ID != other {
		return errors.New("missing first item")
	}
	count, burstErr := burst(parent, c, writer, k, ids, cfg.timeout, label)
	verifyCtx, done := context.WithTimeout(parent, 5*time.Second)
	defer done()
	after, statErr := check.KVListStat(verifyCtx, k)
	left, peekErr := check.KVListPeek(verifyCtx, k, 2, ^uint64(0))
	verified := statErr == nil && peekErr == nil && after.Count == 1 && after.Bytes == 8 && before.LastSeq == after.LastSeq &&
		len(left) == 1 && left[0].ID == other && left[0].Seq == first[0].Seq && len(left[0].Value) == 8 && binary.BigEndian.Uint64(left[0].Value) == uint64(count)
	fmt.Printf("phase=verify %s verified=%t count=%d bytes=%d last_seq=%d expected_last_seq=%d expected_value=%d\n", label, verified, after.Count, after.Bytes, after.LastSeq, before.LastSeq, count)
	if !verified {
		return errors.Join(burstErr, statErr, peekErr, errors.New("final list mismatch"))
	}
	if burstErr != nil {
		return burstErr
	}
	return check.KVListClear(verifyCtx, k)
}

func run() error {
	var cfg config
	addrs := flag.String("seeds", "", "comma-separated RPC addresses")
	flag.StringVar(&cfg.mode, "mode", "both", "control, writer or both")
	flag.IntVar(&cfg.rounds, "rounds", 3, "rounds per mode")
	flag.IntVar(&cfg.workers, "preload-workers", 4, "concurrent preload requests")
	flag.DurationVar(&cfg.settle, "settle", 500*time.Millisecond, "pause after preload for apply")
	flag.DurationVar(&cfg.timeout, "timeout", 10*time.Second, "deadline per concurrent removal burst")
	flag.Parse()
	if *addrs == "" || cfg.workers < 1 || cfg.workers > readers || cfg.rounds < 1 || cfg.settle < 0 || cfg.timeout <= 0 || (cfg.mode != "both" && cfg.mode != "control" && cfg.mode != "writer") {
		return errors.New("invalid settings, see --help")
	}
	seeds := strings.Split(*addrs, ",")
	for i := range seeds {
		seeds[i] = strings.TrimSpace(seeds[i])
		if seeds[i] == "" {
			return errors.New("empty seed address")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	c, closeClient, err := connect(ctx, seeds, readers)
	if err != nil {
		return err
	}
	defer closeClient()
	var writer *cluster.Client
	if cfg.mode != "control" {
		w, closeWriter, err := connect(ctx, seeds, 1)
		if err != nil {
			return err
		}
		defer closeWriter()
		writer = w
	}
	ids := make([]string, items)
	for i := range ids {
		ids[i] = fmt.Sprintf("i%04d", i)
	}
	var tenant [32]byte
	copy(tenant[:], "phase0-kv-rf3")
	tag := time.Now().UnixNano()
	fmt.Printf("phase=config tag=%d ids=%d readers=%d mode=%s rounds=%d preload_workers=%d timeout=%s settle=%s\n", tag, len(ids), readers, cfg.mode, cfg.rounds, cfg.workers, cfg.timeout, cfg.settle)
	failed := map[string]error{}
	for round := 1; round <= cfg.rounds; round++ {
		for _, mode := range []string{"control", "writer"} {
			if cfg.mode != "both" && cfg.mode != mode || failed[mode] != nil {
				continue
			}
			key, err := kvstore.NewDirKey(tenant, kvstore.KindList, "phase0", "remove", fmt.Sprintf("%s-%d-%d", mode, tag, round))
			if err != nil {
				return err
			}
			label := fmt.Sprintf("mode=%s round=%d", mode, round)
			var w *cluster.Client
			if mode == "writer" {
				w = writer
			}
			if err := trial(ctx, c, w, cfg, key, ids, label); err != nil {
				fmt.Printf("phase=failed %s error=%q\n", label, err.Error())
				failed[mode] = fmt.Errorf("%s: %w", label, err)
			}
		}
	}
	return errors.Join(failed["control"], failed["writer"])
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
