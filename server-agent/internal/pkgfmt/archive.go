// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package pkgfmt

import (
	"archive/tar"
	"archive/zip"
	"compress/flate"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Limits bound what an archive may contain.
type Limits struct {
	MaxEntries       int
	MaxUnpackedBytes int64
}

// DefaultLimits are 10 000 entries and 32 GiB uncompressed.
var DefaultLimits = Limits{MaxEntries: 10000, MaxUnpackedBytes: 32 << 30}

// Entry is one accepted archive entry. Path is slash-separated and cleaned.
type Entry struct {
	Path       string `json:"path"`
	Size       int64  `json:"size"`
	CRC32      uint32 `json:"crc32,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
	Executable bool   `json:"executable,omitempty"`
	Dir        bool   `json:"dir,omitempty"`
}

// Listing is the result of a successful inspection.
type Listing struct {
	Format        string
	Entries       []Entry
	UnpackedBytes int64
}

// Archive error codes.
const (
	CodeFormat         = "archive.format"
	CodeCorrupt        = "archive.corrupt"
	CodeSymlink        = "archive.symlink"
	CodeSpecialFile    = "archive.special_file"
	CodeUnsafePath     = "archive.unsafe_path"
	CodeDuplicate      = "archive.duplicate"
	CodeTooManyEntries = "archive.too_many_entries"
	CodeTooLarge       = "archive.too_large"
)

// ArchiveError is the refusal of an archive. Its message never contains the
// archive's filesystem path; an entry name may appear.
type ArchiveError struct {
	Code   string
	Entry  string
	Detail string
}

func (e *ArchiveError) Error() string {
	msg := e.Code
	if e.Entry != "" {
		msg += fmt.Sprintf(": entry %q", e.Entry)
	}
	if e.Detail != "" {
		msg += ": " + e.Detail
	}
	return msg
}

func archiveErr(code, entry, detail string) error {
	return &ArchiveError{Code: code, Entry: entry, Detail: detail}
}

// Inspect reads the archive at path completely, validates every entry and
// returns its listing. Every file is streamed through a size-capped reader
// that computes its SHA-256 and CRC-32; sizes in headers are never trusted.
func Inspect(archivePath, format string, lim Limits) (Listing, error) {
	if format != FormatZip && format != FormatTarGz {
		return Listing{}, archiveErr(CodeFormat, "", "unsupported archive format "+fmt.Sprintf("%q", format))
	}
	f, err := os.Open(archivePath)
	if err != nil {
		return Listing{}, fmt.Errorf("pkgfmt: open archive: %w", stripPath(err))
	}
	defer f.Close()

	in := newInspector(format, lim)
	if format == FormatZip {
		st, err := f.Stat()
		if err != nil {
			return Listing{}, fmt.Errorf("pkgfmt: stat archive: %w", stripPath(err))
		}
		err = in.zip(f, st.Size())
		return in.result(err)
	}
	return in.result(in.tarGz(f))
}

func stripPath(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

type inspector struct {
	lim     Limits
	listing Listing
	files   map[string]struct{} // lower-cased cleaned paths of files
	dirs    map[string]string   // lower-cased -> exact cleaned path of directories
}

func newInspector(format string, lim Limits) *inspector {
	return &inspector{
		lim:     lim,
		listing: Listing{Format: format},
		files:   map[string]struct{}{},
		dirs:    map[string]string{},
	}
}

func (in *inspector) result(err error) (Listing, error) {
	if err != nil {
		return Listing{}, err
	}
	return in.listing, nil
}

// cleanName validates a raw archive entry name and returns the cleaned,
// slash-separated path. The empty string with a nil error means the entry
// names the archive root ("./") and is skipped. The checks are independent of
// the host OS: filepath.IsLocal("C:\\x") is true on Linux and macOS, so
// backslashes and drive prefixes are refused explicitly.
func cleanName(raw string) (string, error) {
	bad := func(why string) (string, error) { return "", archiveErr(CodeUnsafePath, raw, why) }
	if raw == "" {
		return bad("empty name")
	}
	if strings.ContainsAny(raw, "\\\x00") {
		return bad("backslash or NUL in name")
	}
	if len(raw) >= 2 && raw[1] == ':' && (raw[0]|0x20 >= 'a' && raw[0]|0x20 <= 'z') {
		return bad("drive prefix")
	}
	if strings.HasPrefix(raw, "/") {
		return bad("absolute path")
	}
	trimmed := strings.TrimSuffix(raw, "/")
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == ".." {
			return bad("parent directory element")
		}
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." {
		return "", nil
	}
	if !filepath.IsLocal(filepath.FromSlash(cleaned)) {
		return bad("not a local path")
	}
	return cleaned, nil
}

func (in *inspector) begin() error {
	if len(in.listing.Entries) >= in.lim.MaxEntries {
		return archiveErr(CodeTooManyEntries, "", fmt.Sprintf("more than %d entries", in.lim.MaxEntries))
	}
	return nil
}

func (in *inspector) addDir(p string) error {
	low := strings.ToLower(p)
	if orig, ok := in.dirs[low]; ok {
		if orig != p {
			return archiveErr(CodeDuplicate, p, "directory differs only in case from "+fmt.Sprintf("%q", orig))
		}
		return nil
	}
	if _, ok := in.files[low]; ok {
		return archiveErr(CodeDuplicate, p, "directory conflicts with a file")
	}
	in.dirs[low] = p
	return nil
}

func (in *inspector) addParents(p string) error {
	for i := 0; i < len(p); i++ {
		if p[i] == '/' {
			if err := in.addDir(p[:i]); err != nil {
				return err
			}
		}
	}
	return nil
}

func (in *inspector) addDirEntry(p string) error {
	if err := in.addParents(p); err != nil {
		return err
	}
	if err := in.addDir(p); err != nil {
		return err
	}
	in.listing.Entries = append(in.listing.Entries, Entry{Path: p, Dir: true})
	return nil
}

func (in *inspector) addFileEntry(p string, exec bool, r io.Reader) error {
	low := strings.ToLower(p)
	if _, ok := in.files[low]; ok {
		return archiveErr(CodeDuplicate, p, "duplicate file")
	}
	if _, ok := in.dirs[low]; ok {
		return archiveErr(CodeDuplicate, p, "file conflicts with a directory")
	}
	if err := in.addParents(p); err != nil {
		return err
	}
	in.files[low] = struct{}{}

	remaining := in.lim.MaxUnpackedBytes - in.listing.UnpackedBytes
	sha, crc := sha256.New(), crc32.NewIEEE()
	n, err := copyCapped(io.MultiWriter(sha, crc), r, remaining)
	if err != nil {
		var ae *ArchiveError
		if errors.As(err, &ae) {
			ae.Entry = p
			return ae
		}
		return archiveErr(CodeCorrupt, p, "cannot read entry data")
	}
	in.listing.UnpackedBytes += n
	in.listing.Entries = append(in.listing.Entries, Entry{
		Path: p, Size: n, CRC32: crc.Sum32(), SHA256: hex.EncodeToString(sha.Sum(nil)), Executable: exec,
	})
	return nil
}

// copyCapped copies at most limit bytes. Reading even one byte more is
// archive.too_large, so a header that lies about the size cannot extract more
// than the limit. limit is the smaller of the per-entry cap and what is left
// of the running total, which are the same budget (MaxUnpackedBytes).
func copyCapped(dst io.Writer, src io.Reader, limit int64) (int64, error) {
	if limit < 0 {
		limit = 0
	}
	n, err := io.Copy(dst, io.LimitReader(src, limit+1))
	if err != nil {
		return n, err
	}
	if n > limit {
		return n, archiveErr(CodeTooLarge, "", "unpacked size exceeds the limit")
	}
	return n, nil
}

func (in *inspector) zip(r io.ReaderAt, size int64) error {
	zr, err := zip.NewReader(r, size)
	if err != nil && !errors.Is(err, zip.ErrInsecurePath) {
		return archiveErr(CodeCorrupt, "", "not a readable zip archive")
	}
	if len(zr.File) > in.lim.MaxEntries {
		return archiveErr(CodeTooManyEntries, "", fmt.Sprintf("more than %d entries", in.lim.MaxEntries))
	}
	for _, zf := range zr.File {
		if err := in.begin(); err != nil {
			return err
		}
		mode := zf.Mode()
		switch {
		case mode&fs.ModeSymlink != 0:
			return archiveErr(CodeSymlink, zf.Name, "symbolic link")
		case mode&fs.ModeType&^fs.ModeDir != 0:
			return archiveErr(CodeSpecialFile, zf.Name, "not a regular file or directory")
		}
		name, err := cleanName(zf.Name)
		if err != nil {
			return err
		}
		isDir := mode.IsDir() || strings.HasSuffix(zf.Name, "/")
		if name == "" {
			continue
		}
		if isDir {
			if err := in.addDirEntry(name); err != nil {
				return err
			}
			continue
		}
		rc, err := openZipRaw(zf)
		if err != nil {
			return archiveErr(CodeCorrupt, name, err.Error())
		}
		err = in.addFileEntry(name, mode&0o100 != 0, rc)
		_ = rc.Close()
		if err != nil {
			return err
		}
		got := in.listing.Entries[len(in.listing.Entries)-1]
		if got.CRC32 != zf.CRC32 || uint64(got.Size) != zf.UncompressedSize64 {
			return archiveErr(CodeCorrupt, name, "entry data does not match its header")
		}
	}
	return nil
}

// openZipRaw opens an entry through its raw compressed bytes and inflates it
// here, so the size cap in addFileEntry, not the (attacker-controlled) header
// or the zip package's own accounting, decides how much is read.
func openZipRaw(zf *zip.File) (io.ReadCloser, error) {
	if zf.Flags&0x1 != 0 {
		return nil, errors.New("encrypted entries are not supported")
	}
	raw, err := zf.OpenRaw()
	if err != nil {
		return nil, errors.New("cannot open entry")
	}
	switch zf.Method {
	case zip.Store:
		return io.NopCloser(raw), nil
	case zip.Deflate:
		return flate.NewReader(raw), nil
	}
	return nil, errors.New("unsupported compression method")
}

func (in *inspector) tarGz(r io.Reader) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return archiveErr(CodeCorrupt, "", "not a readable gzip stream")
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil && !errors.Is(err, tar.ErrInsecurePath) {
			return archiveErr(CodeCorrupt, "", "not a readable tar stream")
		}
		if err := in.begin(); err != nil {
			return err
		}
		switch hdr.Typeflag {
		case tar.TypeReg, tar.TypeDir: // the reader maps the legacy TypeRegA (NUL) flag to TypeReg
		case tar.TypeSymlink:
			return archiveErr(CodeSymlink, hdr.Name, "symbolic link")
		case tar.TypeXGlobalHeader:
			continue // pax metadata, not an entry
		default:
			return archiveErr(CodeSpecialFile, hdr.Name, fmt.Sprintf("entry type %q is not allowed", string(hdr.Typeflag)))
		}
		name, err := cleanName(hdr.Name)
		if err != nil {
			return err
		}
		if name == "" {
			continue
		}
		if hdr.Typeflag == tar.TypeDir {
			if err := in.addDirEntry(name); err != nil {
				return err
			}
			continue
		}
		if err := in.addFileEntry(name, hdr.Mode&0o100 != 0, tr); err != nil {
			return err
		}
	}
}
