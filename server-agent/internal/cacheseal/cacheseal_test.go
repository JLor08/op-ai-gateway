// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package cacheseal

import (
	"bytes"
	"strings"
	"testing"
)

func TestSealOpenRoundTripAndBindings(t *testing.T) {
	key, other := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
	s, err := Seal(key, "id1", "secret")
	if err != nil || !strings.HasPrefix(s, Prefix) || strings.Contains(s, "secret") {
		t.Fatalf("Seal = %q, %v", s, err)
	}
	if got, ok := Open(key, "id1", s); !ok || got != "secret" {
		t.Fatalf("Open = %q, %v", got, ok)
	}
	for name, c := range map[string]struct {
		key        []byte
		aad, value string
	}{
		"other key": {other, "id1", s}, "other aad": {key, "id2", s}, "no key": {nil, "id1", s},
		"bad base64": {key, "id1", Prefix + "!!"}, "empty": {key, "id1", Prefix},
	} {
		if got, ok := Open(c.key, c.aad, c.value); ok || got != "" {
			t.Errorf("%s: Open = %q, %v", name, got, ok)
		}
	}
	if _, err := Seal([]byte("short"), "a", "b"); err == nil {
		t.Error("a short key must fail")
	}
}
