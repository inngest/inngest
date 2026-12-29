-- +goose Up

-- TRUE for events that the event API accepted but the runner has not finished
-- handling, NULL otherwise.
ALTER TABLE events ADD COLUMN pending BOOLEAN;
CREATE INDEX idx_events_pending ON events (internal_id) WHERE pending;

-- +goose Down

DROP INDEX idx_events_pending;
ALTER TABLE events DROP COLUMN pending;
