// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"regexp"
	"strings"
)

// The pypi prefill spec screen below mirrors the storage agent's checkSpec
// (server-agent/internal/mirror/prefill/uv.go) line for line: the agent
// refuses the same specs before it runs uv, and the gateway refuses them
// when the prefill list is saved, so a spec that would only fail on the
// resolver never reaches it (defense in depth). The rules follow the
// agent's with two known edges: the gateway refuses every control character
// in a spec, a tab included (validateMirrorPrefill), where the agent allows a
// tab; and a spec that is only a comment passes both screens though it holds
// no requirement. Neither edge lets a spec through that the agent would
// refuse.

// mirrorPrefillUVType is the prefill entry type the agent resolves with uv.
const mirrorPrefillUVType = "pypi"

// mirrorSpecRequirementRE is a name-based PEP 508 requirement without its
// marker: a project name, optional extras and an optional version specifier
// list (the agent's requirementRe).
var mirrorSpecRequirementRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9._-]*[A-Za-z0-9])?\s*(?:\[[A-Za-z0-9._,\s-]*\])?\s*(?:[<>=!~][A-Za-z0-9.*+!_,<>=~\s-]*)?$`)

// mirrorSpecOptionRE finds an option inside a requirement line (uv reads
// per-line options after a requirement; the agent's optionRe).
var mirrorSpecOptionRE = regexp.MustCompile(`\s-`)

// mirrorSpecArchiveSuffixes make a bare name a local file to uv.
var mirrorSpecArchiveSuffixes = []string{".whl", ".zip", ".tar", ".tar.gz", ".tgz", ".tar.bz2", ".tar.xz"}

// checkMirrorPrefillSpecLine returns why the agent would refuse one line of a
// pypi spec ("" = acceptable): its comment stripped, it must be blank or a
// plain name-based requirement -- not an option line (-r, -c, -e,
// --index-url, --find-links, ...), no URL, file: reference, direct reference
// (name @ url), local path or archive, no per-requirement option or
// continuation, and a marker built only from identifiers, comparison
// operators, parentheses and plain quoted strings.
func checkMirrorPrefillSpecLine(l string) string {
	if strings.ContainsAny(l, "\u2028\u2029") {
		// The agent refuses Unicode line and paragraph separators
		// anywhere, comments included, like control characters.
		return "control character"
	}
	l = strings.TrimSpace(stripMirrorSpecComment(l))
	if l == "" {
		return ""
	}
	req, marker, hasMarker := strings.Cut(l, ";")
	req = strings.TrimSpace(req)
	switch {
	case strings.HasPrefix(l, "-"):
		return "option line"
	case strings.Contains(l, "://") || strings.Contains(strings.ToLower(l), "file:"):
		return "URL or file reference"
	case strings.Contains(req, "@"):
		return "direct reference"
	case strings.HasSuffix(l, "\\"):
		return "line continuation"
	case mirrorSpecOptionRE.MatchString(l):
		return "option after a requirement"
	case !mirrorSpecRequirementRE.MatchString(req) || hasMirrorSpecArchiveSuffix(req):
		return "not a name-based requirement"
	case hasMarker && !validMirrorSpecMarker(marker):
		return "not a plain marker"
	}
	return ""
}

// validMirrorSpecMarker reports whether m is made only of identifiers (names,
// and/or/in/not), whitespace, the operators < > = ! ~, parentheses and quoted
// strings holding printable ASCII other than the quote, a backslash, @ and :.
func validMirrorSpecMarker(m string) bool {
	for i := 0; i < len(m); {
		n := mirrorSpecMarkerTokenLen(m[i:])
		if n == 0 {
			return false
		}
		i += n
	}
	return true
}

// mirrorSpecMarkerTokenLen returns the length of the marker token at the
// start of m (a single character, an identifier or a quoted string), 0 when
// m does not start with a valid one.
func mirrorSpecMarkerTokenLen(m string) int {
	c := m[0]
	switch {
	case c == ' ' || c == '\t' || c == '(' || c == ')' || strings.IndexByte("<>=!~", c) >= 0:
		return 1
	case c == '_' || isMirrorSpecLetter(c):
		i := 0
		for i < len(m) && (m[i] == '_' || m[i] == '.' || isMirrorSpecLetter(m[i]) || isMirrorSpecDigit(m[i])) {
			i++
		}
		return i
	case c == '\'' || c == '"':
		end := strings.IndexByte(m[1:], c)
		if end < 0 || !plainMirrorSpecQuoted(m[1:1+end]) {
			return 0
		}
		return end + 2
	}
	return 0
}

// plainMirrorSpecQuoted reports whether s holds only printable ASCII other
// than a backslash, @ and :.
func plainMirrorSpecQuoted(s string) bool {
	for _, q := range []byte(s) {
		if q < 0x20 || q > 0x7e || q == '\\' || q == '@' || q == ':' {
			return false
		}
	}
	return true
}

func isMirrorSpecLetter(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }

func isMirrorSpecDigit(c byte) bool { return c >= '0' && c <= '9' }

// stripMirrorSpecComment drops a "#" comment: one at the start of the line or
// after whitespace, as requirements files define it.
func stripMirrorSpecComment(l string) string {
	for i := 0; i < len(l); i++ {
		if l[i] == '#' && (i == 0 || l[i-1] == ' ' || l[i-1] == '\t') {
			return l[:i]
		}
	}
	return l
}

func hasMirrorSpecArchiveSuffix(req string) bool {
	low := strings.ToLower(req)
	for _, s := range mirrorSpecArchiveSuffixes {
		if strings.HasSuffix(low, s) {
			return true
		}
	}
	return false
}
