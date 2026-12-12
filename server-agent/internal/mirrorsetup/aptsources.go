// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirrorsetup

import (
	"errors"
	"net"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"
)

// The host's apt sources mirror-setup reads (host paths).
const (
	aptSourcesListPath = "/etc/apt/sources.list"
	aptSourcesDir      = "/etc/apt/sources.list.d"
	// aptSourcesPath is mirror-setup's own deb822 file, a managed path.
	aptSourcesPath = aptSourcesDir + "/op-ai-mirror.sources"
	listSuffix     = ".list"
	sourcesSuffix  = ".sources"
)

// aptEntry is one recognised apt source entry: a one-line `deb` line or a
// deb822 stanza.
type aptEntry struct {
	// File is the host path of the file the entry is in.
	File   string
	Deb822 bool
	// Index is the 0-based line of the entry in File: the line itself
	// (one-line), the stanza's last line (deb822).
	Index      int
	URIs       []string
	Suites     []string
	Components []string
	// SignedBy is the value verbatim: for a deb822 field continued on the
	// next lines, the first line's value and then each continuation line
	// after a "\n" (an inline key starts with "\n").
	SignedBy string
	// Archs are the architectures, space-separated.
	Archs string
	// Trusted is the entry's Trusted value (deb822 Trusted:, one-line
	// trusted=), "" without one: an unsigned repository needs it on the
	// mirror's twin too.
	Trusted string
	// HasEnabled is set when the stanza has its own Enabled field.
	HasEnabled bool
	// HasDebSrc is set when the stanza's Types also names deb-src: the
	// mirror's twin carries deb only, so disabling the stanza would drop
	// the source packages too.
	HasDebSrc bool
}

// aptFile is one apt sources file read for matching.
type aptFile struct {
	// Path is the host path.
	Path    string
	Content []byte
	// Info is the Lstat of Path: a symlink is read but never edited.
	Info os.FileInfo
}

// readAptSources reads /etc/apt/sources.list and the *.list and *.sources
// files of /etc/apt/sources.list.d that apt reads (aptReadsName; in name
// order, without mirror-setup's own file). A file that cannot be read is
// skipped with a warning.
func (s *setup) readAptSources() []aptFile {
	paths := []string{aptSourcesListPath}
	entries, err := os.ReadDir(s.abs(aptSourcesDir))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		s.say("warning: %s not read: %v", aptSourcesDir, err)
	}
	for _, e := range entries {
		name := e.Name()
		if name != path.Base(aptSourcesPath) && aptReadsName(name) {
			paths = append(paths, aptSourcesDir+"/"+name)
		}
	}
	var files []aptFile
	for _, p := range paths {
		if f, ok := s.readAptFile(p); ok {
			files = append(files, f)
		}
	}
	return files
}

// aptReadsName reports whether apt reads the sources.list.d file name, the
// rule of its GetListOfFilesInDir(dir, {"list", "sources"}, true): a .list
// or .sources name of letters, digits, "_", "-", ":" and "." only, not
// starting with "." (apt ignores the others, so an entry in them is never
// in use).
func aptReadsName(name string) bool {
	if strings.HasPrefix(name, ".") || (!strings.HasSuffix(name, listSuffix) && !strings.HasSuffix(name, sourcesSuffix)) {
		return false
	}
	for _, c := range []byte(name) {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && !strings.ContainsRune("_-:.", rune(c)) {
			return false
		}
	}
	return true
}

// readAptFile reads one sources file, following a symlink; only a regular
// file (or a link to one) is read.
func (s *setup) readAptFile(hostPath string) (aptFile, bool) {
	p := s.abs(hostPath)
	fi, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return aptFile{}, false
	}
	var content []byte
	if err == nil {
		err = regularTarget(p)
	}
	if err == nil {
		content, err = os.ReadFile(p)
	}
	if err != nil {
		s.say("warning: %s not read: %v", hostPath, err)
		return aptFile{}, false
	}
	return aptFile{Path: hostPath, Content: content, Info: fi}, true
}

// regularTarget fails unless p is (or links to) a regular file: a fifo or a
// directory is never opened.
func regularTarget(p string) error {
	fi, err := os.Stat(p)
	if err == nil && !fi.Mode().IsRegular() {
		err = errors.New("not a regular file")
	}
	return err
}

// splitLines splits content after each "\n"; the last line has none when
// the file does not end with one. Joined, the lines are content again.
func splitLines(content []byte) []string {
	lines := strings.SplitAfter(string(content), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// lineText is a line without its line ending ("\n" or "\r\n").
func lineText(l string) string {
	return strings.TrimSuffix(strings.TrimSuffix(l, "\n"), "\r")
}

// parseSources returns the recognised entries of the sources file name
// (deb822 for a *.sources file, one-line otherwise), in file order.
// Unrecognised lines and stanzas yield nothing.
func parseSources(name string, content []byte) []aptEntry {
	lines := splitLines(content)
	if strings.HasSuffix(name, sourcesSuffix) {
		return parseDeb822(name, lines)
	}
	var out []aptEntry
	for i, l := range lines {
		if e, ok := parseOneLine(lineText(l)); ok {
			e.File, e.Index = name, i
			out = append(out, e)
		}
	}
	return out
}

// parseOneLine parses `deb [opts] uri suite [components…]`. A comment runs
// from "#" to the end of the line (apt's rule). The options may have spaces
// inside the brackets; arch=, signed-by= and trusted= are read, others
// skipped.
func parseOneLine(t string) (aptEntry, bool) {
	if i := strings.IndexByte(t, '#'); i >= 0 {
		t = t[:i]
	}
	rest, ok := strings.CutPrefix(strings.TrimSpace(t), "deb")
	if !ok || rest == "" || (rest[0] != ' ' && rest[0] != '\t') {
		return aptEntry{}, false
	}
	rest = strings.TrimSpace(rest)
	var e aptEntry
	if strings.HasPrefix(rest, "[") {
		end := strings.IndexByte(rest, ']')
		if end < 0 || !e.setOptions(rest[1:end]) {
			return aptEntry{}, false
		}
		rest = rest[end+1:]
	}
	f := strings.Fields(rest)
	if len(f) < 2 || !httpURI(f[0]) {
		return aptEntry{}, false
	}
	e.URIs, e.Suites, e.Components = f[:1], f[1:2], f[2:]
	return e, true
}

// setOptions reads the options of a one-line entry (arch=, signed-by=,
// trusted=); an option without "="
// makes the line malformed.
func (e *aptEntry) setOptions(opts string) bool {
	for _, o := range strings.Fields(opts) {
		k, v, ok := strings.Cut(o, "=")
		if !ok || k == "" {
			return false
		}
		switch strings.ToLower(k) {
		case "arch":
			e.Archs = strings.Join(strings.Split(v, ","), " ")
		case "signed-by":
			e.SignedBy = v
		case "trusted":
			e.Trusted = v
		}
	}
	return true
}

// httpURI reports whether u is an http or https URL with a host (cdrom:,
// file:, mirror+… and the like are never matched).
func httpURI(u string) bool {
	p, err := url.Parse(u)
	if err != nil || p.Host == "" {
		return false
	}
	scheme := strings.ToLower(p.Scheme)
	return scheme == "http" || scheme == "https"
}

// stanza is a paragraph's line range (first and last line, both included).
type stanza struct{ first, last int }

// paragraphs splits deb822 lines into paragraphs at blank (or
// whitespace-only) lines.
func paragraphs(lines []string) []stanza {
	var out []stanza
	start := -1
	for i, l := range lines {
		switch {
		case strings.TrimSpace(l) != "":
			if start < 0 {
				start = i
			}
		case start >= 0:
			out = append(out, stanza{start, i - 1})
			start = -1
		}
	}
	if start >= 0 {
		out = append(out, stanza{start, len(lines) - 1})
	}
	return out
}

// parseDeb822 returns the recognised stanzas of a *.sources file.
func parseDeb822(name string, lines []string) []aptEntry {
	var out []aptEntry
	for _, p := range paragraphs(lines) {
		fields, ok := stanzaFields(lines[p.first : p.last+1])
		if !ok {
			continue
		}
		if e, ok := deb822Entry(fields); ok {
			e.File, e.Deb822, e.Index = name, true, p.last
			out = append(out, e)
		}
	}
	return out
}

// field is one deb822 field: its first line's value and its continuation
// lines verbatim (without line endings).
type field struct {
	first string
	cont  []string
}

// words are the field's whitespace-separated values (none for a missing
// field).
func (f *field) words() []string {
	if f == nil {
		return nil
	}
	return strings.Fields(f.first + " " + strings.Join(f.cont, " "))
}

// verbatim is the field's value as aptEntry.SignedBy keeps it.
func (f *field) verbatim() string {
	var b strings.Builder
	b.WriteString(f.first)
	for _, c := range f.cont {
		b.WriteString("\n" + c)
	}
	return b.String()
}

// stanzaFields reads a paragraph's fields by lower-case name. Comment lines
// are skipped; a continuation line without a field, a line without a
// colon or a field given twice makes the paragraph malformed (ok false).
func stanzaFields(lines []string) (map[string]*field, bool) {
	fields := map[string]*field{}
	var cur *field
	for _, l := range lines {
		t := lineText(l)
		switch {
		case strings.HasPrefix(t, "#"):
			continue
		case t[0] == ' ' || t[0] == '\t':
			if cur == nil {
				return nil, false
			}
			cur.cont = append(cur.cont, t)
			continue
		}
		name, value, found := strings.Cut(t, ":")
		key := strings.ToLower(name)
		if _, dup := fields[key]; !found || name == "" || strings.ContainsAny(name, " \t") || dup {
			return nil, false
		}
		cur = &field{first: strings.TrimSpace(value)}
		fields[key] = cur
	}
	return fields, true
}

// enabledFalse are the Enabled values apt reads as false.
var enabledFalse = []string{"no", "false", "off", "without", "disable", "0"}

// deb822Entry is the entry of a stanza's fields: Types must name deb,
// Enabled must not be false, and URIs (all http or https) and Suites must be
// there.
func deb822Entry(fields map[string]*field) (aptEntry, bool) {
	enabled := fields["enabled"]
	if enabled != nil && slices.Contains(enabledFalse, strings.ToLower(enabled.first)) {
		return aptEntry{}, false
	}
	uris, suites := fields["uris"].words(), fields["suites"].words()
	if !slices.Contains(fields["types"].words(), "deb") || len(uris) == 0 || len(suites) == 0 || !allHTTP(uris) {
		return aptEntry{}, false
	}
	e := aptEntry{
		URIs: uris, Suites: suites, Components: fields["components"].words(),
		Archs: strings.Join(fields["architectures"].words(), " "), HasEnabled: enabled != nil,
		Trusted:   strings.Join(fields["trusted"].words(), " "),
		HasDebSrc: slices.Contains(fields["types"].words(), "deb-src"),
	}
	if sb := fields["signed-by"]; sb != nil {
		e.SignedBy = sb.verbatim()
	}
	return e, true
}

func allHTTP(uris []string) bool {
	for _, u := range uris {
		if !httpURI(u) {
			return false
		}
	}
	return true
}

// sameAptURL reports whether a and b name the same repository: the same
// host (lower case, the default ports 80 and 443 dropped) and path (trailing
// "/" trimmed); the scheme is ignored.
func sameAptURL(a, b string) bool {
	ha, pa, okA := aptURLKey(a)
	hb, pb, okB := aptURLKey(b)
	return okA && okB && ha == hb && pa == pb
}

// aptURLKey is the host and path sameAptURL compares.
func aptURLKey(raw string) (host, p string, ok bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", "", false
	}
	host = strings.ToLower(u.Hostname())
	if port := u.Port(); port != "" && port != "80" && port != "443" {
		host = net.JoinHostPort(host, port)
	}
	return host, strings.TrimRight(u.Path, "/"), true
}

// matches reports whether one of e's URIs is the repository at u.
func (e aptEntry) matches(u string) bool {
	return slices.ContainsFunc(e.URIs, func(x string) bool { return sameAptURL(x, u) })
}
