// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package installhelper

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"op-ai-server-agent/internal/install"
	"op-ai-server-agent/internal/pkgfmt"
)

// Protocol is the helper protocol version. The Windows agent requires an
// exact match (`install-helper version`) before it uses a helper.
const Protocol = install.HelperProtocol

// StatKey is one hash cache entry as it crosses wsl.exe (install.StatKey):
// the Windows agent keeps the cache and hands it back with each verify.
type StatKey = install.StatKey

// Helper-only error codes. Every other code a command answers is the native
// agent's for the same condition (archive.*, copy.*, install.*).
const (
	// CodeBadPath: --root is not a clean absolute Linux path other than /,
	// --job or --rel is not a shape the installer computes, or a path the
	// command needs below the root runs through a link or a non-directory.
	CodeBadPath = "helper.bad_path"
	// CodeBadArgs: an unknown command or flag, a missing or malformed
	// argument, a header field out of shape, or a refused --env name.
	CodeBadArgs = "helper.bad_args"
	// CodeRootRefused: the helper runs as uid 0 (every command but version).
	CodeRootRefused = "helper.root_refused"
	// CodeProtocol: the stdin framing or the header JSON is malformed.
	CodeProtocol = "helper.protocol"
	// CodeRootMissing: --root is not an existing directory.
	CodeRootMissing = "helper.root_missing"
	// CodeCancelled: run-script was cancelled by EOF on stdin.
	CodeCancelled = "helper.cancelled"
)

var helperMessages = map[string]string{
	CodeBadPath:     "a path argument of the install helper is not valid",
	CodeBadArgs:     "the install helper arguments are not valid",
	CodeRootRefused: "the install helper never runs as root",
	CodeProtocol:    "the install helper input is malformed",
	CodeRootMissing: "the install root is not a directory",
	CodeCancelled:   "the install helper command was cancelled",
}

// messageFor is the fixed English message of code (never a path): the
// helper's own, else the native agent's.
func messageFor(code string) string {
	if m, ok := helperMessages[code]; ok {
		return m
	}
	return install.MessageFor(code)
}

// maxHeaderBytes bounds a header. The largest one is a verify of a
// MaxSnapshotEntries (200,000) snapshot plus its cache: a snapshot entry is
// about 190 bytes of JSON with a 70-byte path (keys, type, mode, size,
// 64-digit hash), a StatKey about 280 (keys, dev, ino, size, two
// nanosecond times, hash), so about 95 MB together; 128 MiB leaves room for
// longer paths. The buffer grows with the bytes actually received, never
// to the announced length up front.
const maxHeaderBytes = install.HelperHeaderMax

// failure is a command's error answer. extra fields (run-script's exit and
// log) are added to the answer object.
type failure struct {
	code  string
	extra answer
}

func (f *failure) Error() string { return f.code }

func fail(code string) *failure { return &failure{code: code} }

// answer is a command's answer object; Main adds "ok".
type answer map[string]any

// codeOf maps an error of the install or pkgfmt code to its code:
// *failure, *install.Error and *pkgfmt.ArchiveError carry theirs, anything
// else is copy.io_failed.
func codeOf(err error) string {
	var f *failure
	var ie *install.Error
	var ae *pkgfmt.ArchiveError
	switch {
	case errors.As(err, &f):
		return f.code
	case errors.As(err, &ie):
		return ie.Code
	case errors.As(err, &ae):
		return ae.Code
	}
	return install.CodeIOFailed
}

// readHeader reads the framed header from r: a 4-byte big-endian length (1
// to maxHeaderBytes), then that many bytes of one JSON object decoded
// strictly into v (unknown fields refused). What follows is the payload,
// left in r. Any framing or decoding problem is helper.protocol.
func readHeader(r io.Reader, v any) error {
	if r == nil {
		return fail(CodeProtocol)
	}
	var n uint32
	if err := binary.Read(r, binary.BigEndian, &n); err != nil || n == 0 || n > maxHeaderBytes {
		return fail(CodeProtocol)
	}
	raw, err := io.ReadAll(io.LimitReader(r, int64(n)))
	if err != nil || len(raw) != int(n) {
		return fail(CodeProtocol)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil || dec.More() {
		return fail(CodeProtocol)
	}
	return nil
}

// strictDecode decodes raw strictly into v (a header field whose shape
// depends on another field); a problem is helper.bad_args.
func strictDecode(raw json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil || dec.More() {
		return fail(CodeBadArgs)
	}
	return nil
}

// extractHeader is extract's header. Limits are optional (zero: the
// native pkgfmt.DefaultLimits).
type extractHeader struct {
	Format  string         `json:"format"`
	Entries []pkgfmt.Entry `json:"entries"`
	Limits  *wireLimits    `json:"limits,omitempty"`
}

type wireLimits struct {
	MaxEntries       int   `json:"max_entries"`
	MaxUnpackedBytes int64 `json:"max_unpacked_bytes"`
}

// assembleHeader is assemble's header: each staged model file (by manifest
// index) and the rel_path it becomes.
type assembleHeader struct {
	Files []assembleFile `json:"files"`
}

type assembleFile struct {
	Index   int    `json:"index"`
	RelPath string `json:"rel_path"`
}

// Verification and removal modes.
const (
	modeSnapshot = "snapshot"
	modeArchive  = "archive"
)

// packageHeader is the header of verify and remove: mode, and entries as
// []install.SnapshotEntry (snapshot) or []archiveFile (archive). verify also
// takes the hash cache.
type packageHeader struct {
	Mode    string          `json:"mode"`
	Entries json.RawMessage `json:"entries"`
	Cache   []StatKey       `json:"cache,omitempty"`
}

// archiveFile is one file of a script-less package's archive file list
// (install.RecordFile).
type archiveFile struct {
	RelPath    string `json:"rel_path"`
	Size       int64  `json:"size"`
	SHA256     string `json:"sha256"`
	Executable bool   `json:"executable,omitempty"`
}
