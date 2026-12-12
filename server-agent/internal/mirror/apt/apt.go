// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package apt is the mirror adapter for Debian and Ubuntu archives
// (apt-get). The signed release files (InRelease, Release, Release.gpg) are
// passed through byte for byte; everything else is verified against what a
// held release lists:
//
//   - an index below dists/<suite>/ (Packages, Translation, Contents, ...)
//     must be listed in the suite's release's SHA256 section and is stored
//     under its by-hash key, so a later by-hash request of the same content
//     is a hit;
//   - a package file below pool/ must be listed in a held Packages file of
//     the source, whose SHA256 it is checked against.
//
// What a release or a Packages file does not list is answered with a plain
// 404 without asking the upstream. A signature is never verified here:
// apt-get on the client does that against the release files it got
// unchanged.
package apt

import (
	"log/slog"
	"net/http"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/sample"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// BaseURLField, SuiteSuffixesField and ComponentsField are the source's
	// config fields: the archive's base URL, the comma-separated suffixes
	// of the suites mirrored per codename ("" = the codename itself) and
	// the comma-separated components.
	BaseURLField       = "base_url"
	SuiteSuffixesField = "suite_suffixes"
	ComponentsField    = "components"
	// TargetCodename and TargetArch are the profile's target fields: the
	// distribution codename and the architecture.
	TargetCodename = "codename"
	TargetArch     = "arch"
)

const (
	// releaseTTL is how long a stored release file answers without a
	// refresh while online.
	releaseTTL = 5 * time.Minute
	// heldTTL makes a stored release the suite's release whatever its age:
	// an index is checked against the release apt-get last fetched through
	// the mirror, which is the stored one.
	heldTTL = 100 * 365 * 24 * time.Hour
	// releaseListTTL bounds how long the source's list of held releases is
	// reused; storing a release through the adapter renews it at once.
	releaseListTTL = time.Minute

	// maxCachedReleases bounds the parsed releases kept per adapter.
	maxCachedReleases = 256
	// maxCachedPackages bounds the stanzas of parsed Packages files kept.
	maxCachedPackages = 500000
	// maxFoundReleases bounds the held releases of a source looked at.
	maxFoundReleases = 256
)

type adapter struct{ st *state }

// state is what an adapter keeps across its handlers (one per source and
// origin, and the fills' peer handlers): the parsed releases and Packages
// files by (source, key) and the held release keys per source.
type state struct {
	releases *lru[*release]
	pools    *lru[*poolIndex]
	lists    *releaseLists
	log      *slog.Logger
	// parseMu serializes parsing Packages files, so concurrent lookups of
	// one not yet cached file parse it once (a large file decompresses to
	// tens of MiB).
	parseMu sync.Mutex
}

func newState(maxPackages int) *state {
	return &state{
		releases: newLRU[*release](maxCachedReleases, func(*release) int { return 1 }),
		pools:    newLRU[*poolIndex](maxPackages, func(p *poolIndex) int { return max(1, len(p.files)) }),
		lists:    newReleaseLists(time.Now),
		log:      slog.Default(),
	}
}

// New returns the apt adapter.
func New() mirror.Adapter { return adapter{st: newState(maxCachedPackages)} }

func (adapter) BaseURLField() string { return BaseURLField }

// suffixEntry is one suite suffix: "-" and a lower-case word that may hold
// inner hyphens (-proposed-updates).
const suffixEntry = "-[a-z][a-z0-9-]{0,30}"

// The descriptor's patterns (the gateway matches them whole) and
// architectures. Prefill checks a run's values against the same rules
// (ValidSuiteSuffixes, ValidComponents, ValidCodename, ValidArch).
const (
	suiteSuffixesPattern = "(" + suffixEntry + ")?(,(" + suffixEntry + ")?){0,15}"
	componentsPattern    = "[a-z0-9][a-z0-9/-]{0,63}(,[a-z0-9][a-z0-9/-]{0,63}){0,15}"
	codenamePattern      = "[a-z][a-z0-9-]{1,31}"
	// DefaultArch is the target architecture when the target names none.
	DefaultArch = "amd64"
)

var (
	arches          = []string{"amd64", "arm64", "armhf", "i386", "ppc64el", "riscv64", "s390x"}
	suiteSuffixesRe = wholeRe(suiteSuffixesPattern)
	componentsRe    = wholeRe(componentsPattern)
	codenameRe      = wholeRe(codenamePattern)
)

func wholeRe(pattern string) *regexp.Regexp { return regexp.MustCompile("^(?:" + pattern + ")$") }

// ValidSuiteSuffixes reports whether v is a valid suite_suffixes value.
func ValidSuiteSuffixes(v string) bool { return suiteSuffixesRe.MatchString(v) }

// ValidComponents reports whether v is a valid components value.
func ValidComponents(v string) bool { return componentsRe.MatchString(v) }

// ValidCodename reports whether v is a valid target codename.
func ValidCodename(v string) bool { return codenameRe.MatchString(v) }

// ValidArch reports whether v is one of the type's target architectures.
func ValidArch(v string) bool { return slices.Contains(arches, v) }

func (adapter) Type() sample.MirrorType {
	ubuntu := "main,restricted,universe,multiverse"
	debian := "main,contrib,non-free,non-free-firmware"
	return sample.MirrorType{
		Type: "apt", AdapterVersion: 1, Tool: "apt-get",
		ConfigFields: []sample.MirrorField{
			{Name: BaseURLField, Kind: "url", Required: true},
			{Name: SuiteSuffixesField, Kind: "pattern", Pattern: suiteSuffixesPattern},
			{Name: ComponentsField, Kind: "pattern", Required: true, Pattern: componentsPattern},
		},
		TargetFields: []sample.MirrorField{
			{Name: TargetCodename, Kind: "pattern", Required: true, Pattern: codenamePattern},
			{Name: TargetArch, Kind: "enum", Enum: slices.Clone(arches), Default: DefaultArch},
		},
		Presets: []sample.MirrorPreset{
			preset("ubuntu", "https://archive.ubuntu.com/ubuntu/", ",-updates,-backports", ubuntu),
			preset("ubuntu-security", "https://security.ubuntu.com/ubuntu/", "-security", ubuntu),
			preset("debian", "https://deb.debian.org/debian/", ",-updates", debian),
			preset("debian-security", "https://security.debian.org/debian-security/", "-security", debian),
		},
	}
}

func preset(name, base, suffixes, components string) sample.MirrorPreset {
	return sample.MirrorPreset{
		Name: name,
		Config: map[string]string{
			BaseURLField: base, SuiteSuffixesField: suffixes, ComponentsField: components,
		},
		RedirectHosts: []string{},
	}
}

func (a adapter) Handler(env mirror.Env) http.Handler {
	if _, err := env.Source.BaseHost(); err != nil {
		slog.Default().Error("mirror: apt source has no usable base URL", "source", env.Source.Name)
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			mirror.WriteError(w, mirror.ErrHostNotAllowed)
		})
	}
	st := a.st
	if st == nil { // the zero adapter
		st = newState(maxCachedPackages)
	}
	// The base URL may be configured without its trailing slash.
	base := strings.TrimSuffix(env.Source.Config[env.Source.BaseURLField], "/") + "/"
	return &handler{env: env, base: base, st: st}
}

// Suites returns the suites of codename: the codename followed by each
// comma-separated suffix, in order ("" stands for the codename itself).
func Suites(codename, suffixes string) []string {
	parts := strings.Split(suffixes, ",")
	out := make([]string, 0, len(parts))
	for _, s := range parts {
		out = append(out, codename+s)
	}
	return out
}

// maxPackageSpec bounds a package spec of a prefill list.
const maxPackageSpec = 200

var packageSpecRe = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]+(=[0-9][A-Za-z0-9.+~:-]{0,127})?$`)

// ValidPackageSpec reports whether spec is a package name with an optional
// "=<version>", at most 200 bytes. A spec can never start with "-", so it
// cannot be read as an apt-get option.
func ValidPackageSpec(spec string) bool {
	return len(spec) <= maxPackageSpec && packageSpecRe.MatchString(spec)
}

// ByHashKey is the store key, and the archive path, of the content with
// SHA-256 hex listed in directory dir of suite ("" = the suite's own
// directory).
func ByHashKey(suite, dir, hex string) string {
	if dir == "" {
		return distsPrefix + suite + "/" + byHashSHA256 + "/" + hex
	}
	return distsPrefix + suite + "/" + dir + "/" + byHashSHA256 + "/" + hex
}
