package engine

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	// DefaultOverlayBytes is the overlay budget when TableOptions has none.
	DefaultOverlayBytes = 256 << 20
	// DefaultApplyBatchBytes is the apply batch bound when TableOptions has
	// none.
	DefaultApplyBatchBytes = 4 << 20

	// stripeCount is the number of key locks.  it is a power of two.
	stripeCount = 256
)

// errOverlayState means the overlay and the engine do not agree, for
// example a meta record in the overlay for a key with no value anywhere.
var errOverlayState = errors.New("statestore/kvstore: overlay does not match the engine")

// TableOptions configures a Table.  Engine, Log and Clock are required.
type TableOptions struct {
	Engine Engine
	Log    Log
	// Clock gives the time for expiry.  only operations on the primary read
	// it.  AddReplicated and Commit do not.
	Clock sys.Clock
	// OverlayBytes is the memory budget of the records that wait for the
	// engine.  a write that does not fit returns ErrOverlayFull.  buffers up
	// to 1 MiB are pooled in powers of two; larger payloads allocate exact-
	// sized buffers, plus a fixed per-record overhead.  the budget must be
	// large enough for the largest write the shard accepts, or that write
	// never succeeds.  zero means DefaultOverlayBytes.
	OverlayBytes int64
	// ApplyBatchBytes bounds the estimated mutation bytes (value length plus
	// per-mutation overhead) that Apply gives to one Engine.Apply call.  one
	// WAL record is never split, so a record larger than the bound is a batch
	// of its own.  zero means DefaultApplyBatchBytes.
	ApplyBatchBytes int
	// PartitionID is the stable logical partition identity for this table.
	// Required (non-zero) when UsePartitionEnvelope is true.
	PartitionID partition.PartitionID
	// OwnershipEpoch is the initial fencing epoch for this table's logical
	// partition. Required (non-zero) when UsePartitionEnvelope is true unless
	// OwnershipEpochFn is provided. Can be updated via SetOwnershipEpoch.
	OwnershipEpoch partition.OwnershipEpoch
	// OwnershipEpochFn optionally supplies the current OwnershipEpoch
	// dynamically when stamping MutationEnvelope headers. When nil, the table
	// uses its atomic ownershipEpoch field (initialized from OwnershipEpoch
	// and updated via SetOwnershipEpoch).
	OwnershipEpochFn func() partition.OwnershipEpoch
	// UsePartitionEnvelope wraps every staged KV WAL payload in a 29-byte
	// partition.MutationEnvelope header and decodes replicated payloads as
	// envelopes, decoupling logical PartitionSeq from physical GroupLSN.
	UsePartitionEnvelope bool
}

// stripe is one key lock and the overlay records of the keys it guards.
type stripe struct {
	mu lockrank.TimedMutex[lockrank.KVStripe]
	// recs maps a key's 64-bit KeyHash to a collision chain of newest overlay
	// records (hashPrev/hashNext).  each head doubly-links older records of the
	// same key via older/newer.  keying by uint64 avoids Go's >128B indirect
	// map-key heap allocation.
	recs map[uint64]*rec
	// dirRecs maps a directory's 64-bit RouteHash to a doubly-linked list
	// (dirPrev/dirNext) of newest overlay records whose key has DirLen > 0.
	// Lazily initialized on first directory write so flat keys incur zero overhead.
	dirRecs map[uint64]*rec
	ordered map[uint64]*dirNode
	readers map[uint64]*metaWatch
	// dirUnlinkGen increments under mu whenever unlinkRun unlinks any KindValue
	// directory record on this stripe so Range can capture NewRangeSnapshot
	// off-lock and detect concurrent Apply/Truncate unlinks before reading dirRecs.
	dirUnlinkGen uint64
}

func (st *stripe) getLocked(k *kvstore.Key) *rec {
	h := k.KeyHash()
	for cur := st.recs[h]; cur != nil; cur = cur.hashNext {
		if cur.key == *k {
			return cur
		}
	}
	return nil
}

func (st *stripe) linkLocked(r *rec) {
	h := r.key.KeyHash()
	r.keyHash = h
	st.recordWrite(r)
	head := st.recs[h]
	for cur := head; cur != nil; cur = cur.hashNext {
		if cur.key == r.key {
			r.older = cur
			r.newer = nil
			cur.newer = r
			r.hashPrev = cur.hashPrev
			r.hashNext = cur.hashNext
			if cur.hashPrev != nil {
				cur.hashPrev.hashNext = r
			} else {
				st.recs[h] = r
			}
			if cur.hashNext != nil {
				cur.hashNext.hashPrev = r
			}
			cur.hashPrev = nil
			cur.hashNext = nil
			if r.key.DirLen > 0 {
				dh := cur.dirHash
				r.dirHash = dh
				r.dirPrev = cur.dirPrev
				r.dirNext = cur.dirNext
				if cur.dirPrev != nil {
					cur.dirPrev.dirNext = r
				} else {
					st.dirRecs[dh] = r
					r.dirSize = cur.dirSize
				}
				if cur.dirNext != nil {
					cur.dirNext.dirPrev = r
				}
				cur.dirPrev = nil
				cur.dirNext = nil
				st.setDirHead(&r.key, dh, r)
			}
			return
		}
	}
	r.older = nil
	r.newer = nil
	r.hashPrev = nil
	r.hashNext = head
	if head != nil {
		head.hashPrev = r
	}
	st.recs[h] = r
	if r.key.DirLen > 0 {
		dh := r.key.RouteHash()
		r.dirHash = dh
		if st.dirRecs == nil {
			st.dirRecs = make(map[uint64]*rec)
		}
		dhead := st.dirRecs[dh]
		r.dirSize = 1
		r.dirPrev = nil
		r.dirNext = dhead
		if dhead != nil {
			dhead.dirPrev = r
			r.dirSize += dhead.dirSize
		}
		st.dirRecs[dh] = r
		st.setDirHead(&r.key, dh, r)
	}
}

func (st *stripe) unlinkHeadLocked(r *rec) {
	h := r.keyHash
	if r.hashPrev == nil && st.recs[h] != r {
		return
	}
	if r.older != nil {
		rep := r.older
		rep.hashPrev = r.hashPrev
		rep.hashNext = r.hashNext
		if r.hashPrev != nil {
			r.hashPrev.hashNext = rep
		} else {
			st.recs[h] = rep
		}
		if r.hashNext != nil {
			r.hashNext.hashPrev = rep
		}
		if r.key.DirLen > 0 {
			dh := r.dirHash
			rep.dirHash = dh
			rep.dirPrev = r.dirPrev
			rep.dirNext = r.dirNext
			if r.dirPrev != nil {
				r.dirPrev.dirNext = rep
			} else {
				st.dirRecs[dh] = rep
				rep.dirSize = r.dirSize
			}
			if r.dirNext != nil {
				r.dirNext.dirPrev = rep
			}
		}
	} else {
		if r.hashPrev != nil {
			r.hashPrev.hashNext = r.hashNext
		} else if r.hashNext != nil {
			st.recs[h] = r.hashNext
		} else {
			delete(st.recs, h)
		}
		if r.hashNext != nil {
			r.hashNext.hashPrev = r.hashPrev
		}
		if r.key.DirLen > 0 {
			dh := r.dirHash
			first := st.dirRecs[dh]
			first.dirSize--
			if r.dirPrev != nil {
				r.dirPrev.dirNext = r.dirNext
			} else if r.dirNext != nil {
				st.dirRecs[dh] = r.dirNext
				r.dirNext.dirSize = first.dirSize
			} else {
				delete(st.dirRecs, dh)
			}
			if r.dirNext != nil {
				r.dirNext.dirPrev = r.dirPrev
			}
		}
	}
	if r.key.DirLen > 0 {
		st.setDirHead(&r.key, r.dirHash, r.older)
	}
	r.hashPrev = nil
	r.hashNext = nil
	r.dirPrev = nil
	r.dirNext = nil
}

// Table is the key-value table of one shard.  its methods are safe for use
// from many goroutines.
//
// Get, Set, Delete, Extend, the list operations and Sweep are for the
// primary.  AddReplicated, Commit and Truncate are for the shard lifecycle.
// the lifecycle calls AddReplicated and Truncate from one goroutine at a
// time, and it calls Commit(lsn) only after AddReplicated returned for
// every replicated record up to lsn.  Commit can run on another goroutine.
type Table struct {
	eng                  Engine
	log                  Log
	clock                sys.Clock
	budget               atomic.Int64
	batchBytes           int
	partitionID          partition.PartitionID
	ownershipEpoch       atomic.Uint64
	ownershipEpochFn     func() partition.OwnershipEpoch
	usePartitionEnvelope bool
	usePartSeqApply      bool

	stripes [stripeCount]stripe

	// used is the budget that overlay records use now.
	used atomic.Int64
	// committed is the highest LSN that AdvanceCommit or Commit was called with.
	committed atomic.Uint64
	// truncateGen is an odd/even seqlock generation bumped twice per Truncate
	// (serialized by cmu): once to odd before mutating lastLSN/committed or
	// unlinking overlay records, and once to even after unlinking finishes.
	// Readers compare it to detect Truncate+re-commit ABA, and RangeWithWireLimit
	// waits/yields while truncateGen&1 != 0 so it never observes mid-truncate state.
	truncateGen atomic.Uint64

	// qmu guards the queue of overlay records in LSN order and partSeq.  a write
	// keeps it locked from Log.Stage until its record is in the queue, so the
	// queue order is the LSN order and Apply never sees a gap.
	qmu            lockrank.Mutex[lockrank.KVQueue]
	head           *rec
	tail           *rec
	lastLSN        atomic.Uint64
	partSeq        *partition.Sequencer
	lastPartSeq    atomic.Uint64
	appliedPartSeq atomic.Uint64

	// cmu makes Apply and Truncate run one at a time.
	cmu         lockrank.Mutex[lockrank.KVCommit]
	batch       []Mutation
	coalesceIdx map[kvstore.Key]int

	// rmu guards decoded.
	rmu     lockrank.Mutex[lockrank.KVReplicated]
	decoded []Mutation

	// smu guards the scratch slices and full-scan tracking of Sweep.
	smu                      lockrank.Mutex[lockrank.KVSweep]
	sweepKeys                []kvstore.Key
	sweepStaged              []sweepStaged
	sweepFullActive          bool
	sweepSawTTL              bool
	sweepStartState          uint64
	sweepStartApplied        uint64
	sweepStartAppliedPartSeq uint64
	sweepExpectCursor        []byte

	// peekScanRetries counts how many times PeekRangeBoundedWithMeta had to
	// discard and retry an engine scan (expected 0 when Engine implements
	// ListSnapshotter).
	peekScanRetries atomic.Int64
	// rangeSnapRetries counts how many times RangeWithWireLimit discarded an
	// off-lock RangeSnapshot and retried because a concurrent Apply/Truncate
	// unlinked a directory KindValue record on the stripe before Phase 2.
	rangeSnapRetries atomic.Int64
	// ttlState packs (writeGen << 1) | hasTTL.  Bit 0 is set whenever a record
	// with ExpiresAtMS > 0 enters the overlay or when NewTable opens a non-empty
	// engine, and is cleared via CAS when a full keyspace sweep (cursor == nil
	// to next == nil) observes zero TTL keys with no concurrent TTL writes and
	// all prior TTL writes already applied (sweepStartApplied >= lastTTLLSN
	// and sweepStartAppliedPartSeq >= lastTTLPartSeq).
	ttlState       atomic.Uint64
	lastTTLLSN     atomic.Uint64
	lastTTLPartSeq atomic.Uint64
}

var (
	_ kvstore.Store = (*Table)(nil)
	_ Committer     = (*Table)(nil)
)

// NewTable returns a Table on an engine.  records above the engine's
// applied LSN are not in it.  the lifecycle adds them again with
// AddReplicated before the Table serves a request.
func NewTable(o TableOptions) (*Table, error) {
	if o.Engine == nil || o.Log == nil || o.Clock == nil {
		return nil, fmt.Errorf("statestore/kvstore: TableOptions needs Engine, Log and Clock: %w", kvstore.ErrInvalidArg)
	}
	if o.OverlayBytes < 0 || o.ApplyBatchBytes < 0 {
		return nil, fmt.Errorf("statestore/kvstore: negative size in TableOptions: %w", kvstore.ErrInvalidArg)
	}
	if o.UsePartitionEnvelope {
		if !o.PartitionID.Valid() {
			return nil, fmt.Errorf("statestore/kvstore: UsePartitionEnvelope requires valid PartitionID: %w", kvstore.ErrInvalidArg)
		}
		if o.OwnershipEpochFn == nil && !o.OwnershipEpoch.Valid() {
			return nil, fmt.Errorf("statestore/kvstore: UsePartitionEnvelope requires valid OwnershipEpoch: %w", kvstore.ErrInvalidArg)
		}
		if _, ok := o.Engine.(PartitionSeqEngine); !ok {
			return nil, fmt.Errorf("statestore/kvstore: UsePartitionEnvelope requires PartitionSeqEngine: %w", kvstore.ErrInvalidArg)
		}
	}
	if o.OverlayBytes == 0 {
		o.OverlayBytes = DefaultOverlayBytes
	}
	if o.ApplyBatchBytes == 0 {
		o.ApplyBatchBytes = DefaultApplyBatchBytes
	}
	appliedLSN := o.Engine.AppliedLSN()
	var (
		initialPartSeq  partition.PartitionSeq
		usePartSeqApply bool
	)
	if pse, ok := o.Engine.(PartitionSeqEngine); ok {
		engPartSeq := pse.AppliedPartitionSeq()
		if o.UsePartitionEnvelope {
			initialPartSeq = engPartSeq
			usePartSeqApply = true
		} else if engPartSeq > partition.PartitionSeq(appliedLSN) {
			// Migrated logical snapshot opened without envelope framing: preserve
			// PartitionSeq continuity and persist it through ApplyWithPartitionSeq.
			initialPartSeq = engPartSeq
			usePartSeqApply = true
		} else {
			initialPartSeq = partition.PartitionSeq(appliedLSN)
		}
	} else {
		initialPartSeq = partition.PartitionSeq(appliedLSN)
	}
	t := &Table{
		eng:                  o.Engine,
		log:                  o.Log,
		clock:                o.Clock,
		batchBytes:           o.ApplyBatchBytes,
		partitionID:          o.PartitionID,
		ownershipEpochFn:     o.OwnershipEpochFn,
		usePartitionEnvelope: o.UsePartitionEnvelope,
		usePartSeqApply:      usePartSeqApply,
		partSeq:              partition.NewSequencer(initialPartSeq),
	}
	t.ownershipEpoch.Store(uint64(o.OwnershipEpoch))
	t.budget.Store(o.OverlayBytes)
	t.lastLSN.Store(appliedLSN)
	t.lastPartSeq.Store(uint64(initialPartSeq))
	t.appliedPartSeq.Store(uint64(initialPartSeq))
	if appliedLSN > 0 || initialPartSeq > 0 {
		// Control-only shards (e.g. RecTermBarrier applied with zero mutations)
		// advance AppliedLSN without writing any meta keys, while freshly
		// migrated partitions open with AppliedLSN == 0 and initialPartSeq > 0.
		// Probe at most one meta record so empty reopened engines stay idle
		// without sweeping and migrated partitions with keys seed TTL sweeps.
		hasMeta := false
		_, err := o.Engine.ScanMeta(nil, 1, func(kvstore.Key, kvstore.Meta) bool {
			hasMeta = true
			return false
		})
		if err != nil || hasMeta {
			t.ttlState.Store(1)
		}
	}
	for i := range t.stripes {
		t.stripes[i].recs = make(map[uint64]*rec)
	}
	return t, nil
}

// PartitionID returns the logical partition ID configured for this table (0 if unset).
func (t *Table) PartitionID() partition.PartitionID {
	return t.partitionID
}

// OwnershipEpoch returns the table's current partition fencing epoch.
func (t *Table) OwnershipEpoch() partition.OwnershipEpoch {
	if t.ownershipEpochFn != nil {
		return t.ownershipEpochFn()
	}
	return partition.OwnershipEpoch(t.ownershipEpoch.Load())
}

// SetOwnershipEpoch updates the table's atomic partition fencing epoch.
func (t *Table) SetOwnershipEpoch(ep partition.OwnershipEpoch) {
	t.ownershipEpoch.Store(uint64(ep))
}

// AppliedPartitionSeq returns the highest logical PartitionSeq applied to the engine.
func (t *Table) AppliedPartitionSeq() partition.PartitionSeq {
	return partition.PartitionSeq(t.appliedPartSeq.Load())
}

// LastPartitionSeq returns the highest logical PartitionSeq staged, replicated,
// or applied on this table.
func (t *Table) LastPartitionSeq() partition.PartitionSeq {
	return partition.PartitionSeq(t.lastPartSeq.Load())
}

// SetLastLSN raises the table's last-seen physical GroupLSN floor to at least
// lsn without taking any Table mutex.  When UsePartitionEnvelope is true,
// WAL control records (e.g. RecTermBarrier, RecShardReset) advance only
// GroupLSN and never advance logical PartitionSeq.  In legacy non-envelope
// mode, SetLastLSN also raises the legacy version floor to at least lsn.
func (t *Table) SetLastLSN(lsn uint64) {
	for {
		cur := t.lastLSN.Load()
		if lsn <= cur || t.lastLSN.CompareAndSwap(cur, lsn) {
			break
		}
	}
	if !t.usePartitionEnvelope {
		t.raiseLastPartSeq(partition.PartitionSeq(lsn))
	}
}

func (t *Table) raiseLastPartSeq(seq partition.PartitionSeq) {
	for {
		cur := t.lastPartSeq.Load()
		if uint64(seq) <= cur || t.lastPartSeq.CompareAndSwap(cur, uint64(seq)) {
			return
		}
	}
}

// nextFirstVersion returns the logical version for a key that does not exist
// or is expired.  Every earlier version and list ItemSeq on this partition is
// at or below its record's PartitionSeq, so max(lastPartSeq, appliedPartSeq)+1
// exceeds every prior version even across partition migrations that reset
// physical GroupLSN.
func (t *Table) nextFirstVersion() uint64 {
	return max(t.lastPartSeq.Load(), t.appliedPartSeq.Load()) + 1
}

// HasSweepableData reports conservatively whether this table may contain keys
// with TTL/expiry eligible for periodic sweeps.  Control records and non-TTL
// writes do not set the hint, and a completed full-keyspace sweep with zero
// TTL keys clears it once no concurrent or unapplied TTL writes remain.
func (t *Table) HasSweepableData() bool {
	return t != nil && (t.ttlState.Load()&1) != 0
}

// OverlayBytes returns the budget that overlay records use now.
func (t *Table) OverlayBytes() int64 {
	return t.used.Load()
}

// OverlayBudget returns the configured overlay memory budget in bytes.
func (t *Table) OverlayBudget() int64 {
	return t.budget.Load()
}

// SetOverlayBudget dynamically updates the overlay memory budget in bytes.
// Values <= 0 reset the budget to DefaultOverlayBytes.
func (t *Table) SetOverlayBudget(maxBytes int64) {
	if maxBytes <= 0 {
		maxBytes = DefaultOverlayBytes
	}
	t.budget.Store(maxBytes)
}

// stripeOf returns the lock of a key.  a shard owns a subset of the routing
// slots, which are the low bits of the hash, so the stripe uses high bits.
func (t *Table) stripeOf(k *kvstore.Key) *stripe {
	return &t.stripes[(k.RouteHash()>>32)&(stripeCount-1)]
}

func validKey(k *kvstore.Key, kind kvstore.Kind) bool {
	return k.Kind == kind &&
		k.NSLen <= kvstore.MaxNamespaceLen &&
		k.DirLen <= kvstore.MaxDirectoryLen &&
		k.NameLen <= kvstore.MaxNameLen &&
		kvstore.ValidPart(bytesAsString(k.NS[:k.NSLen])) &&
		(k.DirLen == 0 || kvstore.ValidDir(bytesAsString(k.Dir[:k.DirLen]))) &&
		kvstore.ValidName(bytesAsString(k.Name[:k.NameLen])) &&
		zeroPadding(k)
}

func expired(expiresAtMS, nowMS int64) bool {
	return expiresAtMS != 0 && nowMS >= expiresAtMS
}

// ttlMilliseconds converts a duration TTL into whole milliseconds. A positive
// sub-millisecond TTL is clamped to 1 ms so short-lived entries never silently
// become permanent.
func ttlMilliseconds(ttl time.Duration) int64 {
	if ttl <= 0 {
		return 0
	}
	ms := ttl.Milliseconds()
	if ms == 0 {
		return 1
	}
	return ms
}

// expiryAt returns the expiry of a write at nowMS.  a non-positive TTL means
// no expiry.
func expiryAt(nowMS, ttlMS int64) int64 {
	if ttlMS <= 0 {
		return 0
	}
	return nowMS + ttlMS
}

// readLocked picks the overlay record that a read answers from.  the
// caller has the stripe lock.  a nil record with wait zero means the read
// answers from the engine.  a wait above zero is the LSN of the newest
// record of the key, which is not committed.  the caller waits for it
// without the lock and calls again with known set to it.  the second call
// answers from the newest record up to known, so a stream of new writes
// cannot make a read wait again.  committed and truncGen are the commit point
// and truncate generation the choice was made with, for engineAhead and
// overlay merge staleness checks.
func (t *Table) readLocked(st *stripe, k *kvstore.Key, known uint64) (r *rec, wait, committed, truncGen uint64) {
	truncGen = t.truncateGen.Load()
	committed = t.committed.Load()
	r = st.getLocked(k)
	if r == nil {
		return nil, 0, committed, truncGen
	}
	c := max(known, committed)
	if r.lsn <= c {
		return r, 0, committed, truncGen
	}
	if known == 0 {
		return nil, r.lsn, committed, truncGen
	}
	for r != nil && r.lsn > c {
		r = r.older
	}
	return r, 0, committed, truncGen
}

// engineAhead reports whether the engine can contain a record of the key
// that is newer than r, or whether a Truncate occurred since readLocked.
// the caller has the stripe lock and got r, committed and truncGen from
// readLocked.  AdvanceCommit raises the commit point before Apply writes a
// batch and unlinks the records after.  so a read that answers from a record
// that is not the newest of its key, and takes the value from the engine,
// can get the value of a newer record with the meta of r.  such a read calls
// readLocked again.
func (t *Table) engineAhead(st *stripe, r *rec, committed, truncGen uint64) bool {
	if t.truncateGen.Load() != truncGen {
		return true
	}
	return st.getLocked(&r.key) != r && t.committed.Load() != committed
}

// valueLocked returns the value of a key as of the overlay record r.  it
// is the value of the nearest OpPut at or before r, or the value in the
// engine.  the caller has the stripe lock and must call Release on the
// Pinned after it used the bytes.
func (t *Table) valueLocked(r *rec) ([]byte, Pinned, error) {
	for p := r; p != nil; p = p.older {
		switch p.op {
		case OpPut:
			return p.val, Pinned{}, nil
		case OpDelete:
			return nil, Pinned{}, errOverlayState
		}
	}
	_, pin, ok, err := t.eng.Get(r.key)
	if err != nil {
		return nil, Pinned{}, err
	}
	if !ok {
		pin.Release()
		return nil, Pinned{}, errOverlayState
	}
	return pin.Bytes, pin, nil
}

// Get appends the value of a key to dst and returns its meta and the longer
// slice. It does not allocate when dst has room. A missing or expired key
// returns ErrNotFound.
func (t *Table) Get(ctx context.Context, k kvstore.Key, dst []byte) (kvstore.Meta, []byte, error) {
	var meta kvstore.Meta
	err := t.GetView(ctx, k, func(m kvstore.Meta, val []byte) error {
		meta = m
		dst = append(dst, val...)
		return nil
	})
	if err != nil {
		return kvstore.Meta{}, dst, err
	}
	return meta, dst, nil
}

// GetView reads the value of a key and passes a borrowed view of its bytes to
// fn before releasing the underlying engine pin or overlay lock. Callers must
// not retain val past fn's return, must not block inside fn, and must not call
// back into the Table from fn. A missing or expired key returns ErrNotFound.
func (t *Table) GetView(ctx context.Context, k kvstore.Key, fn func(meta kvstore.Meta, val []byte) error) error {
	return t.GetViewWithMaxBytes(ctx, k, -1, fn)
}

// GetViewWithMaxBytes behaves like GetView while rejecting live values whose
// byte length exceeds maxValBytes (when maxValBytes >= 0) with ErrTooLarge.
// When the underlying Engine implements ValueGetterWithMaxBytes, oversized
// values are rejected from metadata in the same snapshot without reading the
// value blob from the engine.
func (t *Table) GetViewWithMaxBytes(ctx context.Context, k kvstore.Key, maxValBytes int, fn func(meta kvstore.Meta, val []byte) error) error {
	if !validKey(&k, kvstore.KindValue) {
		return kvstore.ErrInvalidKey
	}
	st := t.stripeOf(&k)
	var known uint64
	for {
		st.mu.Lock()
		r, wait, committed, truncGen := t.readLocked(st, &k, known)
		if wait != 0 {
			st.mu.Unlock()
			if err := t.log.WaitCommitted(ctx, wait); err != nil {
				return err
			}
			known = wait
			continue
		}
		if r == nil {
			// The key has no record in the overlay, so the engine has its
			// newest committed state. The engine read does not need the lock.
			st.mu.Unlock()
			var (
				meta kvstore.Meta
				pin  Pinned
				ok   bool
				err  error
			)
			if maxValBytes >= 0 {
				if getter, hasBounded := t.eng.(ValueGetterWithMaxBytes); hasBounded {
					meta, pin, ok, err = getter.GetWithMaxBytes(k, maxValBytes)
				} else {
					meta, pin, ok, err = t.eng.Get(k)
				}
			} else {
				meta, pin, ok, err = t.eng.Get(k)
			}
			if err != nil && !errors.Is(err, kvstore.ErrTooLarge) {
				pin.Release()
				return err
			}
			if !ok || expired(meta.ExpiresAtMS, t.clock.NowMS()) {
				pin.Release()
				return kvstore.ErrNotFound
			}
			if errors.Is(err, kvstore.ErrTooLarge) || (maxValBytes >= 0 && len(pin.Bytes) > maxValBytes) {
				pin.Release()
				return kvstore.ErrTooLarge
			}
			meta.ValueLen = uint32(len(pin.Bytes))
			fnErr := fn(meta, pin.Bytes)
			pin.Release()
			return fnErr
		}

		if r.op == OpDelete || expired(r.meta.ExpiresAtMS, t.clock.NowMS()) {
			st.mu.Unlock()
			return kvstore.ErrNotFound
		}
		meta := r.meta
		if maxValBytes >= 0 && uint64(meta.ValueLen) > uint64(maxValBytes) {
			st.mu.Unlock()
			return kvstore.ErrTooLarge
		}
		val, pin, err := t.valueLocked(r)
		if t.engineAhead(st, r, committed, truncGen) {
			pin.Release()
			st.mu.Unlock()
			continue
		}
		if err != nil {
			st.mu.Unlock()
			return err
		}
		if maxValBytes >= 0 && len(val) > maxValBytes {
			pin.Release()
			st.mu.Unlock()
			return kvstore.ErrTooLarge
		}
		meta.ValueLen = uint32(len(val))
		fnErr := fn(meta, val)
		pin.Release()
		st.mu.Unlock()
		return fnErr
	}
}

// Set writes one value and returns its new meta.  it returns after the
// record is committed.  an error from the log after the record was staged
// means the outcome is not known.
func (t *Table) Set(ctx context.Context, req kvstore.SetReq) (kvstore.Meta, error) {
	k := &req.Key
	if !validKey(k, kvstore.KindValue) {
		return kvstore.Meta{}, kvstore.ErrInvalidKey
	}
	if len(req.Value) > kvstore.MaxValueBytes {
		return kvstore.Meta{}, kvstore.ErrTooLarge
	}
	if req.ExpiresAtMS < 0 {
		return kvstore.Meta{}, fmt.Errorf("statestore/kvstore: negative ExpiresAtMS %d: %w", req.ExpiresAtMS, kvstore.ErrInvalidArg)
	}
	ttlMS := ttlMilliseconds(req.TTL)
	st := t.stripeOf(k)
	for {
		st.mu.Lock()
		src, cur, ok, err := t.newestLocked(ctx, st, k)
		now := t.clock.NowMS()
		if err != nil {
			st.mu.Unlock()
			return kvstore.Meta{}, err
		}
		if !ok || expired(cur.ExpiresAtMS, now) {
			cur = kvstore.Meta{}
		}
		if req.Expected != nil && *req.Expected != cur.Version {
			st.mu.Unlock()
			again, err := t.confirm(ctx, src)
			if err != nil {
				return kvstore.Meta{}, err
			}
			if again {
				continue
			}
			return kvstore.Meta{}, kvstore.ErrConflict
		}

		ver := cur.Version + 1
		if cur.Version == 0 {
			ver = t.nextFirstVersion()
		}
		exp := req.ExpiresAtMS
		if exp == 0 {
			exp = expiryAt(now, ttlMS)
		}
		meta := kvstore.Meta{
			Version:     ver,
			ExpiresAtMS: exp,
			ValueLen:    uint32(len(req.Value)),
		}
		r, err := t.newRec(OpPut, k, &meta, len(req.Value))
		if err != nil {
			st.mu.Unlock()
			return kvstore.Meta{}, err
		}
		r.payload = append(r.payload, req.Value...)
		if err := t.stageAndWait(ctx, st, r, false, src.gen); err != nil {
			if err == errWriteTruncated {
				continue
			}
			return kvstore.Meta{}, err
		}
		return meta, nil
	}
}

// Delete removes one value.  it returns after the record is committed.
func (t *Table) Delete(ctx context.Context, req kvstore.DeleteReq) error {
	k := &req.Key
	if !validKey(k, kvstore.KindValue) {
		return kvstore.ErrInvalidKey
	}
	st := t.stripeOf(k)
	for {
		st.mu.Lock()
		src, cur, ok, err := t.newestLocked(ctx, st, k)
		now := t.clock.NowMS()
		if err != nil {
			st.mu.Unlock()
			return err
		}
		live := ok && !expired(cur.ExpiresAtMS, now)
		if !live {
			cur = kvstore.Meta{}
		}
		conflict := (req.Expected != nil && *req.Expected != cur.Version) ||
			(req.ExpectedExpiresAtMS != nil && *req.ExpectedExpiresAtMS != cur.ExpiresAtMS)
		if conflict || !live {
			st.mu.Unlock()
			again, err := t.confirm(ctx, src)
			if err != nil {
				return err
			}
			if again {
				continue
			}
			if conflict {
				return kvstore.ErrConflict
			}
			return nil
		}
		err = t.stageSmall(ctx, st, OpDelete, k, &kvstore.Meta{}, true, src.gen)
		if err != errWriteTruncated {
			return err
		}
	}
}

// Extend moves the expiry of a value to expiresAtMS (unix milliseconds) when
// that is later than the expiry it has.  the version and the value do not
// change.  a key with no expiry keeps none.  a missing or expired key returns
// ErrNotFound.
func (t *Table) Extend(ctx context.Context, k kvstore.Key, expiresAtMS int64) error {
	if !validKey(&k, kvstore.KindValue) {
		return kvstore.ErrInvalidKey
	}
	if expiresAtMS < 0 {
		return kvstore.ErrInvalidArg
	}
	st := t.stripeOf(&k)
	for {
		st.mu.Lock()
		src, cur, ok, err := t.newestLocked(ctx, st, &k)
		now := t.clock.NowMS()
		if err != nil {
			st.mu.Unlock()
			return err
		}
		live := ok && !expired(cur.ExpiresAtMS, now)
		if !live || cur.ExpiresAtMS == 0 || expiresAtMS <= cur.ExpiresAtMS {
			st.mu.Unlock()
			again, err := t.confirm(ctx, src)
			if err != nil {
				return err
			}
			if again {
				continue
			}
			if !live {
				return kvstore.ErrNotFound
			}
			return nil
		}
		cur.ExpiresAtMS = expiresAtMS
		err = t.stageSmall(ctx, st, OpSetMeta, &k, &cur, false, src.gen)
		if err != errWriteTruncated {
			return err
		}
	}
}

// stageSmall stages one record with no value, unlocks the stripe, and
// waits for the commit.  the caller has the stripe lock.
func (t *Table) stageSmall(ctx context.Context, st *stripe, op Op, k *kvstore.Key, meta *kvstore.Meta, bypassAdmission bool, gen uint64) error {
	r, err := t.newRec(op, k, meta, 0)
	if err != nil {
		st.mu.Unlock()
		return err
	}
	return t.stageAndWait(ctx, st, r, bypassAdmission, gen)
}

// stageAndWait stages r, unlocks the stripe, and waits for the commit.  the
// caller has the stripe lock.  the wait runs without a lock, so a slow
// commit does not stop other writes to the stripe.
func (t *Table) stageAndWait(ctx context.Context, st *stripe, r *rec, bypassAdmission bool, gen uint64) error {
	s, err := t.stageLocked(st, r, bypassAdmission, gen)
	st.mu.Unlock()
	if err != nil {
		return err
	}
	return t.finishAndRelease(ctx, s, r)
}

func (t *Table) finishAndRelease(ctx context.Context, s Staged, r *rec) error {
	defer t.release(r)
	return t.log.Finish(ctx, s)
}
