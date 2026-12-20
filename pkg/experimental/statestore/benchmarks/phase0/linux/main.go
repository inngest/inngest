package main

import (
	"bytes"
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
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

func id(prefix, seq uint64) (a [16]byte) {
	binary.BigEndian.PutUint64(a[:], prefix)
	binary.BigEndian.PutUint64(a[8:], seq)
	return
}

func pointer(tag uint64, p int) queue.PointerKey {
	q := uint64(p + 1)
	return queue.PointerKey{Scope: queue.ScopePath{L1: id(tag, 1), L2: id(tag, 2), L3: id(tag, 3), L4: id(tag, q+3)}, BucketVer: 1, BucketID: q, KeyHash: q}
}

var immutable = flag.Bool("immutable", false, "mark jobs for the immutable payload benchmark build")

func makePayload(b []byte, tag uint64, seq int) {
	binary.BigEndian.PutUint64(b, tag)
	binary.BigEndian.PutUint64(b[8:], uint64(seq))
	if *immutable {
		copy(b[len(b)-4:], "P0CD")
	}
	x := rand.NewPCG(tag, uint64(seq))
	for i := 16; i <= 616; i += 8 {
		binary.BigEndian.PutUint64(b[i:], x.Uint64())
	}
}

func queueClient(ctx context.Context, seeds []string) (*cluster.Client, func(), error) {
	tr := tcp.New(tcp.Config{ControlStreamsPerNode: 8, BulkStreamsPerNode: 4, DialTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second})
	cl, err := cluster.NewClient(cluster.ClientConfig{Seeds: seeds, Transport: tr, Clock: sys.NewRealClock()})
	if err != nil {
		tr.Close()
		return nil, nil, err
	}
	closeClient := func() { cl.Close(); tr.Close() }
	if _, err = cl.RefreshTable(ctx); err != nil {
		closeClient()
		return nil, nil, err
	}
	return cl, closeClient, nil
}

func run() error {
	seeds := flag.String("seeds", "", "RPC seed addresses")
	n := flag.Int("jobs", 16384, "total jobs")
	queues := flag.Int("queues", 64, "pointers")
	producers := flag.Int("producers", 512, "concurrent clients for enqueue")
	delay := flag.Duration("due", 0, "time from test start to common deadline")
	extend := flag.Bool("probe-extend", false, "extend each probe lease before ack at a 5 ms cadence")
	probe := flag.Duration("probe", 0, "duration of independent tenant probes")
	hold := flag.Duration("hold", 0, "pause after ingest for controlled cache eviction")
	stop := flag.String("stop-file", "", "stop probing when this file exists")
	keepGoing := flag.Bool("continue-on-rejection", false, "record every arena rejection and fail at the end")
	flag.Parse()
	if *seeds == "" || *queues <= 0 || *n < *queues || *producers <= 0 || *delay < 0 {
		return errors.New("invalid benchmark settings")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	clients := make([]*cluster.Client, 16)
	for i := range clients {
		cl, closeClient, err := queueClient(ctx, strings.Split(*seeds, ","))
		if err != nil {
			return err
		}
		defer closeClient()
		clients[i] = cl
	}
	if *probe > 0 {
		return checkIsolation(ctx, clients, *probe, *stop, *keepGoing, *extend)
	}
	begin := time.Now()
	tag := uint64(begin.UnixNano())
	due := begin.Add(*delay)
	fmt.Printf("begin=%s jobs=%d queues=%d producers=%d due_ms=%d tag=%d\n", begin.UTC().Format(time.RFC3339Nano), *n, *queues, *producers, due.UnixMilli(), tag)
	var completed, retries atomic.Int64
	var firstErr error
	var failed sync.Once
	fail := func(err error) { failed.Do(func() { firstErr = err; cancel() }) }
	var group sync.WaitGroup
	for worker := range *producers {
		group.Go(func() {
			cl := clients[worker%len(clients)]
			body := make([]byte, 1229)
			for seq := worker; seq < *n && ctx.Err() == nil; seq += *producers {
				key := id(tag, uint64(seq+1))
				gid := id(uint64(begin.UnixMilli())<<16|tag&0xffff, uint64(seq+1))
				makePayload(body, tag, seq)
				req := queue.EnqueueReq{Pointer: pointer(tag, seq%*queues), ItemID: key[:], GroupID: gid, AtMS: due.UnixMilli(), Payload: body}
				for attempt := 0; ; attempt++ {
					_, err := cl.QueueEnqueue(ctx, req)
					if err == nil || attempt > 0 && (errors.Is(err, queue.ErrDuplicateItem) || errors.Is(err, queue.ErrIdempotentDuplicate)) {
						break
					}
					if attempt == 5 || ctx.Err() != nil {
						fail(fmt.Errorf("enqueue %d: %w", seq, err))
						return
					}
					retries.Add(1)
					time.Sleep(time.Millisecond * 10 << attempt)
				}
				if count := completed.Add(1); count%500000 == 0 {
					fmt.Printf("enqueued=%d elapsed_s=%.3f\n", count, time.Since(begin).Seconds())
				}
			}
		})
	}
	group.Wait()
	if firstErr != nil {
		return firstErr
	}
	if completed.Load() != int64(*n) {
		return fmt.Errorf("incomplete enqueue %d", completed.Load())
	}
	fmt.Printf("enq_s=%.3f jobs_per_s=%.1f retries=%d until_due_ms=%d\n", time.Since(begin).Seconds(), float64(*n)/time.Since(begin).Seconds(), retries.Load(), time.Until(due).Milliseconds())
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Until(due)):
	}
	if *hold > 0 {
		time.Sleep(*hold)
	}
	drain := time.Now()
	fmt.Printf("drain_start_ms=%d\n", drain.UnixMilli())
	var acked atomic.Int64
	var once sync.Once
	var first time.Duration
	samples := make([][]int64, *queues)
	seen := make([]bool, *n)
	for q := range *queues {
		group.Go(func() {
			cl := clients[q%len(clients)]
			ptr := pointer(tag, q)
			expected := 1 + (*n-1-q) / *queues
			data := make([]byte, 1229)
			last := time.Now()
			for done := 0; done < expected; {
				start := time.Now()
				resp, err := cl.QueueClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 32, LeaseTTLMS: 60000})
				us := time.Since(start).Microseconds()
				if err != nil {
					fail(fmt.Errorf("queue %d claim after %d: %w", q, done, err))
					return
				}
				if len(resp.Items) == 0 {
					if time.Since(last) > 45*time.Second {
						fail(fmt.Errorf("queue %d stalled at %d/%d", q, done, expected))
						return
					}
					time.Sleep(2 * time.Millisecond)
					continue
				}
				once.Do(func() { first = time.Since(drain) })
				samples[q] = append(samples[q], us)
				acks := make([]queue.AckLeaseReq, 0, len(resp.Items))
				for _, it := range resp.Items {
					if len(it.Payload) != len(data) {
						fail(fmt.Errorf("wrong payload size %d", len(it.Payload)))
						return
					}
					seq := int(binary.BigEndian.Uint64(it.Payload[8:]))
					makePayload(data, tag, seq)
					key := id(tag, uint64(seq+1))
					if seq < 0 || seq >= *n || seq%*queues != q || seen[seq] || it.Pointer != ptr || !bytes.Equal(data, it.Payload) || !bytes.Equal(it.ItemID, key[:]) || queue.HashItemID(key[:]) != it.ItemIDHash || it.LeaseToken == 0 {
						fail(fmt.Errorf("invalid delivery q=%d seq=%d", q, seq))
						return
					}
					seen[seq] = true
					acks = append(acks, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken})
				}
				result, err := cl.QueueAckLeaseBatch(ctx, queue.AckLeaseBatchReq{Items: acks})
				if err != nil || len(result.Results) != len(acks) {
					fail(fmt.Errorf("ack %d result count %d: %v", q, len(result.Results), err))
					return
				}
				for _, r := range result.Results {
					if r.Err != nil {
						fail(fmt.Errorf("item ack %d: %w", q, r.Err))
						return
					}
				}
				done += len(acks)
				acked.Add(int64(len(acks)))
				last = time.Now()
			}
		})
	}
	group.Wait()
	if firstErr != nil {
		return firstErr
	}
	if acked.Load() != int64(*n) || slices.Contains(seen, false) {
		return fmt.Errorf("incomplete ack %d", acked.Load())
	}
	took := time.Since(drain)
	all := slices.Concat(samples...)
	slices.Sort(all)
	fmt.Printf("acked=%d drain_s=%.3f jobs_per_s=%.1f first_ms=%.3f batches=%d claim_p50_us=%d claim_p99_us=%d Errors=0 VIOL=0\n", acked.Load(), took.Seconds(), float64(*n)/took.Seconds(), first.Seconds()*1000, len(all), all[(len(all)-1)/2], all[(len(all)*99-1)/100])
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
