// Package blobstest checks that an implementation of blobs.Storage
// behaves as the blob store expects. The Postgres storage and the SQLite
// one run the same checks (storage.conformance.one_suite).
package blobstest

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/blobs"
	"github.com/aiviarium/magpie/internal/ids"
)

// Backing makes a fresh, migrated, empty backend for one check and returns
// a function that opens another handle on it
// (storage.conformance.fresh_backend, storage.conformance.restart_checks).
type Backing func(t *testing.T) (open func() blobs.Storage)

// Run runs every check of the blob metadata's Storage.
func Run(t *testing.T, backing Backing) {
	t.Run("storage.blobs.magpie_blobs_blobs_methods", func(t *testing.T) { t.Parallel(); insert(t, backing(t)()) })
	t.Run("storage.blobs.bytes_before_record", func(t *testing.T) { t.Parallel(); bytesBeforeRecord(t, backing(t)()) })
	t.Run("storage.blobs.blob_reads_checked", func(t *testing.T) { t.Parallel(); get(t, backing(t)()) })
	t.Run("storage.blobs.delete_last_bytes", func(t *testing.T) { t.Parallel(); deleteLastBytes(t, backing(t)()) })
	t.Run("storage.blobs.bytes_shared", func(t *testing.T) { t.Parallel(); withSHA256(t, backing(t)()) })
	t.Run("storage.blobs.magpie_blobs_blobs_methods (list)", func(t *testing.T) { t.Parallel(); list(t, backing(t)()) })
	t.Run("storage.conformance.restart_checks", func(t *testing.T) { t.Parallel(); restart(t, backing(t)) })
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return c
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func is(t *testing.T, err, want error, what string) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("%s: got %v, want %v", what, err, want)
	}
}

func blob(name string, sum []byte) blobs.Blob {
	return blobs.Blob{ID: ids.New(), Name: name, ContentType: "text/plain", Size: 3, SHA256: sum, CreatedBy: "user:ada"}
}

// insert records a blob and sets its creation time.
func insert(t *testing.T, s blobs.Storage) {
	c := ctx(t)
	b := blob("a.txt", []byte{1, 2, 3})
	placed := 0
	must(t, s.Insert(c, &b, func() error { placed++; return nil }))
	if placed != 1 {
		t.Fatalf("the file was placed %d times", placed)
	}
	if b.CreatedAt.IsZero() {
		t.Fatal("the creation time is not set")
	}
	got, err := s.Get(c, b.ID)
	must(t, err)
	if got.ID != b.ID || got.Name != "a.txt" || got.ContentType != "text/plain" || got.Size != 3 ||
		!bytes.Equal(got.SHA256, b.SHA256) || got.CreatedBy != "user:ada" || !got.CreatedAt.Equal(b.CreatedAt) {
		t.Fatalf("the record: %+v", got)
	}
}

// bytesBeforeRecord places the bytes before the record is kept, and keeps
// no record when placing them fails (storage.blobs.bytes_before_record).
func bytesBeforeRecord(t *testing.T, s blobs.Storage) {
	c := ctx(t)
	b := blob("b.txt", []byte{4, 5, 6})
	fail := errors.New("the disk is full")
	err := s.Insert(c, &b, func() error { return fail })
	if !errors.Is(err, fail) {
		t.Fatalf("placing the bytes: %v", err)
	}
	if _, err := s.Get(c, b.ID); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("a failed placement kept a record: %v", err)
	}
}

// get answers api.ErrNotFound for a blob there is none of.
func get(t *testing.T, s blobs.Storage) {
	c := ctx(t)
	_, err := s.Get(c, ids.New())
	is(t, err, api.ErrNotFound, "a blob there is none of")
}

// deleteLastBytes removes the record and tells the caller when the last
// record of those bytes is gone (storage.blobs.delete_last_bytes).
func deleteLastBytes(t *testing.T, s blobs.Storage) {
	c := ctx(t)
	sum := []byte{7, 8, 9}
	first, second := blob("one.txt", sum), blob("two.txt", sum)
	must(t, s.Insert(c, &first, func() error { return nil }))
	must(t, s.Insert(c, &second, func() error { return nil }))
	var lastSums [][]byte
	gone, err := s.Delete(c, first.ID, func(b []byte) { lastSums = append(lastSums, b) })
	must(t, err)
	if !gone || len(lastSums) != 0 {
		t.Fatalf("deleting one of two shared blobs: %v %d", gone, len(lastSums))
	}
	if _, err := s.Get(c, first.ID); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("after deleting: %v", err)
	}
	gone, err = s.Delete(c, second.ID, func(b []byte) { lastSums = append(lastSums, b) })
	must(t, err)
	if !gone || len(lastSums) != 1 || !bytes.Equal(lastSums[0], sum) {
		t.Fatalf("deleting the last: %v %v", gone, lastSums)
	}
	gone, err = s.Delete(c, first.ID, func([]byte) { t.Fatal("last called for a missing blob") })
	must(t, err)
	if gone {
		t.Fatal("deleting a missing blob answered true")
	}
}

// withSHA256 answers the blobs with the same bytes, oldest first.
func withSHA256(t *testing.T, s blobs.Storage) {
	c := ctx(t)
	sum, other := []byte{10, 11}, []byte{12}
	if got, err := s.WithSHA256(c, sum); err != nil || len(got) != 0 {
		t.Fatalf("a fresh backend: %v %v", got, err)
	}
	first, second := blob("a", sum), blob("b", sum)
	third := blob("c", other)
	must(t, s.Insert(c, &first, func() error { return nil }))
	time.Sleep(2 * time.Millisecond)
	must(t, s.Insert(c, &second, func() error { return nil }))
	must(t, s.Insert(c, &third, func() error { return nil }))
	got, err := s.WithSHA256(c, sum)
	must(t, err)
	if len(got) != 2 || got[0] != first.ID || got[1] != second.ID {
		t.Fatalf("the blobs with the bytes: %v", got)
	}
}

// list answers every record, oldest first, for a backup.
func list(t *testing.T, s blobs.Storage) {
	c := ctx(t)
	if got, err := s.List(c); err != nil || len(got) != 0 {
		t.Fatalf("a fresh backend: %v %v", got, err)
	}
	a, b := blob("a", []byte{1}), blob("b", []byte{2})
	must(t, s.Insert(c, &a, func() error { return nil }))
	time.Sleep(2 * time.Millisecond)
	must(t, s.Insert(c, &b, func() error { return nil }))
	got, err := s.List(c)
	must(t, err)
	if len(got) != 2 || got[0].ID != a.ID || got[1].ID != b.ID || got[1].Name != "b" {
		t.Fatalf("listed %+v", got)
	}
}

// restart keeps the records when the backend opens again
// (storage.conformance.restart_checks).
func restart(t *testing.T, open func() blobs.Storage) {
	c := ctx(t)
	b := blob("kept", []byte{1})
	must(t, open().Insert(c, &b, func() error { return nil }))
	got, err := open().Get(c, b.ID)
	must(t, err)
	if got.ID != b.ID {
		t.Fatalf("after opening again: %+v", got)
	}
}
