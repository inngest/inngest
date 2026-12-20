package engine

import (
	"hash/maphash"
	"maps"
)

// a delete can copy at most this many live entries from one map.
// keep small maps for repeated enqueue and claim cycles on the same queue.
const maxShrinkCopy = 512

func shouldShrink(live, peak int) bool {
	return peak > 8 && live <= maxShrinkCopy && live <= peak/4
}

// drainMap splits full buckets so a delete never scans the entire tracker
// or pointer registry under its lock.  the caller owns the lock.
type drainMap[K comparable, V any] struct {
	entries map[K]V
	buckets []drainMap[K, V]
	count   int
	peak    int
}

const (
	drainBits   = 2
	drainFanout = 1 << drainBits
)

var drainSeed = maphash.MakeSeed()

func (m *drainMap[K, V]) child(hash uint64) *drainMap[K, V] {
	return &m.buckets[hash&(drainFanout-1)]
}

func (m *drainMap[K, V]) get(key K) (V, bool) {
	if m.buckets != nil {
		hash := maphash.Comparable(drainSeed, key)
		for m.buckets != nil {
			m = m.child(hash)
			hash >>= drainBits
		}
	}
	v, ok := m.entries[key]
	return v, ok
}

func (m *drainMap[K, V]) put(key K, value V) {
	if m.buckets == nil && m.count < maxShrinkCopy {
		m.putLeaf(key, value)
		return
	}
	m.insert(key, value, maphash.Comparable(drainSeed, key), 0)
}

func (m *drainMap[K, V]) insert(key K, value V, hash uint64, shift uint) int {
	if m.buckets == nil {
		// keys with identical hashes share a leaf after all bits are used.
		if m.count < maxShrinkCopy || shift >= 64 {
			return m.putLeaf(key, value)
		}
		if _, exists := m.entries[key]; exists {
			m.entries[key] = value
			return 0
		}
		m.buckets = make([]drainMap[K, V], drainFanout)
		for i := range m.buckets {
			m.buckets[i].entries = make(map[K]V, maxShrinkCopy/drainFanout)
		}
		for k, v := range m.entries {
			m.child(maphash.Comparable(drainSeed, k)>>shift).putLeaf(k, v)
		}
		m.entries = nil
		m.peak = 0
	}
	added := m.child(hash).insert(key, value, hash>>drainBits, shift+drainBits)
	m.count += added
	return added
}

func (m *drainMap[K, V]) putLeaf(key K, value V) int {
	if m.entries == nil {
		m.entries = make(map[K]V)
	}
	before := m.count
	m.entries[key] = value
	m.count = len(m.entries)
	m.peak = max(m.peak, m.count)
	return m.count - before
}

func (m *drainMap[K, V]) remove(key K) {
	var hash uint64
	if m.buckets != nil {
		hash = maphash.Comparable(drainSeed, key)
	}
	m.erase(key, hash)
}

func (m *drainMap[K, V]) erase(key K, hash uint64) bool {
	if m.buckets != nil {
		child := m.child(hash)
		if !child.erase(key, hash>>drainBits) {
			return false
		}
		m.count--
		// merge at a quarter of the split size so repeated inserts and
		// deletes near the limit do not rebuild the same maps.
		if m.count <= maxShrinkCopy/4 {
			if child.count == m.count {
				*m = *child
				return true
			}
			// children merge first.  each child now holds only a leaf.
			m.entries = make(map[K]V, m.count)
			for i := range m.buckets {
				maps.Copy(m.entries, m.buckets[i].entries)
			}
			m.buckets = nil
			m.peak = m.count
		}
		return true
	}
	delete(m.entries, key)
	if len(m.entries) == m.count {
		return false
	}
	m.count--
	if m.count == 0 {
		*m = drainMap[K, V]{}
	} else if shouldShrink(m.count, m.peak) {
		next := make(map[K]V, m.count)
		maps.Copy(next, m.entries)
		m.entries = next
		m.peak = m.count
	}
	return true
}

func (m *drainMap[K, V]) keys() []K {
	return m.appendKeys(make([]K, 0, m.count))
}

func (m *drainMap[K, V]) appendKeys(out []K) []K {
	for k := range m.entries {
		out = append(out, k)
	}
	for i := range m.buckets {
		out = m.buckets[i].appendKeys(out)
	}
	return out
}
