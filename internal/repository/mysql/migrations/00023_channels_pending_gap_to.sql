-- +goose NO TRANSACTION
-- +goose Up

-- pending_gap_to_message_id: the newest message of that range. A gap job
-- takes the newest part of the range and leaves the rest pending, in the
-- transaction that creates it.
ALTER TABLE channels
    ADD COLUMN pending_gap_to_message_id BIGINT NULL AFTER pending_gap_from_message_id;
