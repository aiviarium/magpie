package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/internal/ids"
	"github.com/aiviarium/magpie/internal/names"
)

// ---- users

type users struct{ s *Store }

const userCols = `id, principal, name, coalesce(login, ''), coalesce(email, ''), disabled, created_at, last_seen_at,
	coalesce(handle, ''), pronouns, avatar`

func scanUser(row scanner) (api.User, error) {
	var u api.User
	var id, avatar []byte
	var created int64
	var seen sql.NullInt64
	if err := row.Scan(&id, &u.Principal, &u.Name, &u.Login, &u.Email, &u.Disabled, &created, &seen, &u.Handle, &u.Pronouns, &avatar); err != nil {
		return u, err
	}
	u.ID, u.CreatedAt = idOf(id), at(created)
	u.LastSeenAt = atp(seen)
	if avatar != nil {
		a := idOf(avatar)
		u.Avatar = &a
	}
	return u, nil
}

// withGroups fills a user's groups.
func (x users) withGroups(ctx context.Context, u api.User) (api.User, error) {
	rows, err := x.s.w.QueryContext(ctx, "SELECT group_id FROM group_members WHERE user_id = ? ORDER BY group_id", idArg(u.ID))
	if err != nil {
		return u, err
	}
	defer rows.Close()
	u.Groups = [][16]byte{}
	for rows.Next() {
		var g []byte
		if err := rows.Scan(&g); err != nil {
			return u, err
		}
		u.Groups = append(u.Groups, idOf(g))
	}
	return u, rows.Err()
}

func (x users) one(ctx context.Context, where string, arg any, what string) (api.User, error) {
	u, err := scanUser(x.s.w.QueryRowContext(ctx, "SELECT "+userCols+" FROM users WHERE "+where, arg))
	if err != nil {
		return u, notFound(err, what)
	}
	return x.withGroups(ctx, u)
}

func collectUsers(rows *sql.Rows, err error) ([]api.User, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.User{}
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

const seenEvery = time.Minute

// adminsLock serializes the first person joining admins.
const adminsLock int64 = 0x726f6f6b61646d6e // "rookadmn"

func (x users) Seen(ctx context.Context, principal string) (api.User, error) {
	kind, sub, ok := strings.Cut(principal, ":")
	if !ok || kind != "user" || sub == "" {
		return api.User{}, fmt.Errorf("%q is not a person's principal: %w", principal, api.ErrInvalid)
	}
	sub, _ = api.PersonSubject(principal)
	nowm := now()
	var id []byte
	err := x.s.w.QueryRowContext(ctx, `UPDATE users SET last_seen_at = ?
		WHERE principal = ? AND (last_seen_at IS NULL OR last_seen_at < ?) RETURNING id`,
		nowm, principal, nowm-int64(seenEvery/time.Microsecond)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		tx, err := x.s.w.BeginTx(ctx, nil)
		if err != nil {
			return api.User{}, err
		}
		t, err := tx.ExecContext(ctx, `INSERT INTO users (id, principal, name, last_seen_at, created_at) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (principal) DO NOTHING`, idArg(ids.New()), principal, sub, nowm, nowm)
		if err != nil {
			_ = tx.Rollback()
			return api.User{}, err
		}
		if n, _ := t.RowsAffected(); n > 0 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO group_members (group_id, user_id)
				SELECT g.id, u.id FROM groups g, users u
				WHERE g.name = 'admins' AND g.builtin AND u.principal = ?
				  AND NOT EXISTS (SELECT 1 FROM group_members m WHERE m.group_id = g.id)`, principal); err != nil {
				_ = tx.Rollback()
				return api.User{}, err
			}
		}
		if err := tx.Commit(); err != nil {
			return api.User{}, err
		}
	} else if err != nil {
		return api.User{}, err
	}
	return x.GetByPrincipal(ctx, principal)
}

func (x users) Ensure(ctx context.Context, principal string, p api.Profile) (api.User, error) {
	sub, ok := api.PersonSubject(principal)
	if !ok {
		return api.User{}, fmt.Errorf("%q is not a person's principal: %w", principal, api.ErrInvalid)
	}
	name := p.Name
	if name == "" {
		name = sub
	}
	if _, err := x.s.w.ExecContext(ctx, `INSERT INTO users (id, principal, name, email, created_at) VALUES (?, ?, ?, nullif(?, ''), ?)
		ON CONFLICT (principal) DO NOTHING`, idArg(ids.New()), principal, name, p.Email, now()); err != nil {
		return api.User{}, err
	}
	return x.GetByPrincipal(ctx, principal)
}

func (x users) Record(ctx context.Context, principal string, p api.Profile) (api.User, error) {
	kind, sub, ok := strings.Cut(principal, ":")
	if !ok || kind != "user" || sub == "" {
		return api.User{}, fmt.Errorf("%q is not a person's principal: %w", principal, api.ErrInvalid)
	}
	sub, _ = api.PersonSubject(principal)
	name := p.Name
	if name == "" {
		name = sub
	}
	_, err := x.s.w.ExecContext(ctx, `INSERT INTO users (id, principal, name, login, email, created_at) VALUES (?, ?, ?, nullif(?, ''), nullif(?, ''), ?)
		ON CONFLICT (principal) DO UPDATE SET name = CASE WHEN ? = '' THEN users.name ELSE ? END,
			login = coalesce(nullif(?, ''), users.login), email = coalesce(nullif(?, ''), users.email)`,
		idArg(ids.New()), principal, name, p.Login, p.Email, now(), p.Name, p.Name, p.Login, p.Email)
	if err != nil {
		return api.User{}, err
	}
	if h := handleFrom(p.Login); h != "" {
		if _, err := x.s.w.ExecContext(ctx, `UPDATE users SET handle = ? WHERE principal = ? AND handle IS NULL
			AND NOT EXISTS (SELECT 1 FROM users WHERE handle = ?)`, h, principal, h); err != nil {
			return api.User{}, err
		}
	}
	return x.GetByPrincipal(ctx, principal)
}

// CheckHandle reports whether h is a handle: 2 to 32 lowercase letters,
// digits, dots, dashes and underscores, starting with a letter or digit.
func CheckHandle(h string) error {
	if len(h) < 2 || len(h) > 32 {
		return fmt.Errorf("a handle is 2 to 32 characters: %w", api.ErrInvalid)
	}
	for i, r := range h {
		ok := r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || i > 0 && (r == '.' || r == '-' || r == '_')
		if !ok {
			return fmt.Errorf("a handle is lowercase letters, digits, dots, dashes and underscores, starting with a letter or digit: %w", api.ErrInvalid)
		}
	}
	return nil
}

// handleFrom makes a handle of a login's part before the @, or "".
func handleFrom(login string) string {
	local, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(login)), "@")
	var b strings.Builder
	for _, r := range local {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || b.Len() > 0 && (r == '.' || r == '-' || r == '_') {
			b.WriteRune(r)
		}
	}
	h := b.String()
	if len(h) > 32 {
		h = h[:32]
	}
	if CheckHandle(h) != nil {
		return ""
	}
	return h
}

func (x users) SetProfile(ctx context.Context, id [16]byte, ch api.ProfileChange) (api.User, error) {
	if ch.Name != nil {
		n, err := api.CheckName(*ch.Name)
		if err != nil {
			return api.User{}, err
		}
		if _, err := x.s.w.ExecContext(ctx, "UPDATE users SET name = ? WHERE id = ?", n, idArg(id)); err != nil {
			return api.User{}, err
		}
	}
	if ch.Handle != nil {
		h := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(*ch.Handle, "@")))
		var arg any
		if h != "" {
			if err := CheckHandle(h); err != nil {
				return api.User{}, err
			}
			arg = h
		}
		_, err := x.s.w.ExecContext(ctx, "UPDATE users SET handle = ? WHERE id = ?", arg, idArg(id))
		if IsUnique(err) {
			return api.User{}, fmt.Errorf("someone has the handle %s: %w", h, api.ErrExists)
		}
		if err != nil {
			return api.User{}, err
		}
	}
	if ch.Pronouns != nil {
		p := strings.TrimSpace(*ch.Pronouns)
		if len(p) > 40 {
			return api.User{}, fmt.Errorf("pronouns are at most 40 characters: %w", api.ErrInvalid)
		}
		if _, err := x.s.w.ExecContext(ctx, "UPDATE users SET pronouns = ? WHERE id = ?", p, idArg(id)); err != nil {
			return api.User{}, err
		}
	}
	if ch.Avatar != nil {
		var arg any
		if *ch.Avatar != ([16]byte{}) {
			arg = idArg(*ch.Avatar)
		}
		if _, err := x.s.w.ExecContext(ctx, "UPDATE users SET avatar = ? WHERE id = ?", arg, idArg(id)); err != nil {
			return api.User{}, err
		}
	}
	return x.Get(ctx, id)
}

func (x users) IsAvatar(ctx context.Context, blob [16]byte) (bool, error) {
	var ok bool
	err := x.s.w.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM users WHERE avatar = ?)", idArg(blob)).Scan(&ok)
	return ok, err
}

func (x users) Get(ctx context.Context, id [16]byte) (api.User, error) {
	return x.one(ctx, "id = ?", idArg(id), "person "+ids.Hex(id))
}

func (x users) GetByPrincipal(ctx context.Context, p string) (api.User, error) {
	return x.one(ctx, "principal = ?", p, "person "+p)
}

func (x users) List(ctx context.Context, q api.UserQuery) (api.UserPage, error) {
	limit := q.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	where := "1 = 1"
	var args []any
	if !q.IncludeDisabled {
		where += " AND NOT disabled"
	}
	if q.After != "" {
		a, ok := ids.Parse(q.After)
		if !ok {
			return api.UserPage{}, fmt.Errorf("a bad cursor: %w", api.ErrInvalid)
		}
		where += " AND id > ?"
		args = append(args, idArg(a))
	}
	args = append(args, limit+1)
	us, err := collectUsers(x.s.w.QueryContext(ctx, "SELECT "+userCols+" FROM users WHERE "+where+" ORDER BY id LIMIT ?", args...))
	if err != nil {
		return api.UserPage{}, err
	}
	page := api.UserPage{Users: us}
	if len(us) > limit {
		page.Users = us[:limit]
		page.Next = ids.Hex(us[limit-1].ID)
	}
	return page, nil
}

func (x users) Search(ctx context.Context, text string, limit int) ([]api.User, error) {
	if limit <= 0 || limit > 100 {
		limit = 10
	}
	text = strings.TrimPrefix(strings.TrimSpace(strings.ToLower(text)), "@")
	words := strings.Fields(text)
	if len(words) == 0 {
		return []api.User{}, nil
	}
	all, err := collectUsers(x.s.w.QueryContext(ctx, "SELECT "+userCols+" FROM users WHERE NOT disabled"))
	if err != nil {
		return nil, err
	}
	var out []api.User
	for _, u := range all {
		hay := strings.ToLower(strings.Join([]string{u.Handle, u.Name, u.Login, u.Email}, " "))
		ok := true
		for _, w := range words {
			if !strings.Contains(hay, w) {
				ok = false
				break
			}
		}
		if ok {
			out = append(out, u)
		}
	}
	rank := func(u api.User) int {
		switch {
		case u.Handle == text:
			return 0
		case strings.HasPrefix(u.Handle, text):
			return 1
		case strings.HasPrefix(strings.ToLower(u.Name), text):
			return 2
		case strings.Contains(strings.ToLower(u.Name), " "+text):
			return 3
		}
		return 4
	}
	sort.SliceStable(out, func(i, j int) bool {
		ri, rj := rank(out[i]), rank(out[j])
		if ri != rj {
			return ri < rj
		}
		if strings.ToLower(out[i].Name) != strings.ToLower(out[j].Name) {
			return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
		}
		return ids.Hex(out[i].ID) < ids.Hex(out[j].ID)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (x users) SetDisabled(ctx context.Context, id [16]byte, disabled bool) (api.User, error) {
	tx, err := x.s.w.BeginTx(ctx, nil)
	if err != nil {
		return api.User{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var was, admin bool
	err = tx.QueryRowContext(ctx, `SELECT u.disabled, EXISTS (SELECT 1 FROM group_members m JOIN groups g ON g.id = m.group_id
			WHERE m.user_id = u.id AND g.name = 'admins' AND g.builtin)
		FROM users u WHERE u.id = ?`, idArg(id)).Scan(&was, &admin)
	if errors.Is(err, sql.ErrNoRows) {
		return api.User{}, fmt.Errorf("person %s: %w", ids.Hex(id), api.ErrNotFound)
	}
	if err != nil {
		return api.User{}, err
	}
	if disabled && !was && admin {
		var enabled int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM group_members m JOIN groups g ON g.id = m.group_id
			JOIN users u ON u.id = m.user_id WHERE g.name = 'admins' AND g.builtin AND NOT u.disabled`).Scan(&enabled); err != nil {
			return api.User{}, err
		}
		if enabled <= 1 {
			return api.User{}, fmt.Errorf("they are the last administrator: %w", api.ErrPrecondition)
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE users SET disabled = ? WHERE id = ?", boolValue(disabled), idArg(id)); err != nil {
		return api.User{}, err
	}
	if err := tx.Commit(); err != nil {
		return api.User{}, err
	}
	return x.Get(ctx, id)
}

func (x users) IsAdmin(ctx context.Context, principal string) (bool, error) {
	var ok bool
	err := x.s.w.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM users u JOIN group_members m ON m.user_id = u.id
		JOIN groups g ON g.id = m.group_id WHERE u.principal = ? AND NOT u.disabled AND g.name = 'admins' AND g.builtin)`, principal).Scan(&ok)
	return ok, err
}

func (x users) PrincipalsOf(ctx context.Context, principal string) ([]string, error) {
	rows, err := x.s.w.QueryContext(ctx, `SELECT 'group:' || g.name FROM users u JOIN group_members m ON m.user_id = u.id
		JOIN groups g ON g.id = m.group_id WHERE u.principal = ? AND NOT u.disabled`, principal)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var groups []string
	for rows.Next() {
		var g string
		if err := rows.Scan(&g); err != nil {
			return nil, err
		}
		groups = append(groups, g)
	}
	out := []string{principal}
	if strings.HasPrefix(principal, "user:") || strings.HasPrefix(principal, "node:") {
		out = append(out, "*")
	}
	out = append(out, groups...)
	sort.Strings(out[1:])
	return out, rows.Err()
}

const groupCols = `g.id, g.name, g.description, g.builtin, (SELECT count(*) FROM group_members m WHERE m.group_id = g.id)`

func scanGroup(row scanner) (api.Group, error) {
	var g api.Group
	var id []byte
	var n int64
	err := row.Scan(&id, &g.Name, &g.Description, &g.Builtin, &n)
	g.ID, g.Members, g.Principal = idOf(id), int(n), "group:"+g.Name
	return g, err
}

func (x users) Groups(ctx context.Context) ([]api.Group, error) {
	rows, err := x.s.w.QueryContext(ctx, "SELECT "+groupCols+" FROM groups g ORDER BY g.name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.Group{}
	for rows.Next() {
		g, err := scanGroup(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (x users) CreateGroup(ctx context.Context, name, description string) (api.Group, error) {
	if err := names.Group(name); err != nil {
		return api.Group{}, err
	}
	id := ids.New()
	if _, err := x.s.w.ExecContext(ctx, `INSERT INTO groups (id, name, description, created_at) VALUES (?, ?, ?, ?)`,
		idArg(id), name, description, now()); err != nil {
		if IsUnique(err) {
			return api.Group{}, fmt.Errorf("group %s: %w", name, api.ErrExists)
		}
		return api.Group{}, err
	}
	return scanGroup(x.s.w.QueryRowContext(ctx, "SELECT "+groupCols+" FROM groups g WHERE g.id = ?", idArg(id)))
}

func (x users) DeleteGroup(ctx context.Context, id [16]byte) error {
	tx, err := x.s.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var name string
	var builtin bool
	err = tx.QueryRowContext(ctx, "SELECT name, builtin FROM groups WHERE id = ?", idArg(id)).Scan(&name, &builtin)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if builtin {
		return fmt.Errorf("group %s is built in: %w", name, api.ErrPrecondition)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM grants WHERE principal = ?", "group:"+name); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM groups WHERE id = ?", idArg(id)); err != nil {
		return err
	}
	return tx.Commit()
}

func (x users) AddMember(ctx context.Context, group, user [16]byte) error {
	_, err := x.s.w.ExecContext(ctx, "INSERT INTO group_members (group_id, user_id) VALUES (?, ?) ON CONFLICT DO NOTHING", idArg(group), idArg(user))
	if IsForeignKey(err) {
		return fmt.Errorf("the group or the person: %w", api.ErrNotFound)
	}
	return err
}

func (x users) RemoveMember(ctx context.Context, group, user [16]byte) error {
	tx, err := x.s.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var admins, member bool
	var count int
	err = tx.QueryRowContext(ctx, `SELECT g.name = 'admins' AND g.builtin,
			EXISTS (SELECT 1 FROM group_members m WHERE m.group_id = g.id AND m.user_id = ?),
			(SELECT count(*) FROM group_members m WHERE m.group_id = g.id)
		FROM groups g WHERE g.id = ?`, idArg(user), idArg(group)).Scan(&admins, &member, &count)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !member {
		return nil
	}
	if err != nil {
		return err
	}
	if admins && count <= 1 {
		return fmt.Errorf("they are the last administrator: %w", api.ErrPrecondition)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM group_members WHERE group_id = ? AND user_id = ?", idArg(group), idArg(user)); err != nil {
		return err
	}
	return tx.Commit()
}

func (x users) Members(ctx context.Context, group [16]byte) ([]api.User, error) {
	var ok bool
	if err := x.s.w.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM groups WHERE id = ?)", idArg(group)).Scan(&ok); err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("group %s: %w", ids.Hex(group), api.ErrNotFound)
	}
	return collectUsers(x.s.w.QueryContext(ctx, "SELECT "+userCols+` FROM users
		WHERE EXISTS (SELECT 1 FROM group_members m WHERE m.group_id = ? AND m.user_id = users.id) ORDER BY id`, idArg(group)))
}
