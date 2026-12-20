package kvpool

import (
	"bytes"
	"context"
	"io"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
)

type batchWriter interface {
	Set(logicalKey, val []byte) error
	Delete(logicalKey []byte) error
	DeleteRange(startLogical, endLogical []byte) error
}

type poolIter interface {
	First() bool
	Last() bool
	Next() bool
	Prev() bool
	SeekGE(logicalKey []byte) bool
	SeekPrefixGE(logicalKey []byte) bool
	LogicalKey() []byte
	ValueAndErr() ([]byte, error)
	Error() error
	Close() error
}

type poolIterSource interface {
	NewIter(lowerLogical, upperLogical []byte) (poolIter, error)
}

type poolSnapshot interface {
	poolIterSource
	Close() error
}

type partitionBackend interface {
	poolIterSource
	DBKey() any
	GroupID() uint32
	PartitionID() partition.PartitionID
	Incarnation() uint64
	Meta() pebblepool.PartitionMeta
	ReadGroupMeta() (pebblepool.GroupMeta, bool, error)
	CachedGroupAppliedLSN() (uint64, error)

	Apply(fn func(w batchWriter) error, meta pebblepool.PartitionMeta, groupAppliedLSN uint64) error
	ApplyControlMeta(meta pebblepool.PartitionMeta, groupAppliedLSN uint64) error
	GetPinned(logicalKey []byte) ([]byte, io.Closer, bool, error)
	GetInto(dst, logicalKey []byte) ([]byte, bool, error)
	GetView(logicalKey []byte, fn func(val []byte) error) (bool, error)
	NewSnapshot() (poolSnapshot, error)

	FlushContext(ctx context.Context) error
	BackgroundError() error
	HealthStats() pebblepool.HealthStats
	CompactionStats() pebblepool.CompactionStats
	ExportSnapshot(ctx context.Context, emit func(key, val []byte) error) (pebblepool.PartitionMeta, error)
	HideAndScheduleReclaim(ctx context.Context) error
	Close() error
}

// --- *pebblepool.PartitionHandle backend ---

type pebbleBackend struct {
	h *pebblepool.PartitionHandle
}

func (b *pebbleBackend) DBKey() any                         { return b.h.DB() }
func (b *pebbleBackend) GroupID() uint32                    { return b.h.GroupID() }
func (b *pebbleBackend) PartitionID() partition.PartitionID { return b.h.PartitionID() }
func (b *pebbleBackend) Incarnation() uint64                { return b.h.Incarnation() }
func (b *pebbleBackend) Meta() pebblepool.PartitionMeta     { return b.h.Meta() }
func (b *pebbleBackend) ReadGroupMeta() (pebblepool.GroupMeta, bool, error) {
	return b.h.DB().ReadGroupMeta(b.h.GroupID())
}
func (b *pebbleBackend) CachedGroupAppliedLSN() (uint64, error) {
	return b.h.DB().CachedGroupAppliedLSN(b.h.GroupID())
}

func (b *pebbleBackend) Apply(fn func(w batchWriter) error, meta pebblepool.PartitionMeta, groupAppliedLSN uint64) error {
	if fn == nil {
		return b.h.Apply(nil, meta, groupAppliedLSN)
	}
	return b.h.Apply(func(w *pebblepool.PartitionWriter) error {
		return fn(w)
	}, meta, groupAppliedLSN)
}

func (b *pebbleBackend) ApplyControlMeta(meta pebblepool.PartitionMeta, groupAppliedLSN uint64) error {
	return b.h.ApplyControlMeta(meta, groupAppliedLSN)
}

func (b *pebbleBackend) GetPinned(logicalKey []byte) ([]byte, io.Closer, bool, error) {
	return b.h.GetPinned(logicalKey)
}

func (b *pebbleBackend) GetInto(dst, logicalKey []byte) ([]byte, bool, error) {
	return b.h.GetInto(dst, logicalKey)
}

func (b *pebbleBackend) GetView(logicalKey []byte, fn func(val []byte) error) (bool, error) {
	return b.h.GetView(logicalKey, fn)
}

func (b *pebbleBackend) NewIter(lowerLogical, upperLogical []byte) (poolIter, error) {
	it, err := b.h.NewIter(lowerLogical, upperLogical)
	if err != nil {
		return nil, err
	}
	return it, nil
}

func (b *pebbleBackend) NewSnapshot() (poolSnapshot, error) {
	snap, err := b.h.NewSnapshot()
	if err != nil {
		return nil, err
	}
	return &pebbleSnapshotAdapter{snap: snap}, nil
}

func (b *pebbleBackend) FlushContext(ctx context.Context) error {
	return b.h.DB().FlushContext(ctx)
}

func (b *pebbleBackend) BackgroundError() error {
	return b.h.DB().BackgroundError()
}

func (b *pebbleBackend) HealthStats() pebblepool.HealthStats {
	return b.h.DB().HealthStats()
}

func (b *pebbleBackend) CompactionStats() pebblepool.CompactionStats {
	return b.h.DB().CompactionStats()
}

func (b *pebbleBackend) ExportSnapshot(ctx context.Context, emit func(key, val []byte) error) (pebblepool.PartitionMeta, error) {
	return pebblepool.ExportPartition(ctx, b.h, emit)
}

func (b *pebbleBackend) HideAndScheduleReclaim(ctx context.Context) error {
	return b.h.HideAndScheduleReclaim(ctx)
}

func (b *pebbleBackend) Close() error {
	return b.h.Close()
}

type pebbleSnapshotAdapter struct {
	snap *pebblepool.PartitionSnapshot
}

func (s *pebbleSnapshotAdapter) NewIter(lowerLogical, upperLogical []byte) (poolIter, error) {
	it, err := s.snap.NewIter(lowerLogical, upperLogical)
	if err != nil {
		return nil, err
	}
	return it, nil
}

func (s *pebbleSnapshotAdapter) Close() error {
	return s.snap.Close()
}

// --- *pebblepool.MemPartitionHandle backend ---

type memBackend struct {
	h *pebblepool.MemPartitionHandle
}

func (b *memBackend) DBKey() any                         { return b.h.DB() }
func (b *memBackend) GroupID() uint32                    { return b.h.GroupID() }
func (b *memBackend) PartitionID() partition.PartitionID { return b.h.PartitionID() }
func (b *memBackend) Incarnation() uint64                { return b.h.Incarnation() }
func (b *memBackend) Meta() pebblepool.PartitionMeta     { return b.h.Meta() }
func (b *memBackend) ReadGroupMeta() (pebblepool.GroupMeta, bool, error) {
	return b.h.DB().ReadGroupMeta(b.h.GroupID())
}
func (b *memBackend) CachedGroupAppliedLSN() (uint64, error) {
	return b.h.DB().CachedGroupAppliedLSN(b.h.GroupID())
}

func (b *memBackend) Apply(fn func(w batchWriter) error, meta pebblepool.PartitionMeta, groupAppliedLSN uint64) error {
	if fn == nil {
		return b.h.Apply(nil, meta, groupAppliedLSN)
	}
	return b.h.Apply(func(w *pebblepool.MemPartitionWriter) error {
		return fn(w)
	}, meta, groupAppliedLSN)
}

func (b *memBackend) ApplyControlMeta(meta pebblepool.PartitionMeta, groupAppliedLSN uint64) error {
	return b.h.ApplyControlMeta(meta, groupAppliedLSN)
}

func (b *memBackend) GetPinned(logicalKey []byte) ([]byte, io.Closer, bool, error) {
	v, ok, err := b.h.Get(logicalKey)
	if err != nil || !ok {
		return nil, nil, ok, err
	}
	return v[:len(v):len(v)], nil, true, nil
}

func (b *memBackend) GetInto(dst, logicalKey []byte) ([]byte, bool, error) {
	return b.h.GetInto(dst, logicalKey)
}

func (b *memBackend) GetView(logicalKey []byte, fn func(val []byte) error) (bool, error) {
	return b.h.GetView(logicalKey, fn)
}

func (b *memBackend) NewIter(lowerLogical, upperLogical []byte) (poolIter, error) {
	it, err := b.h.NewIter(lowerLogical, upperLogical)
	if err != nil {
		return nil, err
	}
	return &memIterAdapter{it: it}, nil
}

func (b *memBackend) NewSnapshot() (poolSnapshot, error) {
	snap, err := b.h.NewSnapshot()
	if err != nil {
		return nil, err
	}
	return &memSnapshotAdapter{snap: snap}, nil
}

func (b *memBackend) FlushContext(ctx context.Context) error {
	return b.h.DB().FlushContext(ctx)
}

func (b *memBackend) BackgroundError() error {
	return nil
}

func (b *memBackend) HealthStats() pebblepool.HealthStats {
	return pebblepool.HealthStats{}
}

func (b *memBackend) CompactionStats() pebblepool.CompactionStats {
	return pebblepool.CompactionStats{}
}

func (b *memBackend) ExportSnapshot(ctx context.Context, emit func(key, val []byte) error) (pebblepool.PartitionMeta, error) {
	return pebblepool.ExportMemPartition(ctx, b.h, emit)
}

func (b *memBackend) HideAndScheduleReclaim(ctx context.Context) error {
	return b.h.HideAndScheduleReclaim(ctx)
}

func (b *memBackend) Close() error {
	return b.h.Close()
}

type memIterAdapter struct {
	it *pebblepool.MemPartitionIter
}

func (a *memIterAdapter) First() bool                   { return a.it.First() }
func (a *memIterAdapter) Last() bool                    { return a.it.Last() }
func (a *memIterAdapter) Next() bool                    { return a.it.Next() }
func (a *memIterAdapter) Prev() bool                    { return a.it.Prev() }
func (a *memIterAdapter) SeekGE(logicalKey []byte) bool { return a.it.SeekGE(logicalKey) }
func (a *memIterAdapter) SeekPrefixGE(logicalKey []byte) bool {
	return a.it.SeekGE(logicalKey) && bytes.Equal(a.it.LogicalKey(), logicalKey)
}
func (a *memIterAdapter) LogicalKey() []byte { return a.it.LogicalKey() }
func (a *memIterAdapter) ValueAndErr() ([]byte, error) {
	return a.it.Value(), a.it.Error()
}
func (a *memIterAdapter) Error() error { return a.it.Error() }
func (a *memIterAdapter) Close() error { return a.it.Close() }

type memSnapshotAdapter struct {
	snap *pebblepool.MemPartitionSnapshot
}

func (s *memSnapshotAdapter) NewIter(lowerLogical, upperLogical []byte) (poolIter, error) {
	it, err := s.snap.NewIter(lowerLogical, upperLogical)
	if err != nil {
		return nil, err
	}
	return &memIterAdapter{it: it}, nil
}

func (s *memSnapshotAdapter) Close() error {
	return s.snap.Close()
}
