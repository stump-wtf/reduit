package store

// Read-shape tests for MissingEmbeddings (issue #329).
//
// The backfill driver calls this read in a loop, so its cost per call is the
// thing under test, not only its results. SQLite has no index that serves
// `ORDER BY m.ts DESC, m.hash DESC` across the whole corpus (the index shape is
// still deferred — ADR-0026), so the read is split: a newest-first pick that
// names only the hash, then the text for exactly those hashes by hash. These
// tests pin that shape — the pick must never name the text columns, and the
// fetch must be answered by the hash index — because a future "simplification"
// back into one statement would quietly put the corpus bodies back into the
// sorter.

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
)

// queryPlan runs EXPLAIN QUERY PLAN and returns the detail column, one line per
// plan node. EXPLAIN QUERY PLAN returns id/parent/notused/detail, so the row is
// scanned untyped (same approach as the browse plan test).
func queryPlan(t *testing.T, st *Store, q string, args ...any) string {
	t.Helper()
	rows, err := st.DB.QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+q, args...)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var plan strings.Builder
	for rows.Next() {
		row := map[string]any{}
		if err := sqlx.MapScan(rows, row); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		fmt.Fprintf(&plan, "%v\n", row["detail"])
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("plan rows: %v", err)
	}
	return plan.String()
}

// TestMissingEmbeddingsPickSortsWithoutTheBodies: the acceptance condition for
// stage one. The corpus sort must carry the pick's key columns only, so a
// 20k-message corpus sorts (ts, hash) records instead of dragging every
// message's subject and body through a temp b-tree on every call.
func TestMissingEmbeddingsPickSortsWithoutTheBodies(t *testing.T) {
	t.Parallel()
	for _, column := range []string{"subject", "body"} {
		if strings.Contains(missingEmbeddingsPickSQL, column) {
			t.Errorf("the newest-first pick names %s, so the sort drags it through the temp b-tree; keep stage one hash-only and let the fetch stage read the text. Pick SQL: %s",
				column, missingEmbeddingsPickSQL)
		}
	}
	st := newTestStore(t)
	if plan := queryPlan(t, st, missingEmbeddingsPickSQL, "bge-m3", 10); !strings.Contains(plan, "TEMP B-TREE") {
		t.Logf("pick plan (no temp b-tree means an index now serves the order, which ADR-0026 has not decided yet):\n%s", plan)
	}
}

// TestMissingEmbeddingsFetchIsAnIndexWalk: the acceptance condition for stage
// two. The text is fetched by hash, so SQLite walks the UNIQUE index on
// messages.hash for the picked batch rather than scanning the corpus again.
func TestMissingEmbeddingsFetchIsAnIndexWalk(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	q, args, err := missingEmbeddingsFetchSQL([]string{"a", "b", "c"})
	if err != nil {
		t.Fatalf("build fetch: %v", err)
	}
	plan := queryPlan(t, st, st.DB.Rebind(q), args...)
	if !strings.Contains(plan, "SEARCH messages USING") || !strings.Contains(plan, "(hash=?)") {
		t.Errorf("hash fetch is not an index walk, plan:\n%s", plan)
	}
}

// TestMissingEmbeddingsMatchesTheSingleStatementReference: the split read must
// return exactly what one `ORDER BY ts DESC, hash DESC LIMIT n` statement
// returned — same rows, same order, and each candidate's own text. Ordering is
// the property at risk: stage two is answered in hash order by the index, so a
// missing reorder would embed a batch oldest-first.
func TestMissingEmbeddingsMatchesTheSingleStatementReference(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	seedMailbox(t, st, testMailboxID, "joe@example.com")
	ctx := context.Background()

	// 200 messages, three of them sharing a timestamp so the hash tie-break is
	// exercised, plus two models' vectors so the anti-join has work to do.
	const n = 200
	base := baseTime()
	want := make([]string, 0, n)
	for i := 0; i < n; i++ {
		ts := base.Add(time.Duration(i) * time.Minute)
		if i >= 190 {
			ts = base.Add(time.Duration(190) * time.Minute)
		}
		hash := seedEmbedMessage(t, st, fmt.Sprintf("m%03d", i), ts)
		want = append(want, hash)
	}
	for _, h := range want[:20] {
		if err := st.UpsertEmbedding(ctx, h, "bge-m3", []float32{0.5}); err != nil {
			t.Fatalf("seed embedding: %v", err)
		}
	}
	for _, h := range want[20:30] {
		if err := st.UpsertEmbedding(ctx, h, "other-model", []float32{0.5}); err != nil {
			t.Fatalf("seed other-model embedding: %v", err)
		}
	}

	const referenceSQL = `
        SELECT m.hash AS hash, m.subject AS subject, m.body AS body
        FROM messages m
        LEFT JOIN embeddings e ON e.hash = m.hash AND e.model = ?
        WHERE e.hash IS NULL
        ORDER BY m.ts DESC, m.hash DESC
        LIMIT ?`
	var reference []EmbedCandidate
	if err := st.DB.SelectContext(ctx, &reference, referenceSQL, "bge-m3", 25); err != nil {
		t.Fatalf("reference read: %v", err)
	}
	got, err := st.MissingEmbeddings(ctx, "bge-m3", 25)
	if err != nil {
		t.Fatalf("MissingEmbeddings: %v", err)
	}
	if len(got) != len(reference) {
		t.Fatalf("split read returned %d rows, reference returned %d", len(got), len(reference))
	}
	for i := range got {
		if got[i] != reference[i] {
			t.Errorf("row %d: split read %+v, reference %+v", i, got[i], reference[i])
		}
	}
}

// TestOrderEmbedCandidatesKeepsPickOrderAndDropsGoneRows: unit test of the
// reordering stage. Rows arrive in hash order and a row deleted between the
// stages is absent; the output must follow the pick order and carry no
// half-populated candidate.
func TestOrderEmbedCandidatesKeepsPickOrderAndDropsGoneRows(t *testing.T) {
	t.Parallel()
	picked := []string{"newest", "middle", "deleted", "oldest"}
	fetched := []EmbedCandidate{
		{Hash: "oldest", Subject: "s-oldest", Body: "b-oldest"},
		{Hash: "middle", Subject: "s-middle", Body: "b-middle"},
		{Hash: "newest", Subject: "s-newest", Body: "b-newest"},
	}

	got := orderEmbedCandidates(picked, fetched)
	want := []string{"newest", "middle", "oldest"}
	if len(got) != len(want) {
		t.Fatalf("got %d candidates %+v, want %v", len(got), got, want)
	}
	for i, h := range want {
		if got[i].Hash != h {
			t.Errorf("candidate %d = %q, want %q (pick order must survive the fetch)", i, got[i].Hash, h)
		}
		if got[i].Subject != "s-"+h || got[i].Body != "b-"+h {
			t.Errorf("candidate %q carries %+v, want its own text", h, got[i])
		}
	}
}
