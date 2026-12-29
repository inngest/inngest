local cjson = cjson
local function call(command, ...)
	return redis.call(command, ...)
end
local ulidMap = {
	["0"] = 0,
	["1"] = 1,
	["2"] = 2,
	["3"] = 3,
	["4"] = 4,
	["5"] = 5,
	["6"] = 6,
	["7"] = 7,
	["8"] = 8,
	["9"] = 9,
	["A"] = 10,
	["B"] = 11,
	["C"] = 12,
	["D"] = 13,
	["E"] = 14,
	["F"] = 15,
	["G"] = 16,
	["H"] = 17,
	["J"] = 18,
	["K"] = 19,
	["M"] = 20,
	["N"] = 21,
	["P"] = 22,
	["Q"] = 23,
	["R"] = 24,
	["S"] = 25,
	["T"] = 26,
	["V"] = 27,
	["W"] = 28,
	["X"] = 29,
	["Y"] = 30,
	["Z"] = 31,
}
local function decode_ulid_time(s)
	if #s < 10 then
		return 0
	end
	s = string.sub(s, 1, 10)
	local rev = tostring(s.reverse(s))
	local time = 0
	for i = 1, #rev do
		time = time + (ulidMap[string.sub(rev, i, i)] * math.pow(32, i - 1))
	end
	return time
end
local KEYS = KEYS
local ARGV = ARGV
local keyOperationIdempotency = KEYS[1]
local keyScavengerShard = KEYS[2]
local keyAccountLeases = KEYS[3]
local keyOldLeaseDetails = KEYS[4]
local keyNewLeaseDetails = KEYS[5]
local scopedKeyPrefix = ARGV[1]
local accountID = ARGV[2]
local currentLeaseID = ARGV[3]
local newLeaseID = ARGV[4]
local nowMS = tonumber(ARGV[5]) 
local leaseExpiryMS = tonumber(ARGV[6])
local operationIdempotencyTTL = tonumber(ARGV[7])
local enableDebugLogs = tonumber(ARGV[8]) == 1
local debugLogs = {}
local function debug(...)
	if enableDebugLogs then
		local args = { ... }
		table.insert(debugLogs, table.concat(args, " "))
	end
end
local function getConcurrencyCount(key)
	local count = call("ZCOUNT", key, tostring(nowMS), "+inf")
	if count == nil then
		return 0
	end
	return count
end
local function addConcurrencyUsage(target, index, value)
	local usage = {}
	usage["i"] = index
	usage["l"] = value.c.l or 0
	usage["u"] = getConcurrencyCount(value.c.ilk)
	table.insert(target, usage)
end
local function isOwnedSemaphore(owner, semaphore)
	return owner ~= nil and semaphore.rel == 1
end
local function isSemaphoreOwnerClosed(owner, deadline)
	if owner == nil then
		return false
	end
	if redis.call("HEXISTS", owner, "closed") == 1 then
		return true
	end
	if deadline and deadline > 0 and redis.call("EXISTS", owner) == 0 then
		local now = redis.call("TIME")
		return tonumber(now[1]) * 1000 + math.floor(tonumber(now[2]) / 1000) >= deadline
	end
	return false
end
local function ownedSemaphoreWeight(owner, semaphore)
	if not isOwnedSemaphore(owner, semaphore) then
		return nil
	end
	return tonumber(redis.call("HGET", owner, semaphore.k))
end
local function claimOwnedSemaphore(owner, semaphore, weight, identity, accountID, envID, functionID)
	redis.call("HSET", owner, semaphore.k, weight)
	redis.call("HSETNX", "{cs}:sem:owners", owner, cjson.encode({
		owner = identity,
		account = accountID,
		env = envID,
		fn = functionID,
	}))
end
local additions = ARGV[9] and cjson.decode(ARGV[9])
local owner = ARGV[10]
if owner == "" then
	owner = nil
end
if isSemaphoreOwnerClosed(owner, tonumber(ARGV[12])) then
	return { 0, cjson.encode({ s = 5 }) }
end
local opIdempotency = call("GET", keyOperationIdempotency)
if opIdempotency ~= nil and opIdempotency ~= false then
	debug("hit operation idempotency")
	return { 1, opIdempotency }
end
if decode_ulid_time(currentLeaseID) < nowMS then
	local res = {}
	res["s"] = 1
	res["d"] = debugLogs
	return { 0, cjson.encode(res) }
end
local leaseDetails = call("HMGET", keyOldLeaseDetails, "lik", "req", "rid")
if leaseDetails == false or leaseDetails == nil or not leaseDetails[1] or not leaseDetails[2] then
	local res = {}
	res["s"] = 2
	res["d"] = debugLogs
	return { 0, cjson.encode(res) }
end
local hashedLeaseIdempotencyKey = leaseDetails[1]
local requestID = leaseDetails[2]
local leaseRunID = leaseDetails[3]
local keyRequestState = string.format("%s:rs:%s", scopedKeyPrefix, requestID)
local requestStateStr = call("GET", keyRequestState)
if requestStateStr == nil or requestStateStr == false or requestStateStr == "" then
	debug(keyRequestState)
	local res = {}
	res["s"] = 3
	res["d"] = debugLogs
	return { 0, cjson.encode(res) }
end
local requestDetails = cjson.decode(requestStateStr)
if not requestDetails then
	return redis.error_reply("ERR requestDetails is nil after JSON decode")
end
local constraints = requestDetails.s
if not constraints then
	return redis.error_reply("ERR constraints array is nil")
end
if additions then
	local existing = {}
	for _, value in ipairs(constraints) do
		if value.k == 4 then
			existing[value.sem.k] = value.sem
		end
	end
	local missing = {}
	local exhausted = {}
	for index, sem in ipairs(additions) do
		local held = existing[sem.k]
		local owned = ownedSemaphoreWeight(owner, sem)
		if held then
			if held.w ~= sem.w or held.rel ~= sem.rel or isOwnedSemaphore(owner, sem) then
				return redis.error_reply("ERR incompatible semaphore on lease")
			end
		elseif owned ~= nil then
			if owned ~= sem.w then
				return redis.error_reply("ERR owned semaphore weight changed")
			end
		else
			local usage = tonumber(call("GET", sem.k)) or 0
			local capacity = tonumber(call("GET", sem.ck)) or 0
			if capacity - usage < sem.w then
				table.insert(exhausted, index)
			end
			table.insert(missing, sem)
		end
	end
	if #exhausted > 0 then
		return { 0, cjson.encode({ s = 6, es = exhausted }) }
	end
	local addedToLease = false
	for _, sem in ipairs(missing) do
		call("INCRBY", sem.k, sem.w)
		if isOwnedSemaphore(owner, sem) then
			claimOwnedSemaphore(owner, sem, sem.w, cjson.decode(ARGV[11]), accountID, requestDetails.e, requestDetails.f)
		else
			table.insert(constraints, { k = 4, sem = sem })
			addedToLease = true
		end
	end
	if addedToLease then
		local oldRequest = cjson.decode(requestStateStr)
		oldRequest.a = oldRequest.a - 1
		if oldRequest.a == 0 then
			call("DEL", keyRequestState)
		else
			call("SET", keyRequestState, cjson.encode(oldRequest))
		end
		requestID = newLeaseID
		requestDetails.a = 1
		requestDetails.r = 1
		requestDetails.g = 1
		requestDetails.lik = { hashedLeaseIdempotencyKey }
		requestDetails.lri = { [hashedLeaseIdempotencyKey] = leaseRunID }
		call("SET", string.format("%s:rs:%s", scopedKeyPrefix, requestID), cjson.encode(requestDetails))
	end
end
local constraintUsage = {}
for index, value in ipairs(constraints) do
	if value.k == 2 then
		call("ZREM", value.c.ilk, currentLeaseID)
		call("ZADD", value.c.ilk, tostring(leaseExpiryMS), newLeaseID)
		addConcurrencyUsage(constraintUsage, index, value)
	end
end
call("HSET", keyNewLeaseDetails, "lik", hashedLeaseIdempotencyKey, "rid", leaseRunID, "req", requestID)
call("DEL", keyOldLeaseDetails)
call("ZADD", keyAccountLeases, tostring(leaseExpiryMS), newLeaseID)
call("ZREM", keyAccountLeases, currentLeaseID)
local earliestScore = call("ZRANGE", keyAccountLeases, "-inf", "+inf", "BYSCORE", "LIMIT", 0, 1, "WITHSCORES")
if earliestScore ~= nil and earliestScore ~= false and earliestScore[2] ~= nil then
	call("ZADD", keyScavengerShard, tonumber(earliestScore[2]), accountID)
end
local res = {}
res["s"] = 4
res["d"] = debugLogs
res["lid"] = newLeaseID
res["e"] = requestDetails.e
res["f"] = requestDetails.f
res["ai"] = requestDetails.ai
res["sc"] = constraints
res["cu"] = constraintUsage
local encoded = cjson.encode(res)
call("SET", keyOperationIdempotency, encoded, "EX", tostring(operationIdempotencyTTL))
return { 0, encoded }