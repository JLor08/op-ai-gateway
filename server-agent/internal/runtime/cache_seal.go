// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package runtime

import (
	"log/slog"
	"op-ai-server-agent/internal/cacheseal"
	"strings"
)

// sealedTokenPrefix marks an api_token in the runtime-config disk cache that
// is AES-256-GCM sealed with a subkey of the agent key. A token without the
// prefix is an old (or key-less) plaintext cache entry.
const sealedTokenPrefix = cacheseal.Prefix

// sealCacheTokens returns a deep copy of cfg whose non-empty Specs[i].APIToken
// are sealed with key (AES-256-GCM, random 12-byte nonce, AAD = spec ID). The
// input is never mutated: the in-memory config keeps the plaintext token.
func sealCacheTokens(cfg Config, key []byte) (Config, error) {
	out := cfg
	out.Specs = make([]Spec, len(cfg.Specs))
	copy(out.Specs, cfg.Specs)
	if len(key) == 0 {
		return out, nil
	}
	for i := range out.Specs {
		tok := out.Specs[i].APIToken
		if tok == "" {
			continue
		}
		sealed, err := cacheseal.Seal(key, out.Specs[i].ID, tok)
		if err != nil {
			return Config{}, err
		}
		out.Specs[i].APIToken = sealed
	}
	return out, nil
}

// openCacheTokens reverses sealCacheTokens on a config read from the cache.
// A token without the prefix is kept (an old plaintext cache). A prefixed
// token that cannot be opened (another or no key, a corrupt payload, a token
// moved to another spec) becomes "" so the spec stays, and the document's
// ETag is cleared: the cached document is then no longer the gateway's
// document, so the first fetch goes out without If-None-Match (the gateway
// would answer 304 to the old ETag and never deliver the token again) and
// counts as changed, and the manager does not short-circuit it as the
// document it already applied (owner.applyConfig). It logs per spec, never
// the value.
func openCacheTokens(cfg Config, key []byte) Config {
	for i := range cfg.Specs {
		tok := cfg.Specs[i].APIToken
		if !strings.HasPrefix(tok, sealedTokenPrefix) {
			continue
		}
		plain, ok := cacheseal.Open(key, cfg.Specs[i].ID, tok)
		if !ok {
			slog.Warn("runtime: cached api_token could not be opened; waiting for the gateway", "spec_id", cfg.Specs[i].ID)
			cfg.ETag = ""
		}
		cfg.Specs[i].APIToken = plain
	}
	return cfg
}
