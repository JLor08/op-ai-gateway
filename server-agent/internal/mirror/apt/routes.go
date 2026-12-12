// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package apt

import (
	"bytes"
	"encoding/hex"
	"errors"
	"net/http"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/store"
	"regexp"
	"strings"
	"time"
)

const (
	// maxPath bounds a decoded request path.
	maxPath = 1024

	codeBadRequest = "mirror.bad_request"
	// distsPrefix starts every suite path; byHashSHA256 is the directory of
	// a listed directory's content by SHA-256.
	distsPrefix  = "dists/"
	byHashSHA256 = "by-hash/SHA256"
)

var suiteRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

type handler struct {
	env  mirror.Env
	base string // the base URL with its trailing slash
	st   *state
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	p := strings.TrimPrefix(r.URL.Path, "/")
	if r.URL.RawQuery != "" || r.URL.ForceQuery || !validPath(p) {
		mirror.WriteCode(w, http.StatusBadRequest, codeBadRequest)
		return
	}
	first, rest, _ := strings.Cut(p, "/")
	switch {
	case first == "dists":
		h.serveDists(w, r, rest)
	case first == "pool" && isPackageFile(p):
		h.servePool(w, r, p)
	default:
		notListed(w)
	}
}

// serveDists answers a path below dists/: dists/<suite>/<rest>.
func (h *handler) serveDists(w http.ResponseWriter, r *http.Request, path string) {
	suite, rest, ok := strings.Cut(path, "/")
	if !ok || !suiteRe.MatchString(suite) {
		notListed(w)
		return
	}
	switch rest {
	case nameInRelease:
		h.serveRelease(w, r, suite)
	case nameRelease, nameGPG:
		h.serveReleasePair(w, r, suite, rest)
	default:
		if dir, hex, ok := byHashPath(rest); ok {
			h.serveByHash(w, r, suite, dir, hex)
			return
		}
		h.serveIndex(w, r, suite, rest)
	}
}

// serveRelease answers the suite's InRelease byte for byte, refreshed after
// releaseTTL; offline (or when the upstream fails) the stored copy.
func (h *handler) serveRelease(w http.ResponseWriter, r *http.Request, suite string) {
	e, body, err := h.meta(r.Context(), releaseKeyName(suite, nameInRelease), releaseTTL)
	if err != nil {
		writeError(w, err)
		return
	}
	serveBody(w, r, e, body)
}

// serveReleasePair answers Release or Release.gpg (asked), refreshing them
// as a pair: Release first, then Release.gpg. A stored signature fetched
// before the Release it belongs to is refreshed whatever its age, so a
// renewed Release always comes with its signature. Every signature fetch
// runs here after the Release read, so equal stamps (a coarse clock) are a
// matching pair. The comparison is of the two entries' FetchedAt stamps,
// both set by the store's clock; no clock is read here.
func (h *handler) serveReleasePair(w http.ResponseWriter, r *http.Request, suite, asked string) {
	e, body, err := h.meta(r.Context(), releaseKeyName(suite, nameRelease), releaseTTL)
	gpgKey := releaseKeyName(suite, nameGPG)
	gpgTTL := releaseTTL
	if g, ok := heldIf(err == nil, h.env, gpgKey); ok && g.FetchedAt.Before(e.FetchedAt) {
		gpgTTL = 0 // older than its Release: refresh
	}
	if err == nil || asked == nameGPG {
		ge, gb, gerr := h.meta(r.Context(), gpgKey, gpgTTL)
		if asked == nameGPG {
			e, body, err = ge, gb, gerr
		}
	}
	if err != nil {
		writeError(w, err)
		return
	}
	serveBody(w, r, e, body)
}

// serveIndex answers dists/<suite>/<p>: when the suite's release lists p,
// the content under its by-hash key, checked against the listed hash; else
// a plain 404 without asking the upstream.
func (h *handler) serveIndex(w http.ResponseWriter, r *http.Request, suite, p string) {
	rel, err := h.suiteRelease(r.Context(), suite)
	if err != nil {
		writeError(w, err)
		return
	}
	hex, ok := rel.SHA256[p]
	if !ok {
		notListed(w)
		return
	}
	h.serveListed(w, r, rel, suite, p, hex)
}

// serveByHash answers dists/<suite>/<dir>/by-hash/SHA256/<hex> when the
// suite's release lists a file of dir with that hash; else a plain 404
// without asking the upstream.
func (h *handler) serveByHash(w http.ResponseWriter, r *http.Request, suite, dir, hex string) {
	rel, err := h.suiteRelease(r.Context(), suite)
	if err != nil {
		writeError(w, err)
		return
	}
	p, ok := rel.listedIn(dir, hex)
	if !ok {
		notListed(w)
		return
	}
	h.serveListed(w, r, rel, suite, p, hex)
}

// serveListed answers the file p listed in rel with SHA-256 hex from its
// by-hash key, fetching it on a miss (by-hash URL when the release has
// Acquire-By-Hash, else the path URL) and naming the key in
// X-OP-Mirror-Key. A Packages file served from its complete stored entry is
// then parsed into the pool cache.
func (h *handler) serveListed(w http.ResponseWriter, r *http.Request, rel *release, suite, p, hex string) {
	dir, name := splitDir(p)
	key := ByHashKey(suite, dir, hex)
	upstream := h.listedURL(rel, suite, p, key)
	s, err := h.env.Cache.ArtifactChecked(r.Context(), h.env.Source, key, upstream, mirror.Check{SHA256: hex}, h.env.Origin)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set(mirror.HeaderKey, key)
	mirror.ServeStream(w, r, s)
	if isPackagesFile(dir, name) {
		h.st.packagesIndex(r.Context(), h.env, key, name, upstream)
	}
}

// heldIf is Env.Held of key when cond holds, else nothing.
func heldIf(cond bool, env mirror.Env, key string) (store.Entry, bool) {
	if !cond {
		return store.Entry{}, false
	}
	return env.Held(key)
}

// listedURL is the upstream URL of the file p of suite listed in rel, whose
// by-hash key is key: the by-hash URL when the release sets Acquire-By-Hash,
// else the path URL. That holds for a by-hash request too: an archive
// without Acquire-By-Hash need not publish a by-hash tree, while the listed
// path is what the release vouches for, and the content is checked against
// the listed hash either way.
func (h *handler) listedURL(rel *release, suite, p, key string) string {
	if rel.AcquireByHash {
		return h.base + key
	}
	return h.base + releaseKeyName(suite, p)
}

// servePool answers a package file below pool/ that a held Packages file
// lists, checked against its SHA256. Not listed is a plain 404 without
// asking the upstream -- with X-OP-Mirror: miss-offline when the source
// holds no Packages file at all, so a forwarder tries another server.
func (h *handler) servePool(w http.ResponseWriter, r *http.Request, p string) {
	f, found, anyHeld := h.poolLookup(r.Context(), p)
	if !found {
		if !anyHeld {
			w.Header().Set(mirror.HeaderMirror, mirror.MissOffline)
		}
		notListed(w)
		return
	}
	chk := mirror.Check{SHA256: hex.EncodeToString(f.sha[:])}
	s, err := h.env.Cache.ArtifactChecked(r.Context(), h.env.Source, p, h.base+p, chk, h.env.Origin)
	if err != nil {
		writeError(w, err)
		return
	}
	mirror.ServeStream(w, r, s)
}

// serveBody answers a stored release file as it is, with HEAD and Range
// support.
func serveBody(w http.ResponseWriter, r *http.Request, e store.Entry, body []byte) {
	ctype := e.Meta[mirror.MetaContentType]
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ctype)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
}

// notListed is the plain native 404 of a path the archive does not list.
func notListed(w http.ResponseWriter) {
	http.Error(w, "not listed", http.StatusNotFound)
}

// writeError answers err: an upstream 404 or 410 is a plain native 404 (no
// miss-offline header, so a forwarder does not fail over), anything else the
// mirror's answer (a miss offline is a 404 with X-OP-Mirror: miss-offline).
func writeError(w http.ResponseWriter, err error) {
	if isNotFound(err) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	mirror.WriteError(w, err)
}

// isNotFound reports whether err is an upstream 404 or 410.
func isNotFound(err error) bool {
	var se *mirror.StatusError
	return errors.As(err, &se) && (se.Status == http.StatusNotFound || se.Status == http.StatusGone)
}

// byHashPath splits "<dir>/by-hash/SHA256/<hex>" (or a path without dir)
// into dir and the lower-case hex.
func byHashPath(rest string) (dir, hex string, ok bool) {
	head, hex := splitDir(rest)
	if !validHex(hex) {
		return "", "", false
	}
	if head == byHashSHA256 {
		return "", hex, true
	}
	dir, ok = strings.CutSuffix(head, "/"+byHashSHA256)
	return dir, hex, ok
}

// isPackageFile reports whether p names a binary package file.
func isPackageFile(p string) bool {
	return strings.HasSuffix(p, ".deb") || strings.HasSuffix(p, ".udeb") || strings.HasSuffix(p, ".ddeb")
}

// validHex reports whether s is a SHA-256 in lower-case hex.
func validHex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := range len(s) {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// validPath reports whether p (decoded, without its leading slash) is at
// most 1024 bytes of segments of [A-Za-z0-9._+~-], none of them "." or
// "..".
func validPath(p string) bool {
	if len(p) > maxPath {
		return false
	}
	for seg := range strings.SplitSeq(p, "/") {
		if !validSegment(seg) {
			return false
		}
	}
	return true
}

func validSegment(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	for i := range len(s) {
		if !segmentByte(s[i]) {
			return false
		}
	}
	return true
}

func segmentByte(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	return strings.IndexByte("._+~-", c) >= 0
}
