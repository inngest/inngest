package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

type inspector func(context.Context, cluster.NodeRow, uint32) (cluster.ShardDebug, error)

type options struct {
	mode, prefer, to      string
	jobs, queues, workers int
	ttl                   time.Duration
	seeds                 []string
	inspect               inspector
	connect               func([]string) (*cluster.Client, func(), error)
}

func httpInspector(port int) inspector {
	client := &http.Client{Timeout: 3 * time.Second}
	return func(ctx context.Context, node cluster.NodeRow, sid uint32) (cluster.ShardDebug, error) {
		var empty cluster.ShardDebug
		host, _, err := net.SplitHostPort(node.Addr)
		if err != nil {
			return empty, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(host, strconv.Itoa(port))+"/debug/shards", nil)
		if err != nil {
			return empty, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return empty, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return empty, fmt.Errorf("debug shards on %s returned %s", node.ID, resp.Status)
		}
		var reply struct {
			NodeID string               `json:"node_id"`
			Shards []cluster.ShardDebug `json:"shards"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
			return empty, err
		}
		if reply.NodeID != node.ID {
			return empty, fmt.Errorf("expected node %s got %s", node.ID, reply.NodeID)
		}
		for _, s := range reply.Shards {
			if s.ShardID == sid {
				return s, nil
			}
		}
		return empty, fmt.Errorf("shard %d missing on %s", sid, node.ID)
	}
}

func (o options) selectShard(t *cluster.Table) (cluster.ShardRow, string, error) {
	if t.RF != 3 {
		return cluster.ShardRow{}, "", fmt.Errorf("expected RF3 got %d", t.RF)
	}
	var chosen cluster.ShardRow
	var to string
	for _, id := range t.QueueShardIDs {
		s := t.Shards[id]
		if len(s.InSync) != 3 || s.Primary == "" || s.MinCommittedTerm < s.Term || len(s.Expanding) != 0 || !slices.Contains(s.InSync, s.Primary) {
			continue
		}
		for _, peer := range s.InSync {
			if peer != s.Primary && (o.to == "" || peer == o.to) {
				if chosen.ShardID == 0 || s.Primary == o.prefer {
					chosen, to = s, peer
				}
				break
			}
		}
		if chosen.Primary == o.prefer && chosen.ShardID != 0 {
			break
		}
	}
	if chosen.ShardID == 0 {
		return chosen, "", errors.New("no eligible RF3 queue primary and transfer target")
	}
	return chosen, to, nil
}

func (o options) prepare(t *cluster.Table, sid uint32) (*run, error) {
	now := time.Now()
	r := &run{tag: uint64(now.UnixNano()), started: now.UnixMilli(), sid: sid, lsns: make([]uint64, o.jobs), ttl: o.ttl}
	for q := uint64(1); len(r.ptrs) < o.queues && q < 1<<24; q++ {
		p := queue.PointerKey{Scope: queue.ScopePath{L1: key(r.tag, 1), L2: key(r.tag, 2), L3: key(r.tag, 3), L4: key(r.tag, 3+q)}, KeyHash: q, BucketID: q, BucketVer: 1}
		if row, ok := t.RouteQueueGroup(p.Scope.L4); ok && row.ShardID == sid {
			r.ptrs = append(r.ptrs, p)
		}
	}
	if len(r.ptrs) != o.queues {
		return nil, errors.New("cannot route enough pointers")
	}
	return r, nil
}

func poll(ctx context.Context, fn func() error) error {
	lastLog := time.Now()
	for {
		err := fn()
		if err == nil {
			return nil
		}
		if time.Since(lastLog) > 5*time.Second {
			fmt.Printf("waiting=%q\n", err)
			lastLog = time.Now()
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w, last check: %v", ctx.Err(), err)
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (o options) replicated(ctx context.Context, c *cluster.Client, before cluster.ShardRow, floor uint64) error {
	return poll(ctx, func() error {
		t, err := c.RefreshTable(ctx)
		if err != nil {
			return err
		}
		cur := t.Shards[before.ShardID]
		if cur.Term != before.Term || cur.Primary != before.Primary || len(cur.InSync) != 3 || cur.MinCommittedTerm < cur.Term {
			return fmt.Errorf("shard changed before handoff: %+v", cur)
		}
		for _, id := range cur.InSync {
			sd, err := o.inspect(ctx, t.Nodes[id], cur.ShardID)
			if err != nil {
				return err
			}
			if sd.Term != cur.Term || sd.WALHalted || !sd.WALRegistered || sd.NeedsCatchup || sd.ApplyDiverged || sd.DurableLSN < floor || sd.CommittedLSN < floor || sd.AppliedLSN < floor || id == cur.Primary && !sd.Open {
				return fmt.Errorf("node %s term=%d open=%t WAL=%t halted=%t durable=%d committed=%d applied=%d need=%d", id, sd.Term, sd.Open, sd.WALRegistered, sd.WALHalted, sd.DurableLSN, sd.CommittedLSN, sd.AppliedLSN, floor)
			}
		}
		return nil
	})
}

func (o options) verify(ctx context.Context) error {
	c, closeClient, err := o.connect(o.seeds)
	if err != nil {
		return err
	}
	defer closeClient()
	t, err := c.RefreshTable(ctx)
	if err != nil {
		return err
	}
	before, to, err := o.selectShard(t)
	if err != nil {
		return err
	}
	r, err := o.prepare(t, before.ShardID)
	if err != nil {
		return err
	}
	fmt.Printf("mode=%s jobs=%d queues=%d shard=%d primary=%s tag=%d\n", o.mode, o.jobs, o.queues, r.sid, before.Primary, r.tag)
	if err := r.load(ctx, c, o.workers); err != nil {
		return err
	}
	held := make([]queue.ClaimedItem, 2)
	for i := range held {
		held[i], err = r.claim(ctx, c, i, "original")
		if err != nil {
			return fmt.Errorf("initial claim %d: %w", i, err)
		}
	}
	expires := min(held[0].LeaseExpiresAtMS, held[1].LeaseExpiresAtMS)
	leaseCtx, cancel := context.WithDeadline(ctx, time.UnixMilli(expires).Add(-time.Second))
	defer cancel()
	sd, err := o.inspect(leaseCtx, t.Nodes[before.Primary], r.sid)
	if err != nil {
		return err
	}
	floor := sd.CommittedLSN
	if floor < slices.Max(r.lsns)+2 {
		return fmt.Errorf("primary has not committed both claims, lsn %d", floor)
	}
	if err := o.replicated(leaseCtx, c, before, floor); err != nil {
		return err
	}
	for _, it := range held {
		if err := checkOwner(leaseCtx, c, it); err != nil {
			return err
		}
	}
	afterClient := c
	if o.mode == "external" {
		var surviving []string
		for id, n := range t.Nodes {
			if id != before.Primary && !n.Removed && !n.Degraded && n.Addr != "" {
				surviving = append(surviving, n.Addr)
			}
		}
		if len(surviving) < 2 {
			return errors.New("not enough surviving RPC seeds")
		}
		next, closeNext, err := o.connect(surviving)
		if err != nil {
			return err
		}
		defer closeNext()
		afterClient = next
	}
	start := time.Now()
	if o.mode == "external" {
		fmt.Printf("P0_FAILOVER_READY node=%s shard=%d term=%d wal_lsn=%d replicas=3 expires_ms=%d\n", before.Primary, r.sid, before.Term, floor, expires)
	} else {
		fmt.Printf("transfer_from=%s to=%s shard=%d term=%d wal_lsn=%d replicas=3\n", before.Primary, to, r.sid, before.Term, floor)
		if err := c.TransferPrimary(leaseCtx, r.sid, to); err != nil {
			return fmt.Errorf("transfer: %w", err)
		}
	}
	if err := poll(leaseCtx, func() error {
		t, err := afterClient.RefreshTable(leaseCtx)
		if err != nil {
			return err
		}
		s := t.Shards[r.sid]
		if s.Primary == "" || s.Primary == before.Primary || s.Term <= before.Term || s.MinCommittedTerm < s.Term || s.WaitLeaseBeforeOpen || len(s.InSync) < 2 || !slices.Contains(s.InSync, s.Primary) || o.mode == "transfer" && s.Primary != to {
			return fmt.Errorf("awaiting transfer, primary=%s term=%d confirmed=%d isr=%v", s.Primary, s.Term, s.MinCommittedTerm, s.InSync)
		}
		sd, err := o.inspect(leaseCtx, t.Nodes[s.Primary], r.sid)
		if err != nil {
			return err
		}
		if !sd.Open || sd.Term != s.Term || sd.WALHalted || !sd.WALRegistered || sd.NeedsCatchup || sd.ApplyDiverged || min(sd.DurableLSN, sd.AppliedLSN, sd.CommittedLSN) < floor {
			return fmt.Errorf("primary %s has not applied lsn %d", s.Primary, floor)
		}
		fmt.Printf("promoted=%s term=%d confirmed=%d committed_lsn=%d isr=%d promotion_ms=%d\n", s.Primary, s.Term, s.MinCommittedTerm, sd.CommittedLSN, len(s.InSync), time.Since(start).Milliseconds())
		return nil
	}); err != nil {
		return err
	}
	if err := r.checkLeases(leaseCtx, afterClient, held); err != nil {
		return err
	}
	if err := r.drain(ctx, afterClient); err != nil {
		return err
	}
	fmt.Printf("acked=%d lost=0 duplicates=0 Errors=0 VIOL=0\n", o.jobs)
	return nil
}
