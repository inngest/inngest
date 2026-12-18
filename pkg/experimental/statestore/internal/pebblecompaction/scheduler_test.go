package pebblecompaction

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCompactionLimitAcrossDBs(t *testing.T) {
	const count, limit = 27, 4
	s := New(limit, 0)
	cache := pebble.NewCache(32 << 20)
	t.Cleanup(cache.Unref)
	release := make(chan struct{})
	var active atomic.Int32
	var dbs []*pebble.DB
	for i := range count {
		db, err := s.Open(fmt.Sprint(i), &pebble.Options{
			FS:                          vfs.NewMem(),
			Cache:                       cache,
			DisableWAL:                  true,
			DisableAutomaticCompactions: true,
			EventListener: &pebble.EventListener{
				CompactionBegin: func(pebble.CompactionInfo) {
					if n := active.Add(1); n > limit {
						t.Errorf("%d active compactions exceed the limit of %d", n, limit)
					}
					<-release
				},
				CompactionEnd: func(pebble.CompactionInfo) { active.Add(-1) },
			},
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		require.NoError(t, db.Set([]byte("key"), []byte("value"), pebble.NoSync))
		require.NoError(t, db.Flush())
		dbs = append(dbs, db)
	}

	var wg sync.WaitGroup
	for _, db := range dbs {
		wg.Go(func() {
			if err := db.Compact(t.Context(), []byte("a"), []byte("z"), false); err != nil {
				t.Error(err)
			}
		})
	}
	assert.Eventually(t, func() bool {
		return active.Load() == limit && s.Stats() == (Stats{
			RegisteredDBs: count, Limit: limit, InUse: limit, WaitingDBs: count - limit,
		})
	}, 5*time.Second, time.Millisecond)
	close(release)
	wg.Wait()
	require.Zero(t, active.Load())
}

type testDB struct {
	allowed  int
	schedule func(pebble.CompactionGrantHandle) bool
}

func (db *testDB) GetAllowedWithoutPermission() int { return db.allowed }
func (db *testDB) GetWaitingCompaction() (bool, pebble.WaitingCompaction) {
	return true, pebble.WaitingCompaction{}
}
func (db *testDB) Schedule(h pebble.CompactionGrantHandle) bool { return db.schedule(h) }

func TestCompactionRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(2, 0)
		var grants []pebble.CompactionGrantHandle
		db := &testDB{allowed: 1, schedule: func(h pebble.CompactionGrantHandle) bool {
			grants = append(grants, h)
			return true
		}}
		r := &registration{node: s}
		r.Register(2, db)
		ok, first := r.TrySchedule()
		require.True(t, ok)
		ok, _ = r.TrySchedule()
		require.False(t, ok)
		require.Zero(t, s.Stats().WaitingDBs)
		db.allowed = 2
		r.UpdateGetAllowedWithoutPermission()
		synctest.Wait()
		require.Len(t, grants, 1)
		first.Done()
		synctest.Wait()
		require.Len(t, grants, 2)
		r.Unregister()
		for _, h := range grants {
			h.Done()
		}
		require.Zero(t, s.running)
		require.Empty(t, s.waiting)
	})
}

func TestUnregisterWaitsForSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(1, 0)
		first := &registration{node: s}
		first.Register(2, &testDB{allowed: 1})
		ok, h := first.TrySchedule()
		require.True(t, ok)
		release := make(chan struct{})
		second := &registration{node: s}
		second.Register(2, &testDB{allowed: 1, schedule: func(pebble.CompactionGrantHandle) bool {
			<-release
			return false
		}})
		third := &registration{node: s}
		var granted bool
		third.Register(2, &testDB{allowed: 1, schedule: func(h pebble.CompactionGrantHandle) bool {
			if granted {
				return false
			}
			granted = true
			h.Done()
			return true
		}})
		for _, r := range []*registration{second, third} {
			ok, _ := r.TrySchedule()
			require.False(t, ok)
		}
		h.Done()
		synctest.Wait()
		closed := make(chan struct{})
		go func() {
			second.Unregister()
			close(closed)
		}()
		synctest.Wait()
		select {
		case <-closed:
			t.Fatal("Unregister returned during Schedule")
		default:
		}
		close(release)
		<-closed
		synctest.Wait()
		require.Zero(t, s.running)
		require.True(t, granted)
		third.Unregister()
		first.Unregister()
	})
}

func TestQueuedAutomaticCompactionSurvivesReopen(t *testing.T) {
	s := New(1, 0)
	busy := &registration{node: s}
	busy.Register(2, &testDB{allowed: 1})
	defer busy.Unregister()
	ok, grant := busy.TrySchedule()
	require.True(t, ok)
	opts := &pebble.Options{
		FS:                    vfs.NewMem(),
		DisableWAL:            true,
		L0CompactionThreshold: 2,
	}
	db, err := s.Open("shard", opts)
	require.NoError(t, err)
	for i := range 4 {
		require.NoError(t, db.Set([]byte("key"), []byte{byte(i)}, pebble.NoSync))
		require.NoError(t, db.Flush())
	}
	require.Eventually(t, func() bool { return s.Stats().WaitingDBs == 1 }, 5*time.Second, time.Millisecond)
	require.NoError(t, db.Close())
	require.Equal(t, Stats{RegisteredDBs: 1, Limit: 1, InUse: 1}, s.Stats())

	db, err = s.Open("shard", opts)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	require.Eventually(t, func() bool { return s.Stats().WaitingDBs == 1 }, 5*time.Second, time.Millisecond)
	grant.Done()
	require.Eventually(t, func() bool {
		return db.Metrics().Compact.Count > 0 && s.Stats().InUse == 0
	}, 5*time.Second, time.Millisecond)
}

type failOptionsFS struct{ vfs.FS }

func (fs failOptionsFS) Rename(oldname, newname string) error {
	if strings.HasPrefix(fs.PathBase(newname), "OPTIONS-") {
		return fmt.Errorf("cannot rename OPTIONS file")
	}
	return fs.FS.Rename(oldname, newname)
}

func TestOpenFailureDropsRegistration(t *testing.T) {
	s := New(1, 0)
	_, err := s.Open("shard", &pebble.Options{FS: failOptionsFS{vfs.NewMem()}, DisableWAL: true})
	require.ErrorContains(t, err, "cannot rename OPTIONS file")
	require.Equal(t, Stats{Limit: 1}, s.Stats())
}
