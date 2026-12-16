package topk

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRecordZeroAllocs(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tr := NewTracker(TrackerOptions{Now: t0})

	// Pre-build a pool of events exceeding topKCapacity so we test both
	// steady-state updates and Space-Saving evictions with zero allocations.
	events := make([]Event, 128)
	for i := range events {
		events[i] = Event{
			FunctionID: fmt.Sprintf("fn-%03d", i),
			AppID:      fmt.Sprintf("app-%03d", i),
			Tenant:     fmt.Sprintf("tenant-%03d", i),
			Namespace:  "ns",
			Key:        fmt.Sprintf("key-%03d", i),
			ShardKind:  "kv",
			Op:         "kv_set",
			IsWrite:    i%2 == 0,
			IsError:    i%10 == 0,
			ErrReason:  "overlay_full",
			ReadBytes:  int64((i%4 + 1) * 512),
			WriteBytes: int64((i%4 + 1) * 4096),
		}
	}

	// Warm up the sketches to full capacity before measuring steady-state allocs.
	for _, ev := range events {
		tr.Record(t0, ev)
	}

	t.Run("steady_state_auto_hash", func(t *testing.T) {
		idx := 0
		allocs := testing.AllocsPerRun(500, func() {
			tr.Record(t0, events[idx%len(events)])
			idx++
		})
		require.Zero(t, allocs, "Tracker.Record must perform zero heap allocations")
	})

	t.Run("steady_state_precomputed_key_hash", func(t *testing.T) {
		ev := Event{
			Tenant:    "tenant-001",
			Namespace: "ns",
			Key:       "key-001",
			ShardKind: "kv",
			Op:        "kv_get",
			ReadBytes: 1024,
			KeyHash:   0xdeadbeefcafebabe,
		}
		allocs := testing.AllocsPerRun(500, func() {
			tr.Record(t0, ev)
		})
		require.Zero(t, allocs, "Tracker.Record with KeyHash must perform zero heap allocations")
	})

	t.Run("window_rotation_zero_alloc", func(t *testing.T) {
		now := t0
		ev := events[0]
		allocs := testing.AllocsPerRun(200, func() {
			now = now.Add(DefaultWindow)
			tr.Record(now, ev)
		})
		require.Zero(t, allocs, "Tracker.Record across window rotation must perform zero heap allocations")
	})

	t.Run("sampled_fast_path_zero_alloc", func(t *testing.T) {
		sampled := NewTracker(TrackerOptions{Now: t0, SampleRate: 16})
		ev := events[1]
		allocs := testing.AllocsPerRun(500, func() {
			sampled.Record(t0, ev)
		})
		require.Zero(t, allocs, "sampled Tracker.Record must perform zero heap allocations")
	})
}
