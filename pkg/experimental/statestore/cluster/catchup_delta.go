package cluster

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

const (
	defaultCatchupDeltaChunkBytes     = 4 << 20
	maxCatchupDeltaChunkBytes         = 16 << 20
	defaultMaxCatchupStreamDeltaBytes = 256 << 20
	// a sparse shard can need gigabytes of shared WAL reads for one
	// reply.  send the records already found after this much work.
	catchupDeltaScanSliceBytes = 256 << 20
)

// catchupDeltaStream has one reader per session.  the session lock protects
// reading and the cached reply.  the reader owns the cursor until it returns.
type catchupDeltaStream struct {
	w                           *wal.WAL
	gen                         uint64
	limits                      wal.ReplayLimits
	advancePin                  func(uint64)
	clock                       sys.Clock
	scanInterval                time.Duration
	cursor                      *wal.ShardReplayCursor
	pending                     wal.Record
	lastLSN, lastHash, lastTerm uint64
	bytes                       int

	reading  bool
	closeLSN uint64
	previous CatchupDeltaChunkReqMsg
	cached   CatchupDeltaChunkRespMsg
}

func (d *catchupDeltaStream) close() uint64 {
	var scanned uint64
	if d.cursor != nil {
		scanned = d.cursor.BytesScanned()
		d.cursor.Close()
		d.cursor = nil
	}
	d.pending = wal.Record{}
	return scanned
}

func (d *catchupDeltaStream) openCursor(ctx context.Context, shardID uint32, from, target uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// peers can commit the target while the primary still buffers it.
	// the cursor cannot see WAL batches flushed after it opens.
	if d.w.ShardDurableLSN(shardID) < target {
		if err := d.w.Flush(); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.w.ShardDurableLSN(shardID) < target {
			return errCatchupDeltaUnavailable
		}
	}
	var err error
	d.cursor, err = d.w.NewShardReplayCursor(shardID, from, target, d.limits)
	return err
}

func (d *catchupDeltaStream) verifyAnchor(ctx context.Context, tail *Tail, shardID uint32, target uint64) error {
	matches := func(lsn, term, hash uint64) error {
		if lsn != d.lastLSN || hash != d.lastHash || (d.lastTerm != 0 && d.lastTerm != term) {
			return errCatchupDeltaUnavailable
		}
		d.lastTerm = term
		return nil
	}
	if anchor, ok := walShardResetAnchor(d.w, shardID); ok && anchor.LSN >= d.lastLSN {
		return matches(anchor.LSN, anchor.Term, anchor.PrefixHash)
	}
	if term, hash, ok := tail.StateAt(d.lastLSN); ok {
		return matches(d.lastLSN, term, hash)
	}

	// keep the reader at the anchor.  reopening it for each pull scans
	// the same interleaved batches again.
	if err := d.openCursor(ctx, shardID, d.lastLSN, target); err != nil {
		return err
	}
	// leave time for the snapshot path if the anchor needs a long scan.
	deadline := d.clock.MonoNow() + d.scanInterval
	rec, err := d.cursor.NextWithin(ctx, func() bool { return d.clock.MonoNow() >= deadline })
	if err != nil {
		return err
	}
	return matches(rec.LSN, rec.Term, rec.PrefixHash)
}

func validDeltaRecord(rec wal.Record, shardID uint32, lsn, term, hash uint64) bool {
	return rec.ShardID == shardID && rec.LSN == lsn && rec.Term >= term && rec.PrefixHash != 0 &&
		rec.Type != 0 &&
		rec.Type != wal.RecShardReset && rec.Type != wal.RecShardTruncate &&
		rec.PrefixHash == wal.NextPrefixHash(hash, rec.Term, rec.LSN, rec.Type, rec.Payload)
}

func (d *catchupDeltaStream) read(ctx context.Context, tail *Tail, shardID uint32, target, targetHash uint64) ([]wal.Record, error) {
	var records []wal.Record
	var size int
	if d.cursor == nil {
		recs, ok := tail.Range(d.lastLSN+1, defaultCatchupDeltaChunkBytes)
		if ok && len(recs) > 0 {
			records = recs
			if uint64(len(records)) > target-d.lastLSN {
				records = records[:target-d.lastLSN]
			}
		} else if err := d.openCursor(ctx, shardID, d.lastLSN+1, target); err != nil {
			return nil, deltaReadError(err)
		}
	}
	if d.cursor != nil {
		before := d.cursor.BytesScanned()
		deadline := d.clock.MonoNow() + d.scanInterval
		stop := func() bool {
			return d.clock.MonoNow() >= deadline ||
				(len(records) > 0 && d.cursor.BytesScanned()-before >= catchupDeltaScanSliceBytes)
		}
		for uint64(len(records)) < target-d.lastLSN && size < defaultCatchupDeltaChunkBytes {
			rec := d.pending
			d.pending = wal.Record{}
			if rec.LSN == 0 {
				var err error
				rec, err = d.cursor.NextWithin(ctx, stop)
				if errors.Is(err, wal.ErrReplayPaused) {
					if len(records) == 0 {
						return nil, err
					}
					break
				}
				if err != nil {
					return nil, deltaReadError(err)
				}
				if replRecordHeaderBytes+len(rec.Payload) > maxCatchupDeltaChunkBytes {
					return nil, errCatchupDeltaUnavailable
				}
				// a WAL payload shares its buffer with other shards.  keep only
				// this record while the follower applies the previous chunk.
				rec = cloneWALRecord(rec)
			}
			n := replRecordHeaderBytes + len(rec.Payload)
			if size > 0 && size+n > defaultCatchupDeltaChunkBytes {
				d.pending = rec
				break
			}
			records = append(records, rec)
			size += n
		}
	}
	size = 0
	for _, rec := range records {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		size += replRecordHeaderBytes + len(rec.Payload)
		if size > maxCatchupDeltaChunkBytes || size+d.bytes > defaultMaxCatchupStreamDeltaBytes ||
			!validDeltaRecord(rec, shardID, d.lastLSN+1, d.lastTerm, d.lastHash) {
			return nil, errCatchupDeltaUnavailable
		}
		d.lastLSN, d.lastTerm, d.lastHash = rec.LSN, rec.Term, rec.PrefixHash
	}
	if len(records) == 0 || (d.lastLSN == target && d.lastHash != targetHash) {
		return nil, errCatchupDeltaUnavailable
	}
	d.bytes += size
	return records, nil
}

func deltaReadError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, wal.ErrReplayLimit) {
		return err
	}
	// a readable anchor does not guarantee a readable suffix.  another
	// pull from that anchor can hit the same missing file or read error.
	return fmt.Errorf("%w: %w", errCatchupDeltaUnavailable, err)
}

// HandleCatchupDeltaChunk serves the next contiguous records or repeats the
// last reply if it was lost.  a duplicate does not extend the stall timer.
func (r *Replica) HandleCatchupDeltaChunk(ctx context.Context, req CatchupDeltaChunkReqMsg) CatchupDeltaChunkRespMsg {
	resp := CatchupDeltaChunkRespMsg{ShardID: r.shardID, SessionID: req.SessionID, Term: req.Term, ErrMsg: ErrCatchupAborted.Error()}
	r.catchupMu.Lock()
	s := r.catchupSessions[req.SessionID]
	if cause := r.recentCatchupFailures[req.SessionID]; s == nil && cause != nil {
		resp.ErrMsg = cause.Error()
	}
	r.catchupMu.Unlock()
	if s == nil || !s.startReady.Load() || req.ShardID != r.shardID || req.FollowerID != s.followerID || req.Term != s.term || ctx.Err() != nil {
		return resp
	}
	s.mu.Lock()
	d := s.delta
	if d == nil || d.reading || s.closed || s.aborted {
		if s.abortErr != nil {
			resp.ErrMsg = s.abortErr.Error()
		}
		s.mu.Unlock()
		return resp
	}
	if err := r.deltaSessionError(s, d); err != nil {
		s.mu.Unlock()
		r.abortDeltaStream(s, err)
		resp.ErrMsg = err.Error()
		return resp
	}
	if d.cached.OK && d.previous == req {
		reply := d.cached
		s.mu.Unlock()
		return reply
	}
	if d.cached.EOF || req.FromLSN != d.lastLSN+1 || req.PrevPrefixHash != d.lastHash {
		s.mu.Unlock()
		return resp
	}
	// the reader takes the pin so cancellation can close the session
	// without closing a cursor in the middle of a disk read.
	d.reading = true
	unpin := s.unpin
	s.unpin = nil
	d.cached = CatchupDeltaChunkRespMsg{}
	s.mu.Unlock()

	readCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.ctx, cancel)
	records, err := d.read(readCtx, r.tail, r.shardID, s.snapLSN, s.snapPrefixHash)
	stop()
	cancel()

	fromWAL := d.cursor != nil
	eof := d.lastLSN == s.snapLSN
	s.mu.Lock()
	if sessionErr := r.deltaReadErrorLocked(ctx, s, d); sessionErr != nil {
		err = sessionErr
	}
	if err == nil {
		// keep the reply private until reclaim can remove the files.
		// the unpin callback can cancel this session or start a new one.
		s.mu.Unlock()
		if eof {
			unpin()
			unpin = nil
		} else if d.advancePin != nil {
			d.advancePin(d.lastLSN + 1)
		}
		s.mu.Lock()
		err = r.deltaReadErrorLocked(ctx, s, d)
	}
	d.reading = false
	if err != nil {
		if !s.aborted {
			s.aborted, s.abortErr = true, err
		}
		s.mu.Unlock()
		if unpin != nil {
			unpin()
		}
		r.abortDeltaStream(s, err)
		resp.ErrMsg = err.Error()
		switch {
		case errors.Is(err, wal.ErrReplayLimit), errors.Is(err, wal.ErrReplayPaused):
			resp.NeedSnapshot = true
			r.cfg.metrics.recordDeltaFallback("scan_limit")
		case errors.Is(err, errCatchupDeltaUnavailable), errors.Is(err, wal.ErrCorruptBatch):
			resp.NeedSnapshot = true
			r.cfg.metrics.recordDeltaFallback("range_unavailable")
		}
		return resp
	}
	resp.OK, resp.ErrMsg, resp.Records = true, "", records
	resp.EOF = eof
	d.previous, d.cached = req, resp
	s.lastActivityMono = r.cfg.Clock.MonoNow()
	s.allFilesServed = eof
	s.unpin = unpin
	s.mu.Unlock()
	r.cfg.metrics.recordDeltaChunk(fromWAL, deltaPayloadBytes(records))
	return resp
}

func (r *Replica) deltaReadErrorLocked(ctx context.Context, s *primaryCatchupSession, d *catchupDeltaStream) error {
	if s.abortErr != nil {
		return s.abortErr
	}
	if s.closed || s.aborted {
		return ErrCatchupAborted
	}
	if err := r.deltaSessionError(s, d); err != nil {
		return err
	}
	return ctx.Err()
}

func (r *Replica) abortDeltaStream(s *primaryCatchupSession, err error) {
	if isCatchupLiveOverflowErr(err) {
		r.recordCatchupLiveOverflowForPeer(s)
		if s.failureRecorded.CompareAndSwap(false, true) {
			r.recordCatchupFailure(true, catchupRolePrimary, catchupFailTailOverflow)
		}
	}
	r.abortCatchupSessionPtr(s, err)
}

func (r *Replica) deltaSessionError(s *primaryCatchupSession, d *catchupDeltaStream) error {
	if r.cfg.Coordinator != nil && r.CheckPrimaryRead() != nil {
		return ErrNotPrimary
	}
	ps := r.primarySnap.Load()
	if ps == nil || ps.mode != ModePrimary || !r.open.Load() || ps.term != s.term {
		return ErrNotPrimary
	}
	if r.tail.IsOverflowed(s.subID) {
		return errCatchupLiveOverflow
	}
	if d.w.ShardResetGen(r.shardID) != d.gen {
		return ErrCatchupAborted
	}
	return nil
}

func deltaPayloadBytes(recs []wal.Record) uint64 {
	var bytes uint64
	for _, rec := range recs {
		bytes += uint64(len(rec.Payload))
	}
	return bytes
}

type deltaStall struct {
	primary         string
	term, lsn, hash uint64
	repeated        bool
}

func (s deltaStall) samePrefix(primary string, lsn, hash uint64) bool {
	return s.primary == primary && s.lsn == lsn && s.hash == hash
}

func (s *deltaStall) record(primary string, term, lsn, hash uint64) {
	*s = deltaStall{
		primary: primary, term: term, lsn: lsn, hash: hash,
		repeated: s.term == term && s.samePrefix(primary, lsn, hash),
	}
}

func (r *Replica) pullDeltaChunk(ctx context.Context, addr string, req CatchupDeltaChunkReqMsg) (CatchupDeltaChunkRespMsg, error) {
	payload := EncodeCatchupDeltaChunkReq(req)
	for attempt := 0; ; attempt++ {
		rpcCtx, cancel := withClockTimeout(ctx, r.cfg.Clock, r.catchupRPCTimeout())
		id, data, release, err := callBulkPooled(rpcCtx, r.cfg.Transport, addr, MsgCatchupDeltaChunkReq, payload)
		timedOut := errors.Is(context.Cause(rpcCtx), context.DeadlineExceeded)
		err = clockTimeoutErr(rpcCtx, ctx, err)
		cancel()
		if err != nil {
			if attempt == 0 && ctx.Err() == nil && !errors.Is(err, context.DeadlineExceeded) {
				continue
			}
			return CatchupDeltaChunkRespMsg{}, err
		}
		defer release()
		if id != MsgCatchupDeltaChunkResp {
			return CatchupDeltaChunkRespMsg{}, fmt.Errorf("%w: unexpected delta response %d", ErrInvalidMessage, id)
		}
		resp, err := DecodeCatchupDeltaChunkResp(data)
		if err != nil {
			return resp, err
		}
		if resp.SessionID != req.SessionID || resp.ShardID != req.ShardID || resp.Term != req.Term {
			return resp, ErrInvalidMessage
		}
		if !resp.OK {
			if resp.NeedSnapshot {
				return resp, errCatchupDeltaUnavailable
			}
			if resp.ErrMsg == ErrCatchupStalled.Error() || (timedOut && !isCatchupLiveOverflowErr(errors.New(resp.ErrMsg))) {
				return resp, fmt.Errorf("%w: %w", ErrCatchupAborted, ErrCatchupStalled)
			}
			return resp, fmt.Errorf("%w: %s", ErrCatchupAborted, resp.ErrMsg)
		}
		if len(resp.Records) == 0 || resp.NeedSnapshot {
			return resp, ErrInvalidMessage
		}
		return resp, nil
	}
}

func (r *Replica) applyDeltaStream(ctx context.Context, addr string, start CatchupStartRespMsg,
	localTerm, localLSN, localHash uint64, progress func(uint64) error, transferred *atomic.Int64) error {
	req := CatchupDeltaChunkReqMsg{
		ShardID: r.shardID, SessionID: start.SessionID, Term: start.Term, FollowerID: r.nodeID,
		FromLSN: localLSN + 1, PrevPrefixHash: localHash,
	}
	total := 0
	batcher := newCatchupReplayBatcher(r, ctx, start.SnapLSN, progress)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		resp, err := r.pullDeltaChunk(ctx, addr, req)
		if err != nil {
			if ctx.Err() == nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrCatchupStalled)) {
				// a second timeout at the same prefix needs a snapshot.
				// a successful pull or a primary change starts a new count.
				r.deltaStall.record(addr, start.Term, req.FromLSN-1, req.PrevPrefixHash)
			}
			return err
		}
		r.deltaStall = deltaStall{}
		size := 0
		// verify the whole chunk before the batcher can flush its first
		// records.  a bad final hash must not advance the committed prefix.
		for _, rec := range resp.Records {
			if rec.Term > start.Term || rec.LSN > start.SnapLSN || !validDeltaRecord(rec, r.shardID, req.FromLSN, localTerm, req.PrevPrefixHash) {
				return wal.ErrPrefixHashMismatch
			}
			size += replRecordHeaderBytes + len(rec.Payload)
			req.FromLSN, localTerm, req.PrevPrefixHash = rec.LSN+1, rec.Term, rec.PrefixHash
		}
		total += size
		last := resp.Records[len(resp.Records)-1]
		if total > defaultMaxCatchupStreamDeltaBytes || size > maxCatchupDeltaChunkBytes ||
			resp.EOF != (last.LSN == start.SnapLSN) || (resp.EOF && last.PrefixHash != start.PrefixHash) {
			return ErrInvalidMessage
		}
		payload := deltaPayloadBytes(resp.Records)
		transferred.Add(int64(payload))
		r.cfg.metrics.recordCatchupStreamRX(payload)
		if err := r.cfg.CatchupLimiter.Wait(ctx, int64(size)); err != nil {
			return err
		}
		batcher.leaderCommittedLSN = last.LSN
		for _, rec := range resp.Records {
			if err := batcher.Add(rec); err != nil {
				return err
			}
		}
		if err := batcher.Flush(); err != nil {
			return err
		}
		_, durable, staged, hash := r.store.WALState()
		if durable != last.LSN || staged != durable || hash != last.PrefixHash {
			return wal.ErrPrefixHashMismatch
		}
		if committed := r.store.CommittedLSN(); committed < last.LSN {
			return fmt.Errorf("%w: committed LSN %d below delta chunk end %d", ErrCatchupAborted, committed, last.LSN)
		}
		if resp.EOF {
			return nil
		}
	}
}
