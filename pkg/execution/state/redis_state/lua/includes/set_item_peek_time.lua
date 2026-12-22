-- Updates the earliest peek time in memory; the caller persists the item.
local function set_item_peek_time(item, at)
	if item.pt ~= nil and item.pt ~= 0 and item.pt < at then
		return item
	end
	-- at is earlier than the current peek time, so set it.
	item.pt = at
	return item
end
