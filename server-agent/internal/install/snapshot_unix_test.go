//go:build !windows

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func makeFIFO(t *testing.T, p string) {
	t.Helper()
	if err := syscall.Mkfifo(p, 0o644); err != nil {
		t.Skip("mkfifo unavailable:", err)
	}
}

func TestSnapshotFIFO(t *testing.T) {
	root := writeTree(t)
	t.Cleanup(func() { _ = Unseal(root) })
	must(t, Seal(root))
	snap, err := TakeSnapshot(root)
	must(t, err)
	must(t, Unseal(root))
	makeFIFO(t, filepath.Join(root, "lib", "pipe"))
	resealDirs(root)
	if got := reasonOf(VerifySnapshot(root, snap, newHashCache())); got != "unexpected file" {
		t.Fatalf("verify class = %q", got)
	}
	if _, err := TakeSnapshot(root); !errors.Is(err, ErrInstalledUnexpectedFile) {
		t.Fatalf("take: %v", err)
	}
}

func TestSealBlocksWrites(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses permission bits")
	}
	root := writeTree(t)
	t.Cleanup(func() { _ = Unseal(root) })
	must(t, Seal(root))
	if err := os.WriteFile(filepath.Join(root, "__pycache__", "x.pyc"), []byte("x"), 0o644); !errors.Is(err, syscall.EACCES) {
		t.Fatalf("create in sealed dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "lib", "a.txt"), []byte("x"), 0o644); !errors.Is(err, syscall.EACCES) {
		t.Fatalf("write sealed file: %v", err)
	}
	must(t, Unseal(root))
	if err := os.Remove(filepath.Join(root, "lib", "a.txt")); err != nil {
		t.Fatalf("remove after unseal: %v", err)
	}
}
