// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package pkgfmt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"runtime"
)

// Extract writes the archive's directories and files below dst. It runs the
// very walk Inspect runs, so every refusal rule holds while writing, and it
// additionally requires that the archive's entries are exactly want: the same
// paths, kinds and executable bits, and for every file the same size and
// SHA-256. A difference is archive.listing_mismatch.
//
// Everything goes through the os.Root, which refuses to leave it, and nothing
// is followed: a path that already exists below dst (a link planted there
// included) is an error, files are created with O_EXCL, and links are never
// created. Unix permission bits are kept for the owner-execute bit only: an
// executable entry is written 0755, every other file 0644, directories 0755.
// ctx is checked before every entry and while file data is copied; a
// cancelled extraction returns ctx.Err(). On any error files written so far
// stay; the caller owns the cleanup of dst. No file grows past
// lim.MaxUnpackedBytes.
func Extract(ctx context.Context, archivePath, format string, dst *os.Root, want []Entry, lim Limits) error {
	if format != FormatZip && format != FormatTarGz {
		return archiveErr(CodeFormat, "", fmt.Sprintf("unsupported archive format %q", format))
	}
	f, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("pkgfmt: open archive: %w", stripPath(err))
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return fmt.Errorf("pkgfmt: stat archive: %w", stripPath(err))
	}
	in := newInspector(format, lim)
	in.ctx = ctx
	in.ex = &extractor{
		dst:  dst,
		want: make(map[string]Entry, len(want)),
		seen: map[string]struct{}{},
		made: map[string]struct{}{},
	}
	for _, e := range want {
		in.ex.want[e.Path] = e
	}
	if format == FormatZip {
		err = in.zip(f, st.Size())
	} else {
		err = in.tarGz(io.NewSectionReader(f, 0, st.Size()))
	}
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		return err
	}
	return in.ex.finish()
}

type extractor struct {
	dst  *os.Root
	want map[string]Entry
	seen map[string]struct{} // paths of entries written
	made map[string]struct{} // directories this extraction created
}

func mismatch(p, why string) error { return archiveErr(CodeListingMismatch, p, why) }

// expect looks p up in the wanted listing and notes it as seen.
func (x *extractor) expect(p string, dir bool) (Entry, error) {
	w, ok := x.want[p]
	if !ok {
		return Entry{}, mismatch(p, "entry is not in the expected listing")
	}
	if w.Dir != dir {
		return Entry{}, mismatch(p, "entry kind differs from the expected listing")
	}
	x.seen[p] = struct{}{}
	return w, nil
}

// ensureDir creates p and its parents, each as a new directory.
func (x *extractor) ensureDir(p string) error {
	if p == "." || p == "" {
		return nil
	}
	if _, ok := x.made[p]; ok {
		return nil
	}
	if err := x.ensureDir(path.Dir(p)); err != nil {
		return err
	}
	if _, err := x.dst.Lstat(p); err == nil {
		return fmt.Errorf("pkgfmt: extract: path already exists: %w", fs.ErrExist)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("pkgfmt: extract: %w", stripPath(err))
	}
	if err := x.dst.Mkdir(p, 0o755); err != nil {
		return fmt.Errorf("pkgfmt: extract: create directory: %w", stripPath(err))
	}
	// The process umask may have narrowed the mode.
	if runtime.GOOS != "windows" {
		if err := x.dst.Chmod(p, 0o755); err != nil {
			return fmt.Errorf("pkgfmt: extract: set directory mode: %w", stripPath(err))
		}
	}
	x.made[p] = struct{}{}
	return nil
}

func (x *extractor) dir(p string) error {
	if _, err := x.expect(p, true); err != nil {
		return err
	}
	return x.ensureDir(p)
}

func (x *extractor) create(p string, exec bool) (*os.File, error) {
	w, err := x.expect(p, false)
	if err != nil {
		return nil, err
	}
	if w.Executable != exec {
		return nil, mismatch(p, "executable bit differs from the expected listing")
	}
	if err := x.ensureDir(path.Dir(p)); err != nil {
		return nil, err
	}
	mode := os.FileMode(0o644)
	if exec {
		mode = 0o755
	}
	f, err := x.dst.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return nil, fmt.Errorf("pkgfmt: extract: create file: %w", stripPath(err))
	}
	// The process umask may have narrowed the mode.
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("pkgfmt: extract: set mode: %w", stripPath(err))
	}
	return f, nil
}

// verify compares a written file with its expected entry.
func (x *extractor) verify(e Entry) error {
	w := x.want[e.Path]
	if e.Size != w.Size || e.SHA256 != w.SHA256 {
		return mismatch(e.Path, "content differs from the expected listing")
	}
	return nil
}

// finish requires every expected entry to have been written.
func (x *extractor) finish() error {
	if len(x.seen) != len(x.want) {
		for p := range x.want {
			if _, ok := x.seen[p]; !ok {
				return mismatch(p, "expected entry is missing from the archive")
			}
		}
	}
	return nil
}

// sinkWriter records the first write error so a failing disk is not reported
// as a corrupt archive.
type sinkWriter struct {
	w   io.Writer
	err error
}

func (s *sinkWriter) Write(p []byte) (int, error) {
	if s.err != nil {
		return 0, s.err
	}
	n, err := s.w.Write(p)
	s.err = err
	return n, err
}

// capWriter writes at most left bytes and silently drops the rest.
type capWriter struct {
	w    io.Writer
	left int64
}

func (c *capWriter) Write(p []byte) (int, error) {
	if c.left < 0 {
		c.left = 0
	}
	n := int64(len(p))
	if n > c.left {
		n = c.left
	}
	c.left -= n
	if n > 0 {
		if _, err := c.w.Write(p[:n]); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// ctxReader fails reads once the context is done.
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
