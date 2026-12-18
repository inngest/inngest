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
redis.call("HSET", owner, "closed", "1")
return #claims / 2