// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package transfer

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"log/slog"
	"strings"
)

// sealedSecretPrefix marks a copy secret in the transfer-document disk cache
// that is AES-256-GCM sealed with a subkey of the agent key. A secret without
// the prefix is an old (or key-less) plaintext cache entry. The pattern is the
// runtime cache's (internal/runtime/cache_seal.go), kept in step by hand
// because the transfer package must not import runtime.
const sealedSecretPrefix = "sealed:v1:"

// sealCacheSecrets returns a copy of doc whose non-empty target.copies[].secret
// are sealed with key (AES-256-GCM, random 12-byte nonce, AAD = job id). The
// input is never mutated: the in-memory document keeps the plaintext secret.
// An empty key leaves the secrets in plaintext (the cache is written 0600).
func sealCacheSecrets(doc Document, key []byte) (Document, error) {
	out := doc
	if doc.Target == nil || len(key) == 0 {
		return out, nil
	}
	gcm, err := newCacheGCM(key)
	if err != nil {
		return Document{}, err
	}
	t := *doc.Target
	t.Copies = make([]CopyJob, len(doc.Target.Copies))
	copy(t.Copies, doc.Target.Copies)
	for i := range t.Copies {
		sec := t.Copies[i].Secret
		if sec == "" {
			continue
		}
		nonce := make([]byte, gcm.NonceSize())
		if _, err := rand.Read(nonce); err != nil {
			return Document{}, err
		}
		sealed := gcm.Seal(nonce, nonce, []byte(sec), []byte(t.Copies[i].JobID))
		t.Copies[i].Secret = sealedSecretPrefix + base64.RawStdEncoding.EncodeToString(sealed)
	}
	out.Target = &t
	return out, nil
}

// openCacheSecrets reverses sealCacheSecrets on a document read from the
// cache. A secret without the prefix is kept (an old plaintext cache). A
// prefixed secret that cannot be opened (another or no key, a corrupt payload,
// a secret moved to another job) becomes "" so the job stays, and the
// document's ETag is cleared: the cached document is then no longer the
// gateway's document, so the first fetch goes out without If-None-Match (the
// gateway would answer 304 to the old ETag and never deliver the secret
// again) and counts as changed. It logs per job, never the value.
func openCacheSecrets(doc Document, key []byte) Document {
	if doc.Target == nil {
		return doc
	}
	var gcm cipher.AEAD
	if len(key) > 0 {
		gcm, _ = newCacheGCM(key)
	}
	for i := range doc.Target.Copies {
		sec := doc.Target.Copies[i].Secret
		if !strings.HasPrefix(sec, sealedSecretPrefix) {
			continue
		}
		plain, ok := openCacheSecret(gcm, sec, doc.Target.Copies[i].JobID)
		if !ok {
			slog.Warn("transfer: cached copy secret could not be opened; waiting for the gateway", "job_id", doc.Target.Copies[i].JobID)
			doc.ETag = ""
		}
		doc.Target.Copies[i].Secret = plain
	}
	return doc
}

func openCacheSecret(gcm cipher.AEAD, sec, jobID string) (string, bool) {
	if gcm == nil {
		return "", false
	}
	raw, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(sec, sealedSecretPrefix))
	if err != nil || len(raw) < gcm.NonceSize() {
		return "", false
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], []byte(jobID))
	if err != nil {
		return "", false
	}
	return string(plain), true
}

func newCacheGCM(key []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, errors.New("transfer: cache key must be 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}
