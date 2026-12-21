package coldstore

import (
	"context"

	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
)

// IndexWriter stages atomic key/value mutations inside IndexBackend.Apply.
type IndexWriter interface {
	Set(logicalKey, val []byte) error
	Delete(logicalKey []byte) error
	DeleteRange(startLogical, endLogical []byte) error
}

// IndexIter is a bounded logical-key iterator over IndexBackend.
type IndexIter interface {
	First() bool
	Last() bool
	Next() bool
	Prev() bool
	SeekGE(logicalKey []byte) bool
	SeekLT(logicalKey []byte) bool
	Valid() bool
	LogicalKey() []byte
	Value() []byte
	Error() error
	Close() error
}

// IndexBackend abstracts a pebblepool.PartitionHandle (production Pebble) or
// pebblepool.MemPartitionHandle (deterministic crash-simulation MemPool).
type IndexBackend interface {
	Get(logicalKey []byte) ([]byte, bool, error)
	NewIter(lowerLogical, upperLogical []byte) (IndexIter, error)
	Apply(fn func(w IndexWriter) error, groupAppliedLSN uint64) error
	IngestSortedSST(ctx context.Context, iter pebblepool.EntryIterator, opts pebblepool.IngestOptions) (pebblepool.IngestStats, error)
	Flush(ctx context.Context) error
}

type pebbleBackend struct {
	h *pebblepool.PartitionHandle
}

// NewPebbleBackend adapts a production pebblepool.PartitionHandle to IndexBackend.
func NewPebbleBackend(h *pebblepool.PartitionHandle) IndexBackend {
	if h == nil {
		return nil
	}
	return &pebbleBackend{h: h}
}

func (b *pebbleBackend) Get(logicalKey []byte) ([]byte, bool, error) {
	return b.h.Get(logicalKey)
}

func (b *pebbleBackend) NewIter(lowerLogical, upperLogical []byte) (IndexIter, error) {
	return b.h.NewIter(lowerLogical, upperLogical)
}

func (b *pebbleBackend) Apply(fn func(w IndexWriter) error, groupAppliedLSN uint64) error {
	return b.h.Apply(func(w *pebblepool.PartitionWriter) error {
		return fn(w)
	}, pebblepool.PartitionMeta{}, groupAppliedLSN)
}

func (b *pebbleBackend) IngestSortedSST(ctx context.Context, iter pebblepool.EntryIterator, opts pebblepool.IngestOptions) (pebblepool.IngestStats, error) {
	return b.h.IngestSortedSST(ctx, iter, opts)
}

func (b *pebbleBackend) Flush(ctx context.Context) error {
	return b.h.DB().FlushContext(ctx)
}

type memBackend struct {
	h *pebblepool.MemPartitionHandle
}

// NewMemBackend adapts a simulation pebblepool.MemPartitionHandle to IndexBackend.
func NewMemBackend(h *pebblepool.MemPartitionHandle) IndexBackend {
	if h == nil {
		return nil
	}
	return &memBackend{h: h}
}

func (b *memBackend) Get(logicalKey []byte) ([]byte, bool, error) {
	return b.h.Get(logicalKey)
}

func (b *memBackend) NewIter(lowerLogical, upperLogical []byte) (IndexIter, error) {
	return b.h.NewIter(lowerLogical, upperLogical)
}

func (b *memBackend) Apply(fn func(w IndexWriter) error, groupAppliedLSN uint64) error {
	return b.h.Apply(func(w *pebblepool.MemPartitionWriter) error {
		return fn(w)
	}, pebblepool.PartitionMeta{}, groupAppliedLSN)
}

func (b *memBackend) IngestSortedSST(ctx context.Context, iter pebblepool.EntryIterator, opts pebblepool.IngestOptions) (pebblepool.IngestStats, error) {
	return b.h.IngestSortedSST(ctx, iter, opts)
}

func (b *memBackend) Flush(ctx context.Context) error {
	return b.h.DB().FlushContext(ctx)
}
