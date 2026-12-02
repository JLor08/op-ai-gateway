// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package fsx

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestWritePrivateIsAtomicAndMode0600(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX modes")
	}
	dir := filepath.Join(t.TempDir(), "a", "b")
	p := filepath.Join(dir, "f.json")
	if err := WritePrivate(p, []byte("x")); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(p)
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}
	ds, _ := os.Stat(dir)
	if ds.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v", ds.Mode())
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("temp file left behind: %v", entries)
	}
}

func TestWritePrivateReplacesExistingFileAndTightensMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX modes")
	}
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WritePrivate(p, []byte("new")); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(p)
	st, _ := os.Stat(p)
	if string(got) != "new" || st.Mode().Perm() != 0o600 {
		t.Fatalf("got %q mode %v", got, st.Mode())
	}
}

func TestSnapshotCheckDetectsExistenceAndByteChanges(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	s, err := Read(p)
	if err != nil || s.Exists {
		t.Fatalf("%v %v", s, err)
	}
	if err := s.Check(); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(p, []byte("a"), 0o600)
	if err := s.Check(); !errors.Is(err, ErrConcurrentEdit) {
		t.Fatalf("existence: %v", err)
	}
	s, _ = Read(p)
	if !s.Exists || !bytes.Equal(s.Data, []byte("a")) {
		t.Fatalf("%v", s)
	}
	_ = os.WriteFile(p, []byte("b"), 0o600)
	if err := s.Check(); !errors.Is(err, ErrConcurrentEdit) {
		t.Fatalf("bytes: %v", err)
	}
	_ = os.Remove(p)
	if err := s.Check(); !errors.Is(err, ErrConcurrentEdit) {
		t.Fatalf("removed: %v", err)
	}
}
