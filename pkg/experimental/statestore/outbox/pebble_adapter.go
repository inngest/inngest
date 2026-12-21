package outbox

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
)

// prefixUpperBound returns the smallest exclusive upper bound strictly greater
// than every key starting with prefix, or nil if prefix is empty or all 0xFF
// (in which case pebblepool.NewIter clamps to the partition incarnation bound).
func prefixUpperBound(prefix []byte) []byte {
	for i := len(prefix) - 1; i >= 0; i-- {
		if prefix[i] < 0xFF {
			upper := make([]byte, i+1)
			copy(upper, prefix[:i+1])
			upper[i]++
			return upper
		}
	}
	return nil
}

type pebbleReader struct {
	h *pebblepool.PartitionHandle
}

// NewPebbleReader adapts *pebblepool.PartitionHandle to PartitionReader using
// GetInto and strictly bounded NewIter scans. Reads observe committed DB state
// (non-RYOW); wrap with NewOverlay for multi-op intra-batch RYOW visibility.
func NewPebbleReader(h *pebblepool.PartitionHandle) PartitionReader {
	return &pebbleReader{h: h}
}

func (r *pebbleReader) Get(logicalKey []byte) ([]byte, bool, error) {
	if r == nil || r.h == nil {
		return nil, false, fmt.Errorf("%w: nil pebble partition handle", ErrInvalidIntent)
	}
	val, found, err := r.h.GetInto(nil, logicalKey)
	if err != nil || !found {
		return nil, false, err
	}
	return val, true, nil
}

func (r *pebbleReader) ScanPrefix(prefix []byte, fn func(key, val []byte) error) error {
	return r.ScanRange(prefix, prefixUpperBound(prefix), fn)
}

func (r *pebbleReader) ScanRange(start, end []byte, fn func(key, val []byte) error) error {
	if r == nil || r.h == nil {
		return fmt.Errorf("%w: nil pebble partition handle", ErrInvalidIntent)
	}
	if fn == nil {
		return fmt.Errorf("%w: nil scan callback", ErrInvalidIntent)
	}
	if end != nil && bytes.Compare(start, end) >= 0 {
		return nil
	}
	it, err := r.h.NewIter(start, end)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = it.Close()
		}
	}()

	for ok := it.First(); ok; ok = it.Next() {
		val, vErr := it.ValueAndErr()
		if vErr != nil {
			return vErr
		}
		if cbErr := fn(it.LogicalKey(), val); cbErr != nil {
			closed = true
			cErr := it.Close()
			if errors.Is(cbErr, ErrStopScan) && cErr != nil {
				return cErr
			}
			return cbErr
		}
	}
	iErr := it.Error()
	closed = true
	cErr := it.Close()
	if iErr != nil {
		return iErr
	}
	return cErr
}

func (r *pebbleReader) ScanKeys(start, end []byte, fn func(key []byte) error) error {
	if r == nil || r.h == nil {
		return fmt.Errorf("%w: nil pebble partition handle", ErrInvalidIntent)
	}
	if fn == nil {
		return fmt.Errorf("%w: nil scan callback", ErrInvalidIntent)
	}
	if end != nil && bytes.Compare(start, end) >= 0 {
		return nil
	}
	it, err := r.h.NewIter(start, end)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = it.Close()
		}
	}()

	for ok := it.First(); ok; ok = it.Next() {
		if cbErr := fn(it.LogicalKey()); cbErr != nil {
			closed = true
			cErr := it.Close()
			if errors.Is(cbErr, ErrStopScan) && cErr != nil {
				return cErr
			}
			return cbErr
		}
	}
	iErr := it.Error()
	closed = true
	cErr := it.Close()
	if iErr != nil {
		return iErr
	}
	return cErr
}

type memReader struct {
	h *pebblepool.MemPartitionHandle
}

// NewMemReader adapts *pebblepool.MemPartitionHandle to PartitionReader using
// GetInto and strictly bounded NewIter scans. Reads observe committed DB state
// (non-RYOW); wrap with NewOverlay for multi-op intra-batch RYOW visibility.
func NewMemReader(h *pebblepool.MemPartitionHandle) PartitionReader {
	return &memReader{h: h}
}

func (r *memReader) Get(logicalKey []byte) ([]byte, bool, error) {
	if r == nil || r.h == nil {
		return nil, false, fmt.Errorf("%w: nil mem partition handle", ErrInvalidIntent)
	}
	val, found, err := r.h.GetInto(nil, logicalKey)
	if err != nil || !found {
		return nil, false, err
	}
	return val, true, nil
}

func (r *memReader) ScanPrefix(prefix []byte, fn func(key, val []byte) error) error {
	return r.ScanRange(prefix, prefixUpperBound(prefix), fn)
}

func (r *memReader) ScanRange(start, end []byte, fn func(key, val []byte) error) error {
	if r == nil || r.h == nil {
		return fmt.Errorf("%w: nil mem partition handle", ErrInvalidIntent)
	}
	if fn == nil {
		return fmt.Errorf("%w: nil scan callback", ErrInvalidIntent)
	}
	if end != nil && bytes.Compare(start, end) >= 0 {
		return nil
	}
	it, err := r.h.NewIter(start, end)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = it.Close()
		}
	}()

	for ok := it.First(); ok; ok = it.Next() {
		if cbErr := fn(it.LogicalKey(), it.Value()); cbErr != nil {
			closed = true
			cErr := it.Close()
			if errors.Is(cbErr, ErrStopScan) && cErr != nil {
				return cErr
			}
			return cbErr
		}
	}
	iErr := it.Error()
	closed = true
	cErr := it.Close()
	if iErr != nil {
		return iErr
	}
	return cErr
}

func (r *memReader) ScanKeys(start, end []byte, fn func(key []byte) error) error {
	if r == nil || r.h == nil {
		return fmt.Errorf("%w: nil mem partition handle", ErrInvalidIntent)
	}
	if fn == nil {
		return fmt.Errorf("%w: nil scan callback", ErrInvalidIntent)
	}
	if end != nil && bytes.Compare(start, end) >= 0 {
		return nil
	}
	it, err := r.h.NewIter(start, end)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = it.Close()
		}
	}()

	for ok := it.First(); ok; ok = it.Next() {
		if cbErr := fn(it.LogicalKey()); cbErr != nil {
			closed = true
			cErr := it.Close()
			if errors.Is(cbErr, ErrStopScan) && cErr != nil {
				return cErr
			}
			return cbErr
		}
	}
	iErr := it.Error()
	closed = true
	cErr := it.Close()
	if iErr != nil {
		return iErr
	}
	return cErr
}

// NewPebbleWriter adapts *pebblepool.PartitionWriter to BatchWriter.
func NewPebbleWriter(w *pebblepool.PartitionWriter) BatchWriter {
	if w == nil {
		return nil
	}
	return w
}

// NewMemWriter adapts *pebblepool.MemPartitionWriter to BatchWriter.
func NewMemWriter(w *pebblepool.MemPartitionWriter) BatchWriter {
	if w == nil {
		return nil
	}
	return w
}
