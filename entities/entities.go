// Package entities is the index of things plugins and Rookery register so
// others can find, reference and search them: each by a URI of its
// namespace's scheme (scheme://id), with a title, a place (a space, a
// parent entity), references to other entities, and text to search.
//
// Who may see an entity is Access's: registering sets the entity's owner
// and puts it in its parent (or its space) unless it is private, so the
// grants on those reach it. The namespace that registered an entity
// always sees it.
package entities

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
)

// Limits.
const (
	// MaxSearchText is how much text of an entity is indexed.
	MaxSearchText = 64 << 10
	// MaxURIs is how many URIs Resolve and Text take at once.
	MaxURIs = 100
	// DefaultLimit and MaxLimit bound a search's page.
	DefaultLimit = 20
	MaxLimit     = 100
	// countScan is how many matches the counts by scheme look at.
	countScan = 1000
)

// TextFunc gives the text of an entity whose text is kept elsewhere, such
// as a document's; ok false falls back to the entity's own text.
type TextFunc func(ctx context.Context, uri string) (text string, ok bool, err error)

// Options configure New.
type Options struct {
	Pool     *pgxpool.Pool
	Platform api.Facilities
	// Text, if set, is asked first for an entity's text.
	Text TextFunc
	// Schemes, if set, are the schemes a namespace declares (a plugin's
	// manifest), which it may register beside its own (see SchemeOf).
	Schemes func(ctx context.Context, namespace string) ([]string, error)
	Log     *slog.Logger
}

// Entities is the entity index.
type Entities struct {
	o Options
}

// New makes the index.
func New(o Options) (*Entities, error) {
	if o.Pool == nil || o.Platform == nil {
		return nil, errors.New("entities: a pool and the platform are required")
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	return &Entities{o: o}, nil
}

// Entity is an entity as the index has it.
type Entity struct {
	URI       string
	Scheme    string
	ID        string
	Namespace string
	Title     string
	Subtitle  string
	Icon      string
	Space     *[16]byte
	Parent    string
	Private   bool
	Owner     string
	UpdatedAt time.Time
}

// Record is an entity to register or update.
type Record struct {
	URI        string
	Title      string
	Subtitle   string
	Icon       string
	Space      *[16]byte
	Parent     string
	Private    bool
	Refs       []string
	SearchText string
	// Owner holds manage on it: the person who made it, or "".
	Owner string
}

// Viewer is who reads the index.
type Viewer struct {
	// Principal is checked against Access: user:…, node:…, or
	// plugin:<id> for a plugin serving no one.
	Principal string
	// Admin sees everything.
	Admin bool
	// Namespace's own entities are always seen.
	Namespace string
}

// ParseURI splits scheme://id. A scheme is lower case letters, digits, .
// and -, starting with a letter; an id is not empty.
func ParseURI(uri string) (scheme, id string, err error) {
	scheme, id, ok := strings.Cut(uri, "://")
	if !ok || id == "" || scheme == "" || len(uri) > 2048 {
		return "", "", fmt.Errorf("%w: %q is not a URI scheme://id", api.ErrInvalid, uri)
	}
	for i, r := range scheme {
		if !schemeRune(i, r) {
			return "", "", fmt.Errorf("%w: the scheme of %q is not lower case letters, digits, . and -", api.ErrInvalid, uri)
		}
	}
	return scheme, id, nil
}

// SchemeOf reports whether a namespace may register a scheme: its own
// name, or its name and a dot and more ("notes" or "notes.note"). The
// namespace "" (an administrator, Rookery) may register any.
func SchemeOf(namespace, scheme string) bool {
	return namespace == "" || scheme == namespace || strings.HasPrefix(scheme, namespace+".")
}

// may reports whether a namespace may register a scheme: one of its own
// or one it declares.
func (e *Entities) may(ctx context.Context, namespace, scheme string) (bool, error) {
	if SchemeOf(namespace, scheme) {
		return true, nil
	}
	if e.o.Schemes == nil {
		return false, nil
	}
	declared, err := e.o.Schemes(ctx, namespace)
	if err != nil {
		return false, err
	}
	for _, d := range declared {
		if d == scheme {
			return true, nil
		}
	}
	return false, nil
}

func spaceURI(id [16]byte) string { return "space://" + hex.EncodeToString(id[:]) }

// Register registers an entity or updates it, as namespace. Its owner,
// parent and references are replaced with the record's.
func (e *Entities) Register(ctx context.Context, namespace string, r Record) (Entity, error) {
	scheme, id, err := ParseURI(r.URI)
	if err != nil {
		return Entity{}, err
	}
	if ok, err := e.may(ctx, namespace, scheme); err != nil || !ok {
		return Entity{}, errors.Join(err, fmt.Errorf("%w: %s registers entities of the schemes it declares, not %s", api.ErrDenied, namespace, scheme))
	}
	if r.Parent != "" {
		if _, _, err := ParseURI(r.Parent); err != nil {
			return Entity{}, err
		}
		if r.Parent == r.URI {
			return Entity{}, fmt.Errorf("%w: an entity is not its own parent", api.ErrInvalid)
		}
	}
	for _, ref := range r.Refs {
		if _, _, err := ParseURI(ref); err != nil {
			return Entity{}, err
		}
	}
	if len(r.Refs) > 1000 {
		return Entity{}, fmt.Errorf("%w: an entity refers to at most 1000 others", api.ErrInvalid)
	}
	text := truncate(r.SearchText, MaxSearchText)
	ns := namespace
	if ns == "" {
		ns = "rookery"
	}
	tx, err := dbtx.On(ctx, e.o.Pool).Begin(ctx)
	if err != nil {
		return Entity{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var have string
	err = tx.QueryRow(ctx, "SELECT namespace FROM rookery.entities WHERE uri = $1 FOR UPDATE", r.URI).Scan(&have)
	if err == nil && namespace != "" && have != ns {
		return Entity{}, fmt.Errorf("%w: %s is %s's entity", api.ErrDenied, r.URI, have)
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Entity{}, err
	}
	var space any
	if r.Space != nil {
		space = *r.Space
	}
	var updated time.Time
	err = tx.QueryRow(ctx, `INSERT INTO rookery.entities (scheme, id, namespace, title, subtitle, icon, space_id, parent, private, owner, search_text, search, updated_at)
		VALUES ($1, $2, $3, $4, nullif($5, ''), nullif($6, ''), $7, nullif($8, ''), $9, nullif($10, ''), $11,
		  setweight(to_tsvector('simple', $4), 'A') || setweight(to_tsvector('simple', $5), 'B') || setweight(to_tsvector('simple', $11), 'C'), now())
		ON CONFLICT (scheme, id) DO UPDATE SET namespace = EXCLUDED.namespace, title = EXCLUDED.title, subtitle = EXCLUDED.subtitle,
		  icon = EXCLUDED.icon, space_id = EXCLUDED.space_id, parent = EXCLUDED.parent, private = EXCLUDED.private, owner = EXCLUDED.owner,
		  search_text = EXCLUDED.search_text, search = EXCLUDED.search, updated_at = now()
		RETURNING updated_at`,
		scheme, id, ns, r.Title, r.Subtitle, r.Icon, space, r.Parent, r.Private, r.Owner, text).Scan(&updated)
	if err != nil {
		return Entity{}, err
	}
	if err := setRefs(ctx, tx, r.URI, "", r.Refs); err != nil {
		return Entity{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Entity{}, err
	}
	// Access: the owner, and the place grants are inherited from.
	acc := e.o.Platform.Access()
	if err := acc.SetOwner(ctx, r.URI, r.Owner); err != nil {
		return Entity{}, err
	}
	parent := r.Parent
	if parent == "" && r.Space != nil {
		parent = spaceURI(*r.Space)
	}
	if r.Private {
		parent = ""
	}
	if err := acc.SetParent(ctx, r.URI, parent); err != nil {
		return Entity{}, fmt.Errorf("entities: the parent of %s: %w", r.URI, err)
	}
	return Entity{URI: r.URI, Scheme: scheme, ID: id, Namespace: ns, Title: r.Title, Subtitle: r.Subtitle, Icon: r.Icon,
		Space: r.Space, Parent: r.Parent, Private: r.Private, Owner: r.Owner, UpdatedAt: updated}, nil
}

// setRefs replaces the references of src in field.
func setRefs(ctx context.Context, tx pgx.Tx, src, field string, targets []string) error {
	if _, err := tx.Exec(ctx, "DELETE FROM rookery.refs WHERE src = $1 AND field = $2 AND NOT (dst = ANY ($3))", src, field, targets); err != nil {
		return err
	}
	for _, t := range targets {
		if _, err := tx.Exec(ctx, "INSERT INTO rookery.refs (src, field, dst) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING", src, field, t); err != nil {
			return err
		}
	}
	return nil
}

// SetRefs replaces the references of an entity in one field, for things
// that keep references of their own (a row's ref fields, links in a
// document). The source need not be registered.
func (e *Entities) SetRefs(ctx context.Context, src, field string, targets []string) error {
	return dbtx.Begin(ctx, e.o.Pool, func(ctx context.Context, tx pgx.Tx) error { return setRefs(ctx, tx, src, field, targets) })
}

// Remove takes an entity out of the index, with its grants and the
// references it makes. References to it stay, dangling. It reports
// whether there was one; a namespace removes only its own.
func (e *Entities) Remove(ctx context.Context, namespace, uri string) (bool, error) {
	ns := namespace
	var have string
	err := dbtx.On(ctx, e.o.Pool).QueryRow(ctx, "SELECT namespace FROM rookery.entities WHERE uri = $1", uri).Scan(&have)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if ns != "" && have != ns {
		return false, fmt.Errorf("%w: %s is %s's entity", api.ErrDenied, uri, have)
	}
	err = dbtx.Begin(ctx, e.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM rookery.entities WHERE uri = $1", uri); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "DELETE FROM rookery.refs WHERE src = $1", uri)
		return err
	})
	if err != nil {
		return false, err
	}
	return true, e.o.Platform.Access().Forget(ctx, uri)
}

// Alias makes uri, of the namespace's scheme, resolve to target, which
// must exist. Setting it again replaces the target.
func (e *Entities) Alias(ctx context.Context, namespace, uri, target string) error {
	scheme, _, err := ParseURI(uri)
	if err != nil {
		return err
	}
	if _, _, err := ParseURI(target); err != nil {
		return err
	}
	if ok, err := e.may(ctx, namespace, scheme); err != nil || !ok {
		return errors.Join(err, fmt.Errorf("%w: %s makes aliases of the schemes it declares, not %s", api.ErrDenied, namespace, scheme))
	}
	if uri == target {
		return fmt.Errorf("%w: an alias names another entity", api.ErrInvalid)
	}
	var exists bool
	if err := dbtx.On(ctx, e.o.Pool).QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM rookery.entities WHERE uri = $1)", target).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("%w: no entity %s", api.ErrNotFound, target)
	}
	ns := namespace
	if ns == "" {
		ns = "rookery"
	}
	_, err = dbtx.On(ctx, e.o.Pool).Exec(ctx, `INSERT INTO rookery.entity_aliases (uri, target, namespace) VALUES ($1, $2, $3)
		ON CONFLICT (uri) DO UPDATE SET target = EXCLUDED.target, namespace = EXCLUDED.namespace, created_at = now()`, uri, target, ns)
	return err
}

// resolve follows aliases: the entity URIs the given ones name, in order.
func (e *Entities) resolve(ctx context.Context, uris []string) (map[string]string, error) {
	out := make(map[string]string, len(uris))
	for _, u := range uris {
		out[u] = u
	}
	rows, err := dbtx.On(ctx, e.o.Pool).Query(ctx, "SELECT uri, target FROM rookery.entity_aliases WHERE uri = ANY ($1)", uris)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var u, t string
		if err := rows.Scan(&u, &t); err != nil {
			return nil, err
		}
		out[u] = t
	}
	return out, rows.Err()
}

const entityCols = "uri, scheme, id, namespace, title, coalesce(subtitle, ''), coalesce(icon, ''), space_id, coalesce(parent, ''), private, coalesce(owner, ''), updated_at"

func scanEntity(row pgx.Row) (Entity, error) {
	var x Entity
	var space *[16]byte
	err := row.Scan(&x.URI, &x.Scheme, &x.ID, &x.Namespace, &x.Title, &x.Subtitle, &x.Icon, &space, &x.Parent, &x.Private, &x.Owner, &x.UpdatedAt)
	x.Space = space
	return x, err
}

func (e *Entities) load(ctx context.Context, uris []string) (map[string]Entity, error) {
	rows, err := dbtx.On(ctx, e.o.Pool).Query(ctx, "SELECT "+entityCols+" FROM rookery.entities WHERE uri = ANY ($1)", uris)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Entity{}
	for rows.Next() {
		x, err := scanEntity(rows)
		if err != nil {
			return nil, err
		}
		out[x.URI] = x
	}
	return out, rows.Err()
}

// visible keeps the entities the viewer may view, in their order.
func (e *Entities) visible(ctx context.Context, v Viewer, es []Entity) ([]Entity, error) {
	if v.Admin || len(es) == 0 {
		return es, nil
	}
	var check []string
	for _, x := range es {
		if v.Namespace == "" || x.Namespace != v.Namespace {
			check = append(check, x.URI)
		}
	}
	ok := map[string]bool{}
	if len(check) > 0 && v.Principal != "" {
		got, err := e.o.Platform.Access().Filter(ctx, v.Principal, check, api.LevelView)
		if err != nil {
			return nil, err
		}
		for _, u := range got {
			ok[u] = true
		}
	}
	out := es[:0:0]
	for _, x := range es {
		if (v.Namespace != "" && x.Namespace == v.Namespace) || ok[x.URI] {
			out = append(out, x)
		}
	}
	return out, nil
}

// Resolve answers the entities of URIs that the viewer may view, aliases
// followed, in the order asked, each once.
func (e *Entities) Resolve(ctx context.Context, v Viewer, uris []string) ([]Entity, error) {
	if len(uris) > MaxURIs {
		return nil, fmt.Errorf("%w: at most %d URIs at once", api.ErrInvalid, MaxURIs)
	}
	al, err := e.resolve(ctx, uris)
	if err != nil {
		return nil, err
	}
	var targets []string
	for _, u := range uris {
		targets = append(targets, al[u])
	}
	got, err := e.load(ctx, targets)
	if err != nil {
		return nil, err
	}
	var es []Entity
	seen := map[string]bool{}
	for _, t := range targets {
		if x, ok := got[t]; ok && !seen[t] {
			seen[t] = true
			es = append(es, x)
		}
	}
	return e.visible(ctx, v, es)
}

// Get is one entity the viewer may view, aliases followed; ErrNotFound
// for one that is not there or is not visible.
func (e *Entities) Get(ctx context.Context, v Viewer, uri string) (Entity, error) {
	es, err := e.Resolve(ctx, v, []string{uri})
	if err != nil {
		return Entity{}, err
	}
	if len(es) == 0 {
		return Entity{}, fmt.Errorf("%w: no entity %s", api.ErrNotFound, uri)
	}
	return es[0], nil
}

// Search is a search of the index.
type Search struct {
	Text    string
	Schemes []string
	Spaces  [][16]byte
	Limit   int
	After   string
}

// Hit is one match.
type Hit struct {
	Entity  Entity
	Score   float64
	Snippet string
}

// Result is a page of matches, best first, and how many match per scheme
// (counting at most a thousand matches).
type Result struct {
	Hits   []Hit
	Counts map[string]uint64
	Next   string
}

// tsQuery is a prefix query, word:* & word:*, from free text; "" when it
// has no words.
func tsQuery(text string) string {
	var words []string
	for _, w := range strings.FieldsFunc(text, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		words = append(words, strings.ToLower(w)+":*")
		if len(words) == 16 {
			break
		}
	}
	return strings.Join(words, " & ")
}

// Search finds the entities the viewer may view whose title, subtitle or
// text match the words (each as a prefix), best first; without words, the
// newest. Counts are by scheme over every scheme, ignoring Schemes.
func (e *Entities) Search(ctx context.Context, v Viewer, q Search) (Result, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = DefaultLimit
	}
	limit = min(limit, MaxLimit)
	offset := 0
	if q.After != "" {
		n, err := strconv.Atoi(q.After)
		if err != nil || n < 0 {
			return Result{}, fmt.Errorf("%w: the cursor is not one this gave", api.ErrInvalid)
		}
		offset = n
	}
	tsq := tsQuery(q.Text)
	if strings.TrimSpace(q.Text) != "" && tsq == "" {
		return Result{Counts: map[string]uint64{}}, nil
	}
	spaces := make([]any, len(q.Spaces))
	for i, s := range q.Spaces {
		spaces[i] = s
	}
	where := []string{"true"}
	args := []any{}
	arg := func(x any) string { args = append(args, x); return "$" + strconv.Itoa(len(args)) }
	score := "0::float8"
	order := "updated_at DESC, uri"
	if tsq != "" {
		p := arg(tsq)
		where = append(where, "search @@ to_tsquery('simple', "+p+")")
		score = "ts_rank(search, to_tsquery('simple', " + p + "))::float8"
		order = "score DESC, updated_at DESC, uri"
	}
	if len(q.Spaces) > 0 {
		where = append(where, "space_id = ANY ("+arg(q.Spaces)+")")
	}
	base := strings.Join(where, " AND ")
	schemeWhere := base
	if len(q.Schemes) > 0 {
		schemeWhere += " AND scheme = ANY (" + arg(q.Schemes) + ")"
	}
	res := Result{Counts: map[string]uint64{}}
	// The page: scan candidates in order until enough are visible.
	pos := offset
	batch := max(limit*4, 50)
	for len(res.Hits) < limit {
		rows, err := dbtx.On(ctx, e.o.Pool).Query(ctx, "SELECT "+entityCols+", "+score+" AS score, "+
			"left(coalesce(nullif(search_text, ''), coalesce(subtitle, '')), 200) FROM rookery.entities WHERE "+schemeWhere+
			" ORDER BY "+order+" OFFSET "+strconv.Itoa(pos)+" LIMIT "+strconv.Itoa(batch), args...)
		if err != nil {
			return Result{}, err
		}
		var cand []Entity
		scores := map[string]float64{}
		snippets := map[string]string{}
		for rows.Next() {
			var x Entity
			var space *[16]byte
			var sc float64
			var snip string
			if err := rows.Scan(&x.URI, &x.Scheme, &x.ID, &x.Namespace, &x.Title, &x.Subtitle, &x.Icon, &space, &x.Parent, &x.Private, &x.Owner, &x.UpdatedAt, &sc, &snip); err != nil {
				rows.Close()
				return Result{}, err
			}
			x.Space = space
			cand = append(cand, x)
			scores[x.URI], snippets[x.URI] = sc, snip
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return Result{}, err
		}
		vis, err := e.visible(ctx, v, cand)
		if err != nil {
			return Result{}, err
		}
		ok := map[string]bool{}
		for _, x := range vis {
			ok[x.URI] = true
		}
		for i, x := range cand {
			if !ok[x.URI] {
				continue
			}
			res.Hits = append(res.Hits, Hit{Entity: x, Score: scores[x.URI], Snippet: snippets[x.URI]})
			if len(res.Hits) == limit {
				pos += i + 1
				if i+1 < len(cand) || len(cand) == batch {
					res.Next = strconv.Itoa(pos)
				}
				break
			}
		}
		if len(res.Hits) == limit {
			break
		}
		pos += len(cand)
		if len(cand) < batch {
			break
		}
	}
	if res.Next != "" {
		// Is there a visible one after? Only say so when there is a
		// candidate; a last empty page is acceptable.
		var more bool
		if err := dbtx.On(ctx, e.o.Pool).QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM rookery.entities WHERE "+schemeWhere+" ORDER BY 1 OFFSET "+res.Next+")", args...).Scan(&more); err == nil && !more {
			res.Next = ""
		}
	}
	// Counts by scheme over what the viewer may view.
	rows, err := dbtx.On(ctx, e.o.Pool).Query(ctx, "SELECT "+entityCols+" FROM rookery.entities WHERE "+base+" ORDER BY "+strings.ReplaceAll(order, "score DESC, ", "")+
		" LIMIT "+strconv.Itoa(countScan), args[:countArgs(args, len(q.Schemes) > 0)]...)
	if err != nil {
		return Result{}, err
	}
	var all []Entity
	for rows.Next() {
		x, err := scanEntity(rows)
		if err != nil {
			rows.Close()
			return Result{}, err
		}
		all = append(all, x)
	}
	rows.Close()
	vis, err := e.visible(ctx, v, all)
	if err != nil {
		return Result{}, err
	}
	for _, x := range vis {
		res.Counts[x.Scheme]++
	}
	return res, nil
}

// countArgs is how many of the arguments the base condition uses: all but
// the schemes', which come last.
func countArgs(args []any, schemes bool) int {
	if schemes {
		return len(args) - 1
	}
	return len(args)
}

// Text is an entity's text.
type Text struct {
	URI       string
	Text      string
	Truncated bool
}

// Text answers the text of entities the viewer may read, and the URIs
// that are not there or that it may not read.
func (e *Entities) Text(ctx context.Context, v Viewer, uris []string, maxChars int) ([]Text, []string, error) {
	es, err := e.Resolve(ctx, v, uris)
	if err != nil {
		return nil, nil, err
	}
	al, err := e.resolve(ctx, uris)
	if err != nil {
		return nil, nil, err
	}
	have := map[string]Entity{}
	for _, x := range es {
		have[x.URI] = x
	}
	var out []Text
	var missing []string
	for _, u := range uris {
		x, ok := have[al[u]]
		if !ok {
			missing = append(missing, u)
			continue
		}
		text, found := "", false
		if e.o.Text != nil {
			if text, found, err = e.o.Text(ctx, x.URI); err != nil {
				return nil, nil, err
			}
		}
		if !found {
			var st string
			if err := dbtx.On(ctx, e.o.Pool).QueryRow(ctx, "SELECT search_text FROM rookery.entities WHERE uri = $1", x.URI).Scan(&st); err != nil {
				return nil, nil, err
			}
			parts := []string{x.Title}
			if x.Subtitle != "" {
				parts = append(parts, x.Subtitle)
			}
			if st != "" {
				parts = append(parts, st)
			}
			text = strings.Join(parts, "\n\n")
		}
		t := Text{URI: u, Text: text}
		if maxChars > 0 && utf8.RuneCountInString(text) > maxChars {
			t.Text, t.Truncated = string([]rune(text)[:maxChars]), true
		}
		out = append(out, t)
	}
	return out, missing, nil
}

// Reference is a reference between entities, with the entity at the
// other end when the viewer may view it.
type Reference struct {
	From, To string
	Field    string
	Entity   *Entity
	Dangling bool
}

// References answers what an entity refers to (to false) or what refers
// to it (to true), aliases of it included, as far as the viewer may view.
// The entity itself must be visible.
func (e *Entities) References(ctx context.Context, v Viewer, uri string, to bool) ([]Reference, error) {
	self, err := e.Get(ctx, v, uri)
	if err != nil {
		return nil, err
	}
	var rows pgx.Rows
	if to {
		rows, err = dbtx.On(ctx, e.o.Pool).Query(ctx, `SELECT src, field, dst FROM rookery.refs
			WHERE dst = $1 OR dst IN (SELECT uri FROM rookery.entity_aliases WHERE target = $1) ORDER BY created_at, src`, self.URI)
	} else {
		rows, err = dbtx.On(ctx, e.o.Pool).Query(ctx, "SELECT src, field, dst FROM rookery.refs WHERE src = $1 ORDER BY created_at, dst", self.URI)
	}
	if err != nil {
		return nil, err
	}
	var refs []Reference
	var others []string
	for rows.Next() {
		var r Reference
		if err := rows.Scan(&r.From, &r.Field, &r.To); err != nil {
			rows.Close()
			return nil, err
		}
		refs = append(refs, r)
		if to {
			others = append(others, r.From)
		} else {
			others = append(others, r.To)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(refs) == 0 {
		return []Reference{}, nil
	}
	al, err := e.resolve(ctx, others)
	if err != nil {
		return nil, err
	}
	var targets []string
	for _, o := range others {
		targets = append(targets, al[o])
	}
	exist, err := e.load(ctx, targets)
	if err != nil {
		return nil, err
	}
	var list []Entity
	for _, x := range exist {
		list = append(list, x)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].URI < list[j].URI })
	vis, err := e.visible(ctx, v, list)
	if err != nil {
		return nil, err
	}
	seen := map[string]*Entity{}
	for i := range vis {
		seen[vis[i].URI] = &vis[i]
	}
	out := make([]Reference, 0, len(refs))
	for i, r := range refs {
		target := al[others[i]]
		_, there := exist[target]
		r.Dangling = !there
		r.Entity = seen[target]
		if to && r.Entity == nil {
			// A source the viewer may not view is left out.
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// schemeRune reports whether r may be the i-th rune of a scheme.
func schemeRune(i int, r rune) bool {
	return r >= 'a' && r <= 'z' || i > 0 && (r >= '0' && r <= '9' || r == '.' || r == '-')
}
