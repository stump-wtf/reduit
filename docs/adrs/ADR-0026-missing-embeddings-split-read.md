# ADR-0026: Missing-embeddings read is a two-stage query, index shape still open

- **Status:** proposed
- **Date:** 2026-10-27
- **Deciders:** Joe Stump (proposed by an automated build lane; not yet accepted)

## Context and Problem Statement

`MissingEmbeddings` is the iterator the embedding backfill (#166) drives in a
loop: each pass takes the newest `limit` messages that have no vector for a
model, and the loop repeats until the read comes back empty. Its single
statement — `SELECT hash, subject, body … ORDER BY m.ts DESC, m.hash DESC LIMIT ?`
— has no index that serves that ordering, so every pass scans the corpus and
sorts it, and the sorter's records carry each message's subject and body.
Measured on a synthetic 20k-message corpus with ~4 KB bodies, one call cost
about 185 ms, and the loop pays it once per batch: backfilling the corpus it
just imported is quadratic-ish in the number of batches (#329, found while
reviewing #328).

## Decision Drivers

- **The read is a driver, not a page.** Nothing here is a UI read; it runs in a
  loop over a corpus the user just imported, so per-call cost is multiplied by
  the number of batches.
- **The index shape is an open decision.** `idx_messages_folder_ts` (#327's
  migration, from #326) was landed with an explicit note that the corpus-wide
  ordering index is still undecided: a per-mailbox browse page wants a
  composite `(mailbox_id, folder, ts)`, which would supersede any single-column
  `messages(ts)` index added now. Choosing a shape here would pre-empt the
  review that owns it.
- **Correctness contract stays fixed.** The order must stay total
  (`ts DESC, hash DESC`) so a caller paging by `limit` sees a stable batch
  boundary, and the anti-join stays per model (#328).

## Considered Options

1. **Add `CREATE INDEX … ON messages(ts DESC)`.** One statement, and the plan
   shows an index walk instead of a sort. It is a schema migration on a hot
   path, and it picks the shape the #326 review deliberately left open.
2. **Two-stage read.** Stage one picks the batch by hash only
   (`ORDER BY ts DESC, hash DESC LIMIT ?`), so the sorter carries `(ts, hash)`
   records; stage two fetches subject and body for exactly those hashes, which
   SQLite answers with the existing UNIQUE index on `messages.hash`. No
   migration, no coupling to the deferred index decision.
3. **Leave the query alone and shrink batches.** Rejected — smaller batches
   mean more passes over the same corpus, which is the cost being paid.

## Decision Outcome

**Chosen: option 2, the two-stage read.** Stage one names only the columns the
anti-join and the ordering need; stage two is a hash-index lookup for the
picked batch, and the store re-imposes stage one's order in Go because the
index answers in hash order. A hash whose row disappeared between the two
stages (a mailbox removal) is dropped rather than emitted with empty text, so
the backfill never writes a vector for a message that no longer exists.

### Consequences

**Positive**

- The corpus sort stops carrying message text; on the 20k corpus above a call
  drops from ~185 ms to ~39 ms, and a backfill run stops being dominated by
  bodies it will discard anyway.
- No migration and no new index, so the read does not pre-empt the index-shape
  decision the #326 review kept open.
- The acceptance bar for #329 is provable in a test: stage one's SQL names no
  text column, and stage two's plan is an index walk.

**Negative**

- This is a constant-factor win, not an asymptotic one: stage one still scans
  and sorts the corpus, now over narrow records. The corpus-wide index remains
  the real fix and is still open.
- Two statements are two read snapshots under WAL, so a row deleted between
  them is silently skipped for that pass — correct for an iterator that a
  later pass re-runs, but it is no longer one atomic read.
- The store must keep the reorder step correct; if stage one's key ever stops
  being unique, the reordering would need to change with it.

**Operational**

- If the #326 index decision lands a composite `(mailbox_id, folder, ts)` or a
  corpus-wide `messages(ts)` index, stage one should be re-explained with
  `EXPLAIN QUERY PLAN` and the two stages reconsidered: with an ordering index,
  one statement is again the cheaper shape.
