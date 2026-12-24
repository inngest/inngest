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

-- A claim stores the exact weight to return at owner close. An owner cannot
-- change the weight of an existing claim by retrying admission.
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
