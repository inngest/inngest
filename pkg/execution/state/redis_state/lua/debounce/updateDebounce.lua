--[[

Updates a debounce to use new data.

Return values:
- >=0 (int): OK, and the new TTL from our debounce.
- -1: Debounce is already in progress, as the queue item is leased.
- -2: Event is out of order and has no effect
- -3: Debounce queue item is not found.
]]--

local keyPtr = KEYS[1] -- fn -> debounce ptr
local keyDbc = KEYS[2] -- debounce info key
-- We need queue details to check if the debounce job is in progress (leased).  If so, we fail
-- and create a new debounce job.
local keyQueueHash = KEYS[3]

local debounceID  = ARGV[1]
local debounce    = ARGV[2]
local ttl         = tonumber(ARGV[3])
local queueJobID  = ARGV[4]
local currentTime = tonumber(ARGV[5]) -- in ms
local eventTime   = tonumber(ARGV[6]) -- The `event.ts` value.  If this is less than the event stored in the debounce, we
                                      -- will not update the debounce as it violates the debounce order.

-- This table is used when decoding ulid timestamps.
local ulidMap = { ["0"] = 0, ["1"] = 1, ["2"] = 2, ["3"] = 3, ["4"] = 4, ["5"] = 5, ["6"] = 6, ["7"] = 7, ["8"] = 8, ["9"] = 9, ["A"] = 10, ["B"] = 11, ["C"] = 12, ["D"] = 13, ["E"] = 14, ["F"] = 15, ["G"] = 16, ["H"] = 17, ["J"] = 18, ["K"] = 19, ["M"] = 20, ["N"] = 21, ["P"] = 22, ["Q"] = 23, ["R"] = 24, ["S"] = 25, ["T"] = 26, ["V"] = 27, ["W"] = 28, ["X"] = 29, ["Y"] = 30, ["Z"] = 31 }

-- decode_ulid_time decodes a ULID into a ms epoch
local function decode_ulid_time(s)
        if #s < 10 then
                return 0
        end

        -- Take first 10 characters of the ULID, which is the time portion.
        s = string.sub(s, 1, 10)
        local rev = tostring(s.reverse(s))
        local time = 0
        for i = 1, #rev do
                time = time + (ulidMap[string.sub(rev, i, i)] * math.pow(32, i-1))
        end
        return time
end


-- copied from get_queue_item.lua
local function get_queue_item(queueKey, queueID)
	local fetched = redis.call("HGET", queueKey, queueID)
	if fetched ~= false then
		return cjson.decode(fetched)
	end
	return nil
end

-- set_timeout replaces the top-level "t" value in the debounce JSON without
-- decoding and re-encoding the whole item.  A cjson round trip would turn
-- empty arrays in the event data into empty objects, because Lua tables do
-- not distinguish the two.  Only the top level is scanned, so a "t" key
-- inside the event data is left alone.
local function set_timeout(json, timeout)
	local depth = 0
	local i = 1
	while i <= #json do
		local char = string.sub(json, i, i)
		if char == '"' then
			local keyStart = i + 1
			i = keyStart
			while i <= #json do
				local inner = string.sub(json, i, i)
				if inner == "\\" then
					i = i + 2
				elseif inner == '"' then
					break
				else
					i = i + 1
				end
			end
			if depth == 1 and string.sub(json, keyStart, i - 1) == "t" then
				local j = i + 1
				while string.sub(json, j, j) == " " do
					j = j + 1
				end
				if string.sub(json, j, j) == ":" then
					j = j + 1
					while string.sub(json, j, j) == " " do
						j = j + 1
					end
					local valueStart = j
					while j <= #json and string.find(string.sub(json, j, j), "[%d%.eE%+%-]") do
						j = j + 1
					end
					return string.sub(json, 1, valueStart - 1) .. tostring(timeout) .. string.sub(json, j)
				end
			end
		elseif char == "{" or char == "[" then
			depth = depth + 1
		elseif char == "}" or char == "]" then
			depth = depth - 1
		end
		i = i + 1
	end

	-- No top-level "t" yet: add one before the closing brace.
	return string.sub(json, 1, #json - 1) .. ',"t":' .. tostring(timeout) .. "}"
end

-- Get the debounce
local existing = redis.call("HGET", keyDbc, debounceID)
local existingItem = nil
local eventIsOutOfOrder = false
if existing ~= false then
	-- Decode the debounce, and check whether the existing event ID is > the current event ID.  If so,
	-- preserve the existing debounce data.
	existingItem = cjson.decode(existing)
	if existingItem ~= nil and existingItem.e ~= nil and existingItem.e.ts > eventTime then
		eventIsOutOfOrder = true
	end
end

-- Check that the queue item is not leased (ie. this debounce is not in progress)
local item = get_queue_item(keyQueueHash, queueJobID)
if item == nil then
	-- Return not found so the caller repairs the missing timeout item.  An older
	-- event must not replace newer debounce data while taking that recovery path.
  redis.call("SETEX", keyPtr, ttl, debounceID)
	if not eventIsOutOfOrder then
		redis.call("HSET", keyDbc, debounceID, debounce)
	end
  return -3
end

if eventIsOutOfOrder then
	-- The stored event occurs after the event we're updating, so do nothing.
	return -2
end

if item.leaseID ~= nil and item.leaseID ~= cjson.null and decode_ulid_time(item.leaseID) > currentTime then
	-- The debounce queue item is leased.
	return -1
end

if existingItem ~= nil then
	-- Also, if there's an existing debounce, ensure that we respect the max timeout
	-- for the debounce.  We don't want to keep pushing a debounce out indefinitely,
	-- so if (now + new TTL in seconds) > the debounce's max time, use the debounce's
	-- max time instead.
	if existingItem.t ~= nil and existingItem.t > 0 then
		local nextTTL = currentTime + (ttl  * 1000)
		if nextTTL > existingItem.t then
			ttl = math.floor((existingItem.t - currentTime) / 1000)
			if ttl <= 0 then
				-- Ensure we always use a minimum.
				ttl = 1
			end
			ttl = tonumber(ttl)
		end

		-- Also set the max within the updated debounce item to keep the max
		-- timeout consistent, as we do not know the max when calling update.
		-- This makes updates transactional.  The JSON is edited in place
		-- rather than decoded and re-encoded, which would corrupt empty
		-- arrays in the event data (see set_timeout).
		debounce = set_timeout(debounce, existingItem.t)
	end
end

-- Set the fn -> debounce ID pointer
redis.call("SETEX", keyPtr, ttl, debounceID)
redis.call("HSET", keyDbc, debounceID, debounce)

-- TODO: This should also reschedule the job directly in an atomic transaction.

return ttl
