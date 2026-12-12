// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirror

import (
	"context"
	"crypto/sha1" //nolint:gosec // git blob ids are SHA-1; this verifies a published id, not a security property of ours
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"op-ai-server-agent/internal/mirror/store"
	"strings"
)

// ErrUnverifiedMismatch: a stored unverified entry does not match the hash a
// checked request published for it; nothing is served.
var ErrUnverifiedMismatch = fmt.Errorf("mirror: stored unverified content does not match the published hash: %w", store.ErrIntegrity)

// Check is what an artifact is verified against: a SHA-256 of the body
// and/or the git blob id (SHA-1 over "blob <Size>\x00" plus the body) with
// the body's Size, which GitBlobSHA1 requires (>= 0). An empty Check is
// ErrIntegrityUnknown. MaxSize (> 0) bounds a fetched body: a longer one
// (by Content-Length or by the bytes that arrive) fails the download with
// ErrUpstream and nothing is stored; a stored entry is served whatever its
// size.
type Check struct {
	SHA256, GitBlobSHA1 string
	Size, MaxSize       int64
}

func (c Check) valid() bool {
	if (c.SHA256 == "" && c.GitBlobSHA1 == "") || c.MaxSize < 0 {
		return false
	}
	return c.GitBlobSHA1 == "" || c.Size >= 0
}

// verifyHeld checks the unverified entry e (open as b) against chk and marks
// it verified when they agree. The store clears the flag only while the entry
// still has the compared SHA-256, so a key recommitted meanwhile stays
// unverified (store.ErrNotFound then).
func (c *Cache) verifyHeld(ctx context.Context, b *store.Blob, e store.Entry, chk Check) error {
	if chk.SHA256 != "" {
		if !strings.EqualFold(chk.SHA256, e.SHA256) {
			return ErrUnverifiedMismatch
		}
	} else if err := matchGitBlob(ctx, b, e.Size, chk); err != nil {
		return err
	}
	return c.st.MarkVerified(e.Source, e.Key, e.SHA256)
}

// matchGitBlob hashes the stored blob b (size bytes) as a git blob and
// compares it with chk, then rewinds b. The hash stops when ctx ends.
func matchGitBlob(ctx context.Context, b *store.Blob, size int64, chk Check) error {
	if size != chk.Size {
		return ErrUnverifiedMismatch
	}
	h := newGitBlobHash(chk.Size)
	if _, err := io.Copy(h, &ctxReader{ctx: ctx, r: b}); err != nil {
		return err
	}
	if _, err := b.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), chk.GitBlobSHA1) {
		return ErrUnverifiedMismatch
	}
	return nil
}

// ctxReader fails a read once ctx has ended.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// newGitBlobHash returns a SHA-1 hasher primed with the git blob header of a
// size-byte body.
func newGitBlobHash(size int64) hash.Hash {
	h := sha1.New() //nolint:gosec // see the import
	_, _ = fmt.Fprintf(h, "blob %d\x00", size)
	return h
}

func isLowerHex(s string) bool {
	for i := range len(s) {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
