// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package resumable

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const mib = 1 << 20

func newRoot(t *testing.T) (*os.Root, string) {
	t.Helper()
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root, dir
}

func randBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestResumableResumeTruncatesToCheckpoint(t *testing.T) {
	root, dir := newRoot(t)
	data := randBytes(t, 4*mib)
	want := sha256.Sum256(data)

	f, err := OpenIn(root, "f.bin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(data[:2*mib]); err != nil {
		t.Fatal(err)
	}
	if err := f.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(data[2*mib : 3*mib]); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil { // no checkpoint: 1 MiB is past the state
		t.Fatal(err)
	}
	if st, _ := os.Stat(filepath.Join(dir, "f.bin")); st.Size() != 3*mib {
		t.Fatalf("precondition: size %d", st.Size())
	}

	f, err = OpenIn(root, "f.bin")
	if err != nil {
		t.Fatal(err)
	}
	if f.Offset() != 2*mib {
		t.Fatalf("Offset = %d, want %d", f.Offset(), 2*mib)
	}
	if _, err := f.Write(data[2*mib:]); err != nil {
		t.Fatal(err)
	}
	if got := f.Sum(); got != hex.EncodeToString(want[:]) {
		t.Fatalf("Sum = %s, want %x", got, want)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	onDisk, _ := os.ReadFile(filepath.Join(dir, "f.bin"))
	if !bytes.Equal(onDisk, data) {
		t.Fatal("file content differs from the one-pass data")
	}
}

func TestResumableStateWriteIsAtomic(t *testing.T) {
	root, dir := newRoot(t)
	// A crashed earlier checkpoint left a temp file behind.
	if err := os.WriteFile(filepath.Join(dir, ".f.bin.state.tmp123"), []byte("garbage{"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := OpenIn(root, "f.bin")
	if err != nil {
		t.Fatal(err)
	}
	if f.Offset() != 0 {
		t.Fatalf("Offset = %d", f.Offset())
	}
	if _, err := f.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := f.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	var tmps []string
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp") {
			tmps = append(tmps, e.Name())
		}
	}
	if len(tmps) != 0 {
		t.Fatalf("checkpoint left temp files: %v", tmps)
	}
	f, err = OpenIn(root, "f.bin")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if f.Offset() != 5 {
		t.Fatalf("Offset after reopen = %d, want 5", f.Offset())
	}
}

func TestResumableRejectsStateBeyondFile(t *testing.T) {
	root, dir := newRoot(t)
	f, err := OpenIn(root, "f.bin")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write(randBytes(t, 1000))
	if err := f.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	// The data file lost bytes behind the checkpoint's back.
	if err := os.Truncate(filepath.Join(dir, "f.bin"), 10); err != nil {
		t.Fatal(err)
	}
	f, err = OpenIn(root, "f.bin")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if f.Offset() != 0 {
		t.Fatalf("Offset = %d, want 0 (start over)", f.Offset())
	}
	if st, _ := os.Stat(filepath.Join(dir, "f.bin")); st.Size() != 0 {
		t.Fatalf("file not truncated, size %d", st.Size())
	}
	empty := sha256.Sum256(nil)
	if f.Sum() != hex.EncodeToString(empty[:]) {
		t.Fatal("digest not reset")
	}
}

func TestResumableCorruptStateStartsOver(t *testing.T) {
	root, dir := newRoot(t)
	if err := os.WriteFile(filepath.Join(dir, "f.bin"), []byte("stale bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "f.bin.state"), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := OpenIn(root, "f.bin")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if f.Offset() != 0 {
		t.Fatalf("Offset = %d", f.Offset())
	}
	if st, _ := os.Stat(filepath.Join(dir, "f.bin")); st.Size() != 0 {
		t.Fatalf("size %d, want 0", st.Size())
	}
}

func TestResumableRemoveIn(t *testing.T) {
	root, dir := newRoot(t)
	f, _ := OpenIn(root, "f.bin")
	_, _ = f.Write([]byte("x"))
	_ = f.Checkpoint()
	_ = f.Close()
	if err := RemoveIn(root, "f.bin"); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"f.bin", "f.bin.state"} {
		if _, err := os.Stat(filepath.Join(dir, n)); !os.IsNotExist(err) {
			t.Fatalf("%s still present: %v", n, err)
		}
	}
	if err := RemoveIn(root, "f.bin"); err != nil {
		t.Fatalf("removing absent files: %v", err)
	}
}

func TestResumableStaysInsideRoot(t *testing.T) {
	root, dir := newRoot(t)
	outside := filepath.Join(filepath.Dir(dir), "escape.bin")
	t.Cleanup(func() { _ = os.Remove(outside) })
	if f, err := OpenIn(root, "../escape.bin"); err == nil {
		_ = f.Close()
		t.Fatal("OpenIn accepted ..")
	}
	if _, err := os.Stat(outside); err == nil {
		t.Fatal("file created outside root")
	}
}

func TestResumableRejectsBadRel(t *testing.T) {
	root, dir := newRoot(t)
	for _, rel := range []string{"", `a\b.bin`, filepath.Join(dir, "abs.bin"), "/abs.bin"} {
		if f, err := OpenIn(root, rel); err == nil {
			_ = f.Close()
			t.Errorf("OpenIn(%q) succeeded", rel)
		}
		if err := RemoveIn(root, rel); err == nil && (rel == "" || strings.Contains(rel, `\`)) {
			t.Errorf("RemoveIn(%q) succeeded", rel)
		}
	}
}

func TestResumableSymlinkEscapeRefused(t *testing.T) {
	root, dir := newRoot(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	if f, err := OpenIn(root, "link/f.bin"); err == nil {
		_ = f.Close()
		t.Fatal("OpenIn followed a symlink out of the root")
	}
	if _, err := os.Stat(filepath.Join(outside, "f.bin")); err == nil {
		t.Fatal("file created outside root")
	}
}

func TestResumableRemoveSweepsTemps(t *testing.T) {
	root, dir := newRoot(t)
	tmp := filepath.Join(dir, ".f.bin.state.tmpabc")
	if err := os.WriteFile(tmp, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RemoveIn(root, "f.bin"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatalf("temp survived: %v", err)
	}
}

func TestResumableResetStartsOver(t *testing.T) {
	root, dir := newRoot(t)
	f, err := OpenIn(root, "f.bin")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte("old bytes"))
	if err := f.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	if err := f.Reset(); err != nil {
		t.Fatal(err)
	}
	if f.Offset() != 0 {
		t.Fatalf("Offset = %d", f.Offset())
	}
	_, _ = f.Write([]byte("new bytes, longer"))
	_ = f.Close() // no checkpoint after the reset: the reopen starts at 0
	f, err = OpenIn(root, "f.bin")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if f.Offset() != 0 {
		t.Fatalf("reopen Offset = %d, want 0", f.Offset())
	}
	if st, _ := os.Stat(filepath.Join(dir, "f.bin")); st.Size() != 0 {
		t.Fatalf("size %d", st.Size())
	}
	want := sha256.Sum256([]byte("x"))
	_, _ = f.Write([]byte("x"))
	if f.Sum() != hex.EncodeToString(want[:]) {
		t.Fatal("digest not reset")
	}
}
