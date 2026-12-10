// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package serve

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/transfer"
	"strings"
)

// listenerPrefix is where the storage listener mounts the handler.
const listenerPrefix = "/v1/mirror/"

// keyGrant is one read key of the document: the SHA-256 of the key (never
// the key), its kind and the sources it opens.
type keyGrant struct {
	sum     [sha256.Size]byte
	kind    string
	sources map[string]bool
}

// parseKeys keeps the grants whose key_sha256 is a lower-case 64-hex digit
// SHA-256 and whose kind is known.
func parseKeys(grants []transfer.MirrorKeyGrant) []keyGrant {
	out := make([]keyGrant, 0, len(grants))
	for _, g := range grants {
		if (g.Kind != kindAI && g.Kind != kindStorage) || !lowerHex64(g.KeySHA256) {
			continue
		}
		var k keyGrant
		if _, err := hex.Decode(k.sum[:], []byte(g.KeySHA256)); err != nil {
			continue
		}
		k.kind = g.Kind
		k.sources = make(map[string]bool, len(g.Sources))
		for _, s := range g.Sources {
			k.sources[s] = true
		}
		out = append(out, k)
	}
	return out
}

func lowerHex64(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	for i := range len(s) {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// authorize returns the grant of the bearer key in an Authorization header,
// or nil. Every grant is compared, in constant time, against the key's
// SHA-256.
func (c *config) authorize(header string) *keyGrant {
	scheme, token, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return nil
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return nil
	}
	sum := sha256.Sum256([]byte(token))
	var match *keyGrant
	for i := range c.keys {
		if subtle.ConstantTimeCompare(sum[:], c.keys[i].sum[:]) == 1 && match == nil {
			match = &c.keys[i]
		}
	}
	return match
}

// Handler serves the storage listener's /v1/mirror/<source>/<path...>: GET
// and HEAD only; then the read key (401 mirror.unauthorized), the source
// (404 mirror.source_unknown) and the key's scope (403
// mirror.source_forbidden), in that order. The source's adapter answers the
// rest, recording fetches as prefill only for a storage key that sends
// X-OP-Mirror-Origin: prefill.
func (s *Service) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !methodAllowed(w, r) {
			return
		}
		rest, ok := strings.CutPrefix(r.URL.Path, listenerPrefix)
		if !ok {
			http.NotFound(w, r)
			return
		}
		name, _, _ := strings.Cut(rest, "/")
		c := s.cfg.Load()
		g := c.authorize(r.Header.Get("Authorization"))
		if g == nil {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeCode(w, http.StatusUnauthorized, codeUnauthorized)
			return
		}
		sv := c.sources[name]
		if sv == nil {
			writeCode(w, http.StatusNotFound, codeSourceUnknown)
			return
		}
		if !g.sources[name] {
			writeCode(w, http.StatusForbidden, codeSourceForbidden)
			return
		}
		h := sv.onDemand
		if g.kind == kindStorage && r.Header.Get(mirror.HeaderOrigin) == mirror.PrefillOrigin {
			h = sv.prefill
		}
		http.StripPrefix(listenerPrefix+name, h).ServeHTTP(w, r)
	})
}

// methodAllowed answers 405 for anything but GET and HEAD.
func methodAllowed(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	w.Header().Set("Allow", "GET, HEAD")
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	return false
}

// writeCode answers status with the mirror's error body.
func writeCode(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Code string `json:"code"`
	}{code})
}
