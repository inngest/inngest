-- Returns {key, type, ttl, values} for every key.  the ttl is in
-- milliseconds, and negative for a key that does not expire.  the values of a
-- hash are its fields and values, and those of a sorted set its members and
-- scores.
local result = {}
for i, key in ipairs(redis.call("KEYS", "*")) do
  local kind = redis.call("TYPE", key)
  if type(kind) == "table" then
    kind = kind.ok
  end

  local values
  if kind == "string" then
    values = { redis.call("GET", key) }
  elseif kind == "list" then
    values = redis.call("LRANGE", key, 0, -1)
  elseif kind == "set" then
    values = redis.call("SMEMBERS", key)
  elseif kind == "hash" then
    values = redis.call("HGETALL", key)
  elseif kind == "zset" then
    values = redis.call("ZRANGE", key, 0, -1, "WITHSCORES")
  else
    return redis.error_reply("unsupported type " .. kind .. " of key " .. key)
  end

  result[i] = { key, kind, redis.call("PTTL", key), values }
end
return result
