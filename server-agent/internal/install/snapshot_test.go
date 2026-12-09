// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func writeTree(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "pkg")
	for _, d := range []string{"bin", "lib/sub", "__pycache__"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{"bin/run": "#!/bin/sh\n", "lib/a.txt": "alpha", "lib/sub/b.txt": "beta"}
	for p, c := range files {
		if err := os.WriteFile(filepath.Join(root, p), []byte(c), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/usr/bin/python3", filepath.Join(root, "bin", "python")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	if err := os.Symlink("lib", filepath.Join(root, "lib64")); err != nil {
		t.Fatal(err)
	}
	return root
}

func reasonOf(err error) string {
	var rc interface{ ReasonClass() string }
	if errors.As(err, &rc) {
		return rc.ReasonClass()
	}
	return "none"
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotRoundTrip(t *testing.T) {
	root := writeTree(t)
	t.Cleanup(func() { _ = Unseal(root) })
	must(t, Seal(root))
	snap, err := TakeSnapshot(root)
	must(t, err)
	var sawAbs, sawRel bool
	for _, e := range snap {
		if e.Path == "bin/python" && e.Type == EntrySymlink && e.Link == "/usr/bin/python3" {
			sawAbs = true
		}
		if e.Path == "lib64" && e.Type == EntrySymlink && e.Link == "lib" {
			sawRel = true
		}
		if e.Type == EntryFile && (e.SHA256 == "" || e.Size == 0 || e.Mode&0o222 != 0) {
			t.Errorf("bad file entry %+v", e)
		}
	}
	if !sawAbs || !sawRel {
		t.Fatalf("symlinks not recorded: %+v", snap)
	}
	must(t, VerifySnapshot(root, snap, newHashCache()))
	d1 := SnapshotDigest(snap)
	snap2, _ := TakeSnapshot(root)
	if d1 != SnapshotDigest(snap2) || len(d1) != 64 {
		t.Fatal("digest not stable")
	}
	must(t, Unseal(root))
	p := filepath.Join(root, "lib/a.txt")
	must(t, os.Chmod(p, 0o644))
	must(t, os.WriteFile(p, []byte("alphb"), 0o644))
	must(t, Seal(root))
	snap3, _ := TakeSnapshot(root)
	if SnapshotDigest(snap3) == d1 {
		t.Fatal("digest did not change")
	}
}

func TestVerifySnapshotClasses(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, root string)
		want   string
	}{
		{"changed byte", func(t *testing.T, r string) {
			p := filepath.Join(r, "lib/a.txt")
			must(t, os.Chmod(p, 0o644))
			must(t, os.WriteFile(p, []byte("alphb"), 0o644))
			must(t, os.Chmod(p, 0o555))
		}, "file changed"},
		{"removed file", func(t *testing.T, r string) { must(t, os.Remove(filepath.Join(r, "lib/a.txt"))) }, "file missing"},
		{"removed dir", func(t *testing.T, r string) { must(t, os.RemoveAll(filepath.Join(r, "__pycache__"))) }, "file missing"},
		{"added file", func(t *testing.T, r string) {
			must(t, os.WriteFile(filepath.Join(r, "lib/new.txt"), []byte("x"), 0o644))
		}, "unexpected file"},
		{"retargeted link", func(t *testing.T, r string) {
			p := filepath.Join(r, "lib64")
			must(t, os.Remove(p))
			must(t, os.Symlink("bin", p))
		}, "link changed"},
		{"link removed", func(t *testing.T, r string) { must(t, os.Remove(filepath.Join(r, "lib64"))) }, "link changed"},
		{"link became file", func(t *testing.T, r string) {
			p := filepath.Join(r, "lib64")
			must(t, os.Remove(p))
			must(t, os.WriteFile(p, []byte("x"), 0o644))
		}, "link changed"},
		{"file became link", func(t *testing.T, r string) {
			p := filepath.Join(r, "lib/a.txt")
			must(t, os.Remove(p))
			must(t, os.Symlink("b.txt", p))
		}, "file changed"},
		{"mode change", func(t *testing.T, r string) { must(t, os.Chmod(filepath.Join(r, "lib/a.txt"), 0o644)) }, "file changed"},
		{"dir mode change", func(t *testing.T, r string) { must(t, os.Chmod(filepath.Join(r, "lib/sub"), 0o700)) }, "file changed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := writeTree(t)
			t.Cleanup(func() { _ = Unseal(root) })
			must(t, Seal(root))
			snap, err := TakeSnapshot(root)
			must(t, err)
			must(t, Unseal(root))
			tc.mutate(t, root)
			resealDirs(root)
			err = VerifySnapshot(root, snap, newHashCache())
			if err == nil {
				t.Fatal("verify succeeded")
			}
			if got := reasonOf(err); got != tc.want {
				t.Fatalf("class = %q (%v), want %q", got, err, tc.want)
			}
		})
	}
}

func TestTakeSnapshotLimit(t *testing.T) {
	old := maxSnapshotEntries
	maxSnapshotEntries = 5
	t.Cleanup(func() { maxSnapshotEntries = old })
	root := t.TempDir()
	for i := 0; i < 6; i++ {
		must(t, os.WriteFile(filepath.Join(root, string(rune('a'+i))), []byte("x"), 0o644))
	}
	if _, err := TakeSnapshot(root); !errors.Is(err, ErrSnapshotTooLarge) {
		t.Fatalf("err = %v", err)
	}
	must(t, os.Remove(filepath.Join(root, "f")))
	if _, err := TakeSnapshot(root); err != nil {
		t.Fatalf("at the limit: %v", err)
	}
}

func TestVerifySnapshotUsesCache(t *testing.T) {
	root := writeTree(t)
	t.Cleanup(func() { _ = Unseal(root) })
	must(t, Seal(root))
	snap, err := TakeSnapshot(root)
	must(t, err)
	var n atomic.Int64
	orig := hashFile
	hashFile = func(p string) (string, int64, error) { n.Add(1); return orig(p) }
	t.Cleanup(func() { hashFile = orig })
	cache := newHashCache()
	must(t, VerifySnapshot(root, snap, cache))
	if n.Load() != 3 {
		t.Fatalf("first verify hashed %d files, want 3", n.Load())
	}
	n.Store(0)
	must(t, VerifySnapshot(root, snap, cache))
	if n.Load() != 0 {
		t.Fatalf("second verify hashed %d files", n.Load())
	}
}

// resealDirs clears the write bit of every directory again (best effort), so a
// case that mutated the unsealed tree is judged on its own change and not on
// the directory modes Unseal reopened.
func resealDirs(root string) {
	var dirs []string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			dirs = append(dirs, p)
		}
		return nil
	})
	for i := len(dirs) - 1; i >= 0; i-- {
		if fi, err := os.Lstat(dirs[i]); err == nil {
			_ = os.Chmod(dirs[i], fi.Mode().Perm()&^0o222)
		}
	}
}
