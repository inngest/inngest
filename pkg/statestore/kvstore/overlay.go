package kvstore

import (
	"fmt"
	"math/bits"
	"sync"
	"sync/atomic"
)

const (
	// recCost is the budget that one overlay record uses on top of its
	// buffer.  it covers the rec struct.
	recCost = 512

	// overlay buffers have capacities from 1<<minBufShift to 1<<maxBufShift
	// bytes.  the largest has room for a payload with a value of
	// MaxValueBytes.
	minBufShift = 8
	maxBufShift = 25
)

// rec is one mutation that is staged in the WAL and not yet dropped from
// the overlay.
type rec struct {
	lsn  uint64
	op   Op
	key  Key
	meta Meta
	// val is the value of an OpPut.  it is a slice of buf.
	val []byte
	// payload is the encoded mutation that the primary gives to Log.Stage.
	// it is a slice of buf for an OpPut and a slice of head for other ops.
	// it does not change until the rec is free, because the log can read it
	// until Finish returns.
	payload []byte
	head    [maxMutationHead]byte
	buf     *obuf
	// headLen and valLen are the payload bytes before the value and of the
	// value.
	headLen int
	valLen  int
	// cost is what the rec took from the budget.
	cost int64
	// refs counts the overlay and, on the primary, the write that waits in
	// Log.Finish.  the rec and its buffer go back to their pools at zero.
	refs int32

	// older is the previous record of the same key.
	older *rec
	// next is the record after this one in the queue.
	next *rec
}

// obuf is one pooled buffer.  class is the index of its pool.
type obuf struct {
	b     []byte
	class int
}

var (
	recPool = sync.Pool{
		New: func() any {
			return new(rec)
		},
	}
	bufPools [maxBufShift - minBufShift + 1]sync.Pool
)

// bufClass returns the pool index of the smallest buffer that has room for
// n bytes.
func bufClass(n int) int {
	if n <= 1<<minBufShift {
		return 0
	}
	return bits.Len(uint(n-1)) - minBufShift
}

func bufCap(class int) int {
	return 1 << (class + minBufShift)
}

func getBuf(class int) *obuf {
	if b, ok := bufPools[class].Get().(*obuf); ok {
		return b
	}
	return &obuf{
		b:     make([]byte, 0, bufCap(class)),
		class: class,
	}
}

func putBuf(b *obuf) {
	b.b = b.b[:0]
	bufPools[b.class].Put(b)
}

// newRec takes the budget for one record of the primary and returns the
// record with every payload byte before the value written.  for an OpPut
// the caller appends exactly valLen bytes to r.payload, which has room for
// them.  it returns ErrOverlayFull when the budget has no room.
func (t *Table) newRec(op Op, k *Key, meta *Meta, valLen int) (*rec, error) {
	cost := int64(recCost)
	class := -1
	if op == OpPut {
		class = bufClass(maxMutationHead + valLen)
		cost += int64(bufCap(class))
	}
	if t.used.Add(cost) > t.budget {
		t.used.Add(-cost)
		return nil, ErrOverlayFull
	}
	r := recPool.Get().(*rec)
	r.op = op
	r.key = *k
	r.meta = *meta
	r.valLen = valLen
	r.cost = cost
	// one reference is for the overlay and one for the caller, which
	// releases it after Log.Finish.
	r.refs = 2
	if op == OpPut {
		r.buf = getBuf(class)
		r.payload = appendMutationHead(r.buf.b[:0], op, k, meta, valLen)
	} else {
		r.payload = appendMutationHead(r.head[:0], op, k, meta, 0)
	}
	r.headLen = len(r.payload)
	return r, nil
}

// stageLocked gives the payload of r to the log and puts r in the overlay.
// the caller has the stripe lock of the key, so the record is the newest of
// its key and has the highest LSN of it.  on an error r is free and nothing
// was written.
func (t *Table) stageLocked(st *stripe, r *rec) (Staged, error) {
	if len(r.payload) != r.headLen+r.valLen {
		n := len(r.payload) - r.headLen
		r.refs = 1
		t.release(r)
		return Staged{}, fmt.Errorf("statestore/kvstore: value of %d bytes in a record made for %d", n, r.valLen)
	}
	if r.op == OpPut {
		r.val = r.payload[r.headLen:]
	}

	t.qmu.Lock()
	s, err := t.log.Stage(r.payload)
	if err != nil {
		t.qmu.Unlock()
		r.refs = 1
		t.release(r)
		return Staged{}, err
	}
	r.lsn = s.LSN
	t.enqueueLocked(r, r)
	t.qmu.Unlock()

	r.older = st.recs[r.key]
	st.recs[r.key] = r
	return s, nil
}

// enqueueLocked puts the linked records first to last at the end of the
// queue.  the caller has qmu.
func (t *Table) enqueueLocked(first, last *rec) {
	if t.tail == nil {
		t.head = first
	} else {
		t.tail.next = first
	}
	t.tail = last
	t.lastLSN = last.lsn
}

// release drops one reference to r.  the last one gives the budget, the
// buffer and the rec back.
func (t *Table) release(r *rec) {
	if atomic.AddInt32(&r.refs, -1) != 0 {
		return
	}
	t.used.Add(-r.cost)
	if r.buf != nil {
		putBuf(r.buf)
	}
	*r = rec{}
	recPool.Put(r)
}

// unlink removes r from the records of its key.  after it, no read and no
// write can reach r.
func (t *Table) unlink(r *rec) {
	st := t.stripeOf(&r.key)
	st.mu.Lock()
	p := st.recs[r.key]
	switch {
	case p == r && r.older == nil:
		delete(st.recs, r.key)
	case p == r:
		st.recs[r.key] = r.older
	default:
		for p != nil && p.older != r {
			p = p.older
		}
		if p != nil {
			p.older = r.older
		}
	}
	st.mu.Unlock()
}

// AddReplicated decodes one WAL payload and puts its mutations in the
// overlay with the given LSN.  it copies the values, so the caller can use
// payload again.  it does not check the budget, because the record is in
// the WAL already.  an lsn at or below the last LSN the Table has seen
// returns an error.
func (t *Table) AddReplicated(lsn uint64, payload []byte) error {
	t.rmu.Lock()
	defer t.rmu.Unlock()

	muts, err := DecodeMutations(t.decoded[:0], payload)
	if err != nil {
		return err
	}
	t.decoded = muts
	defer clear(muts)

	t.qmu.Lock()
	last := t.lastLSN
	t.qmu.Unlock()
	if lsn <= last {
		return fmt.Errorf("statestore/kvstore: replicated LSN %d at or below the last LSN %d", lsn, last)
	}

	// every record is in the records of its key before the queue has it.
	// Commit unlinks a record that it took from the queue, so the other
	// order lets Commit unlink a record that is not linked yet.
	var first, prev *rec
	for i := range muts {
		m := &muts[i]
		r := recPool.Get().(*rec)
		r.lsn = lsn
		r.op = m.Op
		r.key = m.Key
		r.meta = m.Meta
		r.cost = recCost
		r.refs = 1
		if m.Op == OpPut && len(m.Value) > 0 {
			class := bufClass(len(m.Value))
			r.buf = getBuf(class)
			r.val = append(r.buf.b[:0], m.Value...)
			r.cost += int64(bufCap(class))
		}
		t.used.Add(r.cost)

		st := t.stripeOf(&r.key)
		st.mu.Lock()
		r.older = st.recs[r.key]
		st.recs[r.key] = r
		st.mu.Unlock()

		if first == nil {
			first = r
		} else {
			prev.next = r
		}
		prev = r
	}

	t.qmu.Lock()
	t.enqueueLocked(first, prev)
	t.qmu.Unlock()
	return nil
}

// Commit applies every overlay record with an LSN up to lsn to the engine
// and drops it from the overlay.  a record stays readable in the overlay
// until the engine has it.  one goroutine can call Commit while reads and
// writes run.  after an engine error the records stay in the overlay and
// the next Commit applies them again.
func (t *Table) Commit(lsn uint64) error {
	t.cmu.Lock()
	defer t.cmu.Unlock()

	for {
		c := t.committed.Load()
		if lsn <= c || t.committed.CompareAndSwap(c, lsn) {
			break
		}
	}

	for {
		// the batch ends at the byte bound, and only between two LSNs.  the
		// mutations of one WAL record must reach the engine in one Apply.
		t.batch = t.batch[:0]
		size := 0
		var last *rec
		t.qmu.Lock()
		for r := t.head; r != nil && r.lsn <= lsn; r = r.next {
			if last != nil && r.lsn != last.lsn && size+len(r.val) > t.batchBytes {
				break
			}
			t.batch = append(t.batch, Mutation{
				Op:    r.op,
				Key:   r.key,
				Meta:  r.meta,
				Value: r.val,
			})
			size += len(r.val)
			last = r
		}
		first := t.head
		t.qmu.Unlock()
		if last == nil {
			return nil
		}

		err := t.eng.Apply(t.batch, last.lsn)
		clear(t.batch)
		if err != nil {
			return err
		}

		t.qmu.Lock()
		t.head = last.next
		if t.head == nil {
			t.tail = nil
		}
		t.qmu.Unlock()

		for r := first; ; {
			next, done := r.next, r == last
			t.unlink(r)
			t.release(r)
			if done {
				break
			}
			r = next
		}
	}
}

// Truncate drops every overlay record with an LSN above lsn.  a write that
// waits in Log.Finish for such a record gets its answer from the log.
func (t *Table) Truncate(lsn uint64) {
	t.cmu.Lock()
	defer t.cmu.Unlock()

	t.qmu.Lock()
	var keep *rec
	r := t.head
	for r != nil && r.lsn <= lsn {
		keep = r
		r = r.next
	}
	if keep == nil {
		t.head = nil
	} else {
		keep.next = nil
	}
	t.tail = keep
	if t.lastLSN > lsn {
		t.lastLSN = lsn
	}
	t.qmu.Unlock()

	for r != nil {
		next := r.next
		t.unlink(r)
		t.release(r)
		r = next
	}
}
