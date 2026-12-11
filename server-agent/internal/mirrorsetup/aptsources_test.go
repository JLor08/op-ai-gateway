// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirrorsetup

import (
	"slices"
	"strings"
	"testing"
)

// ubuntuSources is a stock Ubuntu 24.04 /etc/apt/sources.list.d/ubuntu.sources
// (its explanatory header shortened): two stanzas, the second preceded by
// comment lines without a blank line in between.
const ubuntuSources = `## Ubuntu sources have moved to this file.
## See sources.list(5) for the format.

Types: deb
URIs: http://archive.ubuntu.com/ubuntu/
Suites: noble noble-updates noble-backports
Components: main restricted universe multiverse
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg

## Ubuntu security updates. Aside from URIs and Suites,
## this should mirror your choices in the previous section.
Types: deb
URIs: http://security.ubuntu.com/ubuntu/
Suites: noble-security
Components: main restricted universe multiverse
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg
`

const ubuntuKeyring = "/usr/share/keyrings/ubuntu-archive-keyring.gpg"

func TestParseDeb822Ubuntu(t *testing.T) {
	const file = "/etc/apt/sources.list.d/ubuntu.sources"
	got := parseSources(file, []byte(ubuntuSources))
	if len(got) != 2 {
		t.Fatalf("entries = %+v, want 2", got)
	}
	want := []struct {
		uri    string
		suites []string
		last   int
	}{
		{"http://archive.ubuntu.com/ubuntu/", []string{"noble", "noble-updates", "noble-backports"}, 7},
		{"http://security.ubuntu.com/ubuntu/", []string{"noble-security"}, 15},
	}
	for i, w := range want {
		e := got[i]
		if e.File != file || !e.Deb822 || e.Index != w.last || e.HasEnabled {
			t.Errorf("entry %d = %+v", i, e)
		}
		if !slices.Equal(e.URIs, []string{w.uri}) || !slices.Equal(e.Suites, w.suites) {
			t.Errorf("entry %d: URIs %v suites %v, want %s %v", i, e.URIs, e.Suites, w.uri, w.suites)
		}
		if !slices.Equal(e.Components, []string{"main", "restricted", "universe", "multiverse"}) || e.SignedBy != ubuntuKeyring || e.Archs != "" {
			t.Errorf("entry %d: components %v signed-by %q archs %q", i, e.Components, e.SignedBy, e.Archs)
		}
	}
}

// TestParseDeb822Fields: field names are case-insensitive, values may
// continue on the next lines, Types may name deb-src too, Architectures is
// read, and Enabled is reported; a disabled, deb-src-only, URI-less,
// non-http or malformed stanza yields nothing.
func TestParseDeb822Fields(t *testing.T) {
	content := "types: deb deb-src\r\nuris: https://deb.debian.org/debian\r\nSUITES: bookworm\r\n  bookworm-updates\r\n" +
		"components: main\r\narchitectures: amd64 arm64\r\nenabled: yes\r\n\r\n" +
		"Types: deb\nURIs: http://example.org/a\nSuites: x\nEnabled: no\n\n" +
		"Types: deb\nURIs: http://example.org/b\nSuites: x\nEnabled: false\n\n" +
		"Types: deb-src\nURIs: http://example.org/c\nSuites: x\n\n" +
		"Types: deb\nSuites: x\n\n" +
		"Types: deb\nURIs: cdrom:[Ubuntu]/\nSuites: x\n\n" +
		"Types: deb\nURIs: mirror+http://example.org/d\nSuites: x\n\n" +
		" orphan continuation\nTypes: deb\nURIs: http://example.org/e\nSuites: x\n\n" +
		"Types: deb\nURIs: http://example.org/f\nSuites: x\nno colon here\n"
	got := parseSources("/etc/apt/sources.list.d/x.sources", []byte(content))
	if len(got) != 1 {
		t.Fatalf("entries = %+v, want 1", got)
	}
	e := got[0]
	if !slices.Equal(e.URIs, []string{"https://deb.debian.org/debian"}) || !slices.Equal(e.Suites, []string{"bookworm", "bookworm-updates"}) ||
		!slices.Equal(e.Components, []string{"main"}) || e.Archs != "amd64 arm64" || !e.HasEnabled || e.Index != 6 {
		t.Fatalf("entry = %+v", e)
	}
}

func TestParseOneLineOptions(t *testing.T) {
	cases := []struct {
		line, archs, signedBy string
		uri                   string
		suite                 string
		components            []string
	}{
		{
			"deb [ arch=amd64 signed-by=/usr/share/keyrings/x.gpg ] http://deb.debian.org/debian bookworm main contrib",
			"amd64", "/usr/share/keyrings/x.gpg", "http://deb.debian.org/debian", "bookworm",
			[]string{"main", "contrib"},
		},
		{"deb [arch=amd64,i386] http://deb.debian.org/debian bookworm main", "amd64 i386", "", "http://deb.debian.org/debian", "bookworm", []string{"main"}},
		{"  deb\thttps://deb.debian.org/debian bookworm main # trailing comment", "", "", "https://deb.debian.org/debian", "bookworm", []string{"main"}},
		{"deb [trusted=yes] http://example.org/flat ./", "", "", "http://example.org/flat", "./", nil},
		{"deb http://example.org/crlf noble main\r", "", "", "http://example.org/crlf", "noble", []string{"main"}},
	}
	for _, c := range cases {
		got := parseSources("/etc/apt/sources.list", []byte(c.line+"\n"))
		if len(got) != 1 {
			t.Fatalf("%q: entries = %+v, want 1", c.line, got)
		}
		e := got[0]
		if wantTrusted := strings.Contains(c.line, "trusted=yes"); (e.Trusted == "yes") != wantTrusted {
			t.Errorf("%q: Trusted = %q", c.line, e.Trusted)
		}
		if e.Deb822 || e.Index != 0 || e.Archs != c.archs || e.SignedBy != c.signedBy || !slices.Equal(e.URIs, []string{c.uri}) ||
			!slices.Equal(e.Suites, []string{c.suite}) || !slices.Equal(e.Components, c.components) {
			t.Errorf("%q: entry = %+v", c.line, e)
		}
	}
}

// TestParseOneLineIgnored: comments, deb-src, cdrom:, file:, mirror+,
// malformed lines and unclosed options yield nothing; a recognised line
// keeps its index among them.
func TestParseOneLineIgnored(t *testing.T) {
	content := "# deb http://archive.ubuntu.com/ubuntu noble main\n" +
		"deb-src http://archive.ubuntu.com/ubuntu noble main\n" +
		"deb cdrom:[Ubuntu]/ noble main\n" +
		"deb file:/srv/repo noble main\n" +
		"deb mirror+http://archive.ubuntu.com/ubuntu noble main\n" +
		"deb http://x\n" +
		"deb [arch=amd64 http://archive.ubuntu.com/ubuntu noble main\n" +
		"deb [novalue] http://archive.ubuntu.com/ubuntu noble main\n" +
		"debx http://archive.ubuntu.com/ubuntu noble main\n" +
		"\n" +
		"deb http://archive.ubuntu.com/ubuntu noble main"
	got := parseSources("/etc/apt/sources.list.d/x.list", []byte(content))
	if len(got) != 1 || got[0].Index != 10 {
		t.Fatalf("entries = %+v, want only line 10", got)
	}
}

func TestSameAptURL(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"https://archive.ubuntu.com/ubuntu/", "http://archive.ubuntu.com/ubuntu", true},
		{"https://archive.ubuntu.com/ubuntu/", "http://de.archive.ubuntu.com/ubuntu", false},
		{"https://archive.ubuntu.com/ubuntu/", "HTTP://Archive.Ubuntu.com:80/ubuntu", true},
		{"https://archive.ubuntu.com:443/ubuntu", "http://archive.ubuntu.com/ubuntu", true},
		{"http://archive.ubuntu.com:8080/ubuntu", "http://archive.ubuntu.com/ubuntu", false},
		{"http://archive.ubuntu.com/ubuntu", "http://archive.ubuntu.com/Ubuntu", false},
		{"http://archive.ubuntu.com/", "http://archive.ubuntu.com", true},
		{"cdrom:[Ubuntu]/", "http://archive.ubuntu.com/", false},
		{"", "", false},
	}
	for _, c := range cases {
		if got := sameAptURL(c.a, c.b); got != c.want {
			t.Errorf("sameAptURL(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestAptReadsName(t *testing.T) {
	for name, want := range map[string]bool{
		"ubuntu.sources": true, "pgdg_16-x.list": true, "a.b.list": true, "a:b.list": true,
		".list": false, ".hidden.sources": false, "my repo.list": false, "x~.list": false, "x.list.dpkg-old": false, "x.conf": false, "ümlaut.list": false,
	} {
		if got := aptReadsName(name); got != want {
			t.Errorf("aptReadsName(%q) = %v, want %v", name, got, want)
		}
	}
}
