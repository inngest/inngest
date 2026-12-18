--[[

Enqueus an item within the queue.


--]]

local queueKey                	= KEYS[1]           -- queue:item - hash: { $itemID: $item }
local keyPartitionMap         	= KEYS[2]           -- partition:item - hash: { $workflowID: $partition }
local keyGlobalPointer        	= KEYS[3]           -- partition:sorted - zset
local keyGlobalAccountPointer 	= KEYS[4]           -- accounts:sorted - zset
local keyAccountPartitions    	= KEYS[5]           -- accounts:$accountID:partition:sorted - zset
local idempotencyKey          	= KEYS[6]           -- seen:$key
local keyPartition           	  = KEYS[7]           -- queue:sorted:$workflowID - zset

-- Key queues v2
local keyBacklogSet                      = KEYS[8]          -- backlog:sorted:<backlogID> - zset
local keyBacklogMeta                     = KEYS[9]          -- backlogs - hash
local keyGlobalShadowPartitionSet        = KEYS[10]          -- shadow:sorted
local keyShadowPartitionSet              = KEYS[11]          -- shadow:sorted:<fnID|queueName> - zset
local keyShadowPartitionMeta             = KEYS[12]          -- shadows
local keyGlobalAccountShadowPartitionSet = KEYS[13]
local keyAccountShadowPartitionSet       = KEYS[14]

local keyNormalizeFromBacklogSet         = KEYS[15] -- signals if this is part of a normalization
local keyPartitionNormalizeSet           = KEYS[16]
local keyAccountNormalizeSet             = KEYS[17]
local keyGlobalNormalizeSet              = KEYS[18]

local singletonRunKey           	  = KEYS[19]
local singletonKey           	  = KEYS[20]

local keySingletonMigration     = KEYS[21]
local keyItemIndexA           	= KEYS[22]          -- custom item index 1
local keyItemIndexB           	= KEYS[23]          -- custom item index 2

local queueItem           		= ARGV[1]           -- {id, lease id, attempt, max attempt, data, etc...}
local queueID             		= ARGV[2]           -- id
local queueScore          		= tonumber(ARGV[3]) -- vesting time, in milliseconds
local partitionTime       		= tonumber(ARGV[4]) -- score for partition, lower bounded to now in seconds
local nowMS               		= tonumber(ARGV[5]) -- now in ms
local partitionItem      		  = ARGV[6]
local partitionID        		  = ARGV[7]
local accountID           		= ARGV[8]
local runID                   = ARGV[9]

-- Key queues v2
local enqueueToBacklog				= tonumber(ARGV[10])
local shadowPartitionItem     = ARGV[11]
local backlogItem             = ARGV[12]
local backlogID               = ARGV[13]
local normalizeFromBacklogID  = ARGV[14]
local singletonMigration      = ARGV[15] == "1"
local snapshotGeneration      = tonumber(ARGV[16])

-- $include(update_pointer_score.lua)
-- $include(ends_with.lua)
-- $include(update_account_queues.lua)
-- $include(get_partition_item.lua)
-- $include(enqueue_to_partition.lua)
-- $include(ends_with.lua)
-- $include(update_backlog_pointer.lua)
-- $include(decode_ulid_time.lua)

-- Only skip idempotency checks if we're normalizing a backlog (we want to enqueue an existing item to a new backlog)
local is_normalize = exists_without_ending(keyNormalizeFromBacklogSet, ":-")

-- A normalizer may hold a snapshot read before a worker or migration claimed or
-- removed the item. Check current storage inside this transaction before replacing
-- it; normalization must never recreate a deleted or already-refilled source copy.
if is_normalize then
  local stored = redis.call("HGET", queueKey, queueID)
  if not stored or not redis.call("ZSCORE", keyNormalizeFromBacklogSet, queueID) then
    return -1
  end
  local current = cjson.decode(stored)
  if current.leaseID ~= nil and current.leaseID ~= cjson.null and decode_ulid_time(current.leaseID) > nowMS then
    return -2
  end
  -- A refill/worker retry may have restored the same backlog membership after
  -- the snapshot was read. Never roll its attempt, generation or schedule back.
  if snapshotGeneration == nil or (tonumber(current.genID) or 0) ~= snapshotGeneration then
    return -1
  end
end

-- Check idempotency exists
if redis.call("EXISTS", idempotencyKey) ~= 0 and not is_normalize then
  return 1
end

-- Preserve duplicate precedence without writing an item before singleton checks.
if not is_normalize and redis.call("HEXISTS", queueKey, queueID) ~= 0 then
  return 1
end

-- Migration may join the same run's existing ownership, never another run's.
-- Check if the item is a singleton and if an existing item already exists
if exists_without_ending(singletonKey, ":singleton:-") and not is_normalize then
  -- A late ordinary enqueue must retry even if preparation has already
  -- copied an owner. Returning a singleton conflict would skip its event.
  if not singletonMigration and redis.call("EXISTS", keySingletonMigration) == 1 then
    return 3
  end
  local holder = redis.call("GET", singletonKey)
  if holder and (not singletonMigration or holder ~= runID) then
    return 2
  end
end

-- The script is atomic: once both checks pass, write the item and its ownership.
-- Normalization intentionally replaces the item and bypasses singleton checks.
redis.call("HSET", queueKey, queueID, queueItem)

if exists_without_ending(singletonKey, ":singleton:-") and not is_normalize then
  -- Set the singleton key to the item ID
  redis.call("SET", singletonRunKey, singletonKey)
  redis.call("SET", singletonKey, runID)
end

if enqueueToBacklog == 1 then
	enqueue_to_backlog(keyBacklogSet, backlogID, backlogItem, partitionID, shadowPartitionItem, partitionItem, keyPartitionMap, keyBacklogMeta, keyGlobalShadowPartitionSet, keyShadowPartitionMeta, keyShadowPartitionSet, keyGlobalAccountShadowPartitionSet, keyAccountShadowPartitionSet, queueScore, queueID, partitionTime, nowMS, accountID)
else
  enqueue_to_partition(keyPartition, partitionID, partitionItem, keyPartitionMap, keyGlobalPointer, keyGlobalAccountPointer, keyAccountPartitions, queueScore, queueID, partitionTime, nowMS, accountID)
end

-- Normalization only: Remove from old backlog after enqueueing to new backlog
if is_normalize then
  redis.call("ZREM", keyNormalizeFromBacklogSet, queueID)

  -- Clean up backlog pointers for old backlog
  updateBacklogPointer(keyShadowPartitionMeta, keyBacklogMeta, keyGlobalShadowPartitionSet, keyGlobalAccountShadowPartitionSet, keyAccountShadowPartitionSet, keyShadowPartitionSet, keyNormalizeFromBacklogSet, keyPartitionNormalizeSet, accountID, partitionID, normalizeFromBacklogID)

  -- Clean up normalize pointers if backlog is empty
  if tonumber(redis.call("ZCARD", keyNormalizeFromBacklogSet)) == 0 then
    -- Clean up normalize pointer from partition -> normalizeFromBacklogID
    redis.call("ZREM", keyPartitionNormalizeSet, normalizeFromBacklogID)

    -- If no more backlogs to normalize in partition, clean up account -> partition pointer
    if tonumber(redis.call("ZCARD", keyPartitionNormalizeSet)) == 0 then
      redis.call("ZREM", keyAccountNormalizeSet, partitionID)

      -- If no more partitions to normalize in account, clean up global -> account pointer
      if tonumber(redis.call("ZCARD", keyAccountNormalizeSet)) == 0 then
        redis.call("ZREM", keyGlobalNormalizeSet, accountID)
      end
    end
  end
end

-- Add optional indexes.
if keyItemIndexA ~= "" and keyItemIndexA ~= false and keyItemIndexA ~= nil then
    redis.call("ZADD", keyItemIndexA, queueScore, queueID)
end
if keyItemIndexB ~= "" and keyItemIndexB ~= false and keyItemIndexB ~= nil then
    redis.call("ZADD", keyItemIndexB, queueScore, queueID)
end

-- TODO: For the given workflow ID increase scheduled count, store a history item,
-- etc:  this can be atomic in the redis queue as it combines state + queue.

return 0
