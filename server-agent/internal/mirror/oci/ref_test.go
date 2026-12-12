// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package oci

import (
	"strings"
	"testing"
)

func TestParseReference(t *testing.T) {
	hex64 := strings.Repeat("ab", 32)
	cases := []struct {
		in   string
		want Reference
	}{
		{"ubuntu", Reference{"", "ubuntu", "latest", ""}},
		{"ubuntu:24.04", Reference{"", "ubuntu", "24.04", ""}},
		{"ghcr.io/org/img@sha256:" + hex64, Reference{"ghcr.io", "org/img", "", "sha256:" + hex64}},
		{"nvcr.io/nvidia/cuda:12.4.1-base-ubuntu22.04", Reference{"nvcr.io", "nvidia/cuda", "12.4.1-base-ubuntu22.04", ""}},
		{"localhost:5000/x", Reference{"localhost:5000", "x", "latest", ""}},
		{"GHCR.io/org/img:v1", Reference{"ghcr.io", "org/img", "v1", ""}},
		{"library/ubuntu", Reference{"", "library/ubuntu", "latest", ""}},
	}
	for _, c := range cases {
		got, ok := ParseReference(c.in)
		if !ok || got != c.want {
			t.Errorf("ParseReference(%q) = %+v, %v; want %+v", c.in, got, ok, c.want)
		}
	}
	for _, bad := range []string{
		"", "Ubuntu", "a:b:c", "x@sha512:" + strings.Repeat("ab", 64), "x:tag@sha256:" + hex64,
		strings.Repeat("a", 256), "x@sha256:" + strings.ToUpper(hex64), "x@sha256:abc", "x:", "/x", "x/", "a//b",
		"x:-tag", "ex ample/x",
	} {
		if got, ok := ParseReference(bad); ok {
			t.Errorf("ParseReference(%q) accepted: %+v", bad, got)
		}
	}
	if got := MapName("ubuntu", true); got != "library/ubuntu" {
		t.Errorf("MapName(ubuntu, true) = %q", got)
	}
	if got := MapName("org/x", true); got != "org/x" {
		t.Errorf("MapName(org/x, true) = %q", got)
	}
	if got := MapName("ubuntu", false); got != "ubuntu" {
		t.Errorf("MapName(ubuntu, false) = %q", got)
	}
}

func TestValidName(t *testing.T) {
	for _, ok := range []string{"a", "library/ubuntu", "a.b_c__d---e/f0", strings.Repeat("a", 255)} {
		if !ValidName(ok) {
			t.Errorf("ValidName(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", "A", "a/", "/a", "a//b", "a..b", "a___b", "-a", "a-", strings.Repeat("a", 256), "a b", "a:b"} {
		if ValidName(bad) {
			t.Errorf("ValidName(%q) = true", bad)
		}
	}
}

func TestKeys(t *testing.T) {
	if got := ManifestKey("library/ubuntu", "24.04"); got != "v2/library/ubuntu/manifests/24.04" {
		t.Errorf("ManifestKey = %q", got)
	}
	if got := BlobKey("library/ubuntu", "sha256:00"); got != "v2/library/ubuntu/blobs/sha256:00" {
		t.Errorf("BlobKey = %q", got)
	}
}
