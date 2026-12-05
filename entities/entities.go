// Package entities is the index of things apps and Magpie register so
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

	"github.com/aiviarium/magpie/api"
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

// Find is a scan of the index in its order: by score when Words are given
// (each a prefix), then newest first, then by URI.
type Find struct {
	Words   []string
	Schemes []string
	Spaces  [][16]byte
	Offset  int
	Limit   int
	// NoScore orders by recency alone, as when counting.
	NoScore bool
}

// Found is an entity a Find matched, with its score and the start of its
// text.
type Found struct {
	Entity
	Score   float64
	Snippet string
}

// Ref is a reference as it is kept.
type Ref struct{ From, Field, To string }

// Storage keeps the index: entities, their references and aliases.
type Storage interface {
	// Put registers x, or replaces it, with its text and references, and
	// answers when it was updated. When namespace is not "" and x is
	// another namespace's, it changes nothing and answers api.ErrDenied.
	Put(ctx context.Context, namespace string, x Entity, text string, refs []string) (time.Time, error)
	// Namespace answers whose an entity is; ok false when there is none.
	Namespace(ctx context.Context, uri string) (ns string, ok bool, err error)
	// Delete removes an entity and the references it makes.
	Delete(ctx context.Context, uri string) error
	// SetRefs replaces the references of src in field.
	SetRefs(ctx context.Context, src, field string, targets []string) error
	// PutAlias makes uri resolve to target, replacing what it resolved to.
	PutAlias(ctx context.Context, uri, target, namespace string) error
	// Aliases answers the targets of those of uris that are aliases.
	Aliases(ctx context.Context, uris []string) (map[string]string, error)
	// Load answers the entities of uris that exist, by URI.
	Load(ctx context.Context, uris []string) (map[string]Entity, error)
	// Find answers a page of the entities that match, in order.
	Find(ctx context.Context, f Find) ([]Found, error)
	// Text answers an entity's own text.
	Text(ctx context.Context, uri string) (string, error)
	// Refs answers what an entity refers to, or with to what refers to it
	// or to an alias of it, oldest first.
	Refs(ctx context.Context, uri string, to bool) ([]Ref, error)
}

// Options configure New.
type Options struct {
	Storage  Storage
	Platform api.Facilities
	// Text, if set, is asked first for an entity's text.
	Text TextFunc
	// Schemes, if set, are the schemes a namespace declares (an app's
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
	if o.Storage == nil || o.Platform == nil {
		return nil, errors.New("entities: the storage and the platform are required")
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
	// Principal is checked against Access: user:… or node:….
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
// namespace "" (an administrator, Magpie) may register any.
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
		ns = "magpie"
	}
	x := Entity{URI: r.URI, Scheme: scheme, ID: id, Namespace: ns, Title: r.Title, Subtitle: r.Subtitle, Icon: r.Icon,
		Space: r.Space, Parent: r.Parent, Private: r.Private, Owner: r.Owner}
	if x.UpdatedAt, err = e.o.Storage.Put(ctx, namespace, x, text, r.Refs); err != nil {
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
	return x, nil
}

// SetRefs replaces the references of an entity in one field, for things
// that keep references of their own (a row's ref fields, links in a
// document). The source need not be registered.
func (e *Entities) SetRefs(ctx context.Context, src, field string, targets []string) error {
	return e.o.Storage.SetRefs(ctx, src, field, targets)
}

// Remove takes an entity out of the index, with its grants and the
// references it makes. References to it stay, dangling. It reports
// whether there was one; a namespace removes only its own.
func (e *Entities) Remove(ctx context.Context, namespace, uri string) (bool, error) {
	ns := namespace
	have, ok, err := e.o.Storage.Namespace(ctx, uri)
	if err != nil || !ok {
		return false, err
	}
	if ns != "" && have != ns {
		return false, fmt.Errorf("%w: %s is %s's entity", api.ErrDenied, uri, have)
	}
	if err := e.o.Storage.Delete(ctx, uri); err != nil {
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
	if _, exists, err := e.o.Storage.Namespace(ctx, target); err != nil {
		return err
	} else if !exists {
		return fmt.Errorf("%w: no entity %s", api.ErrNotFound, target)
	}
	ns := namespace
	if ns == "" {
		ns = "magpie"
	}
	return e.o.Storage.PutAlias(ctx, uri, target, ns)
}

// resolve follows aliases: the entity URIs the given ones name, in order.
func (e *Entities) resolve(ctx context.Context, uris []string) (map[string]string, error) {
	out := make(map[string]string, len(uris))
	for _, u := range uris {
		out[u] = u
	}
	al, err := e.o.Storage.Aliases(ctx, uris)
	if err != nil {
		return nil, err
	}
	for u, t := range al {
		out[u] = t
	}
	return out, nil
}

func (e *Entities) load(ctx context.Context, uris []string) (map[string]Entity, error) {
	return e.o.Storage.Load(ctx, uris)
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

// words are the words of free text, lower case, at most 16.
func words(text string) []string {
	var out []string
	for _, w := range strings.FieldsFunc(text, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		out = append(out, strings.ToLower(w))
		if len(out) == 16 {
			break
		}
	}
	return out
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
	ws := words(q.Text)
	if strings.TrimSpace(q.Text) != "" && len(ws) == 0 {
		return Result{Counts: map[string]uint64{}}, nil
	}
	f := Find{Words: ws, Schemes: q.Schemes, Spaces: q.Spaces}
	res := Result{Counts: map[string]uint64{}}
	// The page: scan candidates in order until enough are visible.
	pos := offset
	batch := max(limit*4, 50)
	for len(res.Hits) < limit {
		f.Offset, f.Limit = pos, batch
		found, err := e.o.Storage.Find(ctx, f)
		if err != nil {
			return Result{}, err
		}
		cand := make([]Entity, len(found))
		for i, x := range found {
			cand[i] = x.Entity
		}
		vis, err := e.visible(ctx, v, cand)
		if err != nil {
			return Result{}, err
		}
		ok := map[string]bool{}
		for _, x := range vis {
			ok[x.URI] = true
		}
		for i, x := range found {
			if !ok[x.URI] {
				continue
			}
			res.Hits = append(res.Hits, Hit{Entity: x.Entity, Score: x.Score, Snippet: x.Snippet})
			if len(res.Hits) == limit {
				pos += i + 1
				if i+1 < len(found) || len(found) == batch {
					res.Next = strconv.Itoa(pos)
				}
				break
			}
		}
		if len(res.Hits) == limit {
			break
		}
		pos += len(found)
		if len(found) < batch {
			break
		}
	}
	if res.Next != "" {
		// Is there a candidate after? A last empty page is acceptable.
		f.Offset, f.Limit = pos, 1
		if more, err := e.o.Storage.Find(ctx, f); err == nil && len(more) == 0 {
			res.Next = ""
		}
	}
	// Counts by scheme over what the viewer may view.
	all, err := e.o.Storage.Find(ctx, Find{Words: ws, Spaces: q.Spaces, Limit: countScan, NoScore: true})
	if err != nil {
		return Result{}, err
	}
	cand := make([]Entity, len(all))
	for i, x := range all {
		cand[i] = x.Entity
	}
	vis, err := e.visible(ctx, v, cand)
	if err != nil {
		return Result{}, err
	}
	for _, x := range vis {
		res.Counts[x.Scheme]++
	}
	return res, nil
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
			st, err := e.o.Storage.Text(ctx, x.URI)
			if err != nil {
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
	kept, err := e.o.Storage.Refs(ctx, self.URI, to)
	if err != nil {
		return nil, err
	}
	refs := make([]Reference, len(kept))
	others := make([]string, len(kept))
	for i, r := range kept {
		refs[i] = Reference{From: r.From, Field: r.Field, To: r.To}
		if to {
			others[i] = r.From
		} else {
			others[i] = r.To
		}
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
