// Package blobs keeps files by id and SHA-256. The bytes are files in a
// directory, named by their hash (ab/abcd…), so two blobs with the same
// bytes share one file and a read is a ranged read of a file; a row in
// magpie.blobs says what each blob is and whose. Postgres would hold the
// bytes too, but every read and write of a large blob would then go
// through the database's memory and its WAL.
//
// The directory is the server's own: under its data directory in an
// install. Servers that share one database must share it too.
package blobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/internal/ids"
)

// Errors besides the api's.
var (
	// ErrTooLarge means a blob is over the limit.
	ErrTooLarge = errors.New("blob too large")
	// ErrMismatch means a blob's bytes do not have the hash its sender
	// named, or were cut short.
	ErrMismatch = errors.New("blob does not match its hash")
	// ErrRange means a read starts past the end.
	ErrRange = errors.New("read out of range")
)

// DefaultMaxSize is the largest blob by default.
const DefaultMaxSize = 256 << 20

// Blob is what a blob is.
type Blob struct {
	ID          [16]byte
	Name        string
	ContentType string
	Size        uint64
	SHA256      []byte
	CreatedAt   time.Time
	CreatedBy   string
}

// Put is a blob to keep.
type Put struct {
	Name        string
	ContentType string
	Size        *uint64 // when known: refused at once when over the limit, checked at the end
	SHA256      []byte  // when known: checked at the end
	By          string
}

// Storage keeps the blobs' records; the files are the package's own.
type Storage interface {
	// Insert records b and sets its CreatedAt. place puts its file where
	// it goes; it runs while no other blob with the same bytes is
	// inserted or deleted, and when it fails nothing is recorded.
	Insert(ctx context.Context, b *Blob, place func() error) error
	// Get answers a blob's record; api.ErrNotFound when there is none.
	Get(ctx context.Context, id [16]byte) (Blob, error)
	// Delete removes a blob's record and answers whether there was one.
	// When no other blob has the same bytes it calls last, under the same
	// exclusion as Insert's place.
	Delete(ctx context.Context, id [16]byte, last func(sum []byte)) (bool, error)
	// WithSHA256 answers the blobs with these bytes, oldest first.
	WithSHA256(ctx context.Context, sum []byte) ([][16]byte, error)
	// List answers every blob's record, oldest first, for a backup.
	List(ctx context.Context) ([]Blob, error)
}

// Options configure Blobs.
type Options struct {
	Storage Storage
	// Dir holds the files. It is made when missing.
	Dir string
	// MaxSize is the largest blob (default DefaultMaxSize).
	MaxSize uint64
}

// Blobs are the blobs.
type Blobs struct{ o Options }

// Open makes Blobs over a directory.
func Open(o Options) (*Blobs, error) {
	if o.Storage == nil || o.Dir == "" {
		return nil, errors.New("blobs: the storage and a directory are required")
	}
	if o.MaxSize == 0 {
		o.MaxSize = DefaultMaxSize
	}
	if err := os.MkdirAll(o.Dir, 0o700); err != nil {
		return nil, fmt.Errorf("blobs: the directory %s: %w", o.Dir, err)
	}
	return &Blobs{o: o}, nil
}

func (b *Blobs) file(sum []byte) string {
	h := hex.EncodeToString(sum)
	return filepath.Join(b.o.Dir, h[:2], h)
}

// Put keeps a blob from r. The bytes are written aside and moved in place
// once complete, so a reader never sees half a file.
func (b *Blobs) Put(ctx context.Context, p Put, r io.Reader) (Blob, error) {
	if p.Name == "" || len(p.Name) > 255 || strings.ContainsAny(p.Name, "/\x00") {
		return Blob{}, fmt.Errorf("%w: a blob's file name is 1 to 255 bytes, without a slash", api.ErrInvalid)
	}
	if p.ContentType == "" {
		p.ContentType = "application/octet-stream"
	}
	if p.Size != nil && *p.Size > b.o.MaxSize {
		return Blob{}, fmt.Errorf("%w: %d bytes is over the limit of %d", ErrTooLarge, *p.Size, b.o.MaxSize)
	}
	tmp, err := os.CreateTemp(b.o.Dir, ".put-*")
	if err != nil {
		return Blob{}, fmt.Errorf("blobs: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(ctxReader{ctx, r}, int64(b.o.MaxSize)+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return Blob{}, err
	}
	if uint64(n) > b.o.MaxSize {
		return Blob{}, fmt.Errorf("%w: over the limit of %d bytes", ErrTooLarge, b.o.MaxSize)
	}
	sum := h.Sum(nil)
	if p.Size != nil && *p.Size != uint64(n) {
		return Blob{}, fmt.Errorf("%w: %d bytes came, not %d", ErrMismatch, n, *p.Size)
	}
	if p.SHA256 != nil && !bytes.Equal(p.SHA256, sum) {
		return Blob{}, fmt.Errorf("%w: its SHA-256 is %x", ErrMismatch, sum)
	}
	dst := b.file(sum)
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return Blob{}, err
	}
	out := Blob{ID: ids.New(), Name: p.Name, ContentType: p.ContentType, Size: uint64(n), SHA256: sum, CreatedBy: p.By}
	// A delete of another blob with the same bytes never removes the file
	// this one needs; the same bytes, so replacing a file that is there
	// changes nothing.
	err = b.o.Storage.Insert(ctx, &out, func() error { return os.Rename(tmp.Name(), dst) })
	return out, err
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// Get returns what a blob is.
func (b *Blobs) Get(ctx context.Context, id [16]byte) (Blob, error) {
	return b.o.Storage.Get(ctx, id)
}

// Open returns a reader of length bytes of a blob from offset; a length
// of 0 reads to the end. It answers how many bytes it will read.
func (b *Blobs) Open(blob Blob, offset, length uint64) (io.ReadCloser, uint64, error) {
	if offset > blob.Size {
		return nil, 0, fmt.Errorf("%w: offset %d is past the end, %d", ErrRange, offset, blob.Size)
	}
	n := blob.Size - offset
	if length > 0 && length < n {
		n = length
	}
	f, err := os.Open(b.file(blob.SHA256))
	if err != nil {
		return nil, 0, fmt.Errorf("%w: the file of blob %s: %v", api.ErrClosed, ids.Hex(blob.ID), err)
	}
	return struct {
		io.Reader
		io.Closer
	}{io.NewSectionReader(f, int64(offset), int64(n)), f}, n, nil
}

// Delete removes a blob, and its file once no other blob has the same
// bytes. It answers whether there was one.
func (b *Blobs) Delete(ctx context.Context, id [16]byte) (bool, error) {
	return b.o.Storage.Delete(ctx, id, func(sum []byte) { _ = os.Remove(b.file(sum)) })
}

// Sweep removes partial files a crash left behind, older than an hour.
func (b *Blobs) Sweep() {
	ents, _ := os.ReadDir(b.o.Dir)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".put-") {
			if i, err := e.Info(); err == nil && time.Since(i.ModTime()) > time.Hour {
				_ = os.Remove(filepath.Join(b.o.Dir, e.Name()))
			}
		}
	}
}

// Run sweeps the directory now and then until ctx ends.
func (b *Blobs) Run(ctx context.Context) error {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	b.Sweep()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			b.Sweep()
		}
	}
}

// WithSHA256 returns the blobs whose bytes have this SHA-256, oldest first.
func (b *Blobs) WithSHA256(ctx context.Context, sum []byte) ([][16]byte, error) {
	return b.o.Storage.WithSHA256(ctx, sum)
}

// List returns every blob's record, oldest first, for a backup.
func (b *Blobs) List(ctx context.Context) ([]Blob, error) {
	return b.o.Storage.List(ctx)
}

// Restore puts a blob's bytes back by their SHA-256, for a restore: its
// record comes from the database's dump, so only the file is written. The
// bytes are written aside and moved in place, as Put does.
func (b *Blobs) Restore(sum []byte, r io.Reader) error {
	if len(sum) != sha256.Size {
		return fmt.Errorf("%w: a SHA-256 is %d bytes, not %d", api.ErrInvalid, sha256.Size, len(sum))
	}
	tmp, err := os.CreateTemp(b.o.Dir, ".restore-*")
	if err != nil {
		return fmt.Errorf("blobs: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), r); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if !bytes.Equal(h.Sum(nil), sum) {
		return fmt.Errorf("%w: its SHA-256 is %x", ErrMismatch, h.Sum(nil))
	}
	dst := b.file(sum)
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}
