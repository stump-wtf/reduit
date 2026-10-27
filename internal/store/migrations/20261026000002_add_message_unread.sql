-- +goose Up
-- Governing: ADR-0006 (SQLite cache — FTS maintained by triggers), ADR-0014
--   (stable-hash keying — unread is mutable state, never identity).
--
-- unread mirrors proton.DecryptedMessage.Unread so the TUI mail index can
-- render the classic unread flag. It is MUTABLE per-message state, like
-- folder: re-sync updates it in place on the row identified by the stable
-- hash, and it never enters MessageHash.
--
-- FTS trade-off (same shape the schema docs note elsewhere): the messages_au
-- trigger fires on EVERY UPDATE, so an unread flip rewrites the message's
-- FTS row even though no indexed column changed. That is correct — the
-- index stays consistent with the external-content table without extra
-- bookkeeping — and flag flips are rare relative to search reads, so the
-- rewrite cost is accepted rather than special-cased with a WHEN guard.
ALTER TABLE messages ADD COLUMN unread INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE messages DROP COLUMN unread;
