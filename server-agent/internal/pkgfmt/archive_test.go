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
	"encoding/binary"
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

type hostileCase struct {
	name    string
	entries []fixtureEntry
	code    string
	zipToo  bool // the case is expressible in zip as well
}

func big(n int) []fixtureEntry {
	es := make([]fixtureEntry, n)
	for i := range es {
		es[i] = reg(fmt.Sprintf("f%d", i), "")
	}
	return es
}

// hostileCases are the refusal fixtures shared by the Inspect and Extract tests.
func hostileCases() []hostileCase {
	return []hostileCase{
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
}

func TestInspectRefusesHostileArchives(t *testing.T) {
	cases := hostileCases()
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
		p := lyingBombZip(t)
		_, err := Inspect(p, FormatZip, Limits{MaxEntries: 10, MaxUnpackedBytes: 64 << 10})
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

// ---- hand-built zip fixtures ----

type zipVals struct {
	crc    uint32
	cs, us uint64
}

type rawEntry struct {
	name, localName string
	flags           uint16
	body            []byte // bytes after the local header (stored data)
	central, local  zipVals
	desc            []byte // data descriptor bytes following the body
	localExtra      []byte
	centralExtra    []byte
	method          uint16
	hasCentralOff   bool
	centralOff      uint64
	comment         []byte // central record comment
	madeBy          uint16 // central "version made by"; 0 means 45 (MS-DOS)
	extAttrs        uint32
}

func newRaw(name string, data []byte) rawEntry {
	v := zipVals{crc32.ChecksumIEEE(data), uint64(len(data)), uint64(len(data))}
	return rawEntry{name: name, localName: name, body: data, central: v, local: v}
}

func le16(v uint16) []byte { return binary.LittleEndian.AppendUint16(nil, v) }
func le32(v uint32) []byte { return binary.LittleEndian.AppendUint32(nil, v) }
func le64(v uint64) []byte { return binary.LittleEndian.AppendUint64(nil, v) }
func cat(parts ...[]byte) []byte {
	return bytes.Join(parts, nil)
}
func extra(id uint16, data []byte) []byte { return cat(le16(id), le16(uint16(len(data))), data) }

type zipOpts struct {
	zip64, sizeTrigger bool
	cdPad              []byte // bytes inside the central directory after the last record (counted in its size)
	trailer            []byte // bytes after the end record
	comment            []byte // end record comment
}

func localBytes(e rawEntry, zip64 bool) []byte {
	lcs, lus, lex := uint32(e.local.cs), uint32(e.local.us), e.localExtra
	if zip64 {
		lcs, lus = 0xffffffff, 0xffffffff
		lex = cat(lex, extra(extraZip64, cat(le64(e.local.us), le64(e.local.cs))))
	}
	return cat(le32(sigLocal), le16(45), le16(e.flags), le16(e.method), le32(0), le32(e.local.crc), le32(lcs), le32(lus),
		le16(uint16(len(e.localName))), le16(uint16(len(lex))), []byte(e.localName), lex)
}

func centralBytes(e rawEntry, zip64 bool, off uint64) []byte {
	ccs, cus, cex, coff := uint32(e.central.cs), uint32(e.central.us), e.centralExtra, uint32(off)
	if zip64 {
		ccs, cus, coff = 0xffffffff, 0xffffffff, 0xffffffff
		cex = cat(cex, extra(extraZip64, cat(le64(e.central.us), le64(e.central.cs), le64(off))))
	}
	madeBy := e.madeBy
	if madeBy == 0 {
		madeBy = 45
	}
	return cat(le32(sigCentral), le16(madeBy), le16(45), le16(e.flags), le16(e.method), le32(0), le32(e.central.crc), le32(ccs), le32(cus),
		le16(uint16(len(e.name))), le16(uint16(len(cex))), le16(uint16(len(e.comment))), le16(0), le16(0), le32(e.extAttrs), le32(coff),
		[]byte(e.name), cex, e.comment)
}

// rawZip lays out the entries; zip64 uses 0xFFFFFFFF markers with zip64
// extras, zip64 end records and a locator; sizeTrigger puts 0xFFFF into the
// EOCD directory size (the second zip64 trigger of archive/zip).
func rawZip(entries []rawEntry, zip64, sizeTrigger bool) []byte {
	return rawZipOpts(entries, zipOpts{zip64: zip64, sizeTrigger: sizeTrigger})
}

func rawZipOpts(entries []rawEntry, o zipOpts) []byte {
	var out, cd []byte
	for _, e := range entries {
		off := uint64(len(out))
		if e.hasCentralOff {
			cdOffOverride := e.centralOff
			cd = cat(cd, centralBytes(e, o.zip64, cdOffOverride))
		} else {
			cd = cat(cd, centralBytes(e, o.zip64, off))
		}
		out = cat(out, localBytes(e, o.zip64), e.body, e.desc)
	}
	cd = cat(cd, o.cdPad)
	cdOff := uint64(len(out))
	out = cat(out, cd)
	n := uint16(len(entries))
	com := cat(le16(uint16(len(o.comment))), o.comment)
	if !o.zip64 {
		return cat(out, le32(sigEOCD), le16(0), le16(0), le16(n), le16(n), le32(uint32(len(cd))), le32(uint32(cdOff)), com, o.trailer)
	}
	end64 := uint64(len(out))
	out = cat(out, le32(sigEOCD64), le64(44), le16(45), le16(45), le32(0), le32(0), le64(uint64(n)), le64(uint64(n)), le64(uint64(len(cd))), le64(cdOff),
		le32(sigLoc64), le32(0), le64(end64), le32(1))
	if o.sizeTrigger {
		return cat(out, le32(sigEOCD), le16(0), le16(0), le16(n), le16(n), le32(0xffff), le32(uint32(cdOff)), com, o.trailer)
	}
	return cat(out, le32(sigEOCD), le16(0), le16(0), le16(0xffff), le16(0xffff), le32(uint32(len(cd))), le32(0xffffffff), com, o.trailer)
}

// padCentralTo pads e's central extra field so that its zip64 central record
// is exactly n bytes long.
func padCentralTo(e rawEntry, n int) rawEntry {
	have := len(centralBytes(e, true, 0))
	e.centralExtra = cat(e.centralExtra, extra(0xcafe, make([]byte, n-have-4)))
	return e
}

func TestInspectZipStructure(t *testing.T) {
	hello := []byte("hello")
	write := func(t *testing.T, b []byte) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "a.zip")
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	inspect := func(t *testing.T, b []byte) (Listing, error) {
		t.Helper()
		return Inspect(write(t, b), FormatZip, DefaultLimits)
	}
	mustPass := func(t *testing.T, b []byte) {
		t.Helper()
		l, err := inspect(t, b)
		if err != nil || len(l.Entries) != 1 || l.Entries[0].Path != "a" || l.Entries[0].Size != 5 {
			t.Fatalf("listing %+v err %v", l.Entries, err)
		}
	}

	t.Run("plain raw zip passes", func(t *testing.T) { mustPass(t, rawZip([]rawEntry{newRaw("a", hello)}, false, false)) })
	t.Run("zip64 archive passes (records trigger)", func(t *testing.T) { mustPass(t, rawZip([]rawEntry{newRaw("a", hello)}, true, false)) })
	t.Run("zip64 archive passes (directory size trigger)", func(t *testing.T) {
		// The directory is exactly 0xFFFF bytes, so the 32-bit size agrees
		// with the zip64 record and still fires archive/zip's trigger.
		mustPass(t, rawZip([]rawEntry{padCentralTo(newRaw("a", hello), 0xffff)}, true, true))
	})
	t.Run("zip64 local name differs", func(t *testing.T) {
		e := newRaw("aaa", hello)
		e.localName = "../"
		_, err := inspect(t, rawZip([]rawEntry{e}, true, true))
		wantCode(t, err, "archive.corrupt")
	})

	t.Run("descriptor without signature passes", func(t *testing.T) {
		e := newRaw("a", hello)
		e.flags, e.local = flagDataDescr, zipVals{}
		e.desc = cat(le32(e.central.crc), le32(5), le32(5))
		mustPass(t, rawZip([]rawEntry{e}, false, false))
	})
	t.Run("descriptor with signature passes", func(t *testing.T) {
		e := newRaw("a", hello)
		e.flags, e.local = flagDataDescr, zipVals{}
		e.desc = cat(le32(sigDescriptor), le32(e.central.crc), le32(5), le32(5))
		mustPass(t, rawZip([]rawEntry{e}, false, false))
	})
	t.Run("descriptor with wrong crc", func(t *testing.T) {
		e := newRaw("a", hello)
		e.flags, e.local = flagDataDescr, zipVals{}
		e.desc = cat(le32(1), le32(5), le32(5))
		_, err := inspect(t, rawZip([]rawEntry{e}, false, false))
		wantCode(t, err, "archive.corrupt")
	})
	t.Run("go writer zip with descriptors passes", func(t *testing.T) {
		l, err := Inspect(buildZip(t, []fixtureEntry{{name: "d/", typ: tar.TypeDir, mode: 0o755}, reg("d/x", "xx"), reg("y", "yyy")}), FormatZip, DefaultLimits)
		if err != nil || len(l.Entries) != 3 {
			t.Fatalf("listing %+v err %v", l.Entries, err)
		}
	})

	t.Run("go writer deflate zip with descriptors passes", func(t *testing.T) {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		for name, body := range map[string]string{"bin/server": strings.Repeat("ELF ", 4000), "README.txt": "PK\x07\x08 inside deflate is fine"} {
			w, err := zw.Create(name) // Deflate, sizes in a data descriptor
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write([]byte(body)); err != nil {
				t.Fatal(err)
			}
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		l, err := inspect(t, buf.Bytes())
		if err != nil || len(l.Entries) != 2 {
			t.Fatalf("listing %+v err %v", l.Entries, err)
		}
	})

	t.Run("prepended data", func(t *testing.T) {
		_, err := inspect(t, cat([]byte("MZ-stub-0123456789"), rawZip([]rawEntry{newRaw("a", hello)}, false, false)))
		wantCode(t, err, "archive.corrupt")
	})
	t.Run("prepended data on a zip64 archive", func(t *testing.T) {
		_, err := inspect(t, cat([]byte("MZ-stub-0123456789"), rawZip([]rawEntry{newRaw("a", hello)}, true, true)))
		wantCode(t, err, "archive.corrupt")
	})
	t.Run("gap between entries", func(t *testing.T) {
		e1 := newRaw("a", hello)
		e1.body = cat(hello, []byte("GAP"))
		e1.central.cs = 5
		_, err := inspect(t, rawZip([]rawEntry{e1}, false, false))
		wantCode(t, err, "archive.corrupt")
	})

	t.Run("sizes-zero smuggling", func(t *testing.T) {
		inner := cat(le32(sigLocal), le16(20), le16(0), le16(0), le32(0), le32(crc32.ChecksumIEEE(hello)), le32(5), le32(5),
			le16(7), le16(0), []byte("../evil"), hello)
		e := newRaw("a", inner)
		e.local = zipVals{} // local says nothing, no descriptor flag
		_, err := inspect(t, rawZip([]rawEntry{e}, false, false))
		wantCode(t, err, "archive.corrupt")
	})

	t.Run("empty root directory entry is skipped", func(t *testing.T) {
		l, err := inspect(t, rawZip([]rawEntry{newRaw("./", nil), newRaw("a", hello)}, false, false))
		if err != nil || len(l.Entries) != 1 || l.Entries[0].Path != "a" {
			t.Fatalf("listing %+v err %v", l.Entries, err)
		}
	})
	t.Run("root entry file named dot", func(t *testing.T) {
		_, err := inspect(t, rawZip([]rawEntry{newRaw(".", hello)}, false, false))
		wantCode(t, err, "archive.unsafe_path")
	})
	t.Run("root entry whose local header says ../evil", func(t *testing.T) {
		for _, body := range [][]byte{hello, nil} {
			e := newRaw("./", body)
			e.localName = "../evil" // different length, headers disagree
			_, err := inspect(t, rawZip([]rawEntry{e}, false, false))
			wantCode(t, err, "archive.corrupt")
		}
	})

	t.Run("unicode path extra field", func(t *testing.T) {
		e := newRaw("a", hello)
		x := extra(extraUnicodePt, cat([]byte{1}, le32(0), []byte("../evil")))
		e.localExtra, e.centralExtra = x, x
		_, err := inspect(t, rawZip([]rawEntry{e}, false, false))
		wantCode(t, err, "archive.unsafe_path")
	})
	t.Run("unicode path extra field only in central", func(t *testing.T) {
		e := newRaw("a", hello)
		e.centralExtra = extra(extraUnicodePt, cat([]byte{1}, le32(0), []byte("../evil")))
		_, err := inspect(t, rawZip([]rawEntry{e}, false, false))
		wantCode(t, err, "archive.unsafe_path")
	})
}

func TestInspectMiscHardening(t *testing.T) {
	for _, n := range []string{"a<b", "a>b", `a"b`, "a|b", "a?b", "a*b"} {
		t.Run("forbidden char "+n, func(t *testing.T) {
			_, err := Inspect(buildTarGz(t, []fixtureEntry{reg(n, "x")}), FormatTarGz, DefaultLimits)
			wantCode(t, err, "archive.unsafe_path")
		})
	}
	t.Run("tar root entry with data", func(t *testing.T) {
		raw := finishTar(append(rawTarHeader("./", '0', 1, 0o644), padBlock([]byte("x"))...))
		p := filepath.Join(t.TempDir(), "r.tar.gz")
		if err := os.WriteFile(p, gzipBytes(t, raw), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Inspect(p, FormatTarGz, DefaultLimits)
		wantCode(t, err, "archive.unsafe_path")
		_, err = Inspect(buildTarGz(t, []fixtureEntry{reg(".", "x")}), FormatTarGz, DefaultLimits)
		wantCode(t, err, "archive.unsafe_path")
	})
	t.Run("tar file name ending in slash", func(t *testing.T) {
		raw := finishTar(append(rawTarHeader("a/", '0', 1, 0o644), padBlock([]byte("x"))...))
		p := filepath.Join(t.TempDir(), "r.tar.gz")
		if err := os.WriteFile(p, gzipBytes(t, raw), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Inspect(p, FormatTarGz, DefaultLimits)
		wantCode(t, err, "archive.unsafe_path")
	})
	t.Run("gzip cut by 20 bytes", func(t *testing.T) {
		good := tarGzBytes(t, []fixtureEntry{reg("a", strings.Repeat("hello ", 1000))})
		p := filepath.Join(t.TempDir(), "c.tar.gz")
		if err := os.WriteFile(p, good[:len(good)-20], 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Inspect(p, FormatTarGz, DefaultLimits)
		wantCode(t, err, "archive.corrupt")
	})
	t.Run("error entry name is truncated", func(t *testing.T) {
		n := "dir/" + strings.Repeat("a", 3000) + ".dll"
		_, err := Inspect(buildTarGz(t, []fixtureEntry{reg(n, "1"), reg(strings.ToUpper(n), "2")}), FormatTarGz, DefaultLimits)
		wantCode(t, err, "archive.duplicate")
		if len(err.Error()) > 400 {
			t.Fatalf("error is %d bytes", len(err.Error()))
		}
	})
}

func TestInspectZipHiddenStructures(t *testing.T) {
	hello := []byte("hello")
	inspect := func(t *testing.T, b []byte) error {
		t.Helper()
		p := filepath.Join(t.TempDir(), "a.zip")
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Inspect(p, FormatZip, DefaultLimits)
		return err
	}

	t.Run("header hidden in another header's extra field", func(t *testing.T) {
		evilExtra := extra(extraUnicodePt, cat([]byte{1}, le32(0), []byte("../evil")))
		b := newRaw("good.txt", hello)
		b.localExtra = evilExtra
		hidden := localBytes(b, false) // header B: no body, ends where A's data starts
		a := newRaw("good.txt", hello)
		a.localExtra = extra(0xcafe, hidden)
		a.hasCentralOff = true
		a.centralOff = uint64(30 + len("good.txt") + 4) // the offset of B inside A's extra
		err := inspect(t, rawZip([]rawEntry{a}, false, false))
		wantCode(t, err, "archive.corrupt")
	})

	t.Run("trailing bytes after a deflate stream", func(t *testing.T) {
		var comp bytes.Buffer
		fw, _ := flate.NewWriter(&comp, flate.BestCompression)
		_, _ = fw.Write(hello)
		_ = fw.Close()
		hidden := cat(le32(sigDescriptor), le32(0), le32(0), le32(0),
			localBytes(newRaw("../evil", hello), false), hello)
		body := cat(comp.Bytes(), hidden)
		e := rawEntry{name: "a", localName: "a", flags: flagDataDescr, method: 8, body: body}
		e.central = zipVals{crc32.ChecksumIEEE(hello), uint64(len(body)), 5}
		e.desc = cat(le32(sigDescriptor), le32(e.central.crc), le32(uint32(len(body))), le32(5))
		wantCode(t, inspect(t, rawZip([]rawEntry{e}, false, false)), "archive.corrupt")

		// The same entry without the hidden bytes is fine.
		ok := rawEntry{name: "a", localName: "a", flags: flagDataDescr, method: 8, body: comp.Bytes()}
		ok.central = zipVals{crc32.ChecksumIEEE(hello), uint64(comp.Len()), 5}
		ok.desc = cat(le32(sigDescriptor), le32(ok.central.crc), le32(uint32(comp.Len())), le32(5))
		if err := inspect(t, rawZip([]rawEntry{ok}, false, false)); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("central directory size lies", func(t *testing.T) {
		wantCode(t, inspect(t, rawZipOpts([]rawEntry{newRaw("a", hello)}, zipOpts{cdPad: []byte("hidden")})), "archive.corrupt")
	})
	t.Run("bytes after the end record", func(t *testing.T) {
		wantCode(t, inspect(t, rawZipOpts([]rawEntry{newRaw("a", hello)}, zipOpts{trailer: []byte("trailing")})), "archive.corrupt")
	})

	t.Run("local zip64 extra too short", func(t *testing.T) {
		e := newRaw("a", hello)
		e.localExtra = nil
		raw := rawZip([]rawEntry{e}, true, false)
		// shrink the local zip64 field from 16 to 8 bytes by rewriting its length.
		i := bytes.Index(raw, []byte{1, 0, 16, 0})
		raw[i+2] = 8
		wantCode(t, inspect(t, raw), "archive.corrupt")
	})

	t.Run("local zip64 sizes differ", func(t *testing.T) {
		e := newRaw("a", hello)
		e.local.cs, e.local.us = 6, 6
		wantCode(t, inspect(t, rawZip([]rawEntry{e}, true, false)), "archive.corrupt")
	})

	t.Run("stored entry with descriptor containing a descriptor signature", func(t *testing.T) {
		data := []byte("abcPK\x07\x08def")
		e := newRaw("a", data)
		e.flags, e.local = flagDataDescr, zipVals{}
		e.desc = cat(le32(sigDescriptor), le32(e.central.crc), le32(uint32(len(data))), le32(uint32(len(data))))
		wantCode(t, inspect(t, rawZip([]rawEntry{e}, false, false)), "archive.corrupt")
	})
	t.Run("stored entry without descriptor may contain the signature bytes", func(t *testing.T) {
		if err := inspect(t, rawZip([]rawEntry{newRaw("a", []byte("abcPK\x07\x08def"))}, false, false)); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("signature scanner spans write boundaries", func(t *testing.T) {
		for _, split := range [][]string{{"PK\x07", "\x08"}, {"P", "K\x07\x08"}, {"xP", "K", "\x07", "\x08y"}} {
			s := &sigScanner{}
			for _, part := range split {
				_, _ = s.Write([]byte(part))
			}
			if !s.found {
				t.Errorf("split %q not detected", split)
			}
		}
		s := &sigScanner{}
		_, _ = s.Write([]byte("PK\x07"))
		_, _ = s.Write([]byte("PK\x07"))
		if s.found {
			t.Error("false positive")
		}
	})

	t.Run("variant A decoy central directory", func(t *testing.T) {
		// The 32-bit end record (directory size 0xFFFF) points at a decoy
		// directory naming an entry whose local header says ../evil;
		// archive/zip follows the zip64 record to the real directory.
		real := newRaw("a", hello)
		evil := newRaw("../evil", hello)
		out := cat(localBytes(real, true), real.body)
		evilOff := uint64(len(out))
		out = cat(out, localBytes(evil, true), evil.body)
		realCD := centralBytes(real, true, 0)
		decoyOff := uint64(len(out))
		out = cat(out, centralBytes(evil, true, evilOff))
		realOff := uint64(len(out))
		out = cat(out, realCD)
		end64 := uint64(len(out))
		out = cat(out, le32(sigEOCD64), le64(44), le16(45), le16(45), le32(0), le32(0), le64(1), le64(1), le64(uint64(len(realCD))), le64(realOff),
			le32(sigLoc64), le32(0), le64(end64), le32(1),
			le32(sigEOCD), le16(0), le16(0), le16(1), le16(1), le32(0xffff), le32(uint32(decoyOff)), le16(0))
		zr, err := zip.NewReader(bytes.NewReader(out), int64(len(out)))
		if err != nil || len(zr.File) != 1 || zr.File[0].Name != "a" {
			t.Fatalf("fixture is not what archive/zip reads as the real archive: %v", err)
		}
		wantCode(t, inspect(t, out), "archive.corrupt")
	})
}

// hiddenRecords returns a central directory record for name (local header at
// offset 0, Unix mode mode) followed by a zip64 end record pointing at it,
// laid out as if it started at offset base.
func hiddenRecords(base uint64, name string, data []byte, mode uint32) []byte {
	n := uint32(len(data))
	rec := cat(le32(sigCentral), le16(3<<8|20), le16(20), le16(0), le16(0), le32(0), le32(crc32.ChecksumIEEE(data)), le32(n), le32(n),
		le16(uint16(len(name))), le16(0), le16(0), le16(0), le16(0), le32(mode<<16), le32(0), []byte(name))
	return cat(rec, le32(sigEOCD64), le64(44), le16(45), le16(45), le32(0), le32(0), le64(1), le64(1), le64(uint64(len(rec))), le64(base))
}

func loc64(end64 uint64, disks uint32) []byte {
	return cat(le32(sigLoc64), le32(0), le64(end64), le32(disks))
}

// hiddenDir is hiddenRecords plus a locator for its zip64 end record.
func hiddenDir(base uint64, name string, data []byte, mode uint32, disks uint32) []byte {
	recs := hiddenRecords(base, name, data, mode)
	return cat(recs, loc64(base+uint64(len(recs))-end64Len, disks))
}

func TestInspectZipReaderDifferentials(t *testing.T) {
	hello := []byte("hello")
	target := []byte("../../../../../tmp/target")
	const symlinkMode = 0o120777
	inspect := func(t *testing.T, b []byte) error {
		t.Helper()
		p := filepath.Join(t.TempDir(), "a.zip")
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Inspect(p, FormatZip, DefaultLimits)
		return err
	}
	// archive/zip must see one regular file good.txt, so the refusal is
	// about what other readers see.
	regularForGo := func(t *testing.T, b []byte) {
		t.Helper()
		zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
		if err != nil || len(zr.File) != 1 || zr.File[0].Name != "good.txt" || !zr.File[0].Mode().IsRegular() {
			t.Fatalf("fixture does not read as one regular file in archive/zip: %v", err)
		}
	}
	good := newRaw("good.txt", target)
	cdOff := uint64(len(localBytes(good, false)) + len(target))
	recHead := uint64(46 + len("good.txt"))

	t.Run("zip64 locator hidden in the last entry comment", func(t *testing.T) {
		e := good
		e.comment = hiddenDir(cdOff+recHead, "good.txt", target, symlinkMode, 1)
		b := rawZip([]rawEntry{e}, false, false)
		regularForGo(t, b)
		wantCode(t, inspect(t, b), "archive.corrupt")
	})
	t.Run("zip64 locator hidden in the last entry extra field", func(t *testing.T) {
		e := good
		e.centralExtra = extra(0xcafe, hiddenDir(cdOff+recHead+4, "good.txt", target, symlinkMode, 1))
		b := rawZip([]rawEntry{e}, false, false)
		regularForGo(t, b)
		wantCode(t, inspect(t, b), "archive.corrupt")
	})
	t.Run("zip64 trigger fires but the locator disk fields are invalid", func(t *testing.T) {
		// The directory is exactly 0xFFFF bytes, so archive/zip looks for
		// the locator, rejects total disks 0 and uses the 32-bit record;
		// Python only refuses disks > 1 and follows it.
		e := good
		hid := hiddenDir(0, "good.txt", target, symlinkMode, 0)
		pad := 0xffff - int(recHead) - 4 - len(hid)
		e.centralExtra = extra(0xcafe, cat(make([]byte, pad), hiddenDir(cdOff+recHead+4+uint64(pad), "good.txt", target, symlinkMode, 0)))
		b := rawZip([]rawEntry{e}, false, false)
		if got := len(b) - int(cdOff) - eocdLen; got != 0xffff {
			t.Fatalf("directory is %d bytes", got)
		}
		regularForGo(t, b)
		wantCode(t, inspect(t, b), "archive.corrupt")
	})
	t.Run("zip64 end record not directly before the locator", func(t *testing.T) {
		// archive/zip follows the locator to the real zip64 record; Python
		// reads the record at locator-56, a second one pointing at a
		// second directory.
		cd := centralBytes(good, false, 0)
		out := cat(localBytes(good, false), target, cd)
		p := uint64(len(out))
		out = cat(out, le32(sigEOCD64), le64(44), le16(45), le16(45), le32(0), le32(0), le64(1), le64(1), le64(uint64(len(cd))), le64(cdOff))
		out = cat(out, hiddenRecords(uint64(len(out)), "good.txt", target, symlinkMode), loc64(p, 1),
			le32(sigEOCD), le16(0), le16(0), le16(0xffff), le16(0xffff), le32(uint32(len(cd))), le32(0xffffffff), le16(0))
		regularForGo(t, out)
		wantCode(t, inspect(t, out), "archive.corrupt")
	})
	t.Run("zip64 end record with extensible data", func(t *testing.T) {
		b := rawZip([]rawEntry{newRaw("a", hello)}, true, false)
		i := bytes.Index(b, cat(le32(sigEOCD64), le64(44)))
		binary.LittleEndian.PutUint64(b[i+4:], 45)
		wantCode(t, inspect(t, b), "archive.corrupt")
	})
	t.Run("32-bit directory size disagrees with the zip64 record", func(t *testing.T) {
		// The 0xFFFF size fires archive/zip's trigger but is not the zip64
		// marker, so a reader replacing only saturated fields keeps it.
		wantCode(t, inspect(t, rawZip([]rawEntry{newRaw("a", hello)}, true, true)), "archive.corrupt")
	})
	t.Run("32-bit directory offset disagrees with the zip64 record", func(t *testing.T) {
		b := rawZip([]rawEntry{newRaw("a", hello)}, true, false)
		binary.LittleEndian.PutUint32(b[len(b)-6:], 7) // EOCD offset field: not 0xFFFFFFFF, not the real offset
		wantCode(t, inspect(t, b), "archive.corrupt")
	})
	t.Run("entry comment", func(t *testing.T) {
		e := newRaw("a", hello)
		e.comment = []byte("built by ci")
		wantCode(t, inspect(t, rawZip([]rawEntry{e}, false, false)), "archive.corrupt")
	})
	for _, sig := range zipSignatures {
		t.Run(fmt.Sprintf("end record comment containing PK %d %d", sig[2], sig[3]), func(t *testing.T) {
			com := cat([]byte("release notes "), sig, []byte(" end"))
			wantCode(t, inspect(t, rawZipOpts([]rawEntry{newRaw("a", hello)}, zipOpts{comment: com})), "archive.corrupt")
		})
	}
	t.Run("plain end record comment passes", func(t *testing.T) {
		if err := inspect(t, rawZipOpts([]rawEntry{newRaw("a", hello)}, zipOpts{comment: []byte("release 1.2.3 (PKZIP compatible)")})); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("second zip64 field in the central record", func(t *testing.T) {
		e := newRaw("a", hello)
		e.centralExtra = extra(extraZip64, cat(le64(5), le64(5), le64(0)))
		b := rawZip([]rawEntry{e}, true, false)
		if _, err := zip.NewReader(bytes.NewReader(b), int64(len(b))); err != nil {
			t.Fatal(err)
		}
		wantCode(t, inspect(t, b), "archive.corrupt")
	})
	t.Run("second zip64 field in the local header", func(t *testing.T) {
		e := newRaw("a", hello)
		e.localExtra = extra(extraZip64, cat(le64(5), le64(5)))
		wantCode(t, inspect(t, rawZip([]rawEntry{e}, true, false)), "archive.corrupt")
	})
	t.Run("unix symlink mode under a non-unix creator", func(t *testing.T) {
		e := newRaw("good.txt", target)
		e.madeBy, e.extAttrs = 16<<8|20, symlinkMode<<16 // BeOS: unzip honours the mode, archive/zip does not
		b := rawZip([]rawEntry{e}, false, false)
		regularForGo(t, b)
		wantCode(t, inspect(t, b), "archive.symlink")
	})
	t.Run("unix device mode under an MS-DOS creator", func(t *testing.T) {
		e := newRaw("a", hello)
		e.extAttrs = 0o020644 << 16
		wantCode(t, inspect(t, rawZip([]rawEntry{e}, false, false)), "archive.special_file")
	})
	t.Run("unix regular mode under an MS-DOS creator passes", func(t *testing.T) {
		e := newRaw("a", hello)
		e.extAttrs = 0o100644<<16 | 0x20
		if err := inspect(t, rawZip([]rawEntry{e}, false, false)); err != nil {
			t.Fatal(err)
		}
	})
}

// bsdtarEntry builds an entry the way libarchive's zip writer does: Unix
// creator 2.0, a UT extra field, directories (and here empty files) stored,
// files deflated with a signed data descriptor.
func bsdtarEntry(t *testing.T, name string, mode uint32, data []byte) rawEntry {
	t.Helper()
	ut := extra(0x5455, cat([]byte{3}, le32(0x6b173d53), le32(0x6b173d53)))
	e := rawEntry{name: name, localName: name, madeBy: 3<<8 | 20, extAttrs: mode << 16, localExtra: ut, centralExtra: ut}
	if mode&0o170000 == 0o040000 || data == nil {
		return e // stored, empty
	}
	var comp bytes.Buffer
	fw, err := flate.NewWriter(&comp, flate.DefaultCompression)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write(data)
	_ = fw.Close()
	e.method, e.flags, e.body = 8, flagDataDescr, comp.Bytes()
	e.central = zipVals{crc32.ChecksumIEEE(data), uint64(comp.Len()), uint64(len(data))}
	e.desc = cat(le32(sigDescriptor), le32(e.central.crc), le32(uint32(comp.Len())), le32(uint32(len(data))))
	return e
}

func TestInspectZipRootEntry(t *testing.T) {
	inspect := func(t *testing.T, entries ...rawEntry) (Listing, error) {
		t.Helper()
		p := filepath.Join(t.TempDir(), "a.zip")
		if err := os.WriteFile(p, rawZip(entries, false, false), 0o600); err != nil {
			t.Fatal(err)
		}
		return Inspect(p, FormatZip, DefaultLimits)
	}
	file := bsdtarEntry(t, "./README.txt", 0o100644, []byte("hello\n"))

	t.Run("bsdtar layout with a root directory entry passes", func(t *testing.T) {
		l, err := inspect(t,
			bsdtarEntry(t, "./", 0o040755, nil),
			bsdtarEntry(t, "./bin/", 0o040755, nil),
			file,
			bsdtarEntry(t, "./bin/server", 0o100755, []byte("\x7fELF binary")))
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, e := range l.Entries {
			got = append(got, fmt.Sprintf("%s dir=%v exec=%v", e.Path, e.Dir, e.Executable))
		}
		want := "bin dir=true exec=false|README.txt dir=false exec=false|bin/server dir=false exec=true"
		if strings.Join(got, "|") != want {
			t.Fatalf("entries %q", got)
		}
	})
	t.Run("dot root with directory mode and no slash passes", func(t *testing.T) {
		if _, err := inspect(t, bsdtarEntry(t, ".", 0o040755, nil), file); err != nil {
			t.Fatal(err)
		}
	})

	refused := map[string]rawEntry{}
	withData := bsdtarEntry(t, "./", 0o040755, nil)
	withData.body, withData.central, withData.local = []byte("x"), zipVals{crc32.ChecksumIEEE([]byte("x")), 1, 1}, zipVals{crc32.ChecksumIEEE([]byte("x")), 1, 1}
	refused["root directory carrying data"] = withData
	// A skipped root is never read, so its CRC can lie; the sizes must
	// refuse it on their own.
	zeroCRC := bsdtarEntry(t, "./", 0o040755, nil)
	zeroCRC.body, zeroCRC.central, zeroCRC.local = []byte("x"), zipVals{0, 1, 1}, zipVals{0, 1, 1}
	refused["root directory carrying data with a zero crc"] = zeroCRC
	withCRC := bsdtarEntry(t, "./", 0o040755, nil)
	withCRC.central.crc, withCRC.local.crc = 1, 1
	refused["root directory with a non-zero crc"] = withCRC
	refused["root with a slash but a regular unix type"] = bsdtarEntry(t, "./", 0o100644, nil)
	refused["dot root without directory mode"] = bsdtarEntry(t, ".", 0o100644, nil)
	refused["dot root under an MS-DOS creator"] = newRaw(".", nil)
	for name, e := range refused {
		t.Run(name, func(t *testing.T) {
			_, err := inspect(t, e, file)
			wantCode(t, err, "archive.unsafe_path")
		})
	}
}

// lyingBombZip is a zip whose headers claim 1 KiB while the deflate stream
// inflates to 1 MiB.
func lyingBombZip(t *testing.T) string {
	t.Helper()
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
	return p
}

// TestInspectZipNonUnixCreatorCarriesNoExecBit pins what a Windows-made ZIP
// (7-Zip, Compress-Archive, tar.exe -a: creator FAT, NTFS or VFAT in the
// "version made by" high byte) yields: archive/zip reads Unix mode bits only
// for Unix and macOS creators, so no entry, not even an .exe, is executable
// in the listing. The listing is the host-independent archive verdict that
// the gateway stores and Extract compares bit for bit, so it stays this way;
// a Windows host derives executability from the name when it records the
// install (install.recordFiles). A Unix creator's mode bits still decide.
func TestInspectZipNonUnixCreatorCarriesNoExecBit(t *testing.T) {
	const (
		creatorFAT  = 0
		creatorUnix = 3
		creatorNTFS = 11
		creatorVFAT = 14
	)
	build := func(t *testing.T, creator uint16, unixMode uint32) string {
		t.Helper()
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		for _, name := range []string{"llama-server.exe", "LLAMA-BENCH.EXE", "ggml.dll", "README.txt"} {
			h := &zip.FileHeader{Name: name, Method: zip.Deflate, CreatorVersion: creator<<8 | 20}
			if creator == creatorUnix {
				h.ExternalAttrs = unixMode << 16
			} else {
				h.ExternalAttrs = 0x20 // MS-DOS archive attribute, what Windows tools write
			}
			w, err := zw.CreateHeader(h)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write([]byte("MZ " + name)); err != nil {
				t.Fatal(err)
			}
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(t.TempDir(), "w.zip")
		if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	execs := func(t *testing.T, p string) string {
		t.Helper()
		l, err := Inspect(p, FormatZip, DefaultLimits)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, e := range l.Entries {
			got = append(got, fmt.Sprintf("%s=%v", e.Path, e.Executable))
		}
		return strings.Join(got, " ")
	}
	none := "llama-server.exe=false LLAMA-BENCH.EXE=false ggml.dll=false README.txt=false"
	for name, creator := range map[string]uint16{"FAT": creatorFAT, "NTFS": creatorNTFS, "VFAT": creatorVFAT} {
		t.Run(name, func(t *testing.T) {
			if got := execs(t, build(t, creator, 0)); got != none {
				t.Errorf("entries %s, want %s", got, none)
			}
		})
	}
	t.Run("Unix 0755", func(t *testing.T) {
		want := "llama-server.exe=true LLAMA-BENCH.EXE=true ggml.dll=true README.txt=true"
		if got := execs(t, build(t, creatorUnix, 0o100755)); got != want {
			t.Errorf("entries %s, want %s", got, want)
		}
	})
	t.Run("Unix 0644", func(t *testing.T) {
		if got := execs(t, build(t, creatorUnix, 0o100644)); got != none {
			t.Errorf("entries %s, want %s", got, none)
		}
	})
}
