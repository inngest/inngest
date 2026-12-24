-- The index, cursor and claim key share one Redis slot. Limit scans across
-- every executor and capacity-manager replica using this physical store.
if not redis.call("SET", KEYS[2], "1", "NX", "EX", 15) then
	return { "0", {} }
end

local cursor = redis.call("GET", KEYS[3]) or "0"
local page = redis.call("HSCAN", KEYS[1], cursor, "COUNT", 100)
if page[1] == "0" then
	redis.call("DEL", KEYS[3])
else
	redis.call("SET", KEYS[3], page[1])
end
return page
