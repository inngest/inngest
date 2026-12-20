package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/oklog/ulid/v2"
)

var checkBody = []byte("owner-check")

// a lost response leaves the server's durable write intact.
type loseReply struct {
	cluster.RPCTransport
	lost atomic.Bool
}

func (l *loseReply) Call(ctx context.Context, addr string, op uint8, payload []byte) (uint8, []byte, error) {
	code, b, err := l.RPCTransport.Call(ctx, addr, op, payload)
	if err == nil && op == cluster.MsgCreateRun {
		resp, e := cluster.DecodeCreateRunResp(b)
		if e == nil && cluster.DecodeWireError(resp.Err) == nil && l.lost.CompareAndSwap(false, true) {
			return 0, nil, io.ErrUnexpectedEOF
		}
	}
	return code, b, err
}
func (p *pool) race(ctx context.Context, v variant) error {
	key := v.key("race")
	const competitors = 16
	var outcomes [competitors]struct {
		o       owner
		created bool
		err     error
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range outcomes {
		wg.Go(func() {
			<-start
			out := &outcomes[i]
			out.o, out.created, out.err = v.create(ctx, p.clients[i%len(p.clients)], key, id(key, i), checkBody)
		})
	}
	close(start)
	wg.Wait()
	winner := outcomes[0].o
	claimed, proposed := 0, false
	for i, out := range outcomes {
		if out.err != nil || out.o.logical != winner.logical || out.o.physical != winner.physical || out.o.deleted {
			return fmt.Errorf("race result %d owner %s expected %s, err=%v", i, out.o.logical, winner.logical, out.err)
		}
		if out.created {
			claimed++
		}
		if winner.logical == id(key, i) {
			proposed = true
		}
	}
	if !proposed || claimed != 1 {
		return fmt.Errorf("winner proposed=%t successful creates=%d", proposed, claimed)
	}
	if err := p.verifyOwner(ctx, v, key, winner.logical, false); err != nil {
		return err
	}
	lostKey := v.key("lost")
	tr := &loseReply{RPCTransport: p.transports[0]}
	c, err := cluster.NewClient(cluster.ClientConfig{Seeds: p.cfg.seeds, Transport: tr})
	if err != nil {
		return err
	}
	defer c.Close()
	_, _, err = v.create(ctx, c, lostKey, id(lostKey, 0), checkBody)
	if !tr.lost.Load() {
		return fmt.Errorf("no create response intercepted, error %v", err)
	}
	if err := p.verifyOwner(ctx, v, lostKey, id(lostKey, 0), false); err != nil {
		return err
	}
	fmt.Printf("CHECK mode=%s race=%d creates=%d winner=%s lost_reply=true\n", v.mode, competitors, claimed, winner.logical)
	return nil
}

func (p *pool) verifyOwner(ctx context.Context, v variant, key string, logical ulid.ULID, deleted bool) error {
	c := p.clients[len(p.clients)-1]
	var o owner
	var err error
	deadline := time.Now().Add(3 * time.Second)
	for {
		o, err = v.lookup(ctx, c, key)
		if err != nil || o.deleted == deleted || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil || o.logical != logical || o.deleted != deleted {
		return fmt.Errorf("lookup %s got %s deleted=%t want %s deleted=%t err=%v", key, o.logical, o.deleted, logical, deleted, err)
	}
	exists, err := c.RecordExists(ctx, o.physical)
	if err != nil || exists == deleted {
		return fmt.Errorf("record %s exists=%t deleted=%t err=%v", o.physical, exists, deleted, err)
	}
	if v.mode == "colocated" {
		external, err := c.RecordExists(ctx, logical)
		if err != nil || external {
			return fmt.Errorf("unexpected direct logical ID lookup %s exists=%v err=%v", logical, external, err)
		}
	}
	again, created, err := v.create(ctx, c, key, id(key, 99), checkBody)
	if err != nil || created || again.logical != logical || again.physical != o.physical || again.deleted != deleted {
		return fmt.Errorf("retry %s returned %s deleted=%t created=%t err=%v", key, again.logical, again.deleted, created, err)
	}
	return nil
}

func (p *pool) fixtures(ctx context.Context, v variant, seed bool) error {
	for i := range 8 {
		key := v.key(fmt.Sprintf("fixture-%d", i))
		candidate := id(key, 0)
		deleted := i%2 == 1
		if seed {
			o, created, err := v.create(ctx, p.clients[0], key, candidate, checkBody)
			if err != nil || !created || o.logical != candidate {
				return fmt.Errorf("seed %s got %s created=%t err=%v", key, o.logical, created, err)
			}
			if deleted {
				if err := v.remove(ctx, p.clients[0], key, o); err != nil {
					return err
				}
			}
		}
		if err := p.verifyOwner(ctx, v, key, candidate, deleted); err != nil {
			return err
		}
	}
	fmt.Printf("CHECK mode=%s run=%s seeded=%t live=4 deleted=4 owner_and_retry=true direct_external_id=%t\n", v.mode, v.run, seed, v.mode != "colocated")
	return nil
}

func (p *pool) expiry(ctx context.Context, v variant) error {
	if v.ttl > 30*time.Second || v.ttl < 2*time.Second {
		return errors.New("use 2s..30s for both server key TTL and -ttl in expiry mode")
	}
	if err := p.fixtures(ctx, v, true); err != nil {
		return err
	}
	time.Sleep(v.ttl + time.Second)
	c := p.clients[0]
	for i := range 8 {
		key := v.key(fmt.Sprintf("fixture-%d", i))
		_, err := v.lookup(ctx, c, key)
		if !errors.Is(err, record.ErrNotFound) && !errors.Is(err, kvstore.ErrNotFound) {
			return fmt.Errorf("expired key %s still claimed or lookup failed: %v", key, err)
		}
		candidate := id(key, 1)
		o, created, err := v.create(ctx, c, key, candidate, checkBody)
		if err != nil || !created || o.logical != candidate {
			return fmt.Errorf("reuse %s got %s created=%t err=%v", key, o.logical, created, err)
		}
		oldID := id(key, 0)
		if v.mode == "colocated" {
			oldID = id(key, -1)
		}
		exists, err := c.RecordExists(ctx, oldID)
		if err != nil || exists != (i%2 == 0) {
			return fmt.Errorf("original record %s exists=%t err=%v", oldID, exists, err)
		}
		if err := p.verifyOwner(ctx, v, key, candidate, false); err != nil {
			return err
		}
	}
	fmt.Printf("CHECK mode=%s expired=8 old_live=4 old_deleted=4 new_owners=8\n", v.mode)
	return nil
}
func (p *pool) check(ctx context.Context, v variant, phase string) error {
	switch phase {
	case "check":
		return p.race(ctx, v)
	case "seed", "verify":
		return p.fixtures(ctx, v, phase == "seed")
	case "expiry":
		return p.expiry(ctx, v)
	default:
		return fmt.Errorf("unknown phase %q", phase)
	}
}
