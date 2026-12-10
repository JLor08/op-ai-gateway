// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package transfer

import (
	"log/slog"
	"op-ai-server-agent/internal/cacheseal"
	"strings"
)

// sealedSecretPrefix marks a copy secret in the transfer-document disk cache
// that is AES-256-GCM sealed with a subkey of the agent key. A secret without
// the prefix is an old (or key-less) plaintext cache entry. The pattern is the
// runtime cache's (internal/runtime/cache_seal.go), kept in step by hand
// because the transfer package must not import runtime.
const sealedSecretPrefix = cacheseal.Prefix

// AADs of the two mirror keys in the cache: each key is bound to its field,
// so a sealed value moved to the other field does not open.
const (
	mirrorReadKeyAAD = "mirror-read-key"
	mirrorPeerKeyAAD = "mirror-peer-key"
)

// sealCacheSecrets returns a copy of doc whose non-empty target.copies[].secret
// are sealed with key (AES-256-GCM, random 12-byte nonce, AAD = job id), and
// likewise the mirror client's read_key and the storage mirror's peer_key
// (AADs mirrorReadKeyAAD and mirrorPeerKeyAAD). The input is never mutated:
// the in-memory document keeps the plaintext secrets. An empty key leaves the
// secrets in plaintext (the cache is written 0600).
func sealCacheSecrets(doc Document, key []byte) (Document, error) {
	out := doc
	if len(key) == 0 {
		return out, nil
	}
	if doc.Mirror != nil && doc.Mirror.ReadKey != "" {
		c := *doc.Mirror
		sealed, err := cacheseal.Seal(key, mirrorReadKeyAAD, c.ReadKey)
		if err != nil {
			return Document{}, err
		}
		c.ReadKey = sealed
		out.Mirror = &c
	}
	if doc.Storage != nil && doc.Storage.Mirror != nil && doc.Storage.Mirror.PeerKey != "" {
		st, m := *doc.Storage, *doc.Storage.Mirror
		sealed, err := cacheseal.Seal(key, mirrorPeerKeyAAD, m.PeerKey)
		if err != nil {
			return Document{}, err
		}
		m.PeerKey = sealed
		st.Mirror = &m
		out.Storage = &st
	}
	if doc.Target == nil {
		return out, nil
	}
	t := *doc.Target
	t.Copies = make([]CopyJob, len(doc.Target.Copies))
	copy(t.Copies, doc.Target.Copies)
	for i := range t.Copies {
		sec := t.Copies[i].Secret
		if sec == "" {
			continue
		}
		sealed, err := cacheseal.Seal(key, t.Copies[i].JobID, sec)
		if err != nil {
			return Document{}, err
		}
		t.Copies[i].Secret = sealed
	}
	out.Target = &t
	return out, nil
}

// openCacheSecrets reverses sealCacheSecrets on a document read from the
// cache. A secret without the prefix is kept (an old plaintext cache). A
// prefixed secret that cannot be opened (another or no key, a corrupt payload,
// a secret moved to another job or field) becomes "" so the job or section
// stays, and the document's ETag is cleared: the cached document is then no
// longer the gateway's document, so the first fetch goes out without
// If-None-Match (the gateway would answer 304 to the old ETag and never
// deliver the secret again) and counts as changed. It logs per job or key,
// never the value.
func openCacheSecrets(doc Document, key []byte) Document {
	if doc.Mirror != nil {
		doc.Mirror.ReadKey = openCacheKey(&doc, key, mirrorReadKeyAAD, doc.Mirror.ReadKey)
	}
	if doc.Storage != nil && doc.Storage.Mirror != nil {
		doc.Storage.Mirror.PeerKey = openCacheKey(&doc, key, mirrorPeerKeyAAD, doc.Storage.Mirror.PeerKey)
	}
	if doc.Target == nil {
		return doc
	}
	for i := range doc.Target.Copies {
		sec := doc.Target.Copies[i].Secret
		if !strings.HasPrefix(sec, sealedSecretPrefix) {
			continue
		}
		plain, ok := cacheseal.Open(key, doc.Target.Copies[i].JobID, sec)
		if !ok {
			slog.Warn("transfer: cached copy secret could not be opened; waiting for the gateway", "job_id", doc.Target.Copies[i].JobID)
			doc.ETag = ""
		}
		doc.Target.Copies[i].Secret = plain
	}
	return doc
}

// openCacheKey opens one sealed mirror key of doc's cache copy: a value
// without the prefix is returned as it is, one that cannot be opened becomes
// "" and clears doc's ETag (see openCacheSecrets).
func openCacheKey(doc *Document, key []byte, aad, value string) string {
	if !strings.HasPrefix(value, sealedSecretPrefix) {
		return value
	}
	plain, ok := cacheseal.Open(key, aad, value)
	if !ok {
		slog.Warn("transfer: cached mirror key could not be opened; waiting for the gateway", "key", aad)
		doc.ETag = ""
	}
	return plain
}
