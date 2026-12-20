package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

const maxSweepDeletes = 32

// SweepStartCursor builds a ScanMeta cursor positioned at a deterministic
// point across the routing slot and tenant keyspace derived from seed.  A
// primary can seed its first sweep cursor randomly and reset to nil once
// Sweep returns a nil cursor so wrap-around covers every key without starving
// high-numbered slots across restarts or primary changes.
func SweepStartCursor(seed uint64) []byte {
	// Match the physical meta key layout (slot, kind, 32-byte tenant, 1-byte
	// namespace + NUL, empty directory + NUL, 1-byte name + NUL, meta suffix)
	// so both pebble and in-memory engines accept the cursor and start at the
	// same slot/tenant.
	buf := make([]byte, 2+1+32+1+1+1+1+1+1)
	binary.BigEndian.PutUint16(buf[0:2], uint16(seed%kvstore.SlotCount))
	buf[2] = byte(kvstore.KindValue)
	binary.BigEndian.PutUint64(buf[3:11], seed)
	buf[35] = '-'
	buf[36] = 0
	buf[37] = 0 // empty dir + NUL
	buf[38] = '-'
	buf[39] = 0
	buf[40] = 0 // suffixMeta
	return buf
}

// sweepStaged is one delete record of a Sweep that waits for its commit.
type sweepStaged struct {
	r *rec
	s Staged
}

// Sweep reads up to limit meta records from the engine, starting at cursor,
// and deletes each entry whose expiry has passed.  it returns the cursor
// for the next call and the number of entries it deleted.  a nil cursor
// starts at the first key, and a nil result means the scan reached the last
// key.  on an error it returns the cursor it was given, so the next call
// reads the same records again.
//
// only the primary calls it, from one goroutine.  followers get the delete
// records from the WAL and never use their own clocks to expire a key.
func (t *Table) Sweep(ctx context.Context, cursor []byte, limit int) (next []byte, deleted int, err error) {
	next = cursor
	for {
		var scanned, n int
		next, scanned, n, err = t.SweepBatch(ctx, next, limit)
		deleted += n
		if err != nil {
			return cursor, deleted, err
		}
		limit -= scanned
		if next == nil || limit <= 0 || scanned == 0 {
			return next, deleted, nil
		}
	}
}

// SweepBatch stops the scan after 32 expired keys.  the primary can release
// the engine lock and check for catchup before it stages more deletes.
func (t *Table) SweepBatch(ctx context.Context, cursor []byte, limit int) (next []byte, scanned, deleted int, err error) {
	t.smu.Lock()
	defer t.smu.Unlock()

	if err := ctx.Err(); err != nil {
		return cursor, 0, 0, err
	}
	if cursor == nil {
		t.sweepStartState = t.ttlState.Load()
		t.sweepStartApplied = t.eng.AppliedLSN()
		if pse, ok := t.eng.(PartitionSeqEngine); ok && t.usePartSeqApply {
			t.sweepStartAppliedPartSeq = uint64(pse.AppliedPartitionSeq())
		} else {
			t.sweepStartAppliedPartSeq = t.appliedPartSeq.Load()
		}
		t.sweepFullActive = true
		t.sweepSawTTL = false
		t.sweepExpectCursor = nil
	} else if t.sweepFullActive && (len(t.sweepExpectCursor) == 0 || !bytes.Equal(cursor, t.sweepExpectCursor)) {
		t.sweepFullActive = false
		t.sweepExpectCursor = nil
	}
	now := t.clock.NowMS()
	t.sweepKeys = t.sweepKeys[:0]
	next, err = t.eng.ScanMeta(cursor, limit, func(k kvstore.Key, m kvstore.Meta) bool {
		scanned++
		if m.ExpiresAtMS > 0 {
			t.sweepSawTTL = true
			if expired(m.ExpiresAtMS, now) {
				t.sweepKeys = append(t.sweepKeys, k)
			}
		}
		return len(t.sweepKeys) < maxSweepDeletes
	})
	if err != nil {
		t.sweepFullActive = false
		t.sweepExpectCursor = nil
		return cursor, 0, 0, err
	}
	if t.sweepFullActive {
		if next == nil {
			t.sweepFullActive = false
			t.sweepExpectCursor = nil
			if !t.sweepSawTTL &&
				t.sweepStartApplied >= t.lastTTLLSN.Load() &&
				t.sweepStartAppliedPartSeq >= t.lastTTLPartSeq.Load() {
				t.ttlState.CompareAndSwap(t.sweepStartState, t.sweepStartState&^1)
			}
		} else {
			t.sweepExpectCursor = append(t.sweepExpectCursor[:0], next...)
		}
	}

	// every delete is staged before the first commit wait, so the waits
	// share WAL syncs.
	t.sweepStaged = t.sweepStaged[:0]
	// finish earlier deletes even if a later engine read panics.  a
	// missing Finish stops replication at the first skipped LSN.
	defer func() {
		var finishErr error
		deleted, finishErr = t.finishSweep(ctx)
		if err == nil && finishErr != nil {
			next, err = cursor, finishErr
		}
	}()
	for i := 0; i < len(t.sweepKeys); {
		k := &t.sweepKeys[i]
		st := t.stripeOf(k)
		st.mu.Lock()
		// the engine can be behind the overlay.  a write after the scan
		// can have set a later expiry, and its record is the newest state.
		src, cur, ok, serr := t.newestLocked(ctx, st, k)
		if serr == nil && ok && expired(cur.ExpiresAtMS, now) {
			var r *rec
			var s Staged
			if k.Kind == kvstore.KindList {
				muts := [2]Mutation{
					{Op: OpDeleteListItems, Key: *k},
					{Op: OpDelete, Key: *k},
				}
				r, s, serr = t.stageBatchLocked(st, muts[:], true, src.gen)
			} else if r, serr = t.newRec(OpDelete, k, &kvstore.Meta{}, 0); serr == nil {
				s, serr = t.stageLocked(st, r, true, src.gen)
			}
			if serr == nil {
				t.sweepStaged = append(t.sweepStaged, sweepStaged{
					r: r,
					s: s,
				})
			}
		}
		st.mu.Unlock()
		if serr == errWriteTruncated {
			continue
		}
		if serr != nil {
			return cursor, scanned, 0, serr
		}
		i++
	}
	return next, scanned, 0, nil
}

func (t *Table) finishSweep(ctx context.Context) (int, error) {
	defer clear(t.sweepStaged)
	switch len(t.sweepStaged) {
	case 0:
		return 0, nil
	case 1:
		if err := t.finishAndRelease(ctx, t.sweepStaged[0].s, t.sweepStaged[0].r); err != nil {
			return 0, err
		}
		return 1, nil
	default:
		finishCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		var (
			delCount atomic.Int64
			errOnce  sync.Once
			firstErr error
			wg       sync.WaitGroup
		)
		// each staged LSN needs a Finish call even after a sibling fails.
		// a missing LSN stops replication of later writes.
		for _, item := range t.sweepStaged {
			wg.Go(func() {
				ferr := t.finishAndRelease(finishCtx, item.s, item.r)
				if ferr == nil {
					delCount.Add(1)
				} else {
					errOnce.Do(func() {
						firstErr = ferr
						cancel()
					})
				}
			})
		}
		wg.Wait()
		return int(delCount.Load()), firstErr
	}
}
