// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package transfer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCacheSealsMirrorKeys pins the sealing of the two mirror keys in the
// disk cache: neither plaintext reaches the file, both reopen with the key,
// and with another (or no) key both are dropped to "" and the ETag cleared,
// as for copy secrets.
func TestCacheSealsMirrorKeys(t *testing.T) {
	srv := serveDoc(t, mirrorDoc)
	cache := filepath.Join(t.TempDir(), "transfers.json")
	s := NewGatewaySource(srv.URL, "tok", nil, cache, testKey(1))
	doc, _, err := s.Load(context.Background())
	if err != nil || doc.Mirror.ReadKey != "READ-KEY-VALUE" || doc.Storage.Mirror.PeerKey != "PEER-KEY-VALUE" {
		t.Fatalf("Load = %+v, %v", doc, err)
	}
	raw, err := os.ReadFile(cache)
	if err != nil {
		t.Fatal(err)
	}
	for _, plain := range []string{"READ-KEY-VALUE", "PEER-KEY-VALUE"} {
		if strings.Contains(string(raw), plain) {
			t.Fatalf("cache holds the plaintext %s: %s", plain, raw)
		}
	}
	for _, want := range []string{`"read_key":"sealed:v1:`, `"peer_key":"sealed:v1:`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("cache lacks %s: %s", want, raw)
		}
	}
	// The in-memory document keeps the plaintext.
	if doc.Mirror.ReadKey != "READ-KEY-VALUE" || doc.Storage.Mirror.PeerKey != "PEER-KEY-VALUE" {
		t.Fatalf("sealing mutated the live document: %+v", doc)
	}

	again := NewGatewaySource(srv.URL, "tok", nil, cache, testKey(1))
	if !again.Held() || again.etag != "m1" {
		t.Fatalf("reopen: held=%v etag=%q", again.Held(), again.etag)
	}
	if got := again.cached; got.Mirror.ReadKey != "READ-KEY-VALUE" || got.Storage.Mirror.PeerKey != "PEER-KEY-VALUE" {
		t.Fatalf("reopened keys = %q / %q", got.Mirror.ReadKey, got.Storage.Mirror.PeerKey)
	}

	for name, key := range map[string][]byte{"other key": testKey(2), "no key": nil} {
		s := NewGatewaySource(srv.URL, "tok", nil, cache, key)
		if !s.Held() || s.etag != "" {
			t.Fatalf("%s: held=%v etag=%q, want held with a cleared etag", name, s.Held(), s.etag)
		}
		if s.cached.Mirror.ReadKey != "" || s.cached.Storage.Mirror.PeerKey != "" {
			t.Fatalf("%s: keys = %q / %q, want both dropped", name, s.cached.Mirror.ReadKey, s.cached.Storage.Mirror.PeerKey)
		}
		if len(s.cached.Mirror.Sources) != 1 || len(s.cached.Storage.Mirror.Sources) != 1 {
			t.Fatalf("%s: the sections must stay, only the keys are dropped: %+v", name, s.cached)
		}
	}
}
