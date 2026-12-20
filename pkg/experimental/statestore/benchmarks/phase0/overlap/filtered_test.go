package main

import (
	"github.com/cockroachdb/pebble/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/benchmarks/phase0/hybrid/point"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestPointFilterInvalidation(t *testing.T) {
	dir := t.TempDir()
	db := open(dir)
	p := point.Initial(1000)
	build(dir, db, &tracker{}, 1000, 1, false)
	f := point.NewFilter(p.Capacity)
	for i := range p.Capacity {
		f.Add(item(i))
	}
	saveFilter(dir, db, p, f)
	check(db.Close())
	db = open(dir)
	defer db.Close()
	got := loadFilter(dir, db, p.Capacity)
	require.NotNil(t, got)
	for i := range p.Capacity {
		require.True(t, got.MayContain(item(i)))
	}
	require.Nil(t, loadFilter(dir, db, p.Capacity+1))
	check(db.Delete(bloomKey, pebble.NoSync))
	check(db.Flush())
	require.Nil(t, loadFilter(dir, db, p.Capacity))
}
