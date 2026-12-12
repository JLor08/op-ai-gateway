// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package prefill

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// execWaitDelay bounds how long a resolver that was killed (timeout or
// cancellation) may keep its output pipes open.
const execWaitDelay = 5 * time.Second

// compileArgs is the uv argv (after the program name) resolving the spec on
// stdin for a target. The indexes travel in the environment (uvEnv), so the
// run token never shows in the process list.
func compileArgs(triple, python string) []string {
	return []string{
		"pip", "compile", "-",
		"--python-platform", triple,
		"--python-version", python,
		"--only-binary", ":all:",
		"--index-strategy", "unsafe-best-match",
		"--no-python-downloads",
		"--no-header", "--no-annotate", "--no-cache", "--quiet",
	}
}

// uvEnv is the resolver's whole environment: the agent's PATH, a temporary
// HOME, no uv configuration files (UV_NO_CONFIG leaves environment settings
// in force), defaultIndex as the default index and extra, when any, as the
// further indexes in order (UV_INDEX is space-separated).
func uvEnv(home, defaultIndex string, extra []string) []string {
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "UV_NO_CONFIG=1", "UV_DEFAULT_INDEX=" + defaultIndex}
	if len(extra) > 0 {
		env = append(env, "UV_INDEX="+strings.Join(extra, " "))
	}
	return env
}

// The bounds of a tool's buffered output: stdout is parsed (uv's pins), so
// an overflow is an error rather than a silently cut list; of stderr only
// the head is kept, which is all the log takes (boundedOutput).
const (
	maxToolStdout = 16 << 20
	maxToolStderr = 64 << 10
)

// errToolOutputTooLarge: a tool printed more than maxToolStdout bytes.
var errToolOutputTooLarge = errors.New("prefill: the tool's output is too large")

// execRun runs name with args, env and stdin under ctx and returns its
// stdout and stderr, both bounded (maxToolStdout, maxToolStderr). It is the
// default Options.Run.
func execRun(ctx context.Context, name string, args, env []string, stdin []byte) (stdout, stderr []byte, err error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = env
	cmd.Stdin = bytes.NewReader(stdin)
	out, errOut := &headWriter{limit: maxToolStdout}, &headWriter{limit: maxToolStderr}
	cmd.Stdout, cmd.Stderr = out, errOut
	cmd.WaitDelay = execWaitDelay
	err = cmd.Run()
	if err == nil && out.cut {
		err = errToolOutputTooLarge
	}
	return out.buf.Bytes(), errOut.buf.Bytes(), err
}

// headWriter keeps the first limit bytes written to it and drops the rest
// (cut reports that some were dropped); it never fails, so the tool is
// never stopped by a full pipe.
type headWriter struct {
	buf   bytes.Buffer
	limit int
	cut   bool
}

func (w *headWriter) Write(p []byte) (int, error) {
	if room := w.limit - w.buf.Len(); room < len(p) {
		w.cut = true
		w.buf.Write(p[:max(room, 0)])
		return len(p), nil
	}
	w.buf.Write(p)
	return len(p), nil
}

// toolNotFound reports whether a run failed because the program does not
// exist (as opposed to running and failing).
func toolNotFound(err error) bool {
	return errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist)
}

// pin is one line of the resolver's pinned list.
type pin struct {
	name    string // as printed
	version string
}

// pinRe matches a "name==version" line, with optional extras and anything
// after the version (a marker, a continuation) ignored.
var pinRe = regexp.MustCompile(`^([A-Za-z0-9](?:[A-Za-z0-9._-]*[A-Za-z0-9])?)\s*(?:\[[^\]]*\])?\s*==\s*([^\s;\\]+)`)

// parsePins reads the pinned list from the resolver's stdout. Comments,
// option lines and anything that is not a "name==version" pin are skipped.
func parsePins(out []byte) []pin {
	var pins []pin
	for line := range strings.SplitSeq(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "-") {
			continue
		}
		if m := pinRe.FindStringSubmatch(line); m != nil {
			pins = append(pins, pin{name: m[1], version: m[2]})
		}
	}
	return pins
}

// requirementRe is a name-based PEP 508 requirement without its marker: a
// project name, optional extras and an optional version specifier list.
var requirementRe = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9._-]*[A-Za-z0-9])?\s*(?:\[[A-Za-z0-9._,\s-]*\])?\s*(?:[<>=!~][A-Za-z0-9.*+!_,<>=~\s-]*)?$`)

// optionRe finds an option inside a requirement line (uv reads per-line
// options after a requirement).
var optionRe = regexp.MustCompile(`\s-`)

// archiveSuffixes make a bare name a local file to uv.
var archiveSuffixes = []string{".whl", ".zip", ".tar", ".tar.gz", ".tgz", ".tar.bz2", ".tar.xz"}

// checkSpec refuses a spec uv could use to reach anything but the indexes it
// is given. After CRLF is normalized to LF, the spec may hold no control
// character but tab and LF (uv also ends a line at a lone CR, and Unicode
// line separators are refused alike), so the lines checked are the lines uv
// reads. Each line, its comment stripped, must then be blank or a plain
// name-based requirement: not an option line (-r, -c, -e, --index-url,
// --find-links, ...), no URL, file: reference, direct reference (name @
// url), local path or archive, no per-requirement option or continuation,
// and a marker built only from identifiers, comparison operators,
// parentheses and plain quoted strings. It returns the 1-based number of the
// first refused line and why ("" = the spec is acceptable).
func checkSpec(spec string) (line int, reason string) {
	spec = strings.ReplaceAll(spec, "\r\n", "\n")
	if i := strings.IndexFunc(spec, refusedRune); i >= 0 {
		return strings.Count(spec[:i], "\n") + 1, "control character"
	}
	if !utf8.ValidString(spec) {
		return 0, "not UTF-8"
	}
	for i, l := range strings.Split(spec, "\n") {
		l = strings.TrimSpace(stripComment(l))
		if l == "" {
			continue
		}
		req, marker, hasMarker := strings.Cut(l, ";")
		req = strings.TrimSpace(req)
		switch {
		case strings.HasPrefix(l, "-"):
			return i + 1, "option line"
		case strings.Contains(l, "://") || strings.Contains(strings.ToLower(l), "file:"):
			return i + 1, "URL or file reference"
		case strings.Contains(req, "@"):
			return i + 1, "direct reference"
		case strings.HasSuffix(l, "\\"):
			return i + 1, "line continuation"
		case optionRe.MatchString(l):
			return i + 1, "option after a requirement"
		case !requirementRe.MatchString(req) || hasArchiveSuffix(req):
			return i + 1, "not a name-based requirement"
		case hasMarker && !validMarker(marker):
			return i + 1, "not a plain marker"
		}
	}
	return 0, ""
}

// refusedRune reports a control character other than tab and LF, or a
// Unicode line or paragraph separator.
func refusedRune(r rune) bool {
	if r == '\t' || r == '\n' {
		return false
	}
	return unicode.IsControl(r) || r == '\u2028' || r == '\u2029'
}

// validMarker reports whether m is made only of identifiers (names, and/or/
// in/not), whitespace, the operators < > = ! ~, parentheses and quoted
// strings holding printable ASCII other than the quote, a backslash, @ and :.
func validMarker(m string) bool {
	for i := 0; i < len(m); {
		n := markerTokenLen(m[i:])
		if n == 0 {
			return false
		}
		i += n
	}
	return true
}

// markerTokenLen returns the length of the marker token at the start of m (a
// single character, an identifier or a quoted string), 0 when m does not
// start with a valid one.
func markerTokenLen(m string) int {
	c := m[0]
	switch {
	case c == ' ' || c == '\t' || c == '(' || c == ')' || strings.IndexByte("<>=!~", c) >= 0:
		return 1
	case c == '_' || isLetter(c):
		i := 0
		for i < len(m) && (m[i] == '_' || m[i] == '.' || isLetter(m[i]) || isDigit(m[i])) {
			i++
		}
		return i
	case c == '\'' || c == '"':
		end := strings.IndexByte(m[1:], c)
		if end < 0 || !plainQuoted(m[1:1+end]) {
			return 0
		}
		return end + 2
	}
	return 0
}

// plainQuoted reports whether s holds only printable ASCII other than a
// backslash, @ and :.
func plainQuoted(s string) bool {
	for _, q := range []byte(s) {
		if q < 0x20 || q > 0x7e || q == '\\' || q == '@' || q == ':' {
			return false
		}
	}
	return true
}

func isLetter(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// hasRequirements reports whether spec holds a line other than blanks and
// comments.
func hasRequirements(spec string) bool {
	for l := range strings.SplitSeq(spec, "\n") {
		if strings.TrimSpace(stripComment(l)) != "" {
			return true
		}
	}
	return false
}

// stripComment drops a "#" comment: one at the start of the line or after
// whitespace, as requirements files define it.
func stripComment(l string) string {
	for i := 0; i < len(l); i++ {
		if l[i] == '#' && (i == 0 || l[i-1] == ' ' || l[i-1] == '\t') {
			return l[:i]
		}
	}
	return l
}

func hasArchiveSuffix(req string) bool {
	low := strings.ToLower(req)
	for _, s := range archiveSuffixes {
		if strings.HasSuffix(low, s) {
			return true
		}
	}
	return false
}

// pep440Re is the PEP 440 version grammar (with its alternate spellings), on
// a lower-cased version.
var pep440Re = regexp.MustCompile(`^v?(?:(\d+)!)?(\d+(?:\.\d+)*)` +
	`(?:[-_.]?(alpha|a|beta|b|preview|pre|c|rc)[-_.]?(\d+)?)?` +
	`(?:-(\d+)|[-_.]?(post|rev|r)[-_.]?(\d+)?)?` +
	`(?:[-_.]?(dev)[-_.]?(\d+)?)?` +
	`(?:\+([a-z0-9]+(?:[-_.][a-z0-9]+)*))?$`)

// preSpellings maps the pre-release spellings to their normal form.
var preSpellings = map[string]string{"alpha": "a", "a": "a", "beta": "b", "b": "b", "c": "rc", "pre": "rc", "preview": "rc", "rc": "rc"}

// canonicalVersion is the PEP 440 normal form of v (lower case, no leading
// v, leading zeros dropped, alternate spellings and separators normalized),
// so a pin compares equal to the version in a wheel's file name however
// either is spelled. A string that is no PEP 440 version is only
// lower-cased.
func canonicalVersion(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	m := pep440Re.FindStringSubmatch(v)
	if m == nil {
		return v
	}
	var b strings.Builder
	if m[1] != "" && trimZeros(m[1]) != "0" {
		b.WriteString(trimZeros(m[1]) + "!")
	}
	for i, seg := range strings.Split(m[2], ".") {
		if i > 0 {
			b.WriteByte('.')
		}
		b.WriteString(trimZeros(seg))
	}
	if m[3] != "" {
		b.WriteString(preSpellings[m[3]] + trimZeros(m[4]))
	}
	switch {
	case m[5] != "":
		b.WriteString(".post" + trimZeros(m[5]))
	case m[6] != "":
		b.WriteString(".post" + trimZeros(m[7]))
	}
	if m[8] != "" {
		b.WriteString(".dev" + trimZeros(m[9]))
	}
	if m[10] != "" {
		b.WriteString("+" + canonicalLocal(m[10]))
	}
	return b.String()
}

// canonicalLocal normalizes the separators of a local version label to dots
// and drops the leading zeros of its numeric segments.
func canonicalLocal(label string) string {
	local := strings.FieldsFunc(label, func(r rune) bool { return r == '-' || r == '_' || r == '.' })
	for i, seg := range local {
		if isDigits(seg) {
			local[i] = trimZeros(seg)
		}
	}
	return strings.Join(local, ".")
}

// trimZeros drops the leading zeros of a digit string ("" and "000" are
// "0").
func trimZeros(d string) string {
	if t := strings.TrimLeft(d, "0"); t != "" {
		return t
	}
	return "0"
}

func isDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}
