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
}

// SpaceKind is a kind of space a plugin contributes.
type SpaceKind struct {
	Kind, Plugin, Label, Description string
}

// PersonalKind is the kind of personal spaces.
const PersonalKind = "personal"

const spaceCols = "id, slug, name, kind, owner, personal, created_at"

func scanSpaces(rows pgx.Rows) ([]Space, error) {
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Space, error) {
		var s Space
		err := r.Scan(&s.ID, &s.Slug, &s.Name, &s.Kind, &s.Owner, &s.Personal, &s.CreatedAt)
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
	name, local := "Personal", strings.TrimPrefix(principal, "user:")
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

// CreateSpace makes a space of a kind a plugin contributes, owned by the
// actor.
func (d *Data) CreateSpace(ctx context.Context, a api.Actor, name, slug, kind string) (Space, error) {
	w, err := d.resolve(ctx, a, "")
	if err != nil {
		return Space{}, err
	}
	if name, err = checkSpaceName(name); err != nil {
		return Space{}, err
	}
	if slug != "" {
		if err := checkSlug(slug); err != nil {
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
		_, err := tx.Exec(ctx, "INSERT INTO rookery.spaces (id, slug, name, kind, owner) VALUES ($1, $2, $3, $4, $5)", id, s, name, kind, owner)
		return err
	})
	if isUnique(err) {
		return Space{}, fmt.Errorf("a space has the slug %s: %w", slug, api.ErrExists)
	}
	if err != nil {
		return Space{}, err
	}
	if err := d.o.Platform.Access().SetOwner(ctx, SpaceURI(id), owner); err != nil {
		_, _ = dbtx.On(ctx, d.o.Pool).Exec(context.WithoutCancel(ctx), "DELETE FROM rookery.spaces WHERE id = $1", id)
		return Space{}, err
	}
	return d.Space(ctx, a, SpaceRef{ID: &id})
}

// UpdateSpace renames a space or changes its slug; it needs manage.
func (d *Data) UpdateSpace(ctx context.Context, a api.Actor, id [16]byte, name, slug *string) (Space, error) {
	s, err := d.Space(ctx, a, SpaceRef{ID: &id})
	if err != nil {
		return Space{}, err
	}
	if s.Level < api.LevelManage {
		return Space{}, fmt.Errorf("changing a space needs manage on %s: %w", SpaceURI(id), api.ErrDenied)
	}
	if name != nil {
		if s.Name, err = checkSpaceName(*name); err != nil {
			return Space{}, err
		}
	}
	if slug != nil {
		if err := checkSlug(strings.TrimPrefix(*slug, "~")); err != nil {
			return Space{}, err
		}
		if s.Personal && !strings.HasPrefix(*slug, "~") || !s.Personal && strings.HasPrefix(*slug, "~") {
			return Space{}, fmt.Errorf("the slugs of personal spaces, and only they, start with ~: %w", api.ErrInvalid)
		}
		s.Slug = *slug
	}
	_, err = dbtx.On(ctx, d.o.Pool).Exec(ctx, "UPDATE rookery.spaces SET name = $2, slug = $3, updated_at = now() WHERE id = $1", id, s.Name, s.Slug)
	if isUnique(err) {
		return Space{}, fmt.Errorf("a space has the slug %s: %w", s.Slug, api.ErrExists)
	}
	return s, err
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
