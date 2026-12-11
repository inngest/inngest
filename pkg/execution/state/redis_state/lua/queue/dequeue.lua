--[[

Output:
  0: Successfully dequeued item
  1: Queue item not found
  2: Expected lease is missing, replaced or expired

]]

local keyQueueMap              = KEYS[1]
local keyPartitionMap          = KEYS[2]

local keyScavengerEntrypoint   = KEYS[3]

local keyReadyQueue            = KEYS[4]  -- queue:sorted:$workflowID - zset
local keyGlobalPointer         = KEYS[5]
local keyGlobalAccountPointer  = KEYS[6]           -- accounts:sorted - zset
local keyAccountPartitions     = KEYS[7]           -- accounts:$accountID:partition:sorted - zset

local keyShadowPartitionMeta             = KEYS[8]
local keyBacklogMeta                     = KEYS[9]

local keyBacklogSet                      = KEYS[10]
local keyShadowPartitionSet              = KEYS[11]
local keyGlobalShadowPartitionSet        = KEYS[12]
local keyGlobalAccountShadowPartitionSet = KEYS[13]
local keyAccountShadowPartitionSet       = KEYS[14]
local keyPartitionNormalizeSet           = KEYS[15]

local keyIdempotency           = KEYS[16]
local singletonRunKey          = KEYS[17]

local keyPartitionScavengerIndex  = KEYS[18]

local keyEarliestPeekTime      = KEYS[19]

local keySingletonMigration    = KEYS[20]
local keySingletonPending      = KEYS[21]
local keyItemIndexA            = KEYS[22]   -- custom item index 1
local keyItemIndexB            = KEYS[23]  -- custom item index 2

local queueID        = ARGV[1]
local partitionID    = ARGV[2]
local backlogID      = ARGV[3]
local accountID      = ARGV[4]
local runID          = ARGV[5]
local idempotencyTTL = tonumber(ARGV[6])
local expectedLeaseID = ARGV[7]
local nowMS = tonumber(ARGV[8])
local allowExpiredLease = ARGV[9] == "1"

-- $include(get_partition_item.lua)
-- $include(decode_ulid_time.lua)
-- $include(update_pointer_score.lua)
-- $include(ends_with.lua)
-- $include(update_account_queues.lua)
-- $include(update_backlog_pointer.lua)

-- Check the current lease in the same transaction as deletion and index/lock
-- cleanup. A client-side ownership read would race a worker or the scavenger.
if expectedLeaseID ~= nil and expectedLeaseID ~= "" then
  local stored = redis.call("HGET", keyQueueMap, queueID)
  if not stored then
    return 1
  end
  local item = cjson.decode(stored)
  local currentLeaseID = item.leaseID
  if currentLeaseID == nil or currentLeaseID == cjson.null then
    currentLeaseID = "00000000000000000000000000"
  end
  if currentLeaseID ~= expectedLeaseID then
    return 2
  end
  if not allowExpiredLease and (nowMS == nil or decode_ulid_time(expectedLeaseID) <= nowMS) then
    return 2
  end
end

if redis.call("HDEL", keyQueueMap, queueID) == 0 then
	return 1
end

redis.call("DEL", keyEarliestPeekTime)

-- TODO Are these calls safe? Should we check for present keys?
redis.call("ZREM", keyReadyQueue, queueID)

if idempotencyTTL > 0 then
	redis.call("SETEX", keyIdempotency, idempotencyTTL, "")
end

-- Remove item from scavenger index
redis.call("ZREM", keyPartitionScavengerIndex, queueID)

-- Get the earliest item in the new scavenger index and old partition concurrency set.  We may be dequeueing
-- the only in-progress job and should remove this from the partition concurrency
-- pointers, if this exists.
--
-- This ensures that scavengeres have updated pointer queues without the currently
-- leased job, if exists.
local scavengerIndexScores = redis.call("ZRANGE", keyPartitionScavengerIndex, "-inf", "+inf", "BYSCORE", "LIMIT", 0, 1, "WITHSCORES")
if scavengerIndexScores == false or scavengerIndexScores == nil or #scavengerIndexScores == 0 then
  redis.call("ZREM", keyScavengerEntrypoint, partitionID)
else
  local earliestLease = tonumber(scavengerIndexScores[2])

  -- Ensure that we update the score with the earliest lease
  redis.call("ZADD", keyScavengerEntrypoint, earliestLease, partitionID)
end

-- For each partition, we now have an extra available capacity.  Check the partition's
-- score, and ensure that it's updated in the global pointer index.
--
local minScores = redis.call("ZRANGE", keyReadyQueue, "-inf", "+inf", "BYSCORE", "LIMIT", 0, 1, "WITHSCORES")
if minScores ~= nil and minScores ~= false and #minScores ~= 0 then
  -- If there's nothing int he partition set (no more jobs), end early, as we don't need to
  -- check partition scores.
  local currentScore = redis.call("ZSCORE", keyGlobalPointer, partitionID)
  if currentScore ~= nil and currentScore ~= false then
    local earliestScore = tonumber(minScores[2])/1000
      if tonumber(currentScore) > earliestScore then
        -- Update the global index now that there's capacity, even if we've forced, as we now
        -- have capacity.  Note the earliest score is in MS while partitions are stored in S.
        update_pointer_score_to(partitionID, keyGlobalPointer, earliestScore)
        update_account_queues(keyGlobalAccountPointer, keyAccountPartitions, partitionID, accountID, earliestScore)

        -- Clear the ForceAtMS from the pointer.
        local existing = get_partition_item(keyPartitionMap, partitionID)
        existing.forceAtMS = nil
        redis.call("HSET", keyPartitionMap, partitionID, cjson.encode(existing))
      end
  end
end

-- Add optional indexes.
if keyItemIndexA ~= "" and keyItemIndexA ~= false and keyItemIndexA ~= nil then
	redis.call("ZREM", keyItemIndexA, queueID)
end
if keyItemIndexB ~= "" and keyItemIndexB ~= false and keyItemIndexB ~= nil then
	redis.call("ZREM", keyItemIndexB, queueID)
end

-- If item is in backlog, remove
local backlogScore = tonumber(redis.call("ZSCORE", keyBacklogSet, queueID))
if backlogScore ~= nil and backlogScore ~= false and backlogScore > 0 then
  redis.call("ZREM", keyBacklogSet, queueID)

  -- update backlog pointers
  updateBacklogPointer(keyShadowPartitionMeta, keyBacklogMeta, keyGlobalShadowPartitionSet, keyGlobalAccountShadowPartitionSet, keyAccountShadowPartitionSet, keyShadowPartitionSet, keyBacklogSet, keyPartitionNormalizeSet, accountID, partitionID, backlogID)
end


-- Remove singleton lock
local singletonKey = redis.call("GET", singletonRunKey)

if singletonKey ~= nil and singletonKey ~= false and keyItemIndexA ~= "" and keyItemIndexA ~= false and keyItemIndexA ~= nil then
  local queueItemsCount = redis.call("ZCOUNT", keyItemIndexA, "-inf", "+inf")

  if tonumber(queueItemsCount) == 0 then
    -- Local emptiness is not run completion while jobs span migrating shards.
    -- Keep both mappings until the migrator explicitly reconciles this run.
    if redis.call("EXISTS", keySingletonMigration) == 1 then
      redis.call("SADD", keySingletonPending, runID)
      return 0
    end
    -- We just dequeued the last step
     local singletonRunID = redis.call("GET", singletonKey)
     redis.call("DEL", singletonRunKey)

     if singletonRunID == runID then
        redis.call("DEL", singletonKey)
    end
  end
end

return 0
