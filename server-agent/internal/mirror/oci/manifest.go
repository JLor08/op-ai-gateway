// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package oci

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/store"
	"slices"
	"strconv"
	"strings"
)

// maxChallenge bounds a WWW-Authenticate value kept from a raw answer (the
// core's bound for StatusError.Challenge).
const maxChallenge = 1024

// upstreamAccept is the Accept of every manifest request to the registry.
var upstreamAccept = strings.Join(ManifestMediaTypes, ", ")

// serveTag answers a tag's manifest: the stored copy while younger than
// tagTTL, else refreshed (through a token refresh on a 401); when the
// refresh fails the stored copy at any age, else the error. A fetched
// manifest is also stored under its digest.
func (h *handler) serveTag(w http.ResponseWriter, r *http.Request, name, tag string) {
	ctx := r.Context()
	key := ManifestKey(name, tag)
	upstream := h.base + "/v2/" + name + "/manifests/" + tag
	var e store.Entry
	var body []byte
	err := h.withAuth(ctx, name, upstreamAccept, func(env mirror.Env) error {
		var err error
		e, body, err = env.MetaFresh(ctx, key, upstream, nil, tagTTL, h.tagTransform(name))
		return err
	})
	if err != nil {
		if se, sb, ok := h.staleTag(ctx, name, key, upstream); ok {
			e, body, err = se, sb, nil
		}
	}
	if err != nil {
		writeErr(w, err, codeManifestUnknown)
		return
	}
	// The digest of a tag is that of its body, stored unchanged, so a copy
	// a peer fill took serves the same Docker-Content-Digest.
	serveManifest(w, r, e.Meta[mirror.MetaContentType], "sha256:"+e.SHA256, body)
}

// staleTag reads the stored copy of a tag at any age, without a request
// when one is stored; false when none is.
func (h *handler) staleTag(ctx context.Context, name, key, upstream string) (store.Entry, []byte, bool) {
	if _, ok := h.env.Stored(key); !ok {
		return store.Entry{}, nil, false
	}
	// Through the registry-facing env: should the copy vanish meanwhile,
	// the refetch carries no credential.
	env := h.registryEnv(ctx, name, upstreamAccept, "")
	e, body, err := env.Meta(ctx, key, upstream, nil, staleTTL, h.tagTransform(name))
	return e, body, err == nil
}

// tagTransform checks a fetched tag manifest (checkManifest), stores it
// under its digest and keeps it unchanged with its bare media type.
func (h *handler) tagTransform(name string) func([]byte, *http.Response) ([]byte, map[string]string, error) {
	return func(body []byte, resp *http.Response) ([]byte, map[string]string, error) {
		mt, sum, err := checkManifest(body, resp)
		if err != nil {
			return nil, nil, err
		}
		meta := map[string]string{mirror.MetaContentType: mt}
		if _, err := h.env.PutArtifact(ManifestKey(name, "sha256:"+sum), body, sum, meta); err != nil {
			return nil, nil, err
		}
		return body, meta, nil
	}
}

// checkManifest returns the bare media type and the SHA-256 hex of a
// manifest answer: the type must be one of ManifestMediaTypes and the body
// at most 4 MiB (else ErrUpstream), and an upstream Docker-Content-Digest
// must be the body's (else store.ErrIntegrity).
func checkManifest(body []byte, resp *http.Response) (mt, sum string, err error) {
	mt = mediaType(resp.Header.Get(headerType))
	if !slices.Contains(ManifestMediaTypes, mt) {
		return "", "", fmt.Errorf("%w: not a manifest media type", mirror.ErrUpstream)
	}
	if len(body) > maxManifestBytes {
		return "", "", fmt.Errorf("%w: manifest larger than %d bytes", mirror.ErrUpstream, maxManifestBytes)
	}
	s := sha256.Sum256(body)
	sum = hex.EncodeToString(s[:])
	if d := resp.Header.Get(headerDigest); d != "" && d != "sha256:"+sum {
		return "", "", store.ErrIntegrity
	}
	return mt, sum, nil
}

// serveDigestManifest answers a manifest by digest: from the store, else
// fetched (checked as a tag's, verified against the digest) and stored. On
// a peer cache, which has no upstream, it is taken from the peer and
// verified against the digest.
func (h *handler) serveDigestManifest(w http.ResponseWriter, r *http.Request, name, digest string) {
	ctx := r.Context()
	key := ManifestKey(name, digest)
	upstream := h.base + "/v2/" + name + "/manifests/" + digest
	if _, ok := h.env.Stored(key); !ok {
		err := h.withAuth(ctx, name, upstreamAccept, func(env mirror.Env) error {
			return h.fetchDigestManifest(ctx, env, key, upstream, digest)
		})
		if err != nil && !errors.Is(err, mirror.ErrNoUpstream) {
			writeErr(w, err, codeManifestUnknown)
			return
		}
	}
	env := h.registryEnv(ctx, name, upstreamAccept, "")
	s, err := env.Cache.ArtifactChecked(ctx, env.Source, key, upstream, mirror.Check{SHA256: digest[len("sha256:"):]}, env.Origin)
	if err != nil {
		writeErr(w, err, codeManifestUnknown)
		return
	}
	mt := mediaType(s.ContentType())
	switch {
	case !slices.Contains(ManifestMediaTypes, mt) || s.Size() > maxManifestBytes:
		_ = s.Close()
		writeErr(w, fmt.Errorf("%w: stored manifest unusable", mirror.ErrUpstream), codeManifestUnknown)
	case !acceptAllows(r.Header.Values("Accept"), mt):
		_ = s.Close()
		writeOCI(w, http.StatusNotFound, codeManifestUnknown, "")
	default:
		w.Header().Set(headerDigest, digest)
		serveStream(w, r, s)
	}
}

// fetchDigestManifest fetches the manifest digest through env and stores it
// under key, bounded and verified like a tag's (checkManifest), so a wrong
// answer is never stored. A peer cache returns mirror.ErrNoUpstream.
func (h *handler) fetchDigestManifest(ctx context.Context, env mirror.Env, key, upstream, digest string) error {
	resp, err := env.Cache.Get(ctx, env.Source, upstream, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return statusError(env.Source, resp)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes+1))
	if err != nil {
		return fmt.Errorf("%w: reading the manifest failed", mirror.ErrUpstream)
	}
	mt, sum, err := checkManifest(body, resp)
	if err != nil {
		return err
	}
	if "sha256:"+sum != digest {
		return store.ErrIntegrity
	}
	_, err = h.env.PutArtifact(key, body, sum, map[string]string{mirror.MetaContentType: mt})
	return err
}

// statusError is the mirror.StatusError of a raw non-200 answer to a
// request for src: OffBase when another host than the base host answered,
// the challenge of a 401 kept only from the base host.
func statusError(src mirror.Source, resp *http.Response) *mirror.StatusError {
	se := &mirror.StatusError{Status: resp.StatusCode}
	base, err := src.BaseHost()
	se.OffBase = err != nil || resp.Request == nil || resp.Request.URL == nil || mirror.NormalizeHost(resp.Request.URL.Host) != base
	if !se.OffBase && resp.StatusCode == http.StatusUnauthorized {
		se.Challenge = printableASCII(resp.Header.Get("WWW-Authenticate"), maxChallenge)
	}
	return se
}

// printableASCII drops every byte outside 0x20..0x7e and cuts to limit.
func printableASCII(v string, limit int) string {
	var b strings.Builder
	for i := range len(v) {
		if c := v[i]; c >= 0x20 && c < 0x7f && b.Len() < limit {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// serveManifest answers a manifest body of stored type ctype and digest
// when the client's Accept allows the type; else 404 MANIFEST_UNKNOWN. A
// stored type that is no manifest type is an upstream failure.
func serveManifest(w http.ResponseWriter, r *http.Request, ctype, digest string, body []byte) {
	mt := mediaType(ctype)
	if !slices.Contains(ManifestMediaTypes, mt) {
		writeErr(w, fmt.Errorf("%w: stored manifest unusable", mirror.ErrUpstream), codeManifestUnknown)
		return
	}
	if !acceptAllows(r.Header.Values("Accept"), mt) {
		writeOCI(w, http.StatusNotFound, codeManifestUnknown, "")
		return
	}
	w.Header().Set(headerType, mt)
	w.Header().Set(headerDigest, digest)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}
