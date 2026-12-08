-- +goose NO TRANSACTION
-- +goose Up

-- pending_gap_from_message_id: the oldest message of the channel's missed
-- range that no gap backfill job covers yet, NULL when none is pending.
ALTER TABLE channels
    ADD COLUMN pending_gap_from_message_id BIGINT NULL AFTER live_message_id;
