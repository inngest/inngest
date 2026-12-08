// Package kvclient provides the string-key stores used by the queue adapter.
package kvclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// ErrKVConflict reports a failed expected-version check on Put or Delete.
var ErrKVConflict = errors.New("ssqueue: kv version conflict")

// KVEntry is the live value and version returned by Get.
type KVEntry struct {
	Value       []byte
	Version     uint64
	ExpiresAtMS int64 // 0 means no expiry
}

type memKVRecord struct {
	Value       []byte `json:"v"`
	Version     uint64 `json:"ver"`
	ExpiresAtMS int64  `json:"exp,omitempty"`
}

// MemKV stores key-value pairs in memory.  when opened with a directory, it
// writes the current values to kv.json on Close so they survive a restart.
type MemKV struct {
	mu       sync.Mutex
	clk      sys.Clock
	filePath string
	nextVer  uint64
	entries  map[string]memKVRecord
}

// NewMemKV creates an empty key-value store in memory.
func NewMemKV(clk sys.Clock) *MemKV {
	if clk == nil {
		clk = sys.NewRealClock()
	}
	return &MemKV{
		clk:     clk,
		entries: make(map[string]memKVRecord),
	}
}

// OpenFileMemKV reads the saved keys from kv.json in dir.  an empty dir uses
// memory only.
func OpenFileMemKV(dir string, clk sys.Clock) (*MemKV, error) {
	kv := NewMemKV(clk)
	if dir == "" {
		return kv, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("ssqueue: mkdir kv dir: %w", err)
	}
	kv.filePath = filepath.Join(dir, "kv.json")
	raw, err := os.ReadFile(kv.filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return kv, nil
		}
		return nil, fmt.Errorf("ssqueue: read kv snapshot: %w", err)
	}
	if len(raw) == 0 {
		return kv, nil
	}
	var snap struct {
		NextVer uint64                 `json:"next_ver"`
		Entries map[string]memKVRecord `json:"entries"`
	}
	if err := json.Unmarshal(raw, &snap); err != nil {
		return nil, fmt.Errorf("ssqueue: decode kv snapshot: %w", err)
	}
	kv.nextVer = snap.NextVer
	if snap.Entries != nil {
		kv.entries = snap.Entries
	}
	return kv, nil
}

func (m *MemKV) isExpiredLocked(rec memKVRecord, nowMS int64) bool {
	return rec.ExpiresAtMS > 0 && rec.ExpiresAtMS <= nowMS
}

func (m *MemKV) Get(_ context.Context, key string) (KVEntry, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.entries[key]
	if !ok {
		return KVEntry{}, false, nil
	}
	if m.isExpiredLocked(rec, m.clk.NowMS()) {
		delete(m.entries, key)
		return KVEntry{}, false, nil
	}
	cp := make([]byte, len(rec.Value))
	copy(cp, rec.Value)
	return KVEntry{
		Value:       cp,
		Version:     rec.Version,
		ExpiresAtMS: rec.ExpiresAtMS,
	}, true, nil
}

func (m *MemKV) Put(_ context.Context, key string, value []byte, ttl time.Duration, expectedVersion int64) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	nowMS := m.clk.NowMS()
	cur, exists := m.entries[key]
	if exists && m.isExpiredLocked(cur, nowMS) {
		delete(m.entries, key)
		exists = false
	}

	if expectedVersion == 0 && exists {
		return 0, ErrKVConflict
	}
	if expectedVersion > 0 && (!exists || cur.Version != uint64(expectedVersion)) {
		return 0, ErrKVConflict
	}

	m.nextVer++
	var expMS int64
	if ttl > 0 {
		expMS = nowMS + ttl.Milliseconds()
		if expMS <= nowMS {
			expMS = nowMS + 1
		}
	}
	cp := make([]byte, len(value))
	copy(cp, value)
	m.entries[key] = memKVRecord{
		Value:       cp,
		Version:     m.nextVer,
		ExpiresAtMS: expMS,
	}
	return m.nextVer, nil
}

func (m *MemKV) Delete(_ context.Context, key string, expectedVersion int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	nowMS := m.clk.NowMS()
	cur, exists := m.entries[key]
	if exists && m.isExpiredLocked(cur, nowMS) {
		delete(m.entries, key)
		exists = false
	}
	if expectedVersion == 0 && exists {
		return ErrKVConflict
	}
	if expectedVersion > 0 && (!exists || cur.Version != uint64(expectedVersion)) {
		return ErrKVConflict
	}
	delete(m.entries, key)
	return nil
}

func (m *MemKV) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.filePath == "" {
		return nil
	}
	nowMS := m.clk.NowMS()
	live := make(map[string]memKVRecord, len(m.entries))
	for k, v := range m.entries {
		if !m.isExpiredLocked(v, nowMS) {
			live[k] = v
		}
	}
	raw, err := json.Marshal(struct {
		NextVer uint64                 `json:"next_ver"`
		Entries map[string]memKVRecord `json:"entries"`
	}{
		NextVer: m.nextVer,
		Entries: live,
	})
	if err != nil {
		return err
	}
	tmp := m.filePath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, m.filePath)
}
