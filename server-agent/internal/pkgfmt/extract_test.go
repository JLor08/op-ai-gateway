// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package pkgfmt

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"testing"
)

type archiveBuilder func(*testing.T, []fixtureEntry) string

var archiveBuilders = []struct {
	format string
	build  archiveBuilder
}{{FormatZip, buildZip}, {FormatTarGz, buildTarGz}}

func openRoot(t *testing.T) (*os.Root, string) {
	t.Helper()
	dir := t.TempDir()
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r, dir
}

// wantFor derives the expected listing from fixtures without Inspect.
func wantFor(entries []fixtureEntry) []Entry {
	var out []Entry
	seen := map[string]bool{}
	for _, e := range entries {
		p := path.Clean(e.name)
		if seen[p] {
			continue // a duplicate keeps the first entry's expectation
		}
		seen[p] = true
		if e.typ == tar.TypeDir {
			out = append(out, Entry{Path: p, Dir: true})
			continue
		}
		h := sha256.Sum256([]byte(e.body))
		out = append(out, Entry{Path: p, Size: int64(len(e.body)), SHA256: hex.EncodeToString(h[:]), Executable: e.mode&0o100 != 0})
	}
	return out
}

func TestExtractWritesTreeWithModes(t *testing.T) {
	entries := []fixtureEntry{
		{name: "bin/", typ: tar.TypeDir, mode: 0o755},
		{name: "bin/server", typ: tar.TypeReg, mode: 0o755, body: "exe-bytes"},
		reg("lib/deep/x.dat", "data"),
		{name: "tool", typ: tar.TypeReg, mode: 0o700, body: "t"}, // owner-execute only
	}
	for _, b := range archiveBuilders {
		t.Run(b.format, func(t *testing.T) {
			root, dir := openRoot(t)
			if err := Extract(b.build(t, entries), b.format, root, wantFor(entries), DefaultLimits); err != nil {
				t.Fatal(err)
			}
			for name, body := range map[string]string{"bin/server": "exe-bytes", "lib/deep/x.dat": "data", "tool": "t"} {
				got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
				if err != nil || string(got) != body {
					t.Errorf("%s = %q, %v", name, got, err)
				}
			}
			if st, err := os.Stat(filepath.Join(dir, "bin")); err != nil || !st.IsDir() {
				t.Errorf("bin not a directory: %v", err)
			}
			if runtime.GOOS == "windows" {
				return
			}
			for name, mode := range map[string]os.FileMode{"bin/server": 0o755, "lib/deep/x.dat": 0o644, "tool": 0o755} {
				st, err := os.Stat(filepath.Join(dir, filepath.FromSlash(name)))
				if err != nil || st.Mode().Perm() != mode {
					t.Errorf("%s mode = %v, %v; want %v", name, st.Mode().Perm(), err, mode)
				}
			}
		})
	}
}

func TestExtractRefusesHostileArchive(t *testing.T) {
	for _, c := range hostileCases() {
		for _, b := range archiveBuilders {
			if b.format == FormatZip && !c.zipToo || c.name == "nul byte" && b.format == FormatTarGz {
				continue
			}
			t.Run(b.format+"/"+c.name, func(t *testing.T) {
				root, dir := openRoot(t)
				want := wantFor(c.entries)
				err := Extract(b.build(t, c.entries), b.format, root, want, DefaultLimits)
				wantCode(t, err, c.code)
				// Escaping names (../x, absolute) never reach the filesystem: the
				// os.Root and the name rules refuse them before any write.
				if _, statErr := os.Lstat(filepath.Join(filepath.Dir(dir), "x")); statErr == nil && c.code == CodeUnsafePath {
					t.Errorf("file escaped dst")
				}
			})
		}
	}
}

func TestExtractDoesNotFollowPlantedSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	entries := []fixtureEntry{reg("link/escape.txt", "pwned")}
	for _, b := range archiveBuilders {
		t.Run(b.format, func(t *testing.T) {
			root, dir := openRoot(t)
			outside := t.TempDir()
			if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
				t.Fatal(err)
			}
			err := Extract(b.build(t, entries), b.format, root, wantFor(entries), DefaultLimits)
			if err == nil {
				t.Fatal("extraction through a planted symlink succeeded")
			}
			if _, err := os.Stat(filepath.Join(outside, "escape.txt")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("file written outside dst: %v", err)
			}
		})
	}
}

func TestExtractListingMismatch(t *testing.T) {
	entries := []fixtureEntry{
		{name: "bin/", typ: tar.TypeDir, mode: 0o755},
		reg("bin/a", "alpha"),
		reg("b", "beta"),
	}
	full := wantFor(entries)
	missingWant := append([]Entry(nil), full[:2]...) // "b" is not expected
	wrongHash := append([]Entry(nil), full...)
	wrongHash[2].SHA256 = vectorShaAlpha
	wrongSize := append([]Entry(nil), full...)
	wrongSize[1].Size++
	extraWant := append(append([]Entry(nil), full...), Entry{Path: "ghost", Size: 1, SHA256: vectorShaAlpha})
	wrongExec := append([]Entry(nil), full...)
	wrongExec[2].Executable = true
	wrongKind := append([]Entry(nil), full...)
	wrongKind[0] = Entry{Path: "bin", SHA256: vectorShaAlpha}
	for name, want := range map[string][]Entry{
		"entry missing from want": missingWant, "other hash": wrongHash, "other size": wrongSize,
		"want entry not in archive": extraWant, "exec bit": wrongExec, "kind": wrongKind,
	} {
		for _, b := range archiveBuilders {
			t.Run(b.format+"/"+name, func(t *testing.T) {
				root, _ := openRoot(t)
				err := Extract(b.build(t, entries), b.format, root, want, DefaultLimits)
				wantCode(t, err, CodeListingMismatch)
			})
		}
	}
}

func TestExtractNeverOverwrites(t *testing.T) {
	entries := []fixtureEntry{reg("a", "new")}
	for _, b := range archiveBuilders {
		t.Run(b.format, func(t *testing.T) {
			root, dir := openRoot(t)
			if err := os.WriteFile(filepath.Join(dir, "a"), []byte("old"), 0o644); err != nil {
				t.Fatal(err)
			}
			err := Extract(b.build(t, entries), b.format, root, wantFor(entries), DefaultLimits)
			if !errors.Is(err, fs.ErrExist) {
				t.Fatalf("err = %v, want fs.ErrExist", err)
			}
			if got, _ := os.ReadFile(filepath.Join(dir, "a")); string(got) != "old" {
				t.Errorf("existing file overwritten: %q", got)
			}
		})
		t.Run(b.format+"/existing dir", func(t *testing.T) {
			root, dir := openRoot(t)
			if err := os.Mkdir(filepath.Join(dir, "d"), 0o755); err != nil {
				t.Fatal(err)
			}
			es := []fixtureEntry{reg("d/x", "x")}
			err := Extract(b.build(t, es), b.format, root, wantFor(es), DefaultLimits)
			if !errors.Is(err, fs.ErrExist) {
				t.Fatalf("err = %v, want fs.ErrExist", err)
			}
		})
	}
}
