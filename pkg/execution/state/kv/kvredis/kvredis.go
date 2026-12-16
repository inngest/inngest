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

	// dirSep separates namespace and directory in directory-scoped Redis keys.
	// '#' is disallowed in all kv.Key parts, so "<tenant>/<ns>#<dir>/<key>" can
	// never collide with flat value keys ("<tenant>/<ns>/<key>"), flat list keys
	// ("<tenant>/<ns>/<key>/list"), or directory list keys
	// ("<tenant>/<ns>#<dir>/<key>/list").
	dirSep = '#'

	// seqKeySuffix names the store-wide monotonic counter key.  every entry and
	// list key starts with the tenant hex (never '#'), so prefix+seqKeySuffix
	// never collides with an entry or list key and shares any {tag} hash slot
	// present in prefix.
	seqKeySuffix = "#seq"
)

// setScript writes the data and bumps the version.  KEYS[1] is the entry hash
// key and the store-wide monotonic counter key is passed in KEYS[2] (when the
// store prefix carries a hash tag so both keys share a slot) or ARGV[5] (for
// untagged standalone prefixes).  the counter key is never deleted or expired;
// when absent, it seeds from the greater of the current entry version and the
// redis server time in microseconds so versions stay above any pre-existing
// time-seeded keys, and every write advances it by at least 1.  ARGV[1] is the
// data, ARGV[2] is the expected version or empty for none, ARGV[3] is the ttl
// in milliseconds or 0 for none, ARGV[4] is the absolute expiry in unix
// milliseconds or empty for none (takes precedence over ARGV[3]), and ARGV[5]
// is the fallback counter key when KEYS[2] is omitted.  it returns
// {newVersion, expiresAtMS}, or {-1, 0} when the expected version does not
// match.
const setScriptSrc = `
if redis.replicate_commands then redis.replicate_commands() end
local cur = tonumber(redis.call('HGET', KEYS[1], '` + fieldVersion + `') or '0')
if ARGV[2] ~= '' and tonumber(ARGV[2]) ~= cur then
	return {-1, 0}
end
local seqKey = KEYS[2] or ARGV[5]
local t = redis.call('TIME')
local nowUs = tonumber(t[1]) * 1000000 + tonumber(t[2])
local nowMs = math.floor(nowUs / 1000)
local last = tonumber(redis.call('GET', seqKey) or '0')
local nv
if last == 0 then
	nv = math.max(cur, nowUs) + 1
	if nv < 1 then
		nv = 1
	end
else
	nv = math.max(last, cur) + 1
end
local nvStr = string.format('%.0f', nv)
redis.call('SET', seqKey, nvStr)
local expAt = 0
if ARGV[4] ~= '' then
	expAt = tonumber(ARGV[4])
	if expAt > nowMs then
		local expStr = string.format('%.0f', expAt)
		redis.call('HSET', KEYS[1], '` + fieldVersion + `', nvStr, '` + fieldData + `', ARGV[1], '` + fieldExpiresAt + `', expStr)
		redis.call('PEXPIREAT', KEYS[1], expStr)
	else
		redis.call('DEL', KEYS[1])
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
`

var setScript = rueidis.NewLuaScript(setScriptSrc)

// deleteScript removes the key.  ARGV[1] is the expected version or empty
// for none, and ARGV[2] is the expected expiry in unix milliseconds ('0' for
// no expiry or missing) or empty for none.  it returns 0, or -1 when a check
// does not match.
const deleteScriptSrc = `
local cur = tonumber(redis.call('HGET', KEYS[1], '` + fieldVersion + `') or '0')
if ARGV[1] ~= '' and tonumber(ARGV[1]) ~= cur then
	return -1
end
if ARGV[2] ~= '' then
	local curExp = tonumber(redis.call('HGET', KEYS[1], '` + fieldExpiresAt + `') or '0')
	if tonumber(ARGV[2]) ~= curExp then
		return -1
	end
end
redis.call('DEL', KEYS[1])
return 0
`

var deleteScript = rueidis.NewLuaScript(deleteScriptSrc)

// extendScript moves the expiry to an absolute unix millisecond timestamp when
// strictly later than the current expiry.  ARGV[1] is the new expiry in unix
// milliseconds (0 for none).  it returns 0, or -1 when the key is missing.
const extendScriptSrc = `
if redis.call('EXISTS', KEYS[1]) == 0 then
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
`

var extendScript = rueidis.NewLuaScript(extendScriptSrc)

// Store is a kv.Store backed by redis.
type Store struct {
	rc     rueidis.Client
	prefix string
	seq    string
	tagged bool
}

// New returns a Store with keys prefixed by the given string.  when using
// redis cluster, prefix should include a hash tag (such as "{kv}:") so entry,
// list, and sequence counter keys map to the same hash slot.
func New(rc rueidis.Client, prefix string) *Store {
	return &Store{
		rc:     rc,
		prefix: prefix,
		seq:    prefix + seqKeySuffix,
		tagged: hasHashTag(prefix),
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
	if len(arr) != 3 || arr[0].IsNil() {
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
	keys, seqArg := s.scriptKeys(s.redisKey(e.Key))
	args := []string{
		val,
		expectedArg(o),
		strconv.FormatInt(o.TTL.Milliseconds(), 10),
		expiresAtArg(o),
		seqArg,
	}
	arr, err := setScript.Exec(ctx, s.rc, keys, args).ToArray()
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

// appendRedisKeyText appends the unprefixed Redis key for k into b without
// allocating when b has capacity for kv.MaxTextLen bytes.  Flat keys keep the
// "<tenant>/<ns>/<key>" form for backward compatibility; directory keys use
// '#' between namespace and directory ("<tenant>/<ns>#<dir>/<key>") so they
// cannot collide with flat list keys ("<tenant>/<ns>/<key>/list").
func appendRedisKeyText(b []byte, k kv.Key) []byte {
	b, _ = k.Tenant.AppendText(b)
	b = append(b, kv.KeySep)
	b = append(b, k.Namespace...)
	if k.Directory != "" {
		b = append(b, dirSep)
		b = append(b, k.Directory...)
	}
	b = append(b, kv.KeySep)
	b = append(b, k.Key...)
	return b
}

// formatKey returns prefix + redis key text + suffix.  the key text is built
// in a stack buffer, so the only allocation is the returned string.
func (s *Store) formatKey(k kv.Key, suffix string) string {
	var buf [kv.MaxTextLen]byte
	text := appendRedisKeyText(buf[:0], k)

	var sb strings.Builder
	sb.Grow(len(s.prefix) + len(text) + len(suffix))
	sb.WriteString(s.prefix)
	sb.Write(text)
	sb.WriteString(suffix)
	return sb.String()
}

// redisKey returns the redis key of the value for k.
func (s *Store) redisKey(k kv.Key) string {
	return s.formatKey(k, "")
}

// seqKey returns the redis key of the store-wide monotonic counter.
func (s *Store) seqKey() string {
	if s.seq != "" {
		return s.seq
	}
	return s.prefix + seqKeySuffix
}

// scriptKeys returns the KEYS slice and optional fallback counter key argument
// for scripts that read and update the store-wide counter alongside dataKey.
// When the prefix contains a Redis Cluster hash tag, both keys share a slot and
// are passed in KEYS; otherwise the counter key is passed via ARGV so rueidis's
// client-side cross-slot check allows untagged standalone prefixes.
func (s *Store) scriptKeys(dataKey string) ([]string, string) {
	seq := s.seqKey()
	if s.tagged || (s.seq == "" && hasHashTag(s.prefix)) {
		return []string{dataKey, seq}, ""
	}
	return []string{dataKey}, seq
}

// hasHashTag reports whether prefix contains a non-empty Redis Cluster hash tag
// "{...}".
func hasHashTag(prefix string) bool {
	start := strings.IndexByte(prefix, '{')
	if start < 0 {
		return false
	}
	end := strings.IndexByte(prefix[start+1:], '}')
	return end > 0
}
