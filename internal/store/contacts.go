// Package store — contact materialization for sync (SPEC-0002).
//
// Every distinct sender/recipient address sync sees is upserted into
// contact_identifiers; an address with no existing contact mints a fresh
// contacts row (UUIDv7). This materializes the contact layer SPEC-0011 (contact
// facts) and the TUI read from. Manual merge of contacts is SPEC-0011's
// `reduit contacts merge`, out of scope here.
//
// Governing: SPEC-0002 REQ "Contact Materialization", ADR-0006.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// ContactInput is a correspondent the sync engine saw on a message — an email
// address and, when the header carried one, a display name.
type ContactInput struct {
	Address     string
	DisplayName string
}

// normalizeAddress canonicalizes an email address for identity comparison so
// "Joe@Example.com" and "joe@example.com " do not mint two contacts. Email is
// case-insensitive in practice for Proton addresses, and surrounding whitespace
// is never significant.
func normalizeAddress(address string) string {
	return strings.ToLower(strings.TrimSpace(address))
}

// upsertContactIdentifier ensures a contact_identifiers row for address exists
// and returns the contact id it is linked to. It is idempotent and never
// creates a second contact for a known address (SPEC-0002 "Known address reuses
// its contact"):
//
//   - If the address already exists, its existing contact is reused; the
//     contact's display_name is backfilled only if it was empty and a name is
//     now available (never overwritten).
//   - If the address is new, a fresh contacts row (UUIDv7) is created and the
//     identifier linked to it (SPEC-0002 "New address creates a contact").
//
// An empty address is a no-op (returns "", nil) — some headers carry a display
// name with no parseable address, and that should not fail the message.
//
// The write converges under concurrent callers. The public
// Store.UpsertContactIdentifier runs on the single-connection writer pool but
// outside a transaction, so two goroutines can interleave between the lookup
// and the insert: both lookups miss, both mint a contact. The identifier insert
// is therefore INSERT … ON CONFLICT(address) DO NOTHING, and a caller whose
// insert changed no rows lost the race: it discards the contact it just minted
// and returns the winner instead of failing on idx_contact_identifiers_address.
// That keeps "a known address reuses its contact" true under races, and it
// removes the orphaned contacts row the losing insert used to leave behind.
//
// The display-name backfill needs no such treatment: it is an idempotent UPDATE
// that only fires while display_name is still empty, so racing callers either
// write the same name or find the column filled and change nothing.
func upsertContactIdentifier(ctx context.Context, e execer, address, displayName string) (string, error) {
	addr := normalizeAddress(address)
	if addr == "" {
		return "", nil
	}
	name := strings.TrimSpace(displayName)

	const insertIdentifier = `
        INSERT INTO contact_identifiers (contact_id, address)
        VALUES (?, ?)
        ON CONFLICT(address) DO NOTHING`

	contactID, err := lookupContactIdentifier(ctx, e, addr)
	switch {
	case err == nil:
		// Known address: reuse its contact. Backfill the name only if empty.
		if err := backfillContactName(ctx, e, contactID, name); err != nil {
			return "", err
		}
		return contactID, nil
	case errors.Is(err, sql.ErrNoRows):
		// New address: mint a contact and link the identifier.
		id, genErr := newID()
		if genErr != nil {
			return "", genErr
		}
		if _, err := e.ExecContext(ctx,
			`INSERT INTO contacts (id, display_name) VALUES (?, ?)`, id, name); err != nil {
			return "", fmt.Errorf("store: insert contact: %w", err)
		}
		res, err := e.ExecContext(ctx, insertIdentifier, id, addr)
		if err != nil {
			return "", fmt.Errorf("store: insert contact identifier: %w", err)
		}
		won, err := rowsChanged(res)
		if err != nil {
			return "", fmt.Errorf("store: insert contact identifier: %w", err)
		}
		if won {
			return id, nil
		}
		// Someone linked the address between our lookup and our insert. Reuse
		// their contact and drop the one we minted, which nothing references.
		winner, err := lookupContactIdentifier(ctx, e, addr)
		if err != nil {
			return "", fmt.Errorf("store: lookup raced contact identifier: %w", err)
		}
		if _, err := e.ExecContext(ctx, `DELETE FROM contacts WHERE id = ?`, id); err != nil {
			return "", fmt.Errorf("store: delete losing contact: %w", err)
		}
		if err := backfillContactName(ctx, e, winner, name); err != nil {
			return "", err
		}
		return winner, nil
	default:
		return "", fmt.Errorf("store: lookup contact identifier: %w", err)
	}
}

// lookupContactIdentifier returns the contact id address is linked to, or
// sql.ErrNoRows when the address is unknown.
func lookupContactIdentifier(ctx context.Context, e execer, address string) (string, error) {
	var contactID string
	if err := e.GetContext(ctx, &contactID,
		`SELECT contact_id FROM contact_identifiers WHERE address = ?`, address); err != nil {
		return "", err
	}
	return contactID, nil
}

// backfillContactName gives contactID its display name only while that column
// is still empty, so a name already recorded is never overwritten. It is a
// no-op when there is no name to record.
func backfillContactName(ctx context.Context, e execer, contactID, displayName string) error {
	if displayName == "" {
		return nil
	}
	if _, err := e.ExecContext(ctx,
		`UPDATE contacts SET display_name = ? WHERE id = ? AND display_name = ''`,
		displayName, contactID); err != nil {
		return fmt.Errorf("store: backfill contact name: %w", err)
	}
	return nil
}

// rowsChanged reports whether an execer result wrote at least one row.
func rowsChanged(res sql.Result) (bool, error) {
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

// UpsertContactIdentifier materializes a contact for address on the writer pool
// and returns the linked contact id. See upsertContactIdentifier.
func (s *Store) UpsertContactIdentifier(ctx context.Context, address, displayName string) (string, error) {
	if s == nil || s.WriterDB() == nil {
		return "", errNotOpen
	}
	return upsertContactIdentifier(ctx, s.WriterDB(), address, displayName)
}

// UpsertContactIdentifier materializes a contact for address within the
// transaction and returns the linked contact id.
func (t *Tx) UpsertContactIdentifier(ctx context.Context, address, displayName string) (string, error) {
	return upsertContactIdentifier(ctx, t.tx, address, displayName)
}
