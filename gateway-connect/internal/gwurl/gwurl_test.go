// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gwurl

import (
	"errors"
	"regexp"
	"strings"
	"testing"
)

func TestUrlNormalizationPreservesCustomPrefix(t *testing.T) {
	pairs := [][2]string{
		{"https://gateway.example", "https://gateway.example"},
		{"https://v1", "https://v1"},
		{" https://gateway.example/team/anthropic/v1/models/ ", "https://gateway.example/team"},
		{"https://gateway.example/team/anthropic/v1", "https://gateway.example/team"},
		{"https://gateway.example/team/v1", "https://gateway.example/team"},
		{"https://gateway.example/team/v1/models", "https://gateway.example/team"},
		{"https://gateway.example/custom/prefix", "https://gateway.example/custom/prefix"},
		{"http://[::1]:8080/anthropic/v1/models", "http://[::1]:8080"},
	}
	for _, p := range pairs {
		got, err := ClaudeRoot(p[0])
		if err != nil || got != p[1] {
			t.Errorf("ClaudeRoot(%q) = %q, %v; want %q", p[0], got, err, p[1])
		}
	}
}

func TestUrlRejectsCredentialsCleartextRemoteAndInvalidPorts(t *testing.T) {
	for _, v := range []string{
		"http://gateway.example", "https://user:pw@gateway.example", "https://gateway.example?token=x",
		"https://gateway.example/#frag", "https://gateway.example:bad", "https://gateway.example:99999",
		"https://gateway.example/a\nb", "https://gateway.example/a b", "https://gateway.example/../x",
	} {
		_, err := ClaudeRoot(v)
		var ge *Error
		if !errors.As(err, &ge) || ge.Msg == "" {
			t.Errorf("ClaudeRoot(%q) error = %v; want *Error", v, err)
		}
	}
}

func TestDomainNamesAreCompatibleAndFitTheDesktopLimit(t *testing.T) {
	for _, c := range [][2]string{
		{"https://op.ai-gw.net/team", "op_ai_gw_net"},
		{"https://BÜCHER.example", "xn_bcher_kva_example"},
		{"http://[::1]:8080", "gateway_1"},
	} {
		if got := ClaudeDisplayName(c[0]); got != c[1] {
			t.Errorf("ClaudeDisplayName(%q) = %q; want %q", c[0], got, c[1])
		}
	}
	a := ClaudeDisplayName("https://" + strings.Repeat("a", 50) + "." + strings.Repeat("b", 50) + ".example")
	b := ClaudeDisplayName("https://" + strings.Repeat("a", 50) + "." + strings.Repeat("b", 49) + "c.example")
	if len(a) > 60 {
		t.Errorf("name too long: %d", len(a))
	}
	if !regexp.MustCompile(`^[a-z][a-z0-9_]*$`).MatchString(a) {
		t.Errorf("name %q not compatible", a)
	}
	if a == b {
		t.Errorf("distinct hosts share name %q", a)
	}
}

func TestNormalizesRootVersionAndModelsUrls(t *testing.T) {
	for _, u := range []string{"https://gateway.example", "https://gateway.example/v1/", "https://gateway.example/v1/models"} {
		if got, err := CodexBase(u); err != nil || got != "https://gateway.example/v1" {
			t.Errorf("CodexBase(%q) = %q, %v", u, got, err)
		}
	}
	for _, c := range [][2]string{
		{"http://[::1]:8080/v1/models", "http://[::1]:8080/v1"},
		{"https://gateway.example/proxy/v1", "https://gateway.example/proxy/v1"},
	} {
		if got, err := CodexBase(c[0]); err != nil || got != c[1] {
			t.Errorf("CodexBase(%q) = %q, %v; want %q", c[0], got, err, c[1])
		}
	}
}

func TestRejectsCredentialsQueryFragmentsAndNonlocalHttp(t *testing.T) {
	for _, u := range []string{
		"http://gateway.example", "https://u:p@gateway.example",
		"https://gateway.example?token=fake", "https://gateway.example/#x",
		"https://gateway.example/other", "https://gateway.example/\npath",
		"ftp://gateway.example", "https://gateway.example:bad",
	} {
		_, err := CodexBase(u)
		var ge *Error
		if !errors.As(err, &ge) {
			t.Errorf("CodexBase(%q) error = %v; want *Error", u, err)
		}
	}
}

func TestProviderNameIsACompatibleDomainInsteadOfAGenericOrStaleLabel(t *testing.T) {
	for _, c := range [][2]string{
		{"https://op.ai-gw.net/v1", "op_ai_gw_net"},
		{"https://API.Example.COM:8443/proxy/v1", "api_example_com"},
		{"https://bücher.example/v1", "xn_bcher_kva_example"},
		{"http://127.0.0.1:8080/v1", "gateway_127_0_0_1"},
		{"http://[::1]:8080/v1", "gateway_1"},
		{"https://openai/v1", "gateway_openai"},
	} {
		if got := CodexProviderName(c[0]); got != c[1] {
			t.Errorf("CodexProviderName(%q) = %q; want %q", c[0], got, c[1])
		}
	}
}

func TestErrorMessagesFollowEachReference(t *testing.T) {
	const (
		claudeCreds = "Die Gateway-URL darf keine Zugangsdaten, Query oder Fragment enthalten."
		codexCreds  = "Gateway-URL: HTTPS ohne Zugangsdaten, Query oder Fragment verwenden."
	)
	claude := [][2]string{
		{"", "Eine gültige Gateway-URL eingeben."},
		{"https://gateway.example/a b", "Die Gateway-URL darf keine Leer- oder Steuerzeichen enthalten."},
		{"https://gateway.example:bad", "Die Gateway-URL ist ungültig."},
		{"https://gateway.example:99999", "Die Gateway-URL ist ungültig."},
		{"https://gateway.example/../x", "Die Gateway-URL ist ungültig."},
		{"https://user:pw@gateway.example", claudeCreds},
		{"https://gateway.example?token=x", claudeCreds},
		{"ftp://gateway.example", claudeCreds},
		{"http://gateway.example", "HTTPS erforderlich; HTTP ist nur für Loopback-Adressen erlaubt."},
	}
	for _, c := range claude {
		if _, err := ClaudeRoot(c[0]); err == nil || err.Error() != c[1] {
			t.Errorf("ClaudeRoot(%q) error = %v; want %q", c[0], err, c[1])
		}
	}
	codex := [][2]string{
		{"", codexCreds},
		{"https://gateway.example/\npath", "Die Gateway-URL enthält ungültige Zeichen."},
		{"https://gateway.example:bad", "Ungültige Gateway-URL."},
		{"https://u:p@gateway.example", codexCreds},
		{"ftp://gateway.example", codexCreds},
		{"http://gateway.example", "HTTP ist nur für localhost oder eine Loopback-IP erlaubt."},
		{"https://gateway.example/other", "Gateway-URL muss die Basisadresse, /v1 oder /v1/models angeben."},
		{"https://gateway.example/a/../v1", "Gateway-URL enthält einen mehrdeutigen Pfad."},
	}
	for _, c := range codex {
		if _, err := CodexBase(c[0]); err == nil || err.Error() != c[1] {
			t.Errorf("CodexBase(%q) error = %v; want %q", c[0], err, c[1])
		}
	}
}
