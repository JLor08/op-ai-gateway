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
	"context"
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
	"slices"
	"sort"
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
	// Descriptor is the validated root op-package.json, nil when the archive
	// has none.
	Descriptor *Descriptor `json:"descriptor,omitempty"`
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
	// CodeListingMismatch: Extract found a path, kind, mode or content that the
	// expected listing does not name, or an expected entry that is missing.
	CodeListingMismatch = "archive.listing_mismatch"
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

func truncEntry(entry string) string {
	if len(entry) > maxErrEntryLen {
		return entry[:maxErrEntryLen] + "..."
	}
	return entry
}

// detailSymlink is the refusal detail of a symbolic link entry.
const detailSymlink = "symbolic link"

func archiveErr(code, entry, detail string) error {
	return &ArchiveError{Code: code, Entry: truncEntry(entry), Detail: detail}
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
	return InspectFile(f, format, lim)
}

// InspectFile is Inspect over an already open archive (for callers that open
// files through an os.Root). It reads from the file's start with ReadAt and
// does not move or close f.
func InspectFile(f *os.File, format string, lim Limits) (Listing, error) {
	if format != FormatZip && format != FormatTarGz {
		return Listing{}, archiveErr(CodeFormat, "", fmt.Sprintf("unsupported archive format %q", format))
	}
	st, err := f.Stat()
	if err != nil {
		return Listing{}, fmt.Errorf("pkgfmt: stat archive: %w", stripPath(err))
	}
	in := newInspector(format, lim)
	if format == FormatZip {
		return in.result(in.zip(f, st.Size()))
	}
	return in.result(in.tarGz(io.NewSectionReader(f, 0, st.Size())))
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
	ex      *extractor          // non-nil: write accepted entries (see Extract)
	ctx     context.Context     // non-nil: checked per entry and while copying
	descBuf *capBuffer          // non-nil once the root descriptor was seen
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
	if in.descBuf != nil {
		d, perr := ParseDescriptor(in.descBuf.b)
		if perr == nil {
			perr = d.CheckAgainst(in.listing.Entries)
		}
		if perr != nil {
			return Listing{}, perr
		}
		in.listing.Descriptor = &d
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
	if !printableASCII(raw) {
		return bad("name is not printable ASCII")
	}
	if strings.ContainsAny(raw, "\\:<>\"|?*") {
		return bad("name contains a character that is not allowed")
	}
	if strings.HasPrefix(raw, "/") {
		return bad("absolute path")
	}
	trimmed := strings.TrimSuffix(raw, "/")
	segs := strings.Split(trimmed, "/")
	if len(segs) > maxNameSegments {
		return bad("path too deep")
	}
	if slices.Contains(segs, "..") {
		return bad("parent directory element")
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." {
		return "", nil
	}
	if why := windowsSegmentProblem(cleaned); why != "" {
		return bad(why)
	}
	return cleaned, nil
}

// printableASCII reports whether raw holds only printable ASCII bytes.
func printableASCII(raw string) bool {
	for i := 0; i < len(raw); i++ {
		if c := raw[i]; c < 0x20 || c == 0x7f || c >= 0x80 {
			return false
		}
	}
	return true
}

// windowsSegmentProblem checks every segment of a cleaned path against the
// Windows rules (no trailing dot or space, no reserved device name) and
// returns the first problem, "" when none.
func windowsSegmentProblem(cleaned string) string {
	for _, seg := range strings.Split(cleaned, "/") {
		if strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ") {
			return "segment ends with a dot or space"
		}
		base, _, _ := strings.Cut(seg, ".")
		if reservedDeviceName(strings.ToUpper(base)) {
			return "reserved device name"
		}
	}
	return ""
}

func (in *inspector) begin() error {
	if in.ctx != nil {
		if err := in.ctx.Err(); err != nil {
			return err
		}
	}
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
	if in.ex != nil {
		return in.ex.dir(p)
	}
	return nil
}

func (in *inspector) addFileEntry(p string, exec, scanDescriptorSig bool, r io.Reader) error {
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
	sigScan := &sigScanner{}
	writers := []io.Writer{sha, crc}
	if scanDescriptorSig {
		writers = append(writers, sigScan)
	}
	if p == DescriptorName {
		in.descBuf = &capBuffer{max: maxDescriptorBytes + 1}
		writers = append(writers, in.descBuf)
	}
	out, sink, err := in.createExtracted(p, exec, remaining)
	if err != nil {
		return err
	}
	if sink != nil {
		writers = append(writers, sink)
	}
	if in.ctx != nil {
		r = &ctxReader{ctx: in.ctx, r: r}
	}
	n, err := copyCapped(io.MultiWriter(writers...), r, remaining)
	if cerr := in.cancelledCopy(err, out); cerr != nil {
		return cerr
	}
	if cerr := closeExtracted(out, sink, err); cerr != nil {
		return cerr
	}
	if err != nil {
		return entryReadError(p, err)
	}
	if sigScan.found {
		return archiveErr(CodeCorrupt, p, "stored entry with a data descriptor contains a descriptor signature")
	}
	in.listing.UnpackedBytes += n
	e := Entry{Path: p, Size: n, CRC32: crc.Sum32(), SHA256: hex.EncodeToString(sha.Sum(nil)), Executable: exec}
	in.listing.Entries = append(in.listing.Entries, e)
	if in.ex != nil {
		return in.ex.verify(e)
	}
	return nil
}

// createExtracted creates the extracted file for p when the inspector
// extracts (out and sink nil otherwise). The sink caps what reaches disk at
// remaining: the probe byte copyCapped reads past the limit must not reach
// disk.
func (in *inspector) createExtracted(p string, exec bool, remaining int64) (*os.File, *sinkWriter, error) {
	if in.ex == nil {
		return nil, nil, nil
	}
	out, err := in.ex.create(p, exec)
	if err != nil {
		return nil, nil, err
	}
	return out, &sinkWriter{w: &capWriter{w: out, left: remaining}}, nil
}

// cancelledCopy returns the context's error when the copy failed because
// the inspection's context ended, closing the extracted file out (if any);
// nil otherwise.
func (in *inspector) cancelledCopy(err error, out *os.File) error {
	if err != nil && in.ctx != nil && in.ctx.Err() != nil {
		if out != nil {
			_ = out.Close()
		}
		return in.ctx.Err()
	}
	return nil
}

// closeExtracted closes the extracted file out (nil: nothing to close) and
// reports a failed write to it, or a failed close after a complete copy
// (copyErr nil).
func closeExtracted(out *os.File, sink *sinkWriter, copyErr error) error {
	if out == nil {
		return nil
	}
	cerr := out.Close()
	switch {
	case sink.err != nil:
		return fmt.Errorf("pkgfmt: write extracted file: %w", stripPath(sink.err))
	case copyErr == nil && cerr != nil:
		return fmt.Errorf("pkgfmt: close extracted file: %w", stripPath(cerr))
	}
	return nil
}

// entryReadError reports a failed read of entry p's data: an ArchiveError
// (archive.too_large) names the entry, anything else is archive.corrupt.
func entryReadError(p string, err error) error {
	var ae *ArchiveError
	if errors.As(err, &ae) {
		ae.Entry = truncEntry(p)
		return ae
	}
	return archiveErr(CodeCorrupt, p, "cannot read entry data")
}

// sigScanner notes whether the bytes written contain a data descriptor
// signature (PK\x07\x08), also across write boundaries. Streaming readers
// split a stored entry with a descriptor at such a sequence.
type sigScanner struct {
	tail  []byte
	found bool
}

func (s *sigScanner) Write(p []byte) (int, error) {
	if !s.found {
		buf := bytes.Join([][]byte{s.tail, p}, nil)
		if bytes.Contains(buf, []byte{'P', 'K', 7, 8}) {
			s.found = true
		}
		s.tail = bytes.Clone(buf[max(0, len(buf)-3):])
	}
	return len(p), nil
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
	// Every local header is cross-checked against the central directory that
	// archive/zip itself uses before any entry is looked at, so no extractor
	// can be steered to a header this inspection did not see.
	if err := walkZip(r, size, zr.File); err != nil {
		return err
	}
	for _, zf := range zr.File {
		if err := in.begin(); err != nil {
			return err
		}
		if err := in.zipEntry(zf); err != nil {
			return err
		}
	}
	return nil
}

// zipEntry inspects one zip entry: its type bits, its name, then the entry
// as the archive root, a directory or a file.
func (in *inspector) zipEntry(zf *zip.File) error {
	mode := zf.Mode()
	// archive/zip reads the Unix mode only for Unix and macOS creators;
	// Info-ZIP unzip also for others (BeOS, Atari, VMS, ...) and Python
	// for every creator. The type bits must be safe whoever reads them.
	unixType := (zf.ExternalAttrs >> 16) & unixTypeMask
	if err := zipTypeError(zf, mode, unixType); err != nil {
		return err
	}
	name, err := cleanName(zf.Name)
	if err != nil {
		return err
	}
	if name == "" {
		return zipRootEntry(zf, mode, unixType)
	}
	if mode.IsDir() || strings.HasSuffix(zf.Name, "/") {
		if zf.UncompressedSize64 != 0 || zf.CompressedSize64 != 0 {
			return archiveErr(CodeCorrupt, name, "directory entry carries data")
		}
		return in.addDirEntry(name)
	}
	return in.zipFileEntry(zf, name, mode)
}

// zipTypeError refuses a symlink or special file by the Unix type bits or
// by the mode archive/zip derives.
func zipTypeError(zf *zip.File, mode fs.FileMode, unixType uint32) error {
	switch {
	case unixType == unixSymlink:
		return archiveErr(CodeSymlink, zf.Name, detailSymlink)
	case unixType != 0 && unixType != unixRegular && unixType != unixDir:
		return archiveErr(CodeSpecialFile, zf.Name, "not a regular file or directory")
	case mode&fs.ModeSymlink != 0:
		return archiveErr(CodeSymlink, zf.Name, detailSymlink)
	case mode&fs.ModeType&^fs.ModeDir != 0:
		return archiveErr(CodeSpecialFile, zf.Name, "not a regular file or directory")
	}
	return nil
}

// zipRootEntry handles an entry naming the archive root. libarchive
// (bsdtar, Windows tar.exe -a) writes the archive root as "./". It is
// skipped (nil) only as an empty directory; its local header already passed
// walkZip.
func zipRootEntry(zf *zip.File, mode fs.FileMode, unixType uint32) error {
	if (mode.IsDir() || strings.HasSuffix(zf.Name, "/")) && unixType != unixRegular &&
		zf.CompressedSize64 == 0 && zf.UncompressedSize64 == 0 && zf.CRC32 == 0 {
		return nil
	}
	return archiveErr(CodeUnsafePath, zf.Name, "archive root entry")
}

// zipFileEntry inspects a file entry through its raw compressed bytes: no
// data may follow the compressed stream, and the data must match the
// header's CRC-32 and size.
func (in *inspector) zipFileEntry(zf *zip.File, name string, mode fs.FileMode) error {
	rc, err := openZipRaw(zf)
	if err != nil {
		return archiveErr(CodeFormat, name, err.Error())
	}
	err = in.addFileEntry(name, mode&0o100 != 0, zf.Method == zip.Store && zf.Flags&flagDataDescr != 0, rc)
	if err == nil && !rc.exhausted() {
		err = archiveErr(CodeCorrupt, name, "data after the end of the compressed stream")
	}
	_ = rc.Close()
	if err != nil {
		return err
	}
	got := in.listing.Entries[len(in.listing.Entries)-1]
	if got.CRC32 != zf.CRC32 || uint64(got.Size) != zf.UncompressedSize64 {
		return archiveErr(CodeCorrupt, name, "entry data does not match its header")
	}
	return nil
}

// openZipRaw opens an entry through its raw compressed bytes and inflates it
// here, so the size cap in addFileEntry, not the (attacker-controlled) header
// or the zip package's own accounting, decides how much is read.
func openZipRaw(zf *zip.File) (*zipBody, error) {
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
		return &zipBody{ReadCloser: io.NopCloser(raw)}, nil
	}
	// A bufio.Reader is an io.ByteReader, so flate never reads past its
	// stream and trailing bytes of the compressed section can be detected.
	br := bufio.NewReader(raw)
	return &zipBody{ReadCloser: flate.NewReader(br), br: br}, nil
}

// zipBody is the inflated content of one zip entry.
type zipBody struct {
	io.ReadCloser
	br *bufio.Reader // nil for stored entries
}

// exhausted reports that no compressed bytes remain after the stream's end.
func (b *zipBody) exhausted() bool {
	if b.br == nil {
		return true
	}
	_, err := b.br.Peek(1)
	return errors.Is(err, io.EOF)
}

const (
	sigEOCD        = 0x06054b50
	sigEOCD64      = 0x06064b50
	sigLoc64       = 0x07064b50
	sigLocal       = 0x04034b50
	sigCentral     = 0x02014b50
	sigDescriptor  = 0x08074b50
	localHdrLen    = 30
	flagDataDescr  = 0x8
	extraZip64     = 0x0001
	extraUnicodePt = 0x7075
	unixTypeMask   = 0o170000
	unixRegular    = 0o100000
	unixDir        = 0o040000
	unixSymlink    = 0o120000
	eocdLen        = 22
	loc64Len       = 20
	end64Len       = 56
)

// zipCentralStart finds the central directory exactly the way archive/zip
// does (findDirectoryEnd, findDirectory64End, readDirectory64End) and returns
// its offset. It requires baseOffset 0, i.e. offset+size == the offset of the
// end record that was used (the zip64 record if present, else the EOCD), and
// refuses end structures that other common readers (Python's zipfile,
// libarchive, Info-ZIP, .NET) would resolve to a different directory.
func zipCentralStart(r io.ReaderAt, size int64) (cdStart, cdLen int64, err error) {
	bad := errZipEnd
	zero := func(err error) (int64, int64, error) { return 0, 0, err }
	buf, endOff, err := findEndRecord(r, size)
	if err != nil {
		return zero(err)
	}
	// The 32-bit end record's comment must end exactly at the end of the file,
	// and must not carry anything another reader could take for structure.
	commentLen := int64(binary.LittleEndian.Uint16(buf[20:]))
	if endOff+eocdLen+commentLen != size || hasZipSignature(buf[eocdLen:eocdLen+commentLen]) {
		return zero(bad)
	}
	records := uint64(binary.LittleEndian.Uint16(buf[10:]))
	cdSize := uint64(binary.LittleEndian.Uint32(buf[12:]))
	cdOff := uint64(binary.LittleEndian.Uint32(buf[16:]))
	// Python's zipfile and libarchive follow a zip64 locator right before the
	// EOCD whenever one is there; archive/zip only after a trigger and only
	// when its disk fields are 0 and 1. A locator archive/zip did not use is
	// therefore a second directory for those readers.
	var l [loc64Len]byte
	loc := endOff - loc64Len
	hasLoc := false
	if loc >= 0 {
		if _, err := r.ReadAt(l[:], loc); err != nil {
			return zero(err)
		}
		hasLoc = binary.LittleEndian.Uint32(l[0:]) == sigLoc64
	}
	used64 := false
	if zip64Followed(records, cdSize, cdOff, hasLoc, l) {
		e32 := eocdFields{thisDisk: uint64(binary.LittleEndian.Uint16(buf[8:])), records: records, cdSize: cdSize, cdOff: cdOff}
		if endOff, cdSize, cdOff, err = readZip64End(r, l, loc, e32); err != nil {
			return zero(err)
		}
		used64 = true
	}
	if hasLoc && !used64 {
		return zero(bad)
	}
	const maxInt64 = uint64(1<<63 - 1)
	if cdSize > maxInt64 || cdOff > maxInt64 || cdOff+cdSize != uint64(endOff) {
		return zero(bad)
	}
	return int64(cdOff), int64(cdSize), nil
}

// errZipEnd refuses an end of central directory that zipCentralStart cannot
// use.
var errZipEnd = errors.New("zip: unusable end of central directory")

// findEndRecord finds the 32-bit end record exactly as archive/zip does
// (the last 1 KiB, then the last 65 KiB) and returns the bytes from it to
// the end of the file and its offset.
func findEndRecord(r io.ReaderAt, size int64) (buf []byte, endOff int64, err error) {
	for i, bLen := range []int64{1024, 65 * 1024} {
		if bLen > size {
			bLen = size
		}
		buf = make([]byte, int(bLen))
		if _, err := r.ReadAt(buf, size-bLen); err != nil && !errors.Is(err, io.EOF) {
			return nil, 0, err
		}
		if p := findEOCD(buf); p >= 0 {
			return buf[p:], size - bLen + int64(p), nil
		}
		if i == 1 || bLen == size {
			return nil, 0, errZipEnd
		}
	}
	return nil, 0, errZipEnd
}

// eocdFields are the 32-bit end record's values the zip64 record must agree
// with.
type eocdFields struct {
	thisDisk, records, cdSize, cdOff uint64
}

// zip64Followed reports whether archive/zip follows the zip64 locator l: a
// 32-bit field is saturated, the locator is there, and its disk fields are
// 0 and 1.
func zip64Followed(records, cdSize, cdOff uint64, hasLoc bool, l [loc64Len]byte) bool {
	return (records == 0xffff || cdSize == 0xffff || cdOff == 0xffffffff) && hasLoc &&
		binary.LittleEndian.Uint32(l[4:]) == 0 && binary.LittleEndian.Uint32(l[16:]) == 1
}

// readZip64End reads the zip64 end record the locator l (at loc) points at
// and returns its offset and the directory's size and offset. The record
// must sit exactly before the locator with no extensible data, and agree
// with every unsaturated field of the 32-bit record e32.
func readZip64End(r io.ReaderAt, l [loc64Len]byte, loc int64, e32 eocdFields) (endOff int64, cdSize, cdOff uint64, err error) {
	p := binary.LittleEndian.Uint64(l[8:])
	if p > math.MaxInt64 {
		return 0, 0, 0, errZipEnd
	}
	var z [end64Len]byte
	if _, err := r.ReadAt(z[:], int64(p)); err != nil {
		return 0, 0, 0, err
	}
	// Python reads the zip64 end record at locator-56, so the record
	// must sit exactly there and carry no extensible data.
	if binary.LittleEndian.Uint32(z[0:]) != sigEOCD64 ||
		binary.LittleEndian.Uint64(z[4:]) != end64Len-12 || int64(p)+end64Len != loc {
		return 0, 0, 0, errZipEnd
	}
	// Readers that replace only the saturated 32-bit fields (.NET's
	// ZipArchive, for one) must arrive at the same values.
	thisDisk64, records64 := binary.LittleEndian.Uint64(z[24:]), binary.LittleEndian.Uint64(z[32:])
	size64, off64 := binary.LittleEndian.Uint64(z[40:]), binary.LittleEndian.Uint64(z[48:])
	if !satOrEqual(e32.thisDisk, 0xffff, thisDisk64) || !satOrEqual(e32.records, 0xffff, records64) ||
		!satOrEqual(e32.cdSize, 0xffffffff, size64) || !satOrEqual(e32.cdOff, 0xffffffff, off64) {
		return 0, 0, 0, errZipEnd
	}
	return int64(p), size64, off64, nil
}

// satOrEqual reports that a 32-bit end record field is either its zip64
// marker or the zip64 record's value.
func satOrEqual(v32, marker, v64 uint64) bool { return v32 == marker || v32 == v64 }

// zipSignatures are the record signatures zip readers search for.
var zipSignatures = [][]byte{
	{'P', 'K', 1, 2},
	{'P', 'K', 3, 4},
	{'P', 'K', 5, 6},
	{'P', 'K', 6, 6},
	{'P', 'K', 6, 7},
	{'P', 'K', 7, 8},
}

func hasZipSignature(b []byte) bool {
	for _, s := range zipSignatures {
		if bytes.Contains(b, s) {
			return true
		}
	}
	return false
}

// findEOCD mirrors archive/zip findSignatureInBlock.
func findEOCD(b []byte) int {
	for i := len(b) - eocdLen; i >= 0; i-- {
		if binary.LittleEndian.Uint32(b[i:]) == sigEOCD {
			n := int(b[i+eocdLen-2]) | int(b[i+eocdLen-1])<<8
			if n+eocdLen+i > len(b) {
				return -1
			}
			return i
		}
	}
	return -1
}

// extraField returns the data of the first extra field with the given id.
func extraField(extra []byte, id uint16) ([]byte, bool) {
	for len(extra) >= 4 {
		fid, n := binary.LittleEndian.Uint16(extra), int(binary.LittleEndian.Uint16(extra[2:]))
		extra = extra[4:]
		if n > len(extra) {
			return nil, false
		}
		if fid == id {
			return extra[:n], true
		}
		extra = extra[n:]
	}
	return nil, false
}

// countExtra counts the extra fields with the given id.
func countExtra(extra []byte, id uint16) int {
	n := 0
	for len(extra) >= 4 {
		fid, l := binary.LittleEndian.Uint16(extra), int(binary.LittleEndian.Uint16(extra[2:]))
		extra = extra[4:]
		if l > len(extra) {
			break
		}
		if fid == id {
			n++
		}
		extra = extra[l:]
	}
	return n
}

// zipCorrupt is archive.corrupt for entry f (nil: the archive itself).
func zipCorrupt(f *zip.File, why string) error {
	name := ""
	if f != nil {
		name = f.Name
	}
	return archiveErr(CodeCorrupt, name, why)
}

// zipItem is one entry in local header order: its data offset and its index
// in archive/zip's list.
type zipItem struct {
	f   *zip.File
	off int64
	idx int
}

// walkZip walks the local headers forward from offset 0 in data-offset order
// and requires that they tile the file exactly up to the central directory.
func walkZip(r io.ReaderAt, size int64, files []*zip.File) error {
	cdStart, cdLen, err := zipCentralStart(r, size)
	if err != nil {
		return zipCorrupt(nil, "unusable zip central directory")
	}
	items, err := zipItemsByOffset(files)
	if err != nil {
		return err
	}
	headerPos := make([]int64, len(files))
	var pos int64
	for i, it := range items {
		headerPos[it.idx] = pos
		if pos, err = walkLocalHeader(r, size, pos, it, nextStructureAt(r, cdStart, i == len(items)-1)); err != nil {
			return err
		}
	}
	if pos != cdStart {
		return zipCorrupt(nil, "data between the last entry and the central directory")
	}
	return checkCentral(r, cdStart, cdLen, files, headerPos)
}

// zipItemsByOffset returns the entries ordered by data offset (stable).
func zipItemsByOffset(files []*zip.File) ([]zipItem, error) {
	items := make([]zipItem, len(files))
	for i, f := range files {
		off, err := f.DataOffset()
		if err != nil {
			return nil, zipCorrupt(f, "local header is unreadable")
		}
		items[i] = zipItem{f, off, i}
	}
	sort.SliceStable(items, func(a, b int) bool { return items[a].off < items[b].off })
	return items, nil
}

// nextStructureAt is the check a data descriptor's end must pass: the last
// entry's ends at the central directory, any other's where a local header
// signature follows.
func nextStructureAt(r io.ReaderAt, cdStart int64, last bool) func(int64) bool {
	return func(e int64) bool {
		if last {
			return e == cdStart
		}
		var sg [4]byte
		_, err := r.ReadAt(sg[:], e)
		return err == nil && binary.LittleEndian.Uint32(sg[:]) == sigLocal
	}
}

// walkLocalHeader checks the local header of it at pos against the central
// directory (name, method, flags, data offset, extra fields, sizes) and
// returns where the next header must begin: after the entry's data and, when
// it has one, its data descriptor (which must end where endOK says).
func walkLocalHeader(r io.ReaderAt, size, pos int64, it zipItem, endOK func(int64) bool) (int64, error) {
	f := it.f
	var h [localHdrLen]byte
	if _, err := r.ReadAt(h[:], pos); err != nil || binary.LittleEndian.Uint32(h[:]) != sigLocal {
		return 0, zipCorrupt(f, "local header is missing or misplaced")
	}
	flags, method := binary.LittleEndian.Uint16(h[6:]), binary.LittleEndian.Uint16(h[8:])
	nameLen, extraLen := int(binary.LittleEndian.Uint16(h[26:])), int(binary.LittleEndian.Uint16(h[28:]))
	buf := make([]byte, nameLen+extraLen)
	if _, err := r.ReadAt(buf, pos+localHdrLen); err != nil {
		return 0, zipCorrupt(f, "local header is truncated")
	}
	localExtra := buf[nameLen:]
	if string(buf[:nameLen]) != f.Name || method != f.Method || flags != f.Flags ||
		pos+localHdrLen+int64(len(buf)) != it.off {
		return 0, zipCorrupt(f, "local header does not match the central directory")
	}
	if err := checkLocalExtras(f, localExtra); err != nil {
		return 0, err
	}
	crc, cs, us, err := localHeaderSizes(f, h, localExtra)
	if err != nil {
		return 0, err
	}
	if err := checkLocalSizes(f, flags, crc, cs, us, size); err != nil {
		return 0, err
	}
	pos = it.off + int64(f.CompressedSize64)
	if flags&flagDataDescr == 0 {
		return pos, nil
	}
	end, ok := matchDescriptor(r, pos, f, endOK)
	if !ok {
		return 0, zipCorrupt(f, "data descriptor is missing or does not match")
	}
	return end, nil
}

// checkLocalExtras refuses a unicode path extra field (local or central) and
// more than one local zip64 extra field.
func checkLocalExtras(f *zip.File, localExtra []byte) error {
	for _, ex := range [][]byte{localExtra, f.Extra} {
		if _, ok := extraField(ex, extraUnicodePt); ok {
			return archiveErr(CodeUnsafePath, f.Name, "unicode path extra field")
		}
	}
	// Readers that apply every zip64 field (Python's zipfile) could take
	// sizes or the offset from a second one that archive/zip ignores.
	if countExtra(localExtra, extraZip64) > 1 {
		return zipCorrupt(f, "more than one zip64 extra field")
	}
	return nil
}

// localHeaderSizes returns the local header's CRC-32 and compressed and
// uncompressed sizes, the sizes from its zip64 extra field when saturated.
func localHeaderSizes(f *zip.File, h [localHdrLen]byte, localExtra []byte) (crc uint32, cs, us uint64, err error) {
	crc, cs, us = binary.LittleEndian.Uint32(h[14:]), uint64(binary.LittleEndian.Uint32(h[18:])), uint64(binary.LittleEndian.Uint32(h[22:]))
	if cs == 0xffffffff || us == 0xffffffff {
		d, ok := extraField(localExtra, extraZip64)
		if !ok || len(d) < 16 {
			return 0, 0, 0, zipCorrupt(f, "local header zip64 sizes are unreadable")
		}
		us, cs = binary.LittleEndian.Uint64(d), binary.LittleEndian.Uint64(d[8:])
	}
	return crc, cs, us, nil
}

// checkLocalSizes requires the local header's CRC-32 and sizes to equal the
// central directory's -- or, with a data descriptor, to be zero or partially
// deferred -- and the entry to fit in the archive.
func checkLocalSizes(f *zip.File, flags uint16, crc uint32, cs, us uint64, size int64) error {
	same := crc == f.CRC32 && cs == f.CompressedSize64 && us == f.UncompressedSize64
	zero := crc == 0 && cs == 0 && us == 0
	if !same && !(flags&flagDataDescr != 0 && (zero || partialMatch(crc, cs, us, f))) {
		return zipCorrupt(f, "local header sizes differ from the central directory")
	}
	if f.CompressedSize64 > uint64(size) {
		return zipCorrupt(f, "entry is larger than the archive")
	}
	return nil
}

// checkCentral reads the central directory records itself, in order, and
// requires that each names the same file as archive/zip's entry and points at
// the very local header the walk found, so a header hidden inside another
// header's extra field cannot be the one an extractor follows. The records
// must fill the directory exactly.
func checkCentral(r io.ReaderAt, start, length int64, files []*zip.File, headerPos []int64) error {
	br := bufio.NewReader(io.NewSectionReader(r, start, length))
	var total int64
	for i, f := range files {
		n, err := checkCentralRecord(br, f, headerPos[i])
		if err != nil {
			return err
		}
		total += n
	}
	if total != length {
		return zipCorrupt(nil, "central directory size does not match its records")
	}
	return nil
}

// checkCentralRecord reads the next central directory record from br and
// requires that it names f, carries no entry comment and at most one zip64
// field, and points at headerPos. It returns the record's length.
func checkCentralRecord(br *bufio.Reader, f *zip.File, headerPos int64) (int64, error) {
	var h [46]byte
	if _, err := io.ReadFull(br, h[:]); err != nil || binary.LittleEndian.Uint32(h[:]) != sigCentral {
		return 0, zipCorrupt(f, "unreadable central directory record")
	}
	nameLen, extraLen, commentLen := int(binary.LittleEndian.Uint16(h[28:])), int(binary.LittleEndian.Uint16(h[30:])), int(binary.LittleEndian.Uint16(h[32:]))
	d := make([]byte, nameLen+extraLen+commentLen)
	if _, err := io.ReadFull(br, d); err != nil {
		return 0, zipCorrupt(f, "unreadable central directory record")
	}
	n := int64(len(h) + len(d))
	if string(d[:nameLen]) != f.Name {
		return 0, zipCorrupt(f, "central directory record names a different entry")
	}
	// archive/zip never interprets an entry comment; other readers can
	// find records hidden in one.
	if commentLen != 0 {
		return 0, zipCorrupt(f, "entry comment")
	}
	off := uint64(binary.LittleEndian.Uint32(h[42:]))
	needUS, needCS, needOff := binary.LittleEndian.Uint32(h[24:]) == 0xffffffff, binary.LittleEndian.Uint32(h[20:]) == 0xffffffff, off == 0xffffffff
	// Resolve the zip64 values exactly as archive/zip does: the first
	// zip64 field supplies uncompressed size, compressed size and offset,
	// each only when its 32-bit value is saturated.
	ex := d[nameLen : nameLen+extraLen]
	if countExtra(ex, extraZip64) > 1 {
		return 0, zipCorrupt(f, "more than one zip64 extra field")
	}
	if !resolveCentralZip64(ex, &needUS, &needCS, &needOff, &off) {
		return 0, zipCorrupt(f, "truncated zip64 field")
	}
	if needOff || off > math.MaxInt64 || int64(off) != headerPos {
		return 0, zipCorrupt(f, "central directory points at a different local header")
	}
	return n, nil
}

// resolveCentralZip64 applies the first zip64 field of the extra data ex to
// the saturated values (see applyZip64Field). It reports false when that
// field is truncated.
func resolveCentralZip64(ex []byte, needUS, needCS, needOff *bool, off *uint64) bool {
	for len(ex) >= 4 {
		tag, n := binary.LittleEndian.Uint16(ex), int(binary.LittleEndian.Uint16(ex[2:]))
		ex = ex[4:]
		if len(ex) < n {
			break
		}
		fb := ex[:n]
		ex = ex[n:]
		if tag != extraZip64 {
			continue
		}
		return applyZip64Field(fb, needUS, needCS, needOff, off)
	}
	return true
}

// applyZip64Field takes, from the zip64 field data fb in order, the
// uncompressed size, compressed size and offset, each only when it is still
// needed (its 32-bit value is saturated), clearing the need. Only the offset
// is kept. It reports false when fb is too short for a needed value.
func applyZip64Field(fb []byte, needUS, needCS, needOff *bool, off *uint64) bool {
	for _, need := range []struct {
		want *bool
		dst  *uint64
	}{{needUS, new(uint64)}, {needCS, new(uint64)}, {needOff, off}} {
		if !*need.want {
			continue
		}
		*need.want = false
		if len(fb) < 8 {
			return false
		}
		*need.dst, fb = binary.LittleEndian.Uint64(fb), fb[8:]
	}
	return true
}

// partialMatch accepts a local header whose descriptor-deferred fields are
// each either zero or equal to the central directory's value.
func partialMatch(crc uint32, cs, us uint64, f *zip.File) bool {
	return (crc == 0 || crc == f.CRC32) && (cs == 0 || cs == f.CompressedSize64) && (us == 0 || us == f.UncompressedSize64)
}

// matchDescriptor finds the data descriptor variant (with or without the
// optional signature, 32 or 64 bit sizes) that agrees with the central
// directory and ends where endOK says the next structure begins.
func matchDescriptor(r io.ReaderAt, pos int64, f *zip.File, endOK func(int64) bool) (int64, bool) {
	var b [24]byte
	n, _ := r.ReadAt(b[:], pos)
	buf := b[:n]
	for _, v := range []descriptorVariant{{true, false}, {true, true}, {false, false}, {false, true}} {
		if end, ok := descriptorEnd(buf, pos, v, f); ok && endOK(end) {
			return end, true
		}
	}
	return 0, false
}

// descriptorVariant is one data descriptor layout: with or without the
// optional signature, with 32 or 64 bit (wide) sizes.
type descriptorVariant struct {
	sig, wide bool
}

// descriptorEnd reads buf (the bytes at pos) as the descriptor variant v and
// returns where it ends; ok only when it fits and its CRC-32 and sizes equal
// the central directory's.
func descriptorEnd(buf []byte, pos int64, v descriptorVariant, f *zip.File) (int64, bool) {
	off := 0
	if v.sig {
		if len(buf) < 4 || binary.LittleEndian.Uint32(buf) != sigDescriptor {
			return 0, false
		}
		off = 4
	}
	w := 4
	if v.wide {
		w = 8
	}
	if len(buf) < off+4+2*w {
		return 0, false
	}
	crc := binary.LittleEndian.Uint32(buf[off:])
	var cs, us uint64
	if v.wide {
		cs, us = binary.LittleEndian.Uint64(buf[off+4:]), binary.LittleEndian.Uint64(buf[off+12:])
	} else {
		cs, us = uint64(binary.LittleEndian.Uint32(buf[off+4:])), uint64(binary.LittleEndian.Uint32(buf[off+8:]))
	}
	end := pos + int64(off+4+2*w)
	return end, crc == f.CRC32 && cs == f.CompressedSize64 && us == f.UncompressedSize64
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
		return archiveErr(CodeSymlink, hdr.Name, detailSymlink)
	case tar.TypeXGlobalHeader:
		return nil // pax metadata, not an entry
	default:
		return archiveErr(CodeSpecialFile, hdr.Name, fmt.Sprintf("entry type %q is not allowed", string(hdr.Typeflag)))
	}
	if hdr.Typeflag == tar.TypeReg && strings.HasSuffix(hdr.Name, "/") {
		return archiveErr(CodeUnsafePath, hdr.Name, "file name ends with a slash")
	}
	name, err := cleanName(hdr.Name)
	if err != nil {
		return err
	}
	if name == "" {
		// The archive root is only acceptable as an empty directory entry.
		if hdr.Typeflag == tar.TypeDir && hdr.Size == 0 {
			return nil
		}
		return archiveErr(CodeUnsafePath, hdr.Name, "archive root entry")
	}
	if hdr.Typeflag == tar.TypeDir {
		if hdr.Size != 0 {
			return archiveErr(CodeCorrupt, name, "directory entry carries data")
		}
		return in.addDirEntry(name)
	}
	return in.addFileEntry(name, hdr.Mode&0o100 != 0, false, tr)
}
