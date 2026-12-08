// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build linux || darwin

package install

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestVerifyCacheMissesOnChangeTime: a file rewritten in place with the same
// size and its mtime restored keeps its inode, size and mtime -- but not its
// change time, which userland can not set on Unix. The hash cache keys on it,
// so the next verification re-hashes and refuses the rewritten file instead
// of answering from the cache.
func TestVerifyCacheMissesOnChangeTime(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writePackage(t, e.bins, "j1", time.Now())
	if err := l.Add(rec); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(rec.Path, "bin", "server")
	if inst, err := l.VerifyInstalledBinary(exe); !inst || err != nil {
		t.Fatalf("warm-up: %v %v", inst, err)
	}
	lib := filepath.Join(rec.Path, "lib.so")
	before, err := os.Stat(lib)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)  // a change time distinct from the cached one
	tampered := []byte("LIB-bytes-j1") // same length as "lib-bytes-j1"
	if len(tampered) != int(before.Size()) {
		t.Fatal("test bytes must keep the size")
	}
	f, err := os.OpenFile(lib, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(tampered, 0); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(lib, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(lib)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		t.Fatal("setup: the rewrite must keep inode, size and mtime")
	}
	if _, err := l.VerifyInstalledBinary(exe); !errors.Is(err, ErrInstalledFileChanged) {
		t.Fatalf("err = %v, want ErrInstalledFileChanged (the cache answered for a rewritten file)", err)
	}
}
