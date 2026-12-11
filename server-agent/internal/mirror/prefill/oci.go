// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package prefill

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/oci"
	"op-ai-server-agent/internal/transfer"
	"slices"
	"strings"
)

const (
	// maxManifestBytes bounds a manifest the mirror stores.
	maxManifestBytes = 4 << 20
	// defaultPlatform is the image platform when the target names none.
	defaultPlatform = "linux/amd64"
	// referenceTypeAnnotation marks an index entry that is not an image.
	referenceTypeAnnotation = "vnd.docker.reference.type"
	attestationType         = "attestation-manifest"
)

// hubDomains are the registry domains of Docker Hub.
var hubDomains = []string{"", oci.DockerHubDomain, "index.docker.io", "registry-1.docker.io"}

// platform is an image platform: os/architecture[/variant].
type platform struct{ os, arch, variant string }

// parsePlatform reads "os/arch" or "os/arch/variant".
func parsePlatform(s string) (platform, bool) {
	parts := strings.Split(s, "/")
	if len(parts) < 2 || len(parts) > 3 || slices.Contains(parts, "") {
		return platform{}, false
	}
	p := platform{os: parts[0], arch: parts[1]}
	if len(parts) == 3 {
		p.variant = parts[2]
	}
	return p, true
}

// ociManifest is the part of a manifest or index prefill reads.
type ociManifest struct {
	MediaType string `json:"mediaType"`
	Config    struct {
		Digest string `json:"digest"`
	} `json:"config"`
	Layers []struct {
		Digest string `json:"digest"`
	} `json:"layers"`
	Manifests []struct {
		Digest   string `json:"digest"`
		Platform struct {
			OS           string `json:"os"`
			Architecture string `json:"architecture"`
			Variant      string `json:"variant"`
		} `json:"platform"`
		Annotations map[string]string `json:"annotations"`
	} `json:"manifests"`
}

// isIndex reports whether m is an index (manifest list).
func (m ociManifest) isIndex(ctype string) bool {
	switch mt := firstNonEmpty(bareType(ctype), m.MediaType); mt {
	case oci.ManifestMediaTypes[0], oci.ManifestMediaTypes[1]:
		return true
	case "":
		return len(m.Manifests) > 0
	}
	return false
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func bareType(ct string) string {
	t, _, _ := strings.Cut(ct, ";")
	return strings.ToLower(strings.TrimSpace(t))
}

// pick returns the digest of the first image entry for p ("" = none):
// attestations and "unknown" platforms are skipped.
func (m ociManifest) pick(p platform) string {
	for _, e := range m.Manifests {
		pl := e.Platform
		if e.Annotations[referenceTypeAnnotation] == attestationType || pl.OS == "unknown" {
			continue
		}
		if pl.OS == p.os && pl.Architecture == p.arch && (p.variant == "" || pl.Variant == p.variant) && oci.ValidDigest(e.Digest) {
			return e.Digest
		}
	}
	return ""
}

// blobs returns the config and layer digests, each once; false when one is
// not a sha256 digest.
func (m ociManifest) blobs() ([]string, bool) {
	var out []string
	for _, d := range append([]string{m.Config.Digest}, layerDigests(m)...) {
		if !oci.ValidDigest(d) {
			return nil, false
		}
		if !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	return out, true
}

func layerDigests(m ociManifest) []string {
	out := make([]string, len(m.Layers))
	for i, l := range m.Layers {
		out[i] = l.Digest
	}
	return out
}

// hostOf is the normalized host of a base URL ("" = unusable).
func hostOf(base string) string {
	u, err := url.Parse(base)
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(strings.ToLower(u.Host), ":443")
}

// ociSource picks the run's source for ref: Docker Hub's domains go to the
// first oci source with library_prefix true, any other domain to the first
// whose base host equals it. hub says the Docker Hub rule applied.
func ociSource(sources []transfer.MirrorRouteSource, ref oci.Reference) (src string, hub, ok bool) {
	hub = slices.Contains(hubDomains, ref.Domain)
	for _, s := range sources {
		if s.Type != typeOCI {
			continue
		}
		if hub && s.Config[oci.LibraryPrefixField] == "true" ||
			!hub && hostOf(s.Config[oci.BaseURLField]) == strings.TrimSuffix(ref.Domain, ":443") {
			return s.Name, hub, true
		}
	}
	return "", hub, false
}

// ociFetch is one oci entry in progress.
type ociFetch struct {
	r      *Runner
	env    *entryEnv
	src    string
	srcURL string // <base><src>/
	name   string // the registry's repository name
}

// manifestAnswer is a manifest read from the endpoint.
type manifestAnswer struct {
	m      ociManifest
	sum    string // sha256 hex of the body received
	ctype  string
	holder string
}

// manifest reads the manifest ref and reports it under its own key.
func (o *ociFetch) manifest(ctx context.Context, ref string) (manifestAnswer, string) {
	key := oci.ManifestKey(o.name, ref)
	ans, code := o.r.fetchDoc(ctx, o.env.run.RunID, o.srcURL+key, http.Header{"Accept": {strings.Join(oci.ManifestMediaTypes, ", ")}})
	if code != "" {
		return manifestAnswer{}, code
	}
	var a manifestAnswer
	if len(ans.body) > maxManifestBytes || json.Unmarshal(ans.body, &a.m) != nil {
		o.r.log.Debug("mirror: prefill manifest unusable", "run", o.env.run.RunID, "name", o.name)
		return manifestAnswer{}, codeUpstreamFailed
	}
	h := sha256.Sum256(ans.body)
	a.sum, a.ctype, a.holder = hex.EncodeToString(h[:]), ans.header.Get("Content-Type"), ans.header.Get(mirror.HeaderHolder)
	o.env.arts.add(o.src, a.holder, key)
	return a, ""
}

// ociEntry prefills an image reference: its manifest (an index narrowed to
// the target platform's manifest), the config and every layer blob. Every
// blob is tried; the entry fails with the first failure's code.
func (r *Runner) ociEntry(ctx context.Context, env *entryEnv, e transfer.MirrorPrefillEntry) string {
	ref, ok := oci.ParseReference(e.Spec)
	if !ok {
		r.log.Debug("mirror: prefill oci spec refused", "run", env.run.RunID, "entry", e.Index)
		return codeSpecInvalid
	}
	want, ok := parsePlatform(firstNonEmpty(env.run.Target[oci.TargetPlatform], defaultPlatform))
	if !ok {
		r.log.Warn("mirror: prefill oci target platform is not os/arch[/variant]", "run", env.run.RunID, "entry", e.Index)
		return codeResolveFailed
	}
	src, hub, ok := ociSource(env.run.Sources, ref)
	if !ok {
		return codeNoSource
	}
	if env.base == nil {
		r.log.Warn("mirror: prefill entry cannot be resolved", "run", env.run.RunID, "entry", e.Index, "reason", "the internal endpoint URL is not usable")
		return codeUpstreamFailed
	}
	o := &ociFetch{r: r, env: env, src: src, srcURL: env.base.String() + src + "/", name: ref.Name}
	if hub {
		o.name = oci.MapName(ref.Name, true)
	}
	m, code := o.resolve(ctx, ref, want)
	if code != "" {
		return code
	}
	return o.fetchBlobs(ctx, m)
}

// resolve reads the reference's manifest and, for an index, the platform's
// manifest by digest; it returns the image manifest. The body's digest key
// is reported with the answer's holder.
func (o *ociFetch) resolve(ctx context.Context, ref oci.Reference, want platform) (ociManifest, string) {
	first := firstNonEmpty(ref.Tag, ref.Digest)
	top, code := o.manifest(ctx, first)
	if code != "" {
		return ociManifest{}, code
	}
	o.env.arts.add(o.src, top.holder, oci.ManifestKey(o.name, "sha256:"+top.sum))
	if !top.m.isIndex(top.ctype) {
		return top.m, ""
	}
	digest := top.m.pick(want)
	if digest == "" {
		o.r.log.Debug("mirror: prefill image has no manifest for the platform", "run", o.env.run.RunID, "name", o.name)
		return ociManifest{}, codeNoPlatform
	}
	img, code := o.manifest(ctx, digest)
	if code != "" {
		return ociManifest{}, code
	}
	if img.m.isIndex(img.ctype) {
		o.r.log.Debug("mirror: prefill platform manifest is an index", "run", o.env.run.RunID, "name", o.name)
		return ociManifest{}, codeUpstreamFailed
	}
	return img.m, ""
}

// fetchBlobs downloads the config and every layer, reporting each stored
// one and progress after each, and returns the first failure's code.
func (o *ociFetch) fetchBlobs(ctx context.Context, m ociManifest) string {
	digests, ok := m.blobs()
	if !ok {
		o.r.log.Debug("mirror: prefill manifest names an unusable blob digest", "run", o.env.run.RunID, "name", o.name)
		return codeUpstreamFailed
	}
	first := ""
	for _, d := range digests {
		if ctx.Err() != nil {
			return ""
		}
		key := oci.BlobKey(o.name, d)
		holder, code := o.r.fetchArtifact(ctx, o.env.run.RunID, o.srcURL+key, nil)
		if ctx.Err() != nil {
			return ""
		}
		if code == "" {
			o.env.arts.add(o.src, holder, key)
		} else if first == "" {
			first = code
		}
		if !o.env.fileDone() {
			return first // over the report bound: the run ends
		}
	}
	return first
}
