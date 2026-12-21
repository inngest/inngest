package coldlog

import (
	"context"
	"sync/atomic"
)

// ReadCounter counts completed preads with data, including alignment bytes.
// the kernel can serve these calls from cache without device I/O.
type ReadCounter struct {
	Calls atomic.Uint64
	Bytes atomic.Uint64
}

type readCounterKey struct{}

// WithRangeReadCounter charges disk reads to the caller across batch retries.
// reads served entirely from an active buffer do not use the file.
func WithRangeReadCounter(ctx context.Context, c *ReadCounter) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, readCounterKey{}, c)
}

func rangeReadCounter(ctx context.Context) *ReadCounter {
	if ctx == nil {
		return nil
	}
	c, _ := ctx.Value(readCounterKey{}).(*ReadCounter)
	return c
}
