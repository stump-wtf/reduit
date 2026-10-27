// Package store — typed access to the embeddings table (SPEC-0008 "Vector
// Storage Keyed by Hash and Model", ADR-0015).
//
// The `embeddings` table has existed since the initial migration; this file is
// the first typed access to it, so the embed pipeline (#166) has something to
// call. Writes go through the single-writer pool like every other hot write
// path (see store.go, tx.go); reads use the multi-conn reader pool and stay
// concurrent under WAL. There are no LLM calls here: this layer stores and
// retrieves vectors, it never produces them.
//
// Rows are keyed by (hash, model) with no FK to messages, so an idempotent
// re-sync (ADR-0014) never wipes a vector, and two models coexist for one
// hash. That keying is also why MissingEmbeddings joins on hash rather than
// filtering messages: coverage is per model, so asking "what is missing for
// model X" must ignore vectors produced under any other model name.
//
// Governing: ADR-0015 (embeddings, vector backend), ADR-0014 (stable-hash
// keying), ADR-0006 (SQLite + WAL), SPEC-0008.
package store

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"strings"

	"github.com/jmoiron/sqlx"
)

// EmbedCandidate is one message that has no vector yet for the requested
// model, with the text the embedder would feed the model.
type EmbedCandidate struct {
	Hash    string `db:"hash"`
	Subject string `db:"subject"`
	Body    string `db:"body"`
}

// StoredEmbedding is one stored vector for a model, decoded and ready for a
// cosine scan.
type StoredEmbedding struct {
	Hash string
	Vec  []float32
}

// embeddingRow mirrors the columns a read needs from `embeddings`; the vec
// blob is decoded in Go by decodeVec so the on-disk contract lives in one
// place.
type embeddingRow struct {
	Hash string `db:"hash"`
	Dim  int    `db:"dim"`
	Vec  []byte `db:"vec"`
}

// encodeVec serializes a vector as little-endian float32, four bytes per
// element, element order preserved.
//
// THIS IS THE ON-DISK CONTRACT (ADR-0015). The bytes this writes are what the
// `embeddings.vec` column holds and what the brute-force scan decodes. Changing
// the byte order, the element width, or adding a header or normalization step
// silently orphans every vector already stored: the dim column still matches,
// so decodeVec stays quiet while cosine scores turn to nonsense. Any change
// here needs a migration that rewrites existing rows (or a model-name bump,
// since (hash, model) is the key and a new name re-embeds lazily).
//
// Vectors are finite float32s; UpsertEmbedding rejects the non-finite values
// before they get here.
func encodeVec(vec []float32) []byte {
	buf := make([]byte, 4*len(vec))
	for i, f := range vec {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(f))
	}
	return buf
}

// decodeVec reverses encodeVec for a vector declared `dim` elements wide. It
// errors on a byte count that disagrees with dim — a truncated or hand-edited
// blob would otherwise yield a short vector that silently scores against a
// full one — rather than decoding a partial result. The length check compares
// element counts, not dim*4: a corrupt dim near 2^62 would wrap that product
// and pass the old check straight into a huge allocation.
func decodeVec(buf []byte, dim int) ([]float32, error) {
	if dim < 0 {
		return nil, fmt.Errorf("store: decode vec: negative dim %d", dim)
	}
	if len(buf)%4 != 0 || len(buf)/4 != dim {
		return nil, fmt.Errorf("store: decode vec: %d bytes for dim %d (want 4 bytes per element)", len(buf), dim)
	}
	vec := make([]float32, dim)
	for i := range vec {
		vec[i] = math.Float32frombits(binary.LittleEndian.Uint32(buf[i*4:]))
	}
	return vec, nil
}

// upsertEmbedding writes one vector for (hash, model) on whatever executor the
// caller has: the writer pool for a one-shot write, or the open transaction so
// an embed batch commits with the cursor it advanced. dim is derived from the
// vector, never passed separately, so the two can never disagree.
//
// It rejects input that would store an unusable row rather than letting it
// land and skew scores later: a blank hash or model (a row no read can reach),
// an empty vector (dim 0 scores as a zero-length dot product), and NaN or
// ±Inf (one non-finite element makes the cosine of the whole pair NaN, which
// silently drops the message from results instead of failing loudly).
func upsertEmbedding(ctx context.Context, e execer, hash, model string, vec []float32) error {
	if strings.TrimSpace(hash) == "" {
		return fmt.Errorf("store: upsert embedding: empty hash")
	}
	if strings.TrimSpace(model) == "" {
		return fmt.Errorf("store: upsert embedding: empty model")
	}
	if len(vec) == 0 {
		return fmt.Errorf("store: upsert embedding: empty vector for hash %s", hash)
	}
	for i, f := range vec {
		if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
			return fmt.Errorf("store: upsert embedding: non-finite value at element %d for hash %s", i, hash)
		}
	}
	const q = `
        INSERT INTO embeddings (hash, model, dim, vec)
        VALUES (?, ?, ?, ?)
        ON CONFLICT(hash, model) DO UPDATE SET
            dim = excluded.dim,
            vec = excluded.vec`
	if _, err := e.ExecContext(ctx, q, hash, model, len(vec), encodeVec(vec)); err != nil {
		return fmt.Errorf("store: upsert embedding: %w", err)
	}
	return nil
}

// UpsertEmbedding stores vec for (hash, model) on the writer pool, creating the
// row or converging on the existing one. See upsertEmbedding.
func (s *Store) UpsertEmbedding(ctx context.Context, hash, model string, vec []float32) error {
	if s == nil || s.WriterDB() == nil {
		return errNotOpen
	}
	return upsertEmbedding(ctx, s.WriterDB(), hash, model, vec)
}

// UpsertEmbedding stores vec for (hash, model) within the transaction, so an
// embedder can commit a batch of vectors with the sync cursor it advanced.
func (t *Tx) UpsertEmbedding(ctx context.Context, hash, model string, vec []float32) error {
	return upsertEmbedding(ctx, t.tx, hash, model, vec)
}

// MissingEmbeddings returns messages that have no vector for `model`, newest
// first (capped at limit; a limit <= 0 applies the 500 default the other list
// reads use, so no caller issues an unbounded scan), so a fresh
// import becomes searchable before old mail. The order is total —
// `ts DESC, hash DESC`, matching the store's other newest-first read — so a
// caller paging by limit sees a stable batch boundary even when messages
// share a timestamp. The anti-join is per model: a
// message embedded under another model name still counts as missing here,
// which is what lets a second model be backfilled without touching the first.
// A blank model is an error, not "everything is missing": matching the write
// side, since an empty name is a caller bug rather than a data state.
//
// The read is two statements, not one (ADR-0026, #329): stage one picks the
// batch by hash, stage two fetches the text for exactly those hashes. Nothing
// indexes the corpus-wide `ts DESC, hash DESC` order, so one statement sorts
// the whole corpus on every call with every body in the sorter's records — and
// this is the read a backfill loops on, so the cost is multiplied by the number
// of batches. The split keeps the sorter's records down to (ts, hash) and
// answers the text from the UNIQUE index on messages.hash. The price is two
// read snapshots: a row deleted between the stages is skipped for this pass.
//
// Note the deliberate difference from the `status` tool (stats.go), which
// counts a message as embedded when ANY model has a vector for it. That count
// answers "how much of the corpus is searchable at all"; this one answers "what
// still needs work for this model". Both are correct for their caller — do not
// align them.
func (s *Store) MissingEmbeddings(ctx context.Context, model string, limit int) ([]EmbedCandidate, error) {
	if s == nil || s.DB == nil {
		return nil, errNotOpen
	}
	if strings.TrimSpace(model) == "" {
		return nil, fmt.Errorf("store: missing embeddings: empty model")
	}
	if limit <= 0 {
		limit = 500
	}
	var hashes []string
	if err := s.DB.SelectContext(ctx, &hashes, missingEmbeddingsPickSQL, model, limit); err != nil {
		return nil, fmt.Errorf("store: missing embeddings: %w", err)
	}
	if len(hashes) == 0 {
		return nil, nil
	}
	fetchSQL, args, err := missingEmbeddingsFetchSQL(hashes)
	if err != nil {
		return nil, fmt.Errorf("store: missing embeddings: %w", err)
	}
	var rows []EmbedCandidate
	if err := s.DB.SelectContext(ctx, &rows, s.DB.Rebind(fetchSQL), args...); err != nil {
		return nil, fmt.Errorf("store: missing embeddings: %w", err)
	}
	return orderEmbedCandidates(hashes, rows), nil
}

// missingEmbeddingsPickSQL is stage one of MissingEmbeddings: the newest-first
// batch of hashes with no vector for the model. It names only the columns the
// anti-join and the sort need, so the temp b-tree the ORDER BY forces carries
// (ts, hash) records and not the corpus's bodies (issue #329). It is a package
// constant so the plan test explains the statement the store issues.
const missingEmbeddingsPickSQL = `
        SELECT m.hash AS hash
        FROM messages m
        LEFT JOIN embeddings e ON e.hash = m.hash AND e.model = ?
        WHERE e.hash IS NULL
        ORDER BY m.ts DESC, m.hash DESC
        LIMIT ?`

// missingEmbeddingsFetchSQL is stage two of MissingEmbeddings: the text for
// exactly the hashes stage one picked. It is a function rather than inline SQL
// so the placeholder list and the plan test read the same statement the store
// issues.
func missingEmbeddingsFetchSQL(hashes []string) (string, []any, error) {
	q, args, err := sqlx.In(`
        SELECT hash AS hash, subject AS subject, body AS body
        FROM messages
        WHERE hash IN (?)`, hashes)
	if err != nil {
		return "", nil, err
	}
	return q, args, nil
}

// orderEmbedCandidates restores stage one's newest-first order over the rows
// stage two returns. The hash IN list is answered by the UNIQUE index on
// messages.hash, which yields hash order, not recency order — so without this
// a backfill would embed a batch oldest-hash-first and break the stable batch
// boundary the iterator promises.
//
// A hash the fetch did not return is dropped, not zero-filled: the row was
// deleted between the two stages (a mailbox removal, #207's cascade), and
// handing the embedder an empty subject and body for a message that no longer
// exists would write a vector no search can ever surface.
func orderEmbedCandidates(hashes []string, rows []EmbedCandidate) []EmbedCandidate {
	byHash := make(map[string]EmbedCandidate, len(rows))
	for _, r := range rows {
		byHash[r.Hash] = r
	}
	out := make([]EmbedCandidate, 0, len(hashes))
	for _, h := range hashes {
		if r, ok := byHash[h]; ok {
			out = append(out, r)
		}
	}
	return out
}

// AllEmbeddings returns every stored vector for `model`, decoded, for the
// brute-force cosine path (ADR-0015: sqlite-vec is an optimization on the
// access path, not a change to this contract, so the brute-force scan is what
// the store offers today).
//
// It materializes the model's whole corpus. That is fine at the corpus sizes
// ADR-0012's single-user local-first posture implies; when it is not, the
// replacement is an iterator or callback variant (AllEmbeddingsFunc/Yield) —
// keep this signature as the reference implementation so the two share one
// decoding path and callers have one place to look for the contract.
//
// A row whose blob disagrees with its dim column is an error, not a skipped
// row: silently dropping vectors would make recall look like it degraded on
// its own. A blank model is an error too — it can match no stored row, so an
// empty result would be indistinguishable from "nothing embedded yet".
func (s *Store) AllEmbeddings(ctx context.Context, model string) ([]StoredEmbedding, error) {
	if s == nil || s.DB == nil {
		return nil, errNotOpen
	}
	if strings.TrimSpace(model) == "" {
		return nil, fmt.Errorf("store: all embeddings: empty model")
	}
	const q = `SELECT hash, dim, vec FROM embeddings WHERE model = ? ORDER BY hash`
	var rows []embeddingRow
	if err := s.DB.SelectContext(ctx, &rows, q, model); err != nil {
		return nil, fmt.Errorf("store: all embeddings: %w", err)
	}
	out := make([]StoredEmbedding, 0, len(rows))
	for _, r := range rows {
		vec, err := decodeVec(r.Vec, r.Dim)
		if err != nil {
			return nil, fmt.Errorf("store: all embeddings: hash %s model %s: %w", r.Hash, model, err)
		}
		out = append(out, StoredEmbedding{Hash: r.Hash, Vec: vec})
	}
	return out, nil
}

// CountEmbedded reports how many rows exist for `model` — one per embedded
// message, since (hash, model) is the key — for progress reporting during a
// backfill. For the corpus-wide "how much is searchable" number, use the
// status stats (stats.go), which count a message with any model's vector.
// A blank model is an error, matching the write side.
func (s *Store) CountEmbedded(ctx context.Context, model string) (int64, error) {
	if s == nil || s.DB == nil {
		return 0, errNotOpen
	}
	if strings.TrimSpace(model) == "" {
		return 0, fmt.Errorf("store: count embedded: empty model")
	}
	const q = `SELECT COUNT(*) FROM embeddings WHERE model = ?`
	var n int64
	if err := s.DB.GetContext(ctx, &n, q, model); err != nil {
		return 0, fmt.Errorf("store: count embedded: %w", err)
	}
	return n, nil
}
