package signin

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/aiviarium/magpie/api"
)

// Passkey is a passkey an account signs in with.
type Passkey struct {
	ID         []byte
	Name       string
	Credential webauthn.Credential
	CreatedAt  time.Time
	LastUsed   *time.Time
}

// Credential is a way an account signs in, as its holder sees it.
type Credential struct {
	// ID is a passkey's credential id in base64url, or "password".
	ID        string
	Kind      string // "passkey" or "password"
	Name      string
	CreatedAt time.Time
	LastUsed  *time.Time
}

// passwordID is the password's Credential.ID.
const passwordID = "password"

// AccountQuery is which accounts Accounts lists.
type AccountQuery struct {
	Text            string
	IncludeInactive bool
	// After is the next of the previous page.
	After string
	Limit int
}

// CredentialLifetime is how long a link that adds a credential lasts.
const CredentialLifetime = 10 * time.Minute

func addPasskey(ctx context.Context, tx pgx.Tx, account [16]byte, p Passkey, now time.Time) error {
	b, err := json.Marshal(p.Credential)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO magpie.passkeys (id, account, name, credential, created_at) VALUES ($1, $2, $3, $4, $5)`,
		p.ID, account, p.Name, b, now)
	return err
}

// LoginTaken reports whether an account other than except signs in with
// login.
func (s *pgStore) LoginTaken(ctx context.Context, login string, except [16]byte) (bool, error) {
	var taken bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM magpie.accounts WHERE login = $1 AND id <> $2)`, login, except).Scan(&taken)
	return taken, err
}

// Passkeys returns an account's passkeys.
func (s *pgStore) Passkeys(ctx context.Context, account [16]byte) ([]Passkey, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, name, credential, created_at, last_used FROM magpie.passkeys WHERE account = $1 ORDER BY created_at`, account)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Passkey, error) {
		var p Passkey
		var b []byte
		if err := r.Scan(&p.ID, &p.Name, &b, &p.CreatedAt, &p.LastUsed); err != nil {
			return p, err
		}
		return p, json.Unmarshal(b, &p.Credential)
	})
}

// UsePasskey records a sign-in with a passkey: its new state, and the
// account's sign-in, which clears a pause of its password.
func (s *pgStore) UsePasskey(ctx context.Context, account [16]byte, c webauthn.Credential, now time.Time) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := one(tx.Exec(ctx, `UPDATE magpie.passkeys SET credential = $3, last_used = $4 WHERE id = $1 AND account = $2`, c.ID, account, b, now)); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE magpie.accounts SET failures = 0, locked_until = NULL, last_sign_in = $2 WHERE id = $1`, account, now)
		return err
	})
}

// Accounts lists accounts, oldest first: their ids are UUIDv7.
func (s *pgStore) Accounts(ctx context.Context, q AccountQuery) ([]Account, string, error) {
	limit := q.Limit
	if limit <= 0 || limit > 200 {
		limit = 200
	}
	var after [16]byte
	if q.After != "" {
		b, err := hex.DecodeString(q.After)
		if err != nil || len(b) != 16 {
			return nil, "", fmt.Errorf("the cursor %q is not one of Accounts.list: %w", q.After, api.ErrInvalid)
		}
		after = [16]byte(b)
	}
	text := "%" + strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(strings.TrimSpace(q.Text)) + "%"
	rows, err := s.pool.Query(ctx, `SELECT `+accountCols+` FROM magpie.accounts a JOIN magpie.users u ON u.id = a.id
		WHERE a.id > $1 AND ($2 OR a.active) AND (u.name ILIKE $3 OR coalesce(a.login, '') ILIKE $3 OR coalesce(u.email, '') ILIKE $3)
		ORDER BY a.id LIMIT $4`, after, q.IncludeInactive, text, limit+1)
	if err != nil {
		return nil, "", err
	}
	as, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Account, error) { return scanAccount(r) })
	if err != nil || len(as) <= limit {
		return as, "", err
	}
	return as[:limit], as[limit-1].Subject(), nil
}

// keepAdmin refuses, with api.ErrPrecondition, a change that leaves no
// active administrator: id stops being one. It locks the administrators'
// rows, so two such changes take turns.
func keepAdmin(ctx context.Context, tx pgx.Tx, id [16]byte) error {
	rows, err := tx.Query(ctx, `SELECT a.id FROM magpie.accounts a JOIN magpie.users u ON u.id = a.id
		WHERE a.role = 'admin' AND a.active AND NOT u.disabled FOR UPDATE OF a`)
	if err != nil {
		return err
	}
	admins, err := pgx.CollectRows(rows, pgx.RowTo[[16]byte])
	if err != nil {
		return err
	}
	if len(admins) == 1 && admins[0] == id {
		return fmt.Errorf("this is the last active administrator: %w", api.ErrPrecondition)
	}
	return nil
}

// change runs f on an account that exists and returns it afterwards.
func (s *pgStore) change(ctx context.Context, id [16]byte, f func(tx pgx.Tx, a Account) error) (Account, error) {
	var out Account
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		a, err := s.account(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := f(tx, a); err != nil {
			return err
		}
		out, err = s.account(ctx, tx, id)
		return err
	})
	return out, err
}

// SetRole changes an account's role; the last active administrator stays
// one.
func (s *pgStore) SetRole(ctx context.Context, id [16]byte, role Role) (Account, error) {
	return s.change(ctx, id, func(tx pgx.Tx, a Account) error {
		if role != Admin {
			if err := keepAdmin(ctx, tx, id); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `UPDATE magpie.accounts SET role = $2 WHERE id = $1`, id, string(role))
		return err
	})
}

// SetActive lets an account sign in, which needs a credential, or stops
// it and ends its sessions; the last active administrator stays active.
func (s *pgStore) SetActive(ctx context.Context, id [16]byte, active bool) (Account, error) {
	return s.change(ctx, id, func(tx pgx.Tx, a Account) error {
		if active {
			var has bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM magpie.passwords WHERE account = $1)
				OR EXISTS (SELECT 1 FROM magpie.passkeys WHERE account = $1)`, id).Scan(&has); err != nil {
				return err
			}
			if !has {
				return fmt.Errorf("the account has no way to sign in yet; its invite makes one: %w", api.ErrPrecondition)
			}
		} else {
			if err := keepAdmin(ctx, tx, id); err != nil {
				return err
			}
			if err := endSessions(ctx, tx, id); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `UPDATE magpie.accounts SET active = $2 WHERE id = $1`, id, active)
		return err
	})
}

// Unlock ends a pause of an account's password.
func (s *pgStore) Unlock(ctx context.Context, id [16]byte) (Account, error) {
	return s.change(ctx, id, func(tx pgx.Tx, a Account) error {
		_, err := tx.Exec(ctx, `UPDATE magpie.accounts SET failures = 0, locked_until = NULL WHERE id = $1`, id)
		return err
	})
}

// Remove deletes an account with its credentials, sessions and links, and
// disables its user record, which stays for history.
func (s *pgStore) Remove(ctx context.Context, id [16]byte) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := s.account(ctx, tx, id); err != nil {
			return err
		}
		if err := keepAdmin(ctx, tx, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM magpie.accounts WHERE id = $1`, id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE magpie.users SET disabled = true WHERE id = $1`, id)
		return err
	})
}

// Credentials returns an account's ways to sign in.
func (s *pgStore) Credentials(ctx context.Context, account [16]byte) ([]Credential, error) {
	ps, err := s.Passkeys(ctx, account)
	if err != nil {
		return nil, err
	}
	out := make([]Credential, 0, len(ps)+1)
	for _, p := range ps {
		out = append(out, Credential{ID: base64.RawURLEncoding.EncodeToString(p.ID), Kind: "passkey", Name: p.Name, CreatedAt: p.CreatedAt, LastUsed: p.LastUsed})
	}
	c := Credential{ID: passwordID, Kind: "password", Name: "Password"}
	err = s.pool.QueryRow(ctx, `SELECT created_at, last_used FROM magpie.passwords WHERE account = $1`, account).Scan(&c.CreatedAt, &c.LastUsed)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	return append(out, c), nil
}

// RemoveCredential removes one of an account's ways to sign in; the last
// one stays.
func (s *pgStore) RemoveCredential(ctx context.Context, account [16]byte, id string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// The account's row is the lock two removals take turns on.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM magpie.accounts WHERE id = $1 FOR UPDATE`, account); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM magpie.passkeys WHERE account = $1) + (SELECT count(*) FROM magpie.passwords WHERE account = $1)`,
			account).Scan(&n); err != nil {
			return err
		}
		var tag pgconn.CommandTag
		var err error
		if id == passwordID {
			tag, err = tx.Exec(ctx, `DELETE FROM magpie.passwords WHERE account = $1`, account)
		} else {
			raw, derr := base64.RawURLEncoding.DecodeString(id)
			if derr != nil {
				return errNotFound
			}
			tag, err = tx.Exec(ctx, `DELETE FROM magpie.passkeys WHERE account = $1 AND id = $2`, account, raw)
		}
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errNotFound
		}
		if n <= 1 {
			return fmt.Errorf("this is the last way to sign in; add another first: %w", api.ErrPrecondition)
		}
		return nil
	})
}

// apiErr turns the store's not found into api.ErrNotFound.
func apiErr(err error) error {
	if errors.Is(err, errNotFound) {
		return api.ErrNotFound
	}
	return err
}

// AccountOf is the account a principal of this issuer names.
func (i *Issuer) AccountOf(principal string) ([16]byte, bool) {
	sub, ok := strings.CutPrefix(principal, "user:")
	sub, ok2 := strings.CutSuffix(sub, "@"+i.o.IssuerID)
	b, err := hex.DecodeString(sub)
	if !ok || !ok2 || err != nil || len(b) != 16 {
		return [16]byte{}, false
	}
	return [16]byte(b), true
}

// Account returns an account.
func (i *Issuer) Account(ctx context.Context, id [16]byte) (Account, error) {
	a, err := i.store.Account(ctx, id)
	return a, apiErr(err)
}

// Accounts lists accounts.
func (i *Issuer) Accounts(ctx context.Context, q AccountQuery) ([]Account, string, error) {
	return i.store.Accounts(ctx, q)
}

// SetRole changes an account's role.
func (i *Issuer) SetRole(ctx context.Context, id [16]byte, role Role) (Account, error) {
	if role != Admin && role != Member {
		return Account{}, fmt.Errorf("the role %q is not admin or member: %w", role, api.ErrInvalid)
	}
	a, err := i.store.SetRole(ctx, id, role)
	return a, apiErr(err)
}

// SetActive lets an account sign in, or stops it.
func (i *Issuer) SetActive(ctx context.Context, id [16]byte, active bool) (Account, error) {
	a, err := i.store.SetActive(ctx, id, active)
	return a, apiErr(err)
}

// Unlock ends a pause of an account's password.
func (i *Issuer) Unlock(ctx context.Context, id [16]byte) (Account, error) {
	a, err := i.store.Unlock(ctx, id)
	return a, apiErr(err)
}

// Remove deletes an account; its user record stays, disabled.
func (i *Issuer) Remove(ctx context.Context, id [16]byte) error {
	return apiErr(i.store.Remove(ctx, id))
}

// Credentials returns an account's ways to sign in.
func (i *Issuer) Credentials(ctx context.Context, id [16]byte) ([]Credential, error) {
	return i.store.Credentials(ctx, id)
}

// RemoveCredential removes one of an account's ways to sign in.
func (i *Issuer) RemoveCredential(ctx context.Context, account [16]byte, id string) error {
	return apiErr(i.store.RemoveCredential(ctx, account, id))
}

// CredentialLink makes a link, lasting CredentialLifetime, that adds a
// credential to an account.
func (i *Issuer) CredentialLink(ctx context.Context, account [16]byte, by string) (Invited, error) {
	return i.invite(ctx, NewInvite{Kind: KindCredential, Account: account, By: by}, CredentialLifetime)
}
