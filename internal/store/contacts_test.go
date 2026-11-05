package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"strings"
	"sync"
	"testing"
)

// TestContactMaterialization: a new address creates one contact + identifier; a
// known address reuses it without creating a second contact (SPEC-0002
// "Contact Materialization").
func TestContactMaterialization(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	ctx := context.Background()

	// New address → one contact, one identifier.
	id1, err := st.UpsertContactIdentifier(ctx, "alice@example.com", "Alice")
	if err != nil {
		t.Fatalf("first upsert: %v", err)
	}
	if id1 == "" {
		t.Fatal("empty contact id for new address")
	}
	if got := countRows(t, st, "contacts"); got != 1 {
		t.Errorf("contacts=%d, want 1", got)
	}
	if got := countRows(t, st, "contact_identifiers"); got != 1 {
		t.Errorf("identifiers=%d, want 1", got)
	}

	// Same address again → reuse, no new rows. Case/space-insensitive.
	id2, err := st.UpsertContactIdentifier(ctx, "  Alice@Example.com ", "")
	if err != nil {
		t.Fatalf("second upsert: %v", err)
	}
	if id2 != id1 {
		t.Errorf("known address minted a new contact: %q != %q", id2, id1)
	}
	if got := countRows(t, st, "contacts"); got != 1 {
		t.Errorf("contacts grew: %d, want 1", got)
	}
	if got := countRows(t, st, "contact_identifiers"); got != 1 {
		t.Errorf("identifiers grew: %d, want 1", got)
	}

	// A different address → a distinct contact.
	id3, err := st.UpsertContactIdentifier(ctx, "bob@example.com", "Bob")
	if err != nil {
		t.Fatalf("third upsert: %v", err)
	}
	if id3 == id1 {
		t.Error("distinct address shared a contact")
	}
	if got := countRows(t, st, "contacts"); got != 2 {
		t.Errorf("contacts=%d, want 2", got)
	}
}

// TestContactNameBackfill: a name is backfilled only when the contact's
// display_name was empty; an existing name is never overwritten.
func TestContactNameBackfill(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	ctx := context.Background()

	// First seen with no name.
	id, err := st.UpsertContactIdentifier(ctx, "carol@example.com", "")
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	// Later seen with a name → backfilled.
	if _, err := st.UpsertContactIdentifier(ctx, "carol@example.com", "Carol"); err != nil {
		t.Fatalf("backfill upsert: %v", err)
	}
	var name string
	if err := st.DB.GetContext(ctx, &name, `SELECT display_name FROM contacts WHERE id = ?`, id); err != nil {
		t.Fatalf("read name: %v", err)
	}
	if name != "Carol" {
		t.Errorf("name not backfilled: %q", name)
	}
	// Seen again with a different name → NOT overwritten.
	if _, err := st.UpsertContactIdentifier(ctx, "carol@example.com", "Caroline"); err != nil {
		t.Fatalf("re-upsert: %v", err)
	}
	if err := st.DB.GetContext(ctx, &name, `SELECT display_name FROM contacts WHERE id = ?`, id); err != nil {
		t.Fatalf("read name 2: %v", err)
	}
	if name != "Carol" {
		t.Errorf("existing name overwritten: %q", name)
	}
}

// TestContactEmptyAddressNoOp: an empty/whitespace address writes nothing and
// does not error (headers may carry a name with no parseable address).
func TestContactEmptyAddressNoOp(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	ctx := context.Background()

	id, err := st.UpsertContactIdentifier(ctx, "   ", "No Address")
	if err != nil {
		t.Fatalf("empty address errored: %v", err)
	}
	if id != "" {
		t.Errorf("empty address returned id %q", id)
	}
	if got := countRows(t, st, "contacts"); got != 0 {
		t.Errorf("contacts created for empty address: %d", got)
	}
}

// contactRaceExecer is a stub execer that models the contacts and
// contact_identifiers tables (including the UNIQUE index on address) closely
// enough to replay the interleave #235 describes. afterMiss runs inside the
// window a non-transactional upsert leaves open between its lookup and its
// inserts, so a second caller can win the address there without the test
// depending on goroutine timing.
type contactRaceExecer struct {
	contacts    map[string]string // contact id -> display name
	identifiers map[string]string // address -> contact id
	afterMiss   func()
}

func newContactRaceExecer() *contactRaceExecer {
	return &contactRaceExecer{
		contacts:    map[string]string{},
		identifiers: map[string]string{},
	}
}

func (f *contactRaceExecer) GetContext(_ context.Context, dest any, query string, args ...any) error {
	if !strings.HasPrefix(query, "SELECT contact_id FROM contact_identifiers") {
		return fmt.Errorf("contactRaceExecer: unexpected query %q", query)
	}
	if id, ok := f.identifiers[args[0].(string)]; ok {
		*(dest.(*string)) = id
		return nil
	}
	if f.afterMiss != nil {
		run := f.afterMiss
		f.afterMiss = nil
		run()
	}
	return sql.ErrNoRows
}

func (f *contactRaceExecer) ExecContext(_ context.Context, query string, args ...any) (sql.Result, error) {
	q := strings.ToLower(strings.Join(strings.Fields(query), " "))
	switch {
	case strings.HasPrefix(q, "insert into contacts"):
		id, name := args[0].(string), args[1].(string)
		if _, dup := f.contacts[id]; dup {
			return nil, fmt.Errorf("UNIQUE constraint failed: contacts.id")
		}
		f.contacts[id] = name
		return driver.RowsAffected(1), nil

	case strings.HasPrefix(q, "insert into contact_identifiers"):
		id, addr := args[0].(string), args[1].(string)
		if _, taken := f.identifiers[addr]; taken {
			if strings.Contains(q, "on conflict(address) do nothing") {
				return driver.RowsAffected(0), nil
			}
			return nil, fmt.Errorf("UNIQUE constraint failed: contact_identifiers.address")
		}
		if _, known := f.contacts[id]; !known {
			return nil, fmt.Errorf("FOREIGN KEY constraint failed")
		}
		f.identifiers[addr] = id
		return driver.RowsAffected(1), nil

	case strings.HasPrefix(q, "delete from contacts"):
		delete(f.contacts, args[0].(string))
		return driver.RowsAffected(1), nil

	case strings.HasPrefix(q, "update contacts set display_name"):
		name, id := args[0].(string), args[1].(string)
		if f.contacts[id] == "" {
			f.contacts[id] = name
		}
		return driver.RowsAffected(1), nil
	}
	return nil, fmt.Errorf("contactRaceExecer: unexpected statement %q", query)
}

// runContactRace runs two upserts of the same address so the winner's lands
// entirely inside the loser's lookup-to-insert window. It returns the id each
// caller got and the rows left behind.
func runContactRace(t *testing.T, winnerName, loserName string) (winnerID, loserID string, f *contactRaceExecer, err error) {
	t.Helper()
	ctx := context.Background()
	f = newContactRaceExecer()

	var winnerErr error
	f.afterMiss = func() {
		winnerID, winnerErr = upsertContactIdentifier(ctx, f, "race@example.com", winnerName)
	}
	loserID, err = upsertContactIdentifier(ctx, f, "Race@Example.com ", loserName)
	if winnerErr != nil {
		return winnerID, loserID, f, winnerErr
	}
	return winnerID, loserID, f, err
}

// TestContactIdentifierInterleave: the non-transactional path issues two
// statements on the shared writer, so two callers can both miss the lookup and
// both try to link the address. The loser must converge on the winner's contact
// instead of failing on the UNIQUE index, and must not leave its minted contact
// behind (SPEC-0002 "Known address reuses its contact").
func TestContactIdentifierInterleave(t *testing.T) {
	t.Parallel()

	t.Run("same name", func(t *testing.T) {
		winnerID, loserID, f, err := runContactRace(t, "Racer", "Racer")
		if err != nil {
			t.Fatalf("interleaved upsert: %v", err)
		}
		if loserID != winnerID {
			t.Errorf("loser returned contact %q, want winner %q", loserID, winnerID)
		}
		if len(f.contacts) != 1 {
			t.Errorf("contacts=%d, want 1 (loser left an orphan)", len(f.contacts))
		}
		if len(f.identifiers) != 1 {
			t.Errorf("identifiers=%d, want 1", len(f.identifiers))
		}
		if got := f.identifiers["race@example.com"]; got != winnerID {
			t.Errorf("address linked to %q, want winner %q", got, winnerID)
		}
	})

	t.Run("loser carries the name the winner minted without", func(t *testing.T) {
		winnerID, loserID, f, err := runContactRace(t, "", "Racer")
		if err != nil {
			t.Fatalf("interleaved upsert: %v", err)
		}
		if loserID != winnerID {
			t.Errorf("loser returned contact %q, want winner %q", loserID, winnerID)
		}
		if len(f.contacts) != 1 {
			t.Errorf("contacts=%d, want 1 (loser left an orphan)", len(f.contacts))
		}
		if f.contacts[winnerID] != "Racer" {
			t.Errorf("winner name not backfilled: %q", f.contacts[winnerID])
		}
	})
}

// TestContactIdentifierConcurrentSmoke: concurrent public upserts of one
// address on a live store converge on one contact with no errors. Run under
// -race (make test) so a writer-pool regression that reintroduces the
// interleaving shows up here too.
func TestContactIdentifierConcurrentSmoke(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	ctx := context.Background()

	const callers = 20
	ids := make([]string, callers)
	errs := make([]error, callers)

	var wg sync.WaitGroup
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ids[i], errs[i] = st.UpsertContactIdentifier(ctx, " Racer@Example.com ", "Racer")
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d: %v", i, err)
		}
	}
	for i, id := range ids {
		if id == "" {
			t.Fatalf("caller %d got an empty contact id", i)
		}
		if id != ids[0] {
			t.Errorf("caller %d minted contact %q, want %q", i, id, ids[0])
		}
	}
	if got := countRows(t, st, "contacts"); got != 1 {
		t.Errorf("contacts=%d, want 1", got)
	}
	if got := countRows(t, st, "contact_identifiers"); got != 1 {
		t.Errorf("contact_identifiers=%d, want 1", got)
	}
}
