package payload_test

import (
	"bytes"
	"container/list"
	"encoding/binary"
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	cold "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

type lease struct {
	lsn, token uint64
	expiry     int64
}

// the replica assigns local offsets when it replays an enqueue.  the WAL carries only logical IDs.
func TestReplay(t *testing.T) {
	n := setting(t, "REPLAY_JOBS", 5120)
	fs, err := sys.NewOSFileStore(t.TempDir())
	check(t, err)
	w, err := wal.Open(fs, wal.WithPerShardLSN(true), wal.WithLZ4(true), wal.WithMaxBatchBytes(4<<20), wal.WithWALDelay(50*time.Millisecond))
	check(t, err)
	defer func() { check(t, w.Close()) }()
	var wire int64
	var payload []byte
	emit := func() uint64 {
		lsn, err := w.Append(wal.Record{Type: wal.RecQueueOp, ShardID: 1, Term: 1, Payload: payload})
		check(t, err)
		wire += int64(len(payload))
		payload = payload[:0]
		return lsn
	}
	const block = 256
	const due = startMS + 95000
	rng := rand.New(rand.NewSource(17))
	data := bytes.Repeat([]byte{0x69}, payloadSize)
	var ptr queue.PointerKey
	ptr.Scope.L4[0] = 1
	var last uint64
	for i := 1; i <= n; i++ {
		id := cold.ItemKeyFromUint64(uint64(i))
		_, _ = rng.Read(data[payloadSize/2:])
		binary.BigEndian.PutUint64(data, uint64(i))
		payload = engine.AppendMutation(payload, &engine.Mutation{Op: engine.OpEnqueue, Pointer: ptr, ItemIDHash: queue.HashItemID(id[:]), ItemID: id[:], AtMS: due, NowMS: startMS, Payload: data})
		if i%block == 0 || i == n {
			last = emit()
		}
	}
	check(t, w.FlushSync())
	firstStats := w.Stats()
	m := store(t)
	f, err := m.Open("replica")
	check(t, err)
	defer f.Close()
	lg := &logStore{f: f, streams: make([]stream, 1), cache: make(map[int64]*list.Element)}
	pending := make(map[queue.ItemKey]uint64, n)
	leases := make(map[queue.ItemKey]lease, batch)
	refs := make(map[queue.ItemKey]int64, n)
	var probes int
	resolve := func(key queue.ItemKey) int64 {
		probes++
		off, ok := refs[key]
		if !ok {
			t.Fatalf("missing payload %x", key)
		}
		return off
	}
	var decoded []engine.Mutation
	var enqueued int
	check(t, w.ReplayShard(1, 1, func(r wal.Record) error {
		var err error
		decoded, err = engine.DecodeMutations(decoded[:0], r.Payload)
		if err != nil {
			return err
		}
		for _, op := range decoded {
			seq := binary.BigEndian.Uint64(op.ItemID[8:])
			pending[op.ItemIDHash] = r.LSN
			if op.Op != engine.OpEnqueue || seq != uint64(enqueued+1) || len(op.Payload) != payloadSize {
				return fmt.Errorf("bad enqueue %d", seq)
			}
			ref, err := lg.append(0, op.Payload)
			if err != nil {
				return err
			}
			refs[op.ItemIDHash] = ref
			enqueued++
		}
		return nil
	}))
	if enqueued != n || len(pending) != n || len(refs) != n {
		t.Fatalf("incomplete enqueue replay, got %d", enqueued)
	}
	check(t, lg.seal(&lg.streams[0]))
	check(t, f.Fdatasync())
	lg.streams = nil
	for start := 0; start < n; start += batch {
		for _, op := range []engine.Op{engine.OpClaim, engine.OpExtendLease, engine.OpAckLease} {
			for j := start; j < min(n, start+batch); j++ {
				id := uint64(j + 1)
				kind := op
				if op == engine.OpAckLease && j%100 == 0 {
					kind = engine.OpRequeue
				}
				exp := int64(due + 30000)
				if kind == engine.OpExtendLease {
					exp += 30000
				}
				itemID := cold.ItemKeyFromUint64(id)
				payload = engine.AppendMutation(payload, &engine.Mutation{Op: kind, Pointer: ptr, ItemIDHash: queue.HashItemID(itemID[:]), EnqueueLSN: uint64(j/block + 1), LeaseToken: id + 1, LeaseExpiresAt: exp, NowMS: due, AtMS: due, Confirm: true})
			}
			emit()
		}
	}
	check(t, w.FlushSync())
	before := m.read
	start := time.Now()
	check(t, w.ReplayShard(1, last+1, func(r wal.Record) error {
		var err error
		decoded, err = engine.DecodeMutations(decoded[:0], r.Payload)
		if err != nil {
			return err
		}
		for _, op := range decoded {
			key := op.ItemIDHash
			e, active := leases[key]
			if op.LeaseToken == 0 || (op.Op != engine.OpClaim && (!active || e.token != op.LeaseToken)) {
				return fmt.Errorf("stale lease %x", key)
			}
			switch op.Op {
			case engine.OpClaim:
				lsn, ready := pending[key]
				if !op.Confirm || active || !ready || lsn != op.EnqueueLSN {
					return fmt.Errorf("bad claim %x", key)
				}
				delete(pending, key)
				leases[key] = lease{lsn: lsn, token: op.LeaseToken, expiry: op.LeaseExpiresAt}
			case engine.OpExtendLease:
				if e.expiry >= op.LeaseExpiresAt {
					return fmt.Errorf("bad extension %x", key)
				}
				e.expiry = op.LeaseExpiresAt
				leases[key] = e
			case engine.OpAckLease, engine.OpRequeue:
				if e.expiry != due+60000 || op.ReplacePayload {
					return fmt.Errorf("bad release %x", key)
				}
				delete(leases, key)
				if op.Op == engine.OpRequeue {
					pending[key] = e.lsn
				}
			default:
				return fmt.Errorf("unexpected operation %d", op.Op)
			}
		}
		return nil
	}))
	elapsed := time.Since(start)
	reads := m.read - before
	replayProbes := probes
	if reads != 0 || replayProbes != 0 || len(leases) != 0 || len(pending) != (n+99)/100 {
		t.Fatalf("cold bytes=%d probes=%d leases=%d pending=%d", reads, replayProbes, len(leases), len(pending))
	}
	// only a reader of the requeued payload needs the physical offset.
	// the lease and the scheduling entry stay valid when GC moves the bytes.
	var live int
	for i := 0; i < n; i += 100 {
		id := cold.ItemKeyFromUint64(uint64(i + 1))
		key := queue.HashItemID(id[:])
		if pending[key] != uint64(i/block+1) {
			t.Fatalf("bad requeue metadata %d", i)
		}
		p, err := lg.read(resolve(key))
		check(t, err)
		if binary.BigEndian.Uint64(p) != uint64(i+1) {
			t.Fatalf("bad requeue %d", i)
		}
		live++
	}
	if probes != live {
		t.Fatal("unexpected exact lookup count")
	}
	logical := float64(n) * payloadSize
	t.Logf("replay_jobs=%d lease_replay_ms=%.2f lease_cold_read_bytes=%d lease_index_probes=%d inspect_probes=%d requeued_verified=%d enqueue_wal_wa=%.3f lifecycle_wal_wa=%.3f cold_wa=%.3f one_peer_encoded_bytes=%d", n, float64(elapsed)/1e6, reads, replayProbes, probes, live, float64(firstStats.DiskBytesWritten)/logical, float64(w.Stats().DiskBytesWritten)/logical, float64(m.written)/logical, wire)
}
