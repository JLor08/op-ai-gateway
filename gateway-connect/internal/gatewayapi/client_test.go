// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gatewayapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const secret = "sk-test-secret-token"

func TestRowsSendsBearerOrAPIKeyHeader(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = w.Write([]byte(`{"data":[{"id":"a"}]}`))
	}))
	defer srv.Close()

	c := New(secret, Bearer, time.Second)
	c.Header = http.Header{"Authorization": {"Bearer evil"}, "X-Api-Key": {"evil"}, "X-Extra": {"1"}}
	rows, err := c.Rows(context.Background(), srv.URL+"/models")
	if err != nil || len(rows) != 1 || rows[0]["id"] != "a" {
		t.Fatalf("rows = %v, err = %v", rows, err)
	}
	if got.Get("Authorization") != "Bearer "+secret || got.Get("X-Api-Key") != "" {
		t.Errorf("bearer headers wrong: %v", got)
	}
	if got.Get("Accept") != "application/json" || got.Get("Anthropic-Version") != "2023-06-01" || got.Get("X-Extra") != "1" {
		t.Errorf("standard/extra headers wrong: %v", got)
	}

	c = New(secret, XAPIKey, time.Second)
	c.Header = http.Header{"Authorization": {"Bearer evil"}, "x-api-key": {"evil"}}
	if _, err := c.Rows(context.Background(), srv.URL); err != nil {
		t.Fatal(err)
	}
	if got.Get("X-Api-Key") != secret || got.Get("Authorization") != "" {
		t.Errorf("x-api-key headers wrong: %v", got)
	}
}

func TestRedirectIsRejectedBeforeForwardingCredentials(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
	}))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer srv.Close()

	_, err := New(secret, Bearer, time.Second).Rows(context.Background(), srv.URL)
	if err == nil || !strings.Contains(err.Error(), "Weiterleitung abgelehnt") {
		t.Fatalf("err = %v", err)
	}
	if hits.Load() != 0 {
		t.Errorf("redirect target saw %d requests", hits.Load())
	}
}

func TestIncompleteOrTrailingJSONResponseIsRejected(t *testing.T) {
	const shape = "Ungültige Modellantwort"
	const paged = "paginiert"
	for body, want := range map[string]string{
		``: shape, `{"data":[{"id":"a"}`: shape, `{"data":[]} {"data":[]}`: shape, `{"data":[]}x`: shape,
		`[]`: shape, `{"data":{}}`: shape, `{"data":[1]}`: shape, `{"data":[NaN]}`: shape, `{}`: shape,
		`{"data":[],"has_more":true}`: paged,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		_, err := New(secret, Bearer, time.Second).Rows(context.Background(), srv.URL)
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("body %q: err = %v; want %q", body, err, want)
		}
	}
}

func capture(t *testing.T, body string, c *Client) (http.Header, []Row, error) {
	t.Helper()
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	rows, err := c.Rows(context.Background(), srv.URL)
	return got, rows, err
}

func TestOpenAIFlavorSendsNoAnthropicVersionAndAllowsHasMore(t *testing.T) {
	c := New(secret, Bearer, time.Second)
	c.Flavor = FlavorOpenAI
	got, rows, err := capture(t, `{"data":[{"id":"a"}],"has_more":true}`, c)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %v, err = %v", rows, err)
	}
	if got.Get("Anthropic-Version") != "" || got.Get("Accept") != "application/json" {
		t.Errorf("headers = %v", got)
	}
}

func TestOpenAIFlavorHonoursAcceptFromHeader(t *testing.T) {
	c := New(secret, Bearer, time.Second)
	c.Flavor = FlavorOpenAI
	c.Header = http.Header{"Accept": {"text/custom"}}
	got, _, err := capture(t, `{"data":[]}`, c)
	if err != nil || got.Get("Accept") != "text/custom" {
		t.Errorf("accept = %q, err = %v", got.Get("Accept"), err)
	}
}

func TestNoneSchemePassesHeaderAuthThrough(t *testing.T) {
	c := New(secret, None, time.Second)
	c.Header = http.Header{"Authorization": {"Bearer from-header"}, "X-Api-Key": {"k"}}
	got, _, err := capture(t, `{"data":[]}`, c)
	if err != nil || got.Get("Authorization") != "Bearer from-header" || got.Get("X-Api-Key") != "k" {
		t.Errorf("headers = %v, err = %v", got, err)
	}
	c = New("", None, time.Second)
	got, _, _ = capture(t, `{"data":[]}`, c)
	if got.Get("Authorization") != "" || got.Get("X-Api-Key") != "" {
		t.Errorf("none set auth: %v", got)
	}
}

func TestBearerSchemeStillIgnoresHeaderAuth(t *testing.T) {
	c := New(secret, Bearer, time.Second)
	c.Flavor = FlavorOpenAI
	c.Header = http.Header{"Authorization": {"Bearer evil"}, "X-Api-Key": {"evil"}}
	got, _, err := capture(t, `{"data":[]}`, c)
	if err != nil || got.Get("Authorization") != "Bearer "+secret || got.Get("X-Api-Key") != "" {
		t.Errorf("headers = %v, err = %v", got, err)
	}
}

func TestOversizedResponseIsRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"` + strings.Repeat("a", maxBody) + `"}]}`))
	}))
	defer srv.Close()
	_, err := New(secret, Bearer, 10*time.Second).Rows(context.Background(), srv.URL)
	if err == nil || !strings.Contains(err.Error(), "16 MiB") {
		t.Fatalf("err = %v", err)
	}
}

func TestUnauthorizedMapsToErrUnauthorized(t *testing.T) {
	for _, code := range []int{401, 403} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
		}))
		_, err := New(secret, Bearer, time.Second).Rows(context.Background(), srv.URL)
		srv.Close()
		if !errors.Is(err, ErrUnauthorized) {
			t.Errorf("code %d: err = %v", code, err)
		}
	}
}

func TestHTTPErrorHasNoRemoteBodyOrToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "REMOTE-BODY "+r.Header.Get("Authorization"), http.StatusInternalServerError)
	}))
	defer srv.Close()
	_, err := New(secret, Bearer, time.Second).Rows(context.Background(), srv.URL)
	var se *StatusError
	if !errors.As(err, &se) || se.Code != 500 {
		t.Fatalf("err = %v", err)
	}
	if err.Error() != "Gateway antwortete mit HTTP 500" {
		t.Errorf("message = %q", err.Error())
	}
	if strings.Contains(err.Error(), "REMOTE-BODY") || strings.Contains(err.Error(), secret) {
		t.Errorf("leak in %q", err.Error())
	}
}

func TestUnreachableAndTimeoutErrorsHaveNoTokenOrURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
	}))
	defer srv.Close()
	_, err := New(secret, Bearer, 50*time.Millisecond).Rows(context.Background(), srv.URL+"/x?token="+secret)
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("timeout err = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = New(secret, Bearer, time.Second).Rows(ctx, srv.URL)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("cancel err = %v", err)
	}
}

func TestIntAcceptsOnlyIntegerLiterals(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"a":131072,"b":1.5,"c":1e3,"d":true,"e":"5","f":0,"g":-3,"h":2.0,"i":null}]}`))
	}))
	defer srv.Close()
	rows, err := New(secret, Bearer, time.Second).Rows(context.Background(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := Int(rows[0], "a"); !ok || v != 131072 {
		t.Errorf("a = %d, %v", v, ok)
	}
	for _, k := range []string{"b", "c", "d", "e", "f", "g", "h", "i", "missing"} {
		if _, ok := Int(rows[0], k); ok {
			t.Errorf("key %s accepted", k)
		}
	}
}

func TestBoolRejectsStrings(t *testing.T) {
	row := Row{"t": true, "f": false, "s": "true", "n": nil, "i": 1}
	if v, p := Bool(row, "t"); !v || !p {
		t.Error("t")
	}
	if v, p := Bool(row, "f"); v || !p {
		t.Error("f")
	}
	for _, k := range []string{"s", "n", "i", "missing"} {
		if _, p := Bool(row, k); p {
			t.Errorf("key %s present", k)
		}
	}
}
