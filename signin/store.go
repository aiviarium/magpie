package signin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/magpie/internal/ids"
)

// Role is an account's role, which is also its groups claim.
type Role string

const (
	Admin  Role = "admin"
	Member Role = "member"
)

// Groups is what the groups claim says for a role.
func (r Role) Groups() []string {
	if r == Admin {
		return []string{"admin", "member"}
	}
	return []string{"member"}
}

// Account is a person the issuer signs in. Its id is their Magpie user
// record's.
type Account struct {
	ID          [16]byte
	Name        string
	Login       string
	Email       string
	Role        Role
	Active      bool
	Disabled    bool
	CreatedAt   time.Time
	LastSignIn  *time.Time
	Failures    int
	LockedUntil *time.Time
}

// Subject is the account's id as the tokens' sub claim.
func (a Account) Subject() string { return hex.EncodeToString(a.ID[:]) }

// InviteKind is what an invite lets its holder do.
type InviteKind string

const (
	// KindInvite makes the account: a name and a first credential.
	KindInvite InviteKind = "invite"
	// KindReset replaces every credential of the account with a new one.
	KindReset InviteKind = "reset"
	// KindCredential adds a credential to the account.
	KindCredential InviteKind = "credential"
)

// Errors of the store.
var (
	errNotFound = errors.New("not found")
	errReused   = errors.New("a refresh token was used again")
	errTaken    = errors.New("taken")
)

// pgStore keeps the sign-in's state in Magpie's Postgres database. It is
// the one backend until SQLite (#92) needs an interface between.
type pgStore struct {
	pool *pgxpool.Pool
}

func hash(secret string) []byte {
	s := sha256.Sum256([]byte(secret))
	return s[:]
}

const accountCols = `a.id, u.name, coalesce(a.login, ''), coalesce(u.email, ''), a.role, a.active, u.disabled, a.created_at,
	a.last_sign_in, a.failures, a.locked_until`

func scanAccount(row pgx.Row) (Account, error) {
	var a Account
	var role string
	err := row.Scan(&a.ID, &a.Name, &a.Login, &a.Email, &role, &a.Active, &a.Disabled, &a.CreatedAt, &a.LastSignIn, &a.Failures, &a.LockedUntil)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, errNotFound
	}
	a.Role = Role(role)
	return a, err
}

func (s *pgStore) account(ctx context.Context, q pgx.Tx, id [16]byte) (Account, error) {
	var r pgx.Row
	sql := `SELECT ` + accountCols + ` FROM magpie.accounts a JOIN magpie.users u ON u.id = a.id WHERE a.id = $1`
	if q != nil {
		r = q.QueryRow(ctx, sql, id)
	} else {
		r = s.pool.QueryRow(ctx, sql, id)
	}
	return scanAccount(r)
}

// Account returns an account by id.
func (s *pgStore) Account(ctx context.Context, id [16]byte) (Account, error) {
	return s.account(ctx, nil, id)
}

// AccountByLogin returns an active account by its login or e-mail address,
// with its password hash ("" without one).
func (s *pgStore) AccountByLogin(ctx context.Context, login string) (Account, string, error) {
	login = strings.ToLower(strings.TrimSpace(login))
	var pw *string
	var a Account
	var role string
	err := s.pool.QueryRow(ctx, `SELECT `+accountCols+`, p.hash FROM magpie.accounts a JOIN magpie.users u ON u.id = a.id
		LEFT JOIN magpie.passwords p ON p.account = a.id
		WHERE a.active AND NOT u.disabled AND (a.login = $1 OR lower(u.email) = $1) ORDER BY a.login = $1 DESC LIMIT 1`, login).
		Scan(&a.ID, &a.Name, &a.Login, &a.Email, &role, &a.Active, &a.Disabled, &a.CreatedAt, &a.LastSignIn, &a.Failures, &a.LockedUntil, &pw)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, "", errNotFound
	}
	a.Role = Role(role)
	if pw == nil {
		return a, "", err
	}
	return a, *pw, err
}

// NewInvite is an invite to make.
type NewInvite struct {
	Kind InviteKind
	// Account is the account a reset is for; an invite makes a new one.
	Account   [16]byte
	Name      string
	Email     string
	Role      Role
	Principal func(id [16]byte) string
	Hash      []byte
	By        string
	Expires   time.Time
}

// CreateInvite keeps an invite. An invite makes its account, inactive,
// with its Magpie user record; a reset ends the account's sessions and
// refresh tokens. A reset or credential link drops the account's earlier
// ones of its kind.
func (s *pgStore) CreateInvite(ctx context.Context, n NewInvite) (Account, error) {
	var out Account
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		id := n.Account
		if n.Kind == KindInvite {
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
			if n.Kind == KindReset {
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
func (s *pgStore) Invite(ctx context.Context, h []byte, now time.Time) (InviteKind, Account, error) {
	var kind string
	var id [16]byte
	err := s.pool.QueryRow(ctx, `SELECT kind, account FROM magpie.invites WHERE hash = $1 AND expires_at > $2`, h, now).Scan(&kind, &id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", Account{}, errNotFound
	}
	if err != nil {
		return "", Account{}, err
	}
	a, err := s.Account(ctx, id)
	return InviteKind(kind), a, err
}

// endSessions ends an account's browser sessions and refresh tokens.
func endSessions(ctx context.Context, tx pgx.Tx, id [16]byte) error {
	if _, err := tx.Exec(ctx, `DELETE FROM magpie.signin_sessions WHERE account = $1`, id); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `DELETE FROM magpie.refresh_tokens WHERE account = $1`, id)
	return err
}

// Redemption is what redeeming an invite sets: a password or a passkey.
type Redemption struct {
	// Name and Login are an invite's; the other kinds keep the account's.
	Name, Login  string
	PasswordHash string
	Passkey      *Passkey
}

// Redeem uses an invite once: an invite names and activates its account,
// a reset drops its credentials, a credential link keeps them; each sets
// the new credential and clears a pause.
func (s *pgStore) Redeem(ctx context.Context, h []byte, now time.Time, r Redemption) (InviteKind, Account, error) {
	var kind string
	var out Account
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var id [16]byte
		err := tx.QueryRow(ctx, `DELETE FROM magpie.invites WHERE hash = $1 AND expires_at > $2 RETURNING kind, account`, h, now).Scan(&kind, &id)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound
		}
		if err != nil {
			return err
		}
		switch InviteKind(kind) {
		case KindInvite:
			if _, err := tx.Exec(ctx, `UPDATE magpie.users SET name = $2 WHERE id = $1`, id, r.Name); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE magpie.accounts SET login = $2, active = true WHERE id = $1`, id, r.Login); err != nil {
				var pe *pgconn.PgError
				if errors.As(err, &pe) && pe.Code == "23505" {
					return errTaken
				}
				return err
			}
		case KindReset:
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
	return InviteKind(kind), out, err
}

// SetFailures records failed passwords in a row and the pause they cause.
func (s *pgStore) SetFailures(ctx context.Context, id [16]byte, failures int, until *time.Time) error {
	_, err := s.pool.Exec(ctx, `UPDATE magpie.accounts SET failures = $2, locked_until = $3 WHERE id = $1`, id, failures, until)
	return err
}

// SignedIn clears the failures and records the sign-in.
func (s *pgStore) SignedIn(ctx context.Context, id [16]byte, now time.Time) error {
	_, err := s.pool.Exec(ctx, `UPDATE magpie.accounts SET failures = 0, locked_until = NULL, last_sign_in = $2 WHERE id = $1;`, id, now)
	if err == nil {
		_, err = s.pool.Exec(ctx, `UPDATE magpie.passwords SET last_used = $2 WHERE account = $1`, id, now)
	}
	return err
}

// CreateSession keeps a browser session.
func (s *pgStore) CreateSession(ctx context.Context, h []byte, account [16]byte, now, expires time.Time) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO magpie.signin_sessions (hash, account, created_at, seen_at, expires_at) VALUES ($1, $2, $3, $3, $4)`,
		h, account, now, expires)
	return err
}

// Session returns the account of a session that is neither expired nor
// idle for longer than idle, and marks it seen.
func (s *pgStore) Session(ctx context.Context, h []byte, now time.Time, idle time.Duration) (Account, error) {
	var id [16]byte
	err := s.pool.QueryRow(ctx, `UPDATE magpie.signin_sessions s SET seen_at = $2 FROM magpie.accounts a JOIN magpie.users u ON u.id = a.id
		WHERE s.hash = $1 AND s.account = a.id AND a.active AND NOT u.disabled AND s.expires_at > $2 AND s.seen_at > $3
		RETURNING s.account`, h, now, now.Add(-idle)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Account{}, errNotFound
	}
	if err != nil {
		return Account{}, err
	}
	return s.Account(ctx, id)
}

// DeleteSession ends a browser session.
func (s *pgStore) DeleteSession(ctx context.Context, h []byte) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM magpie.signin_sessions WHERE hash = $1`, h)
	return err
}

// SaveAuthRequest keeps an authorization request.
func (s *pgStore) SaveAuthRequest(ctx context.Context, r *authRequest, expires time.Time) error {
	b, err := json.Marshal(r.Request)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `INSERT INTO magpie.auth_requests (id, request, expires_at) VALUES ($1, $2, $3)`, r.ID, b, expires)
	return err
}

func (s *pgStore) authRequest(ctx context.Context, where string, arg any, now time.Time) (*authRequest, error) {
	r := &authRequest{}
	var b []byte
	var account *[16]byte
	var authTime *time.Time
	err := s.pool.QueryRow(ctx, `SELECT id, request, account, auth_time, amr FROM magpie.auth_requests WHERE `+where+` AND expires_at > $2`, arg, now).
		Scan(&r.ID, &b, &account, &authTime, &r.AMR)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, err
	}
	if account != nil {
		r.Account, r.IsDone = *account, true
	}
	if authTime != nil {
		r.AuthTime = *authTime
	}
	return r, json.Unmarshal(b, &r.Request)
}

// AuthRequest returns an authorization request by id.
func (s *pgStore) AuthRequest(ctx context.Context, id [16]byte, now time.Time) (*authRequest, error) {
	return s.authRequest(ctx, "id = $1", id, now)
}

// AuthRequestByCode returns an authorization request by its code.
func (s *pgStore) AuthRequestByCode(ctx context.Context, code string, now time.Time) (*authRequest, error) {
	return s.authRequest(ctx, "code_hash = $1", hash(code), now)
}

// SetAuthCode gives a finished authorization request its code.
func (s *pgStore) SetAuthCode(ctx context.Context, id [16]byte, code string) error {
	return one(s.pool.Exec(ctx, `UPDATE magpie.auth_requests SET code_hash = $2 WHERE id = $1 AND account IS NOT NULL`, id, hash(code)))
}

// CompleteAuthRequest records who signed in for an authorization request.
func (s *pgStore) CompleteAuthRequest(ctx context.Context, id, account [16]byte, authTime time.Time, amr []string) error {
	return one(s.pool.Exec(ctx, `UPDATE magpie.auth_requests SET account = $2, auth_time = $3, amr = $4 WHERE id = $1`, id, account, authTime, amr))
}

// DeleteAuthRequest drops an authorization request.
func (s *pgStore) DeleteAuthRequest(ctx context.Context, id [16]byte) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM magpie.auth_requests WHERE id = $1`, id)
	return err
}

func one(t pgconn.CommandTag, err error) error {
	if err == nil && t.RowsAffected() == 0 {
		return errNotFound
	}
	return err
}

// refreshToken is a refresh token as kept: only its hash.
type refreshToken struct {
	Hash      []byte
	Family    [16]byte
	Account   [16]byte
	ClientID  string
	Scopes    []string
	AMR       []string
	AuthTime  time.Time
	CreatedAt time.Time
	Expires   time.Time
}

// CreateRefresh keeps a new refresh token. With old set it replaces that
// one, which must not have been replaced already: a second use revokes
// the whole family and answers errReused.
func (s *pgStore) CreateRefresh(ctx context.Context, t refreshToken, old []byte) error {
	reused := false
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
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

func (s *pgStore) revokeReused(ctx context.Context, family [16]byte) error {
	if err := s.RevokeFamily(ctx, family); err != nil {
		return err
	}
	return errReused
}

// Refresh returns a refresh token that has not expired and whose account
// is active. One that was replaced revokes its family: errReused.
func (s *pgStore) Refresh(ctx context.Context, token string, now time.Time) (refreshToken, error) {
	t := refreshToken{Hash: hash(token)}
	var replaced *time.Time
	err := s.pool.QueryRow(ctx, `SELECT r.family, r.account, r.client_id, r.scopes, r.amr, r.auth_time, r.created_at, r.expires_at, r.replaced_at
		FROM magpie.refresh_tokens r JOIN magpie.accounts a ON a.id = r.account JOIN magpie.users u ON u.id = a.id
		WHERE r.hash = $1 AND r.expires_at > $2 AND a.active AND NOT u.disabled`, t.Hash, now).
		Scan(&t.Family, &t.Account, &t.ClientID, &t.Scopes, &t.AMR, &t.AuthTime, &t.CreatedAt, &t.Expires, &replaced)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, errNotFound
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
func (s *pgStore) RevokeFamily(ctx context.Context, family [16]byte) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM magpie.refresh_tokens WHERE family = $1`, family)
	return err
}

// RevokeRefresh drops the family of the refresh token whose hash is h, if
// it was issued to client.
func (s *pgStore) RevokeRefresh(ctx context.Context, h []byte, client string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM magpie.refresh_tokens WHERE family = (SELECT family FROM magpie.refresh_tokens WHERE hash = $1 AND client_id = $2)`, h, client)
	return err
}

// RevokeAccount drops an account's refresh tokens of one client.
func (s *pgStore) RevokeAccount(ctx context.Context, account [16]byte, client string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM magpie.refresh_tokens WHERE account = $1 AND client_id = $2`, account, client)
	return err
}

// SaveDevice keeps a device authorization.
func (s *pgStore) SaveDevice(ctx context.Context, client, deviceCode, userCode string, expires time.Time, scopes []string) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO magpie.device_codes (hash, user_code, client_id, scopes, expires_at) VALUES ($1, $2, $3, $4, $5)`,
		hash(deviceCode), userCode, client, scopes, expires)
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		return errTaken
	}
	return err
}

// device is a device authorization as kept.
type device struct {
	ClientID string
	Scopes   []string
	Expires  time.Time
	Account  *[16]byte
	AuthTime *time.Time
	Denied   bool
	// TooSoon is set when the device polled again within the interval.
	TooSoon bool
}

// PollDevice returns a device authorization by its device code and marks
// it polled; TooSoon tells a poll within interval of the last.
func (s *pgStore) PollDevice(ctx context.Context, client, deviceCode string, now time.Time, interval time.Duration) (device, error) {
	var d device
	var polled *time.Time
	err := s.pool.QueryRow(ctx, `UPDATE magpie.device_codes n SET polled_at = $3 FROM magpie.device_codes o
		WHERE n.hash = o.hash AND n.hash = $1 AND n.client_id = $2
		RETURNING n.client_id, n.scopes, n.expires_at, n.account, n.auth_time, n.denied, o.polled_at`, hash(deviceCode), client, now).
		Scan(&d.ClientID, &d.Scopes, &d.Expires, &d.Account, &d.AuthTime, &d.Denied, &polled)
	if errors.Is(err, pgx.ErrNoRows) {
		return d, errNotFound
	}
	d.TooSoon = polled != nil && now.Sub(*polled) < interval
	return d, err
}

// DeviceByUserCode returns a pending device authorization by its user code.
func (s *pgStore) DeviceByUserCode(ctx context.Context, userCode string, now time.Time) (device, error) {
	var d device
	err := s.pool.QueryRow(ctx, `SELECT client_id, scopes, expires_at FROM magpie.device_codes
		WHERE user_code = $1 AND expires_at > $2 AND account IS NULL AND NOT denied`, userCode, now).Scan(&d.ClientID, &d.Scopes, &d.Expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return d, errNotFound
	}
	return d, err
}

// CompleteDevice approves or denies a pending device authorization.
func (s *pgStore) CompleteDevice(ctx context.Context, userCode string, account [16]byte, now time.Time, deny bool) error {
	if deny {
		return one(s.pool.Exec(ctx, `UPDATE magpie.device_codes SET denied = true WHERE user_code = $1 AND account IS NULL AND expires_at > $2`, userCode, now))
	}
	return one(s.pool.Exec(ctx, `UPDATE magpie.device_codes SET account = $2, auth_time = $3 WHERE user_code = $1 AND account IS NULL AND NOT denied
		AND expires_at > $3`, userCode, account, now))
}

// storedKey is a signing key as kept: sealed.
type storedKey struct {
	ID        string
	Sealed    []byte
	CreatedAt time.Time
}

// SigningKeys returns the signing keys, newest first.
func (s *pgStore) SigningKeys(ctx context.Context) ([]storedKey, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, sealed, created_at FROM magpie.signing_keys ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[storedKey])
}

// AddSigningKey keeps a new key and drops the keys older than the one
// before it whose successor came before retire: their tokens have expired.
func (s *pgStore) AddSigningKey(ctx context.Context, k storedKey, retire time.Time) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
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
func (s *pgStore) Expire(ctx context.Context, now time.Time) error {
	for _, t := range []string{"signin_sessions", "auth_requests", "refresh_tokens", "device_codes", "invites"} {
		if _, err := s.pool.Exec(ctx, fmt.Sprintf(`DELETE FROM magpie.%s WHERE expires_at <= $1`, t), now); err != nil {
			return err
		}
	}
	return nil
}

// Ping checks that the database answers.
func (s *pgStore) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }
