// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package clientcfg is the AI server's side of the mirror: the environment
// and the pip and uv configuration that point package tools at the local
// forwarder, and the ownership rule for the files the agent writes (files.go).
// It is a stdlib-only leaf, so the installer, the install helper, the runtime
// and mirror-setup all produce the same values from one place.
package clientcfg

import (
	"net"
	"slices"
	"strconv"
	"strings"
)

// Marker is the first line of every client config file the agent or
// mirror-setup writes. A file whose first line is anything else belongs to
// the user and is never written or removed.
const Marker = "# Managed by op-ai-server-agent (mirror). Remove this line to take ownership."

// defaultHost is the forwarder's address when a Profile names none.
const defaultHost = "127.0.0.1"

// PySource is one pypi source of the client's profile. Primary marks the
// default index (exactly one per profile, which the gateway enforces).
type PySource struct {
	Name    string
	Primary bool
}

// Profile is what the client config is made from: the forwarder's address
// (Host, normally 127.0.0.1, empty meaning that; Port, mirror_client_port)
// and the profile's pypi sources in profile order. An extra whose name is
// not a ValidSourceName is skipped by Env, PipConf and UVToml; an invalid
// primary leaves the profile without pypi sources (fail closed).
type Profile struct {
	Host string
	Port int
	PyPI []PySource
	// HF and Files are the names of the primary huggingface and files
	// sources ("" = none). An invalid name (a ValidSourceName is required)
	// is treated as none.
	HF, Files string
}

// EnvNames are every environment name Env can produce. Consumers that pass
// mirror entries on (install scripts, the install helper, runtime children)
// accept only these names.
var EnvNames = append(slices.Clone(EnvNamesV1),
	"OP_MIRROR_HUGGINGFACE_URL",
	"OP_MIRROR_FILES_URL",
	"HF_ENDPOINT",
	"HF_HUB_DISABLE_XET",
)

// EnvNamesV1 are the names of the first mirror phase (pypi only): what a
// helper without the mirror_env_hf feature accepts.
var EnvNamesV1 = []string{
	"OP_MIRROR_URL",
	"OP_MIRROR_PYPI_URL",
	"OP_MIRROR_PIP_INDEX_URL",
	"OP_MIRROR_CA_FILE",
	"PIP_INDEX_URL",
	"PIP_EXTRA_INDEX_URL",
	"UV_DEFAULT_INDEX",
	"UV_INDEX",
	"UV_INDEX_STRATEGY",
}

// FilterEnv returns the entries of env whose name is in names, in env order.
func FilterEnv(env, names []string) []string {
	var out []string
	for _, kv := range env {
		if name, _, _ := strings.Cut(kv, "="); slices.Contains(names, name) {
			out = append(out, kv)
		}
	}
	return out
}

// uvIndexStrategy lets uv pick the best version across the primary and the
// extra indexes (the extras hold builds the primary also names, such as
// pytorch's CUDA wheels).
const uvIndexStrategy = "unsafe-best-match"

// base is the forwarder's root URL, http://<host>:<port>/.
func (p Profile) base() string {
	host := p.Host
	if host == "" {
		host = defaultHost
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(p.Port)) + "/"
}

// simpleURL is the simple index of the source name on the forwarder.
func (p Profile) simpleURL(name string) string { return p.base() + name + "/simple/" }

// split returns the primary pypi source and the extras in profile order.
// The primary is the first source flagged Primary, else the first source.
// It fails closed: a primary whose name is not a ValidSourceName leaves the
// profile without pypi sources (ok false) rather than promote another
// source, which may be an extra index such as pytorch's. An extra with an
// invalid name is skipped, so no name can break a config line or a
// space-separated list. ok is false when there is no pypi source.
func (p Profile) split() (primary PySource, extras []PySource, ok bool) {
	if len(p.PyPI) == 0 {
		return PySource{}, nil, false
	}
	at := 0
	for i, s := range p.PyPI {
		if s.Primary {
			at = i
			break
		}
	}
	if !ValidSourceName(p.PyPI[at].Name) {
		return PySource{}, nil, false
	}
	for i, s := range p.PyPI {
		if i != at && ValidSourceName(s.Name) {
			extras = append(extras, s)
		}
	}
	return p.PyPI[at], extras, true
}

// PyPINames are the names Env, PipConf and UVToml use: the primary pypi
// source ("" when the profile has none) and the extras in profile order.
// mirror-setup records the same two in its state, so the client can tell
// whether the system files still match the profile.
func (p Profile) PyPINames() (primary string, extras []string) {
	pri, ex, ok := p.split()
	if !ok {
		return "", nil
	}
	for _, s := range ex {
		extras = append(extras, s.Name)
	}
	return pri.Name, extras
}

// maxSourceNameLen is the longest source name (the wire rule).
const maxSourceNameLen = 32

// reservedSourceNames are refused as source names (they name the listener's
// own routes).
var reservedSourceNames = []string{"v1", "r", "files"}

// ValidSourceName reports whether name is a valid mirror source name, the
// wire rule the gateway enforces: ^[a-z0-9][a-z0-9-]{0,31}$ and not one of
// the reserved names v1, r and files.
func ValidSourceName(name string) bool {
	if name == "" || len(name) > maxSourceNameLen || name[0] == '-' || slices.Contains(reservedSourceNames, name) {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

// ValidEnvEntry reports whether kv is a mirror entry a consumer may pass on,
// and returns its name: NAME=value with NAME one of EnvNames, no NUL in the
// value, OP_MIRROR_CA_FILE only with the empty value (Env never sets
// another) and HF_HUB_DISABLE_XET only with the value 1. Install scripts,
// the install helper and the runtime apply it.
func ValidEnvEntry(kv string) (name string, ok bool) {
	name, value, found := strings.Cut(kv, "=")
	if !found || !slices.Contains(EnvNames, name) || strings.ContainsRune(value, 0) {
		return "", false
	}
	if name == "OP_MIRROR_CA_FILE" && value != "" {
		return "", false
	}
	if name == "HF_HUB_DISABLE_XET" && value != "1" {
		return "", false
	}
	return name, true
}

// Env is the mirror environment of p, in EnvNames order:
//
//   - OP_MIRROR_URL, the forwarder's root;
//   - OP_MIRROR_PYPI_URL, the primary source's root;
//   - OP_MIRROR_PIP_INDEX_URL, PIP_INDEX_URL and UV_DEFAULT_INDEX, the
//     primary's simple index;
//   - OP_MIRROR_CA_FILE, always empty (the forwarder speaks plain HTTP on
//     loopback);
//   - PIP_EXTRA_INDEX_URL, the extras' simple indexes, space-separated, and
//     UV_INDEX, their <name>=<url> pairs (both only when extras exist);
//   - UV_INDEX_STRATEGY=unsafe-best-match.
//
// Then, each only for a valid source name, OP_MIRROR_HUGGINGFACE_URL (the
// hf source's root), OP_MIRROR_FILES_URL (the files source's root),
// HF_ENDPOINT (the hf root without trailing slash) and HF_HUB_DISABLE_XET=1
// (the Xet transfer would bypass the mirror).
//
// Without (valid) pypi sources the pypi part is only OP_MIRROR_URL and
// OP_MIRROR_CA_FILE.
func Env(p Profile) []string {
	return append(p.pypiEnv(), p.storageEnv()...)
}

// storageEnv is the huggingface and files part of Env.
func (p Profile) storageEnv() []string {
	var env []string
	hf := ValidSourceName(p.HF)
	if hf {
		env = append(env, "OP_MIRROR_HUGGINGFACE_URL="+p.base()+p.HF+"/")
	}
	if ValidSourceName(p.Files) {
		env = append(env, "OP_MIRROR_FILES_URL="+p.base()+p.Files+"/")
	}
	if hf {
		env = append(env, "HF_ENDPOINT="+p.base()+p.HF, "HF_HUB_DISABLE_XET=1")
	}
	return env
}

// pypiEnv is the pypi part of Env.
func (p Profile) pypiEnv() []string {
	primary, extras, ok := p.split()
	if !ok {
		return []string{"OP_MIRROR_URL=" + p.base(), "OP_MIRROR_CA_FILE="}
	}
	index := p.simpleURL(primary.Name)
	env := []string{
		"OP_MIRROR_URL=" + p.base(),
		"OP_MIRROR_PYPI_URL=" + p.base() + primary.Name + "/",
		"OP_MIRROR_PIP_INDEX_URL=" + index,
		"OP_MIRROR_CA_FILE=",
		"PIP_INDEX_URL=" + index,
	}
	if len(extras) > 0 {
		env = append(env, "PIP_EXTRA_INDEX_URL="+strings.Join(p.extraURLs(extras), " "))
	}
	env = append(env, "UV_DEFAULT_INDEX="+index)
	if len(extras) > 0 {
		pairs := make([]string, len(extras))
		for i, s := range extras {
			pairs[i] = s.Name + "=" + p.simpleURL(s.Name)
		}
		env = append(env, "UV_INDEX="+strings.Join(pairs, " "))
	}
	return append(env, "UV_INDEX_STRATEGY="+uvIndexStrategy)
}

func (p Profile) extraURLs(extras []PySource) []string {
	urls := make([]string, len(extras))
	for i, s := range extras {
		urls[i] = p.simpleURL(s.Name)
	}
	return urls
}

// PipConf is the pip.conf of p: Marker, then [global] with index-url (the
// primary's simple index) and, when extras exist, extra-index-url (theirs,
// space-separated). nil when p has no pypi source: there is nothing to
// configure.
func PipConf(p Profile) []byte {
	primary, extras, ok := p.split()
	if !ok {
		return nil
	}
	var b strings.Builder
	b.WriteString(Marker + "\n[global]\n")
	b.WriteString("index-url = " + p.simpleURL(primary.Name) + "\n")
	if len(extras) > 0 {
		b.WriteString("extra-index-url = " + strings.Join(p.extraURLs(extras), " ") + "\n")
	}
	return []byte(b.String())
}

// UVToml is the uv.toml of p: Marker, index-strategy = "unsafe-best-match",
// then one [[index]] (name, url) per extra in profile order and the primary
// last with default = true. nil when p has no pypi source.
func UVToml(p Profile) []byte {
	primary, extras, ok := p.split()
	if !ok {
		return nil
	}
	var b strings.Builder
	b.WriteString(Marker + "\n")
	b.WriteString("index-strategy = " + tomlString(uvIndexStrategy) + "\n")
	for _, s := range extras {
		b.WriteString("\n[[index]]\nname = " + tomlString(s.Name) + "\nurl = " + tomlString(p.simpleURL(s.Name)) + "\n")
	}
	b.WriteString("\n[[index]]\nname = " + tomlString(primary.Name) + "\nurl = " + tomlString(p.simpleURL(primary.Name)) + "\ndefault = true\n")
	return []byte(b.String())
}

// tomlString is s as a TOML basic string. Source names are valid names
// (split) and URLs plain ASCII; the escaping keeps the file valid
// regardless.
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			b.WriteString(`\u00`)
			const hex = "0123456789abcdef"
			b.WriteByte(hex[r>>4])
			b.WriteByte(hex[r&0xf])
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
