package data

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
)

// SpaceURI is a space's resource.
func SpaceURI(id [16]byte) string { return "space://" + hex.EncodeToString(id[:]) }

// PluginURI is a plugin's resource, the container of its global rows.
func PluginURI(plugin string) string { return "plugin://" + plugin }

// RowURI is the resource of a row of a global collection.
func RowURI(plugin, collection string, id [16]byte) string {
	return "row://" + plugin + "/" + collection + "/" + hex.EncodeToString(id[:])
}

// who is an actor as the data layer sees it, for one collection.
type who struct {
	api.Actor
	// all: every row of the collection at every level (Rookery, the local
	// socket, an administrator, a plugin serving no one on its own).
	all bool
	// admin: a member of admins, or Rookery itself.
	admin bool
	// principal is whose levels count: the person, or plugin:<id>.
	principal string
	// person is the person's principal, or "".
	person string
	// user is the person's id, when they have a row.
	user *[16]byte
}

// by is the principal a write records.
func (w who) by() string {
	if w.Plugin != "" {
		if w.person != "" {
			return w.person
		}
		return "plugin:" + w.Plugin
	}
	return w.Principal
}

// resolve finds who an actor is for a collection of namespace ns.
func (d *Data) resolve(ctx context.Context, a api.Actor, ns string) (who, error) {
	w := who{Actor: a}
	if a.Trusted() {
		w.all, w.admin, w.principal = true, true, a.Principal
		return w, nil
	}
	if a.Plugin != "" {
		w.principal = "plugin:" + a.Plugin
		if strings.HasPrefix(a.Principal, "user:") {
			w.principal, w.person = a.Principal, a.Principal
		} else if a.Plugin == ns {
			w.all = true
		}
	} else {
		switch {
		case strings.HasPrefix(a.Principal, "user:"):
			w.principal, w.person = a.Principal, a.Principal
		case strings.HasPrefix(a.Principal, "node:"):
			w.principal = a.Principal
		default:
			// A guest from another hub reaches what grants to its
			// principal give, and is never an administrator.
			if _, _, ok := api.GuestOf(a.Principal); ok {
				w.principal = a.Principal
				return w, nil
			}
			return w, fmt.Errorf("the call names no principal: %w", api.ErrDenied)
		}
		admin, err := api.IsAdmin(ctx, d.o.Platform.Users(), a)
		if err != nil {
			return w, err
		}
		w.admin, w.all = admin, admin
	}
	if w.person != "" {
		u, err := d.o.Platform.Users().GetByPrincipal(ctx, w.person)
		switch {
		case err == nil:
			if u.Disabled {
				return w, fmt.Errorf("%s is disabled: %w", w.person, api.ErrDenied)
			}
			id := u.ID
			w.user = &id
		case !errors.Is(err, api.ErrNotFound):
			return w, err
		}
	}
	return w, nil
}

// readable reports the spaces among ids the caller holds at least l on.
func (d *Data) spacesAt(ctx context.Context, w who, ids [][16]byte, l api.Level) ([][16]byte, error) {
	if w.all {
		return ids, nil
	}
	uris := make([]string, len(ids))
	byURI := map[string][16]byte{}
	for i, id := range ids {
		uris[i] = SpaceURI(id)
		byURI[uris[i]] = id
	}
	ok, err := d.o.Platform.Access().Filter(ctx, w.principal, uris, l)
	if err != nil {
		return nil, err
	}
	out := make([][16]byte, 0, len(ok))
	for _, u := range ok {
		out = append(out, byURI[u])
	}
	return out, nil
}

// levelOn is the caller's level on a resource.
func (d *Data) levelOn(ctx context.Context, w who, resource string) (api.Level, error) {
	if w.all {
		return api.LevelManage, nil
	}
	return d.o.Platform.Access().Level(ctx, w.principal, resource)
}

// checkCollection refuses a caller a collection is not for.
func (d *Data) checkCollection(c *Collection, w who) error {
	ownSelf := w.Plugin == c.Plugin && w.person == ""
	if c.Def.access().Admin && !w.admin && !ownSelf {
		return fmt.Errorf("the collection %s.%s is for administrators: %w", c.Plugin, c.Def.Name, api.ErrDenied)
	}
	if w.Plugin != "" && w.Plugin != c.Plugin {
		return fmt.Errorf("the plugin %s uses its own collections, not those of %s: %w", w.Plugin, c.Plugin, api.ErrDenied)
	}
	return nil
}

// rowLevel is the caller's level on one row.
func (d *Data) rowLevel(ctx context.Context, c *Collection, w who, space, user *[16]byte, id [16]byte) (api.Level, error) {
	if w.all {
		return api.LevelManage, nil
	}
	switch c.Def.scope() {
	case ScopeSpace:
		if space == nil {
			return api.LevelNone, nil
		}
		return d.levelOn(ctx, w, SpaceURI(*space))
	case ScopeUser:
		if user != nil && w.user != nil && *user == *w.user {
			return api.LevelManage, nil
		}
		return api.LevelNone, nil
	}
	a, err := d.levelOn(ctx, w, PluginURI(c.Plugin))
	if err != nil {
		return 0, err
	}
	b, err := d.levelOn(ctx, w, RowURI(c.Plugin, c.Def.Name, id))
	return max(a, b), err
}

// scopeSQL is the condition that limits a query to the rows the caller
// may read at level l, in the given spaces (all readable ones when
// empty).
func (d *Data) scopeSQL(ctx context.Context, c *Collection, w who, spaces [][16]byte, l api.Level, a *args, alias string) (string, error) {
	col := func(n string) string {
		if alias != "" {
			return alias + "." + n
		}
		return n
	}
	switch c.Def.scope() {
	case ScopeSpace:
		if len(spaces) == 0 {
			if w.all {
				return "TRUE", nil
			}
			all, err := d.allSpaces(ctx)
			if err != nil {
				return "", err
			}
			spaces = all
		}
		ok, err := d.spacesAt(ctx, w, spaces, l)
		if err != nil {
			return "", err
		}
		if len(ok) == 0 {
			return "FALSE", nil
		}
		return col("space_id") + " = ANY(" + a.add(ok) + "::uuid[])", nil
	case ScopeUser:
		if w.all && w.user == nil {
			return "TRUE", nil
		}
		if w.user == nil {
			return "FALSE", nil
		}
		return col("user_id") + " = " + a.add(*w.user) + "::uuid", nil
	}
	if w.all {
		return "TRUE", nil
	}
	lv, err := d.levelOn(ctx, w, PluginURI(c.Plugin))
	if err != nil {
		return "", err
	}
	if lv >= l {
		return "TRUE", nil
	}
	ps, err := d.o.Platform.Users().PrincipalsOf(ctx, w.principal)
	if err != nil {
		return "", err
	}
	prefix := a.add("row://" + c.Plugin + "/" + c.Def.Name + "/")
	p := a.add(ps)
	return fmt.Sprintf(`(EXISTS (SELECT 1 FROM rookery.grants g WHERE g.resource = %[1]s || replace(%[3]s::text, '-', '')
		AND g.principal = ANY(%[2]s::text[]) AND g.level >= %[4]d)
		OR EXISTS (SELECT 1 FROM rookery.owners o WHERE o.resource = %[1]s || replace(%[3]s::text, '-', '')
		AND o.principal = ANY(%[2]s::text[])))`, prefix, p, col("id"), int(l)), nil
}

func (d *Data) allSpaces(ctx context.Context) ([][16]byte, error) {
	rows, err := dbtx.On(ctx, d.o.Pool).Query(ctx, "SELECT id FROM rookery.spaces")
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[[16]byte])
}

func isUnique(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}

func isCheck(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && (pe.Code == "23514" || pe.Code == "22P02" || pe.Code == "22007" || pe.Code == "22008")
}
