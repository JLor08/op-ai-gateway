// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package pkgfmt

import (
	"context"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestParseDescriptorValid(t *testing.T) {
	d, err := ParseDescriptor([]byte(`{"platform":"linux-x86_64","install_script":"install.sh","entrypoints":["venv/bin/vllm"],"network":true}`))
	if err != nil {
		t.Fatal(err)
	}
	want := Descriptor{Platform: PlatformLinuxX8664, InstallScript: "install.sh", Entrypoints: []string{"venv/bin/vllm"}, Network: true}
	if !reflect.DeepEqual(d, want) {
		t.Fatalf("got %+v, want %+v", d, want)
	}
}

func TestParseDescriptorRefuses(t *testing.T) {
	eps := func(n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = `"bin/x"`
		}
		return "[" + strings.Join(parts, ",") + "]"
	}
	cases := map[string]string{
		"unknown field":     `{"platform":"linux-x86_64","bogus":1}`,
		"missing platform":  `{"entrypoints":["bin/x"]}`,
		"unknown platform":  `{"platform":"linux-riscv"}`,
		"script on windows": `{"platform":"windows-x86_64","install_script":"install.sh","entrypoints":["a.exe"]}`,
		"zero entrypoints":  `{"platform":"linux-x86_64","install_script":"install.sh"}`,
		"17 entrypoints":    `{"platform":"linux-x86_64","install_script":"install.sh","entrypoints":` + eps(17) + `}`,
		"dotdot":            `{"platform":"linux-x86_64","entrypoints":["../x"]}`,
		"absolute":          `{"platform":"linux-x86_64","entrypoints":["/abs"]}`,
		"backslash":         `{"platform":"linux-x86_64","entrypoints":["a\\b"]}`,
		"empty segment":     `{"platform":"linux-x86_64","entrypoints":["a//b"]}`,
		"trailing data":     `{"platform":"linux-x86_64"} {}`,
		"too large":         `{"platform":"linux-x86_64"}` + strings.Repeat(" ", maxDescriptorBytes+1-len(`{"platform":"linux-x86_64"}`)),
		"script bad path":   `{"platform":"linux-x86_64","install_script":"../i.sh","entrypoints":["a"]}`,
		"not json":          `nope`,
		"non-ascii path":    `{"platform":"linux-x86_64","entrypoints":["bin/é"]}`,
		"empty entrypoint":  `{"platform":"linux-x86_64","entrypoints":[""]}`,
		"dot segment":       `{"platform":"linux-x86_64","entrypoints":["a/./b"]}`,
		"trailing slash":    `{"platform":"linux-x86_64","entrypoints":["a/"]}`,
		"reserved name":     `{"platform":"linux-x86_64","entrypoints":["con.txt"]}`,
		"reserved COM1":     `{"platform":"linux-x86_64","entrypoints":["bin/COM1.exe"]}`,
		"reserved LPT9":     `{"platform":"linux-x86_64","entrypoints":["lpt9"]}`,
		"trailing dot":      `{"platform":"linux-x86_64","entrypoints":["bin/x."]}`,
		"trailing space":    `{"platform":"linux-x86_64","entrypoints":["bin/x "]}`,
		"path too long":     `{"platform":"linux-x86_64","entrypoints":["` + strings.Repeat("a", maxNameLen+1) + `"]}`,
		"path too deep":     `{"platform":"linux-x86_64","entrypoints":["` + strings.Repeat("a/", maxNameSegments) + `x"]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ParseDescriptor([]byte(body))
			wantCode(t, err, CodeDescriptorInvalid)
		})
	}
	if len(cases["too large"]) != maxDescriptorBytes+1 {
		t.Fatalf("fixture size %d", len(cases["too large"]))
	}
}

func TestDescriptorCheckAgainst(t *testing.T) {
	entries := []Entry{
		{Path: "install.sh"},
		{Path: "bin", Dir: true},
		{Path: "bin/run", Executable: true},
		{Path: "bin/data"},
	}
	ok := func(d Descriptor) {
		t.Helper()
		if err := d.CheckAgainst(entries); err != nil {
			t.Fatal(err)
		}
	}
	bad := func(d Descriptor) {
		t.Helper()
		wantCode(t, d.CheckAgainst(entries), CodeDescriptorInvalid)
	}
	ok(Descriptor{Platform: PlatformLinuxX8664, InstallScript: "install.sh", Entrypoints: []string{"anything/missing"}})
	bad(Descriptor{Platform: PlatformLinuxX8664, InstallScript: "missing.sh", Entrypoints: []string{"x"}})
	bad(Descriptor{Platform: PlatformLinuxX8664, InstallScript: "bin", Entrypoints: []string{"x"}})
	ok(Descriptor{Platform: PlatformLinuxX8664, Entrypoints: []string{"bin/run"}})
	bad(Descriptor{Platform: PlatformLinuxX8664, Entrypoints: []string{"bin/data"}})
	bad(Descriptor{Platform: PlatformLinuxX8664, Entrypoints: []string{"bin"}})
	bad(Descriptor{Platform: PlatformLinuxX8664, Entrypoints: []string{"nope"}})
	ok(Descriptor{Platform: PlatformLinuxX8664})

	win := []Entry{{Path: "bin", Dir: true}, {Path: "bin/llama-server.exe"}, {Path: "bin/llama-server"}}
	if err := (Descriptor{Platform: PlatformWindowsX8664, Entrypoints: []string{"bin/llama-server.exe"}}).CheckAgainst(win); err != nil {
		t.Fatal(err)
	}
	wantCode(t, Descriptor{Platform: PlatformWindowsX8664, Entrypoints: []string{"bin/llama-server"}}.CheckAgainst(win), CodeDescriptorInvalid)
	wantCode(t, Descriptor{Platform: PlatformLinuxX8664, Entrypoints: []string{"bin/llama-server.exe"}}.CheckAgainst(win), CodeDescriptorInvalid)
}

func TestHostPlatform(t *testing.T) {
	for _, c := range [][3]string{
		{"linux", "amd64", PlatformLinuxX8664},
		{"linux", "arm64", PlatformLinuxAarch64},
		{"darwin", "arm64", PlatformDarwinArm64},
		{"windows", "amd64", PlatformWindowsX8664},
		{"darwin", "amd64", ""},
		{"freebsd", "amd64", ""},
	} {
		if got := HostPlatform(c[0], c[1]); got != c[2] {
			t.Errorf("HostPlatform(%s,%s) = %q, want %q", c[0], c[1], got, c[2])
		}
	}
}

func TestInspectCapturesDescriptor(t *testing.T) {
	const body = `{"platform":"linux-x86_64","entrypoints":["bin/run"]}`
	run := fixtureEntry{name: "bin/run", typ: '0', mode: 0o755, body: "x"}
	want := &Descriptor{Platform: PlatformLinuxX8664, Entrypoints: []string{"bin/run"}}
	builders := map[string]func(*testing.T, []fixtureEntry) (string, string){
		"tar.gz": func(t *testing.T, e []fixtureEntry) (string, string) { return buildTarGz(t, e), FormatTarGz },
		"zip":    func(t *testing.T, e []fixtureEntry) (string, string) { return buildZip(t, e), FormatZip },
	}
	for name, build := range builders {
		t.Run(name, func(t *testing.T) {
			p, f := build(t, []fixtureEntry{reg(DescriptorName, body), run})
			l, err := Inspect(p, f, DefaultLimits)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(l.Descriptor, want) {
				t.Fatalf("descriptor = %+v, want %+v", l.Descriptor, want)
			}
			dst, err := os.OpenRoot(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer dst.Close()
			if err := Extract(context.Background(), p, f, dst, l.Entries, DefaultLimits); err != nil {
				t.Fatal(err)
			}

			p, f = build(t, []fixtureEntry{reg("sub/"+DescriptorName, body), run})
			l, err = Inspect(p, f, DefaultLimits)
			if err != nil {
				t.Fatal(err)
			}
			if l.Descriptor != nil {
				t.Fatalf("nested descriptor captured: %+v", l.Descriptor)
			}

			p, f = build(t, []fixtureEntry{reg(DescriptorName, `{"platform":"bogus"}`), run})
			_, err = Inspect(p, f, DefaultLimits)
			wantCode(t, err, CodeDescriptorInvalid)

			// Entry point not executable in the archive.
			p, f = build(t, []fixtureEntry{reg(DescriptorName, body), reg("bin/run", "x")})
			_, err = Inspect(p, f, DefaultLimits)
			wantCode(t, err, CodeDescriptorInvalid)

			// Oversized descriptor is refused, not truncated.
			p, f = build(t, []fixtureEntry{reg(DescriptorName, body+strings.Repeat(" ", maxDescriptorBytes)), run})
			_, err = Inspect(p, f, DefaultLimits)
			wantCode(t, err, CodeDescriptorInvalid)
		})
	}
}
