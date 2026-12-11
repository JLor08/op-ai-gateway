package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// fakeClock advances one second per reading, so every commit and touch gets
// a distinct, ordered timestamp.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(time.Second)
	return c.t
}

func openStore(t *testing.T, dir string, ret Retention, localMax int64, clock *fakeClock) *Store {
	t.Helper()
	s, err := Open(dir, Options{
		Retention: func() Retention { return ret },
		LocalMax:  localMax,
		Now:       clock.Now,
		Logger:    slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func put(t *testing.T, s *Store, source, key string, kind Kind, data []byte, origin Origin) Entry {
	t.Helper()
	w, err := s.Begin(source, key, kind)
	if err != nil {
		t.Fatalf("Begin(%s, %s): %v", source, key, err)
	}
	if _, err := w.Write(data); err != nil {
		w.Abort()
		t.Fatalf("Write(%s, %s): %v", source, key, err)
	}
	e, err := w.Commit(map[string]string{"content-type": "application/octet-stream"}, origin, sum(data))
	if err != nil {
		t.Fatalf("Commit(%s, %s): %v", source, key, err)
	}
	return e
}

func readBlob(t *testing.T, s *Store, e Entry) []byte {
	t.Helper()
	f, err := s.OpenBlob(e)
	if err != nil {
		t.Fatalf("OpenBlob(%s, %s): %v", e.Source, e.Key, err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("read blob: %v", err)
	}
	return b
}

func blobFile(dir, hash string) string {
	return filepath.Join(dir, "blobs", "sha256", hash[:2], hash)
}

func assertTmpEmpty(t *testing.T, dir string) {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join(dir, "tmp"))
	if err != nil {
		t.Fatalf("read tmp: %v", err)
	}
	if len(ents) != 0 {
		t.Fatalf("tmp holds %d files, want none", len(ents))
	}
}

func assertGone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s still exists (err %v)", filepath.Base(path), err)
	}
}

func payload(n int, fill byte) []byte {
	return bytes.Repeat([]byte{fill}, n)
}

func TestStoreCommitAndLookup(t *testing.T) {
	dir := t.TempDir()
	clock := newClock()
	s := openStore(t, dir, Retention{Mode: "keep"}, 0, clock)

	data := []byte("wheel bytes")
	w, err := s.Begin("pypi", "files/torch/x.whl", KindArtifact)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if _, err := w.Write(data[:5]); err != nil {
		t.Fatalf("Write: %v", err)
	}
	// A tail-following reader sees the bytes written so far.
	r, err := w.OpenReader()
	if err != nil {
		t.Fatalf("OpenReader: %v", err)
	}
	got5, err := io.ReadAll(r)
	r.Close()
	if err != nil || string(got5) != "wheel" {
		t.Fatalf("OpenReader read %q, %v; want %q", got5, err, "wheel")
	}
	if _, err := w.Write(data[5:]); err != nil {
		t.Fatalf("Write: %v", err)
	}
	e, err := w.Commit(map[string]string{"etag": "v1"}, OriginOnDemand, sum(data))
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	w.Abort() // a no-op after Commit
	if e.SHA256 != sum(data) || e.Size != int64(len(data)) || e.Kind != KindArtifact || e.Origin != OriginOnDemand {
		t.Fatalf("committed entry = %+v", e)
	}
	if e.FetchedAt.IsZero() || !e.LastAccess.Equal(e.FetchedAt) || e.Meta["etag"] != "v1" {
		t.Fatalf("committed entry times/meta = %+v", e)
	}
	assertTmpEmpty(t, dir)
	if _, err := os.Stat(blobFile(dir, e.SHA256)); err != nil {
		t.Fatalf("blob not at its content address: %v", err)
	}

	got, ok := s.Lookup("pypi", "files/torch/x.whl")
	if !ok || got.SHA256 != e.SHA256 || got.Source != "pypi" {
		t.Fatalf("Lookup = %+v, %v", got, ok)
	}
	if _, ok := s.Lookup("pypi", "files/torch/other.whl"); ok {
		t.Fatal("Lookup of an unknown key succeeded")
	}
	if b := readBlob(t, s, got); !bytes.Equal(b, data) {
		t.Fatalf("blob = %q, want %q", b, data)
	}
	touched, _ := s.Lookup("pypi", "files/torch/x.whl")
	if !touched.LastAccess.After(e.LastAccess) {
		t.Fatalf("OpenBlob did not touch LastAccess: %v <= %v", touched.LastAccess, e.LastAccess)
	}

	if u := s.Usage()["pypi"]; u != (Usage{Entries: 1, Bytes: int64(len(data))}) {
		t.Fatalf("Usage = %+v", u)
	}
	if err := s.MarkPrefill("pypi", "files/torch/x.whl"); err != nil {
		t.Fatalf("MarkPrefill: %v", err)
	}
	if err := s.MarkPrefill("pypi", "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("MarkPrefill(missing) = %v, want ErrNotFound", err)
	}
	if u := s.Usage()["pypi"]; u.PrefillBytes != int64(len(data)) {
		t.Fatalf("Usage after MarkPrefill = %+v", u)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Everything, including the batched LastAccess, survives a reopen.
	s2 := openStore(t, dir, Retention{Mode: "keep"}, 0, clock)
	defer s2.Close()
	re, ok := s2.Lookup("pypi", "files/torch/x.whl")
	if !ok || re.SHA256 != e.SHA256 || re.Origin != OriginPrefill || re.Meta["etag"] != "v1" {
		t.Fatalf("Lookup after reopen = %+v, %v", re, ok)
	}
	if !re.LastAccess.Equal(touched.LastAccess) || !re.FetchedAt.Equal(e.FetchedAt) {
		t.Fatalf("times after reopen = %v/%v, want %v/%v", re.FetchedAt, re.LastAccess, e.FetchedAt, touched.LastAccess)
	}
	if b := readBlob(t, s2, re); !bytes.Equal(b, data) {
		t.Fatalf("blob after reopen = %q", b)
	}
}

func TestStoreRejectsInvalidNames(t *testing.T) {
	s := openStore(t, t.TempDir(), Retention{}, 0, newClock())
	defer s.Close()
	for _, src := range []string{"", "../x", "Pypi", "-a", "a/b", "abcdefghijklmnopqrstuvwxyz0123456"} {
		if _, err := s.Begin(src, "k", KindArtifact); err == nil {
			t.Errorf("Begin(%q) accepted an invalid source name", src)
		}
	}
	if _, err := s.Begin("pypi", "", KindArtifact); err == nil {
		t.Error("Begin accepted an empty key")
	}
	if _, err := s.OpenBlob(Entry{Source: "pypi", Key: "k", SHA256: "../../etc/passwd"}); err == nil {
		t.Error("OpenBlob accepted a non-hash SHA256")
	}
}

func TestStoreIntegrityMismatch(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir, Retention{Mode: "keep"}, 0, newClock())
	defer s.Close()

	w, err := s.Begin("pypi", "files/a.whl", KindArtifact)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if _, err := w.Write([]byte("tampered")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if _, err := w.Commit(nil, OriginOnDemand, sum([]byte("published"))); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("Commit = %v, want ErrIntegrity", err)
	}
	if _, ok := s.Lookup("pypi", "files/a.whl"); ok {
		t.Fatal("an entry exists after an integrity failure")
	}
	assertTmpEmpty(t, dir)
	assertGone(t, blobFile(dir, sum([]byte("tampered"))))
	if u := s.Usage()["pypi"]; u.Entries != 0 || u.Bytes != 0 {
		t.Fatalf("Usage = %+v, want empty", u)
	}
}

func TestStoreMetaReplace(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir, Retention{Mode: "keep"}, 0, newClock())
	defer s.Close()

	v1 := put(t, s, "pypi", "simple/torch/", KindMeta, []byte("page v1"), OriginOnDemand)
	v2 := put(t, s, "pypi", "simple/torch/", KindMeta, []byte("page v2"), OriginOnDemand)
	got, ok := s.Lookup("pypi", "simple/torch/")
	if !ok || got.SHA256 != v2.SHA256 {
		t.Fatalf("meta Lookup = %+v, want the second commit", got)
	}
	if b := readBlob(t, s, got); string(b) != "page v2" {
		t.Fatalf("meta blob = %q", b)
	}
	assertGone(t, blobFile(dir, v1.SHA256)) // the replaced blob is unreferenced

	a1 := put(t, s, "pypi", "files/a.whl", KindArtifact, []byte("first"), OriginOnDemand)
	a2 := put(t, s, "pypi", "files/a.whl", KindArtifact, []byte("second"), OriginOnDemand)
	if a2.SHA256 != a1.SHA256 || !a2.FetchedAt.Equal(a1.FetchedAt) {
		t.Fatalf("second artifact commit = %+v, want the first entry %+v", a2, a1)
	}
	got, _ = s.Lookup("pypi", "files/a.whl")
	if b := readBlob(t, s, got); string(b) != "first" {
		t.Fatalf("artifact blob = %q, want the first", b)
	}
	assertGone(t, blobFile(dir, sum([]byte("second"))))
	assertTmpEmpty(t, dir)
	if u := s.Usage()["pypi"]; u.Entries != 2 || u.Bytes != int64(len("page v2")+len("first")) {
		t.Fatalf("Usage = %+v", u)
	}
}

func TestStoreKeepExhausted(t *testing.T) {
	dir := t.TempDir()
	// The portal allows 4 KiB, the local cap 1 KiB: the smaller one applies.
	s := openStore(t, dir, Retention{Mode: "keep", MaxBytes: 4096}, 1024, newClock())
	defer s.Close()

	old := put(t, s, "pypi", "files/old.whl", KindArtifact, payload(512, 'o'), OriginOnDemand)

	w, err := s.Begin("pypi", "files/big.whl", KindArtifact)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if _, err := w.Write(payload(2048, 'b')); !errors.Is(err, ErrSpaceExhausted) {
		t.Fatalf("Write = %v, want ErrSpaceExhausted", err)
	}
	w.Abort()
	assertTmpEmpty(t, dir)
	if _, ok := s.Lookup("pypi", "files/big.whl"); ok {
		t.Fatal("the exhausted write left an entry")
	}
	got, ok := s.Lookup("pypi", "files/old.whl")
	if !ok {
		t.Fatal("keep evicted the old entry")
	}
	if b := readBlob(t, s, got); !bytes.Equal(b, payload(512, 'o')) || got.SHA256 != old.SHA256 {
		t.Fatal("the old entry is not served intact")
	}
	// The aborted reservation was released: a write that fits succeeds.
	put(t, s, "pypi", "files/small.whl", KindArtifact, payload(512, 's'), OriginOnDemand)
}

func TestStoreLRUEvictsPrefillLast(t *testing.T) {
	dir := t.TempDir()
	// Room for three 100-byte entries: a fourth needs room for only two of
	// the existing three.
	s := openStore(t, dir, Retention{Mode: "lru", MaxBytes: 300}, 0, newClock())
	defer s.Close()

	prefill := put(t, s, "pypi", "files/prefill.whl", KindArtifact, payload(100, 'p'), OriginPrefill) // oldest
	oldOD := put(t, s, "pypi", "files/old.whl", KindArtifact, payload(100, 'o'), OriginOnDemand)
	newOD := put(t, s, "pypi", "files/new.whl", KindArtifact, payload(100, 'n'), OriginOnDemand)
	meta := put(t, s, "pypi", "simple/", KindMeta, payload(0, 0), OriginOnDemand) // never evicted, takes no room
	if !prefill.LastAccess.Before(oldOD.LastAccess) || !oldOD.LastAccess.Before(newOD.LastAccess) {
		t.Fatal("test setup: access order is not prefill < old < new")
	}

	put(t, s, "pypi", "files/x.whl", KindArtifact, payload(100, 'x'), OriginOnDemand)

	if _, ok := s.Lookup("pypi", "files/old.whl"); ok {
		t.Fatal("the old on-demand entry was not evicted")
	}
	assertGone(t, blobFile(dir, oldOD.SHA256))
	for _, k := range []string{"files/prefill.whl", "files/new.whl", "files/x.whl", meta.Key} {
		if _, ok := s.Lookup("pypi", k); !ok {
			t.Errorf("%s was evicted", k)
		}
	}
	if u := s.Usage()["pypi"]; u.Bytes != 300 || u.PrefillBytes != 100 {
		t.Fatalf("Usage = %+v", u)
	}

	// A write larger than the limit fails without evicting anything.
	w, err := s.Begin("pypi", "files/huge.whl", KindArtifact)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if _, err := w.Write(payload(301, 'h')); !errors.Is(err, ErrSpaceExhausted) {
		t.Fatalf("oversized Write = %v, want ErrSpaceExhausted", err)
	}
	w.Abort()
	if u := s.Usage()["pypi"]; u.Entries != 4 {
		t.Fatalf("an oversized write evicted entries: %+v", u)
	}
}

func TestStoreLRUSkipsOpenReaders(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir, Retention{Mode: "lru", MaxBytes: 300}, 0, newClock())
	defer s.Close()

	a := put(t, s, "pypi", "files/a.whl", KindArtifact, payload(100, 'a'), OriginOnDemand) // oldest
	put(t, s, "pypi", "files/b.whl", KindArtifact, payload(100, 'b'), OriginOnDemand)
	put(t, s, "pypi", "files/c.whl", KindArtifact, payload(100, 'c'), OriginOnDemand)

	// Opening a touches it, so make it the oldest again afterwards by reading
	// b and c too; the open Blob's pin alone must keep a.
	f, err := s.OpenBlob(a)
	if err != nil {
		t.Fatalf("OpenBlob: %v", err)
	}
	for _, k := range []string{"files/b.whl", "files/c.whl"} {
		e, _ := s.Lookup("pypi", k)
		readBlob(t, s, e)
	}

	put(t, s, "pypi", "files/d.whl", KindArtifact, payload(100, 'd'), OriginOnDemand)
	if _, ok := s.Lookup("pypi", "files/a.whl"); !ok {
		t.Fatal("an entry with an open reader was evicted")
	}
	if _, ok := s.Lookup("pypi", "files/b.whl"); ok {
		t.Fatal("b (least recently used without a reader) was not evicted")
	}
	if b, err := io.ReadAll(f); err != nil || !bytes.Equal(b, payload(100, 'a')) {
		t.Fatalf("open reader read %d bytes, %v", len(b), err)
	}

	// Close releases the pin, exactly once: a second Close is a no-op and
	// must not release a pin it does not hold.
	if err := f.Close(); err != nil {
		t.Fatalf("Blob.Close: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("second Blob.Close: %v", err)
	}
	if n := s.pins[a.SHA256]; n != 0 {
		t.Fatalf("pins after Close = %d, want 0", n)
	}
	// Now a is the least recently used evictable entry again.
	put(t, s, "pypi", "files/e.whl", KindArtifact, payload(100, 'e'), OriginOnDemand)
	if _, ok := s.Lookup("pypi", "files/a.whl"); ok {
		t.Fatal("a was not evicted after its reader closed")
	}
	if _, ok := s.Lookup("pypi", "files/c.whl"); !ok {
		t.Fatal("c was evicted before a")
	}
}

func TestStoreRecoversAfterCrash(t *testing.T) {
	dir := t.TempDir()
	clock := newClock()
	s := openStore(t, dir, Retention{Mode: "keep"}, 0, clock)
	kept := put(t, s, "pypi", "files/kept.whl", KindArtifact, []byte("kept"), OriginOnDemand)
	lost := put(t, s, "pypi", "files/lost.whl", KindArtifact, []byte("lost"), OriginOnDemand)
	w, err := s.Begin("pypi", "files/partial.whl", KindArtifact)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if _, err := w.Write([]byte("half a download")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	tmpPath := filepath.Join(dir, filepath.FromSlash(w.name))
	if err := s.Close(); err != nil { // the writer is never finished
		t.Fatalf("Close: %v", err)
	}
	w.f.Close() // a crashed process holds no handles
	if _, err := os.Stat(tmpPath); err != nil {
		t.Fatalf("test setup: the temp file is gone before reopen: %v", err)
	}

	// The blob of an indexed entry disappears.
	if err := os.Remove(blobFile(dir, lost.SHA256)); err != nil {
		t.Fatal(err)
	}
	// A blob nobody indexed appears.
	orphan := sum([]byte("orphan"))
	if err := os.MkdirAll(filepath.Dir(blobFile(dir, orphan)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blobFile(dir, orphan), []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The journal ends in a torn record.
	journal := filepath.Join(dir, "index", "pypi.jsonl")
	jf, err := os.OpenFile(journal, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatalf("open journal: %v", err)
	}
	if _, err := jf.WriteString(`{"op":"put","key":"files/torn`); err != nil {
		t.Fatal(err)
	}
	jf.Close()

	s2 := openStore(t, dir, Retention{Mode: "keep"}, 0, clock)
	defer s2.Close()
	if s2.skipped != 0 {
		t.Fatalf("a torn final record counted as corrupt: skipped = %d", s2.skipped)
	}
	assertTmpEmpty(t, dir)
	if _, ok := s2.Lookup("pypi", "files/lost.whl"); ok {
		t.Fatal("the entry whose blob is missing survived")
	}
	assertGone(t, blobFile(dir, orphan))
	got, ok := s2.Lookup("pypi", "files/kept.whl")
	if !ok {
		t.Fatal("the intact entry was dropped")
	}
	if b := readBlob(t, s2, got); string(b) != "kept" || got.SHA256 != kept.SHA256 {
		t.Fatalf("intact blob = %q", b)
	}
	if u := s2.Usage()["pypi"]; u.Entries != 1 || u.Bytes != int64(len("kept")) {
		t.Fatalf("Usage = %+v", u)
	}
	// The store keeps working on the recovered journal.
	put(t, s2, "pypi", "files/next.whl", KindArtifact, []byte("next"), OriginOnDemand)
}

func TestStoreDeletePrefix(t *testing.T) {
	dir := t.TempDir()
	clock := newClock()
	s := openStore(t, dir, Retention{Mode: "keep"}, 0, clock)

	put(t, s, "pypi", "files/torch/1.whl", KindArtifact, []byte("t1"), OriginOnDemand)
	put(t, s, "pypi", "files/torch/2.whl", KindArtifact, []byte("t22"), OriginOnDemand)
	np := put(t, s, "pypi", "files/numpy/1.whl", KindArtifact, []byte("n1"), OriginOnDemand)
	// The same content under another source shares the blob.
	put(t, s, "pytorch", "files/torch/1.whl", KindArtifact, []byte("t1"), OriginOnDemand)

	n, b, err := s.Delete("pypi", "files/torch/")
	if err != nil || n != 2 || b != int64(len("t1")+len("t22")) {
		t.Fatalf("Delete(prefix) = %d, %d, %v; want 2, 5, nil", n, b, err)
	}
	for _, k := range []string{"files/torch/1.whl", "files/torch/2.whl"} {
		if _, ok := s.Lookup("pypi", k); ok {
			t.Errorf("%s survived its prefix delete", k)
		}
	}
	assertGone(t, blobFile(dir, sum([]byte("t22"))))
	// The shared blob stays for the other source.
	other, ok := s.Lookup("pytorch", "files/torch/1.whl")
	if !ok {
		t.Fatal("a delete in one source removed another source's entry")
	}
	if got := readBlob(t, s, other); string(got) != "t1" {
		t.Fatalf("shared blob = %q", got)
	}
	if _, ok := s.Lookup("pypi", "files/numpy/1.whl"); !ok {
		t.Fatal("an entry outside the prefix was deleted")
	}
	if _, _, err := s.Delete("../x", ""); err == nil {
		t.Fatal("Delete accepted an invalid source name")
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// The deletes persist, and an empty prefix removes the whole source.
	s2 := openStore(t, dir, Retention{Mode: "keep"}, 0, clock)
	defer s2.Close()
	if _, ok := s2.Lookup("pypi", "files/torch/1.whl"); ok {
		t.Fatal("a deleted entry came back after reopen")
	}
	n, b, err = s2.Delete("pypi", "")
	if err != nil || n != 1 || b != np.Size {
		t.Fatalf("Delete(source) = %d, %d, %v", n, b, err)
	}
	assertGone(t, blobFile(dir, np.SHA256))
	if u := s2.Usage()["pypi"]; u.Entries != 0 || u.Bytes != 0 {
		t.Fatalf("Usage after source delete = %+v", u)
	}
	if u := s2.Usage()["pytorch"]; u.Entries != 1 {
		t.Fatalf("pytorch Usage = %+v", u)
	}
}

func TestStoreSkipsCorruptJournalRecord(t *testing.T) {
	dir := t.TempDir()
	clock := newClock()
	s := openStore(t, dir, Retention{Mode: "keep"}, 0, clock)
	e1 := put(t, s, "pypi", "files/1.whl", KindArtifact, []byte("one"), OriginOnDemand)
	e2 := put(t, s, "pypi", "files/2.whl", KindArtifact, []byte("two"), OriginOnDemand)
	e3 := put(t, s, "pypi", "files/3.whl", KindArtifact, []byte("three"), OriginOnDemand)
	if err := s.Close(); err != nil { // compacts: one line per entry, in key order
		t.Fatalf("Close: %v", err)
	}

	journal := filepath.Join(dir, "index", "pypi.jsonl")
	raw, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSuffix(raw, []byte("\n")), []byte("\n"))
	if len(lines) != 3 || !bytes.Contains(lines[1], []byte(`"files/2.whl"`)) {
		t.Fatalf("test setup: journal lines = %q", lines)
	}
	lines[1] = []byte(`{"op":"put","key":"files/2.whl","sha256":"#corrupt#`)
	if err := os.WriteFile(journal, append(bytes.Join(lines, []byte("\n")), '\n'), 0o600); err != nil {
		t.Fatal(err)
	}

	s2 := openStore(t, dir, Retention{Mode: "keep"}, 0, clock)
	defer s2.Close()
	if s2.skipped != 1 {
		t.Fatalf("skipped records = %d, want 1", s2.skipped)
	}
	for _, c := range []struct {
		e    Entry
		data string
	}{{e1, "one"}, {e3, "three"}} {
		got, ok := s2.Lookup("pypi", c.e.Key)
		if !ok {
			t.Fatalf("%s after the corrupt record was dropped", c.e.Key)
		}
		if b := readBlob(t, s2, got); string(b) != c.data || got.SHA256 != c.e.SHA256 {
			t.Fatalf("%s blob = %q, want %q", c.e.Key, b, c.data)
		}
	}
	if _, ok := s2.Lookup("pypi", "files/2.whl"); ok {
		t.Fatal("the entry of the corrupt record survived")
	}
	assertGone(t, blobFile(dir, e2.SHA256))
}

// crash drops a store the way a dead process does: handles closed, nothing
// flushed or compacted.
func crash(s *Store) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.closeJournals()
	_ = s.root.Close()
}

// blockCompaction makes every compaction of source fail until the returned
// func runs: a non-empty directory sits where the compaction temp file goes.
func blockCompaction(t *testing.T, dir, source string) func() {
	t.Helper()
	blocker := filepath.Join(dir, "index", source+".jsonl.tmp")
	if err := os.MkdirAll(blocker, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blocker, "x"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.RemoveAll(blocker); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStoreFailedAppendDoesNotHideNext(t *testing.T) {
	for _, tc := range []struct {
		name string
		// readOnly makes the truncate fallback fail too, so the next append
		// must start on a new line (as root the chmod has no effect and the
		// truncate path runs instead; the outcome is the same).
		readOnly bool
	}{{"truncated", false}, {"new line", true}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			clock := newClock()
			s := openStore(t, dir, Retention{Mode: "keep"}, 0, clock)
			e1 := put(t, s, "pypi", "files/1.whl", KindArtifact, []byte("one"), OriginOnDemand)

			// A write tears: part of a record lands, then the handle fails.
			journal := filepath.Join(dir, "index", "pypi.jsonl")
			jf, err := os.OpenFile(journal, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := jf.WriteString(`{"op":"put","key":"files/torn`); err != nil {
				t.Fatal(err)
			}
			jf.Close()
			s.sources["pypi"].journal.Close()
			unblock := blockCompaction(t, dir, "pypi")
			if tc.readOnly {
				if err := os.Chmod(journal, 0o400); err != nil {
					t.Fatal(err)
				}
			}

			w, err := s.Begin("pypi", "files/2.whl", KindArtifact)
			if err != nil {
				t.Fatalf("Begin: %v", err)
			}
			if _, err := w.Write([]byte("two")); err != nil {
				t.Fatalf("Write: %v", err)
			}
			if _, err := w.Commit(nil, OriginOnDemand, ""); err == nil {
				t.Fatal("Commit succeeded on a failing journal")
			}
			if _, ok := s.Lookup("pypi", "files/2.whl"); ok {
				t.Fatal("the failed commit left an entry")
			}
			assertGone(t, blobFile(dir, sum([]byte("two"))))

			if err := os.Chmod(journal, 0o600); err != nil {
				t.Fatal(err)
			}
			unblock()
			e3 := put(t, s, "pypi", "files/3.whl", KindArtifact, []byte("three"), OriginOnDemand)
			crash(s)

			s2 := openStore(t, dir, Retention{Mode: "keep"}, 0, clock)
			defer s2.Close()
			if !tc.readOnly && s2.skipped != 0 {
				t.Fatalf("the truncate left the partial record behind: skipped = %d", s2.skipped)
			}
			for _, c := range []struct {
				e    Entry
				data string
			}{{e1, "one"}, {e3, "three"}} {
				got, ok := s2.Lookup("pypi", c.e.Key)
				if !ok {
					t.Fatalf("%s is lost after the failed append", c.e.Key)
				}
				if b := readBlob(t, s2, got); string(b) != c.data {
					t.Fatalf("%s blob = %q, want %q", c.e.Key, b, c.data)
				}
			}
			if _, ok := s2.Lookup("pypi", "files/2.whl"); ok {
				t.Fatal("the failed commit's entry came back")
			}
		})
	}
}

func TestStoreReaderSurvivesCommit(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir, Retention{Mode: "keep"}, 0, newClock())
	defer s.Close()
	put(t, s, "pypi", "files/dup.whl", KindArtifact, []byte("same content"), OriginOnDemand)

	for _, tc := range []struct{ name, key, first, rest string }{
		{"renamed into the store", "files/new.whl", "first half, ", "second half"},
		{"deduplicated and removed", "files/dup-copy.whl", "same ", "content"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, err := s.Begin("pypi", tc.key, KindArtifact)
			if err != nil {
				t.Fatalf("Begin: %v", err)
			}
			if _, err := w.Write([]byte(tc.first)); err != nil {
				t.Fatalf("Write: %v", err)
			}
			r, err := w.OpenReader()
			if err != nil {
				t.Fatalf("OpenReader: %v", err)
			}
			defer r.Close()
			if _, err := w.Write([]byte(tc.rest)); err != nil {
				t.Fatalf("Write: %v", err)
			}
			// Commit renames (or removes) the temp file while r is open.
			if _, err := w.Commit(nil, OriginOnDemand, sum([]byte(tc.first+tc.rest))); err != nil {
				t.Fatalf("Commit with an open reader: %v", err)
			}
			b, err := io.ReadAll(r)
			if err != nil || string(b) != tc.first+tc.rest {
				t.Fatalf("reader read %q, %v; want %q", b, err, tc.first+tc.rest)
			}
			if _, err := w.OpenReader(); err == nil {
				t.Fatal("OpenReader succeeded after Commit")
			}
		})
	}
	assertTmpEmpty(t, dir)
}

func TestStoreExpect(t *testing.T) {
	s := openStore(t, t.TempDir(), Retention{Mode: "lru", MaxBytes: 300}, 0, newClock())
	defer s.Close()
	put(t, s, "pypi", "files/a.whl", KindArtifact, payload(100, 'a'), OriginOnDemand) // oldest
	put(t, s, "pypi", "files/b.whl", KindArtifact, payload(100, 'b'), OriginOnDemand)
	put(t, s, "pypi", "files/c.whl", KindArtifact, payload(100, 'c'), OriginOnDemand)

	w, err := s.Begin("pypi", "files/x.whl", KindArtifact)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer w.Abort()
	// More than even full eviction could free: fail fast, evict nothing.
	if err := w.Expect(400); !errors.Is(err, ErrSpaceExhausted) {
		t.Fatalf("Expect(400) = %v, want ErrSpaceExhausted", err)
	}
	if u := s.Usage()["pypi"]; u.Entries != 3 {
		t.Fatalf("a failed Expect evicted entries: %+v", u)
	}

	// A size that fits after eviction evicts up front, once.
	if err := w.Expect(100); err != nil {
		t.Fatalf("Expect(100): %v", err)
	}
	if _, ok := s.Lookup("pypi", "files/a.whl"); ok {
		t.Fatal("Expect did not evict the least recently used entry")
	}
	if _, err := w.Write(payload(100, 'x')); err != nil {
		t.Fatalf("Write within the expected size: %v", err)
	}
	if u := s.Usage()["pypi"]; u.Entries != 2 {
		t.Fatalf("a write within the expected size evicted again: %+v", u)
	}
	if _, err := w.Commit(nil, OriginOnDemand, sum(payload(100, 'x'))); err != nil {
		t.Fatalf("Commit: %v", err)
	}
}

func TestStoreLRUEvictionJournalError(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir, Retention{Mode: "lru", MaxBytes: 200}, 0, newClock())
	defer s.Close()
	put(t, s, "pypi", "files/a.whl", KindArtifact, payload(100, 'a'), OriginOnDemand)
	put(t, s, "pypi", "files/b.whl", KindArtifact, payload(100, 'b'), OriginOnDemand)

	s.sources["pypi"].journal.Close() // the eviction's del records cannot be written
	defer blockCompaction(t, dir, "pypi")()

	w, err := s.Begin("pypi", "files/x.whl", KindArtifact)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer w.Abort()
	_, err = w.Write(payload(100, 'x'))
	if !errors.Is(err, ErrSpaceExhausted) || !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Write = %v, want ErrSpaceExhausted wrapping the journal error", err)
	}
	if u := s.Usage()["pypi"]; u.Entries != 2 {
		t.Fatalf("entries were dropped although their removal was not journaled: %+v", u)
	}
}

// TestStoreSpaceExhaustedLatch: a refused write latches SpaceExhausted; a
// later write that fits does not clear it (the store is still full), a
// delete that frees bytes or a larger limit does.
func TestStoreSpaceExhaustedLatch(t *testing.T) {
	var mu sync.Mutex
	ret := Retention{Mode: "keep", MaxBytes: 1024}
	s, err := Open(t.TempDir(), Options{
		Retention: func() Retention { mu.Lock(); defer mu.Unlock(); return ret },
		Now:       newClock().Now,
		Logger:    slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	refuse := func() {
		t.Helper()
		w, err := s.Begin("pypi", "files/big.whl", KindArtifact)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.Expect(2048); !errors.Is(err, ErrSpaceExhausted) {
			t.Fatalf("Expect = %v, want ErrSpaceExhausted", err)
		}
		w.Abort()
	}
	if s.SpaceExhausted() {
		t.Fatal("a fresh store reports exhausted")
	}
	put(t, s, "pypi", "files/a.whl", KindArtifact, payload(512, 'a'), OriginOnDemand)
	refuse()
	if !s.SpaceExhausted() {
		t.Fatal("a refused write did not latch")
	}
	put(t, s, "pypi", "files/b.whl", KindArtifact, payload(128, 'b'), OriginOnDemand)
	if !s.SpaceExhausted() {
		t.Fatal("a small write that fit cleared the latch")
	}
	if _, _, err := s.Delete("pypi", "files/a"); err != nil {
		t.Fatal(err)
	}
	if s.SpaceExhausted() {
		t.Fatal("a delete that freed bytes kept the latch")
	}
	refuse()
	mu.Lock()
	ret.MaxBytes = 1 << 20
	mu.Unlock()
	if s.SpaceExhausted() {
		t.Fatal("a larger limit kept the latch")
	}
	mu.Lock()
	ret.MaxBytes = 1024
	mu.Unlock()
	refuse()
	mu.Lock()
	ret.MaxBytes = 0
	mu.Unlock()
	if s.SpaceExhausted() {
		t.Fatal("removing the limit kept the latch")
	}
}

// TestStoreTotalBytesCountsSharedBlobsOnce: the same artifact stored under
// two sources is one blob: the per-source usage counts it per source, the
// total (what the cap applies to) once.
func TestStoreTotalBytesCountsSharedBlobsOnce(t *testing.T) {
	s, err := Open(t.TempDir(), Options{Now: newClock().Now, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	body := payload(700, 'n')
	put(t, s, "pypi", "files/numpy.whl", KindArtifact, body, OriginOnDemand)
	put(t, s, "pytorch", "files/numpy.whl", KindArtifact, body, OriginOnDemand)
	u := s.Usage()
	if u["pypi"].Bytes != 700 || u["pytorch"].Bytes != 700 {
		t.Fatalf("usage = %+v", u)
	}
	if got := s.TotalBytes(); got != 700 {
		t.Fatalf("TotalBytes = %d, want 700 (the shared blob once)", got)
	}
}

// TestStoreSpaceExhaustedLatchLRU: under lru a refused reservation latches
// too, and a later reservation whose eviction made room clears it.
func TestStoreSpaceExhaustedLatchLRU(t *testing.T) {
	s, err := Open(t.TempDir(), Options{
		Retention: func() Retention { return Retention{Mode: "lru", MaxBytes: 1024} },
		Now:       newClock().Now,
		Logger:    slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	put(t, s, "pypi", "files/a.whl", KindArtifact, payload(512, 'a'), OriginOnDemand)
	w, err := s.Begin("pypi", "files/big.whl", KindArtifact)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Expect(2048); !errors.Is(err, ErrSpaceExhausted) {
		t.Fatalf("Expect = %v, want ErrSpaceExhausted", err)
	}
	w.Abort()
	if !s.SpaceExhausted() {
		t.Fatal("a refused write did not latch under lru")
	}
	// 512 + 768 > 1024: the write evicts a.whl, which makes room.
	put(t, s, "pypi", "files/b.whl", KindArtifact, payload(768, 'b'), OriginOnDemand)
	if _, ok := s.Lookup("pypi", "files/a.whl"); ok {
		t.Fatal("a.whl not evicted")
	}
	if s.SpaceExhausted() {
		t.Fatal("an eviction that made room kept the latch")
	}
}

func putUnverified(t *testing.T, s *Store, source, key string, data []byte) Entry {
	t.Helper()
	w, err := s.Begin(source, key, KindArtifact)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		w.Abort()
		t.Fatal(err)
	}
	e, err := w.CommitUnverified(nil, OriginOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestStoreCommitUnverifiedPersists(t *testing.T) {
	dir := t.TempDir()
	clock := newClock()
	s := openStore(t, dir, Retention{Mode: "keep"}, 0, clock)
	if e := putUnverified(t, s, "files", "a", []byte("data")); !e.Unverified || e.SHA256 != sum([]byte("data")) {
		t.Fatalf("committed entry = %+v", e)
	}
	if e, ok := s.Lookup("files", "a"); !ok || !e.Unverified {
		t.Fatalf("Lookup = %+v, %v", e, ok)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, dir, Retention{Mode: "keep"}, 0, clock)
	if e, ok := s.Lookup("files", "a"); !ok || !e.Unverified {
		t.Fatalf("after reopen: %+v, %v", e, ok)
	}
	put(t, s, "files", "b", KindArtifact, []byte("other"), OriginOnDemand)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// An old-format journal (no "unverified" field) reads as verified.
	journal := filepath.Join(dir, "index", "files.jsonl")
	raw, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}
	old := bytes.ReplaceAll(raw, []byte(`,"unverified":true`), nil)
	if bytes.Equal(old, raw) || bytes.Contains(old, []byte("unverified")) {
		t.Fatalf("test setup: journal = %s", raw)
	}
	if err := os.WriteFile(journal, old, 0o600); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, dir, Retention{Mode: "keep"}, 0, clock)
	defer s.Close()
	if e, ok := s.Lookup("files", "a"); !ok || e.Unverified {
		t.Fatalf("old journal entry = %+v, %v", e, ok)
	}
}

func TestStoreMarkVerified(t *testing.T) {
	dir := t.TempDir()
	clock := newClock()
	s := openStore(t, dir, Retention{Mode: "keep"}, 0, clock)
	putUnverified(t, s, "files", "a", []byte("data"))
	if err := s.MarkVerified("files", "a", sum([]byte("data"))); err != nil {
		t.Fatal(err)
	}
	if e, _ := s.Lookup("files", "a"); e.Unverified {
		t.Fatal("still unverified")
	}
	if err := s.MarkVerified("files", "absent", sum([]byte("data"))); !errors.Is(err, ErrNotFound) {
		t.Fatalf("absent key: %v, want ErrNotFound", err)
	}
	// A key recommitted with other content is not marked by the old hash.
	if _, _, err := s.Remove("files", "a"); err != nil {
		t.Fatal(err)
	}
	putUnverified(t, s, "files", "a", []byte("replacement"))
	if err := s.MarkVerified("files", "a", sum([]byte("data"))); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stale hash: %v, want ErrNotFound", err)
	}
	if e, _ := s.Lookup("files", "a"); !e.Unverified {
		t.Fatal("a stale hash marked the new entry verified")
	}
	if err := s.MarkVerified("files", "a", sum([]byte("replacement"))); err != nil {
		t.Fatal(err)
	}
	if e, _ := s.Lookup("files", "a"); e.Unverified {
		t.Fatal("still unverified")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, dir, Retention{Mode: "keep"}, 0, clock)
	defer s.Close()
	if e, ok := s.Lookup("files", "a"); !ok || e.Unverified {
		t.Fatalf("after reopen: %+v, %v", e, ok)
	}
}

func TestStoreRemoveExactKey(t *testing.T) {
	s := openStore(t, t.TempDir(), Retention{Mode: "keep"}, 0, newClock())
	defer s.Close()
	put(t, s, "s", "a/b", KindArtifact, []byte("one"), OriginOnDemand)
	put(t, s, "s", "a/bc", KindArtifact, []byte("two"), OriginOnDemand)
	if removed, size, err := s.Remove("s", "a/b"); err != nil || !removed || size != int64(len("one")) {
		t.Fatalf("Remove = %v, %d, %v; want true, 3, nil", removed, size, err)
	}
	if _, ok := s.Lookup("s", "a/b"); ok {
		t.Fatal("a/b still present")
	}
	if _, ok := s.Lookup("s", "a/bc"); !ok {
		t.Fatal("a/bc was removed too")
	}
	if n := s.Usage()["s"].Entries; n != 1 {
		t.Fatalf("entries = %d, want 1", n)
	}
	if removed, size, err := s.Remove("s", "a/b"); err != nil || removed || size != 0 {
		t.Fatalf("second Remove = %v, %d, %v", removed, size, err)
	}
}

// TestMarkPrefillUpgradesOnDemandOnly: MarkPrefill turns an on-demand entry
// prefill and leaves a sync entry sync; a missing key is ErrNotFound.
func TestMarkPrefillUpgradesOnDemandOnly(t *testing.T) {
	s := openStore(t, t.TempDir(), Retention{Mode: "keep"}, 0, newClock())
	defer s.Close()
	put := func(key string, o Origin) {
		t.Helper()
		w, err := s.Begin("pypi", key, KindMeta)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte("page")); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Commit(nil, o, ""); err != nil {
			t.Fatal(err)
		}
	}
	put("on-demand", OriginOnDemand)
	put("sync", OriginSync)
	put("prefill", OriginPrefill)
	for _, k := range []string{"on-demand", "sync", "prefill"} {
		if err := s.MarkPrefill("pypi", k); err != nil {
			t.Fatalf("MarkPrefill(%s): %v", k, err)
		}
	}
	for k, want := range map[string]Origin{"on-demand": OriginPrefill, "sync": OriginSync, "prefill": OriginPrefill} {
		if e, ok := s.Lookup("pypi", k); !ok || e.Origin != want {
			t.Errorf("%s: %+v %v, want origin %v", k, e, ok, want)
		}
	}
	if err := s.MarkPrefill("pypi", "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("MarkPrefill(missing) = %v, want ErrNotFound", err)
	}
}

func TestStoreListPagesAndPrefix(t *testing.T) {
	s := openStore(t, t.TempDir(), Retention{Mode: "keep"}, 0, newClock())
	for _, k := range []string{"a/1", "a/2", "a/3", "b/1"} {
		put(t, s, "s", k, KindArtifact, []byte(k), OriginOnDemand)
	}
	keys := func(es []Entry) []string {
		var out []string
		for _, e := range es {
			out = append(out, e.Key)
		}
		return out
	}
	es, next, matched := s.List("s", "a/", "", 2)
	if got := keys(es); len(got) != 2 || got[0] != "a/1" || got[1] != "a/2" || next != "a/2" || matched != 3 {
		t.Fatalf("page 1 = %v next %q matched %d", got, next, matched)
	}
	es, next, matched = s.List("s", "a/", "a/2", 2)
	if got := keys(es); len(got) != 1 || got[0] != "a/3" || next != "" || matched != 3 {
		t.Fatalf("page 2 = %v next %q matched %d", got, next, matched)
	}
	if es, next, matched = s.List("nope", "", "", 0); len(es) != 0 || next != "" || matched != 0 {
		t.Fatalf("unknown source = %v %q %d", es, next, matched)
	}
	// An over-long key is skipped but still counted.
	long := "a/" + string(bytesOf('x', 1100))
	put(t, s, "s", long, KindArtifact, []byte("long"), OriginOnDemand)
	es, _, matched = s.List("s", "a/", "", 200)
	if len(es) != 3 || matched != 4 {
		t.Fatalf("long key: %d entries, matched %d; want 3, 4", len(es), matched)
	}
	// A key that is not UTF-8 or holds a control character is skipped (the
	// gateway refuses such a key) but still counted.
	for _, k := range []string{"a/\xff", "a/x\u0085y"} {
		put(t, s, "s", k, KindArtifact, []byte(k), OriginOnDemand)
	}
	es, _, matched = s.List("s", "a/", "", 200)
	if len(es) != 3 || matched != 6 {
		t.Fatalf("unusable keys: %d entries, matched %d; want 3, 6", len(es), matched)
	}
	// The limit is clamped to 200 and a negative one means the default.
	for i := range 300 {
		put(t, s, "s", fmt.Sprintf("z/%03d", i), KindArtifact, []byte{byte(i), byte(i >> 8)}, OriginOnDemand)
	}
	es, next, matched = s.List("s", "z/", "", 100000)
	if len(es) != 200 || next != "z/199" || matched != 300 {
		t.Fatalf("limit not clamped: %d next %q matched %d", len(es), next, matched)
	}
	if es, _, _ = s.List("s", "z/", "z/150", -5); len(es) != 100 || es[0].Key != "z/151" {
		t.Fatalf("negative limit: %d first %q", len(es), es[0].Key)
	}
}

func bytesOf(c byte, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = c
	}
	return b
}

func TestStoreFind(t *testing.T) {
	s := openStore(t, t.TempDir(), Retention{Mode: "keep"}, 0, newClock())
	for _, k := range []string{"dists/noble/InRelease", "dists/noble-updates/InRelease", "dists/noble/main/by-hash/SHA256/aa", "pool/x.deb"} {
		w, err := s.Begin("s", k, KindArtifact)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(k)); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Commit(nil, OriginOnDemand, ""); err != nil {
			t.Fatal(err)
		}
	}
	got := s.Find("s", "dists/", "/InRelease", 10)
	if len(got) != 2 || got[0].Key != "dists/noble-updates/InRelease" || got[1].Key != "dists/noble/InRelease" {
		t.Fatalf("Find = %v", got)
	}
	if got := s.Find("s", "dists/", "/InRelease", 1); len(got) != 1 {
		t.Fatalf("limit 1 returned %d", len(got))
	}
	if got := s.Find("nope", "", "", 10); len(got) != 0 {
		t.Fatalf("unknown source returned %d", len(got))
	}
}
