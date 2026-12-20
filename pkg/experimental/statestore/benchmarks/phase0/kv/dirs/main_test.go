package main

import (
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

func TestCheckPage(t *testing.T) {
	dir, err := kvstore.DirRouteKey([32]byte{1}, kvstore.KindValue, "p0dirs", "d1")
	if err != nil {
		t.Fatal(err)
	}
	w := workload{config: config{dirs: 1, names: 3}, directories: []kvstore.Key{dir}, namesByIndex: []string{"a", "b", "c"}, versions: []uint64{3, 9, 7}}
	entry := func(i int) kvstore.Entry {
		return kvstore.Entry{Key: w.key(0, i), Meta: kvstore.Meta{Version: w.versions[i]}}
	}
	for _, reverse := range []bool{false, true} {
		start, last := 0, 2
		if reverse {
			start, last = last, start
		}
		req := kvstore.RangeReq{Limit: 2, Reverse: reverse}
		page := kvstore.RangeResp{Entries: []kvstore.Entry{entry(start), entry(1)}, HasMore: true, NextCursor: "b"}
		if err := w.checkPage(0, 0, req, page, true); err != nil {
			t.Fatal(err)
		}
		page.NextCursor = "a"
		if err := w.checkPage(0, 0, req, page, false); err == nil {
			t.Fatal("accepted wrong cursor")
		}
		page.NextCursor = "b"
		page.Entries[1] = page.Entries[0]
		if err := w.checkPage(0, 0, req, page, false); err == nil {
			t.Fatal("accepted duplicate key")
		}
		page.Entries = page.Entries[:1]
		if err := w.checkPage(0, 0, req, page, false); err == nil {
			t.Fatal("accepted incomplete page")
		}
		req.After = "b"
		page = kvstore.RangeResp{Entries: []kvstore.Entry{entry(last)}}
		if err := w.checkPage(0, 2, req, page, true); err != nil {
			t.Fatal(err)
		}
		page.Entries[0].Meta.Version--
		if err := w.checkPage(0, 2, req, page, true); err == nil {
			t.Fatal("accepted stale final version")
		}
		if err := w.checkPage(0, 2, req, page, false); err != nil {
			t.Fatalf("checked versions while writes were in flight: %v", err)
		}
	}
}
