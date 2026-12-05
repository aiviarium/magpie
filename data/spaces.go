package data

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
	"github.com/aiviarium/rookery/platform/internal/ids"
)

// Space is a space as a caller sees it.
type Space struct {
	ID        [16]byte
	Slug      string
	Name      string
	Kind      string
	Owner     string
	Personal  bool
	CreatedAt time.Time
	Level     api.Level // the caller's
	// Parent is the space it sits in, nil at the top.
	Parent      *[16]byte
	Description string
	Archived    bool
	// Key is short, unique and never changes; references such as ROOK-12
	// start with it. Personal spaces have none.
	Key string
}

// SpaceKind is a kind of space a plugin contributes.
type SpaceKind struct {
	Kind, Plugin, Label, Description string
}

// PersonalKind is the kind of personal spaces.
const PersonalKind = "personal"

const spaceCols = "id, slug, name, kind, owner, personal, created_at, parent, description, archived, coalesce(key, '')"

func scanSpaces(rows pgx.Rows) ([]Space, error) {
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Space, error) {
		var s Space
		err := r.Scan(&s.ID, &s.Slug, &s.Name, &s.Kind, &s.Owner, &s.Personal, &s.CreatedAt, &s.Parent, &s.Description, &s.Archived, &s.Key)
		s.CreatedAt = s.CreatedAt.UTC()
		return s, err
	})
}

// Slugify makes a slug of a name: lowercase letters, digits and dashes.
func Slugify(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if r < utf8.RuneSelf && (r >= 'a' && r <= 'z' || r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
		} else if b.Len() > 0 && !dash {
			b.WriteByte('-')
			dash = true
		}
	}
	s := strings.TrimRight(b.String(), "-")
	if len(s) > 48 {
		s = strings.TrimRight(s[:48], "-")
	}
	if s == "" {
		return "space"
	}
	return s
}

// checkKey checks a space's key: 2 to 10 uppercase ASCII letters and
// digits, starting with a letter.
func checkKey(k string) error {
	ok := len(k) >= 2 && len(k) <= 10 && k[0] >= 'A' && k[0] <= 'Z'
	for i := 0; ok && i < len(k); i++ {
		ok = k[i] >= 'A' && k[i] <= 'Z' || k[i] >= '0' && k[i] <= '9'
	}
	if !ok {
		return fmt.Errorf("a space's key is 2 to 10 uppercase letters and digits, starting with a letter: %w", api.ErrInvalid)
	}
	return nil
}

// KeyOf makes a key of a name: the initials of a name of several words,
// or the start of a single word, such as RWC for Rookery Web Console and
// ROOK for Rookery.
func KeyOf(name string) string {
	var words [][]byte
	for _, w := range strings.FieldsFunc(strings.ToUpper(name), func(r rune) bool {
		return r >= utf8.RuneSelf || (r < 'A' || r > 'Z') && (r < '0' || r > '9')
	}) {
		words = append(words, []byte(w))
	}
	var k []byte
	if len(words) > 1 {
		for _, w := range words {
			if len(k) < 4 {
				k = append(k, w[0])
			}
		}
	}
	if len(k) < 2 && len(words) > 0 {
		k = words[0][:min(4, len(words[0]))]
	}
	key := string(k)
	if key == "" || key[0] < 'A' || key[0] > 'Z' {
		key = "S" + key
	}
	if len(key) > 4 {
		key = key[:4]
	}
	if len(key) < 2 {
		key += "X"
	}
	return key
}

// freeKey is base, or base2 and on, whichever no space has.
func freeKey(ctx context.Context, tx pgx.Tx, base string) (string, error) {
	key := base
	for n := 2; ; n++ {
		var taken bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM rookery.spaces WHERE key = $1)", key).Scan(&taken); err != nil {
			return "", err
		}
		if !taken {
			return key, nil
		}
		key = base + strconv.Itoa(n)
	}
}

func checkSlug(s string) error {
	if s == "" || len(s) > 48 || Slugify(s) != s {
		return fmt.Errorf("a slug is 1 to 48 lowercase letters, digits and single dashes: %w", api.ErrInvalid)
	}
	return nil
}

func checkSpaceName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 100 || strings.ContainsRune(name, 0) {
		return "", fmt.Errorf("a space's name is 1 to 100 characters: %w", api.ErrInvalid)
	}
	return name, nil
}

// freeSlug is base, or base-2 and on, whichever no space has.
func freeSlug(ctx context.Context, tx pgx.Tx, base string) (string, error) {
	slug := base
	for n := 2; ; n++ {
		var taken bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM rookery.spaces WHERE slug = $1)", slug).Scan(&taken); err != nil {
			return "", err
		}
		if !taken {
			return slug, nil
		}
		slug = base + "-" + strconv.Itoa(n)
	}
}

// EnsurePersonal makes a person's personal space unless they have one,
// and returns it. Sign-in calls it; reading the personal space does too.
func (d *Data) EnsurePersonal(ctx context.Context, principal string) (Space, error) {
	if !strings.HasPrefix(principal, "user:") {
		return Space{}, fmt.Errorf("only a person has a personal space: %w", api.ErrInvalid)
	}
	get := func() ([]Space, error) {
		rows, err := dbtx.On(ctx, d.o.Pool).Query(ctx, "SELECT "+spaceCols+" FROM rookery.spaces WHERE owner = $1 AND personal", principal)
		if err != nil {
			return nil, err
		}
		return scanSpaces(rows)
	}
	if ss, err := get(); err != nil || len(ss) == 1 {
		if err != nil {
			return Space{}, err
		}
		return ss[0], nil
	}
	name, local := "Personal", personName(principal)
	if u, err := d.o.Platform.Users().GetByPrincipal(ctx, principal); err == nil {
		if u.Name != "" {
			name = u.Name
		}
		if at := strings.IndexByte(u.Email, '@'); at > 0 {
			local = u.Email[:at]
		} else if u.Name != "" {
			local = u.Name
		}
	} else if !errors.Is(err, api.ErrNotFound) {
		return Space{}, err
	}
	var made bool
	id := ids.New()
	err := dbtx.Begin(ctx, d.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('rookery.spaces', 0))"); err != nil {
			return err
		}
		slug, err := freeSlug(ctx, tx, "~"+Slugify(local))
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO rookery.spaces (id, slug, name, kind, owner, personal) VALUES ($1, $2, $3, $4, $5, true)
			ON CONFLICT (owner) WHERE personal DO NOTHING`, id, slug, name, PersonalKind, principal)
		made = err == nil && tag.RowsAffected() == 1
		return err
	})
	if err != nil {
		return Space{}, err
	}
	if made {
		if err := d.o.Platform.Access().SetOwner(ctx, SpaceURI(id), principal); err != nil {
			return Space{}, err
		}
	}
	ss, err := get()
	if err != nil {
		return Space{}, err
	}
	if len(ss) == 0 {
		return Space{}, fmt.Errorf("the personal space of %s: %w", principal, api.ErrNotFound)
	}
	return ss[0], nil
}

// Spaces lists the spaces the actor may view: their personal space
// first, then by name.
func (d *Data) Spaces(ctx context.Context, a api.Actor) ([]Space, error) {
	w, err := d.resolve(ctx, a, "")
	if err != nil {
		return nil, err
	}
	if w.person != "" {
		if _, err := d.EnsurePersonal(ctx, w.person); err != nil {
			return nil, err
		}
	}
	rows, err := dbtx.On(ctx, d.o.Pool).Query(ctx, "SELECT "+spaceCols+" FROM rookery.spaces ORDER BY name, id")
	if err != nil {
		return nil, err
	}
	ss, err := scanSpaces(rows)
	if err != nil {
		return nil, err
	}
	var mine []Space
	for _, s := range ss {
		// In a list, nobody sees another's personal space.
		if !s.Personal || s.Owner == w.person {
			mine = append(mine, s)
		}
	}
	if !w.all {
		uris := make([]string, len(mine))
		for i, s := range mine {
			uris[i] = SpaceURI(s.ID)
		}
		ok, err := d.o.Platform.Access().Filter(ctx, w.principal, uris, api.LevelView)
		if err != nil {
			return nil, err
		}
		keep := map[string]bool{}
		for _, u := range ok {
			keep[u] = true
		}
		var out []Space
		for _, s := range mine {
			if keep[SpaceURI(s.ID)] {
				out = append(out, s)
			}
		}
		mine = out
	}
	for i := range mine {
		if mine[i].Level, err = d.levelOn(ctx, w, SpaceURI(mine[i].ID)); err != nil {
			return nil, err
		}
	}
	sort.SliceStable(mine, func(i, j int) bool { return mine[i].Personal && !mine[j].Personal })
	return mine, nil
}

// SpaceRef names a space: by ID, by Slug, or the actor's Personal one.
type SpaceRef struct {
	ID       *[16]byte
	Slug     string
	Personal bool
}

// Space returns one space with the actor's level on it. One the actor
// may not view is not found.
func (d *Data) Space(ctx context.Context, a api.Actor, ref SpaceRef) (Space, error) {
	w, err := d.resolve(ctx, a, "")
	if err != nil {
		return Space{}, err
	}
	var s Space
	switch {
	case ref.Personal:
		if w.person == "" {
			return Space{}, fmt.Errorf("only a person has a personal space: %w", api.ErrNotFound)
		}
		if s, err = d.EnsurePersonal(ctx, w.person); err != nil {
			return Space{}, err
		}
	default:
		q, arg, what := "SELECT "+spaceCols+" FROM rookery.spaces WHERE slug = $1", any(ref.Slug), ref.Slug
		if ref.ID != nil {
			q, arg, what = "SELECT "+spaceCols+" FROM rookery.spaces WHERE id = $1", *ref.ID, ids.Hex(*ref.ID)
		}
		rows, err := dbtx.On(ctx, d.o.Pool).Query(ctx, q, arg)
		if err != nil {
			return Space{}, err
		}
		ss, err := scanSpaces(rows)
		if err != nil {
			return Space{}, err
		}
		notFound := fmt.Errorf("no space %s: %w", what, api.ErrNotFound)
		if len(ss) == 0 {
			return Space{}, notFound
		}
		s = ss[0]
		if s.Personal && s.Owner != w.person && !w.admin {
			return Space{}, notFound
		}
	}
	if s.Level, err = d.levelOn(ctx, w, SpaceURI(s.ID)); err != nil {
		return Space{}, err
	}
	if s.Level < api.LevelView {
		return Space{}, fmt.Errorf("no space %s: %w", s.Slug, api.ErrNotFound)
	}
	return s, nil
}

// NewSpace is a space to make.
type NewSpace struct {
	// Key is made from the name when empty.
	Name, Slug, Kind, Description, Key string
	// Parent is the space to make it in, which needs manage there.
	Parent *[16]byte
}

func checkDescription(s string) (string, error) {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > 2000 || strings.ContainsRune(s, 0) {
		return "", fmt.Errorf("a space's description is at most 2000 characters: %w", api.ErrInvalid)
	}
	return s, nil
}

// parentFor checks a space may hold another: the actor manages it, and it
// is no one's personal space.
func (d *Data) parentFor(ctx context.Context, a api.Actor, id [16]byte) error {
	p, err := d.Space(ctx, a, SpaceRef{ID: &id})
	if err != nil {
		return err
	}
	if p.Personal {
		return fmt.Errorf("a personal space holds no spaces: %w", api.ErrInvalid)
	}
	if p.Level < api.LevelManage {
		return fmt.Errorf("making a space in %s needs manage on it: %w", p.Slug, api.ErrDenied)
	}
	return nil
}

// CreateSpace makes a space of a kind Rookery or a plugin contributes,
// owned by the actor, at the top or in another space.
func (d *Data) CreateSpace(ctx context.Context, a api.Actor, n NewSpace) (Space, error) {
	w, err := d.resolve(ctx, a, "")
	if err != nil {
		return Space{}, err
	}
	name, slug, kind := n.Name, n.Slug, n.Kind
	if name, err = checkSpaceName(name); err != nil {
		return Space{}, err
	}
	desc, err := checkDescription(n.Description)
	if err != nil {
		return Space{}, err
	}
	if slug != "" {
		if err := checkSlug(slug); err != nil {
			return Space{}, err
		}
	}
	if n.Key != "" {
		if err := checkKey(n.Key); err != nil {
			return Space{}, err
		}
	}
	var known bool
	if err := dbtx.On(ctx, d.o.Pool).QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM rookery.space_kinds WHERE kind = $1)", kind).Scan(&known); err != nil {
		return Space{}, err
	}
	if !known || kind == PersonalKind {
		return Space{}, fmt.Errorf("no plugin contributes the space kind %q: %w", kind, api.ErrInvalid)
	}
	if n.Parent != nil {
		if err := d.parentFor(ctx, a, *n.Parent); err != nil {
			return Space{}, err
		}
	}
	id := ids.New()
	owner := w.by()
	err = dbtx.Begin(ctx, d.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('rookery.spaces', 0))"); err != nil {
			return err
		}
		s := slug
		if s == "" {
			if s, err = freeSlug(ctx, tx, Slugify(name)); err != nil {
				return err
			}
		}
		k := n.Key
		if k == "" {
			if k, err = freeKey(ctx, tx, KeyOf(name)); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, "INSERT INTO rookery.spaces (id, slug, name, kind, owner, parent, description, key) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)",
			id, s, name, kind, owner, n.Parent, desc, k)
		return err
	})
	if isUnique(err) {
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.ConstraintName == "spaces_key" {
			return Space{}, fmt.Errorf("a space has the key %s: %w", n.Key, api.ErrExists)
		}
		return Space{}, fmt.Errorf("a space has the slug %s: %w", slug, api.ErrExists)
	}
	if err != nil {
		return Space{}, err
	}
	undo := func(err error) (Space, error) {
		_, _ = dbtx.On(ctx, d.o.Pool).Exec(context.WithoutCancel(ctx), "DELETE FROM rookery.spaces WHERE id = $1", id)
		return Space{}, err
	}
	if err := d.o.Platform.Access().SetOwner(ctx, SpaceURI(id), owner); err != nil {
		return undo(err)
	}
	if n.Parent != nil {
		if err := d.o.Platform.Access().SetParent(ctx, SpaceURI(id), SpaceURI(*n.Parent)); err != nil {
			return undo(err)
		}
	}
	return d.Space(ctx, a, SpaceRef{ID: &id})
}

// SpaceChange is what to change about a space; nil fields stay.
type SpaceChange struct {
	Name, Slug, Description *string
	Archived                *bool
	// Parent moves it into another space, which needs manage there;
	// TopLevel moves it out of its parent, which needs manage on the
	// installation.
	Parent   *[16]byte
	TopLevel bool
}

// UpdateSpace changes a space or moves it; it needs manage on it.
func (d *Data) UpdateSpace(ctx context.Context, a api.Actor, id [16]byte, ch SpaceChange) (Space, error) {
	s, err := d.Space(ctx, a, SpaceRef{ID: &id})
	if err != nil {
		return Space{}, err
	}
	if s.Level < api.LevelManage {
		return Space{}, fmt.Errorf("changing a space needs manage on %s: %w", SpaceURI(id), api.ErrDenied)
	}
	if ch.Name != nil {
		if s.Name, err = checkSpaceName(*ch.Name); err != nil {
			return Space{}, err
		}
	}
	if ch.Slug != nil {
		slug := *ch.Slug
		if err := checkSlug(strings.TrimPrefix(slug, "~")); err != nil {
			return Space{}, err
		}
		if s.Personal && !strings.HasPrefix(slug, "~") || !s.Personal && strings.HasPrefix(slug, "~") {
			return Space{}, fmt.Errorf("the slugs of personal spaces, and only they, start with ~: %w", api.ErrInvalid)
		}
		s.Slug = slug
	}
	if ch.Description != nil {
		if s.Description, err = checkDescription(*ch.Description); err != nil {
			return Space{}, err
		}
	}
	if ch.Archived != nil {
		s.Archived = *ch.Archived
	}
	moved := false
	switch {
	case ch.Parent != nil && ch.TopLevel:
		return Space{}, fmt.Errorf("a space moves into a parent or to the top, not both: %w", api.ErrInvalid)
	case ch.Parent != nil:
		if s.Personal {
			return Space{}, fmt.Errorf("a personal space sits in no other: %w", api.ErrInvalid)
		}
		if err := d.parentFor(ctx, a, *ch.Parent); err != nil {
			return Space{}, err
		}
		var cycle bool
		if err := dbtx.On(ctx, d.o.Pool).QueryRow(ctx, `WITH RECURSIVE up(id, parent, depth) AS (
				SELECT id, parent, 0 FROM rookery.spaces WHERE id = $1
				UNION ALL
				SELECT s.id, s.parent, up.depth + 1 FROM rookery.spaces s JOIN up ON s.id = up.parent WHERE up.depth < 32
			) SELECT EXISTS (SELECT 1 FROM up WHERE id = $2)`, *ch.Parent, id).Scan(&cycle); err != nil {
			return Space{}, err
		}
		if cycle {
			return Space{}, fmt.Errorf("a space cannot sit in itself or in a space inside it: %w", api.ErrInvalid)
		}
		p := *ch.Parent
		s.Parent, moved = &p, true
	case ch.TopLevel && s.Parent != nil:
		w, err := d.resolve(ctx, a, "")
		if err != nil {
			return Space{}, err
		}
		if !w.admin {
			return Space{}, fmt.Errorf("moving a space to the top needs an administrator: %w", api.ErrDenied)
		}
		s.Parent, moved = nil, true
	}
	_, err = dbtx.On(ctx, d.o.Pool).Exec(ctx, `UPDATE rookery.spaces SET name = $2, slug = $3, description = $4, archived = $5, parent = $6, updated_at = now()
		WHERE id = $1`, id, s.Name, s.Slug, s.Description, s.Archived, s.Parent)
	if isUnique(err) {
		return Space{}, fmt.Errorf("a space has the slug %s: %w", s.Slug, api.ErrExists)
	}
	if err != nil {
		return Space{}, err
	}
	if moved {
		parent := ""
		if s.Parent != nil {
			parent = SpaceURI(*s.Parent)
		}
		if err := d.o.Platform.Access().SetParent(ctx, SpaceURI(id), parent); err != nil {
			return Space{}, err
		}
	}
	return s, nil
}

// SpaceKinds lists the kinds of space plugins contribute.
func (d *Data) SpaceKinds(ctx context.Context) ([]SpaceKind, error) {
	rows, err := dbtx.On(ctx, d.o.Pool).Query(ctx, "SELECT kind, plugin, label, coalesce(description, '') FROM rookery.space_kinds ORDER BY plugin, kind")
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (SpaceKind, error) {
		var k SpaceKind
		return k, r.Scan(&k.Kind, &k.Plugin, &k.Label, &k.Description)
	})
}

// personName is a person's name in their personal space until the record
// says another: the subject of their principal.
func personName(principal string) string {
	sub, _ := api.PersonSubject(principal)
	return sub
}
