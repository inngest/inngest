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
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"golang.org/x/sync/errgroup"
)

type run struct {
	tag     uint64
	started int64
	sid     uint32
	ptrs    []queue.PointerKey
	lsns    []uint64
	ttl     time.Duration
}

func key(a, b uint64) (v [16]byte) {
	binary.BigEndian.PutUint64(v[:], a)
	binary.BigEndian.PutUint64(v[8:], b)
	return
}

// the first two pointers each have one job.  another worker must not
// be able to claim either job while its committed lease is active.
func (r *run) pointer(i int) queue.PointerKey {
	if i < 2 {
		return r.ptrs[i]
	}
	return r.ptrs[2+(i-2)%(len(r.ptrs)-2)]
}

func (r *run) request(i int) queue.EnqueueReq {
	id := key(r.tag, uint64(i+1))
	body := make([]byte, 1229)
	copy(body, id[:])
	rng := rand.NewPCG(r.tag, uint64(i))
	for at := 16; at <= 616; at += 8 {
		binary.BigEndian.PutUint64(body[at:], rng.Uint64())
	}
	copy(body[len(body)-4:], "P0CD")
	return queue.EnqueueReq{Pointer: r.pointer(i), ItemID: id[:], GroupID: key(uint64(r.started)<<16|r.tag&65535, uint64(i+1)), AtMS: r.started - 1000, Payload: body}
}

func (r *run) validate(it queue.ClaimedItem, ptr queue.PointerKey, owner string) (int, error) {
	if len(it.ItemID) != 16 {
		return 0, fmt.Errorf("invalid item ID %x", it.ItemID)
	}
	seq := binary.BigEndian.Uint64(it.ItemID[8:])
	if seq == 0 || seq > uint64(len(r.lsns)) {
		return 0, fmt.Errorf("unexpected sequence %d", seq)
	}
	i := int(seq - 1)
	req := r.request(i)
	if !bytes.Equal(it.ItemID, req.ItemID) || it.ItemIDHash != queue.HashItemID(req.ItemID) || it.Pointer != ptr || ptr != req.Pointer || it.GroupID != req.GroupID || !bytes.Equal(it.Payload, req.Payload) || it.EnqueueLSN != r.lsns[i] {
		return 0, fmt.Errorf("wrong ID, pointer, group, payload or enqueue LSN at job %d (lsn %d/%d bytes %d)", i, it.EnqueueLSN, r.lsns[i], len(it.Payload))
	}
	if queue.ShardIDFromLeaseToken(it.LeaseToken) != r.sid || it.ClientID != owner || it.Provisional || it.LeaseExpiresAtMS <= time.Now().UnixMilli() {
		return 0, fmt.Errorf("invalid lease at job %d owner=%q token=%d", i, it.ClientID, it.LeaseToken)
	}
	return i, nil
}

func (r *run) load(ctx context.Context, c *cluster.Client, workers int) error {
	g, ctx := errgroup.WithContext(ctx)
	for worker := range workers {
		g.Go(func() error {
			for i := worker; i < len(r.lsns); i += workers {
				req := r.request(i)
				resp, err := c.QueueEnqueue(ctx, req)
				if err != nil {
					return fmt.Errorf("enqueue %d: %w", i, err)
				}
				if resp.LSN == 0 || resp.ItemIDHash != queue.HashItemID(req.ItemID) {
					return fmt.Errorf("invalid enqueue reply %d", i)
				}
				r.lsns[i] = resp.LSN
			}
			return nil
		})
	}
	return g.Wait()
}

func (r *run) claim(ctx context.Context, c *cluster.Client, i int, owner string) (queue.ClaimedItem, error) {
	ptr := r.pointer(i)
	response, err := c.QueueClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: owner, LeaseTTLMS: r.ttl.Milliseconds()})
	if err != nil {
		return queue.ClaimedItem{}, err
	}
	if len(response.Items) != 1 {
		return queue.ClaimedItem{}, fmt.Errorf("expected a single held job %d, got %d", i, len(response.Items))
	}
	it := response.Items[0]
	_, err = r.validate(it, ptr, owner)
	return it, err
}

func ack(it queue.ClaimedItem) queue.AckLeaseReq {
	return queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken, ClientID: it.ClientID}
}

func checkOwner(ctx context.Context, c *cluster.Client, it queue.ClaimedItem) error {
	cur, err := c.QueueGetItem(ctx, queue.GetItemReq{ItemIDHash: it.ItemIDHash, Pointer: &it.Pointer})
	if err != nil {
		return fmt.Errorf("read held item: %w", err)
	}
	if !cur.InProgress || cur.Provisional || cur.LeaseToken != it.LeaseToken || cur.ClientID != it.ClientID || cur.LeaseExpiresAtMS != it.LeaseExpiresAtMS || cur.LeaseExpiresAtMS <= time.Now().UnixMilli() {
		return fmt.Errorf("lease changed or expired, owner=%q/%q token=%d/%d expires=%d/%d", cur.ClientID, it.ClientID, cur.LeaseToken, it.LeaseToken, cur.LeaseExpiresAtMS, it.LeaseExpiresAtMS)
	}
	other, err := c.QueueClaimBatch(ctx, queue.ClaimBatchReq{Pointer: it.Pointer, MaxItems: 1, ClientID: "competing"})
	if err != nil {
		return fmt.Errorf("check competing claim: %w", err)
	}
	if len(other.Items) != 0 {
		return fmt.Errorf("held job also returned to competing owner")
	}
	return nil
}

func (r *run) checkLeases(ctx context.Context, c *cluster.Client, held []queue.ClaimedItem) error {
	for _, it := range held {
		if err := checkOwner(ctx, c, it); err != nil {
			return err
		}
	}
	if err := c.QueueAckLease(ctx, ack(held[0])); err != nil {
		return fmt.Errorf("valid old ack: %w", err)
	}
	old := held[1]
	if err := c.QueueUnclaimAndPark(ctx, queue.UnclaimAndParkReq{Pointer: old.Pointer, Items: []queue.AckLeaseReq{ack(old)}, ClientID: old.ClientID}); err != nil {
		return fmt.Errorf("valid unclaim: %w", err)
	}
	fresh, err := r.claim(ctx, c, 1, "successor")
	if err != nil {
		return fmt.Errorf("reclaim: %w", err)
	}
	if fresh.LeaseToken == old.LeaseToken {
		return errors.New("lease token reused")
	}
	if err := c.QueueAckLease(ctx, ack(old)); !errors.Is(err, queue.ErrInvalidLease) {
		return fmt.Errorf("stale ack returned %v", err)
	}
	if err := c.QueueRequeue(ctx, queue.RequeueReq{ItemIDHash: old.ItemIDHash, LeaseToken: old.LeaseToken, ClientID: old.ClientID, NewAtMS: time.Now().UnixMilli()}); !errors.Is(err, queue.ErrInvalidLease) {
		return fmt.Errorf("stale requeue returned %v", err)
	}
	if err := checkOwner(ctx, c, fresh); err != nil {
		return err
	}
	if err := c.QueueAckLease(ctx, ack(fresh)); err != nil {
		return fmt.Errorf("valid new ack: %w", err)
	}
	fmt.Printf("held_verified=2 new_token=%d valid_unclaim=1 valid_reclaim=1 stale_ack_rejected=1 stale_requeue_rejected=1\n", fresh.LeaseToken)
	return nil
}

func (r *run) drain(ctx context.Context, c *cluster.Client) error {
	seen := make([]bool, len(r.lsns))
	seen[0], seen[1] = true, true
	g, ctx := errgroup.WithContext(ctx)
	for q, ptr := range r.ptrs {
		g.Go(func() error {
			expected := 1
			if q >= 2 {
				expected = 1 + (len(r.lsns)-1-q)/(len(r.ptrs)-2)
			}
			clientID := fmt.Sprintf("drain-%d", q)
			remaining := expected
			if q < 2 {
				remaining = 0
			}
			for {
				resp, err := c.QueueClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, ClientID: clientID, MaxItems: 32, LeaseTTLMS: r.ttl.Milliseconds()})
				if err != nil {
					return fmt.Errorf("drain pointer %d: %w", q, err)
				}
				if len(resp.Items) == 0 {
					if remaining == 0 {
						return nil
					}
					return fmt.Errorf("pointer %d missing %d of %d committed jobs", q, remaining, expected)
				}
				acks := make([]queue.AckLeaseReq, len(resp.Items))
				for j, it := range resp.Items {
					i, err := r.validate(it, ptr, clientID)
					if err != nil {
						return err
					}
					if seen[i] || remaining == 0 {
						return fmt.Errorf("unexpected duplicate %d on pointer %d", i, q)
					}
					seen[i] = true
					remaining--
					acks[j] = ack(it)
				}
				result, err := c.QueueAckLeaseBatch(ctx, queue.AckLeaseBatchReq{Items: acks})
				if err != nil || len(result.Results) != len(acks) {
					return fmt.Errorf("ack batch pointer %d results=%d wanted=%d err=%v", q, len(result.Results), len(acks), err)
				}
				for _, item := range result.Results {
					if item.Err != nil {
						return fmt.Errorf("ack item: %w", item.Err)
					}
				}
			}
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	if slices.Contains(seen, false) {
		return errors.New("missing job after drain")
	}
	return nil
}

func connect(seeds []string) (*cluster.Client, func(), error) {
	tr := tcp.New(tcp.Config{ControlStreamsPerNode: 16, BulkStreamsPerNode: 8, DialTimeout: time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second})
	c, err := cluster.NewClient(cluster.ClientConfig{Seeds: seeds, Transport: tr})
	if err != nil {
		tr.Close()
		return nil, nil, err
	}
	return c, func() { c.Close(); tr.Close() }, nil
}

func main() {
	var o options
	seeds := flag.String("seeds", "", "comma-separated RPC seeds")
	flag.StringVar(&o.mode, "mode", "", "transfer or external")
	flag.StringVar(&o.prefer, "prefer", "n3-d0", "preferred current primary")
	flag.StringVar(&o.to, "to", "", "required transfer target, optional")
	flag.IntVar(&o.jobs, "jobs", 16384, "total jobs including two held jobs")
	flag.IntVar(&o.queues, "queues", 32, "pointers on the selected shard")
	flag.IntVar(&o.workers, "producers", 128, "concurrent enqueues")
	flag.DurationVar(&o.ttl, "ttl", 3*time.Minute, "confirmed claim lease TTL")
	port := flag.Int("http-port", 8080, "port serving /debug/shards")
	flag.Parse()
	if *seeds == "" || o.workers < 1 || o.jobs < o.queues || o.queues < 3 || o.ttl <= 0 || (o.mode != "external" && o.mode != "transfer") || o.to != "" && o.mode != "transfer" {
		fmt.Fprintln(os.Stderr, "set --mode transfer or external and --seeds, with jobs >= queues >= 3")
		os.Exit(2)
	}
	o.seeds = strings.Split(*seeds, ",")
	o.inspect = httpInspector(*port)
	o.connect = connect
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if err := o.verify(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "Errors=1 VIOL=1 %v\n", err)
		os.Exit(1)
	}
}
