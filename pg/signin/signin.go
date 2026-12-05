// Package signin is signin.Storage on Postgres: the accounts, their
// credentials, sessions, authorization requests, refresh tokens, device
// codes and signing keys in Magpie's database.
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
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/internal/ids"
	"github.com/aiviarium/magpie/signin"
)

// Storage keeps the sign-in's state in Pool.
type Storage struct {
	Pool *pgxpool.Pool
}

var _ signin.Storage = Storage{}

const accountCols = `a.id, u.name, coalesce(a.login, ''), coalesce(u.email, ''), a.role, a.active, u.disabled, a.created_at,
	a.last_sign_in, a.failures, a.locked_until`

func scanAccount(row pgx.Row) (signin.Account, error) {
	var a signin.Account
	var role string
	err := row.Scan(&a.ID, &a.Name, &a.Login, &a.Email, &role, &a.Active, &a.Disabled, &a.CreatedAt, &a.LastSignIn, &a.Failures, &a.LockedUntil)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, signin.ErrNotFound
	}
	a.Role = signin.Role(role)
	return a, err
}

func (s Storage) account(ctx context.Context, q pgx.Tx, id [16]byte) (signin.Account, error) {
	var r pgx.Row
	sql := `SELECT ` + accountCols + ` FROM magpie.accounts a JOIN magpie.users u ON u.id = a.id WHERE a.id = $1`
	if q != nil {
		r = q.QueryRow(ctx, sql, id)
	} else {
		r = s.Pool.QueryRow(ctx, sql, id)
	}
	return scanAccount(r)
}

// signin.Account returns an account by id.
func (s Storage) Account(ctx context.Context, id [16]byte) (signin.Account, error) {
	return s.account(ctx, nil, id)
}

// AccountByLogin returns an active account by its login or e-mail address,
// with its password hash ("" without one).
func (s Storage) AccountByLogin(ctx context.Context, login string) (signin.Account, string, error) {
	login = strings.ToLower(strings.TrimSpace(login))
	var pw *string
	var a signin.Account
	var role string
	err := s.Pool.QueryRow(ctx, `SELECT `+accountCols+`, p.hash FROM magpie.accounts a JOIN magpie.users u ON u.id = a.id
		LEFT JOIN magpie.passwords p ON p.account = a.id
		WHERE a.active AND NOT u.disabled AND (a.login = $1 OR lower(u.email) = $1) ORDER BY a.login = $1 DESC LIMIT 1`, login).
		Scan(&a.ID, &a.Name, &a.Login, &a.Email, &role, &a.Active, &a.Disabled, &a.CreatedAt, &a.LastSignIn, &a.Failures, &a.LockedUntil, &pw)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, "", signin.ErrNotFound
	}
	a.Role = signin.Role(role)
	if pw == nil {
		return a, "", err
	}
	return a, *pw, err
}

// CreateInvite keeps an invite. An invite makes its account, inactive,
// with its Magpie user record; a reset ends the account's sessions and
// refresh tokens. A reset or credential link drops the account's earlier
// ones of its kind.
func (s Storage) CreateInvite(ctx context.Context, n signin.NewInvite) (signin.Account, error) {
	var out signin.Account
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		id := n.Account
		if n.Kind == signin.KindInvite {
			id = ids.New()
			name := n.Name
			if name == "" {
				name = "Invited person"
			}
			if _, err := tx.Exec(ctx, `INSERT INTO magpie.users (id, principal, name, email) VALUES ($1, $2, $3, nullif($4, ''))`,
				id, n.Principal(id), name, n.Email); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO magpie.accounts (id, role) VALUES ($1, $2)`, id, string(n.Role)); err != nil {
				return err
			}
		} else {
			if _, err := s.account(ctx, tx, id); err != nil {
				return err
			}
			if n.Kind == signin.KindReset {
				if err := endSessions(ctx, tx, id); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(ctx, `DELETE FROM magpie.invites WHERE account = $1 AND kind = $2`, id, string(n.Kind)); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO magpie.invites (hash, account, kind, created_by, expires_at) VALUES ($1, $2, $3, $4, $5)`,
			n.Hash, id, string(n.Kind), n.By, n.Expires); err != nil {
			return err
		}
		var err error
		out, err = s.account(ctx, tx, id)
		return err
	})
	return out, err
}

// Invite returns the kind and account of an invite that has not expired.
func (s Storage) Invite(ctx context.Context, h []byte, now time.Time) (signin.InviteKind, signin.Account, error) {
	var kind string
	var id [16]byte
	err := s.Pool.QueryRow(ctx, `SELECT kind, account FROM magpie.invites WHERE hash = $1 AND expires_at > $2`, h, now).Scan(&kind, &id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", signin.Account{}, signin.ErrNotFound
	}
	if err != nil {
		return "", signin.Account{}, err
	}
	a, err := s.Account(ctx, id)
	return signin.InviteKind(kind), a, err
}

// endSessions ends an account's browser sessions and refresh tokens.
func endSessions(ctx context.Context, tx pgx.Tx, id [16]byte) error {
	if _, err := tx.Exec(ctx, `DELETE FROM magpie.signin_sessions WHERE account = $1`, id); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `DELETE FROM magpie.refresh_tokens WHERE account = $1`, id)
	return err
}

// Redeem uses an invite once: an invite names and activates its account,
// a reset drops its credentials, a credential link keeps them; each sets
// the new credential and clears a pause.
func (s Storage) Redeem(ctx context.Context, h []byte, now time.Time, r signin.Redemption) (signin.InviteKind, signin.Account, error) {
	var kind string
	var out signin.Account
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var id [16]byte
		err := tx.QueryRow(ctx, `DELETE FROM magpie.invites WHERE hash = $1 AND expires_at > $2 RETURNING kind, account`, h, now).Scan(&kind, &id)
		if errors.Is(err, pgx.ErrNoRows) {
			return signin.ErrNotFound
		}
		if err != nil {
			return err
		}
		switch signin.InviteKind(kind) {
		case signin.KindInvite:
			if _, err := tx.Exec(ctx, `UPDATE magpie.users SET name = $2 WHERE id = $1`, id, r.Name); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE magpie.accounts SET login = $2, active = true WHERE id = $1`, id, r.Login); err != nil {
				var pe *pgconn.PgError
				if errors.As(err, &pe) && pe.Code == "23505" {
					return signin.ErrTaken
				}
				return err
			}
		case signin.KindReset:
			if _, err := tx.Exec(ctx, `DELETE FROM magpie.passkeys WHERE account = $1`, id); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM magpie.passwords WHERE account = $1`, id); err != nil {
				return err
			}
		}
		if r.Passkey != nil {
			if err := addPasskey(ctx, tx, id, *r.Passkey, now); err != nil {
				return err
			}
		} else if _, err := tx.Exec(ctx, `INSERT INTO magpie.passwords (account, hash, created_at) VALUES ($1, $2, $3)
			ON CONFLICT (account) DO UPDATE SET hash = $2, created_at = $3, last_used = NULL`, id, r.PasswordHash, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE magpie.accounts SET failures = 0, locked_until = NULL WHERE id = $1`, id); err != nil {
			return err
		}
		out, err = s.account(ctx, tx, id)
		return err
	})
	return signin.InviteKind(kind), out, err
}

// SetFailures records failed passwords in a row and the pause they cause.
func (s Storage) SetFailures(ctx context.Context, id [16]byte, failures int, until *time.Time) error {
	_, err := s.Pool.Exec(ctx, `UPDATE magpie.accounts SET failures = $2, locked_until = $3 WHERE id = $1`, id, failures, until)
	return err
}

// SignedIn clears the failures and records the sign-in.
func (s Storage) SignedIn(ctx context.Context, id [16]byte, now time.Time) error {
	_, err := s.Pool.Exec(ctx, `UPDATE magpie.accounts SET failures = 0, locked_until = NULL, last_sign_in = $2 WHERE id = $1;`, id, now)
	if err == nil {
		_, err = s.Pool.Exec(ctx, `UPDATE magpie.passwords SET last_used = $2 WHERE account = $1`, id, now)
	}
	return err
}

// CreateSession keeps a browser session.
func (s Storage) CreateSession(ctx context.Context, h []byte, account [16]byte, now, expires time.Time) error {
	_, err := s.Pool.Exec(ctx, `INSERT INTO magpie.signin_sessions (hash, account, created_at, seen_at, expires_at) VALUES ($1, $2, $3, $3, $4)`,
		h, account, now, expires)
	return err
}

// Session returns the account of a session that is neither expired nor
// idle for longer than idle, and marks it seen.
func (s Storage) Session(ctx context.Context, h []byte, now time.Time, idle time.Duration) (signin.Account, error) {
	var id [16]byte
	err := s.Pool.QueryRow(ctx, `UPDATE magpie.signin_sessions s SET seen_at = $2 FROM magpie.accounts a JOIN magpie.users u ON u.id = a.id
		WHERE s.hash = $1 AND s.account = a.id AND a.active AND NOT u.disabled AND s.expires_at > $2 AND s.seen_at > $3
		RETURNING s.account`, h, now, now.Add(-idle)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return signin.Account{}, signin.ErrNotFound
	}
	if err != nil {
		return signin.Account{}, err
	}
	return s.Account(ctx, id)
}

// DeleteSession ends a browser session.
func (s Storage) DeleteSession(ctx context.Context, h []byte) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM magpie.signin_sessions WHERE hash = $1`, h)
	return err
}

// SaveAuthRequest keeps an authorization request.
func (s Storage) SaveAuthRequest(ctx context.Context, id [16]byte, request []byte, expires time.Time) error {
	_, err := s.Pool.Exec(ctx, `INSERT INTO magpie.auth_requests (id, request, expires_at) VALUES ($1, $2, $3)`, id, request, expires)
	return err
}

func (s Storage) authRequest(ctx context.Context, where string, arg any, now time.Time) (signin.AuthRecord, error) {
	var r signin.AuthRecord
	err := s.Pool.QueryRow(ctx, `SELECT id, request, account, auth_time, amr FROM magpie.auth_requests WHERE `+where+` AND expires_at > $2`, arg, now).
		Scan(&r.ID, &r.Request, &r.Account, &r.AuthTime, &r.AMR)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, signin.ErrNotFound
	}
	return r, err
}

// AuthRequest returns an authorization request by id.
func (s Storage) AuthRequest(ctx context.Context, id [16]byte, now time.Time) (signin.AuthRecord, error) {
	return s.authRequest(ctx, "id = $1", id, now)
}

// AuthRequestByCode returns an authorization request by its code's hash.
func (s Storage) AuthRequestByCode(ctx context.Context, codeHash []byte, now time.Time) (signin.AuthRecord, error) {
	return s.authRequest(ctx, "code_hash = $1", codeHash, now)
}

// SetAuthCode gives a finished authorization request its code.
func (s Storage) SetAuthCode(ctx context.Context, id [16]byte, codeHash []byte) error {
	return one(s.Pool.Exec(ctx, `UPDATE magpie.auth_requests SET code_hash = $2 WHERE id = $1 AND account IS NOT NULL`, id, codeHash))
}

// CompleteAuthRequest records who signed in for an authorization request.
func (s Storage) CompleteAuthRequest(ctx context.Context, id, account [16]byte, authTime time.Time, amr []string) error {
	return one(s.Pool.Exec(ctx, `UPDATE magpie.auth_requests SET account = $2, auth_time = $3, amr = $4 WHERE id = $1`, id, account, authTime, amr))
}

// DeleteAuthRequest drops an authorization request.
func (s Storage) DeleteAuthRequest(ctx context.Context, id [16]byte) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM magpie.auth_requests WHERE id = $1`, id)
	return err
}

func one(t pgconn.CommandTag, err error) error {
	if err == nil && t.RowsAffected() == 0 {
		return signin.ErrNotFound
	}
	return err
}

// CreateRefresh keeps a new refresh token. With old set it replaces that
// one, which must not have been replaced already: a second use revokes
// the whole family and answers signin.ErrReused.
func (s Storage) CreateRefresh(ctx context.Context, t signin.RefreshToken, old []byte) error {
	reused := false
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if old != nil {
			tag, err := tx.Exec(ctx, `UPDATE magpie.refresh_tokens SET replaced_at = $2 WHERE hash = $1 AND replaced_at IS NULL`, old, t.CreatedAt)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				reused = true
				return nil
			}
		}
		_, err := tx.Exec(ctx, `INSERT INTO magpie.refresh_tokens (hash, family, account, client_id, scopes, amr, auth_time, created_at, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, t.Hash, t.Family, t.Account, t.ClientID, t.Scopes, t.AMR, t.AuthTime, t.CreatedAt, t.Expires)
		return err
	})
	if err == nil && reused {
		return s.revokeReused(ctx, t.Family)
	}
	return err
}

func (s Storage) revokeReused(ctx context.Context, family [16]byte) error {
	if err := s.RevokeFamily(ctx, family); err != nil {
		return err
	}
	return signin.ErrReused
}

// Refresh returns a refresh token that has not expired and whose account
// is active. One that was replaced revokes its family: signin.ErrReused.
func (s Storage) Refresh(ctx context.Context, h []byte, now time.Time) (signin.RefreshToken, error) {
	t := signin.RefreshToken{Hash: h}
	var replaced *time.Time
	err := s.Pool.QueryRow(ctx, `SELECT r.family, r.account, r.client_id, r.scopes, r.amr, r.auth_time, r.created_at, r.expires_at, r.replaced_at
		FROM magpie.refresh_tokens r JOIN magpie.accounts a ON a.id = r.account JOIN magpie.users u ON u.id = a.id
		WHERE r.hash = $1 AND r.expires_at > $2 AND a.active AND NOT u.disabled`, t.Hash, now).
		Scan(&t.Family, &t.Account, &t.ClientID, &t.Scopes, &t.AMR, &t.AuthTime, &t.CreatedAt, &t.Expires, &replaced)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, signin.ErrNotFound
	}
	if err != nil {
		return t, err
	}
	if replaced != nil {
		return t, s.revokeReused(ctx, t.Family)
	}
	return t, nil
}

// RevokeFamily drops every refresh token of one sign-in.
func (s Storage) RevokeFamily(ctx context.Context, family [16]byte) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM magpie.refresh_tokens WHERE family = $1`, family)
	return err
}

// RevokeRefresh drops the family of the refresh token whose hash is h, if
// it was issued to client.
func (s Storage) RevokeRefresh(ctx context.Context, h []byte, client string) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM magpie.refresh_tokens WHERE family = (SELECT family FROM magpie.refresh_tokens WHERE hash = $1 AND client_id = $2)`, h, client)
	return err
}

// RevokeAccount drops an account's refresh tokens of one client.
func (s Storage) RevokeAccount(ctx context.Context, account [16]byte, client string) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM magpie.refresh_tokens WHERE account = $1 AND client_id = $2`, account, client)
	return err
}

// SaveDevice keeps a signin.Device authorization.
func (s Storage) SaveDevice(ctx context.Context, client string, deviceHash []byte, userCode string, expires time.Time, scopes []string) error {
	_, err := s.Pool.Exec(ctx, `INSERT INTO magpie.device_codes (hash, user_code, client_id, scopes, expires_at) VALUES ($1, $2, $3, $4, $5)`,
		deviceHash, userCode, client, scopes, expires)
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		return signin.ErrTaken
	}
	return err
}

// PollDevice returns a signin.Device authorization by its signin.Device code and marks
// it polled; TooSoon tells a poll within interval of the last.
func (s Storage) PollDevice(ctx context.Context, client string, deviceHash []byte, now time.Time, interval time.Duration) (signin.Device, error) {
	var d signin.Device
	var polled *time.Time
	err := s.Pool.QueryRow(ctx, `UPDATE magpie.device_codes n SET polled_at = $3 FROM magpie.device_codes o
		WHERE n.hash = o.hash AND n.hash = $1 AND n.client_id = $2
		RETURNING n.client_id, n.scopes, n.expires_at, n.account, n.auth_time, n.denied, o.polled_at`, deviceHash, client, now).
		Scan(&d.ClientID, &d.Scopes, &d.Expires, &d.Account, &d.AuthTime, &d.Denied, &polled)
	if errors.Is(err, pgx.ErrNoRows) {
		return d, signin.ErrNotFound
	}
	d.TooSoon = polled != nil && now.Sub(*polled) < interval
	return d, err
}

// DeviceByUserCode returns a pending signin.Device authorization by its user code.
func (s Storage) DeviceByUserCode(ctx context.Context, userCode string, now time.Time) (signin.Device, error) {
	var d signin.Device
	err := s.Pool.QueryRow(ctx, `SELECT client_id, scopes, expires_at FROM magpie.device_codes
		WHERE user_code = $1 AND expires_at > $2 AND account IS NULL AND NOT denied`, userCode, now).Scan(&d.ClientID, &d.Scopes, &d.Expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return d, signin.ErrNotFound
	}
	return d, err
}

// CompleteDevice approves or denies a pending signin.Device authorization.
func (s Storage) CompleteDevice(ctx context.Context, userCode string, account [16]byte, now time.Time, deny bool) error {
	if deny {
		return one(s.Pool.Exec(ctx, `UPDATE magpie.device_codes SET denied = true WHERE user_code = $1 AND account IS NULL AND expires_at > $2`, userCode, now))
	}
	return one(s.Pool.Exec(ctx, `UPDATE magpie.device_codes SET account = $2, auth_time = $3 WHERE user_code = $1 AND account IS NULL AND NOT denied
		AND expires_at > $3`, userCode, account, now))
}

// SigningKeys returns the signing keys, newest first.
func (s Storage) SigningKeys(ctx context.Context) ([]signin.SigningKey, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id, sealed, created_at FROM magpie.signing_keys ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[signin.SigningKey])
}

// AddSigningKey keeps a new key and drops the keys older than the one
// before it whose successor came before retire: their tokens have expired.
func (s Storage) AddSigningKey(ctx context.Context, k signin.SigningKey, retire time.Time) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO magpie.signing_keys (id, sealed, created_at) VALUES ($1, $2, $3)`, k.ID, k.Sealed, k.CreatedAt); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM magpie.signing_keys k WHERE EXISTS
			(SELECT 1 FROM magpie.signing_keys n WHERE n.created_at > k.created_at AND n.created_at < $1)`, retire)
		return err
	})
}

// Expire drops what has expired: sessions, requests, tokens, codes and
// invites. An invited account whose invite expired stays, inactive, so an
// administrator can invite it again.
func (s Storage) Expire(ctx context.Context, now time.Time) error {
	for _, t := range []string{"signin_sessions", "auth_requests", "refresh_tokens", "device_codes", "invites"} {
		if _, err := s.Pool.Exec(ctx, fmt.Sprintf(`DELETE FROM magpie.%s WHERE expires_at <= $1`, t), now); err != nil {
			return err
		}
	}
	return nil
}

// Ping checks that the database answers.
func (s Storage) Ping(ctx context.Context) error { return s.Pool.Ping(ctx) }

func addPasskey(ctx context.Context, tx pgx.Tx, account [16]byte, p signin.Passkey, now time.Time) error {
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
func (s Storage) LoginTaken(ctx context.Context, login string, except [16]byte) (bool, error) {
	var taken bool
	err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM magpie.accounts WHERE login = $1 AND id <> $2)`, login, except).Scan(&taken)
	return taken, err
}

// Passkeys returns an account's passkeys.
func (s Storage) Passkeys(ctx context.Context, account [16]byte) ([]signin.Passkey, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id, name, credential, created_at, last_used FROM magpie.passkeys WHERE account = $1 ORDER BY created_at`, account)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (signin.Passkey, error) {
		var p signin.Passkey
		var b []byte
		if err := r.Scan(&p.ID, &p.Name, &b, &p.CreatedAt, &p.LastUsed); err != nil {
			return p, err
		}
		return p, json.Unmarshal(b, &p.Credential)
	})
}

// UsePasskey records a sign-in with a passkey: its new state, and the
// account's sign-in, which clears a pause of its password.
func (s Storage) UsePasskey(ctx context.Context, account [16]byte, c webauthn.Credential, now time.Time) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if err := one(tx.Exec(ctx, `UPDATE magpie.passkeys SET credential = $3, last_used = $4 WHERE id = $1 AND account = $2`, c.ID, account, b, now)); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE magpie.accounts SET failures = 0, locked_until = NULL, last_sign_in = $2 WHERE id = $1`, account, now)
		return err
	})
}

// Accounts lists accounts, oldest first: their ids are UUIDv7.
func (s Storage) Accounts(ctx context.Context, q signin.AccountQuery) ([]signin.Account, string, error) {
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
	rows, err := s.Pool.Query(ctx, `SELECT `+accountCols+` FROM magpie.accounts a JOIN magpie.users u ON u.id = a.id
		WHERE a.id > $1 AND ($2 OR a.active) AND (u.name ILIKE $3 OR coalesce(a.login, '') ILIKE $3 OR coalesce(u.email, '') ILIKE $3)
		ORDER BY a.id LIMIT $4`, after, q.IncludeInactive, text, limit+1)
	if err != nil {
		return nil, "", err
	}
	as, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (signin.Account, error) { return scanAccount(r) })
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
func (s Storage) change(ctx context.Context, id [16]byte, f func(tx pgx.Tx, a signin.Account) error) (signin.Account, error) {
	var out signin.Account
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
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
func (s Storage) SetRole(ctx context.Context, id [16]byte, role signin.Role) (signin.Account, error) {
	return s.change(ctx, id, func(tx pgx.Tx, a signin.Account) error {
		if role != signin.Admin {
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
func (s Storage) SetActive(ctx context.Context, id [16]byte, active bool) (signin.Account, error) {
	return s.change(ctx, id, func(tx pgx.Tx, a signin.Account) error {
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
func (s Storage) Unlock(ctx context.Context, id [16]byte) (signin.Account, error) {
	return s.change(ctx, id, func(tx pgx.Tx, a signin.Account) error {
		_, err := tx.Exec(ctx, `UPDATE magpie.accounts SET failures = 0, locked_until = NULL WHERE id = $1`, id)
		return err
	})
}

// Remove deletes an account with its credentials, sessions and links, and
// disables its user record, which stays for history.
func (s Storage) Remove(ctx context.Context, id [16]byte) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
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
func (s Storage) Credentials(ctx context.Context, account [16]byte) ([]signin.Credential, error) {
	ps, err := s.Passkeys(ctx, account)
	if err != nil {
		return nil, err
	}
	out := make([]signin.Credential, 0, len(ps)+1)
	for _, p := range ps {
		out = append(out, signin.Credential{ID: base64.RawURLEncoding.EncodeToString(p.ID), Kind: "passkey", Name: p.Name, CreatedAt: p.CreatedAt, LastUsed: p.LastUsed})
	}
	c := signin.Credential{ID: signin.PasswordID, Kind: "password", Name: "Password"}
	err = s.Pool.QueryRow(ctx, `SELECT created_at, last_used FROM magpie.passwords WHERE account = $1`, account).Scan(&c.CreatedAt, &c.LastUsed)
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
func (s Storage) RemoveCredential(ctx context.Context, account [16]byte, id string) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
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
		if id == signin.PasswordID {
			tag, err = tx.Exec(ctx, `DELETE FROM magpie.passwords WHERE account = $1`, account)
		} else {
			raw, derr := base64.RawURLEncoding.DecodeString(id)
			if derr != nil {
				return signin.ErrNotFound
			}
			tag, err = tx.Exec(ctx, `DELETE FROM magpie.passkeys WHERE account = $1 AND id = $2`, account, raw)
		}
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return signin.ErrNotFound
		}
		if n <= 1 {
			return fmt.Errorf("this is the last way to sign in; add another first: %w", api.ErrPrecondition)
		}
		return nil
	})
}
