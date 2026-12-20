package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"golang.org/x/sync/errgroup"
)

func id(prefix, seq uint64) (v [16]byte) {
	binary.BigEndian.PutUint64(v[:], prefix)
	binary.BigEndian.PutUint64(v[8:], seq)
	return v
}

func job(start time.Time, index int) queue.EnqueueReq {
	tag, seq := uint64(start.UnixNano()), uint64(index+1)
	scope := id(tag, seq)
	item := id(tag, seq)
	var payload [11]byte
	copy(payload[:], "p0q")
	binary.BigEndian.PutUint64(payload[3:], seq)
	return queue.EnqueueReq{
		Pointer: queue.PointerKey{
			Scope:     queue.ScopePath{L1: scope, L2: scope, L3: scope, L4: scope},
			BucketVer: 1, BucketID: seq, KeyHash: seq,
		},
		ItemID: item[:], GroupID: id(uint64(start.UnixMilli())<<16|tag&0xffff, seq),
		AtMS: start.UnixMilli(), Payload: payload[:],
	}
}

func enqueue(ctx context.Context, cl *cluster.Client, req queue.EnqueueReq) error {
	res, err := cl.QueueEnqueue(ctx, req)
	if err != nil {
		return err
	}
	if res.ItemIDHash != queue.HashItemID(req.ItemID) {
		return errors.New("enqueue returned wrong item hash")
	}
	return nil
}

func drain(ctx context.Context, cl *cluster.Client, req queue.EnqueueReq) error {
	deadline := time.Now().Add(30 * time.Second)
	for {
		res, err := cl.QueueClaimBatch(ctx, queue.ClaimBatchReq{Pointer: req.Pointer, MaxItems: 2, LeaseTTLMS: 60000})
		if err != nil {
			return fmt.Errorf("claim: %w", err)
		}
		if len(res.Items) == 0 && time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Millisecond):
				continue
			}
		}
		if len(res.Items) != 1 {
			return fmt.Errorf("expected one item, received %d", len(res.Items))
		}
		it := res.Items[0]
		if it.Pointer != req.Pointer || it.GroupID != req.GroupID || it.ItemIDHash != queue.HashItemID(req.ItemID) ||
			!bytes.Equal(it.ItemID, req.ItemID) || !bytes.Equal(it.Payload, req.Payload) || it.LeaseToken == 0 {
			return errors.New("invalid delivery")
		}
		if err := cl.QueueAckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
			return fmt.Errorf("ack: %w", err)
		}
		return nil
	}
}

type operation func(context.Context, *cluster.Client, queue.EnqueueReq) error

func phase(ctx context.Context, clients []*cluster.Client, workers int, start time.Time, lo, hi int, name string, op operation) error {
	begin := time.Now()
	g, ctx := errgroup.WithContext(ctx)
	var done atomic.Int64
	for worker := range min(workers, hi-lo) {
		g.Go(func() error {
			cl := clients[worker%len(clients)]
			for i := lo + worker; i < hi; i += workers {
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := op(ctx, cl, job(start, i)); err != nil {
					return fmt.Errorf("%s index=%d: %w", name, i, err)
				}
				if count := done.Add(1); count%100000 == 0 {
					fmt.Printf("partial_progress op=%s range_start=%d completed=%d target=%d elapsed_s=%.3f\n", name, lo, count, hi-lo, time.Since(begin).Seconds())
				}
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	if done.Load() != int64(hi-lo) {
		return fmt.Errorf("%s incomplete count=%d expected=%d", name, done.Load(), hi-lo)
	}
	fmt.Printf("partial_phase_done op=%s range_start=%d completed=%d elapsed_s=%.3f\n", name, lo, done.Load(), time.Since(begin).Seconds())
	return nil
}

// check each side of the drain boundary before the metrics window starts.
// the count alone cannot show whether an acknowledged item still exists.
func check(ctx context.Context, cl *cluster.Client, start time.Time, n, acked int) error {
	for _, i := range []int{0, acked / 2, acked - 1, acked, acked + (n-acked)/2, n - 1} {
		if i < 0 || i >= n {
			continue
		}
		req := job(start, i)
		hash := queue.HashItemID(req.ItemID)
		it, err := cl.QueueGetItem(ctx, queue.GetItemReq{Pointer: &req.Pointer, ItemIDHash: hash})
		if i < acked {
			if !errors.Is(err, queue.ErrNotFound) {
				return fmt.Errorf("acknowledged index=%d expected not found, got %v", i, err)
			}
			continue
		}
		if err != nil {
			return fmt.Errorf("live index=%d: %w", i, err)
		}
		if it.InProgress || it.Pointer != req.Pointer || it.ItemIDHash != hash || it.GroupID != req.GroupID ||
			!bytes.Equal(it.ItemID, req.ItemID) || !bytes.Equal(it.Payload, req.Payload) {
			return fmt.Errorf("invalid live item index=%d", i)
		}
	}
	return nil
}

func run() error {
	seeds := flag.String("seeds", "", "comma-separated RPC seed addresses")
	n := flag.Int("jobs", 1_000_000, "one job per pointer, a positive multiple of ten")
	workers := flag.Int("workers", 512, "maximum concurrent queue requests")
	hold := flag.Duration("hold", 12*time.Second, "quiet time at each live count")
	flag.Parse()
	if *n <= 0 || *n%10 != 0 || *workers <= 0 || *workers > 4096 || *hold < 0 {
		return errors.New("invalid jobs, workers or hold")
	}
	addrs := strings.Split(*seeds, ",")
	for i, s := range addrs {
		addrs[i] = strings.TrimSpace(s)
		if addrs[i] == "" {
			return errors.New("missing RPC seed")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	clients := make([]*cluster.Client, min(16, *workers))
	for i := range clients {
		tr := tcp.New(tcp.Config{ControlStreamsPerNode: 8, BulkStreamsPerNode: 4, DialTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second})
		defer tr.Close()
		cl, err := cluster.NewClient(cluster.ClientConfig{Transport: tr, Seeds: addrs, Clock: sys.NewRealClock()})
		if err != nil {
			return err
		}
		defer cl.Close()
		if _, err = cl.RefreshTable(ctx); err != nil {
			return err
		}
		clients[i] = cl
	}
	start := time.Now()
	fmt.Printf("partial_begin jobs=%d workers=%d payload_bytes=11 tag=%d unix_ms=%d\n", *n, *workers, start.UnixNano(), start.UnixMilli())
	if err := phase(ctx, clients, *workers, start, 0, *n, "enqueue", enqueue); err != nil {
		return err
	}
	acked := 0
	for _, live := range []int{*n, *n / 5, *n / 10, 0} {
		target := *n - live
		if target > acked {
			if err := phase(ctx, clients, *workers, start, acked, target, "ack", drain); err != nil {
				return err
			}
			acked = target
		}
		if err := check(ctx, clients[0], start, *n, acked); err != nil {
			return err
		}
		fmt.Printf("partial_hold_start live=%d enqueued=%d acked=%d unix_ms=%d hold_ms=%d\n", live, *n, acked, time.Now().UnixMilli(), hold.Milliseconds())
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(*hold):
		}
		fmt.Printf("partial_hold_end live=%d enqueued=%d acked=%d unix_ms=%d\n", live, *n, acked, time.Now().UnixMilli())
	}
	fmt.Printf("partial_done live=0 enqueued=%d acked=%d Errors=0 VIOL=0\n", *n, acked)
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "partial_error %v\n", err)
		os.Exit(1)
	}
}
