// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package oci

import (
	"regexp"
	"strings"
)

// maxNameLen bounds a repository name (the distribution spec's limit).
const maxNameLen = 255

var (
	// nameRe is the distribution name grammar: path components of lower-case
	// alphanumerics joined by ".", "_", "__" or runs of "-", separated by "/".
	nameRe = regexp.MustCompile(`^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*(/[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*)*$`)
	tagRe  = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
	// digestRe is the only digest the mirror takes: sha256, lower-case hex.
	digestRe = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	// domainRe is a registry host with an optional port, lower-cased.
	domainRe = regexp.MustCompile(`^(localhost|[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*)(:[0-9]{1,5})?$`)
)

// Reference is a parsed image reference. Domain "" stands for docker.io
// (DockerHubDomain); exactly one of Tag and Digest is set.
type Reference struct{ Domain, Name, Tag, Digest string }

// ParseReference parses s in the docker reference grammar:
// [domain/]name[:tag|@sha256:<hex>]. The first path component is the domain
// when it holds a "." or ":", is "localhost" or has an upper-case letter; it
// is lower-cased. A reference with neither tag nor digest gets the tag
// "latest"; one with both, or with another digest algorithm, is refused.
func ParseReference(s string) (Reference, bool) {
	var ref Reference
	rest, digest, hasDigest := strings.Cut(s, "@")
	if hasDigest {
		if !ValidDigest(digest) {
			return Reference{}, false
		}
		ref.Digest = digest
	}
	rest, tag, ok := cutTag(rest)
	if !ok || (hasDigest && tag != "") {
		return Reference{}, false
	}
	ref.Tag = tag
	if ref.Domain, rest, ok = cutDomain(rest); !ok {
		return Reference{}, false
	}
	if !ValidName(rest) || (ref.Domain != "" && len(ref.Domain)+1+len(rest) > maxNameLen) {
		return Reference{}, false
	}
	ref.Name = rest
	if ref.Tag == "" && ref.Digest == "" {
		ref.Tag = "latest"
	}
	return ref, true
}

// cutTag splits a ":<tag>" after the last "/" off s; false when the tag is
// not a valid tag.
func cutTag(s string) (rest, tag string, ok bool) {
	i := strings.LastIndex(s, ":")
	if i <= strings.LastIndex(s, "/") {
		return s, "", true
	}
	return s[:i], s[i+1:], tagRe.MatchString(s[i+1:])
}

// cutDomain splits the registry domain (lower-cased) off s when its first
// component is one; false when that domain is malformed.
func cutDomain(s string) (domain, rest string, ok bool) {
	first, after, found := strings.Cut(s, "/")
	if !found || !isDomain(first) {
		return "", s, true
	}
	domain = strings.ToLower(first)
	return domain, after, domainRe.MatchString(domain)
}

// isDomain reports whether the first component of a reference names a
// registry (docker's rule).
func isDomain(c string) bool {
	return strings.ContainsAny(c, ".:") || c == "localhost" || strings.ToLower(c) != c
}

// ValidName reports whether name is a repository name of the distribution
// grammar, at most 255 bytes.
func ValidName(name string) bool {
	return len(name) <= maxNameLen && nameRe.MatchString(name)
}

// ValidTag reports whether tag is a manifest tag.
func ValidTag(tag string) bool { return tagRe.MatchString(tag) }

// ValidDigest reports whether d is a sha256 digest in lower-case hex.
func ValidDigest(d string) bool { return digestRe.MatchString(d) }

// MapName is the registry's name of a client's name: with libraryPrefix a
// one-component name becomes "library/<name>" (Docker Hub's official
// images); any other name is unchanged.
func MapName(name string, libraryPrefix bool) string {
	if libraryPrefix && !strings.Contains(name, "/") {
		return "library/" + name
	}
	return name
}

// ManifestKey is the store key of the manifest ref (a tag or a digest) of
// the repository name (the registry's name, after MapName).
func ManifestKey(name, ref string) string { return "v2/" + name + "/manifests/" + ref }

// BlobKey is the store key of the blob digest of the repository name.
func BlobKey(name, digest string) string { return "v2/" + name + "/blobs/" + digest }
