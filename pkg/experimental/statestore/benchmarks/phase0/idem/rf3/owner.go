package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/oklog/ulid/v2"
)

const tenant = "00000000-0000-0000-0000-000000000001"
const idTime = 1700000000000
const maxGenerations = 8

type variant struct {
	mode, run string
	ttl       time.Duration
	guarded   bool
}
type owner struct {
	logical, physical ulid.ULID
	expires           int64
	deleted           bool
}

func id(key string, number int) ulid.ULID {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s/%d", key, number))
	v := ulid.ULID(sum[:16])
	_ = v.SetTime(idTime)
	return v
}

func (v variant) key(suffix string) string { return "p0-" + v.run + "-" + v.mode + "-" + suffix }

func ref(key string) record.GlobalKeyRef { return record.GlobalKeyRef{Namespace: tenant, Key: key} }

func kvkey(key string) (kvstore.Key, error) {
	return kvstore.NewKey([32]byte{1}, kvstore.KindValue, "idem", key)
}

// the physical ID makes concurrent creates for the same key collide on
// the run shard.  the winning caller's ID and key expiry survive in Meta.
func metadata(key string, o owner) []byte {
	b := make([]byte, 24+len(key))
	copy(b, o.logical[:])
	binary.LittleEndian.PutUint64(b[16:], uint64(o.expires))
	copy(b[24:], key)
	return b
}

func decode(key string, r record.RecordSections) (owner, error) {
	body := r.Meta.Body
	if len(body) < 24 || string(body[24:]) != key {
		return owner{}, fmt.Errorf("bad metadata for %s", key)
	}
	return owner{logical: ulid.ULID(body[:16]), physical: r.Meta.ID, expires: int64(binary.LittleEndian.Uint64(body[16:]))}, nil
}

func (v variant) kvClaim(ctx context.Context, c *cluster.Client, key string, candidate ulid.ULID) (owner, error) {
	k, err := kvkey(key)
	if err != nil {
		return owner{}, err
	}
	var absent uint64
	meta, err := c.KVSet(ctx, kvstore.SetReq{Key: k, Expected: &absent, Value: candidate[:], TTL: v.ttl})
	if errors.Is(err, kvstore.ErrConflict) {
		return readKV(ctx, c, k)
	}
	return owner{logical: candidate, physical: candidate, expires: meta.ExpiresAtMS}, err
}

func readKV(ctx context.Context, c *cluster.Client, k kvstore.Key) (owner, error) {
	meta, b, err := c.KVGet(ctx, k)
	if err != nil {
		return owner{}, err
	}
	if len(b) != 16 && len(b) != 17 {
		return owner{}, fmt.Errorf("bad KV claim length %d", len(b))
	}
	o := ulid.ULID(b[:16])
	return owner{logical: o, physical: o, expires: meta.ExpiresAtMS, deleted: len(b) == 17}, nil
}

func (v variant) create(ctx context.Context, c *cluster.Client, key string, candidate ulid.ULID, body []byte) (owner, bool, error) {
	o := owner{logical: candidate, physical: candidate, expires: time.Now().Add(v.ttl).UnixMilli()}
	var keys record.RecordKeys
	switch v.mode {
	case "dedicated":
		k := ref(key)
		keys.GlobalKey = &k
	case "kv":
		var err error
		o, err = v.kvClaim(ctx, c, key, candidate)
		if err != nil || o.deleted {
			return o, false, err
		}
	case "colocated":
	default:
		return owner{}, false, fmt.Errorf("unknown mode %q", v.mode)
	}
	for gen := range maxGenerations {
		if v.mode == "colocated" {
			o.physical = id(key, -1-gen)
			// the run engine can reclaim a physical tombstone while the
			// global key is still live.  only a fresh namespace with no
			// deletes can omit this lookup.
			if v.guarded {
				deleted, err := readMarker(ctx, c, key, o.physical)
				if err == nil {
					if deleted.expires <= time.Now().UnixMilli() {
						continue
					}
					return deleted, false, nil
				}
				if !errors.Is(err, record.ErrNotFound) {
					return owner{}, false, err
				}
			}
		}
		r, err := c.CreateRecord(ctx, record.CreateRecordReq{
			ID: o.physical, Meta: record.RecordMeta{ID: o.physical, Body: metadata(key, o), AuxVersion: 2},
			Events: [][]byte{body}, Keys: keys,
		})
		switch {
		case err == nil || errors.Is(err, record.ErrAlreadyExists):
			got, decErr := decode(key, r)
			if decErr != nil {
				return owner{}, false, decErr
			}
			if v.mode != "colocated" {
				got.logical = got.physical
			} else if err != nil && got.expires <= time.Now().UnixMilli() {
				continue
			}
			return got, err == nil, nil
		case errors.Is(err, record.ErrTombstoned):
			if v.mode != "colocated" {
				return owner{logical: r.TombstoneID, physical: r.TombstoneID, deleted: true}, false, nil
			}
			marker, err := readMarker(ctx, c, key, o.physical)
			if err != nil {
				return owner{}, false, err
			}
			if marker.expires <= time.Now().UnixMilli() {
				continue
			}
			return marker, false, nil
		default:
			return owner{}, false, err
		}
	}
	return owner{}, false, errors.New("generation limit reached")
}

func markerID(ctx context.Context, c *cluster.Client, run ulid.ULID) (ulid.ULID, error) {
	tbl := c.Table()
	if tbl == nil {
		var err error
		tbl, err = c.RefreshTable(ctx)
		if err != nil {
			return ulid.ULID{}, err
		}
	}
	target, _, ok := tbl.RouteRun(run)
	if !ok {
		return ulid.ULID{}, errors.New("run route missing")
	}
	for i := range 4096 {
		marker := id("deleted-"+run.String(), i)
		sr, _, ok := tbl.RouteRun(marker)
		if ok && sr.ShardID == target.ShardID {
			return marker, nil
		}
	}
	return ulid.ULID{}, errors.New("no same-shard marker ID")
}

func readMarker(ctx context.Context, c *cluster.Client, key string, physical ulid.ULID) (owner, error) {
	mid, err := markerID(ctx, c, physical)
	if err != nil {
		return owner{}, err
	}
	r, err := c.LoadSections(ctx, mid, record.SectionMeta)
	if err != nil {
		return owner{}, err
	}
	o, err := decode(key, r)
	o.physical = physical
	o.deleted = true
	return o, err
}

func (v variant) lookup(ctx context.Context, c *cluster.Client, key string) (owner, error) {
	switch v.mode {
	case "dedicated":
		r, err := c.LookupKey(ctx, ref(key), nil)
		if err != nil {
			return owner{}, err
		}
		if r.Status == record.TTLKeyNotFound {
			return owner{}, record.ErrNotFound
		}
		return owner{logical: r.Value, physical: r.Value, deleted: r.Status == record.TTLKeyTombstone}, nil
	case "kv":
		k, err := kvkey(key)
		if err != nil {
			return owner{}, err
		}
		return readKV(ctx, c, k)
	case "colocated":
		for gen := range maxGenerations {
			rid := id(key, -1-gen)
			r, err := c.LoadSections(ctx, rid, record.SectionMeta)
			var o owner
			if err == nil {
				o, err = decode(key, r)
			} else if errors.Is(err, record.ErrNotFound) || errors.Is(err, record.ErrTombstoned) {
				o, err = readMarker(ctx, c, key, rid)
			}
			if err != nil {
				return owner{}, err
			}
			if o.expires > time.Now().UnixMilli() {
				return o, nil
			}
		}
	}
	return owner{}, record.ErrNotFound
}

// a run tombstone contains only the physical ID.  save the owner before
// deleting the run so a fresh client can identify it after a restart.
func (v variant) remove(ctx context.Context, c *cluster.Client, key string, o owner) error {
	switch v.mode {
	case "colocated":
		mid, err := markerID(ctx, c, o.physical)
		if err != nil {
			return err
		}
		body := metadata(key, o)
		r, err := c.CreateRecord(ctx, record.CreateRecordReq{ID: mid, Meta: record.RecordMeta{ID: mid, Body: body, AuxVersion: 2}})
		if err != nil && !(errors.Is(err, record.ErrAlreadyExists) && bytes.Equal(r.Meta.Body, body)) {
			return err
		}
	case "kv":
		k, err := kvkey(key)
		if err != nil {
			return err
		}
		m, b, err := c.KVGet(ctx, k)
		if err != nil {
			return err
		}
		if bytes.Equal(b, o.logical[:]) {
			_, err = c.KVSet(ctx, kvstore.SetReq{Key: k, Value: append(o.logical[:], 1), Expected: &m.Version, ExpiresAtMS: m.ExpiresAtMS})
			if err != nil {
				return err
			}
		}
	}
	return c.DeleteRecord(ctx, record.DeleteRecordReq{ID: o.physical})
}
