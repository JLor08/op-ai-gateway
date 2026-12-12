// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package oci is the OCI registry source type of the storage mirror: a
// read-only registry for pulls (docker, containerd, podman) at the root
// /v2/ of the source's own port. Manifests are passed through byte for byte
// and negotiated against the client's Accept; a tag is refreshed after ten
// minutes and also stored under its digest, so a pull by digest is a hit.
// Blobs are content-addressed and verified against their digest. The
// registry's pull tokens are fetched by the mirror itself (auth.go); the
// source's credential goes to the token realm only, never to the registry
// or a blob redirect host, and a client never sees a challenge or a
// redirect.
package oci

import (
	"log/slog"
	"net/http"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/sample"
	"strings"
	"time"
)

const (
	// BaseURLField and LibraryPrefixField are the source's config fields:
	// the registry's base URL and whether a one-component name gets the
	// "library/" prefix (Docker Hub's official images).
	BaseURLField       = "base_url"
	LibraryPrefixField = "library_prefix"
	// TargetPlatform is the profile's target field: the image platform.
	TargetPlatform = "oci_platform"
	// DockerHubDomain is the registry domain of a reference without one.
	DockerHubDomain = "docker.io"
)

// The index (manifest list) media types.
const (
	MediaTypeIndex        = "application/vnd.oci.image.index.v1+json"
	MediaTypeManifestList = "application/vnd.docker.distribution.manifest.list.v2+json"
)

// ManifestMediaTypes are the manifest media types the mirror asks the
// registry for (the upstream Accept, in this order) and the only ones it
// stores and serves.
var ManifestMediaTypes = []string{
	MediaTypeIndex,
	MediaTypeManifestList,
	"application/vnd.oci.image.manifest.v1+json",
	"application/vnd.docker.distribution.manifest.v2+json",
}

const (
	// tagTTL is how long a stored tag manifest answers without a refresh
	// while online.
	tagTTL = 10 * time.Minute
	// staleTTL makes Meta return a stored tag manifest whatever its age: the
	// fallback when the refresh failed.
	staleTTL = 100 * 365 * 24 * time.Hour
	// maxManifestBytes bounds a manifest the mirror stores.
	maxManifestBytes = 4 << 20
)

type adapter struct{ auth *auth }

// New returns the oci adapter. Its handlers share one pull-token cache.
func New() mirror.Adapter { return adapter{auth: newAuth(nil)} }

func (adapter) BaseURLField() string { return BaseURLField }

func (adapter) Type() sample.MirrorType {
	return sample.MirrorType{
		Type: "oci", AdapterVersion: 1, OwnPort: true,
		ConfigFields: []sample.MirrorField{
			{Name: BaseURLField, Kind: "url", Required: true},
			{Name: AuthHostField, Kind: "pattern", Pattern: `[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+`},
			{Name: LibraryPrefixField, Kind: "enum", Enum: []string{"true", "false"}, Default: "false"},
		},
		TargetFields: []sample.MirrorField{
			{Name: TargetPlatform, Kind: "pattern", Pattern: "[a-z0-9]+/[a-z0-9_]+(/[a-z0-9]+)?", Default: "linux/amd64"},
		},
		Presets: []sample.MirrorPreset{
			preset("dockerhub", "https://registry-1.docker.io", "auth.docker.io", "true",
				"production.cloudfront.docker.com", "docker-images-prod.6aa30f8b08e16409b46e0173d6de2f56.r2.cloudflarestorage.com"),
			preset("ghcr", "https://ghcr.io", "ghcr.io", "false", "pkg-containers.githubusercontent.com"),
			preset("nvcr", "https://nvcr.io", "nvcr.io", "false", "layers.nvcr.io"),
		},
	}
}

func preset(name, base, authHost, library string, redirectHosts ...string) sample.MirrorPreset {
	return sample.MirrorPreset{
		Name:          name,
		Config:        map[string]string{BaseURLField: base, AuthHostField: authHost, LibraryPrefixField: library},
		RedirectHosts: redirectHosts,
	}
}

func (a adapter) Handler(env mirror.Env) http.Handler {
	if _, err := env.Source.BaseHost(); err != nil {
		slog.Default().Error("mirror: oci source has no usable base URL", "source", env.Source.Name)
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeErr(w, mirror.ErrHostNotAllowed, codeManifestUnknown)
		})
	}
	au := a.auth
	if au == nil { // the zero adapter
		au = newAuth(nil)
	}
	return &handler{
		env:     env,
		auth:    au,
		base:    strings.TrimSuffix(env.Source.Config[env.Source.BaseURLField], "/"),
		library: env.Source.Config[LibraryPrefixField] == "true",
	}
}
