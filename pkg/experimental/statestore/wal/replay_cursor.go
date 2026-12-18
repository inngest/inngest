package wal

import (
	"context"
	"io"
)

// ShardReplayCursor reads a fixed range of durable shard records once.
// callers must serialize all calls and close an unfinished cursor
// because WAL.Close waits for all replay pins.
type ShardReplayCursor struct {
	w      *WAL
	plans  []replaySegPlan
	filter replayFilter
	reader replaySegmentReader
}

// NewShardReplayCursor checks the limits for the whole range before it pins
// any segments.  the first call to Next reads the first matching batch.
func (w *WAL) NewShardReplayCursor(shardID uint32, fromLSN, maxLSN uint64, limits ReplayLimits) (*ShardReplayCursor, error) {
	plans, filter, err := w.pinShardReplay(context.Background(), shardID, fromLSN, maxLSN, limits)
	if err != nil {
		return nil, err
	}
	return &ShardReplayCursor{w: w, plans: plans, filter: filter}, nil
}

// Next returns one record or io.EOF after the last record.  any error
// closes the cursor.  copy a payload before saving it to avoid keeping
// the entire decoded batch in memory.
func (c *ShardReplayCursor) Next(ctx context.Context) (Record, error) {
	return c.NextWithin(ctx, nil)
}

// NextWithin checks stop before each batch read, including batches for
// other shards.  if stop returns true, ErrReplayPaused keeps the unread
// segments pinned until the next call or Close.  all other errors close the cursor.
func (c *ShardReplayCursor) NextWithin(ctx context.Context, stop func() bool) (Record, error) {
	for len(c.plans) > 0 {
		plan := &c.plans[0]
		rec, err := c.reader.next(ctx, c.w, plan, &c.filter, stop)
		if err == ErrReplayPaused {
			return Record{}, err
		}
		if err != nil && err != io.EOF {
			c.Close()
			return Record{}, err
		}
		if err == io.EOF || (c.reader.index == len(c.reader.records) && !plan.hasBatch(c.reader.nextOff)) {
			c.reader.close(plan)
			c.w.unpinReplayPlans(c.plans[:1], len(c.plans) == 1)
			c.plans[0] = replaySegPlan{}
			c.plans = c.plans[1:]
		}
		if err == nil {
			return rec, nil
		}
	}
	return Record{}, io.EOF
}

// BytesScanned counts batch header and payload bytes read for all shards.
// the count survives Close so failed reads also appear in metrics.
func (c *ShardReplayCursor) BytesScanned() uint64 {
	return c.reader.bytesScanned
}

// Close releases all unread segments so reclaim can remove old WAL files.
// repeated calls have no effect.
func (c *ShardReplayCursor) Close() {
	if len(c.plans) > 0 {
		c.reader.close(&c.plans[0])
		c.w.unpinReplayPlans(c.plans, true)
	}
	c.w = nil
	c.plans = nil
	c.filter = replayFilter{}
}
