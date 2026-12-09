// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestHelperAPIRefusesNonLocalPaths: the exported checks and removals refuse
// a package path that could leave the directory it is joined to, before
// touching anything (defence in depth: every caller validates first).
func TestHelperAPIRefusesNonLocalPaths(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "root")
	if err := os.MkdirAll(filepath.Join(base, "victim", "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(base, "victim", "pkg", "f")
	if err := os.WriteFile(keep, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	snap := []SnapshotEntry{{Path: "f", Type: EntryFile, Mode: 0o644, Size: 1, SHA256: "2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881"}}
	files := []RecordFile{{RelPath: "f", Size: 1, SHA256: snap[0].SHA256}}
	for _, rel := range []string{"", ".", "..", "../victim/pkg", "a/../../victim/pkg", "/abs", "a//b", "a/", `a\b`} {
		if err := CheckPackageDirs(dir, rel); !errors.Is(err, ErrInstalledUnexpectedFile) {
			t.Errorf("CheckPackageDirs(%q) = %v", rel, err)
		}
		if err := VerifyArchivePackage(dir, rel, files, nil); !errors.Is(err, ErrInstalledUnexpectedFile) {
			t.Errorf("VerifyArchivePackage(%q) = %v", rel, err)
		}
		if err := VerifySnapshotPackage(context.Background(), dir, rel, snap, nil); !errors.Is(err, ErrInstalledUnexpectedFile) {
			t.Errorf("VerifySnapshotPackage(%q) = %v", rel, err)
		}
		if err := RemoveArchivePackage(root, rel, files); !errors.Is(err, errBadPackagePath) {
			t.Errorf("RemoveArchivePackage(%q) = %v", rel, err)
		}
		if err := RemoveSnapshotPackage(root, rel, snap); !errors.Is(err, errBadPackagePath) {
			t.Errorf("RemoveSnapshotPackage(%q) = %v", rel, err)
		}
	}
	for _, abs := range []string{"rel/pkg", dir + "/../victim/pkg", dir + "/"} {
		if _, err := SealAndSnapshot(abs, nil, nil); !errors.Is(err, errBadPackagePath) {
			t.Errorf("SealAndSnapshot(%q) = %v", abs, err)
		}
	}
	if fi, err := os.Stat(keep); err != nil || fi.Mode().Perm()&0o200 == 0 {
		t.Fatal("a file outside the directory was removed or sealed")
	}
}
