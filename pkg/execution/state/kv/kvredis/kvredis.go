// Package kvredis stores KV entries and lists as redis hashes.  each entry
// is one hash with version, data, and optional expiry fields, so a compare
// and set reads and writes one key inside one script.  each list is one hash
// with one field per item, and list.go describes its fields.
package kvredis

import (
	"context"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"github.com/inngest/inngest/pkg/execution/state/kv"
	"github.com/redis/rueidis"
)

const (
	fieldVersion   = "v"
	fieldData      = "d"
	fieldExpiresAt = "e"

	// tombstoneTTL keeps the last version of a deleted key (or the last
	// arrival number of a cleared or emptied list) in redis so recreating it
	// always moves forward, even across workers, within the same microsecond,
	// or across a backward clock step.  once it expires, redis server time is
	// well past the old value.
	tombstoneTTL = 5 * time.Minute
)

var tombstoneTTLMs = strconv.FormatInt(tombstoneTTL.Milliseconds(), 10)

// setScript writes the data and bumps the version.  a new key starts at the
// greater of redis server time in microseconds and any tombstoned version + 1,
// and later writes add 1.  ARGV[1] is the data, ARGV[2] is the expected
// version or empty for none, ARGV[3] is the ttl in milliseconds or 0 for none,
// and ARGV[4] is the absolute expiry in unix milliseconds or empty for none
// (takes precedence over ARGV[3]).  it returns {newVersion, expiresAtMS}, or
// {-1, 0} when the expected version does not match.
var setScript = rueidis.NewLuaScript(`
local exists = redis.call('HEXISTS', KEYS[1], '` + fieldData + `')
local lastVer = tonumber(redis.call('HGET', KEYS[1], '` + fieldVersion + `') or '0')
local cur = 0
if exists == 1 then
	cur = lastVer
end
if ARGV[2] ~= '' and tonumber(ARGV[2]) ~= cur then
	return {-1, 0}
end
local t = redis.call('TIME')
local nowUs = tonumber(t[1]) * 1000000 + tonumber(t[2])
local nowMs = math.floor(nowUs / 1000)
local nv
if cur == 0 then
	nv = lastVer + 1
	if nowUs > nv then
		nv = nowUs
	end
	if nv < 1 then
		nv = 1
	end
else
	nv = cur + 1
end
local nvStr = string.format('%.0f', nv)
local expAt = 0
if ARGV[4] ~= '' then
	expAt = tonumber(ARGV[4])
	if expAt > nowMs then
		local expStr = string.format('%.0f', expAt)
		redis.call('HSET', KEYS[1], '` + fieldVersion + `', nvStr, '` + fieldData + `', ARGV[1], '` + fieldExpiresAt + `', expStr)
		redis.call('PEXPIREAT', KEYS[1], expStr)
	else
		redis.call('HSET', KEYS[1], '` + fieldVersion + `', nvStr)
		redis.call('HDEL', KEYS[1], '` + fieldData + `', '` + fieldExpiresAt + `')
		redis.call('PEXPIRE', KEYS[1], '` + tombstoneTTLMs + `')
	end
elseif tonumber(ARGV[3]) > 0 then
	local ttl = tonumber(ARGV[3])
	expAt = nowMs + ttl
	local expStr = string.format('%.0f', expAt)
	redis.call('HSET', KEYS[1], '` + fieldVersion + `', nvStr, '` + fieldData + `', ARGV[1], '` + fieldExpiresAt + `', expStr)
	redis.call('PEXPIREAT', KEYS[1], expStr)
else
	redis.call('HSET', KEYS[1], '` + fieldVersion + `', nvStr, '` + fieldData + `', ARGV[1])
	redis.call('HDEL', KEYS[1], '` + fieldExpiresAt + `')
	redis.call('PERSIST', KEYS[1])
end
return {nv, expAt}
`)

// deleteScript removes the key's value and expiry, leaving only the version
// field as a short-lived tombstone so recreating the key gets a strictly higher
// version.  ARGV[1] is the expected version or empty for none, and ARGV[2] is
// the expected expiry in unix milliseconds ('0' for no expiry or missing) or
// empty for none.  it returns 0, or -1 when a check does not match.
var deleteScript = rueidis.NewLuaScript(`
local exists = redis.call('HEXISTS', KEYS[1], '` + fieldData + `')
local lastVer = tonumber(redis.call('HGET', KEYS[1], '` + fieldVersion + `') or '0')
local cur = 0
if exists == 1 then
	cur = lastVer
end
if ARGV[1] ~= '' and tonumber(ARGV[1]) ~= cur then
	return -1
end
if ARGV[2] ~= '' then
	local curExp = 0
	if exists == 1 then
		curExp = tonumber(redis.call('HGET', KEYS[1], '` + fieldExpiresAt + `') or '0')
	end
	if tonumber(ARGV[2]) ~= curExp then
		return -1
	end
end
if exists == 1 then
	redis.call('HDEL', KEYS[1], '` + fieldData + `', '` + fieldExpiresAt + `')
	if lastVer > 0 then
		redis.call('PEXPIRE', KEYS[1], '` + tombstoneTTLMs + `')
	else
		redis.call('DEL', KEYS[1])
	end
end
return 0
`)

// extendScript moves the expiry to an absolute unix millisecond timestamp when
// strictly later than the current expiry.  ARGV[1] is the new expiry in unix
// milliseconds (0 for none).  it returns 0, or -1 when the key is missing.
var extendScript = rueidis.NewLuaScript(`
if redis.call('HEXISTS', KEYS[1], '` + fieldData + `') == 0 then
	return -1
end
local curExp = tonumber(redis.call('HGET', KEYS[1], '` + fieldExpiresAt + `') or '0')
local newExp = tonumber(ARGV[1])
if curExp > 0 and newExp > curExp then
	local expStr = string.format('%.0f', newExp)
	redis.call('HSET', KEYS[1], '` + fieldExpiresAt + `', expStr)
	redis.call('PEXPIREAT', KEYS[1], expStr)
end
return 0
`)

// Store is a kv.Store backed by redis.
type Store struct {
	rc     rueidis.Client
	prefix string
}

// New returns a Store with keys prefixed by the given string.
func New(rc rueidis.Client, prefix string) *Store {
	return &Store{
		rc:     rc,
		prefix: prefix,
	}
}

// Get reads one value along with its version and expiry.  the returned bytes
// alias the redis reply, so the caller must treat them as read only.  a
// missing key returns kv.ErrNotFound.
func (s *Store) Get(ctx context.Context, k kv.Key) (kv.Entry, error) {
	if err := k.Validate(); err != nil {
		return kv.Entry{}, err
	}
	e := kv.Entry{Key: k}
	cmd := s.rc.B().Hmget().Key(s.redisKey(k)).Field(fieldVersion, fieldData, fieldExpiresAt).Build()
	arr, err := s.rc.Do(ctx, cmd).ToArray()
	if err != nil {
		return e, err
	}
	if len(arr) != 3 || arr[0].IsNil() || arr[1].IsNil() {
		return e, kv.ErrNotFound
	}
	e.Version, err = arr[0].AsInt64()
	if err != nil {
		return e, err
	}
	e.Value, err = arr[1].AsBytes()
	if err != nil {
		return e, err
	}
	if !arr[2].IsNil() {
		expMS, err := arr[2].AsInt64()
		if err != nil {
			return e, err
		}
		if expMS > 0 {
			e.ExpiresAt = time.UnixMilli(expMS).UTC()
		}
	}
	return e, nil
}

// Set writes a value and returns the entry with its new version and expiry.
func (s *Store) Set(ctx context.Context, e kv.Entry, opts ...kv.Option) (kv.Entry, error) {
	if err := e.Key.Validate(); err != nil {
		return kv.Entry{}, err
	}
	o := kv.ApplyOptions(opts...)
	// rueidis copies the arguments into its write buffer before Exec
	// returns, so the string view over e.Value does not outlive the call.
	val := unsafe.String(unsafe.SliceData(e.Value), len(e.Value))
	args := []string{
		val,
		expectedArg(o),
		strconv.FormatInt(o.TTL.Milliseconds(), 10),
		expiresAtArg(o),
	}
	arr, err := setScript.Exec(ctx, s.rc, []string{s.redisKey(e.Key)}, args).ToArray()
	if err != nil {
		return kv.Entry{}, err
	}
	if len(arr) != 2 {
		return kv.Entry{}, kv.ErrConflict
	}
	v, err := arr[0].AsInt64()
	if err != nil {
		return kv.Entry{}, err
	}
	if v < 0 {
		return kv.Entry{}, kv.ErrConflict
	}
	expMS, err := arr[1].AsInt64()
	if err != nil {
		return kv.Entry{}, err
	}
	e.Version = v
	if expMS > 0 {
		e.ExpiresAt = time.UnixMilli(expMS).UTC()
	} else {
		e.ExpiresAt = time.Time{}
	}
	return e, nil
}

// Delete removes one key.
func (s *Store) Delete(ctx context.Context, k kv.Key, opts ...kv.Option) error {
	if err := k.Validate(); err != nil {
		return err
	}
	o := kv.ApplyOptions(opts...)
	args := []string{
		expectedArg(o),
		expectedExpiresAtArg(o),
	}
	v, err := deleteScript.Exec(ctx, s.rc, []string{s.redisKey(k)}, args).AsInt64()
	if err != nil {
		return err
	}
	if v < 0 {
		return kv.ErrConflict
	}
	return nil
}

// Extend moves the expiry of one key to expiresAt when that is strictly later
// than the expiry the key has.  the version and data fields are not written,
// so the version stays the same.
func (s *Store) Extend(ctx context.Context, k kv.Key, expiresAt time.Time) error {
	if err := k.Validate(); err != nil {
		return err
	}
	expMS := int64(0)
	if !expiresAt.IsZero() {
		expMS = expiresAt.UTC().UnixMilli()
	}
	args := []string{strconv.FormatInt(expMS, 10)}
	v, err := extendScript.Exec(ctx, s.rc, []string{s.redisKey(k)}, args).AsInt64()
	if err != nil {
		return err
	}
	if v < 0 {
		return kv.ErrNotFound
	}
	return nil
}

// expectedArg returns the expected version as a script argument.  empty
// means no check.
func expectedArg(o kv.Options) string {
	if o.Expected == nil {
		return ""
	}
	return strconv.FormatInt(*o.Expected, 10)
}

// expectedExpiresAtArg returns the expected expiry in unix milliseconds as a
// script argument.  empty means no check; "0" means no expiry or missing.
func expectedExpiresAtArg(o kv.Options) string {
	if o.ExpectedExpiresAt == nil {
		return ""
	}
	if o.ExpectedExpiresAt.IsZero() {
		return "0"
	}
	return strconv.FormatInt(o.ExpectedExpiresAt.UTC().UnixMilli(), 10)
}

// expiresAtArg returns the absolute expiry in unix milliseconds as a script
// argument, or empty when o.ExpiresAt is zero.
func expiresAtArg(o kv.Options) string {
	if o.ExpiresAt.IsZero() {
		return ""
	}
	return strconv.FormatInt(o.ExpiresAt.UTC().UnixMilli(), 10)
}

// redisKey returns prefix + key text.  the key text is built in a stack
// buffer, so the only allocation is the returned string.
func (s *Store) redisKey(k kv.Key) string {
	var buf [kv.MaxTextLen]byte
	text, _ := k.AppendText(buf[:0])

	var sb strings.Builder
	sb.Grow(len(s.prefix) + len(text))
	sb.WriteString(s.prefix)
	sb.Write(text)
	return sb.String()
}
