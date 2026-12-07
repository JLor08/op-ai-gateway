// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package pkgfmt

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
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

const (
	maxNameLen       = 4096
	maxNameSegments  = 64
	maxErrEntryLen   = 200
	maxTrailingBytes = 1 << 20 // zero padding allowed after the tar end marker
)

// ArchiveError is the refusal of an archive. Its message never contains the
// archive's filesystem path; an entry name may appear (truncated).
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
	if len(entry) > maxErrEntryLen {
		entry = entry[:maxErrEntryLen] + "..."
	}
	return &ArchiveError{Code: code, Entry: entry, Detail: detail}
}

// Inspect reads the archive at path completely, validates every entry and
// returns its listing. Every file is streamed through a size-capped reader
// that computes its SHA-256 and CRC-32; sizes in headers are never trusted.
// The verdict does not depend on the host OS.
func Inspect(archivePath, format string, lim Limits) (Listing, error) {
	if format != FormatZip && format != FormatTarGz {
		return Listing{}, archiveErr(CodeFormat, "", fmt.Sprintf("unsupported archive format %q", format))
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
		return in.result(in.zip(f, st.Size()))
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
	seen    int                 // every header seen, including skipped ones
	files   map[string]struct{} // lower-cased cleaned paths of files
	dirs    map[string]string   // lower-cased -> exact cleaned path of directories
	listed  map[string]struct{} // exact paths of directories already in the listing
}

func newInspector(format string, lim Limits) *inspector {
	return &inspector{
		lim:     lim,
		listing: Listing{Format: format},
		files:   map[string]struct{}{},
		dirs:    map[string]string{},
		listed:  map[string]struct{}{},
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
// names the archive root ("./") and is skipped. Names must be printable ASCII
// (so lower-casing is exact for duplicate detection) and are checked against
// Windows rules on every host OS.
func cleanName(raw string) (string, error) {
	bad := func(why string) (string, error) { return "", archiveErr(CodeUnsafePath, raw, why) }
	if raw == "" {
		return bad("empty name")
	}
	if len(raw) > maxNameLen {
		return bad("name too long")
	}
	for i := 0; i < len(raw); i++ {
		if c := raw[i]; c < 0x20 || c == 0x7f || c >= 0x80 {
			return bad("name is not printable ASCII")
		}
	}
	if strings.ContainsAny(raw, `\:`) {
		return bad("backslash or colon in name")
	}
	if strings.HasPrefix(raw, "/") {
		return bad("absolute path")
	}
	trimmed := strings.TrimSuffix(raw, "/")
	segs := strings.Split(trimmed, "/")
	if len(segs) > maxNameSegments {
		return bad("path too deep")
	}
	for _, seg := range segs {
		if seg == ".." {
			return bad("parent directory element")
		}
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." {
		return "", nil
	}
	for _, seg := range strings.Split(cleaned, "/") {
		if strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ") {
			return bad("segment ends with a dot or space")
		}
		base, _, _ := strings.Cut(seg, ".")
		if reservedDeviceName(strings.ToUpper(base)) {
			return bad("reserved device name")
		}
	}
	return cleaned, nil
}

func (in *inspector) begin() error {
	if in.seen >= in.lim.MaxEntries {
		return archiveErr(CodeTooManyEntries, "", fmt.Sprintf("more than %d entries", in.lim.MaxEntries))
	}
	in.seen++
	return nil
}

func (in *inspector) addDir(p, low string) error {
	if orig, ok := in.dirs[low]; ok {
		if orig != p {
			return archiveErr(CodeDuplicate, p, fmt.Sprintf("directory differs only in case from %q", orig))
		}
		return nil
	}
	if _, ok := in.files[low]; ok {
		return archiveErr(CodeDuplicate, p, "directory conflicts with a file")
	}
	in.dirs[low] = p
	return nil
}

func (in *inspector) addParents(p, low string) error {
	for i := 0; i < len(p); i++ {
		if p[i] == '/' {
			if err := in.addDir(p[:i], low[:i]); err != nil {
				return err
			}
		}
	}
	return nil
}

func (in *inspector) addDirEntry(p string) error {
	low := strings.ToLower(p)
	if err := in.addParents(p, low); err != nil {
		return err
	}
	if err := in.addDir(p, low); err != nil {
		return err
	}
	if _, ok := in.listed[p]; ok {
		return nil
	}
	in.listed[p] = struct{}{}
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
	if err := in.addParents(p, low); err != nil {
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
	probe := limit
	if limit < math.MaxInt64 {
		probe = limit + 1
	}
	n, err := io.Copy(dst, io.LimitReader(src, probe))
	if err != nil {
		return n, err
	}
	if n > limit {
		return n, archiveErr(CodeTooLarge, "", "unpacked size exceeds the limit")
	}
	return n, nil
}

// ---- zip ----

func (in *inspector) zip(r io.ReaderAt, size int64) error {
	zr, err := zip.NewReader(r, size)
	if err != nil && !errors.Is(err, zip.ErrInsecurePath) {
		return archiveErr(CodeCorrupt, "", "not a readable zip archive")
	}
	if len(zr.File) > in.lim.MaxEntries {
		return archiveErr(CodeTooManyEntries, "", fmt.Sprintf("more than %d entries", in.lim.MaxEntries))
	}
	central, err := readCentralDir(r, size, len(zr.File))
	if err != nil || len(central) != len(zr.File) {
		return archiveErr(CodeCorrupt, "", "unreadable zip central directory")
	}
	for i, zf := range zr.File {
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
		if err := checkLocalHeader(r, central[i], zf); err != nil {
			return err
		}
		if isDir {
			if zf.UncompressedSize64 != 0 || zf.CompressedSize64 != 0 {
				return archiveErr(CodeCorrupt, name, "directory entry carries data")
			}
			if err := in.addDirEntry(name); err != nil {
				return err
			}
			continue
		}
		rc, err := openZipRaw(zf)
		if err != nil {
			return archiveErr(CodeFormat, name, err.Error())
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
	if zf.Method != zip.Store && zf.Method != zip.Deflate {
		return nil, errors.New("unsupported compression method")
	}
	raw, err := zf.OpenRaw()
	if err != nil {
		return nil, errors.New("cannot open entry")
	}
	if zf.Method == zip.Store {
		return io.NopCloser(raw), nil
	}
	return flate.NewReader(raw), nil
}

// centralRecord is what the zip central directory says about one entry.
type centralRecord struct {
	name        string
	flags       uint16
	method      uint16
	localOffset uint64
}

const (
	sigEOCD       = 0x06054b50
	sigEOCD64     = 0x06064b50
	sigLoc64      = 0x07064b50
	sigCentral    = 0x02014b50
	sigLocal      = 0x04034b50
	flagDataDescr = 0x8
)

// readCentralDir parses the central directory itself (archive/zip does not
// export the local header offsets) so each local header can be cross-checked.
func readCentralDir(r io.ReaderAt, size int64, want int) ([]centralRecord, error) {
	tailLen := min(size, 65535+22+20)
	tail := make([]byte, tailLen)
	if _, err := r.ReadAt(tail, size-tailLen); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	pos := -1
	for i := len(tail) - 22; i >= 0; i-- {
		if binary.LittleEndian.Uint32(tail[i:]) == sigEOCD {
			pos = i
			break
		}
	}
	if pos < 0 {
		return nil, errors.New("no end of central directory")
	}
	e := tail[pos:]
	count := uint64(binary.LittleEndian.Uint16(e[10:]))
	cdSize := uint64(binary.LittleEndian.Uint32(e[12:]))
	cdOff := uint64(binary.LittleEndian.Uint32(e[16:]))
	if count == 0xFFFF || cdSize == 0xFFFFFFFF || cdOff == 0xFFFFFFFF {
		if pos < 20 || binary.LittleEndian.Uint32(tail[pos-20:]) != sigLoc64 {
			return nil, errors.New("missing zip64 locator")
		}
		off64 := binary.LittleEndian.Uint64(tail[pos-20+8:])
		var z [56]byte
		if _, err := r.ReadAt(z[:], int64(off64)); err != nil {
			return nil, err
		}
		if binary.LittleEndian.Uint32(z[:]) != sigEOCD64 {
			return nil, errors.New("bad zip64 end record")
		}
		count = binary.LittleEndian.Uint64(z[32:])
		cdSize = binary.LittleEndian.Uint64(z[40:])
		cdOff = binary.LittleEndian.Uint64(z[48:])
	}
	if count != uint64(want) || cdOff > uint64(size) || cdSize > uint64(size)-cdOff {
		return nil, errors.New("inconsistent central directory")
	}
	br := bufio.NewReader(io.NewSectionReader(r, int64(cdOff), int64(cdSize)))
	out := make([]centralRecord, 0, want)
	for range count {
		var h [46]byte
		if _, err := io.ReadFull(br, h[:]); err != nil || binary.LittleEndian.Uint32(h[:]) != sigCentral {
			return nil, errors.New("bad central record")
		}
		nameLen := int(binary.LittleEndian.Uint16(h[28:]))
		extraLen := int(binary.LittleEndian.Uint16(h[30:]))
		commentLen := int(binary.LittleEndian.Uint16(h[32:]))
		buf := make([]byte, nameLen+extraLen+commentLen)
		if _, err := io.ReadFull(br, buf); err != nil {
			return nil, err
		}
		rec := centralRecord{
			name:        string(buf[:nameLen]),
			flags:       binary.LittleEndian.Uint16(h[8:]),
			method:      binary.LittleEndian.Uint16(h[10:]),
			localOffset: uint64(binary.LittleEndian.Uint32(h[42:])),
		}
		if rec.localOffset == 0xFFFFFFFF {
			off, ok := zip64LocalOffset(buf[nameLen:nameLen+extraLen],
				binary.LittleEndian.Uint32(h[24:]) == 0xFFFFFFFF, binary.LittleEndian.Uint32(h[20:]) == 0xFFFFFFFF)
			if !ok {
				return nil, errors.New("bad zip64 extra")
			}
			rec.localOffset = off
		}
		out = append(out, rec)
	}
	return out, nil
}

// zip64LocalOffset extracts the local header offset from a zip64 extra field.
func zip64LocalOffset(extra []byte, usize, csize bool) (uint64, bool) {
	for len(extra) >= 4 {
		id, n := binary.LittleEndian.Uint16(extra), int(binary.LittleEndian.Uint16(extra[2:]))
		extra = extra[4:]
		if n > len(extra) {
			return 0, false
		}
		if id == 1 {
			d := extra[:n]
			if usize {
				if len(d) < 8 {
					return 0, false
				}
				d = d[8:]
			}
			if csize {
				if len(d) < 8 {
					return 0, false
				}
				d = d[8:]
			}
			if len(d) < 8 {
				return 0, false
			}
			return binary.LittleEndian.Uint64(d), true
		}
		extra = extra[n:]
	}
	return 0, false
}

// checkLocalHeader requires the local file header to agree with the central
// directory on name, method and flags (data-descriptor bit aside).
func checkLocalHeader(r io.ReaderAt, c centralRecord, zf *zip.File) error {
	mismatch := func() error {
		return archiveErr(CodeCorrupt, zf.Name, "local header does not match the central directory")
	}
	if c.name != zf.Name {
		return mismatch()
	}
	var h [30]byte
	if c.localOffset > math.MaxInt64 {
		return mismatch()
	}
	if _, err := r.ReadAt(h[:], int64(c.localOffset)); err != nil || binary.LittleEndian.Uint32(h[:]) != sigLocal {
		return mismatch()
	}
	nameLen := int(binary.LittleEndian.Uint16(h[26:]))
	if nameLen != len(c.name) ||
		binary.LittleEndian.Uint16(h[8:]) != c.method ||
		binary.LittleEndian.Uint16(h[6:])&^flagDataDescr != c.flags&^flagDataDescr {
		return mismatch()
	}
	name := make([]byte, nameLen)
	if _, err := r.ReadAt(name, int64(c.localOffset)+30); err != nil || string(name) != c.name {
		return mismatch()
	}
	return nil
}

// ---- tar.gz ----

func (in *inspector) tarGz(r io.Reader) error {
	// A bufio.Reader is an io.ByteReader, so gzip does not read ahead of its
	// member and the end of the file can be checked afterwards.
	br := bufio.NewReader(r)
	gz, err := gzip.NewReader(br)
	if err != nil {
		return archiveErr(CodeCorrupt, "", "not a readable gzip stream")
	}
	defer gz.Close()
	gz.Multistream(false)
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil && !errors.Is(err, tar.ErrInsecurePath) {
			return archiveErr(CodeCorrupt, "", "not a readable tar stream")
		}
		if err := in.tarEntry(tr, hdr); err != nil {
			return err
		}
	}
	return finishGzip(gz, br)
}

// finishGzip requires that nothing but zero padding follows the tar end
// marker, that the gzip trailer (CRC, ISIZE) verifies and that the file ends
// with that single gzip member.
func finishGzip(gz *gzip.Reader, br *bufio.Reader) error {
	corrupt := func(why string) error { return archiveErr(CodeCorrupt, "", why) }
	rest, err := io.ReadAll(io.LimitReader(gz, maxTrailingBytes+1))
	if err != nil {
		return corrupt("gzip stream is damaged or truncated")
	}
	if len(rest) > maxTrailingBytes {
		return corrupt("too much data after the tar end marker")
	}
	if len(bytes.Trim(rest, "\x00")) != 0 {
		return corrupt("data after the tar end marker")
	}
	if _, err := gz.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		return corrupt("gzip stream is damaged or truncated")
	}
	if _, err := br.Peek(1); !errors.Is(err, io.EOF) {
		return corrupt("data after the gzip stream")
	}
	return nil
}

func (in *inspector) tarEntry(tr *tar.Reader, hdr *tar.Header) error {
	if err := in.begin(); err != nil {
		return err
	}
	for k := range hdr.PAXRecords {
		if strings.HasPrefix(k, "GNU.sparse.") {
			return archiveErr(CodeSpecialFile, hdr.Name, "sparse entry")
		}
	}
	switch hdr.Typeflag {
	case tar.TypeReg, tar.TypeDir: // the reader maps the legacy TypeRegA (NUL) flag to TypeReg
	case tar.TypeSymlink:
		return archiveErr(CodeSymlink, hdr.Name, "symbolic link")
	case tar.TypeXGlobalHeader:
		return nil // pax metadata, not an entry
	default:
		return archiveErr(CodeSpecialFile, hdr.Name, fmt.Sprintf("entry type %q is not allowed", string(hdr.Typeflag)))
	}
	name, err := cleanName(hdr.Name)
	if err != nil {
		return err
	}
	if name == "" {
		return nil
	}
	if hdr.Typeflag == tar.TypeDir {
		if hdr.Size != 0 {
			return archiveErr(CodeCorrupt, name, "directory entry carries data")
		}
		return in.addDirEntry(name)
	}
	return in.addFileEntry(name, hdr.Mode&0o100 != 0, tr)
}
