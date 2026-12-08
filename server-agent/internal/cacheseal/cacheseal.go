// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package cacheseal seals one secret value of an on-disk cache with
// AES-256-GCM under a subkey of the agent key. It is the shared crypto core of
// the runtime-config cache (api_token) and the transfer-document cache (copy
// secret); each caller walks its own document and decides what an unopenable
// value means. It imports nothing from the module.
package cacheseal

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
)

// Prefix marks a sealed value. A value without it is an old (or key-less)
// plaintext cache entry.
const Prefix = "sealed:v1:"

// Seal returns Prefix + base64(nonce || ciphertext) for plain, sealed with key
// (32 bytes, random 12-byte nonce) and bound to aad, so a value moved to
// another record does not open.
func Seal(key []byte, aad, plain string) (string, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plain), []byte(aad))
	return Prefix + base64.RawStdEncoding.EncodeToString(sealed), nil
}

// Open reverses Seal. ok is false for a missing or wrong key, a corrupt
// payload, or a different aad; the value is then "".
func Open(key []byte, aad, sealed string) (plain string, ok bool) {
	gcm, err := newGCM(key)
	if err != nil {
		return "", false
	}
	raw, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(sealed, Prefix))
	if err != nil || len(raw) < gcm.NonceSize() {
		return "", false
	}
	out, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], []byte(aad))
	if err != nil {
		return "", false
	}
	return string(out), true
}

func newGCM(key []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, errors.New("cacheseal: key must be 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}
