// Package documents is the Go half of Rookery's documents: the tables (a
// document's record, the Yjs updates it is made of and the snapshot they
// are compacted into, its saved versions), the permissions, and the link
// to the live replica.
//
// The live replica is Yjs in the extension host (spec: rookery.platform.documents),
// as the built-in host half in host/src/documents. It loads a document
// from rookery.doctable, which Go serves it on the extension host's pipe
// session (TableFacet), and writes every update back through it. Go asks
// the replica, through the facet it publishes (ReplicaName), for what
// needs Yjs: sync streams, reading and editing content, conversions and
// states for versions.
//
// A document's resource is document://<32 hex> (URI). Its owner is who made
// it, and its parent in the grants is the entity it is attached to, so it
// inherits that entity's grants: view reads it, use edits it, manage
// deletes it.
//
// When is an edit saved? A live client's update is sent to the others
// first and written behind them, in order: a crash of
// the extension host loses only what no client still holds, since every
// client's next sync step 2 brings it back. A server-side edit (Edit,
// Restore) answers only once its update is written.
package documents

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/sparrow/go/session"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/entities"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
	"github.com/aiviarium/rookery/platform/internal/ids"
	"github.com/aiviarium/rookery/platform/internal/rank"
)

// Scheme is the URI scheme of documents.
const Scheme = "document"

// URI is a document's resource and entity URI.
func URI(id [16]byte) string { return Scheme + "://" + ids.Hex(id) }

// Link reaches the extension host's current session; exthost.Link
// implements it.
type Link interface {
	// Session is the extension host's current session, waiting up to ctx
	// while it starts or restarts.
	Session(ctx context.Context) (*session.Session, error)
}

// EntityIndex is the entity index documents are registered in;
// *entities.Entities is one.
type EntityIndex interface {
	Register(ctx context.Context, namespace string, r entities.Record) (entities.Entity, error)
	Remove(ctx context.Context, namespace, uri string) (bool, error)
}

// Options configure New.
type Options struct {
	Pool     *pgxpool.Pool
	Platform api.Facilities
	// Link reaches the replica. Without one, the methods that need Yjs
	// answer unavailable.
	Link Link
	// Entities, if set, holds every document as an entity, with its
	// mentions as references, so search finds it and backlinks work.
	Entities EntityIndex
	Log      *slog.Logger
}

// Documents are the documents on Postgres.
type Documents struct {
	pool *pgxpool.Pool
	fac  api.Facilities
	link Link
	ents EntityIndex
	log  *slog.Logger
}

// New makes the documents. It starts nothing.
func New(o Options) (*Documents, error) {
	if o.Pool == nil || o.Platform == nil {
		return nil, errors.New("documents: a pool and the platform are required")
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	return &Documents{pool: o.Pool, fac: o.Platform, link: o.Link, ents: o.Entities, log: o.Log}, nil
}

// SetLink sets the link to the replica, for wiring that makes the
// extension host after the documents.
func (d *Documents) SetLink(l Link) { d.link = l }

// Document is a document's record.
type Document struct {
	ID        [16]byte
	Plugin    string // the plugin that made it, or ""
	Parent    string // the entity it is attached to
	Space     *[16]byte
	Title     string // its title: the one given, else its content's first line, else Untitled
	Rank      string // its place among the documents attached to the same parent
	CreatedAt time.Time
	CreatedBy string
	UpdatedAt time.Time
	UpdatedBy string
}

// URI is the document's URI.
func (doc Document) URI() string { return URI(doc.ID) }

// NewDocument is a document to make.
type NewDocument struct {
	Parent    string
	Space     *[16]byte // the parent's when it is a space and this is nil
	Title     string
	Plugin    string
	CreatedBy string // the owner: a person, or plugin:<id>
	// Initial is the first Yjs state, or nil for none.
	Initial []byte
}

// MaxTitle is the longest title kept, in bytes.
const MaxTitle = 4096

const docColumns = `id, coalesce(plugin, ''), parent, space_id,
	CASE WHEN title <> '' THEN title WHEN content_title <> '' THEN content_title ELSE 'Untitled' END,
	rank, created_at, created_by, updated_at, coalesce(updated_by, '')`

func scanDoc(r pgx.Row) (Document, error) {
	var doc Document
	var space *[16]byte
	err := r.Scan(&doc.ID, &doc.Plugin, &doc.Parent, &space, &doc.Title, &doc.Rank, &doc.CreatedAt, &doc.CreatedBy, &doc.UpdatedAt, &doc.UpdatedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return doc, fmt.Errorf("no such document: %w", api.ErrNotFound)
	}
	doc.Space = space
	return doc, err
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

func checkURI(what, uri string) error {
	scheme, rest, ok := strings.Cut(uri, "://")
	if !ok || scheme == "" || rest == "" || len(uri) > 500 {
		return fmt.Errorf("%s %q is not a URI such as notes.note://<id>: %w", what, uri, api.ErrInvalid)
	}
	return nil
}

// Create makes a document, owned by n.CreatedBy and inheriting the
// parent's grants. The caller has checked the creator may.
func (d *Documents) Create(ctx context.Context, n NewDocument) (Document, error) {
	if err := checkURI("the parent", n.Parent); err != nil {
		return Document{}, err
	}
	if n.CreatedBy == "" {
		return Document{}, fmt.Errorf("a document needs an owner: %w", api.ErrInvalid)
	}
	if n.Space == nil {
		if rest, ok := strings.CutPrefix(n.Parent, "space://"); ok {
			if id, ok := ids.Parse(rest); ok {
				n.Space = &id
			}
		}
	}
	id := ids.New()
	var plugin *string
	if n.Plugin != "" {
		plugin = &n.Plugin
	}
	var space any
	if n.Space != nil {
		space = *n.Space
	}
	var doc Document
	err := dbtx.Begin(ctx, d.pool, func(ctx context.Context, tx pgx.Tx) error {
		last, err := lastRank(ctx, tx, n.Parent, id)
		if err != nil {
			return err
		}
		doc, err = scanDoc(tx.QueryRow(ctx, `INSERT INTO rookery.documents (id, plugin, parent, space_id, title, rank, created_by, updated_by, snapshot)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $7, $8) RETURNING `+docColumns,
			id, plugin, n.Parent, space, truncate(strings.TrimSpace(n.Title), MaxTitle), rank.Between(last, ""), n.CreatedBy, n.Initial))
		return err
	})
	if err != nil {
		return doc, err
	}
	uri := doc.URI()
	parent := n.Parent
	if err := d.fac.Access().SetOwner(ctx, uri, n.CreatedBy); err != nil {
		_ = d.purge(ctx, id)
		return Document{}, err
	}
	if err := d.fac.Access().SetParent(ctx, uri, parent); err != nil {
		_ = d.purge(ctx, id)
		return Document{}, err
	}
	d.index(ctx, id)
	return doc, nil
}

// Get is a document's record.
func (d *Documents) Get(ctx context.Context, id [16]byte) (Document, error) {
	return scanDoc(dbtx.On(ctx, d.pool).QueryRow(ctx, "SELECT "+docColumns+" FROM rookery.documents WHERE id = $1", id))
}

// List is the documents attached to an entity in their order, by rank,
// at most 500.
func (d *Documents) List(ctx context.Context, parent string) ([]Document, error) {
	rows, err := dbtx.On(ctx, d.pool).Query(ctx, "SELECT "+docColumns+" FROM rookery.documents WHERE parent = $1 ORDER BY rank, id LIMIT 500", parent)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Document, error) { return scanDoc(r) })
}

// Rename changes a document's given title.
func (d *Documents) Rename(ctx context.Context, id [16]byte, title, by string) (Document, error) {
	doc, err := scanDoc(dbtx.On(ctx, d.pool).QueryRow(ctx, `UPDATE rookery.documents SET title = $2, updated_at = now(), updated_by = $3
		WHERE id = $1 RETURNING `+docColumns, id, truncate(strings.TrimSpace(title), MaxTitle), by))
	if err == nil {
		d.index(ctx, id)
	}
	return doc, err
}

// Delete removes a document with its updates, versions and grants. It
// reports whether there was one.
func (d *Documents) Delete(ctx context.Context, id [16]byte) (bool, error) {
	tag, err := dbtx.On(ctx, d.pool).Exec(ctx, "DELETE FROM rookery.documents WHERE id = $1", id)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	if d.ents != nil {
		if _, err := d.ents.Remove(ctx, "", URI(id)); err != nil {
			d.log.Warn("cannot take a deleted document out of the entities", "document", URI(id), "err", err)
		}
	}
	return true, d.fac.Access().Forget(ctx, URI(id))
}

func (d *Documents) purge(ctx context.Context, id [16]byte) error {
	_, err := dbtx.On(ctx, d.pool).Exec(context.WithoutCancel(ctx), "DELETE FROM rookery.documents WHERE id = $1", id)
	return err
}

// Row is a stored row of a document: the snapshot (its seq is the last
// update it covers) or an update after it.
type Row struct {
	Seq  uint64
	Data []byte
}

// Load calls fn with the snapshot, if there is one, then each update
// after it, in order, as the rows come from the database.
func (d *Documents) Load(ctx context.Context, id [16]byte, fn func(Row) error) error {
	var snap []byte
	var snapSeq int64
	err := dbtx.On(ctx, d.pool).QueryRow(ctx, "SELECT snapshot, snapshot_seq FROM rookery.documents WHERE id = $1", id).Scan(&snap, &snapSeq)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("no such document: %w", api.ErrNotFound)
	}
	if err != nil {
		return err
	}
	if snap != nil {
		if err := fn(Row{Seq: uint64(snapSeq), Data: snap}); err != nil {
			return err
		}
	}
	rows, err := dbtx.On(ctx, d.pool).Query(ctx, "SELECT seq, data FROM rookery.document_updates WHERE document_id = $1 AND seq > $2 ORDER BY seq", id, snapSeq)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var seq int64
		var data []byte
		if err := rows.Scan(&seq, &data); err != nil {
			return err
		}
		if err := fn(Row{Seq: uint64(seq), Data: data}); err != nil {
			return err
		}
	}
	return rows.Err()
}

// Append stores one update after the others and returns its seq.
func (d *Documents) Append(ctx context.Context, id [16]byte, data []byte, by string) (uint64, error) {
	if len(data) == 0 {
		return 0, fmt.Errorf("an empty update: %w", api.ErrInvalid)
	}
	tx, err := dbtx.On(ctx, d.pool).Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var snapSeq int64
	err = tx.QueryRow(ctx, "SELECT snapshot_seq FROM rookery.documents WHERE id = $1 FOR UPDATE", id).Scan(&snapSeq)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("no such document: %w", api.ErrNotFound)
	}
	if err != nil {
		return 0, err
	}
	var actor *string
	if by != "" {
		actor = &by
	}
	var seq int64
	if err := tx.QueryRow(ctx, `INSERT INTO rookery.document_updates (document_id, seq, data, actor)
		SELECT $1, greatest($2, coalesce(max(seq), 0)) + 1, $3, $4 FROM rookery.document_updates WHERE document_id = $1
		RETURNING seq`, id, snapSeq, data, actor).Scan(&seq); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, "UPDATE rookery.documents SET updated_at = now(), updated_by = coalesce($2, updated_by) WHERE id = $1", id, actor); err != nil {
		return 0, err
	}
	return uint64(seq), tx.Commit(ctx)
}

// Compact makes state, which holds every update up to seq upto, the
// snapshot, and drops those updates; updates after upto stay. It returns
// how many rows the document has now, the snapshot included.
func (d *Documents) Compact(ctx context.Context, id [16]byte, state []byte, upto uint64) (uint64, error) {
	if len(state) == 0 {
		return 0, fmt.Errorf("an empty state: %w", api.ErrInvalid)
	}
	tx, err := dbtx.On(ctx, d.pool).Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var snapSeq, last int64
	err = tx.QueryRow(ctx, `SELECT d.snapshot_seq, coalesce((SELECT max(seq) FROM rookery.document_updates u WHERE u.document_id = d.id), d.snapshot_seq)
		FROM rookery.documents d WHERE id = $1 FOR UPDATE`, id).Scan(&snapSeq, &last)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("no such document: %w", api.ErrNotFound)
	}
	if err != nil {
		return 0, err
	}
	if int64(upto) > last {
		return 0, fmt.Errorf("seq %d is past the last update, %d: %w", upto, last, api.ErrInvalid)
	}
	if int64(upto) >= snapSeq {
		if _, err := tx.Exec(ctx, "UPDATE rookery.documents SET snapshot = $2, snapshot_seq = $3 WHERE id = $1", id, state, int64(upto)); err != nil {
			return 0, err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM rookery.document_updates WHERE document_id = $1 AND seq <= $2", id, int64(upto)); err != nil {
			return 0, err
		}
	}
	var n int64
	if err := tx.QueryRow(ctx, "SELECT count(*) + 1 FROM rookery.document_updates WHERE document_id = $1", id).Scan(&n); err != nil {
		return 0, err
	}
	return uint64(n), tx.Commit(ctx)
}

// Index is what a document's content puts in the indexes.
type Index struct {
	Title    string // the first line of the first block with text
	Text     string
	Mentions []string // entity URIs, in order, without duplicates
}

// MaxSearchText is the most plain text kept for search, in bytes.
const MaxSearchText = 1 << 20

// SetIndex stores what the content puts in the indexes.
func (d *Documents) SetIndex(ctx context.Context, id [16]byte, ix Index) error {
	if ix.Mentions == nil {
		ix.Mentions = []string{}
	}
	var before []string
	var title, contentTitle, by string
	err := dbtx.On(ctx, d.pool).QueryRow(ctx, `UPDATE rookery.documents AS d SET content_title = $2, search_text = $3, mentions = $4, indexed_at = now()
		FROM (SELECT mentions FROM rookery.documents WHERE id = $1 FOR UPDATE) AS o
		WHERE d.id = $1 RETURNING o.mentions, d.title, d.content_title, coalesce(d.updated_by, '')`,
		id, truncate(strings.TrimSpace(ix.Title), MaxTitle), truncate(ix.Text, MaxSearchText), ix.Mentions).Scan(&before, &title, &contentTitle, &by)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("no such document: %w", api.ErrNotFound)
	}
	if err != nil {
		return err
	}
	if title == "" {
		title = contentTitle
	}
	d.index(ctx, id)
	d.mentioned(ctx, id, title, by, before, ix.Mentions)
	return nil
}

// MentionKind is the kind of the notification a person gets when a
// document starts to mention them.
const MentionKind = "rookery.mention"

// mentioned tells each person a document newly mentions (user://<id>),
// who may read it and did not write the mention themselves.
func (d *Documents) mentioned(ctx context.Context, id [16]byte, title, by string, before, after []string) {
	if d.fac == nil {
		return
	}
	had := make(map[string]bool, len(before))
	for _, m := range before {
		had[m] = true
	}
	who := ""
	if by != "" {
		if u, err := d.fac.Users().GetByPrincipal(ctx, by); err == nil && u.Name != "" {
			who = u.Name
		}
	}
	if title == "" {
		title = "a document"
	}
	for _, m := range after {
		hexID, ok := strings.CutPrefix(m, "user://")
		if !ok || had[m] {
			continue
		}
		uid, ok := ids.Parse(hexID)
		if !ok {
			continue
		}
		u, err := d.fac.Users().Get(ctx, uid)
		if err != nil || u.Disabled || u.Principal == by {
			continue
		}
		if lvl, err := d.fac.Access().Level(ctx, u.Principal, URI(id)); err != nil || lvl < api.LevelView {
			continue
		}
		head := "You were mentioned in " + title
		if who != "" {
			head = who + " mentioned you in " + title
		}
		if _, err := d.fac.Notify().Send(ctx, api.Notification{To: u.Principal, Kind: MentionKind, Title: head, Link: URI(id), From: by,
			Data: api.Values{"document": URI(id)}}); err != nil {
			d.log.Warn("cannot tell a person they were mentioned", "document", URI(id), "to", u.Principal, "err", err)
		}
	}
}

// Indexed is what was stored by SetIndex.
func (d *Documents) Indexed(ctx context.Context, id [16]byte) (Index, error) {
	var ix Index
	err := dbtx.On(ctx, d.pool).QueryRow(ctx, "SELECT content_title, search_text, mentions FROM rookery.documents WHERE id = $1", id).Scan(&ix.Title, &ix.Text, &ix.Mentions)
	if errors.Is(err, pgx.ErrNoRows) {
		err = fmt.Errorf("no such document: %w", api.ErrNotFound)
	}
	return ix, err
}

// Version kinds.
const (
	VersionAuto    = "auto"
	VersionNamed   = "named"
	VersionRestore = "restore"
)

// Version is a saved version of a document.
type Version struct {
	ID        [16]byte
	Document  [16]byte
	Kind      string
	Name      string
	CreatedAt time.Time
	CreatedBy string
	Size      uint64
}

const versionColumns = "id, document_id, kind, coalesce(name, ''), created_at, coalesce(created_by, ''), length(data)::bigint"

func scanVersion(r pgx.Row) (Version, error) {
	var v Version
	var size int64
	err := r.Scan(&v.ID, &v.Document, &v.Kind, &v.Name, &v.CreatedAt, &v.CreatedBy, &size)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, fmt.Errorf("no such version: %w", api.ErrNotFound)
	}
	v.Size = uint64(size)
	return v, err
}

// AddVersion saves a state as a version.
func (d *Documents) AddVersion(ctx context.Context, id [16]byte, kind, name string, state []byte, by string) (Version, error) {
	switch kind {
	case VersionAuto, VersionNamed, VersionRestore:
	default:
		return Version{}, fmt.Errorf("a version is auto, named or restore, not %q: %w", kind, api.ErrInvalid)
	}
	var np, bp *string
	if name = truncate(strings.TrimSpace(name), 200); name != "" {
		np = &name
	}
	if by != "" {
		bp = &by
	}
	v, err := scanVersion(dbtx.On(ctx, d.pool).QueryRow(ctx, `INSERT INTO rookery.document_versions (id, document_id, kind, name, data, created_by)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING `+versionColumns, ids.New(), id, kind, np, state, bp))
	if err != nil && strings.Contains(err.Error(), "document_versions_document_id_fkey") {
		err = fmt.Errorf("no such document: %w", api.ErrNotFound)
	}
	return v, err
}

// Versions are a document's versions, newest first, at most limit (500
// when 0).
func (d *Documents) Versions(ctx context.Context, id [16]byte, limit int) ([]Version, error) {
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	rows, err := dbtx.On(ctx, d.pool).Query(ctx, "SELECT "+versionColumns+" FROM rookery.document_versions WHERE document_id = $1 ORDER BY created_at DESC, id DESC LIMIT $2", id, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Version, error) { return scanVersion(r) })
}

// Version is a version and its state.
func (d *Documents) Version(ctx context.Context, id, version [16]byte) (Version, []byte, error) {
	var data []byte
	var v Version
	var size int64
	err := dbtx.On(ctx, d.pool).QueryRow(ctx, "SELECT "+versionColumns+", data FROM rookery.document_versions WHERE document_id = $1 AND id = $2", id, version).
		Scan(&v.ID, &v.Document, &v.Kind, &v.Name, &v.CreatedAt, &v.CreatedBy, &size, &data)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, nil, fmt.Errorf("no such version: %w", api.ErrNotFound)
	}
	v.Size = uint64(size)
	return v, data, err
}

// LastVersionAt is when the newest version was saved, zero for none.
func (d *Documents) LastVersionAt(ctx context.Context, id [16]byte) (time.Time, error) {
	var at *time.Time
	err := dbtx.On(ctx, d.pool).QueryRow(ctx, "SELECT max(created_at) FROM rookery.document_versions WHERE document_id = $1", id).Scan(&at)
	if at == nil {
		return time.Time{}, err
	}
	return *at, err
}
