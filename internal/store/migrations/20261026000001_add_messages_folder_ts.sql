-- +goose Up
-- Governing: ADR-0006 (SQLite cache), ADR-0017 (shared store, one query path).
-- Issue #207: the mail index browses chronologically inside a folder, and the
-- only message index on a time column is idx_messages_mailbox_ts on
-- (mailbox_id, ts). A folder-filtered page — "Inbox, newest 200" — cannot use
-- it, so SQLite scans and sorts the whole messages table per page.
--
-- idx_messages_folder_ts covers both browse shapes: a leading folder column
-- serves `WHERE folder = ? ORDER BY ts DESC` straight off the index, and the
-- unfiltered browse-all page still falls back to the mailbox/ts index or a
-- plain sort. DESC matches the query's ordering so no reverse scan is needed.
CREATE INDEX idx_messages_folder_ts ON messages(folder, ts DESC);

-- +goose Down
DROP INDEX IF EXISTS idx_messages_folder_ts;
