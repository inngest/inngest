package kvpebble

import (
	"bytes"
	"encoding/binary"
	"math"
	"math/rand/v2"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/stretchr/testify/require"
)

// batchRec is one Apply call of a test stream.
type batchRec struct {
	lsn  uint64
	muts []kvengine.Mutation
}

// streamGen makes a deterministic stream of Apply calls on a small set of
// keys, so that puts, meta writes, list item mutations and deletes meet on
// the same keys.
type streamGen struct {
	rng      *rand.Rand
	keys     []kvstore.Key
	live     map[kvstore.Key]kvstore.Meta
	listSeqs map[kvstore.Key]uint64
	listIDs  map[kvstore.Key]map[string]uint64
	lsn      uint64
	// maxValue is the largest value length the stream contains.
	maxValue int
}

func newStreamGen(seed uint64, maxValue int) *streamGen {
	return &streamGen{
		rng:      rand.New(rand.NewPCG(seed, 0x9e3779b97f4a7c15)),
		keys:     testKeys(),
		live:     make(map[kvstore.Key]kvstore.Meta),
		listSeqs: make(map[kvstore.Key]uint64),
		listIDs:  make(map[kvstore.Key]map[string]uint64),
		maxValue: maxValue,
	}
}

// testKeys returns keys with parts that are prefixes of other parts, with
// both kinds, and with the shortest and the longest parts.
func testKeys() []kvstore.Key {
	long := "abcdefghijklmnopqrstuvwxyz012345"
	parts := []string{"a", "ab", "abc", "b", "x_1", "N-9", long}
	var tenants [3][32]byte
	tenants[1][0] = 1
	for i := range tenants[2] {
		tenants[2][i] = 0xff
	}
	var keys []kvstore.Key
	for ti, tenant := range tenants {
		for _, kind := range []kvstore.Kind{kvstore.KindValue, kvstore.KindList} {
			for ni, ns := range parts {
				for mi, name := range parts {
					// keep about a quarter of the combinations.
					if (ti+ni*3+mi*5+int(kind))%4 != 0 {
						continue
					}
					k, err := kvstore.NewKey(tenant, kind, ns, name)
					if err != nil {
						panic(err)
					}
					keys = append(keys, k)
				}
			}
		}
	}
	return keys
}

func (g *streamGen) value() []byte {
	var n int
	switch p := g.rng.IntN(100); {
	case p < 10:
		n = 0
	case p < 70:
		n = 1 + g.rng.IntN(256)
	case p < 95:
		n = 1 + g.rng.IntN(8<<10)
	default:
		n = 1 + g.rng.IntN(g.maxValue)
	}
	return fillBytes(g.rng, n)
}

func (g *streamGen) listItemValue() []byte {
	var n int
	switch p := g.rng.IntN(100); {
	case p < 10:
		n = 0
	case p < 95:
		n = 1 + g.rng.IntN(128)
	default:
		// Exercise >16 KiB value separation on list items too.
		n = (16 << 10) + g.rng.IntN(max(1, g.maxValue-(16<<10)))
	}
	return fillBytes(g.rng, n)
}

func fillBytes(rng *rand.Rand, n int) []byte {
	b := make([]byte, n+8)
	for i := 0; i < n; i += 8 {
		binary.LittleEndian.PutUint64(b[i:], rng.Uint64())
	}
	return b[:n:n]
}

func (g *streamGen) next() batchRec {
	g.lsn += 1 + uint64(g.rng.IntN(3))
	rec := batchRec{
		lsn: g.lsn,
	}
	itemIDs := []string{"i0", "i1", "i2", "item_a", ""}
	for i, n := 0, 1+g.rng.IntN(6); i < n; i++ {
		k := g.keys[g.rng.IntN(len(g.keys))]
		prev, live := g.live[k]
		p := g.rng.IntN(100)
		if k.Kind == kvstore.KindList {
			ids := g.listIDs[k]
			switch {
			case p < 25:
				// Clear list items and header.
				delete(g.live, k)
				delete(g.listIDs, k)
				rec.muts = append(rec.muts,
					kvengine.Mutation{Op: kvengine.OpDeleteListItems, Key: k},
					kvengine.Mutation{Op: kvengine.OpDelete, Key: k},
				)
			case p < 35 && len(ids) > 0:
				// Delete one existing list item deterministically by smallest seq.
				var delID string
				var delSeq uint64
				for id, seq := range ids {
					if delSeq == 0 || seq < delSeq {
						delID, delSeq = id, seq
					}
				}
				delete(ids, delID)
				dm := kvengine.Mutation{
					Op:      kvengine.OpDeleteListItem,
					Key:     k,
					ItemSeq: delSeq,
				}
				dm.SetItemID(delID)
				rec.muts = append(rec.muts, dm)
				if len(ids) == 0 {
					delete(g.live, k)
					rec.muts = append(rec.muts, kvengine.Mutation{Op: kvengine.OpDelete, Key: k})
				} else {
					m := prev
					m.Version++
					m.Count = uint32(len(ids))
					g.live[k] = m
					rec.muts = append(rec.muts, kvengine.Mutation{Op: kvengine.OpSetMeta, Key: k, Meta: m})
				}
			default:
				// Push or overwrite a list item and update header meta.
				id := itemIDs[g.rng.IntN(len(itemIDs))]
				if ids == nil {
					ids = make(map[string]uint64)
					g.listIDs[k] = ids
				}
				seq, exists := ids[id]
				if id == "" || !exists {
					g.listSeqs[k]++
					seq = g.listSeqs[k]
					if id != "" {
						ids[id] = seq
					}
				}
				v := g.listItemValue()
				pm := kvengine.Mutation{
					Op:      kvengine.OpPutListItem,
					Key:     k,
					ItemSeq: seq,
					Value:   v,
				}
				pm.SetItemID(id)
				m := kvstore.Meta{
					Version: prev.Version + 1,
					Count:   uint32(len(ids)),
					Bytes:   prev.Bytes + uint64(len(v)),
					LastSeq: g.listSeqs[k],
				}
				if g.rng.IntN(2) == 0 {
					m.ExpiresAtMS = g.rng.Int64N(1 << 41)
				}
				g.live[k] = m
				rec.muts = append(rec.muts,
					pm,
					kvengine.Mutation{Op: kvengine.OpSetMeta, Key: k, Meta: m},
				)
			}
			continue
		}
		switch {
		case p < 20 && live:
			m := prev
			m.ExpiresAtMS = g.rng.Int64N(1 << 41)
			g.live[k] = m
			rec.muts = append(rec.muts, kvengine.Mutation{
				Op:   kvengine.OpSetMeta,
				Key:  k,
				Meta: m,
			})
		case p < 45:
			delete(g.live, k)
			rec.muts = append(rec.muts, kvengine.Mutation{
				Op:  kvengine.OpDelete,
				Key: k,
			})
		default:
			v := g.value()
			m := kvstore.Meta{
				Version:  prev.Version + 1,
				ValueLen: uint32(len(v)),
			}
			if g.rng.IntN(2) == 0 {
				m.ExpiresAtMS = g.rng.Int64N(1 << 41)
			}
			g.live[k] = m
			rec.muts = append(rec.muts, kvengine.Mutation{
				Op:    kvengine.OpPut,
				Key:   k,
				Meta:  m,
				Value: v,
			})
		}
	}
	return rec
}

func (g *streamGen) stream(n int) []batchRec {
	recs := make([]batchRec, n)
	for i := range recs {
		recs[i] = g.next()
	}
	return recs
}

// refAt returns the reference engine with every batch of recs up to lsn.
// the reference is the memory engine of package kvstore.
func refAt(t testing.TB, recs []batchRec, lsn uint64) *kvengine.MemEngine {
	t.Helper()
	ref := kvengine.NewMemEngine()
	for _, rec := range recs {
		if rec.lsn > lsn {
			break
		}
		require.NoError(t, ref.Apply(rec.muts, rec.lsn))
	}
	return ref
}

// scanAll reads every meta record of eng in pages of limit records.
func scanAll(t testing.TB, eng kvengine.Engine, limit int) map[kvstore.Key]kvstore.Meta {
	t.Helper()
	out := make(map[kvstore.Key]kvstore.Meta)
	var cursor []byte
	for {
		n := 0
		next, err := eng.ScanMeta(cursor, limit, func(k kvstore.Key, m kvstore.Meta) bool {
			_, dup := out[k]
			require.False(t, dup, "key %v read twice", k)
			out[k] = m
			n++
			return true
		})
		require.NoError(t, err)
		require.LessOrEqual(t, n, limit)
		if next == nil {
			return out
		}
		require.Positive(t, n, "a page with a cursor and no records")
		cursor = next
	}
}

// requireSameState fails when got and want differ in the applied LSN, in the
// meta, value, or list items of a key, or in the set of meta records a scan
// returns.
func requireSameState(t testing.TB, got, want kvengine.Engine, keys []kvstore.Key, scanLimit int) {
	t.Helper()
	require.Equal(t, want.AppliedLSN(), got.AppliedLSN(), "applied LSN")
	for _, k := range keys {
		wantMeta, wantOK, err := want.GetMeta(k)
		require.NoError(t, err)
		gotMeta, gotOK, err := got.GetMeta(k)
		require.NoError(t, err)
		require.Equal(t, wantOK, gotOK, "GetMeta found, key %s/%s", k.Namespace(), k.PartName())
		require.Equal(t, wantMeta, gotMeta, "GetMeta, key %s/%s", k.Namespace(), k.PartName())

		if k.Kind == kvstore.KindList {
			var wantItems, gotItems []kvstore.Item
			require.NoError(t, want.ScanListItems(k, 0, kvstore.NoMaxSeq, func(seq uint64, id string, val []byte) bool {
				wantItems = append(wantItems, kvstore.Item{ID: id, Seq: seq, Value: bytes.Clone(val)})
				return true
			}))
			require.NoError(t, got.ScanListItems(k, 0, kvstore.NoMaxSeq, func(seq uint64, id string, val []byte) bool {
				gotItems = append(gotItems, kvstore.Item{ID: id, Seq: seq, Value: bytes.Clone(val)})
				return true
			}))
			require.Len(t, gotItems, len(wantItems), "ScanListItems len, key %s/%s", k.Namespace(), k.PartName())
			for i := range wantItems {
				require.Equal(t, wantItems[i].Seq, gotItems[i].Seq)
				require.Equal(t, wantItems[i].ID, gotItems[i].ID)
				require.True(t, bytes.Equal(wantItems[i].Value, gotItems[i].Value),
					"list item %d value differs on %s/%s", i, k.Namespace(), k.PartName())
				if (i == 0 || i == len(wantItems)-1) && wantItems[i].ID != "" {
					wSeq, wLen, wOK, err := want.GetListItemSeq(k, wantItems[i].ID)
					require.NoError(t, err)
					gSeq, gLen, gOK, err := got.GetListItemSeq(k, wantItems[i].ID)
					require.NoError(t, err)
					require.Equal(t, wOK, gOK)
					require.Equal(t, wSeq, gSeq)
					require.Equal(t, wLen, gLen)
				}
			}
			if gotSnap, ok := got.(kvengine.ListMetaScanner); ok {
				if wantSnap, ok := want.(kvengine.ListMetaScanner); ok {
					var wantSnapItems, gotSnapItems []kvstore.Item
					wm, wFound, err := wantSnap.ScanListWithMeta(k, 0, kvstore.NoMaxSeq, nil, func(seq uint64, id string, val []byte) bool {
						wantSnapItems = append(wantSnapItems, kvstore.Item{ID: id, Seq: seq, Value: bytes.Clone(val)})
						return true
					})
					require.NoError(t, err)
					gm, gFound, err := gotSnap.ScanListWithMeta(k, 0, kvstore.NoMaxSeq, nil, func(seq uint64, id string, val []byte) bool {
						gotSnapItems = append(gotSnapItems, kvstore.Item{ID: id, Seq: seq, Value: bytes.Clone(val)})
						return true
					})
					require.NoError(t, err)
					require.Equal(t, wFound, gFound, "ScanListWithMeta found, key %s/%s", k.Namespace(), k.PartName())
					require.Equal(t, wm, gm, "ScanListWithMeta meta, key %s/%s", k.Namespace(), k.PartName())
					require.Equal(t, wantSnapItems, gotSnapItems, "ScanListWithMeta items, key %s/%s", k.Namespace(), k.PartName())
				}
			}
			continue
		}

		wantMeta, wantVal, wantOK, err := want.Get(k)
		require.NoError(t, err)
		gotMeta, gotVal, gotOK, err := got.Get(k)
		require.NoError(t, err)
		require.Equal(t, wantOK, gotOK, "Get found, key %s/%s", k.Namespace(), k.PartName())
		require.Equal(t, wantMeta, gotMeta, "Get meta, key %s/%s", k.Namespace(), k.PartName())
		if !bytes.Equal(wantVal.Bytes, gotVal.Bytes) {
			t.Fatalf("Get value differs, key %s/%s, want %d bytes, got %d bytes",
				k.Namespace(), k.PartName(), len(wantVal.Bytes), len(gotVal.Bytes))
		}
		wantVal.Release()
		gotVal.Release()
	}
	require.Equal(t, scanAll(t, want, math.MaxInt), scanAll(t, got, scanLimit), "ScanMeta")
}

// testCache returns a block cache that every engine of the test shares.
func testCache(t testing.TB) *pebble.Cache {
	t.Helper()
	c := pebble.NewCache(32 << 20)
	t.Cleanup(c.Unref)
	return c
}

func mustOpen(t testing.TB, opts Options) *Engine {
	t.Helper()
	e, err := Open(opts)
	require.NoError(t, err)
	return e
}

// memEngine opens an engine on a new in-memory file system.  the engine is
// closed at the end of the test.
func memEngine(t testing.TB, opts Options) *Engine {
	t.Helper()
	if opts.FS == nil {
		opts.FS = vfs.NewMem()
	}
	if opts.Dir == "" {
		opts.Dir = "shard"
	}
	if opts.Cache == nil {
		opts.Cache = testCache(t)
	}
	e := mustOpen(t, opts)
	t.Cleanup(func() {
		require.NoError(t, e.Close())
	})
	return e
}

func mustKey(t testing.TB, tenant byte, kind kvstore.Kind, ns, name string) kvstore.Key {
	t.Helper()
	var tn [32]byte
	tn[0] = tenant
	k, err := kvstore.NewKey(tn, kind, ns, name)
	require.NoError(t, err)
	return k
}

func put(k kvstore.Key, version uint64, value []byte) kvengine.Mutation {
	return kvengine.Mutation{
		Op:  kvengine.OpPut,
		Key: k,
		Meta: kvstore.Meta{
			Version:  version,
			ValueLen: uint32(len(value)),
		},
		Value: value,
	}
}
