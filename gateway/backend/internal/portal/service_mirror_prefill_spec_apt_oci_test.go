// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
	"strings"
	"testing"
)

// mirrorAptTypeDTO is the apt descriptor as the agent's adapter reports it
// (server-agent/internal/mirror/apt, adapter.Type): the patterns are the
// agent's, the suite suffix entry -[a-z][a-z0-9-]{0,30} included.
func mirrorAptTypeDTO() MirrorTypeDTO {
	suffix := "-[a-z][a-z0-9-]{0,30}"
	return MirrorTypeDTO{
		Type: "apt", AdapterVersion: 1, Tool: "apt-get",
		ConfigFields: []MirrorFieldDTO{
			{Name: "base_url", Kind: "url", Required: true},
			{Name: "suite_suffixes", Kind: "pattern", Pattern: "(" + suffix + ")?(,(" + suffix + ")?){0,15}"},
			{Name: "components", Kind: "pattern", Required: true, Pattern: "[a-z0-9][a-z0-9/-]{0,63}(,[a-z0-9][a-z0-9/-]{0,63}){0,15}"},
		},
		TargetFields: []MirrorFieldDTO{
			{Name: "codename", Kind: "pattern", Required: true, Pattern: "[a-z][a-z0-9-]{1,31}"},
			{Name: "arch", Kind: "enum", Enum: []string{"amd64", "arm64", "armhf", "i386", "ppc64el", "riscv64", "s390x"}, Default: "amd64"},
		},
		Presets: []MirrorPresetDTO{},
	}
}

// mirrorOCITypeDTO is the oci descriptor as the agent's adapter reports it
// (server-agent/internal/mirror/oci, adapter.Type).
func mirrorOCITypeDTO() MirrorTypeDTO {
	return MirrorTypeDTO{
		Type: "oci", AdapterVersion: 1, OwnPort: true,
		ConfigFields: []MirrorFieldDTO{
			{Name: "base_url", Kind: "url", Required: true},
			{Name: "auth_host", Kind: "pattern", Pattern: `[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+`},
			{Name: "library_prefix", Kind: "enum", Enum: []string{"true", "false"}, Default: "false"},
		},
		TargetFields: []MirrorFieldDTO{
			{Name: "oci_platform", Kind: "pattern", Pattern: "[a-z0-9]+/[a-z0-9_]+(/[a-z0-9]+)?", Default: "linux/amd64"},
		},
		Presets: []MirrorPresetDTO{},
	}
}

// reportAptOCI makes the fixture's storage server report the pypi, apt and
// oci descriptors.
func (m *mirrorFixture) reportAptOCI(t *testing.T) {
	t.Helper()
	m.reportServe(t, m.st.ID, mirrorPypiType(1), mirrorAptTypeDTO(), mirrorOCITypeDTO())
}

// typedSource creates a source of typ with config.
func (m *mirrorFixture) typedSource(t *testing.T, name, typ string, config map[string]string) MirrorSourceDTO {
	t.Helper()
	dto, err := m.svc.CreateMirrorSource(m.e.ctx, m.system, MirrorSourceRequest{Name: name, Type: typ, Config: config})
	if err != nil {
		t.Fatalf("create %s source %s: %v", typ, name, err)
	}
	return dto
}

func dockerHubConfig() map[string]string {
	return map[string]string{"base_url": "https://registry-1.docker.io", "auth_host": "auth.docker.io", "library_prefix": "true"}
}

func ubuntuAptConfig() map[string]string {
	return map[string]string{"base_url": "https://archive.ubuntu.com/ubuntu/", "suite_suffixes": ",-updates,-backports", "components": "main,universe"}
}

// TestAptPrefillSpec pins the apt spec rule (the agent's packageSpecRe): a
// package name, optionally pinned to a version; the canonical spec is the
// trimmed spec.
func TestAptPrefillSpec(t *testing.T) {
	for _, spec := range []string{"libc6", "nvidia-driver-550=550.127.05-0ubuntu1", "g++", "libstdc++6=14.2.0-4ubuntu2~24.04", "python3.12", "  curl  "} {
		canonical, reason := checkAptPrefillSpec(strings.TrimSpace(spec))
		if reason != "" || canonical != strings.TrimSpace(spec) {
			t.Errorf("%q: canonical %q, reason %q", spec, canonical, reason)
		}
	}
	for _, spec := range []string{"-o", "a", "x y", "foo=bar", "Curl", "curl=", "curl=1 2", "--allow-unauthenticated", "curl/noble", "curl:amd64", strings.Repeat("a", 201)} {
		if canonical, reason := checkAptPrefillSpec(spec); reason == "" {
			t.Errorf("%q accepted as %q", spec, canonical)
		}
	}
	// 200 bytes is in bounds.
	if _, reason := checkAptPrefillSpec(strings.Repeat("a", 200)); reason != "" {
		t.Fatalf("a 200-byte spec refused: %s", reason)
	}
}

// TestOCIPrefillSpec pins the reference grammar (the agent's
// oci.ParseReference) and the domain normalization the coverage rule reads.
func TestOCIPrefillSpec(t *testing.T) {
	hex := strings.Repeat("ab", 32)
	for spec, domain := range map[string]string{
		"ubuntu:24.04":                         "docker.io",
		"ubuntu":                               "docker.io",
		"library/ubuntu":                       "docker.io",
		"docker.io/library/ubuntu:24.04":       "docker.io",
		"index.docker.io/x/y":                  "docker.io",
		"registry-1.docker.io/x/y:1":           "docker.io",
		"ghcr.io/org/img:1":                    "ghcr.io",
		"GHCR.io/org/img":                      "ghcr.io",
		"nvcr.io/nvidia/pytorch@sha256:" + hex: "nvcr.io",
		"localhost/x":                          "localhost",
		"registry.example.com:5000/a/b:t":      "registry.example.com:5000",
	} {
		canonical, gotDomain, reason := checkOCIPrefillSpec(spec)
		if reason != "" || canonical != spec || gotDomain != domain {
			t.Errorf("%q: canonical %q, domain %q, reason %q; want domain %q", spec, canonical, gotDomain, reason, domain)
		}
	}
	for _, spec := range []string{
		"x:t@sha256:" + hex, // tag and digest
		"x@sha512:" + hex,   // another digest algorithm
		"x@sha256:" + strings.ToUpper(hex),
		"Ubuntu",                 // upper-case name
		"x y",                    // whitespace
		"x:",                     // empty tag
		"x:-t",                   // tag starting with "-"
		"bad_host.example.com/x", // malformed domain
		"ghcr.io/",               // empty name
		"ghcr.io/a//b",
		"a/" + strings.Repeat("b", 254),
		"ghcr.io/" + strings.Repeat("b", 250),
	} {
		if canonical, domain, reason := checkOCIPrefillSpec(spec); reason == "" {
			t.Errorf("%q accepted as %q (domain %q)", spec, canonical, domain)
		}
	}
}

// TestOCIPrefillSpecAndCoverage: a Docker Hub reference needs a source with
// library_prefix true, any other registry a source whose base URL host is
// the reference's domain; an uncovered entry is refused with its index and
// "the registry".
func TestOCIPrefillSpecAndCoverage(t *testing.T) {
	hub := []map[string]string{{"base_url": "https://registry-1.docker.io", "library_prefix": "true"}}
	ghcr := []map[string]string{{"base_url": "https://ghcr.io"}, {"base_url": "https://registry-1.docker.io", "library_prefix": "false"}}
	if !mirrorOCIRefCovered("docker.io", hub) || mirrorOCIRefCovered("docker.io", ghcr) {
		t.Fatal("Docker Hub coverage follows library_prefix")
	}
	if !mirrorOCIRefCovered("ghcr.io", ghcr) || mirrorOCIRefCovered("quay.io", ghcr) {
		t.Fatal("registry coverage follows the base URL host")
	}
	if !mirrorOCIRefCovered("r.example.com:5000", []map[string]string{{"base_url": "https://R.example.com:5000/"}}) ||
		!mirrorOCIRefCovered("ghcr.io:443", ghcr) || !mirrorOCIRefCovered("ghcr.io", []map[string]string{{"base_url": "https://ghcr.io:443"}}) {
		t.Fatal("host comparison is case-insensitive and ignores :443")
	}

	m := newMirrorFixture(t)
	m.reportAptOCI(t)
	hubSrc := m.typedSource(t, "dockerhub", "oci", dockerHubConfig())
	ghcrSrc := m.typedSource(t, "ghcr", "oci", map[string]string{"base_url": "https://ghcr.io"})
	create := func(name string, sources []MirrorProfileSourceRequest, specs ...string) error {
		entries := make([]MirrorPrefillEntryDTO, 0, len(specs))
		for _, s := range specs {
			entries = append(entries, MirrorPrefillEntryDTO{Type: "oci", Spec: s})
		}
		_, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{Name: name, Sources: sources, Prefill: entries})
		return err
	}
	both := []MirrorProfileSourceRequest{{SourceID: hubSrc.ID}, {SourceID: ghcrSrc.ID}}
	if err := create("covered", both, "ubuntu:24.04", "ghcr.io/org/img:1"); err != nil {
		t.Fatalf("covered entries refused: %v", err)
	}
	err := create("no-hub", []MirrorProfileSourceRequest{{SourceID: ghcrSrc.ID}}, "ghcr.io/org/img:1", "ubuntu:24.04")
	if !errors.Is(err, ErrMirrorConfigInvalid) || !strings.Contains(err.Error(), "prefill entry 1: no oci source of the profile covers the registry") {
		t.Fatalf("a Docker Hub entry without a library_prefix source = %v", err)
	}
	err = create("quay", both, "quay.io/x")
	if !errors.Is(err, ErrMirrorConfigInvalid) || !strings.Contains(err.Error(), "prefill entry 0: no oci source of the profile covers the registry") {
		t.Fatalf("an entry of an unmirrored registry = %v", err)
	}
	err = create("tag-digest", both, "x:t@sha256:"+strings.Repeat("ab", 32))
	if !errors.Is(err, ErrMirrorConfigInvalid) || !strings.Contains(err.Error(), "prefill entry 0 spec refused") {
		t.Fatalf("a reference with tag and digest = %v", err)
	}

	// A config change of an oci source rechecks the profiles holding it:
	// moving ghcr's base URL away uncovers the ghcr entry.
	_, err = m.svc.UpdateMirrorSource(m.e.ctx, m.system, ghcrSrc.ID, MirrorSourceRequest{Name: "ghcr", Type: "oci", Config: map[string]string{"base_url": "https://quay.io"}})
	if !errors.Is(err, ErrMirrorConfigInvalid) || !strings.Contains(err.Error(), "covers the registry") {
		t.Fatalf("an oci config change that uncovers an entry = %v", err)
	}
}

// TestTargetFieldsAptOCI: a profile of pypi, apt and oci sources validates
// every type's target fields together, and fills the oci platform default.
func TestTargetFieldsAptOCI(t *testing.T) {
	m := newMirrorFixture(t)
	m.reportAptOCI(t)
	pypi := m.source(t, "pypi", "https://pypi.org/simple", "")
	apt := m.typedSource(t, "ubuntu", "apt", ubuntuAptConfig())
	hub := m.typedSource(t, "dockerhub", "oci", dockerHubConfig())
	sources := []MirrorProfileSourceRequest{{SourceID: pypi.ID, Primary: true}, {SourceID: apt.ID}, {SourceID: hub.ID}}
	full := map[string]string{"platform": "linux-x86_64", "python_version": "3.12", "codename": "noble", "arch": "amd64", "oci_platform": "linux/arm64"}
	dto, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{Name: "full", Target: full, Sources: sources})
	if err != nil {
		t.Fatalf("full target refused: %v", err)
	}
	if dto.Target["oci_platform"] != "linux/arm64" || dto.Target["codename"] != "noble" || dto.Target["manylinux"] != "2_28" {
		t.Fatalf("target = %v", dto.Target)
	}
	dto, err = m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{
		Name: "defaults", Target: map[string]string{"platform": "linux-x86_64", "python_version": "3.12", "codename": "noble"}, Sources: sources,
	})
	if err != nil {
		t.Fatalf("target without the defaulted fields refused: %v", err)
	}
	if dto.Target["oci_platform"] != "linux/amd64" || dto.Target["arch"] != "amd64" {
		t.Fatalf("defaults not filled: %v", dto.Target)
	}
	for what, target := range map[string]map[string]string{
		"no codename":    {"platform": "linux-x86_64", "python_version": "3.12"},
		"bad arch":       {"platform": "linux-x86_64", "python_version": "3.12", "codename": "noble", "arch": "x86_64"},
		"bad platform":   {"platform": "linux-x86_64", "python_version": "3.12", "codename": "noble", "oci_platform": "linux"},
		"unknown field":  {"platform": "linux-x86_64", "python_version": "3.12", "codename": "noble", "suite": "noble"},
		"upper codename": {"platform": "linux-x86_64", "python_version": "3.12", "codename": "Noble"},
	} {
		_, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{Name: "bad", Target: target, Sources: sources})
		wantErr(t, what, err, ErrMirrorProfileTargetInvalid)
	}
}

// TestAptPrefillEntries: apt entries are checked by the apt rule and need
// no coverage (every apt source of the profile may hold the package).
func TestAptPrefillEntries(t *testing.T) {
	m := newMirrorFixture(t)
	m.reportAptOCI(t)
	apt := m.typedSource(t, "ubuntu", "apt", ubuntuAptConfig())
	create := func(spec string) error {
		_, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{
			Name: "apt", Target: map[string]string{"codename": "noble"}, Sources: []MirrorProfileSourceRequest{{SourceID: apt.ID}},
			Prefill: []MirrorPrefillEntryDTO{{Type: "apt", Spec: spec}},
		})
		return err
	}
	if err := create("  nvidia-driver-550=550.127.05-0ubuntu1 "); err != nil {
		t.Fatalf("a pinned package refused: %v", err)
	}
	if err := create("-o"); !errors.Is(err, ErrMirrorConfigInvalid) || !strings.Contains(err.Error(), "prefill entry 0 spec refused") {
		t.Fatalf("an option as a package = %v", err)
	}
}

// An apt base URL with a comma is refused: the setup command lists the apt
// sources as NAME=URL pairs separated by commas.
func TestMirrorAptBaseURLCommaRefused(t *testing.T) {
	m := newMirrorFixture(t)
	m.reportAptOCI(t)
	cfg := ubuntuAptConfig()
	cfg["base_url"] = "https://archive.example.com/a,b/"
	_, err := m.svc.CreateMirrorSource(m.e.ctx, m.system, MirrorSourceRequest{Name: "ubuntu", Type: "apt", Config: cfg})
	if !errors.Is(err, ErrMirrorConfigInvalid) || !strings.Contains(err.Error(), "comma") {
		t.Fatalf("an apt base URL with a comma = %v", err)
	}
	// Other types' URLs keep the generic rule.
	if _, err := m.svc.CreateMirrorSource(m.e.ctx, m.system, MirrorSourceRequest{Name: "ghcr", Type: "oci", Config: map[string]string{"base_url": "https://ghcr.io/a,b"}}); err != nil {
		t.Fatalf("an oci base URL with a comma refused: %v", err)
	}
}

// The apt suite suffix pattern is the agent's: inner hyphens are allowed.
func TestMirrorAptSuiteSuffixesPattern(t *testing.T) {
	m := newMirrorFixture(t)
	m.reportAptOCI(t)
	cfg := ubuntuAptConfig()
	cfg["suite_suffixes"] = ",-updates,-proposed-updates,-backports-sloppy"
	if _, err := m.svc.CreateMirrorSource(m.e.ctx, m.system, MirrorSourceRequest{Name: "debian", Type: "apt", Config: cfg}); err != nil {
		t.Fatalf("suffixes with inner hyphens refused: %v", err)
	}
	cfg["suite_suffixes"] = "updates"
	_, err := m.svc.CreateMirrorSource(m.e.ctx, m.system, MirrorSourceRequest{Name: "debian2", Type: "apt", Config: cfg})
	wantErr(t, "a suffix without its hyphen", err, ErrMirrorConfigInvalid)
}
