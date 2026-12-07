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
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func tarBytes(t *testing.T, entries []fixtureEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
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
	return buf.Bytes()
}

func gzipBytes(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func tarGzBytes(t *testing.T, entries []fixtureEntry) []byte {
	t.Helper()
	return gzipBytes(t, tarBytes(t, entries))
}

// rawTarHeader hand-builds a 512-byte ustar header (the Go writer refuses
// some of the hostile shapes the tests need).
func rawTarHeader(name string, flag byte, size int64, mode int64) []byte {
	return rawTarHeaderMagic(name, flag, size, mode, "ustar\x0000")
}

func rawTarHeaderMagic(name string, flag byte, size, mode int64, magic string) []byte {
	h := make([]byte, 512)
	copy(h[0:], name)
	copy(h[100:], fmt.Sprintf("%07o\x00", mode))
	copy(h[108:], "0000000\x00")
	copy(h[116:], "0000000\x00")
	copy(h[124:], fmt.Sprintf("%011o\x00", size))
	copy(h[136:], "00000000000\x00")
	copy(h[148:], "        ")
	h[156] = flag
	copy(h[257:], magic)
	sum := 0
	for _, b := range h {
		sum += int(b)
	}
	copy(h[148:], fmt.Sprintf("%06o\x00 ", sum))
	return h
}

func padBlock(b []byte) []byte {
	if r := len(b) % 512; r != 0 {
		b = append(b, make([]byte, 512-r)...)
	}
	return b
}

// paxRecord encodes one pax extended-header record "<len> key=value\n".
func paxRecord(key, value string) string {
	rest := " " + key + "=" + value + "\n"
	n := len(rest)
	for {
		total := len(fmt.Sprint(n)) + len(rest)
		if total == n {
			break
		}
		n = total
	}
	return fmt.Sprintf("%d%s", n, rest)
}

func finishTar(b []byte) []byte { return append(b, make([]byte, 1024)...) }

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
		{"control byte", []fixtureEntry{reg("a\x01b", "x")}, "archive.unsafe_path", true},
		{"del byte", []fixtureEntry{reg("a\x7fb", "x")}, "archive.unsafe_path", true},
		{"unicode sigma", []fixtureEntry{reg("σ.dll", "1")}, "archive.unsafe_path", true},
		{"unicode final sigma", []fixtureEntry{reg("ς.dll", "1")}, "archive.unsafe_path", true},
		{"unicode micro", []fixtureEntry{reg("\u00b5", "1"), reg("\u03bc", "2")}, "archive.unsafe_path", true},
		{"unicode nfd", []fixtureEntry{reg("e\u0301", "1"), reg("\u00e9", "2")}, "archive.unsafe_path", true},
		{"windows device", []fixtureEntry{reg("CON", "x")}, "archive.unsafe_path", true},
		{"windows device ext", []fixtureEntry{reg("x/aux.txt", "x")}, "archive.unsafe_path", true},
		{"windows colon", []fixtureEntry{reg("x/C:y", "x")}, "archive.unsafe_path", true},
		{"trailing dot", []fixtureEntry{reg("a.", "x")}, "archive.unsafe_path", true},
		{"trailing space", []fixtureEntry{reg("a ", "x")}, "archive.unsafe_path", true},
		{"over-long name", []fixtureEntry{reg(strings.Repeat("a", 5000), "x")}, "archive.unsafe_path", true},
		{"too deep", []fixtureEntry{reg(strings.Repeat("a/", 65)+"a", "x")}, "archive.unsafe_path", true},
		{"block device", []fixtureEntry{{name: "b", typ: tar.TypeBlock, mode: 0o644}}, "archive.special_file", false},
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

	t.Run("long name is not quadratic", func(t *testing.T) {
		p := buildTarGz(t, []fixtureEntry{reg(strings.Repeat("a/", 40000)+"a", "x")})
		start := time.Now()
		_, err := Inspect(p, FormatTarGz, DefaultLimits)
		wantCode(t, err, "archive.unsafe_path")
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("took %v", d)
		}
	})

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

func TestInspectHardening(t *testing.T) {
	writeTemp := func(t *testing.T, name string, b []byte) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	tgz := func(t *testing.T, b []byte) string { return writeTemp(t, "a.tar.gz", b) }
	good := tarGzBytes(t, []fixtureEntry{reg("a", strings.Repeat("hello ", 1000))})

	t.Run("pax sparse is refused", func(t *testing.T) {
		// GNU pax sparse format 0.0: the reader expands it transparently and
		// reports a regular file of the real (here 100 MB) size.
		pax := paxRecord("GNU.sparse.size", "100000000") + paxRecord("GNU.sparse.numblocks", "1") +
			paxRecord("GNU.sparse.offset", "0") + paxRecord("GNU.sparse.numbytes", "5")
		var b []byte
		b = append(b, rawTarHeader("PaxHeaders/big", 'x', int64(len(pax)), 0o644)...)
		b = append(b, padBlock([]byte(pax))...)
		b = append(b, rawTarHeader("big", '0', 5, 0o644)...)
		b = append(b, padBlock([]byte("hello"))...)
		_, err := Inspect(tgz(t, gzipBytes(t, finishTar(b))), FormatTarGz, DefaultLimits)
		wantCode(t, err, "archive.special_file")
	})

	t.Run("gnu sparse type is refused", func(t *testing.T) {
		b := append(rawTarHeaderMagic("s", 'S', 0, 0o644, "ustar  \x00"), finishTar(nil)...)
		_, err := Inspect(tgz(t, gzipBytes(t, b)), FormatTarGz, DefaultLimits)
		wantCode(t, err, "archive.special_file")
	})

	t.Run("tar directory with data", func(t *testing.T) {
		b := append(rawTarHeader("d/", '5', 10, 0o755), finishTar(nil)...)
		_, err := Inspect(tgz(t, gzipBytes(t, b)), FormatTarGz, DefaultLimits)
		wantCode(t, err, "archive.corrupt")
	})

	gzCases := map[string]func() []byte{
		"truncated trailer": func() []byte { return good[:len(good)-4] },
		"bad crc": func() []byte {
			b := bytes.Clone(good)
			b[len(b)-8] ^= 0xff
			return b
		},
		"bad isize": func() []byte {
			b := bytes.Clone(good)
			b[len(b)-1] ^= 0xff
			return b
		},
		"appended garbage":   func() []byte { return append(bytes.Clone(good), "garbage"...) },
		"second gzip member": func() []byte { return append(bytes.Clone(good), good...) },
		"second tar in same gzip": func() []byte {
			return gzipBytes(t, append(tarBytes(t, []fixtureEntry{reg("a", "1")}), tarBytes(t, []fixtureEntry{reg("b", "2")})...))
		},
	}
	for name, mk := range gzCases {
		t.Run("gzip "+name, func(t *testing.T) {
			_, err := Inspect(tgz(t, mk()), FormatTarGz, DefaultLimits)
			wantCode(t, err, "archive.corrupt")
		})
	}

	t.Run("zero padding after end marker is fine", func(t *testing.T) {
		raw := append(tarBytes(t, []fixtureEntry{reg("a", "1")}), make([]byte, 8192)...)
		if _, err := Inspect(tgz(t, gzipBytes(t, raw)), FormatTarGz, DefaultLimits); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("pax global header is skipped and counted", func(t *testing.T) {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeXGlobalHeader, Name: "pax_global_header", PAXRecords: map[string]string{"comment": "c"}}); err != nil {
			t.Fatal(err)
		}
		for _, n := range []string{"a", "b"} {
			if err := tw.WriteHeader(&tar.Header{Name: n, Typeflag: tar.TypeReg, Mode: 0o644}); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		p := tgz(t, gzipBytes(t, buf.Bytes()))
		l, err := Inspect(p, FormatTarGz, Limits{MaxEntries: 3, MaxUnpackedBytes: 1 << 20})
		if err != nil || len(l.Entries) != 2 {
			t.Fatalf("listing %+v err %v", l.Entries, err)
		}
		_, err = Inspect(p, FormatTarGz, Limits{MaxEntries: 2, MaxUnpackedBytes: 1 << 20})
		wantCode(t, err, "archive.too_many_entries")
	})

	t.Run("dot root entry is skipped and counted", func(t *testing.T) {
		p := buildTarGz(t, []fixtureEntry{{name: "./", typ: tar.TypeDir, mode: 0o755}, reg("a", "1")})
		l, err := Inspect(p, FormatTarGz, Limits{MaxEntries: 2, MaxUnpackedBytes: 1 << 20})
		if err != nil || len(l.Entries) != 1 {
			t.Fatalf("listing %+v err %v", l.Entries, err)
		}
		_, err = Inspect(p, FormatTarGz, Limits{MaxEntries: 1, MaxUnpackedBytes: 1 << 20})
		wantCode(t, err, "archive.too_many_entries")
	})

	t.Run("repeated directory is listed once", func(t *testing.T) {
		p := buildTarGz(t, []fixtureEntry{{name: "d/", typ: tar.TypeDir, mode: 0o755}, {name: "d", typ: tar.TypeDir, mode: 0o755}, reg("d/x", "1")})
		l, err := Inspect(p, FormatTarGz, DefaultLimits)
		if err != nil || len(l.Entries) != 2 {
			t.Fatalf("listing %+v err %v", l.Entries, err)
		}
	})

	t.Run("max int64 limit does not overflow", func(t *testing.T) {
		p := buildTarGz(t, []fixtureEntry{reg("a", "12345")})
		l, err := Inspect(p, FormatTarGz, Limits{MaxEntries: 10, MaxUnpackedBytes: math.MaxInt64})
		if err != nil || l.UnpackedBytes != 5 {
			t.Fatalf("listing %+v err %v", l, err)
		}
	})

	t.Run("zip crc mismatch", func(t *testing.T) {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, err := zw.CreateRaw(&zip.FileHeader{Name: "a", Method: zip.Store, CRC32: 0xdeadbeef, CompressedSize64: 5, UncompressedSize64: 5})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte("hello"))
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		_, err = Inspect(writeTemp(t, "a.zip", buf.Bytes()), FormatZip, DefaultLimits)
		wantCode(t, err, "archive.corrupt")
	})

	t.Run("zip directory with data", func(t *testing.T) {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, err := zw.CreateRaw(&zip.FileHeader{Name: "d/", Method: zip.Store, CRC32: crc32.ChecksumIEEE([]byte("hello")), CompressedSize64: 5, UncompressedSize64: 5})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte("hello"))
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		_, err = Inspect(writeTemp(t, "a.zip", buf.Bytes()), FormatZip, DefaultLimits)
		wantCode(t, err, "archive.corrupt")
	})

	t.Run("zip local header differs from central directory", func(t *testing.T) {
		p := buildZip(t, []fixtureEntry{reg("aaaa", "x")})
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		i := bytes.Index(raw, []byte("aaaa"))
		if i != 30 {
			t.Fatalf("local name at %d", i)
		}
		copy(raw[i:], "../a")
		_, err = Inspect(writeTemp(t, "a.zip", raw), FormatZip, DefaultLimits)
		wantCode(t, err, "archive.corrupt")
	})

	patchBoth := func(raw []byte, flags, method int) []byte {
		// local header at 0 (flags @6, method @8); central header found by signature.
		c := bytes.Index(raw, []byte{0x50, 0x4b, 0x01, 0x02})
		for _, off := range []int{0, c} {
			fo, mo := off+6, off+8
			if off == c {
				fo, mo = off+8, off+10
			}
			if flags >= 0 {
				raw[fo] |= byte(flags)
			}
			if method >= 0 {
				raw[mo], raw[mo+1] = byte(method), byte(method>>8)
			}
		}
		return raw
	}
	t.Run("zip encrypted entry", func(t *testing.T) {
		raw, _ := os.ReadFile(buildZip(t, []fixtureEntry{reg("a", "x")}))
		_, err := Inspect(writeTemp(t, "a.zip", patchBoth(raw, 1, -1)), FormatZip, DefaultLimits)
		wantCode(t, err, "archive.format")
	})
	t.Run("zip unsupported method", func(t *testing.T) {
		raw, _ := os.ReadFile(buildZip(t, []fixtureEntry{reg("a", "x")}))
		_, err := Inspect(writeTemp(t, "a.zip", patchBoth(raw, -1, 99)), FormatZip, DefaultLimits)
		wantCode(t, err, "archive.format")
	})
}
