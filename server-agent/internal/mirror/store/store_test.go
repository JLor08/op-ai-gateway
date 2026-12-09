package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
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
	// A tail-following reader sees the bytes written so far at Path().
	if got, err := os.ReadFile(w.Path()); err != nil || string(got) != "wheel" {
		t.Fatalf("temp file at Path() = %q, %v; want %q", got, err, "wheel")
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
	if err := s.MarkOrigin("pypi", "files/torch/x.whl", OriginPrefill); err != nil {
		t.Fatalf("MarkOrigin: %v", err)
	}
	if err := s.MarkOrigin("pypi", "missing", OriginPrefill); !errors.Is(err, ErrNotFound) {
		t.Fatalf("MarkOrigin(missing) = %v, want ErrNotFound", err)
	}
	if u := s.Usage()["pypi"]; u.PrefillBytes != int64(len(data)) {
		t.Fatalf("Usage after MarkOrigin = %+v", u)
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
	tmpPath := w.Path()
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
	for _, e := range []Entry{e1, e3} {
		got, ok := s2.Lookup("pypi", e.Key)
		if !ok {
			t.Fatalf("%s after the corrupt record was dropped", e.Key)
		}
		if b := readBlob(t, s2, got); b == nil || got.SHA256 != e.SHA256 {
			t.Fatalf("%s blob not kept", e.Key)
		}
	}
	if _, ok := s2.Lookup("pypi", "files/2.whl"); ok {
		t.Fatal("the entry of the corrupt record survived")
	}
	assertGone(t, blobFile(dir, e2.SHA256))
}
