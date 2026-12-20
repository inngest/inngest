package idem_test

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine/kvpebble"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

const tenant = "00000000-0000-0000-0000-000000000001"

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type index struct {
	sync.Mutex
	keys map[string]ulid.ULID
}

type group struct {
	run   *engine.Engine
	idem  *cluster.IdemStore
	kv    *cluster.KVShard
	local [256]index
}

func openGroups(t *testing.T, mode string, k int) ([]*group, []*wal.NodeWALCoordinator) {
	clock := sys.NewRealClock()
	coords := make([]*wal.NodeWALCoordinator, k)
	for i := range coords {
		fs, err := sys.NewOSFileStore(t.TempDir())
		must(t, err)
		w, err := wal.Open(fs, wal.WithPerShardLSN(true), wal.WithClock(clock), wal.WithWALDelay(time.Millisecond))
		must(t, err)
		c := wal.NewNodeWALCoordinator(w, clock)
		coords[i] = c
		t.Cleanup(func() { must(t, c.Close()) })
	}
	groups := make([]*group, 4)
	for i := range groups {
		id := uint32(i + 1)
		g := &group{}
		groups[i] = g
		c := coords[i%k]
		run, err := engine.New(engine.WithSharedWAL(c), engine.WithShardID(id), engine.WithClock(clock), engine.WithArenaBytes(64<<20), engine.WithMaxRuns(32768), engine.WithKeyTTL(time.Hour))
		must(t, err)
		g.run = run
		t.Cleanup(func() { must(t, run.Close()) })
		_, err = run.AppendTermBarrier(1)
		must(t, err)
		other := coords[(i+1)%k]
		switch mode {
		case "idem":
			g.idem, err = cluster.NewIdemStore(cluster.IdemStoreConfig{ShardID: id + 4, Clock: clock, WALCoord: other, PebbleDir: t.TempDir(), DefaultTTL: time.Hour})
			must(t, err)
			t.Cleanup(func() { must(t, g.idem.Close()) })
			_, err = g.idem.AppendTermBarrier(1)
			must(t, err)
		case "kv":
			b, err := cluster.NewPebbleKVSnapshotter(kvpebble.Options{Dir: t.TempDir()})
			must(t, err)
			g.kv, err = cluster.OpenKVShard(cluster.KVShardConfig{ShardID: id + 4, Clock: clock, WALCoord: other, Backend: b, OverlayBytes: 64 << 20})
			must(t, err)
			t.Cleanup(func() { must(t, g.kv.Close()) })
			_, err = g.kv.AppendTermBarrier(1)
			must(t, err)
		case "colocated":
			for j := range g.local {
				g.local[j].keys = make(map[string]ulid.ULID)
			}
		default:
			t.Fatalf("unknown mode %s", mode)
		}
	}
	return groups, coords
}

// the run WAL stores the global key and expiry.  this prototype indexes live creates only.
// deletes, restarts and expired keys need a durable owner index before rollout.
func (g *group) create(ctx context.Context, key string, id ulid.ULID, payload []byte) (ulid.ULID, error) {
	var local *index
	switch {
	case g.idem != nil:
		owner, _, err := g.idem.Claim(ctx, tenant, key, id, time.Hour)
		if err != nil {
			return id, err
		}
		id = owner
	case g.kv != nil:
		k, err := kvstore.NewKey([32]byte{1}, kvstore.KindValue, "idem", key)
		if err != nil {
			return id, err
		}
		var zero uint64
		_, err = g.kv.Table().Set(ctx, kvstore.SetReq{Key: k, Expected: &zero, Value: id[:], TTL: time.Hour})
		if errors.Is(err, kvstore.ErrConflict) {
			_, v, readErr := g.kv.Table().Get(ctx, k, nil)
			if readErr != nil {
				return id, readErr
			}
			if len(v) != len(id) {
				return id, fmt.Errorf("bad owner length %d", len(v))
			}
			copy(id[:], v)
		} else if err != nil {
			return id, err
		}
	default:
		local = &g.local[xxhash.Sum64String(key)%uint64(len(g.local))]
		local.Lock()
		defer local.Unlock()
		if owner, ok := local.keys[key]; ok {
			id = owner
		}
	}
	_, err := g.run.CreateRecord(ctx, record.CreateRecordReq{
		ID: id, Meta: record.RecordMeta{ID: id, Body: []byte("{}"), AuxVersion: 2}, Events: [][]byte{payload},
		Keys: record.RecordKeys{GlobalKey: &record.GlobalKeyRef{Namespace: tenant, Key: key}},
	})
	if err == nil && local != nil {
		local.keys[key] = id
	}
	return id, err
}

type counts struct{ records, batches int64 }

func walCounts(coords []*wal.NodeWALCoordinator) counts {
	var c counts
	for _, coord := range coords {
		s := coord.WAL().Stats()
		c.records += s.RecordsWritten
		c.batches += s.BatchesWritten
	}
	return c
}

func TestCreate(t *testing.T) {
	n, k := 256, 1
	for name, dst := range map[string]*int{"CREATES": &n, "STRIPES": &k} {
		if s := os.Getenv(name); s != "" {
			v, err := strconv.Atoi(s)
			must(t, err)
			*dst = v
		}
	}
	if n < 4 || n > 32768 || n%4 != 0 || !(k == 1 || k == 2 || k == 4) {
		t.Fatal("use CREATES divisible by 4 in [4,32768] and STRIPES in [1,2,4]")
	}
	for _, mode := range []string{"idem", "kv", "colocated"} {
		t.Run(mode, func(t *testing.T) {
			groups, coords := openGroups(t, mode, k)
			before := walCounts(coords)
			body := make([]byte, 1024)
			lat := make([]time.Duration, n)
			var wg sync.WaitGroup
			begin := time.Now()
			const workers = 64
			for worker := 0; worker < workers; worker++ {
				wg.Go(func() {
					for i := worker; i < n; i += workers {
						id := ulid.MustNew(1800000000000, nil)
						binary.BigEndian.PutUint64(id[8:], uint64(i+1))
						key := fmt.Sprintf("create-%09d", i)
						g := groups[(xxhash.Sum64String(key)>>32)%uint64(len(groups))]
						start := time.Now()
						got, err := g.create(t.Context(), key, id, body)
						lat[i] = time.Since(start)
						if err != nil || got != id {
							t.Errorf("create %d got %v err %v", i, got, err)
							return
						}
						if (i/4+i%4)%4 == 0 {
							retry := id
							retry[6] = 1
							winner, err := g.create(t.Context(), key, retry, body)
							if !errors.Is(err, record.ErrAlreadyExists) || winner != id {
								t.Errorf("duplicate %d owner %v err %v", i, winner, err)
								return
							}
						}
					}
				})
			}
			wg.Wait()
			if t.Failed() {
				return
			}
			d := time.Since(begin)
			after := walCounts(coords)
			records, batches := after.records-before.records, after.batches-before.batches
			expected := int64(n) * 2
			if mode == "colocated" {
				expected = int64(n)
			}
			if records != expected || batches <= 0 {
				t.Fatalf("expected %d WAL records, got %d in %d batches", expected, records, batches)
			}
			t.Logf("wal_records=%d wal_batches=%d records_per_batch=%.2f", records, batches, float64(records)/float64(batches))
			slices.Sort(lat)
			t.Logf("mode=%s stripes=%d creates=%d dup_ok=%d creates_s=%.1f create_p50_ms=%.3f create_p99_ms=%.3f", mode, k, n, n/4, float64(n)/d.Seconds(), float64(lat[(n-1)/2])/1e6, float64(lat[(n*99-1)/100])/1e6)
		})
	}
}

func TestCompetingCreates(t *testing.T) {
	for _, mode := range []string{"idem", "kv", "colocated"} {
		t.Run(mode, func(t *testing.T) {
			groups, _ := openGroups(t, mode, 1)
			g := groups[0]
			const n = 16
			var owners [n]ulid.ULID
			var errs [n]error
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := range n {
				wg.Go(func() {
					<-start
					id := ulid.MustNew(1800000000000, nil)
					id[15] = byte(i + 1)
					owners[i], errs[i] = g.create(t.Context(), "conflict", id, []byte("event"))
				})
			}
			close(start)
			wg.Wait()
			created := 0
			for i, err := range errs {
				if owners[i] != owners[0] {
					t.Fatalf("split ownership %v", owners)
				}
				if err == nil {
					created++
				} else if !errors.Is(err, record.ErrAlreadyExists) {
					t.Fatal(err)
				}
			}
			if created != 1 {
				t.Fatalf("got %d creates", created)
			}
		})
	}
}
