// Package backup saves a whole Magpie install as one archive and puts one
// back: the database's dump, every blob and the sealing key.
package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiviarium/magpie/backups"
	"github.com/aiviarium/magpie/blobs"
	"github.com/aiviarium/magpie/config"
	"github.com/aiviarium/magpie/dbdump"
	"github.com/aiviarium/magpie/install"
)

// The archive's layout.
const (
	// Format is the version of it, in the manifest.
	Format = 1
	// ManifestName is the archive's first file.
	ManifestName = "manifest.json"
	// DatabaseName is the database's dump in it.
	DatabaseName = "database/magpie.dump"
	// BlobsDir holds every blob, named by its SHA-256 in hex.
	BlobsDir = "blobs/"
	// SealKeyName is the sealing key.
	SealKeyName = "seal.key"
)

// The kinds of database and blob store a manifest can name.
const (
	DatabasePostgres = "postgres"
	BlobsFilesystem  = "fs"
)

// Manifest is manifest.json, the archive's first file.
type Manifest struct {
	// Format is the archive's layout, Format.
	Format int `json:"format"`
	// MagpieVersion is the version that wrote it.
	MagpieVersion string `json:"magpieVersion"`
	// SchemaVersion is the store's schema when it was made.
	SchemaVersion int `json:"schemaVersion"`
	// CreatedAt is when it was made, in UTC.
	CreatedAt time.Time `json:"createdAt"`
	// Database and Blobs are how the server kept its data.
	Database string `json:"database"`
	Blobs    string `json:"blobs"`
}

// Store is what a backup reads of the running server, and what a restore
// checks before it replaces anything: its blobs, and whether it holds data.
// pg.BackupStore implements it.
type Store interface {
	// List answers every blob's record.
	List(ctx context.Context) ([]blobs.Blob, error)
	// Open reads a blob's bytes.
	Open(b blobs.Blob, offset, length uint64) (io.ReadCloser, uint64, error)
	// Restore writes a blob's file back, by its SHA-256: its record
	// comes from the database's dump.
	Restore(sum []byte, r io.Reader) error
	// HasData reports whether the install holds an entity or a blob.
	HasData(ctx context.Context) (bool, error)
	// Schema is the store's schema version.
	Schema(ctx context.Context) (int, error)
}

// Options configure Create and Restore.
type Options struct {
	// Config is server.json, and Store the running server's records.
	Config *config.Server
	Store  Store
	// Version is the program's version, which the manifest keeps.
	Version string
	// Schema is the newest schema this program knows, which a restore
	// refuses an archive newer than; 0 reads the store's.
	Schema int
	// System runs the database's commands and systemctl (default
	// install.Exec).
	System install.System
	// Service is the unit a restore stops and starts (default
	// install.ServeUnit).
	Service string
	// Socket is magpie serve's local socket (default config.SocketPath).
	Socket string
	// Healthy waits for the server after a restore; nil waits for the
	// local socket to answer with Version, linked.
	Healthy func(ctx context.Context) error
	// HealthTimeout and HealthEvery are how long to wait and how often
	// (default 3 minutes and 2 seconds).
	HealthTimeout, HealthEvery time.Duration
	// OnStop, if set, is called just before a restore stops the server.
	OnStop func()
	// Now is the clock, for tests.
	Now func() time.Time
}

// Create writes a backup, to out or into <data dir>/backups, and answers
// what it wrote.
func Create(ctx context.Context, o Options, out string) (backups.Info, error) {
	if o.Config == nil || o.Store == nil {
		return backups.Info{}, errors.New("backup: server.json and the store are required")
	}
	sys := o.System
	if sys == nil {
		sys = install.Exec{}
	}
	now := time.Now().UTC()
	if o.Now != nil {
		now = o.Now().UTC().Truncate(time.Second)
	}
	if out == "" {
		out = filepath.Join(o.Config.DataDir, "backups", backups.Name(now))
	}
	dir := filepath.Dir(out)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return backups.Info{}, fmt.Errorf("backup: the folder %s: %w", dir, err)
	}
	if _, err := os.Stat(out); err == nil {
		return backups.Info{}, fmt.Errorf("backup: %s is there already", out)
	}
	// Written aside and moved when complete, so a backup cut short is
	// never taken for one.
	tmp := out + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return backups.Info{}, fmt.Errorf("backup: %w", err)
	}
	info := backups.Info{Name: filepath.Base(out), CreatedAt: now}
	err = write(ctx, o, sys, dir, f, now)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, out)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return backups.Info{}, err
	}
	fi, err := os.Stat(out)
	if err != nil {
		return backups.Info{}, err
	}
	info.Size = fi.Size()
	return info, nil
}

func write(ctx context.Context, o Options, sys install.System, dir string, w io.Writer, now time.Time) error {
	schema, err := o.Store.Schema(ctx)
	if err != nil {
		return fmt.Errorf("backup: the schema version: %w", err)
	}
	m := Manifest{Format: Format, MagpieVersion: strings.TrimPrefix(o.Version, "v"), SchemaVersion: schema, CreatedAt: now,
		Database: DatabasePostgres, Blobs: BlobsFilesystem}
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := writeEntry(tw, ManifestName, 0o600, int64(len(b)), now, bytes.NewReader(b)); err != nil {
		return err
	}
	if err := writeDatabase(ctx, o, sys, dir, tw, now); err != nil {
		return err
	}
	if err := writeBlobs(ctx, o, tw, now); err != nil {
		return err
	}
	if err := writeSealKey(o.Config.SecretKeyFile, tw, now); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

// writeEntry puts one file in the archive.
func writeEntry(tw *tar.Writer, name string, mode int64, size int64, mod time.Time, r io.Reader) error {
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: size, ModTime: mod, Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	n, err := io.Copy(tw, io.LimitReader(r, size))
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if n != size {
		return fmt.Errorf("%s: %d bytes, not %d", name, n, size)
	}
	return nil
}

// database is the Postgres the server runs: the managed one in Docker, or
// the one server.json's URL reaches.
func database(o Options) (dbdump.Database, error) {
	url, err := config.ReadSecret(o.Config.Database.URLFile)
	if err != nil {
		return dbdump.Database{}, fmt.Errorf("the database URL: %w", err)
	}
	db := dbdump.Of(o.Config, url)
	if db.Docker() {
		// A name per run, so a backup and an upgrade's dump cannot collide.
		db.Inside = fmt.Sprintf("/tmp/magpie-backup-%d.dump", time.Now().UnixNano())
	}
	return db, nil
}

func writeDatabase(ctx context.Context, o Options, sys install.System, dir string, tw *tar.Writer, now time.Time) error {
	db, err := database(o)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".magpie-dump-*")
	if err != nil {
		return err
	}
	path := tmp.Name()
	if err := tmp.Close(); err != nil {
		_ = os.Remove(path)
		return err
	}
	defer os.Remove(path)
	if err := dbdump.Dump(ctx, sys, db, path); err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	return writeEntry(tw, DatabaseName, 0o600, fi.Size(), now, f)
}

func writeBlobs(ctx context.Context, o Options, tw *tar.Writer, now time.Time) error {
	list, err := o.Store.List(ctx)
	if err != nil {
		return fmt.Errorf("backup: the blobs: %w", err)
	}
	seen := map[string]bool{}
	for _, b := range list {
		key := hex.EncodeToString(b.SHA256)
		if seen[key] {
			// Two records of the same bytes share one file.
			continue
		}
		seen[key] = true
		r, size, err := o.Store.Open(b, 0, 0)
		if err != nil {
			return fmt.Errorf("backup: blob %s: %w", key, err)
		}
		err = writeEntry(tw, BlobsDir+key, 0o600, int64(size), now, r)
		if cerr := r.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return fmt.Errorf("backup: blob %s: %w", key, err)
		}
	}
	return nil
}

func writeSealKey(path string, tw *tar.Writer, now time.Time) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("backup: the sealing key: %w", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	return writeEntry(tw, SealKeyName, 0o600, fi.Size(), now, f)
}

// Restore puts the backup at path back: the database, the blobs and the
// sealing key, with the server stopped and started again around it. It
// refuses an archive of another format or a newer schema, an archive that
// does not verify, and an install that holds data already unless force.
func Restore(ctx context.Context, o Options, path string, force bool) error {
	if o.Config == nil || o.Store == nil {
		return errors.New("backup: server.json and the store are required")
	}
	sys := o.System
	if sys == nil {
		sys = install.Exec{}
	}
	// The whole archive is read before anything is changed: one cut short
	// or damaged must not replace the database and some blobs.
	m, err := verify(path)
	if err != nil {
		return err
	}
	schema := o.Schema
	if schema == 0 {
		schema, err = o.Store.Schema(ctx)
		if err != nil {
			return fmt.Errorf("backup: the schema version: %w", err)
		}
	}
	if m.SchemaVersion > schema {
		return fmt.Errorf("backup: %s was made by a newer magpie (schema %d); this one knows schema %d: upgrade magpie first", path, m.SchemaVersion, schema)
	}
	has, err := o.Store.HasData(ctx)
	if err != nil {
		return fmt.Errorf("backup: looking for data to replace: %w", err)
	}
	if has && !force {
		return errors.New("backup: this install holds data already; restore with --force to replace it")
	}
	db, err := database(o)
	if err != nil {
		return err
	}
	service := o.service()
	if _, err := sys.Run(ctx, nil, "systemctl", "stop", service); err != nil {
		return fmt.Errorf("backup: stopping %s: %w", service, err)
	}
	stopped := true
	start := func() error {
		if !stopped {
			return nil
		}
		stopped = false
		if _, err := sys.Run(context.WithoutCancel(ctx), nil, "systemctl", "start", service); err != nil {
			return fmt.Errorf("backup: starting %s: %w", service, err)
		}
		return nil
	}
	defer func() { _ = start() }()
	if o.OnStop != nil {
		o.OnStop()
	}
	// The verified archive again, this time put back. Store.Restore checks
	// each blob's SHA-256 as it writes it (blobs.Restore does), so a blob
	// that changed since the first pass is still refused.
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("backup: %s is not a backup: %w", path, err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("backup: reading %s: %w", path, err)
		}
		switch {
		case h.Name == ManifestName:
			if _, err := io.Copy(io.Discard, tr); err != nil {
				return err
			}
		case h.Name == DatabaseName:
			if err := restoreDatabase(ctx, o, sys, db, tr, h.Size); err != nil {
				return err
			}
		case strings.HasPrefix(h.Name, BlobsDir):
			sum, err := hex.DecodeString(strings.TrimPrefix(h.Name, BlobsDir))
			if err != nil || len(sum) != sha256.Size {
				if _, err := io.Copy(io.Discard, tr); err != nil {
					return err
				}
				continue
			}
			if err := o.Store.Restore(sum, io.LimitReader(tr, h.Size)); err != nil {
				return fmt.Errorf("backup: blob %s: %w", h.Name, err)
			}
		case h.Name == SealKeyName:
			if err := restoreSealKey(o.Config.SecretKeyFile, io.LimitReader(tr, h.Size)); err != nil {
				return err
			}
		default:
			// A file a later format added: it is skipped.
			if _, err := io.Copy(io.Discard, tr); err != nil {
				return err
			}
		}
	}
	if err := start(); err != nil {
		return err
	}
	return o.wait(ctx, sys)
}

// verify reads a whole archive and checks it can be restored: the
// manifest first, one this magpie reads, a database and a sealing key in
// it, and every blob's bytes against the SHA-256 its name gives. It
// changes nothing.
func verify(path string) (Manifest, error) {
	f, err := os.Open(path)
	if err != nil {
		return Manifest{}, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return Manifest{}, fmt.Errorf("backup: %s is not a backup: %w", path, err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	m, err := readManifest(tr)
	if err != nil {
		return Manifest{}, fmt.Errorf("%s: %w", path, err)
	}
	if m.Format != Format {
		return Manifest{}, fmt.Errorf("backup: %s is format %d; this magpie reads format %d", path, m.Format, Format)
	}
	if m.Database != DatabasePostgres {
		return Manifest{}, fmt.Errorf("backup: %s holds a %s database; this magpie runs postgres", path, m.Database)
	}
	if m.Blobs != BlobsFilesystem {
		return Manifest{}, fmt.Errorf("backup: %s holds %s blobs; this magpie keeps them on the filesystem", path, m.Blobs)
	}
	var gotDatabase, gotKey bool
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return Manifest{}, fmt.Errorf("backup: reading %s: %w", path, err)
		}
		switch {
		case h.Name == DatabaseName:
			gotDatabase = true
		case h.Name == SealKeyName:
			gotKey = true
		case strings.HasPrefix(h.Name, BlobsDir):
			want, err := hex.DecodeString(strings.TrimPrefix(h.Name, BlobsDir))
			if err != nil || len(want) != sha256.Size {
				return Manifest{}, fmt.Errorf("backup: %s names a blob %q that is not a SHA-256", path, h.Name)
			}
			sum := sha256.New()
			if _, err := io.Copy(sum, io.LimitReader(tr, h.Size)); err != nil {
				return Manifest{}, fmt.Errorf("backup: reading %s: %w", path, err)
			}
			if !bytes.Equal(sum.Sum(nil), want) {
				return Manifest{}, fmt.Errorf("backup: %s: blob %s does not have the bytes its SHA-256 names", path, h.Name)
			}
		}
		if _, err := io.Copy(io.Discard, tr); err != nil {
			return Manifest{}, fmt.Errorf("backup: reading %s: %w", path, err)
		}
	}
	if !gotDatabase {
		return Manifest{}, fmt.Errorf("backup: %s holds no database", path)
	}
	if !gotKey {
		return Manifest{}, fmt.Errorf("backup: %s holds no sealing key", path)
	}
	return m, nil
}

func (o Options) service() string {
	if o.Service != "" {
		return o.Service
	}
	return install.ServeUnit
}

// wait waits for the server to be healthy after a restore.
func (o Options) wait(ctx context.Context, sys install.System) error {
	if o.Healthy != nil {
		return o.Healthy(ctx)
	}
	timeout, every := o.HealthTimeout, o.HealthEvery
	if timeout == 0 {
		timeout = 3 * time.Minute
	}
	if every == 0 {
		every = 2 * time.Second
	}
	socket := o.Socket
	if socket == "" {
		socket = config.SocketPath
	}
	return install.WaitHealthy(ctx, timeout, every, func(ctx context.Context) error {
		return install.Healthy(ctx, sys, []string{o.service()}, socket, o.Version)
	})
}

func readManifest(tr *tar.Reader) (Manifest, error) {
	var m Manifest
	h, err := tr.Next()
	if err != nil {
		return m, fmt.Errorf("backup: the archive is empty: %w", err)
	}
	if h.Name != ManifestName {
		return m, fmt.Errorf("backup: the archive starts with %q, not %s", h.Name, ManifestName)
	}
	if h.Size > 1<<20 {
		return m, errors.New("backup: the manifest is too large")
	}
	if err := json.NewDecoder(io.LimitReader(tr, h.Size)).Decode(&m); err != nil {
		return m, fmt.Errorf("backup: %s: %w", ManifestName, err)
	}
	return m, nil
}

func restoreDatabase(ctx context.Context, o Options, sys install.System, db dbdump.Database, r io.Reader, size int64) error {
	tmp, err := os.CreateTemp("", "magpie-restore-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := io.CopyN(tmp, r, size); err != nil {
		tmp.Close()
		return fmt.Errorf("backup: the database's dump: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return err
	}
	return dbdump.Restore(ctx, sys, db, tmp.Name())
}

// restoreSealKey writes the key aside, 0600, and puts it in place: the
// owner of the key it replaces, or of its folder, keeps the server able to
// read it.
func restoreSealKey(path string, r io.Reader) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".seal-key-*")
	if err != nil {
		return fmt.Errorf("backup: the sealing key: %w", err)
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := io.Copy(tmp, r); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	like := path
	if _, err := os.Stat(path); err != nil {
		like = dir
	}
	keepOwner(name, like)
	return os.Rename(name, path)
}
