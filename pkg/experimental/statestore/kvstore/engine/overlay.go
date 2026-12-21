package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
)

const (
	// recCost covers the allocator size class of a record with its
	// directory node.  promoting a directory needs no extra admission.
	recCost = 896

	// applyMutationOverhead is the fixed byte cost charged per mutation in
	// Apply batches so metadata-only records (deletes, meta updates, empty
	// puts) cannot accumulate unbounded Mutation slices in one batch.
	applyMutationOverhead = 384

	// maxApplyBatchMutations caps the number of mutations packed into a single
	// Apply batch (except when a single WAL record itself contains more).
	maxApplyBatchMutations = 4096

	// pooled overlay buffers have capacities from 1<<minBufShift to
	// 1<<maxPoolBufShift (1 MiB) bytes.  larger payloads allocate exact-sized
	// buffers so large writes do not round up to the next power of two.
	minBufShift     = 8
	maxPoolBufShift = 20
	maxPayloadBytes = 1 << 25
)

// rec is one mutation that is staged in the WAL and not yet dropped from
// the overlay.  fields are ordered by alignment so sizeof(rec)+mallocHeader
// fits within recCost.
type rec struct {
	lsn      uint64
	firstSeq partition.PartitionSeq
	itemSeq  uint64
	cost     int64
	meta     kvstore.Meta
	// val is the value of an OpPut or OpPutListItem.  it is a slice of buf
	// (either this rec's buf, or for a staged multi-mutation record, the last
	// rec's buf, which is always released after earlier recs in the same LSN).
	val []byte
	// payload is the encoded WAL record that the primary gives to Log.Stage.
	// it is a slice of buf or head and does not change until the rec is free,
	// because the log can read it until Finish returns.
	payload []byte
	buf     *obuf
	// older and newer form a doubly-linked list of overlay records for the
	// same key (the head with newer == nil is linked in st.recs[keyHash]),
	// allowing O(1) unlinking under the stripe lock.
	older *rec
	newer *rec
	// keyHash, hashPrev, and hashNext chain distinct keys that collide on the
	// same 64-bit KeyHash inside st.recs[keyHash] so st.recs uses an 8-byte
	// inline map key (zero heap allocations even when sizeof(Key) > 128 bytes).
	keyHash  uint64
	hashPrev *rec
	hashNext *rec
	// dirHash, dirPrev, and dirNext link the newest overlay records of keys
	// with DirLen > 0 in st.dirRecs[dirHash] (where dirHash == key.RouteHash()).
	// Flat keys (DirLen == 0) never enter dirRecs.
	dirHash uint64
	dirPrev *rec
	dirNext *rec
	// next is the record after this one in the queue.
	next    *rec
	dirNode dirNode

	batchCount uint32
	// refs counts the overlay and, on the primary, the write that waits in
	// Log.Finish.  the rec and its buffer go back to their pools at zero.
	refs int32
	// only the first record in dirRecs holds the number of pending names.
	dirSize uint32
	// headLen and valLen are the payload bytes before the value and of the
	// value for the single-mutation newRec path.
	headLen int32
	valLen  int32

	key       kvstore.Key
	itemIDLen uint8
	itemID    [kvstore.MaxItemIDLen]byte
	op        Op
	head      [partition.EnvelopeHeaderSize + maxSmallMutationHead]byte
}

func (r *rec) lastPartSeq() partition.PartitionSeq {
	if !r.firstSeq.Valid() || r.batchCount == 0 {
		return 0
	}
	return r.firstSeq + partition.PartitionSeq(r.batchCount-1)
}

// obuf is one overlay buffer.  class is the index of its pool, or -1 for an
// exact-sized unpooled buffer larger than 1<<maxPoolBufShift.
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
	bufPools [maxPoolBufShift - minBufShift + 1]sync.Pool
)

// bufClass returns the pool index of the smallest pooled buffer that has room
// for n bytes (where n <= 1<<maxPoolBufShift).
func bufClass(n int) int {
	if n <= 1<<minBufShift {
		return 0
	}
	return bits.Len(uint(n-1)) - minBufShift
}

func bufCap(class int) int {
	return 1 << (class + minBufShift)
}

// bufSizeAndClass returns the buffer allocation size and pool class for n
// bytes.  Requests up to 1<<maxPoolBufShift use power-of-two pools; larger
// requests allocate exact-sized buffers (class == -1) so multi-megabyte values
// are charged their actual length rather than rounding up to the next power of
// two.
func bufSizeAndClass(n int) (size int, class int) {
	if n <= 1<<maxPoolBufShift {
		class = bufClass(n)
		return bufCap(class), class
	}
	return n, -1
}

func getBuf(size, class int) *obuf {
	if class < 0 {
		return &obuf{
			b:     make([]byte, 0, size),
			class: -1,
		}
	}
	if b, ok := bufPools[class].Get().(*obuf); ok {
		return b
	}
	return &obuf{
		b:     make([]byte, 0, size),
		class: class,
	}
}

func putBuf(b *obuf) {
	if b.class < 0 {
		b.b = nil
		return
	}
	b.b = b.b[:0]
	bufPools[b.class].Put(b)
}

// mutationsOverlayCost returns the exact overlay budget cost in bytes that
// addReplicated charges for muts.
func mutationsOverlayCost(muts []Mutation) int64 {
	var total int64
	for i := range muts {
		m := &muts[i]
		cost := int64(recCost)
		if (m.Op == OpPut || m.Op == OpPutListItem) && len(m.Value) > 0 {
			bufSize, _ := bufSizeAndClass(len(m.Value))
			cost += int64(bufSize)
		}
		if total > math.MaxInt64-cost {
			return math.MaxInt64
		}
		total += cost
	}
	return total
}

func estimateOverlayCost(payloadBytes int64) int64 {
	if payloadBytes <= 0 {
		return recCost
	}
	if payloadBytes <= 1<<maxPoolBufShift {
		return recCost + int64(bufCap(bufClass(int(payloadBytes))))
	}
	return recCost + payloadBytes
}

// CanAdmitOverlay reports whether the overlay currently has enough budget
// headroom to admit a replicated WAL payload of payloadBytes without mutating
// overlay state.
func (t *Table) CanAdmitOverlay(payloadBytes int64) bool {
	if payloadBytes < 0 {
		return false
	}
	rem := t.budget.Load() - t.used.Load()
	if rem < recCost {
		return false
	}
	if payloadBytes > 1<<maxPoolBufShift {
		return payloadBytes <= rem-recCost
	}
	return estimateOverlayCost(payloadBytes) <= rem
}

// validateEnvelope verifies that env targets this table's PartitionID and
// carries a valid OwnershipEpoch >= the table's current OwnershipEpoch
// (failing closed on epoch 0 or stale epoch with ErrStaleOwnershipEpoch).
func (t *Table) validateEnvelope(env partition.MutationEnvelope) error {
	if env.PartitionID != t.partitionID {
		return fmt.Errorf("statestore/kvstore: envelope partition %d != table partition %d: %w", env.PartitionID, t.partitionID, partition.ErrWrongPartition)
	}
	curEpoch := t.OwnershipEpoch()
	if !curEpoch.Valid() || !env.OwnershipEpoch.Valid() || env.OwnershipEpoch < curEpoch {
		return fmt.Errorf("statestore/kvstore: envelope ownership epoch %d < table epoch %d: %w", env.OwnershipEpoch, curEpoch, partition.ErrStaleOwnershipEpoch)
	}
	return nil
}

// decodeReplicatedPayload unwraps the 29-byte MutationEnvelope when
// UsePartitionEnvelope is enabled (using a zero-copy 3-index slice) and
// verifies PartitionID and OwnershipEpoch against the table. Callers must not
// retain the returned body slice past payload's lifetime.
func (t *Table) decodeReplicatedPayload(payload []byte) (partition.MutationEnvelope, []byte, error) {
	if !t.usePartitionEnvelope {
		return partition.MutationEnvelope{}, payload, nil
	}
	env, err := partition.DecodeEnvelope(payload, true)
	if err != nil {
		return partition.MutationEnvelope{}, nil, err
	}
	if err := t.validateEnvelope(env); err != nil {
		return partition.MutationEnvelope{}, nil, err
	}
	return env, env.Payload, nil
}

// PayloadOverlayCost decodes an inner KV mutation batch payload (without the
// 29-byte partition.MutationEnvelope header) and returns the exact overlay
// budget cost in bytes that AddReplicatedBounded would charge for it.
func PayloadOverlayCost(body []byte) (int64, error) {
	muts, err := DecodeMutations(nil, body)
	if err != nil {
		return 0, err
	}
	return mutationsOverlayCost(muts), nil
}

// ReplicatedBatchOverlayCost decodes every WAL payload in payloads and returns
// the exact overlay budget cost in bytes that AddReplicatedBounded would charge
// for the batch.  If any payload is malformed, it returns (0, err).
func (t *Table) ReplicatedBatchOverlayCost(payloads [][]byte) (int64, error) {
	if len(payloads) == 0 {
		return 0, nil
	}
	t.rmu.Lock()
	defer t.rmu.Unlock()

	var total int64
	for _, payload := range payloads {
		_, body, err := t.decodeReplicatedPayload(payload)
		if err != nil {
			return 0, err
		}
		muts, err := DecodeMutations(t.decoded[:0], body)
		t.decoded = muts
		if err != nil {
			return 0, err
		}
		cost := mutationsOverlayCost(muts)
		clear(muts)
		if total > math.MaxInt64-cost {
			total = math.MaxInt64
			continue
		}
		total += cost
	}
	return total, nil
}

// CanAdmitReplicatedBatch reports whether the overlay currently has enough
// budget headroom to admit every WAL payload in payloads without mutating
// overlay state.  If any payload is malformed, it returns (false, err).
func (t *Table) CanAdmitReplicatedBatch(payloads [][]byte) (bool, error) {
	cost, err := t.ReplicatedBatchOverlayCost(payloads)
	if err != nil {
		return false, err
	}
	if cost == 0 {
		return true, nil
	}
	budget := t.budget.Load()
	used := t.used.Load()
	return cost <= budget && used <= budget-cost, nil
}

func mutationWireLen(m *Mutation) int {
	n := 2 + 32 + 1 + int(min(m.Key.NSLen, kvstore.MaxNamespaceLen)) + 1 + int(min(m.Key.DirLen, kvstore.MaxDirectoryLen)) + 1 + int(min(m.Key.NameLen, kvstore.MaxNameLen))
	switch m.Op {
	case OpDelete, OpDeleteListItems:
		return n
	case OpSetMeta:
		return n + metaWireLen
	case OpPut:
		return n + metaWireLen + len(m.Value)
	case OpPutListItem:
		return n + 8 + 1 + int(min(m.ItemIDLen, kvstore.MaxItemIDLen)) + 4 + len(m.Value)
	case OpDeleteListItem:
		return n + 8 + 1 + int(min(m.ItemIDLen, kvstore.MaxItemIDLen))
	default:
		return n
	}
}

// newRec takes the budget for one record of the primary and returns the
// record with every payload byte before the value written.  for an OpPut
// the caller appends exactly valLen bytes to r.payload, which has room for
// them.  it returns ErrOverlayFull when the budget has no room.
func (t *Table) newRec(op Op, k *kvstore.Key, meta *kvstore.Meta, valLen int) (*rec, error) {
	envPrefix := 0
	if t.usePartitionEnvelope {
		envPrefix = partition.EnvelopeHeaderSize
	}
	cost := int64(recCost)
	bufSize := 0
	class := -1
	if op == OpPut {
		headLen := envPrefix + 2 + 32 + 1 + int(min(k.NSLen, kvstore.MaxNamespaceLen)) + 1 + int(min(k.DirLen, kvstore.MaxDirectoryLen)) + 1 + int(min(k.NameLen, kvstore.MaxNameLen)) + metaWireLen
		bufSize, class = bufSizeAndClass(headLen + valLen)
		cost += int64(bufSize)
	}
	if t.used.Add(cost) > t.budget.Load() {
		t.used.Add(-cost)
		return nil, kvstore.ErrOverlayFull
	}
	r := recPool.Get().(*rec)
	r.op = op
	r.key = *k
	r.meta = *meta
	r.valLen = int32(valLen)
	r.cost = cost
	// one reference is for the overlay and one for the caller, which
	// releases it after Log.Finish.
	r.refs = 2
	if op == OpPut {
		r.buf = getBuf(bufSize, class)
		r.payload = appendMutationHead(r.buf.b[:envPrefix], op, k, meta, valLen)
	} else {
		r.payload = appendMutationHead(r.head[:envPrefix], op, k, meta, 0)
	}
	r.headLen = int32(len(r.payload))
	return r, nil
}

// Truncate changes the generation under qmu.  discard a decision made
// before a cut so a reused LSN cannot inherit the dropped record's state.
var errWriteTruncated = errors.New("statestore/kvstore: write overlaps truncate")

func (t *Table) stageLog(payload []byte, bypassAdmission bool, gen uint64) (Staged, error) {
	if t.truncateGen.Load() != gen {
		return Staged{}, errWriteTruncated
	}
	if bypassAdmission {
		if bl, ok := t.log.(BypassAdmissionLog); ok {
			return bl.StageBypassAdmission(payload)
		}
	}
	return t.log.Stage(payload)
}

// appendLocked releases both locks if the log panics.  Sweep can then
// finish earlier deletes without holding a stripe or the queue lock.
func (t *Table) appendLocked(st *stripe, first, last *rec, bypassAdmission bool, gen uint64) (s Staged, err error) {
	t.qmu.Lock()
	returned := false
	prevPartSeq := t.partSeq.Last()
	reservedPartSeq := false
	defer func() {
		if (!returned || err != nil) && reservedPartSeq {
			t.partSeq.Reset(prevPartSeq)
		}
		t.qmu.Unlock()
		if !returned {
			st.mu.Unlock()
		}
		if !returned || err != nil {
			last.refs = 1
			for r := first; r != nil; {
				next := r.next
				t.release(r)
				r = next
			}
		}
	}()
	if t.truncateGen.Load() != gen {
		returned = true
		return Staged{}, errWriteTruncated
	}
	const batchCount uint32 = 1
	var firstSeq partition.PartitionSeq
	if t.usePartitionEnvelope {
		firstSeq, err = t.partSeq.NextRange(batchCount)
		if err != nil {
			returned = true
			return Staged{}, err
		}
		reservedPartSeq = true
		env := partition.MutationEnvelope{
			PartitionID:    t.partitionID,
			OwnershipEpoch: t.OwnershipEpoch(),
			FirstSeq:       firstSeq,
			BatchCount:     batchCount,
		}
		if err = partition.PutEnvelopeHeader(last.payload[:partition.EnvelopeHeaderSize], env); err != nil {
			returned = true
			return Staged{}, err
		}
	} else {
		// In non-envelope mode, keep partSeq at or above any floor raised by
		// SetLastLSN or imported snapshots so PartitionSeq never lags behind.
		t.partSeq.AdvanceFloor(partition.PartitionSeq(t.lastPartSeq.Load()))
		prevPartSeq = t.partSeq.Last()
		firstSeq, err = t.partSeq.NextRange(batchCount)
		if err != nil {
			returned = true
			return Staged{}, err
		}
		reservedPartSeq = true
	}

	s, err = t.stageLog(last.payload, bypassAdmission, gen)
	returned = true
	if err != nil {
		return Staged{}, err
	}
	for r := first; r != nil; r = r.next {
		r.lsn = s.LSN
		r.firstSeq = firstSeq
		r.batchCount = batchCount
	}
	t.enqueueLocked(first, last)
	return s, nil
}

// stageLocked gives the payload of r to the log and puts r in the overlay.
// the caller has the stripe lock of the key, so the record is the newest of
// its key and has the highest LSN of it.  on an error r is free and nothing
// was written.
func (t *Table) stageLocked(st *stripe, r *rec, bypassAdmission bool, gen uint64) (Staged, error) {
	headLen := int(r.headLen)
	valLen := int(r.valLen)
	if len(r.payload) != headLen+valLen {
		n, want := len(r.payload)-headLen, valLen
		r.refs = 1
		t.release(r)
		return Staged{}, fmt.Errorf("statestore/kvstore: value of %d bytes in a record made for %d", n, want)
	}
	if r.op == OpPut {
		r.val = r.payload[headLen:]
	}

	s, err := t.appendLocked(st, r, r, bypassAdmission, gen)
	if err != nil {
		return Staged{}, err
	}
	linkRecLocked(st, r)
	return s, nil
}

// stageBatchLocked encodes all mutations of muts (which must share the same
// key guarded by st) into one atomic WAL record, stages it, and links all
// resulting overlay records under st.  it returns the final rec (which owns
// the payload buffer and retains the caller's reference) and the Staged handle.
func (t *Table) stageBatchLocked(st *stripe, muts []Mutation, bypassAdmission bool, gen uint64) (*rec, Staged, error) {
	envPrefix := 0
	if t.usePartitionEnvelope {
		envPrefix = partition.EnvelopeHeaderSize
	}
	payloadLen := envPrefix
	for i := range muts {
		payloadLen += mutationWireLen(&muts[i])
	}
	if payloadLen > maxPayloadBytes {
		return nil, Staged{}, kvstore.ErrTooLarge
	}
	bufSize, class := bufSizeAndClass(payloadLen)
	bufCost := int64(bufSize)
	totalCost := int64(len(muts))*recCost + bufCost
	if t.used.Add(totalCost) > t.budget.Load() {
		t.used.Add(-totalCost)
		return nil, Staged{}, kvstore.ErrOverlayFull
	}

	b := getBuf(bufSize, class)
	p := b.b[:envPrefix]
	var first, prev *rec
	for i := range muts {
		m := &muts[i]
		r := recPool.Get().(*rec)
		r.op = m.Op
		r.key = m.Key
		r.meta = m.Meta
		r.itemSeq = m.ItemSeq
		r.itemIDLen = m.ItemIDLen
		r.itemID = m.ItemID
		r.cost = recCost
		r.refs = 1
		p = AppendMutation(p, *m)
		if (m.Op == OpPut || m.Op == OpPutListItem) && len(m.Value) > 0 {
			r.val = p[len(p)-len(m.Value) : len(p) : len(p)]
		}
		if first == nil {
			first = r
		} else {
			prev.next = r
		}
		prev = r
	}
	last := prev
	last.buf = b
	last.payload = p
	last.cost += bufCost
	// one reference is for the overlay and one for the caller, which releases
	// it after Log.Finish.
	last.refs = 2

	s, err := t.appendLocked(st, first, last, bypassAdmission, gen)
	if err != nil {
		return nil, Staged{}, err
	}

	// stop at last before reading last.next because enqueueLocked can link
	// later records onto it once qmu is unlocked.
	for r := first; ; {
		linkRecLocked(st, r)
		if r == last {
			break
		}
		r = r.next
	}
	return last, s, nil
}

// stageBatchAndWait stages muts as one atomic WAL record, unlocks st, and
// waits for the commit.  the caller has the stripe lock.
func (t *Table) stageBatchAndWait(ctx context.Context, st *stripe, muts []Mutation, bypassAdmission bool, gen uint64) error {
	last, s, err := t.stageBatchLocked(st, muts, bypassAdmission, gen)
	st.mu.Unlock()
	if err != nil {
		return err
	}
	return t.finishAndRelease(ctx, s, last)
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
	lastSeq := last.lastPartSeq()
	for r := first; r != nil; r = r.next {
		if (r.op == OpPut || r.op == OpSetMeta) && r.meta.ExpiresAtMS > 0 {
			for {
				cur := t.lastTTLLSN.Load()
				if last.lsn <= cur || t.lastTTLLSN.CompareAndSwap(cur, last.lsn) {
					break
				}
			}
			if lastSeq > 0 {
				for {
					cur := t.lastTTLPartSeq.Load()
					if uint64(lastSeq) <= cur || t.lastTTLPartSeq.CompareAndSwap(cur, uint64(lastSeq)) {
						break
					}
				}
			}
			for {
				cur := t.ttlState.Load()
				next := ((cur>>1)+1)<<1 | 1
				if t.ttlState.CompareAndSwap(cur, next) {
					break
				}
			}
			break
		}
	}
	if lastSeq > 0 {
		t.raiseLastPartSeq(lastSeq)
	}
	t.SetLastLSN(last.lsn)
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

// linkRecLocked prepends r as the newest overlay record for r.key.
// the caller owns st.mu.
func linkRecLocked(st *stripe, r *rec) {
	st.linkLocked(r)
}

// unlinkRun removes a consecutive run of records sharing the same key from
// st.recs under one stripe lock so readers never see a partial WAL record.
func (t *Table) unlinkRun(first, last *rec) {
	st := t.stripeOf(&first.key)
	st.mu.Lock()
	if first.key.Kind == kvstore.KindValue && first.key.DirLen > 0 {
		st.dirUnlinkGen++
	}
	for r := first; ; {
		if r.newer != nil {
			r.newer.older = r.older
		} else {
			st.unlinkHeadLocked(r)
		}
		if r.older != nil {
			r.older.newer = r.newer
		}
		r.older = nil
		r.newer = nil
		if r == last {
			break
		}
		r = r.next
	}
	st.mu.Unlock()
}

// unlinkAndReleaseRange unlinks and releases records from first through last
// inclusive in queue order.  within each key run, all records are unlinked
// atomically before any is released so shared payload buffers stay valid.
func (t *Table) unlinkAndReleaseRange(first, last *rec) {
	for r := first; ; {
		runFirst := r
		runLast := r
		for runLast != last && runLast.next != nil && runLast.next.key == runFirst.key {
			runLast = runLast.next
		}
		next, done := runLast.next, runLast == last
		t.unlinkRun(runFirst, runLast)
		for p := runFirst; ; {
			pNext, pDone := p.next, p == runLast
			t.release(p)
			if pDone {
				break
			}
			p = pNext
		}
		if done {
			break
		}
		r = next
	}
}

// AddReplicated decodes one WAL payload and puts its mutations in the
// overlay with the given LSN.  it copies the values, so the caller can use
// payload again.  it does not check the budget, because startup replay calls
// it for records already in the WAL and drains them in batches.  an lsn at or
// below the last LSN the Table has seen returns an error.
func (t *Table) AddReplicated(lsn uint64, payload []byte) error {
	return t.addReplicated(lsn, payload, false)
}

// AddReplicatedBounded decodes one WAL payload and puts its mutations in the
// overlay with the given LSN if the record fits within the overlay budget.
// When adding the decoded record would exceed t.budget it returns
// ErrOverlayFull without mutating the overlay.  an lsn at or below the last
// LSN the Table has seen returns an error.
func (t *Table) AddReplicatedBounded(lsn uint64, payload []byte) error {
	return t.addReplicated(lsn, payload, true)
}

func (t *Table) addReplicated(lsn uint64, payload []byte, bounded bool) error {
	t.rmu.Lock()
	defer t.rmu.Unlock()

	env, body, err := t.decodeReplicatedPayload(payload)
	if err != nil {
		return err
	}
	muts, err := DecodeMutations(t.decoded[:0], body)
	if err != nil {
		return err
	}
	t.decoded = muts
	defer clear(muts)

	t.qmu.Lock()
	last := t.lastLSN.Load()
	prevPartSeq := t.partSeq.Last()
	if !t.usePartitionEnvelope {
		if floor := partition.PartitionSeq(t.lastPartSeq.Load()); floor > prevPartSeq {
			prevPartSeq = floor
		}
	}
	t.qmu.Unlock()
	if lsn <= last {
		return fmt.Errorf("statestore/kvstore: replicated LSN %d at or below the last LSN %d", lsn, last)
	}

	var (
		firstSeq   partition.PartitionSeq
		lastSeq    partition.PartitionSeq
		batchCount uint32
	)
	if t.usePartitionEnvelope {
		if err := partition.ValidateContiguousNextSeq(prevPartSeq, env.FirstSeq); err != nil {
			return fmt.Errorf("statestore/kvstore: replicated PartitionSeq %d after %d at LSN %d: %w", env.FirstSeq, prevPartSeq, lsn, err)
		}
		lastSeq, err = env.LastSeq()
		if err != nil {
			return err
		}
		firstSeq = env.FirstSeq
		batchCount = env.BatchCount
	} else {
		if prevPartSeq == math.MaxUint64 {
			return fmt.Errorf("statestore/kvstore: replicated PartitionSeq overflow at LSN %d: %w", lsn, partition.ErrPartitionSeqOverflow)
		}
		firstSeq = prevPartSeq + 1
		lastSeq = firstSeq
		batchCount = 1
	}

	totalCost := mutationsOverlayCost(muts)
	if bounded {
		if t.used.Add(totalCost) > t.budget.Load() {
			t.used.Add(-totalCost)
			return kvstore.ErrOverlayFull
		}
	} else {
		t.used.Add(totalCost)
	}

	// every record is in the records of its key before the queue has it.
	// Commit unlinks a record that it took from the queue, so the other
	// order lets Commit unlink a record that is not linked yet.
	var first, prev *rec
	for i := range muts {
		m := &muts[i]
		r := recPool.Get().(*rec)
		r.lsn = lsn
		r.firstSeq = firstSeq
		r.batchCount = batchCount
		r.op = m.Op
		r.key = m.Key
		r.meta = m.Meta
		r.itemSeq = m.ItemSeq
		r.itemIDLen = m.ItemIDLen
		r.itemID = m.ItemID
		r.cost = recCost
		r.refs = 1
		if (m.Op == OpPut || m.Op == OpPutListItem) && len(m.Value) > 0 {
			bufSize, class := bufSizeAndClass(len(m.Value))
			r.buf = getBuf(bufSize, class)
			r.val = append(r.buf.b[:0], m.Value...)
			r.cost += int64(bufSize)
		}

		if first == nil {
			first = r
		} else {
			prev.next = r
		}
		prev = r
	}

	// link consecutive mutations for the same key under one stripe lock.
	for r := first; r != nil; {
		runFirst := r
		runLast := r
		for runLast.next != nil && runLast.next.key == runFirst.key {
			runLast = runLast.next
		}
		st := t.stripeOf(&runFirst.key)
		st.mu.Lock()
		for p := runFirst; ; p = p.next {
			linkRecLocked(st, p)
			if p == runLast {
				break
			}
		}
		st.mu.Unlock()
		r = runLast.next
	}

	t.qmu.Lock()
	t.partSeq.AdvanceFloor(lastSeq)
	t.enqueueLocked(first, prev)
	t.qmu.Unlock()
	return nil
}

// AdvanceCommit monotonically raises the table's in-memory commit point to at
// least lsn without performing any engine or disk I/O.  readers immediately
// see committed overlay entries up to lsn without waiting on the log.
func (t *Table) AdvanceCommit(lsn uint64) {
	for {
		c := t.committed.Load()
		if lsn <= c || t.committed.CompareAndSwap(c, lsn) {
			return
		}
	}
}

// coalesceValueBatch merges redundant KindValue mutations for the same key
// within muts in place and returns the compacted prefix.  KindList mutations
// are preserved verbatim in their original order.  the caller owns cmu.
func (t *Table) coalesceValueBatch(muts []Mutation) []Mutation {
	if len(muts) <= 1 {
		return muts
	}
	if t.coalesceIdx == nil {
		t.coalesceIdx = make(map[kvstore.Key]int, len(muts))
	} else {
		clear(t.coalesceIdx)
	}
	out := muts[:0]
	for i := range muts {
		m := muts[i]
		if m.Key.Kind != kvstore.KindValue {
			out = append(out, m)
			continue
		}
		switch m.Op {
		case OpPut, OpSetMeta, OpDelete:
		default:
			out = append(out, m)
			continue
		}
		if prevIdx, ok := t.coalesceIdx[m.Key]; ok {
			prev := &out[prevIdx]
			switch m.Op {
			case OpPut, OpDelete:
				*prev = m
				continue
			case OpSetMeta:
				if prev.Op == OpPut {
					prev.Meta = m.Meta
					continue
				}
				if prev.Op == OpSetMeta {
					*prev = m
					continue
				}
				// prev.Op == OpDelete: leave uncoalesced so engines that reject
				// OpSetMeta on a missing key still observe the error.
			}
		}
		t.coalesceIdx[m.Key] = len(out)
		out = append(out, m)
	}
	clear(muts[len(out):])
	return out
}

// Apply drains committed overlay records with an LSN up to min(lsn, committed)
// into the engine in bounded batches and drops them from the overlay.  records
// stay readable in the overlay until the engine has them.  if the engine's
// applied LSN still trails target after draining overlay records (for example,
// trailing non-KV WAL records), Apply advances the engine marker to target so
// WAL reclamation does not lag.  after an engine error unapplied records stay
// in the overlay and a later Apply retries them.
func (t *Table) Apply(lsn uint64) error {
	t.cmu.Lock()
	defer t.cmu.Unlock()

	target := min(lsn, t.committed.Load())
	if target == 0 {
		return nil
	}

	for {
		// the batch ends at the byte or mutation-count bound, and only between
		// two LSNs.  the mutations of one WAL record must reach the engine in
		// one Apply.
		t.batch = t.batch[:0]
		size := 0
		var last *rec
		t.qmu.Lock()
		for r := t.head; r != nil && r.lsn <= target; r = r.next {
			mutBytes := len(r.val) + applyMutationOverhead
			if last != nil && r.lsn != last.lsn && (size+mutBytes > t.batchBytes || len(t.batch) >= maxApplyBatchMutations) {
				break
			}
			t.batch = append(t.batch, Mutation{
				Op:        r.op,
				Key:       r.key,
				Meta:      r.meta,
				ItemSeq:   r.itemSeq,
				ItemIDLen: r.itemIDLen,
				ItemID:    r.itemID,
				Value:     r.val,
			})
			size += mutBytes
			last = r
		}
		first := t.head
		t.qmu.Unlock()
		if last == nil {
			break
		}

		lastPartSeq := last.lastPartSeq()
		t.batch = t.coalesceValueBatch(t.batch)
		var err error
		if t.usePartSeqApply {
			if pse, ok := t.eng.(PartitionSeqEngine); ok {
				err = pse.ApplyWithPartitionSeq(t.batch, last.lsn, lastPartSeq)
			} else {
				err = t.eng.Apply(t.batch, last.lsn)
			}
		} else {
			err = t.eng.Apply(t.batch, last.lsn)
		}
		clear(t.batch)
		if cap(t.batch) > 2*maxApplyBatchMutations {
			// Release oversized scratch backing array after an unusually large
			// single-LSN record so it is not pinned indefinitely.
			t.batch = nil
		}
		if err != nil {
			return err
		}

		if lastPartSeq > 0 {
			for {
				cur := t.appliedPartSeq.Load()
				if uint64(lastPartSeq) <= cur || t.appliedPartSeq.CompareAndSwap(cur, uint64(lastPartSeq)) {
					break
				}
			}
		}

		t.qmu.Lock()
		t.head = last.next
		if t.head == nil {
			t.tail = nil
		}
		t.qmu.Unlock()

		t.unlinkAndReleaseRange(first, last)
	}

	if t.eng.AppliedLSN() < target {
		var err error
		if t.usePartSeqApply {
			if pse, ok := t.eng.(PartitionSeqEngine); ok {
				err = pse.ApplyWithPartitionSeq(nil, target, partition.PartitionSeq(t.appliedPartSeq.Load()))
			} else {
				err = t.eng.Apply(nil, target)
			}
		} else {
			err = t.eng.Apply(nil, target)
		}
		if err != nil {
			return err
		}
		t.SetLastLSN(target)
	}
	return nil
}

// CollectedApplyBatch holds coalesced overlay mutations collected by
// Table.CollectApplyBatch for an external multi-partition atomic apply.
// Muts aliases Table's reusable batch scratch slice and remains valid only
// until the caller invokes either FinishApplyBatch or AbortApplyBatch.
type CollectedApplyBatch struct {
	Muts        []Mutation
	LastLSN     uint64
	LastPartSeq partition.PartitionSeq

	first      *rec
	last       *rec
	target     uint64
	hasRecords bool
}

// CollectApplyBatch collects and coalesces all committed overlay records with
// LSN <= min(target, committed) into Table's reusable batch scratch slice and
// returns them without modifying overlay state or retaining Table.cmu.
//
// Releasing Table.cmu before returning allows callers (such as KVGroup.applyUpTo
// under RuntimeApply) to collect sibling partitions without ever holding two
// KVCommit locks simultaneously. Callers must serialize CollectApplyBatch +
// FinishApplyBatch/AbortApplyBatch against concurrent Apply and Truncate on t,
// and must invoke either FinishApplyBatch or AbortApplyBatch whenever ok is true.
func (t *Table) CollectApplyBatch(target uint64) (CollectedApplyBatch, bool) {
	t.cmu.Lock()
	defer t.cmu.Unlock()

	effTarget := min(target, t.committed.Load())
	if effTarget == 0 {
		return CollectedApplyBatch{}, false
	}

	t.batch = t.batch[:0]
	var last *rec
	t.qmu.Lock()
	for r := t.head; r != nil && r.lsn <= effTarget; r = r.next {
		t.batch = append(t.batch, Mutation{
			Op:        r.op,
			Key:       r.key,
			Meta:      r.meta,
			ItemSeq:   r.itemSeq,
			ItemIDLen: r.itemIDLen,
			ItemID:    r.itemID,
			Value:     r.val,
		})
		last = r
	}
	first := t.head
	t.qmu.Unlock()
	if last == nil {
		return CollectedApplyBatch{}, false
	}

	lastPartSeq := last.lastPartSeq()
	t.batch = t.coalesceValueBatch(t.batch)
	return CollectedApplyBatch{
		Muts:        t.batch[:len(t.batch):len(t.batch)],
		LastLSN:     last.lsn,
		LastPartSeq: lastPartSeq,
		first:       first,
		last:        last,
		target:      effTarget,
		hasRecords:  true,
	}, true
}

// FinishApplyBatch completes a previously collected batch after the engine has
// durably applied cb.Muts: it clears the scratch slice, advances appliedPartSeq,
// dequeues cb.first..cb.last from the overlay queue, unlinks and releases the
// overlay records, and raises lastLSN to at least cb.LastLSN.
func (t *Table) FinishApplyBatch(cb CollectedApplyBatch) {
	if !cb.hasRecords {
		return
	}
	t.cmu.Lock()
	defer t.cmu.Unlock()

	clear(t.batch)
	if cap(t.batch) > 2*maxApplyBatchMutations {
		t.batch = nil
	} else {
		t.batch = t.batch[:0]
	}

	if cb.LastPartSeq > 0 {
		for {
			cur := t.appliedPartSeq.Load()
			if uint64(cb.LastPartSeq) <= cur || t.appliedPartSeq.CompareAndSwap(cur, uint64(cb.LastPartSeq)) {
				break
			}
		}
	}

	t.qmu.Lock()
	t.head = cb.last.next
	if t.head == nil {
		t.tail = nil
	}
	t.qmu.Unlock()

	t.unlinkAndReleaseRange(cb.first, cb.last)
	t.SetLastLSN(cb.LastLSN)
}

// AbortApplyBatch discards a previously collected batch's scratch slice without
// modifying the overlay queue, stripes, or watermarks so a subsequent retry
// replays the records cleanly.
func (t *Table) AbortApplyBatch(cb CollectedApplyBatch) {
	if !cb.hasRecords {
		return
	}
	t.cmu.Lock()
	defer t.cmu.Unlock()

	clear(t.batch)
	if cap(t.batch) > 2*maxApplyBatchMutations {
		t.batch = nil
	} else {
		t.batch = t.batch[:0]
	}
}

// Commit raises the commit point to at least lsn and applies every overlay
// record with an LSN up to lsn to the engine, dropping applied records from
// the overlay.  a record stays readable in the overlay until the engine has
// it.  one goroutine can call Commit while reads and writes run.  after an
// engine error the records stay in the overlay and the next Commit applies
// them again.
func (t *Table) Commit(lsn uint64) error {
	t.AdvanceCommit(lsn)
	return t.Apply(lsn)
}

// PartSeqAtLSN returns the logical PartitionSeq remaining if the overlay were
// truncated to lsn (the lastPartSeq of the highest overlay record with
// r.lsn <= lsn, or appliedPartSeq if none remains).
func (t *Table) PartSeqAtLSN(lsn uint64) partition.PartitionSeq {
	return t.partSeqAtLSN(lsn)
}

// AdvancePartitionSeqFloor monotonically advances the partition sequencer and
// both logical sequence watermarks (lastPartSeq and appliedPartSeq) to at least
// seq. It NEVER regresses backwards even if higher-seq writes were already
// staged under DeferEngineApply.
func (t *Table) AdvancePartitionSeqFloor(seq partition.PartitionSeq) {
	t.qmu.Lock()
	t.partSeq.AdvanceFloor(seq)
	for {
		cur := t.lastPartSeq.Load()
		if uint64(seq) <= cur || t.lastPartSeq.CompareAndSwap(cur, uint64(seq)) {
			break
		}
	}
	for {
		cur := t.appliedPartSeq.Load()
		if uint64(seq) <= cur || t.appliedPartSeq.CompareAndSwap(cur, uint64(seq)) {
			break
		}
	}
	t.qmu.Unlock()
}

// AdvanceStagedPartitionSeqFloor monotonically advances the staged partition
// sequencer and lastPartSeq to at least seq WITHOUT advancing appliedPartSeq.
// Used when staging replicated PartOpSnapInstall/PartOpActivate so subsequent
// data batches validate contiguously while Truncate can still roll back cleanly
// to appliedPartSeq if the control op is truncated before commit.
func (t *Table) AdvanceStagedPartitionSeqFloor(seq partition.PartitionSeq) {
	t.qmu.Lock()
	t.partSeq.AdvanceFloor(seq)
	for {
		cur := t.lastPartSeq.Load()
		if uint64(seq) <= cur || t.lastPartSeq.CompareAndSwap(cur, uint64(seq)) {
			break
		}
	}
	t.qmu.Unlock()
}

// ResetPartitionSeq resets the partition sequencer and logical sequence
// watermarks to seq. Deprecated in favor of AdvancePartitionSeqFloor for
// monotonic control transitions.
func (t *Table) ResetPartitionSeq(seq partition.PartitionSeq) {
	t.AdvancePartitionSeqFloor(seq)
}

// StageReplicatedEnvelope pre-validates a RecPartitionBatch envelope (including
// DecodeMutations and contiguous PartitionSeq), stages it via stageFn in the
// canonical lock order (KVReplicated -> stageFn; then KVStripe; then KVQueue)
// without holding KVQueue across stageFn or holding stageFn's lock across
// KVStripe/KVQueue, and infallibly links and enqueues the overlay records.
// If onEnqueued is non-nil it is invoked via defer once enqueue completes (even
// on panic) to release any apply barrier waiting on the staged LSN.
func (t *Table) StageReplicatedEnvelope(
	raw []byte,
	stageFn func(raw []byte, lastSeq partition.PartitionSeq) (lsn uint64, release func(), err error),
) (uint64, partition.PartitionSeq, error) {
	env, err := partition.DecodeEnvelope(raw, true)
	if err != nil {
		return 0, 0, err
	}
	if len(env.Payload) == 0 {
		return 0, 0, fmt.Errorf("statestore/kvstore: empty replicated envelope payload")
	}
	lastSeq, err := env.LastSeq()
	if err != nil {
		return 0, 0, err
	}
	muts, err := DecodeMutations(nil, env.Payload)
	if err != nil {
		return 0, 0, err
	}
	if len(muts) == 0 {
		return 0, 0, fmt.Errorf("statestore/kvstore: replicated envelope contains zero mutations")
	}

	// Pre-allocate overlay records BEFORE taking locks or staging to WAL so
	// post-stage linking and enqueueing cannot fail.
	totalCost := mutationsOverlayCost(muts)
	var first, prev *rec
	for i := range muts {
		m := &muts[i]
		r := recPool.Get().(*rec)
		r.firstSeq = env.FirstSeq
		r.batchCount = env.BatchCount
		r.op = m.Op
		r.key = m.Key
		r.meta = m.Meta
		r.itemSeq = m.ItemSeq
		r.itemIDLen = m.ItemIDLen
		r.itemID = m.ItemID
		r.cost = recCost
		r.refs = 1
		if (m.Op == OpPut || m.Op == OpPutListItem) && len(m.Value) > 0 {
			bufSize, class := bufSizeAndClass(len(m.Value))
			r.buf = getBuf(bufSize, class)
			r.val = append(r.buf.b[:0], m.Value...)
			r.cost += int64(bufSize)
		}
		if first == nil {
			first = r
		} else {
			prev.next = r
		}
		prev = r
	}
	enqueued := false
	defer func() {
		if !enqueued {
			for r := first; r != nil; {
				next := r.next
				r.next = nil
				if r.buf != nil {
					putBuf(r.buf)
				}
				*r = rec{}
				recPool.Put(r)
				r = next
			}
		}
	}()

	t.rmu.Lock()
	defer t.rmu.Unlock()

	t.qmu.Lock()
	prevPartSeq := t.partSeq.Last()
	t.qmu.Unlock()
	if err := partition.ValidateContiguousNextSeq(prevPartSeq, env.FirstSeq); err != nil {
		return 0, 0, fmt.Errorf("statestore/kvstore: tail PartitionSeq %d after %d: %w", env.FirstSeq, prevPartSeq, err)
	}

	lsn, release, err := stageFn(raw, lastSeq)
	if err != nil {
		return 0, 0, err
	}
	if release != nil {
		defer release()
	}

	// Stamp assigned GroupLSN on every pre-allocated rec, charge overlay bytes,
	// link per-key stripes one at a time, and enqueue onto t.head/t.tail.
	for r := first; r != nil; r = r.next {
		r.lsn = lsn
	}
	t.used.Add(totalCost)
	for r := first; r != nil; {
		runFirst := r
		runLast := r
		for runLast.next != nil && runLast.next.key == runFirst.key {
			runLast = runLast.next
		}
		st := t.stripeOf(&runFirst.key)
		st.mu.Lock()
		for p := runFirst; ; p = p.next {
			linkRecLocked(st, p)
			if p == runLast {
				break
			}
		}
		st.mu.Unlock()
		r = runLast.next
	}
	t.qmu.Lock()
	t.partSeq.AdvanceFloor(lastSeq)
	t.enqueueLocked(first, prev)
	t.qmu.Unlock()
	enqueued = true
	return lsn, lastSeq, nil
}

// partSeqAtLSN returns the logical PartitionSeq remaining if the overlay were
// truncated to lsn (the lastPartSeq of the highest overlay record with
// r.lsn <= lsn, or appliedPartSeq if none remains).  Acquires only qmu.
func (t *Table) partSeqAtLSN(lsn uint64) partition.PartitionSeq {
	t.qmu.Lock()
	defer t.qmu.Unlock()
	var keep *rec
	for r := t.head; r != nil && r.lsn <= lsn; r = r.next {
		keep = r
	}
	if keep != nil {
		return keep.lastPartSeq()
	}
	return partition.PartitionSeq(t.appliedPartSeq.Load())
}

// Truncate drops every overlay record with an LSN above lsn and lowers both
// lastLSN and the in-memory commit point to at most lsn.  a write that waits
// in Log.Finish for a dropped record gets its answer from the log.
func (t *Table) Truncate(lsn uint64) {
	// Acquire rmu (KVReplicated, rank 4) before cmu (KVCommit, rank 5) and qmu
	// (KVQueue, rank 7) so a concurrent StageReplicatedEnvelope can never link
	// or enqueue zombie records behind Truncate.
	t.rmu.Lock()
	defer t.rmu.Unlock()

	t.cmu.Lock()
	defer t.cmu.Unlock()

	t.qmu.Lock()
	var keep *rec
	r := t.head
	for r != nil && r.lsn <= lsn {
		keep = r
		r = r.next
	}
	dropFirst := r
	dropLast := t.tail
	if keep == nil {
		t.head = nil
	} else {
		keep.next = nil
	}
	t.tail = keep

	keepPartSeq := partition.PartitionSeq(t.appliedPartSeq.Load())
	keepLSN := t.eng.AppliedLSN()
	if keep != nil {
		keepPartSeq = keep.lastPartSeq()
		keepLSN = keep.lsn
	}
	remainingPartSeq := keepPartSeq
	if !t.usePartitionEnvelope {
		if floor := min(partition.PartitionSeq(lsn), partition.PartitionSeq(t.lastPartSeq.Load())); floor > remainingPartSeq {
			remainingPartSeq = floor
		}
	}
	t.partSeq.Reset(remainingPartSeq)
	// Advance truncateGen to odd before lowering lastLSN/lastPartSeq/committed or
	// unlocking qmu so concurrent readers observe a mid-truncate seqlock state
	// immediately and any post-truncate write at a reused LSN has a strictly
	// newer generation.
	t.truncateGen.Add(1)
	t.lastPartSeq.Store(uint64(remainingPartSeq))
	targetLastLSN := max(lsn, t.eng.AppliedLSN())
	for {
		cur := t.lastLSN.Load()
		if cur <= targetLastLSN || t.lastLSN.CompareAndSwap(cur, targetLastLSN) {
			break
		}
	}
	for {
		c := t.committed.Load()
		if c <= lsn || t.committed.CompareAndSwap(c, lsn) {
			break
		}
	}
	for {
		ttlLSN := t.lastTTLLSN.Load()
		if ttlLSN <= keepLSN || t.lastTTLLSN.CompareAndSwap(ttlLSN, keepLSN) {
			break
		}
	}
	for {
		ttlSeq := t.lastTTLPartSeq.Load()
		if ttlSeq <= uint64(keepPartSeq) || t.lastTTLPartSeq.CompareAndSwap(ttlSeq, uint64(keepPartSeq)) {
			break
		}
	}
	t.qmu.Unlock()

	if dropFirst != nil {
		t.unlinkAndReleaseRange(dropFirst, dropLast)
	}
	// Advance truncateGen again after unlinking while holding cmu so any reader
	// that observed pre-truncate overlay or commit state sees a changed
	// generation even if a subsequent re-commit restores the same committed LSN.
	t.truncateGen.Add(1)
}
