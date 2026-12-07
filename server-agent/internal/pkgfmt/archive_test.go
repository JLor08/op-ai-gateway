// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package pkgfmt

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fixtureEntry struct {
	name     string
	typ      byte // tar type flag; '0' regular, '5' dir, '2' symlink, ...
	mode     int64
	body     string
	linkname string
}

func reg(name, body string) fixtureEntry {
	return fixtureEntry{name: name, typ: tar.TypeReg, body: body, mode: 0o644}
}

func buildZip(t *testing.T, entries []fixtureEntry) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Store}
		mode := os.FileMode(e.mode)
		switch e.typ {
		case tar.TypeDir:
			h.SetMode(mode | os.ModeDir)
		case tar.TypeSymlink:
			h.SetMode(mode | os.ModeSymlink)
		case tar.TypeChar:
			h.SetMode(mode | os.ModeDevice | os.ModeCharDevice)
		case tar.TypeFifo:
			h.SetMode(mode | os.ModeNamedPipe)
		default:
			h.SetMode(mode)
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		body := e.body
		if e.typ == tar.TypeSymlink {
			body = e.linkname
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "a.zip")
	if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func tarGzBytes(t *testing.T, entries []fixtureEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: e.mode, Linkname: e.linkname}
		if e.typ == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if e.typ == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func buildTarGz(t *testing.T, entries []fixtureEntry) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "a.tar.gz")
	if err := os.WriteFile(p, tarGzBytes(t, entries), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	var ae *ArchiveError
	if !errors.As(err, &ae) {
		t.Fatalf("error = %v, want *ArchiveError %s", err, code)
	}
	if ae.Code != code {
		t.Fatalf("code = %q (%v), want %q", ae.Code, err, code)
	}
}

func TestInspectRefusesHostileArchives(t *testing.T) {
	big := func(n int) []fixtureEntry {
		es := make([]fixtureEntry, n)
		for i := range es {
			es[i] = reg(fmt.Sprintf("f%d", i), "")
		}
		return es
	}
	cases := []struct {
		name    string
		entries []fixtureEntry
		code    string
		zipToo  bool // the case is expressible in zip as well
	}{
		{"symlink", []fixtureEntry{{name: "l", typ: tar.TypeSymlink, linkname: "/etc/passwd", mode: 0o777}}, "archive.symlink", true},
		{"hardlink", []fixtureEntry{reg("a", "x"), {name: "h", typ: tar.TypeLink, linkname: "a", mode: 0o644}}, "archive.special_file", false},
		{"chardev", []fixtureEntry{{name: "c", typ: tar.TypeChar, mode: 0o644}}, "archive.special_file", true},
		{"fifo", []fixtureEntry{{name: "p", typ: tar.TypeFifo, mode: 0o644}}, "archive.special_file", true},
		{"dotdot", []fixtureEntry{reg("../x", "x")}, "archive.unsafe_path", true},
		{"absolute", []fixtureEntry{reg("/x", "x")}, "archive.unsafe_path", true},
		{"windows drive backslash", []fixtureEntry{reg(`C:\x`, "x")}, "archive.unsafe_path", true},
		{"drive slash", []fixtureEntry{reg("c:/x", "x")}, "archive.unsafe_path", true},
		{"backslash", []fixtureEntry{reg(`a\b`, "x")}, "archive.unsafe_path", true},
		{"nested dotdot", []fixtureEntry{reg("a/../../b", "x")}, "archive.unsafe_path", true},
		{"inner dotdot", []fixtureEntry{reg("a/../b", "x")}, "archive.unsafe_path", true},
		{"nul byte", []fixtureEntry{reg("a\x00b", "x")}, "archive.unsafe_path", true},
		{"case duplicate", []fixtureEntry{reg("A.dll", "1"), reg("a.dll", "2")}, "archive.duplicate", true},
		{"exact duplicate", []fixtureEntry{reg("a", "1"), reg("a", "2")}, "archive.duplicate", true},
		{"file then dir child", []fixtureEntry{reg("lib", "1"), reg("lib/x", "2")}, "archive.duplicate", true},
		{"dir child then file", []fixtureEntry{reg("lib/x", "2"), reg("lib", "1")}, "archive.duplicate", true},
		{"case dir conflict", []fixtureEntry{reg("Lib/x", "1"), reg("lib/y", "2")}, "archive.duplicate", true},
		{"too many entries", big(DefaultLimits.MaxEntries + 1), "archive.too_many_entries", true},
	}
	for _, c := range cases {
		if c.name != "nul byte" { // the tar writer refuses to encode a NUL
			t.Run("tar.gz/"+c.name, func(t *testing.T) {
				p := buildTarGz(t, c.entries)
				_, err := Inspect(p, FormatTarGz, DefaultLimits)
				wantCode(t, err, c.code)
			})
		}
		if !c.zipToo {
			continue
		}
		t.Run("zip/"+c.name, func(t *testing.T) {
			p := buildZip(t, c.entries)
			_, err := Inspect(p, FormatZip, DefaultLimits)
			wantCode(t, err, c.code)
		})
	}

	t.Run("accepts exactly MaxEntries", func(t *testing.T) {
		p := buildTarGz(t, big(DefaultLimits.MaxEntries))
		if _, err := Inspect(p, FormatTarGz, DefaultLimits); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("unknown format", func(t *testing.T) {
		p := buildTarGz(t, []fixtureEntry{reg("a", "x")})
		_, err := Inspect(p, "rar", DefaultLimits)
		wantCode(t, err, "archive.format")
	})

	t.Run("truncated gzip", func(t *testing.T) {
		raw := tarGzBytes(t, []fixtureEntry{reg("a", strings.Repeat("0123456789abcdef", 1<<14))})
		p := filepath.Join(t.TempDir(), "t.tar.gz")
		if err := os.WriteFile(p, raw[:len(raw)/2], 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Inspect(p, FormatTarGz, DefaultLimits)
		wantCode(t, err, "archive.corrupt")
	})

	t.Run("not gzip", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "n.tar.gz")
		if err := os.WriteFile(p, []byte("plain text, not gzip"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Inspect(p, FormatTarGz, DefaultLimits)
		wantCode(t, err, "archive.corrupt")
	})

	t.Run("not zip", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "n.zip")
		if err := os.WriteFile(p, []byte("plain text, not a zip"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Inspect(p, FormatZip, DefaultLimits)
		wantCode(t, err, "archive.corrupt")
	})

	t.Run("tar.gz too large while decompressing", func(t *testing.T) {
		p := buildTarGz(t, []fixtureEntry{reg("a", strings.Repeat("z", 5000))})
		_, err := Inspect(p, FormatTarGz, Limits{MaxEntries: 10, MaxUnpackedBytes: 4096})
		wantCode(t, err, "archive.too_large")
	})

	t.Run("running total across entries", func(t *testing.T) {
		p := buildTarGz(t, []fixtureEntry{reg("a", strings.Repeat("z", 3000)), reg("b", strings.Repeat("z", 3000))})
		_, err := Inspect(p, FormatTarGz, Limits{MaxEntries: 10, MaxUnpackedBytes: 4096})
		wantCode(t, err, "archive.too_large")
	})

	t.Run("zip header lies about size", func(t *testing.T) {
		// The headers claim 1 KiB; the deflate stream inflates to 1 MiB.
		payload := bytes.Repeat([]byte{0}, 1<<20)
		var comp bytes.Buffer
		fw, err := flate.NewWriter(&comp, flate.BestCompression)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write(payload); err != nil {
			t.Fatal(err)
		}
		if err := fw.Close(); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, err := zw.CreateRaw(&zip.FileHeader{
			Name:               "bomb",
			Method:             zip.Deflate,
			CRC32:              crc32.ChecksumIEEE(payload),
			CompressedSize64:   uint64(comp.Len()),
			UncompressedSize64: 1024,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(comp.Bytes()); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(t.TempDir(), "bomb.zip")
		if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err = Inspect(p, FormatZip, Limits{MaxEntries: 10, MaxUnpackedBytes: 64 << 10})
		wantCode(t, err, "archive.too_large")
	})

	t.Run("error does not leak archive path", func(t *testing.T) {
		p := buildTarGz(t, []fixtureEntry{{name: "l", typ: tar.TypeSymlink, linkname: "x", mode: 0o777}})
		_, err := Inspect(p, FormatTarGz, DefaultLimits)
		if err == nil || strings.Contains(err.Error(), filepath.Dir(p)) {
			t.Fatalf("error %v leaks the archive path", err)
		}
		_, err = Inspect(filepath.Join(t.TempDir(), "missing.zip"), FormatZip, DefaultLimits)
		if err == nil || strings.Contains(err.Error(), "missing.zip") {
			t.Fatalf("missing-file error %v leaks the archive path", err)
		}
	})
}

func TestInspectListsEntriesWithHashesAndExecBit(t *testing.T) {
	exe := strings.Repeat("exe-bytes ", 100)
	txt := "hello"
	entries := []fixtureEntry{
		{name: "bin/", typ: tar.TypeDir, mode: 0o755},
		{name: "bin/server", typ: tar.TypeReg, mode: 0o755, body: exe},
		{name: "./README.txt", typ: tar.TypeReg, mode: 0o644, body: txt},
	}
	sum := func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
	for format, build := range map[string]func(*testing.T, []fixtureEntry) string{FormatZip: buildZip, FormatTarGz: buildTarGz} {
		t.Run(format, func(t *testing.T) {
			l, err := Inspect(build(t, entries), format, DefaultLimits)
			if err != nil {
				t.Fatal(err)
			}
			if l.Format != format {
				t.Errorf("Format = %q", l.Format)
			}
			if want := int64(len(exe) + len(txt)); l.UnpackedBytes != want {
				t.Errorf("UnpackedBytes = %d, want %d", l.UnpackedBytes, want)
			}
			if len(l.Entries) != 3 {
				t.Fatalf("entries = %+v", l.Entries)
			}
			byPath := map[string]Entry{}
			for _, e := range l.Entries {
				byPath[e.Path] = e
			}
			if d := byPath["bin"]; !d.Dir || d.Size != 0 || d.SHA256 != "" {
				t.Errorf("dir entry = %+v", d)
			}
			s := byPath["bin/server"]
			if s.Dir || !s.Executable || s.Size != int64(len(exe)) || s.SHA256 != sum(exe) || s.CRC32 != crc32.ChecksumIEEE([]byte(exe)) {
				t.Errorf("server entry = %+v", s)
			}
			r := byPath["README.txt"]
			if r.Executable || r.Size != int64(len(txt)) || r.SHA256 != sum(txt) {
				t.Errorf("README entry = %+v (paths must be cleaned)", r)
			}
		})
	}
}
