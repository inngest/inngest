package kvstore

import "context"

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
	t.smu.Lock()
	defer t.smu.Unlock()

	now := t.clock.NowMS()
	t.sweepKeys = t.sweepKeys[:0]
	next, err = t.eng.ScanMeta(cursor, limit, func(k Key, m Meta) bool {
		if expired(m.ExpiresAtMS, now) {
			t.sweepKeys = append(t.sweepKeys, k)
		}
		return true
	})
	if err != nil {
		return cursor, 0, err
	}

	// every delete is staged before the first commit wait, so the waits
	// share WAL syncs.
	t.sweepStaged = t.sweepStaged[:0]
	for i := range t.sweepKeys {
		k := &t.sweepKeys[i]
		st := t.stripeOf(k)
		st.mu.Lock()
		// the engine can be behind the overlay.  a write after the scan
		// can have set a later expiry, and its record is the newest state.
		_, cur, ok, serr := t.newestLocked(st, k)
		if serr == nil && ok && expired(cur.ExpiresAtMS, now) {
			var r *rec
			var s Staged
			if k.Kind == KindList {
				muts := [2]Mutation{
					{Op: OpDeleteListItems, Key: *k},
					{Op: OpDelete, Key: *k},
				}
				r, s, serr = t.stageBatchLocked(st, muts[:])
			} else if r, serr = t.newRec(OpDelete, k, &Meta{}, 0); serr == nil {
				s, serr = t.stageLocked(st, r)
			}
			if serr == nil {
				t.sweepStaged = append(t.sweepStaged, sweepStaged{
					r: r,
					s: s,
				})
			}
		}
		st.mu.Unlock()
		if serr != nil {
			err = serr
			break
		}
	}

	for i := range t.sweepStaged {
		ferr := t.log.Finish(ctx, t.sweepStaged[i].s)
		t.release(t.sweepStaged[i].r)
		if ferr == nil {
			deleted++
		} else if err == nil {
			err = ferr
		}
	}
	clear(t.sweepStaged)
	if err != nil {
		return cursor, deleted, err
	}
	return next, deleted, nil
}
