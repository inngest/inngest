-- The hash maps semaphore usage keys to weights. A closed owner is a fence
-- against retrying a stale admission after the terminal release.
local owner = KEYS[1]
if redis.call("HEXISTS", owner, "closed") == 1 then
	return 0
end

local claims = redis.call("HGETALL", owner)
for i = 1, #claims, 2 do
	local usage = redis.call("DECRBY", claims[i], tonumber(claims[i + 1]))
	if usage < 0 then
		redis.call("SET", claims[i], "0")
	end
end

redis.call("HDEL", KEYS[2], owner)
redis.call("DEL", owner)
local deadline = tonumber(ARGV[1]) or 0
redis.call("HSET", owner, "closed", "1")
if deadline > 0 then
	redis.call("PEXPIREAT", owner, deadline)
end
return #claims / 2
