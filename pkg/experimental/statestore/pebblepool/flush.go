package pebblepool

import (
	"context"
	"fmt"
	"time"
)

func (d *DB) closedErr() error {
	select {
	case <-d.closed:
		return ErrClosed
	default:
		return nil
	}
}

func (d *DB) wouldWriteStall() (stalled bool, reasonErr error) {
	m := d.pebble.Metrics()
	// Never rotate extra memtables onto a broken disk while a failing
	// immutable memtable is still queued (MemTable.Count > 1); Pebble retries
	// it internally. Allow a fresh flush when MemTable.Count <= 1 (e.g., if
	// the retrying flush ended with ignored "pebble: empty table" after disk
	// recovery without clearing lastFlushErr).
	if p := d.lastFlushErr.Load(); p != nil && m.MemTable.Count > 1 {
		return true, p.err
	}
	if d.writeStallActive.Load() > 0 {
		return true, d.BackgroundError()
	}
	if m.MemTable.Size >= d.memStopWritesBytes {
		if p := d.lastOtherBgErr.Load(); p != nil {
			return true, p.err
		}
		return true, nil
	}
	if m.Levels[0].Sublevels >= d.l0StopWritesThreshold {
		if p := d.lastCompactionErr.Load(); p != nil {
			return true, p.err
		}
		if p := d.lastOtherBgErr.Load(); p != nil {
			return true, p.err
		}
		return true, nil
	}
	return false, nil
}

func (d *DB) waitUntilFlushCanStart() error {
	var ticker *time.Ticker
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()
	for {
		if err := d.closedErr(); err != nil {
			return err
		}
		stalled, stallErr := d.wouldWriteStall()
		if !stalled {
			return nil
		}
		if stallErr != nil {
			return fmt.Errorf("statestore/pebblepool: flush: %w", stallErr)
		}
		if ticker == nil {
			ticker = time.NewTicker(10 * time.Millisecond)
		}
		select {
		case <-d.closed:
			return ErrClosed
		case err := <-d.bgErr:
			return fmt.Errorf("statestore/pebblepool: flush: %w", err)
		case <-d.stallWake:
		case <-ticker.C:
		}
	}
}

// Flush flushes the DB memtable so all writes completed before Flush began are
// durable on disk.
func (d *DB) Flush() error {
	return d.FlushContext(context.Background())
}

// FlushContext flushes the DB memtable so all writes completed before
// FlushContext began are durable on disk, coalescing concurrent partition
// flushes onto a single memtable rotation and respecting ctx cancellation.
func (d *DB) FlushContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	wantSeq := d.writeSeq.Load()
	for {
		d.flushMu.Lock()
		if d.isClosed {
			d.flushMu.Unlock()
			return ErrClosed
		}
		if af := d.activeFlush; af != nil {
			d.flushMu.Unlock()
			select {
			case <-af.done:
			case <-ctx.Done():
				select {
				case <-af.done:
				default:
					return ctx.Err()
				}
			}
			if af.err != nil {
				return af.err
			}
			if af.seq >= wantSeq {
				return nil
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			continue
		}

		curFlushed := d.flushedSeq.Load()
		if wantSeq <= curFlushed {
			// No write completed after the last flush. Never rotate an idle
			// memtable because rotating on a broken disk can trigger an
			// uncancellable Pebble write stall. Only surface flush/generic
			// background errors (not a stale historical compaction error).
			d.flushMu.Unlock()
			if bgErr := d.flushHealthErr(); bgErr != nil {
				return fmt.Errorf("statestore/pebblepool: flush: %w", bgErr)
			}
			return nil
		}
		curWrite := d.writeSeq.Load()

		af := &inFlightFlush{done: make(chan struct{})}
		d.activeFlush = af
		d.flushWG.Add(1)
		go d.runFlush(af, max(wantSeq, curWrite))
		d.flushMu.Unlock()

		select {
		case <-af.done:
		case <-ctx.Done():
			select {
			case <-af.done:
			default:
				return ctx.Err()
			}
		}
		if af.err != nil {
			return af.err
		}
		if af.seq >= wantSeq {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

func (d *DB) runFlush(af *inFlightFlush, minTargetSeq uint64) {
	var (
		flushedSeq uint64
		flushErr   error
	)
	defer func() {
		af.seq = flushedSeq
		af.err = flushErr
		d.flushMu.Lock()
		if d.activeFlush == af {
			d.activeFlush = nil
		}
		d.flushMu.Unlock()
		close(af.done)
		d.flushWG.Done()
	}()

	if err := d.closedErr(); err != nil {
		flushErr = err
		return
	}

	// Drain any stale background error notification queued before this wait.
	select {
	case <-d.bgErr:
	default:
	}

	done := d.pendingFlushDone
	targetSeq := d.pendingFlushSeq

	// Reap any earlier failed/timed-out flush that subsequently completed.
	if done != nil {
		select {
		case <-done:
			d.pendingFlushDone = nil
			d.advanceFlushedSeq(targetSeq)
			d.pendingFlushSeq = 0
			done = nil
		default:
		}
	}

	if done != nil {
		// If a previous timed-out/failed flush is still retrying in Pebble's
		// backoff loop, surface any recorded flush/other background error
		// immediately instead of stalling until Pebble retries.
		if p := d.lastFlushErr.Load(); p != nil {
			flushErr = fmt.Errorf("statestore/pebblepool: flush: %w", p.err)
			return
		}
		if p := d.lastOtherBgErr.Load(); p != nil {
			flushErr = fmt.Errorf("statestore/pebblepool: flush: %w", p.err)
			return
		}
	} else {
		curFlushed := d.flushedSeq.Load()
		if minTargetSeq <= curFlushed {
			flushedSeq = curFlushed
			if bgErr := d.flushHealthErr(); bgErr != nil {
				flushErr = fmt.Errorf("statestore/pebblepool: flush: %w", bgErr)
			}
			return
		}
		if err := d.waitUntilFlushCanStart(); err != nil {
			flushErr = err
			return
		}
		// Capture the latest writeSeq strictly before AsyncFlush so every
		// write that finished pebble.Apply before AsyncFlush is covered by
		// this single memtable rotation.
		latest := d.writeSeq.Load()
		if latest < minTargetSeq {
			latest = minTargetSeq
		}
		var err error
		done, err = d.pebble.AsyncFlush()
		if err != nil {
			flushErr = err
			return
		}
		d.flushCalls.Add(1)
		targetSeq = latest
		d.pendingFlushDone = done
		d.pendingFlushSeq = targetSeq
	}

	select {
	case <-done:
	default:
		select {
		case <-done:
		case err := <-d.bgErr:
			select {
			case <-done:
				// The flush completed and the error came from an unrelated job.
			default:
				flushErr = fmt.Errorf("statestore/pebblepool: flush: %w", err)
				return
			}
		case <-d.closed:
			flushErr = ErrClosed
			return
		}
	}

	d.pendingFlushDone = nil
	d.pendingFlushSeq = 0
	d.advanceFlushedSeq(targetSeq)
	flushedSeq = d.flushedSeq.Load()
}

func (d *DB) advanceFlushedSeq(target uint64) {
	for {
		cur := d.flushedSeq.Load()
		if target <= cur {
			return
		}
		if d.flushedSeq.CompareAndSwap(cur, target) {
			return
		}
	}
}

// FlushCalls returns the total number of Pebble AsyncFlush calls initiated on
// this DB (useful for verifying flush coalescing in tests).
func (d *DB) FlushCalls() uint64 {
	return d.flushCalls.Load()
}
