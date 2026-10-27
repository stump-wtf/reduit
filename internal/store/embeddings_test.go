package store

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"testing"
	"time"
)

// baseTime is a fixed reference timestamp so tests control message recency
// without depending on the wall clock.
func baseTime() time.Time { return time.Unix(1700000000, 0).UTC() }

// seedEmbedMessage writes one message with an explicit timestamp and returns
// its stable hash, so a test can control recency for the newest-first ordering.
func seedEmbedMessage(t *testing.T, st *Store, protonID string, ts time.Time) string {
	t.Helper()
	res, err := st.UpsertMessage(context.Background(), MessageRow{
		MailboxID: testMailboxID,
		ProtonID:  protonID,
		Timestamp: ts,
		Sender:    "alice@example.com",
		Subject:   "Subject " + protonID,
		Body:      "Body " + protonID,
		Folder:    "Inbox",
	})
	if err != nil {
		t.Fatalf("upsert message %s: %v", protonID, err)
	}
	return res.Hash
}

func hashesOf(cands []EmbedCandidate) []string {
	out := make([]string, 0, len(cands))
	for _, c := range cands {
		out = append(out, c.Hash)
	}
	return out
}

// TestEmbedVecRoundTrip pins the on-disk encoding (encodeVec): little-endian
// float32, four bytes per element, element order preserved. This is the
// contract the `embeddings.vec` column holds (ADR-0015), so it is asserted byte
// by byte, not just as a round trip.
func TestEmbedVecRoundTrip(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		vec  []float32
	}{
		{"single", []float32{1.0}},
		{"mixed", []float32{0, -0.5, 1, 3.25, 1e-8, 1e8}},
		{"zeros", []float32{0, 0, 0}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := encodeVec(tc.vec)
			if len(buf) != 4*len(tc.vec) {
				t.Fatalf("encoded %d bytes, want %d", len(buf), 4*len(tc.vec))
			}
			got, err := decodeVec(buf, len(tc.vec))
			if err != nil {
				t.Fatalf("decodeVec: %v", err)
			}
			if len(got) != len(tc.vec) {
				t.Fatalf("decoded %d elements, want %d", len(got), len(tc.vec))
			}
			for i := range tc.vec {
				if got[i] != tc.vec[i] {
					t.Errorf("element %d = %v, want %v", i, got[i], tc.vec[i])
				}
			}
		})
	}
	// Byte order is part of the contract, so check one element's raw bytes:
	// float32(1.0) is 0x3f800000, written low byte first.
	if got := encodeVec([]float32{1.0}); !bytes.Equal(got, []byte{0x00, 0x00, 0x80, 0x3f}) {
		t.Errorf("encodeVec(1.0) = % x, want 00 00 80 3f (little-endian)", got)
	}
	if got := binary.LittleEndian.Uint32(encodeVec([]float32{-2.5})); got != math.Float32bits(-2.5) {
		t.Errorf("element not little-endian float32: %#x", got)
	}
}

// TestDecodeVecRejectsMismatchedBlob: the dim column is the declared length, so
// a blob that disagrees with it is corruption and must surface rather than
// decode into a short vector that scores against a full one.
func TestDecodeVecRejectsMismatchedBlob(t *testing.T) {
	t.Parallel()
	if _, err := decodeVec([]byte{0, 0, 0x80, 0x3f, 0}, 2); err == nil {
		t.Error("decodeVec accepted a truncated blob")
	}
	if _, err := decodeVec([]byte{0, 0, 0x80, 0x3f}, 2); err == nil {
		t.Error("decodeVec accepted extra trailing bytes")
	}
	if _, err := decodeVec(nil, -1); err == nil {
		t.Error("decodeVec accepted a negative dim")
	}
	// A corrupt dim near 2^62 used to wrap dim*4 to 0 and pass the length
	// check, handing a zero-length blob to a huge allocation. The element
	// count comparison must refuse it with an error, not panic.
	for _, dim := range []int{1 << 62, math.MaxInt64} {
		if _, err := decodeVec(nil, dim); err == nil {
			t.Errorf("decodeVec accepted an absurd dim %d on an empty blob", dim)
		}
	}
	vec, err := decodeVec(nil, 0)
	if err != nil || len(vec) != 0 {
		t.Errorf("decodeVec(nil, 0) = %v, %v; want empty, nil", vec, err)
	}
}

// TestUpsertEmbeddingRejectsPoisonInput: rows that no read can reach (blank
// hash/model) and vectors that would silently break cosine (empty, NaN, Inf)
// are refused and write nothing.
func TestUpsertEmbeddingRejectsPoisonInput(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	seedMailbox(t, st, testMailboxID, "joe@example.com")
	ctx := context.Background()
	hash := seedEmbedMessage(t, st, "m1", time.Unix(1700000000, 0).UTC())

	cases := []struct {
		name  string
		hash  string
		model string
		vec   []float32
	}{
		{"empty vector", hash, "m-3em", nil},
		{"empty vector slice", hash, "m-3em", []float32{}},
		{"NaN element", hash, "m-3em", []float32{0.1, float32(math.NaN())}},
		{"positive infinity", hash, "m-3em", []float32{float32(math.Inf(1))}},
		{"negative infinity", hash, "m-3em", []float32{0.5, float32(math.Inf(-1))}},
		{"blank hash", "   ", "m-3em", []float32{0.5}},
		{"blank hash and model", "", "", []float32{0.5}},
		{"blank model", hash, "  ", []float32{0.5}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := st.UpsertEmbedding(ctx, tc.hash, tc.model, tc.vec); err == nil {
				t.Errorf("UpsertEmbedding(%q, %q, %v) = nil, want error", tc.hash, tc.model, tc.vec)
			}
		})
	}
	if got := countRows(t, st, "embeddings"); got != 0 {
		t.Errorf("rejected writes left %d rows, want 0", got)
	}
	if n, err := st.CountEmbedded(ctx, "m-3em"); err != nil || n != 0 {
		t.Errorf("CountEmbedded = %d, %v; want 0, nil", n, err)
	}
}

// TestEmbeddingReadsRefuseBlankModel: the reads demand a model just like the
// write does. An empty name matches no stored row, so a silent empty answer
// would read as "nothing embedded yet", and a blank-model MissingEmbeddings
// would report every message as missing — caller bugs, not data states.
func TestEmbeddingReadsRefuseBlankModel(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	seedMailbox(t, st, testMailboxID, "joe@example.com")
	ctx := context.Background()
	for _, model := range []string{"", "   "} {
		if _, err := st.MissingEmbeddings(ctx, model, 0); err == nil {
			t.Errorf("MissingEmbeddings(%q) = nil error, want error", model)
		}
		if _, err := st.AllEmbeddings(ctx, model); err == nil {
			t.Errorf("AllEmbeddings(%q) = nil error, want error", model)
		}
		if _, err := st.CountEmbedded(ctx, model); err == nil {
			t.Errorf("CountEmbedded(%q) = nil error, want error", model)
		}
	}
}

// TestEmbeddingsConvergeNotDuplicate: (hash, model) is the primary key, so a
// re-embed converges on the row instead of growing the table, and two models
// for one hash coexist (SPEC-0008 "Two models coexist for one message").
func TestEmbeddingsConvergeNotDuplicate(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	seedMailbox(t, st, testMailboxID, "joe@example.com")
	ctx := context.Background()
	hash := seedEmbedMessage(t, st, "m1", time.Unix(1700000000, 0).UTC())

	if err := st.UpsertEmbedding(ctx, hash, "m-3em", []float32{1, 2}); err != nil {
		t.Fatalf("first upsert: %v", err)
	}
	if err := st.UpsertEmbedding(ctx, hash, "m-3em", []float32{3, 4, 5}); err != nil {
		t.Fatalf("re-upsert: %v", err)
	}
	if got := countRows(t, st, "embeddings"); got != 1 {
		t.Fatalf("re-upsert grew the table: %d rows, want 1", got)
	}
	all, err := st.AllEmbeddings(ctx, "m-3em")
	if err != nil {
		t.Fatalf("AllEmbeddings: %v", err)
	}
	if len(all) != 1 {
		t.Fatalf("AllEmbeddings returned %d rows, want 1", len(all))
	}
	if len(all[0].Vec) != 3 || all[0].Vec[0] != 3 || all[0].Vec[2] != 5 {
		t.Errorf("re-upsert did not converge the vector: %v", all[0].Vec)
	}
	if all[0].Hash != hash {
		t.Errorf("hash = %q, want %q", all[0].Hash, hash)
	}

	// dim is derived from the vector, so the stored dim must agree with it.
	var dim int
	if err := st.DB.GetContext(ctx, &dim, `SELECT dim FROM embeddings WHERE hash = ? AND model = ?`, hash, "m-3em"); err != nil {
		t.Fatalf("read dim: %v", err)
	}
	if dim != 3 {
		t.Errorf("stored dim = %d, want 3", dim)
	}

	// A second model for the same hash is a separate row, and each model's
	// vector is readable on its own.
	if err := st.UpsertEmbedding(ctx, hash, "bge-m3", []float32{7, 8}); err != nil {
		t.Fatalf("second model: %v", err)
	}
	if got := countRows(t, st, "embeddings"); got != 2 {
		t.Errorf("embeddings rows = %d, want 2", got)
	}
	other, err := st.AllEmbeddings(ctx, "bge-m3")
	if err != nil {
		t.Fatalf("AllEmbeddings(bge-m3): %v", err)
	}
	if len(other) != 1 || len(other[0].Vec) != 2 || other[0].Vec[1] != 8 {
		t.Errorf("second model vector wrong: %+v", other)
	}
}

// TestMissingEmbeddingsExcludesEmbeddedPerModel: the iterator is per model, so
// a vector under one model name does not mark the message covered for another,
// and results are newest-first so fresh mail becomes searchable first.
func TestMissingEmbeddingsExcludesEmbeddedPerModel(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	seedMailbox(t, st, testMailboxID, "joe@example.com")
	ctx := context.Background()

	base := time.Unix(1700000000, 0).UTC()
	oldest := seedEmbedMessage(t, st, "m-old", base)
	middle := seedEmbedMessage(t, st, "m-mid", base.Add(time.Hour))
	newest := seedEmbedMessage(t, st, "m-new", base.Add(2*time.Hour))

	// Only the middle message is embedded under m-3em.
	if err := st.UpsertEmbedding(ctx, middle, "m-3em", []float32{0.5, 0.25}); err != nil {
		t.Fatalf("embed middle: %v", err)
	}

	got, err := st.MissingEmbeddings(ctx, "m-3em", 0)
	if err != nil {
		t.Fatalf("MissingEmbeddings: %v", err)
	}
	want := []string{newest, oldest} // newest-first
	if len(got) != len(want) {
		t.Fatalf("MissingEmbeddings returned %d rows %+v, want %v", len(got), got, want)
	}
	for i := range want {
		if got[i].Hash != want[i] {
			t.Errorf("position %d = %s, want %s (newest-first)", i, got[i].Hash, want[i])
		}
	}
	if got[0].Subject != "Subject m-new" || got[0].Body != "Body m-new" {
		t.Errorf("candidate text not returned: %+v", got[0])
	}

	// The other model has no vectors at all, so it still needs every message.
	all, err := st.MissingEmbeddings(ctx, "bge-m3", 0)
	if err != nil {
		t.Fatalf("MissingEmbeddings(bge-m3): %v", err)
	}
	if len(all) != 3 {
		t.Errorf("model separation broken: %d missing for an unembedded model, want 3 (%v)", len(all), hashesOf(all))
	}

	// Embedding the rest empties the iterator for this model...
	for _, h := range []string{newest, oldest} {
		if err := st.UpsertEmbedding(ctx, h, "m-3em", []float32{1}); err != nil {
			t.Fatalf("embed %s: %v", h, err)
		}
	}
	none, err := st.MissingEmbeddings(ctx, "m-3em", 0)
	if err != nil {
		t.Fatalf("MissingEmbeddings after backfill: %v", err)
	}
	if len(none) != 0 {
		t.Errorf("re-running the iterator is not a no-op: %v", hashesOf(none))
	}
	// ...while the second model is untouched (SPEC-0008 "Two models coexist").
	still, err := st.MissingEmbeddings(ctx, "bge-m3", 0)
	if err != nil {
		t.Fatalf("MissingEmbeddings(bge-m3) again: %v", err)
	}
	if len(still) != 3 {
		t.Errorf("bge-m3 coverage changed under another model: %d missing, want 3", len(still))
	}
}

// TestMissingEmbeddingsHonorsLimit: the limit caps the batch so an embed run
// never pulls the whole corpus at once.
func TestMissingEmbeddingsHonorsLimit(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	seedMailbox(t, st, testMailboxID, "joe@example.com")
	ctx := context.Background()

	base := time.Unix(1700000000, 0).UTC()
	seedEmbedMessage(t, st, "m1", base)
	seedEmbedMessage(t, st, "m2", base.Add(time.Hour))
	seedEmbedMessage(t, st, "m3", base.Add(2*time.Hour))

	got, err := st.MissingEmbeddings(ctx, "m-3em", 2)
	if err != nil {
		t.Fatalf("MissingEmbeddings: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("limit 2 returned %d rows, want 2", len(got))
	}
}

// TestMissingEmbeddingsOrderIsTotal: messages sharing a timestamp still come
// back in one deterministic order (hash DESC on the tie, matching the store's
// other newest-first read), so a caller paging by limit does not see rows
// move between batch boundaries.
func TestMissingEmbeddingsOrderIsTotal(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	seedMailbox(t, st, testMailboxID, "joe@example.com")
	ctx := context.Background()

	same := baseTime()
	h1 := seedEmbedMessage(t, st, "tie-a", same)
	h2 := seedEmbedMessage(t, st, "tie-b", same)

	first, err := st.MissingEmbeddings(ctx, "m-3em", 0)
	if err != nil {
		t.Fatalf("MissingEmbeddings: %v", err)
	}
	second, err := st.MissingEmbeddings(ctx, "m-3em", 0)
	if err != nil {
		t.Fatalf("MissingEmbeddings again: %v", err)
	}
	gotFirst, gotSecond := hashesOf(first), hashesOf(second)
	if len(gotFirst) != len(gotSecond) {
		t.Fatalf("row count differs between calls: %d then %d", len(gotFirst), len(gotSecond))
	}
	for i := range gotFirst {
		if gotFirst[i] != gotSecond[i] {
			t.Fatalf("same-timestamp rows moved between calls: %v then %v", gotFirst, gotSecond)
		}
	}
	want := []string{h1, h2}
	if h1 < h2 {
		want = []string{h2, h1}
	}
	for i := range want {
		if first[i].Hash != want[i] {
			t.Errorf("position %d = %s, want %s (hash DESC on the ts tie)", i, first[i].Hash, want[i])
		}
	}
}

// TestAllEmbeddingsRoundTripsThroughSQLite: what the brute-force scan reads
// back is element-for-element what was written, per model, and a corrupt row
// (blob disagreeing with its dim) is an error rather than a silently dropped
// vector.
func TestAllEmbeddingsRoundTripsThroughSQLite(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	seedMailbox(t, st, testMailboxID, "joe@example.com")
	ctx := context.Background()

	h1 := seedEmbedMessage(t, st, "m1", baseTime())
	h2 := seedEmbedMessage(t, st, "m2", baseTime().Add(time.Hour))
	vec := []float32{-1.5, 0, 0.25, 4096}
	if err := st.UpsertEmbedding(ctx, h1, "m-3em", vec); err != nil {
		t.Fatalf("embed m1: %v", err)
	}
	if err := st.UpsertEmbedding(ctx, h2, "bge-m3", []float32{9}); err != nil {
		t.Fatalf("embed m2: %v", err)
	}

	got, err := st.AllEmbeddings(ctx, "m-3em")
	if err != nil {
		t.Fatalf("AllEmbeddings: %v", err)
	}
	if len(got) != 1 || got[0].Hash != h1 {
		t.Fatalf("AllEmbeddings = %+v, want one row for %s", got, h1)
	}
	if len(got[0].Vec) != len(vec) {
		t.Fatalf("decoded %d elements, want %d", len(got[0].Vec), len(vec))
	}
	for i := range vec {
		if got[0].Vec[i] != vec[i] {
			t.Errorf("element %d = %v, want %v", i, got[0].Vec[i], vec[i])
		}
	}

	if n, err := st.CountEmbedded(ctx, "m-3em"); err != nil || n != 1 {
		t.Errorf("CountEmbedded(m-3em) = %d, %v; want 1, nil", n, err)
	}
	if n, err := st.CountEmbedded(ctx, "bge-m3"); err != nil || n != 1 {
		t.Errorf("CountEmbedded(bge-m3) = %d, %v; want 1, nil", n, err)
	}
	if n, err := st.CountEmbedded(ctx, "unused-model"); err != nil || n != 0 {
		t.Errorf("CountEmbedded(unused-model) = %d, %v; want 0, nil", n, err)
	}
	empty, err := st.AllEmbeddings(ctx, "unused-model")
	if err != nil {
		t.Fatalf("AllEmbeddings(unused-model): %v", err)
	}
	if len(empty) != 0 {
		t.Errorf("unknown model returned %d rows, want 0", len(empty))
	}

	// Corrupt a row behind the API's back: the blob holds 4 elements (16 bytes)
	// but dim now claims 5.
	if _, err := st.WriterDB().ExecContext(ctx,
		`UPDATE embeddings SET dim = 5 WHERE hash = ? AND model = ?`, h1, "m-3em"); err != nil {
		t.Fatalf("corrupt row: %v", err)
	}
	if _, err := st.AllEmbeddings(ctx, "m-3em"); err == nil {
		t.Error("AllEmbeddings accepted a row whose blob disagrees with its dim")
	}
}

// TestEmbeddingsTxWrapper: the Tx form runs the same SQL inside the caller's
// transaction, so a batch commits with whatever else the transaction does and
// leaves nothing behind when it rolls back.
func TestEmbeddingsTxWrapper(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	seedMailbox(t, st, testMailboxID, "joe@example.com")
	ctx := context.Background()
	hash := seedEmbedMessage(t, st, "m1", baseTime())

	if err := st.WithTx(ctx, func(ctx context.Context, tx *Tx) error {
		return tx.UpsertEmbedding(ctx, hash, "m-3em", []float32{2, 3})
	}); err != nil {
		t.Fatalf("WithTx commit: %v", err)
	}
	if n, err := st.CountEmbedded(ctx, "m-3em"); err != nil || n != 1 {
		t.Fatalf("CountEmbedded after commit = %d, %v; want 1, nil", n, err)
	}

	rollback := errors.New("boom")
	if err := st.WithTx(ctx, func(ctx context.Context, tx *Tx) error {
		if err := tx.UpsertEmbedding(ctx, hash, "other-model", []float32{1}); err != nil {
			return err
		}
		return rollback
	}); err == nil {
		t.Fatal("WithTx swallowed the rollback error")
	}
	if n, err := st.CountEmbedded(ctx, "other-model"); err != nil || n != 0 {
		t.Errorf("rolled-back embed left %d rows (%v), want 0", n, err)
	}
}

// TestEmbeddingsNotOpen: every entry point degrades with the package's
// not-open error instead of panicking on a Store that never opened.
func TestEmbeddingsNotOpen(t *testing.T) {
	t.Parallel()
	var st *Store
	ctx := context.Background()
	if err := st.UpsertEmbedding(ctx, "h", "m", []float32{1}); err != errNotOpen {
		t.Errorf("UpsertEmbedding on nil Store = %v, want errNotOpen", err)
	}
	if _, err := st.MissingEmbeddings(ctx, "m", 10); err != errNotOpen {
		t.Errorf("MissingEmbeddings on nil Store = %v, want errNotOpen", err)
	}
	if _, err := st.AllEmbeddings(ctx, "m"); err != errNotOpen {
		t.Errorf("AllEmbeddings on nil Store = %v, want errNotOpen", err)
	}
	if _, err := st.CountEmbedded(ctx, "m"); err != errNotOpen {
		t.Errorf("CountEmbedded on nil Store = %v, want errNotOpen", err)
	}
}

// TestEmbeddingsCoverageMatchesStatsSemantics: this story must not change what
// `status` counts. Stats counts a message as embedded when ANY model has a
// vector for it; MissingEmbeddings is per model. Both readings are asserted on
// the same rows so the difference stays deliberate.
func TestEmbeddingsCoverageMatchesStatsSemantics(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	seedMailbox(t, st, testMailboxID, "joe@example.com")
	ctx := context.Background()

	h1 := seedEmbedMessage(t, st, "m1", baseTime())
	h2 := seedEmbedMessage(t, st, "m2", baseTime().Add(time.Hour))
	if err := st.UpsertEmbedding(ctx, h1, "bge-m3", []float32{0.5}); err != nil {
		t.Fatalf("embed: %v", err)
	}

	stats, err := st.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.Messages != 2 || stats.Embedded != 1 {
		t.Errorf("Stats = %+v, want 2 messages / 1 embedded", stats)
	}
	for model, want := range map[string]int{"m-3em": 2, "bge-m3": 1} {
		missing, err := st.MissingEmbeddings(ctx, model, 0)
		if err != nil {
			t.Fatalf("MissingEmbeddings(%s): %v", model, err)
		}
		if len(missing) != want {
			t.Errorf("MissingEmbeddings(%s) = %d, want %d", model, len(missing), want)
		}
	}
	// CountEmbedded counts rows per model, so one model embedded on both
	// messages reports 2 even though Stats.Embedded stays 1 for the corpus.
	if err := st.UpsertEmbedding(ctx, h2, "bge-m3", []float32{0.25}); err != nil {
		t.Fatalf("embed second: %v", err)
	}
	if n, err := st.CountEmbedded(ctx, "bge-m3"); err != nil || n != 2 {
		t.Errorf("CountEmbedded(bge-m3) = %d, %v; want 2, nil", n, err)
	}
	stats, err = st.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats again: %v", err)
	}
	if stats.Embedded != 2 {
		t.Errorf("Stats.Embedded = %d, want 2", stats.Embedded)
	}
}
