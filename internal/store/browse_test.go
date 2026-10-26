package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
)

// Folder labels used by the browse corpus. browseUnlabeledFolder is the ""
// folder: messages whose labels resolved to nothing, which the index must keep
// visible rather than drop.
const (
	browseInbox     = "Inbox"
	browseSent      = "Sent"
	browseArchive   = "Archive"
	browseUnlabeled = ""
)

// seedBrowseCorpus writes 30 messages across three folders plus 3 with no
// folder, each with a distinct timestamp, and returns them in the order they
// were written: browseCorpusSize rows in all. The last two share a timestamp on
// purpose: it is what lets the tests assert the `hash DESC` tiebreak instead of
// just `ts DESC`.
func seedBrowseCorpus(t *testing.T, st *Store) []MessageRow {
	t.Helper()
	ctx := context.Background()
	seedMailbox(t, st, testMailboxID, "joe@example.com")

	var rows []MessageRow
	base := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	add := func(folder string, n int, minuteOffset int) {
		for i := range n {
			rows = append(rows, MessageRow{
				MailboxID: testMailboxID,
				ProtonID:  folder + "-p" + itoa(minuteOffset+i),
				Timestamp: base.Add(time.Duration(minuteOffset+i) * time.Minute),
				Sender:    "sender" + itoa(minuteOffset+i) + "@example.com",
				Subject:   "message " + itoa(minuteOffset+i) + " in " + orNone(folder),
				Folder:    folder,
			})
		}
	}
	add(browseInbox, 12, 0)
	add(browseSent, 10, 100)
	add(browseArchive, 8, 200)
	add(browseUnlabeled, 3, 300)
	// Two same-timestamp rows: the ordering tiebreak must decide between them.
	rows = append(rows,
		MessageRow{MailboxID: testMailboxID, ProtonID: "tie-a", Timestamp: base.Add(400 * time.Minute),
			Sender: "tie@example.com", Subject: "tie A", Folder: browseInbox},
		MessageRow{MailboxID: testMailboxID, ProtonID: "tie-b", Timestamp: base.Add(400 * time.Minute),
			Sender: "tie@example.com", Subject: "tie B", Folder: browseInbox},
	)

	for _, m := range rows {
		if _, err := st.UpsertMessage(ctx, m); err != nil {
			t.Fatalf("seed message %s: %v", m.ProtonID, err)
		}
	}
	return rows
}

// browseCorpusSize is the seeded corpus: 12 Inbox + 10 Sent + 8 Archive + 3
// unlabeled + the 2 tied rows seedBrowseCorpus appends.
const browseCorpusSize = 35

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}

func orNone(folder string) string {
	if folder == "" {
		return "none"
	}
	return folder
}

// hashes returns the summaries' hashes, for set comparisons.
func hashes(rows []MessageSummary) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.Hash
	}
	return out
}

func TestListMessagesOrderedNewestFirst(t *testing.T) {
	st := newTestStore(t)
	seedBrowseCorpus(t, st)
	ctx := context.Background()

	rows, err := st.ListMessages(ctx, "", 0, 0)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(rows) != browseCorpusSize {
		t.Fatalf("ListMessages returned %d rows, want %d", len(rows), browseCorpusSize)
	}
	for i := 1; i < len(rows); i++ {
		if rows[i-1].Ts.Before(rows[i].Ts) {
			t.Fatalf("row %d (%s) is newer than row %d (%s): not ts DESC",
				i, rows[i].Ts, i-1, rows[i-1].Ts)
		}
		if rows[i-1].Ts.Equal(rows[i].Ts) && rows[i-1].Hash < rows[i].Hash {
			t.Fatalf("equal timestamps at %d/%d not hash DESC: %s then %s",
				i-1, i, rows[i-1].Hash, rows[i].Hash)
		}
	}
	// Index rows stay light: the newest row still carries the metadata a browse
	// renders without a body fetch.
	if rows[0].Hash == "" || rows[0].Sender == "" || rows[0].Ts.IsZero() {
		t.Errorf("top row is missing index metadata: %+v", rows[0])
	}
}

func TestListMessagesFolderFilter(t *testing.T) {
	st := newTestStore(t)
	seedBrowseCorpus(t, st)
	ctx := context.Background()

	for _, want := range []struct {
		folder string
		count  int
	}{
		{browseInbox, 14}, // 12 plus the two tied rows
		{browseSent, 10},
		{browseArchive, 8},
	} {
		rows, err := st.ListMessages(ctx, want.folder, 0, 0)
		if err != nil {
			t.Fatalf("ListMessages(%q): %v", want.folder, err)
		}
		if len(rows) != want.count {
			t.Errorf("ListMessages(%q) returned %d rows, want %d", want.folder, len(rows), want.count)
		}
		for _, r := range rows {
			if r.Folder != want.folder {
				t.Fatalf("ListMessages(%q) returned a row from %q", want.folder, r.Folder)
			}
		}
		n, err := st.CountMessages(ctx, want.folder)
		if err != nil {
			t.Fatalf("CountMessages(%q): %v", want.folder, err)
		}
		if int(n) != len(rows) {
			t.Errorf("CountMessages(%q) = %d, but ListMessages returned %d rows", want.folder, n, len(rows))
		}
	}
}

func TestListMessagesPagesDoNotOverlap(t *testing.T) {
	st := newTestStore(t)
	seedBrowseCorpus(t, st)
	ctx := context.Background()

	full, err := st.ListMessages(ctx, browseInbox, 0, 0)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	page1, err := st.ListMessages(ctx, browseInbox, 5, 0)
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	page2, err := st.ListMessages(ctx, browseInbox, 5, 5)
	if err != nil {
		t.Fatalf("page 2: %v", err)
	}
	if len(page1) != 5 || len(page2) != 5 {
		t.Fatalf("page sizes = %d/%d, want 5/5", len(page1), len(page2))
	}
	seen := map[string]bool{}
	for _, h := range hashes(page1) {
		seen[h] = true
	}
	for _, h := range hashes(page2) {
		if seen[h] {
			t.Fatalf("page 2 repeats a hash from page 1: %s", h)
		}
	}
	// Paging is a window on the same ordering, not a different one.
	if got, want := hashes(append(append([]MessageSummary{}, page1...), page2...)), hashes(full[:10]); !equalStrings(got, want) {
		t.Errorf("pages 1-2 differ from the first 10 rows of the full listing")
	}
	// A page past the end is empty, not an error.
	tail, err := st.ListMessages(ctx, browseInbox, 5, 1000)
	if err != nil {
		t.Fatalf("page past end: %v", err)
	}
	if len(tail) != 0 {
		t.Errorf("page past end returned %d rows, want 0", len(tail))
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestListMessagesEmptyFolderMeansAll(t *testing.T) {
	st := newTestStore(t)
	seedBrowseCorpus(t, st)
	ctx := context.Background()

	// folder == "" is "no filter": the browse-all case, so it includes the
	// messages that carry no folder at all.
	all, err := st.ListMessages(ctx, browseUnlabeled, 0, 0)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(all) != browseCorpusSize {
		t.Fatalf("browse-all returned %d rows, want %d", len(all), browseCorpusSize)
	}
	var unlabeled int
	for _, r := range all {
		if r.Folder == browseUnlabeled {
			unlabeled++
		}
	}
	if unlabeled != 3 {
		t.Errorf("browse-all carried %d unlabeled rows, want 3", unlabeled)
	}
	n, err := st.CountMessages(ctx, browseUnlabeled)
	if err != nil {
		t.Fatalf("CountMessages: %v", err)
	}
	if int(n) != len(all) {
		t.Errorf("CountMessages(\"\") = %d, browse-all returned %d rows", n, len(all))
	}
}

func TestListMessagesLimitRules(t *testing.T) {
	st := newTestStore(t)
	seedBrowseCorpus(t, st)
	ctx := context.Background()

	rows, err := st.ListMessages(ctx, browseInbox, 3, 0)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(rows) != 3 {
		t.Errorf("limit 3 returned %d rows, want 3", len(rows))
	}
	// limit <= 0 and a negative offset fall back to the defaults.
	if rows, err := st.ListMessages(ctx, "", -1, -5); err != nil {
		t.Fatalf("ListMessages with negative paging: %v", err)
	} else if len(rows) != browseCorpusSize {
		t.Errorf("limit -1 returned %d rows, want the whole corpus at the default limit", len(rows))
	}
	if limit, offset := normalizeBrowsePaging(0, 0); limit != browseDefaultLimit || offset != 0 {
		t.Errorf("normalizeBrowsePaging(0, 0) = %d/%d, want %d/0", limit, offset, browseDefaultLimit)
	}
	if limit, _ := normalizeBrowsePaging(browseMaxLimit+500, 0); limit != browseMaxLimit {
		t.Errorf("oversized limit = %d, want the %d cap", limit, browseMaxLimit)
	}
}

func TestCountMessagesEmptyCache(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	if n, err := st.CountMessages(ctx, browseInbox); err != nil {
		t.Fatalf("CountMessages: %v", err)
	} else if n != 0 {
		t.Errorf("CountMessages on an empty cache = %d, want 0", n)
	}
}

func TestListFoldersCountsEveryFolderIncludingEmpty(t *testing.T) {
	st := newTestStore(t)
	seedBrowseCorpus(t, st)

	folders, err := st.ListFolders(context.Background())
	if err != nil {
		t.Fatalf("ListFolders: %v", err)
	}
	byName := map[string]int64{}
	var total int64
	for _, f := range folders {
		byName[f.Folder] = f.Messages
		total += f.Messages
	}
	if total != browseCorpusSize {
		t.Errorf("folder counts sum to %d, want %d (every message is in exactly one folder)", total, browseCorpusSize)
	}
	for folder, want := range map[string]int64{
		browseInbox: 14, browseSent: 10, browseArchive: 8, browseUnlabeled: 3,
	} {
		if got := byName[folder]; got != want {
			t.Errorf("ListFolders()[%q] = %d, want %d", folder, got, want)
		}
	}
	if _, ok := byName[browseUnlabeled]; !ok {
		t.Error("ListFolders dropped the \"\" folder: unlabeled messages would be invisible to the TUI")
	}
	// Biggest first, deterministic on ties.
	for i := 1; i < len(folders); i++ {
		if folders[i-1].Messages < folders[i].Messages {
			t.Fatalf("folders not ordered by count DESC at %d: %+v", i, folders)
		}
		if folders[i-1].Messages == folders[i].Messages && folders[i-1].Folder > folders[i].Folder {
			t.Fatalf("equal folder counts not ordered by label ASC at %d: %+v", i, folders)
		}
	}
}

func TestListFoldersEmptyCache(t *testing.T) {
	st := newTestStore(t)
	folders, err := st.ListFolders(context.Background())
	if err != nil {
		t.Fatalf("ListFolders on an empty cache: %v", err)
	}
	if len(folders) != 0 {
		t.Errorf("ListFolders on an empty cache returned %+v, want none", folders)
	}
}

func TestBrowseReadsRequireOpenStore(t *testing.T) {
	var st *Store
	ctx := context.Background()
	if _, err := st.ListMessages(ctx, "", 0, 0); err == nil || !strings.Contains(err.Error(), "store: not open") {
		t.Errorf("ListMessages on a nil store = %v, want %q", err, "store: not open")
	}
	if _, err := st.CountMessages(ctx, browseInbox); err == nil || !strings.Contains(err.Error(), "store: not open") {
		t.Errorf("CountMessages on a nil store = %v, want %q", err, "store: not open")
	}
	if _, err := st.ListFolders(ctx); err == nil || !strings.Contains(err.Error(), "store: not open") {
		t.Errorf("ListFolders on a nil store = %v, want %q", err, "store: not open")
	}
}

func TestBrowseFolderTsIndexExists(t *testing.T) {
	st := newTestStore(t)
	var name string
	err := st.DB.GetContext(context.Background(), &name,
		`SELECT name FROM sqlite_master WHERE type = 'index' AND name = 'idx_messages_folder_ts'`)
	if err != nil {
		t.Fatalf("idx_messages_folder_ts missing from the schema, so a folder page scans the whole table: %v", err)
	}
	// EXPLAIN QUERY PLAN returns id/parent/notused/detail, so scan it untyped
	// with sqlx.MapScan instead of a struct sqlx would demand every column for.
	rows, err := st.DB.QueryContext(context.Background(),
		`EXPLAIN QUERY PLAN SELECT hash FROM messages WHERE folder = 'Inbox' ORDER BY ts DESC, hash DESC LIMIT 10`)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var explained strings.Builder
	for rows.Next() {
		row := map[string]any{}
		if err := sqlx.MapScan(rows, row); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		fmt.Fprintf(&explained, "%v\n", row["detail"])
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("plan rows: %v", err)
	}
	if !strings.Contains(explained.String(), "idx_messages_folder_ts") {
		t.Errorf("folder page does not use idx_messages_folder_ts, plan: %s", explained.String())
	}
}
