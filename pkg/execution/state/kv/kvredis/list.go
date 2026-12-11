package kvredis

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/inngest/inngest/pkg/execution/state/kv"
	"github.com/redis/rueidis"
)

// a list is one redis hash with one field per item.  the field name is the
// item id.  the value is the arrival number of the item, then ':', then the
// item bytes.  three more fields contain the metadata.  an item id cannot
// contain '#', so it never equals a metadata field.
const (
	// listSuffix ends the redis key of every list.  a kv key part cannot
	// contain '/', so a list never shares a redis key with a value.
	listSuffix = "/list"

	// fieldSeq is the arrival number of the last item that was pushed.
	fieldSeq = "#seq"
	// fieldSize is the total byte length of the item values in the hash.
	fieldSize = "#size"
	// fieldExp is the unix millisecond expiry timestamp of the list, absent
	// when the list has no expiry.
	fieldExp = "#exp"
)

var _ kv.ListStore = (*Store)(nil)

// pushScript adds or replaces one item.  a new or emptied list seeds its
// arrival number from the greater of redis server time in microseconds and any
// tombstoned sequence + 1, and later items add 1.  ARGV[1] is the item id,
// ARGV[2] is the item bytes, ARGV[3] is the most items or 0 for no limit,
// ARGV[4] is the most value bytes or 0 for no limit, ARGV[5] is the ttl in
// milliseconds or 0 for none, ARGV[6] is '1' to overwrite an existing item or
// '0' to ignore duplicates, and ARGV[7] is the absolute expiry in unix
// milliseconds or empty for none.  it returns 1 when added or replaced, 0 when
// duplicate, and -1 when full.
var pushScript = rueidis.NewLuaScript(`
local function setExpiry(key, ttlArg, expArg)
	if expArg ~= '' then
		local expAt = tonumber(expArg)
		local t = redis.call('TIME')
		local nowMs = math.floor((tonumber(t[1]) * 1000000 + tonumber(t[2])) / 1000)
		if expAt > nowMs then
			local expStr = string.format('%.0f', expAt)
			redis.call('HSET', key, '` + fieldExp + `', expStr)
			redis.call('PEXPIREAT', key, expStr)
		else
			local seq = redis.call('HGET', key, '` + fieldSeq + `')
			redis.call('DEL', key)
			if seq then
				redis.call('HSET', key, '` + fieldSeq + `', seq)
				redis.call('PEXPIRE', key, '` + tombstoneTTLMs + `')
			end
		end
	elseif tonumber(ttlArg) > 0 then
		local ttl = tonumber(ttlArg)
		local t = redis.call('TIME')
		local nowMs = math.floor((tonumber(t[1]) * 1000000 + tonumber(t[2])) / 1000)
		local expStr = string.format('%.0f', nowMs + ttl)
		redis.call('HSET', key, '` + fieldExp + `', expStr)
		redis.call('PEXPIREAT', key, expStr)
	else
		redis.call('HDEL', key, '` + fieldExp + `')
		redis.call('PERSIST', key)
	end
end

local existing = redis.call('HGET', KEYS[1], ARGV[1])
local size = tonumber(redis.call('HGET', KEYS[1], '` + fieldSize + `') or '0')
local maxBytes = tonumber(ARGV[4])
if existing then
	if ARGV[6] ~= '1' then
		return 0
	end
	local sep = string.find(existing, ':', 1, true)
	local oldSeq = string.sub(existing, 1, sep - 1)
	local oldSize = #existing - sep
	local delta = #ARGV[2] - oldSize
	if maxBytes > 0 and size + delta > maxBytes then
		return -1
	end
	redis.call('HSET', KEYS[1], ARGV[1], oldSeq .. ':' .. ARGV[2])
	if delta ~= 0 then
		redis.call('HINCRBY', KEYS[1], '` + fieldSize + `', delta)
	end
	setExpiry(KEYS[1], ARGV[5], ARGV[7])
	return 1
end
local n = redis.call('HLEN', KEYS[1])
	- redis.call('HEXISTS', KEYS[1], '` + fieldSeq + `')
	- redis.call('HEXISTS', KEYS[1], '` + fieldSize + `')
	- redis.call('HEXISTS', KEYS[1], '` + fieldExp + `')
local maxItems = tonumber(ARGV[3])
if maxItems > 0 and n >= maxItems then
	return -1
end
if maxBytes > 0 and size + #ARGV[2] > maxBytes then
	return -1
end
local curSeq = tonumber(redis.call('HGET', KEYS[1], '` + fieldSeq + `') or '0')
local seq
if n == 0 then
	local t = redis.call('TIME')
	local nowUs = tonumber(t[1]) * 1000000 + tonumber(t[2])
	seq = curSeq + 1
	if nowUs > seq then
		seq = nowUs
	end
	if seq < 1 then
		seq = 1
	end
else
	seq = curSeq + 1
end
local seqStr = string.format('%.0f', seq)
redis.call('HSET', KEYS[1], '` + fieldSeq + `', seqStr, ARGV[1], seqStr .. ':' .. ARGV[2])
redis.call('HINCRBY', KEYS[1], '` + fieldSize + `', #ARGV[2])
setExpiry(KEYS[1], ARGV[5], ARGV[7])
return 1
`)

// removeScript removes items.  ARGV[1] is the ttl in milliseconds or 0 for
// none, ARGV[2] is the absolute expiry in unix milliseconds or empty for none,
// and every later argument is one item id.  it returns the number of items
// that were removed.  when the last item is removed, only the last arrival
// number is kept as a short-lived tombstone so a later push gets a strictly
// higher arrival number.
var removeScript = rueidis.NewLuaScript(`
local removed = 0
local freed = 0
for i = 3, #ARGV do
	local v = redis.call('HGET', KEYS[1], ARGV[i])
	if v then
		redis.call('HDEL', KEYS[1], ARGV[i])
		freed = freed + #v - string.find(v, ':', 1, true)
		removed = removed + 1
	end
end
if removed > 0 then
	local n = redis.call('HLEN', KEYS[1])
		- redis.call('HEXISTS', KEYS[1], '` + fieldSeq + `')
		- redis.call('HEXISTS', KEYS[1], '` + fieldSize + `')
		- redis.call('HEXISTS', KEYS[1], '` + fieldExp + `')
	if n <= 0 then
		redis.call('HDEL', KEYS[1], '` + fieldSize + `', '` + fieldExp + `')
		if redis.call('HEXISTS', KEYS[1], '` + fieldSeq + `') == 1 then
			redis.call('PEXPIRE', KEYS[1], '` + tombstoneTTLMs + `')
		else
			redis.call('DEL', KEYS[1])
		end
		return removed
	end
	redis.call('HINCRBY', KEYS[1], '` + fieldSize + `', -freed)
	if ARGV[2] ~= '' then
		local expAt = tonumber(ARGV[2])
		local t = redis.call('TIME')
		local nowMs = math.floor((tonumber(t[1]) * 1000000 + tonumber(t[2])) / 1000)
		if expAt > nowMs then
			local expStr = string.format('%.0f', expAt)
			redis.call('HSET', KEYS[1], '` + fieldExp + `', expStr)
			redis.call('PEXPIREAT', KEYS[1], expStr)
		else
			local seq = redis.call('HGET', KEYS[1], '` + fieldSeq + `')
			redis.call('DEL', KEYS[1])
			if seq then
				redis.call('HSET', KEYS[1], '` + fieldSeq + `', seq)
				redis.call('PEXPIRE', KEYS[1], '` + tombstoneTTLMs + `')
			end
		end
	elseif tonumber(ARGV[1]) > 0 then
		local ttl = tonumber(ARGV[1])
		local t = redis.call('TIME')
		local nowMs = math.floor((tonumber(t[1]) * 1000000 + tonumber(t[2])) / 1000)
		local expStr = string.format('%.0f', nowMs + ttl)
		redis.call('HSET', KEYS[1], '` + fieldExp + `', expStr)
		redis.call('PEXPIREAT', KEYS[1], expStr)
	else
		redis.call('HDEL', KEYS[1], '` + fieldExp + `')
		redis.call('PERSIST', KEYS[1])
	end
end
return removed
`)

// clearScript deletes all items and metadata of a list while keeping only its
// last arrival number as a short-lived tombstone so recreating the list gets a
// strictly higher arrival number.
var clearScript = rueidis.NewLuaScript(`
local seq = redis.call('HGET', KEYS[1], '` + fieldSeq + `')
if not seq then
	redis.call('DEL', KEYS[1])
	return 0
end
if redis.call('HLEN', KEYS[1]) == 1 then
	return 0
end
redis.call('DEL', KEYS[1])
redis.call('HSET', KEYS[1], '` + fieldSeq + `', seq)
redis.call('PEXPIRE', KEYS[1], '` + tombstoneTTLMs + `')
return 1
`)

// statScript returns {count, bytes, lastSeq, expiresAtMS} without reading item
// values.  a missing or empty (tombstoned) list returns {0, 0, 0, 0}.
var statScript = rueidis.NewLuaScript(`
if redis.call('EXISTS', KEYS[1]) == 0 then
	return {0, 0, 0, 0}
end
local n = redis.call('HLEN', KEYS[1])
	- redis.call('HEXISTS', KEYS[1], '` + fieldSeq + `')
	- redis.call('HEXISTS', KEYS[1], '` + fieldSize + `')
	- redis.call('HEXISTS', KEYS[1], '` + fieldExp + `')
if n <= 0 then
	return {0, 0, 0, 0}
end
local size = tonumber(redis.call('HGET', KEYS[1], '` + fieldSize + `') or '0')
local seq = tonumber(redis.call('HGET', KEYS[1], '` + fieldSeq + `') or '0')
local exp = tonumber(redis.call('HGET', KEYS[1], '` + fieldExp + `') or '0')
return {n, size, seq, exp}
`)

// Push adds one item to the end of a list.
func (s *Store) Push(ctx context.Context, k kv.Key, it kv.Item, opts ...kv.Option) (bool, error) {
	if err := k.Validate(); err != nil {
		return false, err
	}
	if err := kv.ValidateItemID(it.ID); err != nil {
		return false, err
	}
	o := kv.ApplyOptions(opts...)
	overwrite := "0"
	if o.Overwrite {
		overwrite = "1"
	}
	args := []string{
		it.ID,
		rueidis.BinaryString(it.Value),
		strconv.Itoa(o.MaxItems),
		strconv.FormatInt(o.MaxBytes, 10),
		strconv.FormatInt(o.TTL.Milliseconds(), 10),
		overwrite,
		expiresAtArg(o),
	}
	v, err := pushScript.Exec(ctx, s.rc, []string{s.listKey(k)}, args).AsInt64()
	if err != nil {
		return false, err
	}
	if v < 0 {
		return false, kv.ErrFull
	}
	return v > 0, nil
}

// Peek returns the first limit items of a list.  it reads the whole hash
// and sorts by arrival number, because a hash has no order.
func (s *Store) Peek(ctx context.Context, k kv.Key, limit int) ([]kv.Item, error) {
	return s.peek(ctx, k, 0, false, limit)
}

// PeekUpTo returns the first limit items of a list with Seq <= maxSeq in
// arrival order.  when maxSeq is 0, no items are returned.
func (s *Store) PeekUpTo(ctx context.Context, k kv.Key, maxSeq uint64, limit int) ([]kv.Item, error) {
	return s.peek(ctx, k, maxSeq, true, limit)
}

func (s *Store) peek(ctx context.Context, k kv.Key, maxSeq uint64, bounded bool, limit int) ([]kv.Item, error) {
	if err := k.Validate(); err != nil {
		return nil, err
	}
	if bounded && maxSeq == 0 {
		return []kv.Item{}, nil
	}
	fields, err := s.rc.Do(ctx, s.rc.B().Hgetall().Key(s.listKey(k)).Build()).AsStrMap()
	if err != nil {
		return nil, err
	}

	items := make([]kv.Item, 0, len(fields))
	for field, val := range fields {
		if field == fieldSeq || field == fieldSize || field == fieldExp {
			continue
		}
		num, data, ok := strings.Cut(val, ":")
		if !ok {
			return nil, fmt.Errorf("kv: list item %q has no arrival number", field)
		}
		seq, err := strconv.ParseUint(num, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("kv: list item %q: %w", field, err)
		}
		if bounded && seq > maxSeq {
			continue
		}
		items = append(items, kv.Item{
			ID:    field,
			Seq:   seq,
			Value: []byte(data),
		})
	}
	slices.SortFunc(items, func(a, b kv.Item) int {
		return cmp.Compare(a.Seq, b.Seq)
	})
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	return items, nil
}

// Stat returns metadata about a list without reading item values.
func (s *Store) Stat(ctx context.Context, k kv.Key) (kv.ListStat, error) {
	if err := k.Validate(); err != nil {
		return kv.ListStat{}, err
	}
	arr, err := statScript.Exec(ctx, s.rc, []string{s.listKey(k)}, nil).ToArray()
	if err != nil {
		return kv.ListStat{}, err
	}
	if len(arr) != 4 {
		return kv.ListStat{}, fmt.Errorf("kv: unexpected stat reply length %d", len(arr))
	}
	count, err := arr[0].AsInt64()
	if err != nil {
		return kv.ListStat{}, err
	}
	size, err := arr[1].AsInt64()
	if err != nil {
		return kv.ListStat{}, err
	}
	lastSeq, err := arr[2].AsInt64()
	if err != nil {
		return kv.ListStat{}, err
	}
	expMS, err := arr[3].AsInt64()
	if err != nil {
		return kv.ListStat{}, err
	}
	var expiresAt time.Time
	if expMS > 0 {
		expiresAt = time.UnixMilli(expMS).UTC()
	}
	return kv.ListStat{
		Count:     int(count),
		Bytes:     size,
		LastSeq:   uint64(max(lastSeq, int64(0))),
		ExpiresAt: expiresAt,
	}, nil
}

// Remove removes items from a list by id.
func (s *Store) Remove(ctx context.Context, k kv.Key, ids []string, opts ...kv.Option) error {
	if err := k.Validate(); err != nil {
		return err
	}
	for _, id := range ids {
		if err := kv.ValidateItemID(id); err != nil {
			return err
		}
	}
	if len(ids) == 0 {
		return nil
	}
	o := kv.ApplyOptions(opts...)
	args := make([]string, 0, len(ids)+2)
	args = append(args, strconv.FormatInt(o.TTL.Milliseconds(), 10))
	args = append(args, expiresAtArg(o))
	args = append(args, ids...)
	return removeScript.Exec(ctx, s.rc, []string{s.listKey(k)}, args).Error()
}

// Clear deletes one list.
func (s *Store) Clear(ctx context.Context, k kv.Key) error {
	if err := k.Validate(); err != nil {
		return err
	}
	return clearScript.Exec(ctx, s.rc, []string{s.listKey(k)}, nil).Error()
}

// listKey returns the redis key of the list for k.
func (s *Store) listKey(k kv.Key) string {
	return s.redisKey(k) + listSuffix
}
