// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"bytes"
	"cmp"
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The per-type prefill spec rules. A type with an entry in
// mirrorPrefillSpecCheckers has its spec checked and stored in canonical
// form; a type without one keeps the generic rule (a trimmed, bounded spec
// of printable text, validateMirrorPrefill). The source types the rules
// name:
const (
	// mirrorPrefillUVType is the prefill entry type the agent resolves with
	// uv.
	mirrorPrefillUVType = "pypi"
	mirrorHFType        = "huggingface"
	mirrorFilesType     = "files"
	mirrorAptType       = "apt"
	mirrorOCIType       = "oci"
	// mirrorBaseURLField is the config value holding a source's upstream
	// base URL in the files, apt and oci descriptors: a files entry must lie
	// below it (mirrorFilesURLCovered), an oci reference's domain must be its
	// host (mirrorOCIRefCovered), and an apt source's travels to the client
	// (mirrorClientConfigKeys).
	mirrorBaseURLField = "base_url"
)

// mirrorPrefillSpecCheckers check one trimmed, printable spec of their type
// and return its canonical form and the subject a coverage rule
// (mirrorPrefillCoverage) reads -- the file URL for files, the canonical
// spec otherwise -- or why it is refused.
var mirrorPrefillSpecCheckers = map[string]func(spec string) (canonical, subject, reason string){
	mirrorPrefillUVType: canonicalIsSubject(checkPypiPrefillSpec),
	mirrorHFType:        canonicalIsSubject(checkHFPrefillSpec),
	mirrorFilesType:     checkFilesPrefillSpec,
	mirrorAptType:       canonicalIsSubject(checkAptPrefillSpec),
	mirrorOCIType:       checkOCIPrefillSpec,
}

// canonicalIsSubject adapts a checker whose coverage subject is its
// canonical spec.
func canonicalIsSubject(check func(string) (string, string)) func(string) (string, string, string) {
	return func(spec string) (string, string, string) {
		canonical, reason := check(spec)
		return canonical, canonical, reason
	}
}

// mirrorPrefillJSONSpecs are the types whose specs are JSON objects: their
// spec is compacted (json.Compact) before the printable-text check, so a
// formatted spec is accepted and stored canonical.
var mirrorPrefillJSONSpecs = map[string]bool{mirrorHFType: true, mirrorFilesType: true}

// mirrorPrefillCoverage holds, per type whose entries must lie below one of
// the profile's sources of that type, whether the configs of those sources
// cover an entry's subject (what its checker returned). A type without an
// entry needs no coverage. A source write that changes the config of such a
// type's source rechecks the profiles holding it (recheckSourceProfiles).
var mirrorPrefillCoverage = map[string]func(subject string, configs []map[string]string) bool{
	mirrorFilesType: mirrorFilesURLCovered,
	mirrorOCIType:   mirrorOCIRefCovered,
}

// mirrorPrefillCoverageSubject names what a coverage rule matches, for the
// refusal of an uncovered entry ("no files source of the profile covers the
// URL").
var mirrorPrefillCoverageSubject = map[string]string{
	mirrorFilesType: "the URL",
	mirrorOCIType:   "the registry",
}

// checkPypiPrefillSpec is the pypi line screen (checkMirrorPrefillSpecLine);
// the canonical spec is the trimmed spec itself.
func checkPypiPrefillSpec(spec string) (string, string) {
	return spec, checkMirrorPrefillSpecLine(spec)
}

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

// The huggingface and files spec rules below mirror the agent's parseHFSpec
// (server-agent/internal/mirror/prefill/hf.go) and parseFilesSpec
// (prefill/files.go): a canonical spec passes the agent's parser, and a spec
// the agent would refuse is refused here already, when the list is saved.
// The gateway is stricter in one respect: keys must be spelled exactly (the
// agent's JSON decoder also matches them case-insensitively).

// Bounds of the huggingface and files specs (the agent's).
const (
	maxMirrorHFPatterns     = 32
	maxMirrorHFPatternBytes = 200
	maxMirrorFilesURLBytes  = 2048
)

// mirrorHFSpec is a huggingface spec in canonical key order; Exclude is
// always present.
type mirrorHFSpec struct {
	Repo     string   `json:"repo"`
	RepoType string   `json:"repo_type"`
	Revision string   `json:"revision"`
	Include  []string `json:"include"`
	Exclude  []string `json:"exclude"`
}

// mirrorFilesSpec is a files spec in canonical key order.
type mirrorFilesSpec struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256,omitempty"`
}

// decodeMirrorSpecObject decodes a JSON object holding only the keys allowed
// (spelled exactly) into v, with nothing after it.
func decodeMirrorSpecObject(spec string, allowed []string, v any) bool {
	var keys map[string]json.RawMessage
	if json.Unmarshal([]byte(spec), &keys) != nil || keys == nil {
		return false
	}
	for k := range keys {
		if !slices.Contains(allowed, k) {
			return false
		}
	}
	return json.Unmarshal([]byte(spec), v) == nil
}

// encodeMirrorSpec is v's compact JSON without HTML escaping.
func encodeMirrorSpec(v any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if enc.Encode(v) != nil {
		return ""
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// checkHFPrefillSpec checks a huggingface spec: a JSON object of only repo,
// repo_type, revision, include and exclude; repo a repository id
// (validHFRepo); repo_type model (default) or dataset; revision per
// validHFRevision (default main); 1..32 include and 0..32 exclude patterns
// of 1..200 bytes of printable text. The canonical spec has every key, in
// that order.
func checkHFPrefillSpec(spec string) (string, string) {
	var s mirrorHFSpec
	if !decodeMirrorSpecObject(spec, []string{"repo", "repo_type", "revision", "include", "exclude"}, &s) {
		return "", "not a JSON object of repo, repo_type, revision, include and exclude"
	}
	s.RepoType = cmp.Or(s.RepoType, "model")
	s.Revision = cmp.Or(s.Revision, "main")
	switch {
	case !validHFRepo(s.Repo):
		return "", "repo is not a repository id"
	case s.RepoType != "model" && s.RepoType != "dataset":
		return "", "repo_type is neither model nor dataset"
	case !validHFRevision(s.Revision):
		return "", "revision is not a usable revision"
	case len(s.Include) == 0 || len(s.Include) > maxMirrorHFPatterns || len(s.Exclude) > maxMirrorHFPatterns:
		return "", "include needs 1 to 32 patterns, exclude at most 32"
	case !validMirrorHFPatterns(s.Include) || !validMirrorHFPatterns(s.Exclude):
		return "", "a pattern is empty, longer than 200 bytes, not printable text or holds a comma"
	}
	if s.Exclude == nil {
		s.Exclude = []string{}
	}
	return encodeMirrorSpec(s), ""
}

// validMirrorHFPatterns reports whether every pattern is usable: not empty,
// at most maxMirrorHFPatternBytes of printable UTF-8 and without a comma.
// The portal edits a pattern list as one comma-separated field, so a comma
// inside a pattern would not survive an edit; Hugging Face's fnmatch has no
// brace syntax, so a pattern with a comma is of little use anyway. The
// agent accepts a superset.
func validMirrorHFPatterns(list []string) bool {
	return !slices.ContainsFunc(list, func(p string) bool {
		return p == "" || len(p) > maxMirrorHFPatternBytes || !utf8.ValidString(p) || strings.ContainsFunc(p, unicode.IsControl) ||
			strings.Contains(p, ",")
	})
}

// checkFilesPrefillSpec checks a files spec: a JSON object of url and an
// optional sha256; url an absolute https URL without userinfo, query or
// fragment (checkMirrorHTTPSURL) of at most 2048 bytes whose decoded path
// names a file (mirrorFilesPath); sha256 64 hex digits, stored lower-cased.
// It returns the canonical spec and its url.
func checkFilesPrefillSpec(spec string) (canonical, fileURL, reason string) {
	var s mirrorFilesSpec
	if !decodeMirrorSpecObject(spec, []string{"url", "sha256"}, &s) {
		return "", "", "not a JSON object of url and sha256"
	}
	if len(s.URL) > maxMirrorFilesURLBytes || checkMirrorHTTPSURL(s.URL) != nil {
		return "", "", "url is not an absolute https URL of at most 2048 bytes without userinfo, query or fragment"
	}
	if u, err := url.Parse(s.URL); err != nil || !mirrorFilesPath(u.Path) {
		return "", "", "url does not name a file (an empty, . or .. segment, a control character or ?)"
	}
	if s.SHA256 != "" {
		s.SHA256 = strings.ToLower(s.SHA256)
		if !mirrorSHA256RE.MatchString(s.SHA256) {
			return "", "", "sha256 is not 64 hex digits"
		}
	}
	return encodeMirrorSpec(s), s.URL, ""
}

var mirrorSHA256RE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// mirrorFilesPath reports whether a decoded URL path names a file the way
// the files adapter accepts one (the agent's filesPath): "/" and segments
// none of which is empty, "." or "..", without a control character or "?".
func mirrorFilesPath(p string) bool {
	rest, ok := strings.CutPrefix(p, "/")
	if !ok || strings.ContainsFunc(rest, func(c rune) bool { return c < 0x20 || c == 0x7f || c == '?' }) {
		return false
	}
	for seg := range strings.SplitSeq(rest, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// mirrorFilesURLCovered reports whether a files entry's URL (the one
// checkFilesPrefillSpec returned) lies below the base URL of one of the
// files source configs (mirrorFilesCovers).
func mirrorFilesURLCovered(fileURL string, configs []map[string]string) bool {
	bases := make([]string, 0, len(configs))
	for _, cfg := range configs {
		if base := cfg[mirrorBaseURLField]; base != "" {
			bases = append(bases, base)
		}
	}
	return mirrorFilesCovers(fileURL, bases)
}

// mirrorFilesCovers reports whether one of bases covers rawURL the way the
// resolver matches a files entry to a source (the agent's filesSource): the
// base without a trailing "/", then "/" and a non-empty rest.
func mirrorFilesCovers(rawURL string, bases []string) bool {
	return slices.ContainsFunc(bases, func(base string) bool {
		base = strings.TrimSuffix(base, "/")
		rest, ok := strings.CutPrefix(rawURL, base+"/")
		return base != "" && ok && rest != ""
	})
}

// The apt and oci spec rules below mirror the agent's: the apt package spec
// of server-agent/internal/mirror/apt (packageSpecRe, maxPackageSpec) and the
// docker reference grammar of server-agent/internal/mirror/oci
// (ParseReference), re-implemented because the modules share no code. A spec
// the agent would refuse is refused when the list is saved.

// maxMirrorAptSpecBytes bounds an apt spec (the agent's maxPackageSpec).
const maxMirrorAptSpecBytes = 200

// mirrorAptSpecRE is an apt package name, optionally pinned to a version
// (name=version): no option, no release or architecture qualifier.
var mirrorAptSpecRE = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]+(=[0-9][A-Za-z0-9.+~:-]{0,127})?$`)

// checkAptPrefillSpec checks an apt spec: a package name of lower-case
// alphanumerics and + . - (at least two characters, not starting with a
// symbol), optionally "=" and a version starting with a digit, at most 200
// bytes. The canonical spec is the spec itself.
func checkAptPrefillSpec(spec string) (string, string) {
	if len(spec) > maxMirrorAptSpecBytes || !mirrorAptSpecRE.MatchString(spec) {
		return "", "not a package name, optionally =version, of at most 200 bytes"
	}
	return spec, ""
}

// Docker reference grammar (the agent's oci package).
const (
	// maxMirrorOCINameBytes bounds a repository name, with its domain when
	// it names one (the distribution spec's limit).
	maxMirrorOCINameBytes = 255
	// mirrorDockerHubDomain is the registry of a reference without a domain.
	mirrorDockerHubDomain = "docker.io"
	// mirrorOCILibraryPrefixField is the oci source config value that marks
	// the Docker Hub source (it maps official image names to library/<name>).
	mirrorOCILibraryPrefixField = "library_prefix"
)

var (
	mirrorOCINameRE   = regexp.MustCompile(`^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*(/[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*)*$`)
	mirrorOCITagRE    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
	mirrorOCIDigestRE = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	mirrorOCIDomainRE = regexp.MustCompile(`^(localhost|[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*)(:[0-9]{1,5})?$`)
	// mirrorDockerHubDomains are the domains that name Docker Hub ("" is a
	// reference without one); the agent's prefill matches them the same way.
	mirrorDockerHubDomains = []string{"", mirrorDockerHubDomain, "index.docker.io", "registry-1.docker.io"}
)

// checkOCIPrefillSpec checks an image reference in the docker grammar,
// [domain/]name[:tag|@sha256:<hex>]: the first path component is the domain
// when it holds a "." or ":", is "localhost" or has an upper-case letter (it
// is lower-cased); a reference with both a tag and a digest, or another
// digest algorithm, is refused. The canonical spec is the spec itself (the
// resolver parses it the same way); the subject is the domain, Docker Hub's
// spellings normalized to docker.io.
func checkOCIPrefillSpec(spec string) (canonical, domain, reason string) {
	const refused = "not an image reference [registry/]name[:tag|@sha256:digest]"
	rest, digest, hasDigest := strings.Cut(spec, "@")
	if hasDigest && !mirrorOCIDigestRE.MatchString(digest) {
		return "", "", refused
	}
	rest, tag, ok := cutMirrorOCITag(rest)
	if !ok || (hasDigest && tag != "") {
		return "", "", refused
	}
	domain, name, ok := cutMirrorOCIDomain(rest)
	if !ok || len(name) > maxMirrorOCINameBytes || !mirrorOCINameRE.MatchString(name) ||
		(domain != "" && len(domain)+1+len(name) > maxMirrorOCINameBytes) {
		return "", "", refused
	}
	if slices.Contains(mirrorDockerHubDomains, domain) {
		domain = mirrorDockerHubDomain
	}
	return spec, domain, ""
}

// cutMirrorOCITag splits a ":<tag>" after the last "/" off s; false when the
// tag is not a valid tag.
func cutMirrorOCITag(s string) (rest, tag string, ok bool) {
	i := strings.LastIndex(s, ":")
	if i <= strings.LastIndex(s, "/") {
		return s, "", true
	}
	return s[:i], s[i+1:], mirrorOCITagRE.MatchString(s[i+1:])
}

// cutMirrorOCIDomain splits the registry domain (lower-cased) off s when its
// first component is one; false when that domain is malformed.
func cutMirrorOCIDomain(s string) (domain, rest string, ok bool) {
	first, after, found := strings.Cut(s, "/")
	if !found || (!strings.ContainsAny(first, ".:") && first != "localhost" && strings.ToLower(first) == first) {
		return "", s, true
	}
	domain = strings.ToLower(first)
	return domain, after, mirrorOCIDomainRE.MatchString(domain)
}

// mirrorOCIRefCovered reports whether the oci source configs cover an image
// reference of domain (checkOCIPrefillSpec's subject) the way the resolver
// picks its source: Docker Hub needs a source with library_prefix "true",
// any other registry one whose base URL host equals the domain (compared
// lower-case, without a ":443").
func mirrorOCIRefCovered(domain string, configs []map[string]string) bool {
	if domain == mirrorDockerHubDomain {
		return slices.ContainsFunc(configs, func(cfg map[string]string) bool { return cfg[mirrorOCILibraryPrefixField] == "true" })
	}
	want := strings.TrimSuffix(strings.ToLower(domain), ":443")
	return slices.ContainsFunc(configs, func(cfg map[string]string) bool {
		u, err := url.Parse(cfg[mirrorBaseURLField])
		return err == nil && u.Host != "" && strings.TrimSuffix(strings.ToLower(u.Host), ":443") == want
	})
}
