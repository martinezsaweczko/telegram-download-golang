-- +goose NO TRANSACTION
-- +goose Up

-- A pending range is either absent or a valid, non-empty message range.
ALTER TABLE channels
    ADD CONSTRAINT chk_channels_pending_gap CHECK (
        (pending_gap_from_message_id IS NULL AND pending_gap_to_message_id IS NULL)
        OR (pending_gap_from_message_id > 0 AND pending_gap_to_message_id >= pending_gap_from_message_id));
