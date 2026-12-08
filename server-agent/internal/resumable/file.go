// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package resumable provides an append-only file whose SHA-256 survives a
// crash: a checkpoint persists the byte offset and the marshalled digest
// state, so a later OpenIn continues from there and the final hash equals a
// single pass over the whole file.
package resumable

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io/fs"
	"os"
	"path"
	"strings"
)

const stateSuffix = ".state"

// state is the persisted checkpoint. SHA256 is the base64 (encoding/json's
// []byte form) of the marshalled digest state.
type state struct {
	Offset int64  `json:"offset"`
	SHA256 []byte `json:"sha256"`
}

// File is an append-only data file with a checkpointed running SHA-256. It is
// not safe for concurrent use.
type File struct {
	root   *os.Root
	rel    string
	f      *os.File
	h      hash.Hash
	offset int64
}

// OpenIn opens or creates rel inside root. rel is slash-separated (a
// backslash is rejected on every platform) and must stay inside root; stale
// checkpoint temp files of rel are removed. When a valid checkpoint exists the
// data is truncated to the checkpointed offset and the digest restored; any
// other state (no checkpoint, unreadable or corrupt checkpoint, offset past
// the end of the file) starts over at offset 0 with the file truncated.
func OpenIn(root *os.Root, rel string) (*File, error) {
	if err := checkRel(rel); err != nil {
		return nil, err
	}
	sweepTemps(root, rel)
	f, err := root.OpenFile(rel, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	size, err := fileSize(f)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	h := sha256.New()
	var offset int64
	if st, ok := readState(root, rel+stateSuffix); ok && st.Offset >= 0 && st.Offset <= size {
		if u, isU := h.(encoding.BinaryUnmarshaler); isU && u.UnmarshalBinary(st.SHA256) == nil {
			offset = st.Offset
		} else {
			h = sha256.New()
		}
	}
	if err := f.Truncate(offset); err != nil {
		_ = f.Close()
		return nil, err
	}
	if _, err := f.Seek(offset, 0); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &File{root: root, rel: rel, f: f, h: h, offset: offset}, nil
}

func checkRel(rel string) error {
	if rel == "" || strings.Contains(rel, "\\") {
		return fmt.Errorf("resumable: invalid relative path %q (slash-separated, non-empty)", rel)
	}
	return nil
}

// sweepTemps removes leftover ".<name>.state.tmp*" files from crashed
// checkpoints. Best effort.
func sweepTemps(root *os.Root, rel string) {
	dir := path.Dir(rel)
	prefix := "." + path.Base(rel) + stateSuffix + ".tmp"
	d, err := root.Open(dir)
	if err != nil {
		return
	}
	names, _ := d.Readdirnames(-1)
	_ = d.Close()
	for _, n := range names {
		if strings.HasPrefix(n, prefix) {
			_ = root.Remove(path.Join(dir, n))
		}
	}
}

func fileSize(f *os.File) (int64, error) {
	fi, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

func readState(root *os.Root, rel string) (state, bool) {
	b, err := root.ReadFile(rel)
	if err != nil {
		return state{}, false
	}
	var st state
	if json.Unmarshal(b, &st) != nil {
		return state{}, false
	}
	return st, true
}

// Offset is the number of bytes written (and hashed) so far.
func (f *File) Offset() int64 { return f.offset }

// Write appends p, updating the digest with exactly the bytes written.
func (f *File) Write(p []byte) (int, error) {
	n, err := f.f.Write(p)
	f.h.Write(p[:n])
	f.offset += int64(n)
	return n, err
}

// Sum returns the hex SHA-256 of bytes 0..Offset.
func (f *File) Sum() string { return hex.EncodeToString(f.h.Sum(nil)) }

// Checkpoint fsyncs the data and then atomically replaces the state file
// (dot-temp file in the same directory, fsync, rename), so a crash leaves
// either the old or the new checkpoint, never a torn one.
func (f *File) Checkpoint() error {
	if err := f.f.Sync(); err != nil {
		return err
	}
	m, ok := f.h.(encoding.BinaryMarshaler)
	if !ok {
		return errors.New("resumable: digest does not support state marshalling")
	}
	digest, err := m.MarshalBinary()
	if err != nil {
		return err
	}
	b, err := json.Marshal(state{Offset: f.offset, SHA256: digest})
	if err != nil {
		return err
	}
	return writeAtomic(f.root, f.rel+stateSuffix, b)
}

func writeAtomic(root *os.Root, rel string, b []byte) (err error) {
	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmp := path.Join(path.Dir(rel), "."+path.Base(rel)+".tmp"+hex.EncodeToString(rnd[:]))
	t, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = root.Remove(tmp)
		}
	}()
	if _, err = t.Write(b); err == nil {
		err = t.Sync()
	}
	if cerr := t.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err = root.Rename(tmp, rel); err != nil {
		return fmt.Errorf("resumable: commit state: %w", err)
	}
	return nil
}

// Reset starts the file over: it truncates the data to 0, resets the digest
// and checkpoints offset 0, so a crash afterwards never pairs an older
// checkpoint with the new bytes.
func (f *File) Reset() error {
	if err := f.f.Truncate(0); err != nil {
		return err
	}
	if _, err := f.f.Seek(0, 0); err != nil {
		return err
	}
	f.h, f.offset = sha256.New(), 0
	return f.Checkpoint()
}

// Close closes the data file. It does not checkpoint.
func (f *File) Close() error { return f.f.Close() }

// RemoveIn deletes the data file, its state file and stale checkpoint temp
// files; absent files are not an error. rel follows the OpenIn contract.
func RemoveIn(root *os.Root, rel string) error {
	if err := checkRel(rel); err != nil {
		return err
	}
	sweepTemps(root, rel)
	var first error
	for _, n := range []string{rel, rel + stateSuffix} {
		if err := root.Remove(n); err != nil && !errors.Is(err, fs.ErrNotExist) && first == nil {
			first = err
		}
	}
	return first
}
