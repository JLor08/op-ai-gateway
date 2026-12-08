// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package pkgfmt

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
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
			if err := Extract(context.Background(), b.build(t, entries), b.format, root, wantFor(entries), DefaultLimits); err != nil {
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
				parent := t.TempDir()
				dir := filepath.Join(parent, "dst")
				if err := os.Mkdir(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				root, err := os.OpenRoot(dir)
				if err != nil {
					t.Fatal(err)
				}
				defer root.Close()
				err = Extract(context.Background(), b.build(t, c.entries), b.format, root, wantFor(c.entries), DefaultLimits)
				wantCode(t, err, c.code)

				// Inside dst only what the archive named before the refusal may
				// exist (a file, or an ancestor directory of one), and nothing
				// exists beside dst.
				allowed := map[string]int{}
				for _, e := range c.entries {
					for p := path.Clean(e.name); p != "." && p != "/"; p = path.Dir(p) {
						allowed[p] = max(allowed[p], len(e.body))
					}
				}
				walkErr := filepath.WalkDir(parent, func(p string, d fs.DirEntry, err error) error {
					if err != nil {
						return err
					}
					rel, _ := filepath.Rel(parent, p)
					rel = filepath.ToSlash(rel)
					switch {
					case rel == "." || rel == "dst":
					case !strings.HasPrefix(rel, "dst/"):
						t.Errorf("%q exists outside dst", rel)
					default:
						in := strings.TrimPrefix(rel, "dst/")
						maxLen, ok := allowed[in]
						if !ok {
							t.Errorf("unexpected %q inside dst", in)
						} else if info, _ := d.Info(); info != nil && !d.IsDir() && info.Size() > int64(maxLen) {
							t.Errorf("%q grew to %d bytes", in, info.Size())
						}
					}
					return nil
				})
				if walkErr != nil {
					t.Fatal(walkErr)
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
			err := Extract(context.Background(), b.build(t, entries), b.format, root, wantFor(entries), DefaultLimits)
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
				err := Extract(context.Background(), b.build(t, entries), b.format, root, want, DefaultLimits)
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
			err := Extract(context.Background(), b.build(t, entries), b.format, root, wantFor(entries), DefaultLimits)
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
			err := Extract(context.Background(), b.build(t, es), b.format, root, wantFor(es), DefaultLimits)
			if !errors.Is(err, fs.ErrExist) {
				t.Fatalf("err = %v, want fs.ErrExist", err)
			}
		})
	}
}

func TestExtractSizeCapNeverWritesPastLimit(t *testing.T) {
	entries := []fixtureEntry{reg("big", strings.Repeat("z", 100))}
	lim := Limits{MaxEntries: 10, MaxUnpackedBytes: 40}
	for _, b := range archiveBuilders {
		t.Run(b.format, func(t *testing.T) {
			root, dir := openRoot(t)
			err := Extract(context.Background(), b.build(t, entries), b.format, root, wantFor(entries), lim)
			wantCode(t, err, CodeTooLarge)
			if st, err := os.Stat(filepath.Join(dir, "big")); err == nil && st.Size() > lim.MaxUnpackedBytes {
				t.Fatalf("file is %d bytes, limit %d", st.Size(), lim.MaxUnpackedBytes)
			}
		})
	}
}

func TestExtractRefusesZipHeaderLyingAboutSize(t *testing.T) {
	root, dir := openRoot(t)
	lim := Limits{MaxEntries: 10, MaxUnpackedBytes: 64 << 10}
	err := Extract(context.Background(), lyingBombZip(t), FormatZip, root, []Entry{{Path: "bomb", Size: 1024}}, lim)
	wantCode(t, err, CodeTooLarge)
	if st, err := os.Stat(filepath.Join(dir, "bomb")); err == nil && st.Size() > lim.MaxUnpackedBytes {
		t.Fatalf("file is %d bytes, limit %d", st.Size(), lim.MaxUnpackedBytes)
	}
}

func TestExtractAcceptsZipEmptyDotRoot(t *testing.T) {
	file := bsdtarEntry(t, "./README.txt", 0o100644, []byte("hello\n"))
	p := filepath.Join(t.TempDir(), "a.zip")
	if err := os.WriteFile(p, rawZip([]rawEntry{bsdtarEntry(t, "./", 0o040755, nil), file}, false, false), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := Inspect(p, FormatZip, DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	root, dir := openRoot(t)
	if err := Extract(context.Background(), p, FormatZip, root, l.Entries, DefaultLimits); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "README.txt")); err != nil || string(got) != "hello\n" {
		t.Fatalf("README.txt = %q, %v", got, err)
	}
}

// afterNChecks is a context that reports cancellation from its n-th Err call
// on, which cancels an extraction deterministically in the middle.
type afterNChecks struct {
	context.Context
	n int
}

func (c *afterNChecks) Err() error {
	c.n--
	if c.n < 0 {
		return context.Canceled
	}
	return nil
}

func TestExtractCancellation(t *testing.T) {
	entries := []fixtureEntry{reg("a", "1"), reg("b", "2"), reg("c", "3"), reg("d", "4")}
	for _, b := range archiveBuilders {
		t.Run(b.format+"/before start", func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			root, dir := openRoot(t)
			err := Extract(ctx, b.build(t, entries), b.format, root, wantFor(entries), DefaultLimits)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v", err)
			}
			if got, _ := os.ReadDir(dir); len(got) != 0 {
				t.Errorf("wrote %d entries after cancellation", len(got))
			}
		})
		t.Run(b.format+"/mid extraction", func(t *testing.T) {
			ctx := &afterNChecks{Context: context.Background(), n: 4}
			root, dir := openRoot(t)
			err := Extract(ctx, b.build(t, entries), b.format, root, wantFor(entries), DefaultLimits)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
			got, _ := os.ReadDir(dir)
			if len(got) == 0 || len(got) >= len(entries) {
				t.Errorf("%d of %d entries written, want a partial extraction", len(got), len(entries))
			}
		})
	}
}
