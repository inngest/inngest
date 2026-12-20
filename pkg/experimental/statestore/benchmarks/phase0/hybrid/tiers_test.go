package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/benchmarks/phase0/hybrid/point"
	"github.com/stretchr/testify/require"
)

func TestBloomInsertionReplay(t *testing.T) {
	dir := t.TempDir()
	c := catalog{Position: point.Initial(1024), Base: 1000}
	check(os.Mkdir(c.base(dir), 0700))
	build(c.base(dir), c.Base)
	publishCatalog(dir, c)
	path := filepath.Join(dir, "filter")
	f := point.NewFilter(c.Capacity)
	for i := range c.Base {
		f.Add(item(i))
	}
	f.Save(path, c.Position)
	var cost writes
	for wave := range 2 {
		batch := make(rows, 12)
		for j := range batch {
			i := c.Base + 12*wave + j
			k := item(i)
			copy(batch[j][:16], k[:])
			be.PutUint64(batch[j][16:], reference(i))
			f.Add(k)
		}
		insertRun(dir, &c, batch, &cost)
		if wave == 0 {
			f.Save(path, c.Position)
		}
	}
	// the merged file covers both the saved position and the newly inserted IDs.
	verify := func(state *tiered) {
		p := probe{buffer: make([]byte, 4*rowBytes)}
		for i := range c.Capacity {
			k := item(i)
			require.True(t, state.filter.MayContain(k))
			require.Equal(t, reference(i), state.exact(k, &p))
		}
	}
	state := openTiers(dir)
	require.NotNil(t, state.filter)
	require.Equal(t, 24*rowBytes, state.replayed)
	verify(state)
	state.close()
	point.Publish(path, []byte("bad"))
	state = openTiers(dir)
	require.Nil(t, state.filter)
	verify(state)
	state.rebuild()
	verify(state)
	state.close()
	compactBase(dir, c, &writes{})
	state = openTiers(dir)
	require.Nil(t, state.filter)
	verify(state)
	state.close()
}

func TestRunCoverage(t *testing.T) {
	dir := t.TempDir()
	c := catalog{Position: point.Initial(20), Base: 10}
	c.Through = 3
	c.Runs = []runFile{{First: 1, Last: 1, Count: 2}, {First: 3, Last: 3, Count: 2}}
	publishCatalog(dir, c)
	require.PanicsWithValue(t, "invalid run coverage", func() { readCatalog(dir) })
	c.Runs = c.Runs[:1]
	publishCatalog(dir, c)
	require.PanicsWithValue(t, "missing replay suffix", func() { readCatalog(dir) })
	point.Publish(filepath.Join(dir, "manifest"), []byte("truncated"))
	require.PanicsWithValue(t, "invalid manifest checksum", func() { readCatalog(dir) })
}
