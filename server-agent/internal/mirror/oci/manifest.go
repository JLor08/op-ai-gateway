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
	"log/slog"
	"net/http"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/store"
	"slices"
	"strconv"
	"strings"
)

// digestPrefix is the algorithm prefix of every OCI digest this package handles.
const digestPrefix = "sha256:"

// upstreamAccept is the Accept of every manifest request to the registry.
var upstreamAccept = strings.Join(ManifestMediaTypes, ", ")

// serveTag answers a tag's manifest: the stored copy while younger than
// tagTTL, else refreshed (through a token refresh on a 401). When the
// refresh fails for another reason than the registry or its token realm
// refusing the pull (authFailure), the stored copy at any age, else the
// error: a refused pull reaches the client, never hidden behind a stale
// copy. A fetched manifest is also stored under its digest.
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
	if err != nil && !authFailure(err) {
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
	serveManifest(w, r, e.Meta[mirror.MetaContentType], digestPrefix+e.SHA256, body)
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
		// The digest copy is content-addressed: one already stored is this
		// body (Held touches it for retention, as the tag is in use).
		digestKey := ManifestKey(name, digestPrefix+sum)
		if _, held := h.env.Held(digestKey); !held {
			if _, err := h.env.PutArtifact(digestKey, body, sum, meta); err != nil {
				return nil, nil, err
			}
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
	if d := resp.Header.Get(headerDigest); d != "" && d != digestPrefix+sum {
		return "", "", store.ErrIntegrity
	}
	return mt, sum, nil
}

// serveDigestManifest answers a manifest by digest. Not stored: fetched
// (checked as a tag's, verified against the digest), stored and served from
// the bytes read. Stored -- or on a peer cache, which has no upstream --
// read through ArtifactChecked, bounded to 4 MiB in the flight and verified
// against the digest; a copy that is not a manifest type (or over the bound)
// is removed, so the next request fetches it again.
func (h *handler) serveDigestManifest(w http.ResponseWriter, r *http.Request, name, digest string) {
	ctx := r.Context()
	key := ManifestKey(name, digest)
	upstream := h.base + "/v2/" + name + "/manifests/" + digest
	if _, ok := h.env.Stored(key); !ok {
		var mt string
		var body []byte
		err := h.withAuth(ctx, name, upstreamAccept, func(env mirror.Env) error {
			var err error
			mt, body, err = h.fetchDigestManifest(ctx, env, key, upstream, digest)
			return err
		})
		if err == nil {
			serveManifest(w, r, mt, digest, body)
			return
		}
		if !errors.Is(err, mirror.ErrNoUpstream) {
			writeErr(w, err, codeManifestUnknown)
			return
		}
	}
	mt, body, err := h.readDigestManifest(ctx, name, key, upstream, digest)
	if err != nil {
		writeErr(w, err, codeManifestUnknown)
		return
	}
	serveManifest(w, r, mt, digest, body)
}

// readDigestManifest reads the manifest of key through ArtifactChecked: the
// stored copy, else (a peer cache, or a copy evicted meanwhile) fetched with
// the 4 MiB bound and verified against the digest. The stream is read to its
// end, so a copy it stored is committed when it is checked; an unusable one
// is removed and is an ErrUpstream.
func (h *handler) readDigestManifest(ctx context.Context, name, key, upstream, digest string) (string, []byte, error) {
	env := h.registryEnv(ctx, name, upstreamAccept, "")
	chk := mirror.Check{SHA256: digest[len(digestPrefix):], MaxSize: maxManifestBytes}
	s, err := env.Cache.ArtifactChecked(ctx, env.Source, key, upstream, chk, env.Origin)
	if err != nil {
		return "", nil, err
	}
	body, err := io.ReadAll(io.LimitReader(s, maxManifestBytes+1))
	mt := mediaType(s.ContentType())
	_ = s.Close() // before a removal: an open file cannot be removed on Windows
	if err != nil {
		return "", nil, err
	}
	if !slices.Contains(ManifestMediaTypes, mt) || len(body) > maxManifestBytes {
		if rerr := env.Cache.Remove(env.Source, key); rerr != nil {
			slog.Default().Debug("mirror: removing an unusable oci manifest failed", "source", env.Source.Name, "error", rerr)
		}
		return "", nil, fmt.Errorf("%w: stored manifest unusable", mirror.ErrUpstream)
	}
	return mt, body, nil
}

// fetchDigestManifest fetches the manifest digest through env and stores it
// under key, bounded and verified like a tag's (checkManifest), so a wrong
// answer is never stored. It returns the media type and the body. A peer
// cache returns mirror.ErrNoUpstream.
func (h *handler) fetchDigestManifest(ctx context.Context, env mirror.Env, key, upstream, digest string) (string, []byte, error) {
	resp, err := env.Cache.Get(ctx, env.Source, upstream, nil)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", nil, mirror.ResponseError(env.Source, resp)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes+1))
	if err != nil {
		return "", nil, fmt.Errorf("%w: reading the manifest failed", mirror.ErrUpstream)
	}
	mt, sum, err := checkManifest(body, resp)
	if err != nil {
		return "", nil, err
	}
	if digestPrefix+sum != digest {
		return "", nil, store.ErrIntegrity
	}
	if _, err := h.env.PutArtifact(key, body, sum, map[string]string{mirror.MetaContentType: mt}); err != nil {
		return "", nil, err
	}
	return mt, body, nil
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
