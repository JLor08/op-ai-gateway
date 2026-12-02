// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package gwurl holds the gateway URL rules shared by all targets and derives
// stable, client-compatible names from the gateway's domain.
package gwurl

import (
	"crypto/sha256"
	"encoding/hex"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/net/idna"
)

// Error is a user-facing URL validation failure (German message).
type Error struct {
	Msg string
}

func (e *Error) Error() string { return e.Msg }

func fail(msg string) error { return &Error{Msg: msg} }

const (
	maxDisplayNameLen = 60
	keptPrefixLen     = 51
	hashLen           = 8
)

var nonNameChars = regexp.MustCompile(`[^a-z0-9]+`)

// messages is the per-reference set of user-facing parse failures.
type messages struct {
	empty       string
	invalid     string
	credentials string
	https       string
}

var (
	claudeMessages = messages{
		empty:       "Eine gültige Gateway-URL eingeben.",
		invalid:     "Die Gateway-URL ist ungültig.",
		credentials: "Die Gateway-URL darf keine Zugangsdaten, Query oder Fragment enthalten.",
		https:       "HTTPS erforderlich; HTTP ist nur für Loopback-Adressen erlaubt.",
	}
	codexMessages = messages{
		empty:       "Gateway-URL: HTTPS ohne Zugangsdaten, Query oder Fragment verwenden.",
		invalid:     "Ungültige Gateway-URL.",
		credentials: "Gateway-URL: HTTPS ohne Zugangsdaten, Query oder Fragment verwenden.",
		https:       "HTTP ist nur für localhost oder eine Loopback-IP erlaubt.",
	}
)

// parts is a syntactically validated gateway URL.
type parts struct {
	scheme string
	host   string // authority including port and IPv6 brackets
	path   string // decoded path, trailing slashes retained
	epath  string // escaped path, trailing slashes retained
}

func hasControlOrSpace(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || r < 32 || r == 127 {
			return true
		}
	}
	return false
}

// IsLoopback reports whether host (without port or brackets) is localhost or
// a loopback IP address, the only hosts plain HTTP is allowed for.
func IsLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Unmap().IsLoopback()
}

func hasDotSegment(path string) bool {
	for seg := range strings.SplitSeq(path, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

// parse applies the checks common to both clients: shape, port range,
// no userinfo/query/fragment, HTTPS unless loopback.
func parse(value string, m messages) (parts, error) {
	if value == "" {
		return parts{}, fail(m.empty)
	}
	if hasControlOrSpace(value) {
		return parts{}, fail("Die Gateway-URL darf keine Leer- oder Steuerzeichen enthalten.")
	}
	if strings.Contains(value, `\`) {
		return parts{}, fail(m.invalid)
	}
	u, err := url.Parse(value)
	if err != nil {
		return parts{}, fail(m.invalid)
	}
	if port := u.Port(); port != "" {
		if n, perr := strconv.Atoi(port); perr != nil || n > 65535 {
			return parts{}, fail(m.invalid)
		}
	}
	host := u.Hostname()
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "https" && scheme != "http") || host == "" || u.User != nil || strings.ContainsAny(value, "?#") {
		return parts{}, fail(m.credentials)
	}
	if scheme == "http" && !IsLoopback(host) {
		return parts{}, fail(m.https)
	}
	return parts{scheme: scheme, host: u.Host, path: u.Path, epath: u.EscapedPath()}, nil
}

// ClaudeRoot accepts a gateway root or a known model API suffix and returns
// the root, retaining any custom path prefix.
func ClaudeRoot(raw string) (string, error) {
	p, err := parse(strings.TrimSpace(raw), claudeMessages)
	if err != nil {
		return "", err
	}
	if hasDotSegment(p.path) {
		return "", fail(claudeMessages.invalid)
	}
	path := strings.TrimRight(p.epath, "/")
	for _, suffix := range []string{"/anthropic/v1/models", "/anthropic/v1", "/v1/models", "/v1"} {
		if strings.HasSuffix(path, suffix) {
			path = strings.TrimRight(strings.TrimSuffix(path, suffix), "/")
			break
		}
	}
	return p.scheme + "://" + p.host + path, nil
}

// CodexBase accepts a gateway root, /v1 or /v1/models and returns the
// OpenAI-style base URL ending in /v1.
func CodexBase(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if hasControlOrSpace(value) || strings.Contains(value, `\`) {
		return "", fail("Die Gateway-URL enthält ungültige Zeichen.")
	}
	p, err := parse(value, codexMessages)
	if err != nil {
		return "", err
	}
	path := strings.TrimRight(p.epath, "/")
	switch {
	case path == "":
		path = "/v1"
	case strings.HasSuffix(path, "/v1/models"):
		path = strings.TrimSuffix(path, "/models")
	case !strings.HasSuffix(path, "/v1"):
		return "", fail("Gateway-URL muss die Basisadresse, /v1 oder /v1/models angeben.")
	}
	if hasDotSegment(path) || strings.Contains(path, "%") {
		return "", fail("Gateway-URL enthält einen mehrdeutigen Pfad.")
	}
	return p.scheme + "://" + p.host + path, nil
}

// asciiHost returns the lower-case ASCII (punycode) host of a normalised URL
// without trailing dot, port or path; ok is false if it cannot be encoded.
func asciiHost(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	host := strings.TrimRight(u.Hostname(), ".")
	if _, perr := netip.ParseAddr(host); perr == nil || isASCII(host) {
		return strings.ToLower(host), true
	}
	ascii, err := idna.Lookup.ToASCII(host)
	if err != nil {
		return "", false
	}
	return strings.ToLower(ascii), true
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= unicode.MaxASCII {
			return false
		}
	}
	return true
}

func hostName(host string) string {
	name := strings.Trim(nonNameChars.ReplaceAllString(host, "_"), "_")
	if name == "" {
		return "gateway"
	}
	if name[0] >= '0' && name[0] <= '9' {
		return "gateway_" + name
	}
	return name
}

// ClaudeDisplayName derives an ASCII name from the gateway domain that fits
// Claude Desktop's 60-character display limit; long names are truncated and
// suffixed with a stable hash of the host. If the host cannot be encoded the
// generic name "gateway" is returned.
func ClaudeDisplayName(root string) string {
	host, ok := asciiHost(root)
	if !ok {
		return "gateway"
	}
	name := hostName(host)
	if len(name) > maxDisplayNameLen {
		sum := sha256.Sum256([]byte(host))
		name = strings.TrimRight(name[:keptPrefixLen], "_") + "_" + hex.EncodeToString(sum[:])[:hashLen]
	}
	return name
}

// CodexProviderName derives a stable ASCII provider ID from the gateway
// domain; IDs reserved by Codex get a "gateway_" prefix.
func CodexProviderName(base string) string {
	host, ok := asciiHost(base)
	if !ok {
		return "gateway"
	}
	name := hostName(host)
	switch name {
	case "openai", "ollama", "lmstudio":
		return "gateway_" + name
	}
	return name
}
