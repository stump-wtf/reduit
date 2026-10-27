// Package store — chronological message-index browse reads (issue #207; the
// store method behind the TUI mail index #165, and later the MCP browse reads).
//
// These are the read-only queries a mailbox browser needs: a page of message
// summaries newest-first, optionally narrowed to one folder, a total count for
// the "N of M" status line, and the folder list with per-folder counts. The
// store owns them so the TUI and MCP surfaces read the same index and cannot
// drift (ADR-0017 "one query path").
//
// Rows here are deliberately body-less: an index page stays light so a browse
// never drags decrypted bodies across the wire, and the pager fetches one
// message's body on demand via GetMessage.
//
// Governing: ADR-0006 (SQLite cache), ADR-0014 (local sync and cache),
// ADR-0017 (shared store, one query path), ADR-0025 (native TUI).
package store

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Browse paging defaults: a limit <= 0 means "caller has no preference" and
// gets browseDefaultLimit; any limit is clamped to browseMaxLimit so a
// misconfigured caller cannot ask the index for the whole mailbox in one page.
const (
	browseDefaultLimit = 200
	browseMaxLimit     = 1000
)

// MessageSummary is one row of the message index: metadata only, no body. The
// pager loads the body separately (GetMessage) so a page of the index stays
// cheap to fetch and render.
type MessageSummary struct {
	// Hash is the message's stable content identity (ADR-0014): the key every
	// derived table and later detail fetch hangs off.
	Hash string `db:"hash"`
	// Sender is the From address, formatted by the engine.
	Sender string `db:"sender"`
	// Subject is the decrypted subject ("" when the message has none).
	Subject string `db:"subject"`
	// Folder is the engine-derived folder/label label; "" for a message whose
	// labels resolved to nothing.
	Folder string `db:"folder"`
	// Ts is the message date, the index's sort key.
	Ts time.Time `db:"ts"`
}

// FolderCount is one entry of the folder list: a folder label and how many
// cached messages carry it. The list can contain the "" folder, which holds
// messages whose labels resolved to nothing — callers decide how to render it.
type FolderCount struct {
	// Folder is the folder/label label as stored, including "".
	Folder string `db:"folder"`
	// Messages is the number of cached messages in that folder.
	Messages int64 `db:"messages"`
}

// ListMessages returns one page of the message index, newest first, optionally
// narrowed to a single folder: folder == "" means every folder (no filter),
// which is the browse-all case the TUI opens on. Ordering is `ts DESC,
// hash DESC`, so a page is deterministic even when messages share a timestamp.
//
// Two semantics worth naming before callers build on them:
//
//   - folder == "" is the browse-all filter, not a folder in its own right:
//     the "" folder's unlabeled messages have no dedicated page, so the ""
//     row ListFolders returns can only be rendered from a browse-all listing
//     (or a future explicit filter for it).
//
//   - Only the folder-filtered page is index-served
//     (idx_messages_folder_ts); browse-all sorts the whole messages table,
//     because no index leads with ts alone. Acceptable at cache scale, but
//     the #165 TUI opens on browse-all, so do not assume the default view is
//     indexed.
//
// limit <= 0 applies browseDefaultLimit (200); a larger limit is clamped to
// browseMaxLimit (1000). A negative offset is treated as 0. Read-only.
//
// Governing: ADR-0017 (one query path shared by TUI and MCP).
func (s *Store) ListMessages(ctx context.Context, folder string, limit, offset int) ([]MessageSummary, error) {
	if s == nil || s.DB == nil {
		return nil, errors.New("store: not open")
	}
	limit, offset = normalizeBrowsePaging(limit, offset)
	const qAll = `SELECT hash, sender, subject, folder, ts
		FROM messages
		ORDER BY ts DESC, hash DESC
		LIMIT ? OFFSET ?`
	const qFolder = `SELECT hash, sender, subject, folder, ts
		FROM messages
		WHERE folder = ?
		ORDER BY ts DESC, hash DESC
		LIMIT ? OFFSET ?`
	var (
		rows []MessageSummary
		err  error
	)
	if folder == "" {
		err = s.DB.SelectContext(ctx, &rows, qAll, limit, offset)
	} else {
		err = s.DB.SelectContext(ctx, &rows, qFolder, folder, limit, offset)
	}
	if err != nil {
		return nil, fmt.Errorf("store: list messages: %w", err)
	}
	return rows, nil
}

// CountMessages returns how many cached messages the index would list for
// `folder` (folder == "" counts every message), the denominator for a "showing
// N of M" status line. Read-only.
func (s *Store) CountMessages(ctx context.Context, folder string) (int64, error) {
	if s == nil || s.DB == nil {
		return 0, errors.New("store: not open")
	}
	const qAll = `SELECT COUNT(*) FROM messages`
	const qFolder = `SELECT COUNT(*) FROM messages WHERE folder = ?`
	var n int64
	var err error
	if folder == "" {
		err = s.DB.GetContext(ctx, &n, qAll)
	} else {
		err = s.DB.GetContext(ctx, &n, qFolder, folder)
	}
	if err != nil {
		return 0, fmt.Errorf("store: count messages: %w", err)
	}
	return n, nil
}

// ListFolders returns every folder label present in the cache with its message
// count, biggest first. The "" folder is included when any message carries it:
// those are the messages whose labels resolved to nothing, and it is the
// caller's choice whether to show them as a separate entry or fold them into
// an "Unlabeled" row. Read-only.
func (s *Store) ListFolders(ctx context.Context) ([]FolderCount, error) {
	if s == nil || s.DB == nil {
		return nil, errors.New("store: not open")
	}
	const q = `SELECT folder, COUNT(*) AS messages
		FROM messages
		GROUP BY folder
		ORDER BY COUNT(*) DESC, folder ASC`
	var rows []FolderCount
	if err := s.DB.SelectContext(ctx, &rows, q); err != nil {
		return nil, fmt.Errorf("store: list folders: %w", err)
	}
	return rows, nil
}

// normalizeBrowsePaging applies the browse paging contract: a limit <= 0 becomes
// the default, an oversized limit is clamped, and a negative offset becomes 0.
func normalizeBrowsePaging(limit, offset int) (int, int) {
	if limit <= 0 {
		limit = browseDefaultLimit
	}
	if limit > browseMaxLimit {
		limit = browseMaxLimit
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}
