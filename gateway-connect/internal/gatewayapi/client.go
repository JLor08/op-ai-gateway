// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package gatewayapi fetches model lists from the gateway with a token that
// is never forwarded to a redirect target and never appears in an error.
package gatewayapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// AuthScheme selects how the token is presented to the gateway.
type AuthScheme string

const (
	Bearer  AuthScheme = "bearer"
	XAPIKey AuthScheme = "x-api-key"
	// None sets no auth header; Header is passed through untouched.
	None AuthScheme = "none"
)

// Flavor selects protocol details of the remote API.
type Flavor int

const (
	// FlavorAnthropic (zero value) adds anthropic-version and rejects
	// paginated (has_more) responses.
	FlavorAnthropic Flavor = iota
	// FlavorOpenAI sends only Accept plus Header and ignores has_more.
	FlavorOpenAI
)

// maxBody caps the accepted response size (16 MiB, as the reference).
const maxBody = 16 * 1024 * 1024

// Row is one decoded element of the response's data array. Numbers are
// json.Number so integer literals can be told apart from floats.
type Row = map[string]any

// userError is a user-facing (German) failure; the type avoids ST1005 on
// capitalised errors.New messages.
type userError struct{ msg string }

func (e *userError) Error() string { return e.msg }

// ErrUnauthorized is returned for HTTP 401 and 403.
var ErrUnauthorized error = &userError{"Token wurde vom Gateway abgelehnt."}

// StatusError reports an unexpected HTTP status. It never carries the body.
type StatusError struct{ Code int }

func (e *StatusError) Error() string {
	return fmt.Sprintf("Gateway antwortete mit HTTP %d", e.Code)
}

// Client performs authenticated GET requests against the gateway.
type Client struct {
	Token   string
	Scheme  AuthScheme
	Flavor  Flavor
	Header  http.Header // extra headers; cannot override the auth header
	Timeout time.Duration
	HTTP    *http.Client
}

// New returns a Client that refuses to follow redirects.
func New(token string, scheme AuthScheme, timeout time.Duration) *Client {
	return &Client{
		Token:   token,
		Scheme:  scheme,
		Timeout: timeout,
		HTTP: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}
}

// Rows GETs endpoint (an absolute URL) and returns the objects of the
// response's data array.
func (c *Client) Rows(ctx context.Context, endpoint string) ([]Row, error) {
	if c.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.Timeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return nil, &userError{"Ungültige Gateway-Adresse."}
	}
	for k, v := range c.Header {
		req.Header[http.CanonicalHeaderKey(k)] = append([]string(nil), v...)
	}
	if c.Scheme != None {
		req.Header.Del("Authorization")
		req.Header.Del("X-Api-Key")
	}
	if c.Flavor == FlavorAnthropic || req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/json")
	}
	if c.Flavor == FlavorAnthropic {
		req.Header.Set("anthropic-version", "2023-06-01")
	}
	switch c.Scheme {
	case Bearer:
		req.Header.Set("Authorization", "Bearer "+c.Token)
	case XAPIKey:
		req.Header.Set("x-api-key", c.Token)
	case None:
	default:
		return nil, &userError{"Unbekanntes Authentifizierungsschema; erwartet bearer, x-api-key oder none."}
	}

	client := c.HTTP
	if client == nil {
		client = New(c.Token, c.Scheme, c.Timeout).HTTP
	}
	resp, err := client.Do(req)
	if err != nil {
		// url.Error embeds the URL; report only the cause class.
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			return nil, &userError{"Gateway antwortete nicht rechtzeitig."}
		case ctx.Err() != nil:
			return nil, ctx.Err()
		}
		return nil, &userError{"Gateway nicht erreichbar oder TLS-Prüfung fehlgeschlagen."}
	}
	defer func() { _ = resp.Body.Close() }()

	switch code := resp.StatusCode; {
	case code >= 300 && code < 400:
		return nil, &userError{"Weiterleitung abgelehnt; Gateway-URL prüfen."}
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return nil, ErrUnauthorized
	case code < 200 || code >= 300:
		return nil, &StatusError{Code: code}
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &userError{"Die Gateway-Antwort konnte nicht gelesen werden."}
	}
	if len(raw) > maxBody {
		return nil, &userError{"Die Modellantwort überschreitet 16 MiB."}
	}
	return decodeRows(raw, c.Flavor)
}

func decodeRows(raw []byte, flavor Flavor) ([]Row, error) {
	bad := &userError{"Ungültige Modellantwort; erwartet wird ein JSON-Objekt mit data-Liste."}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var payload map[string]any
	if err := dec.Decode(&payload); err != nil || payload == nil {
		return nil, bad
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, bad
	}
	list, ok := payload["data"].([]any)
	if !ok {
		return nil, bad
	}
	if more, _ := payload["has_more"].(bool); more && flavor == FlavorAnthropic {
		return nil, &userError{"Die Modellantwort ist paginiert/unvollständig; Abbruch."}
	}
	rows := make([]Row, 0, len(list))
	for _, item := range list {
		row, ok := item.(map[string]any)
		if !ok {
			return nil, bad
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// Int returns row[key] when it is a JSON integer literal greater than zero.
func Int(row Row, key string) (int64, bool) {
	n, ok := row[key].(json.Number)
	if !ok || strings.ContainsAny(n.String(), ".eE") {
		return 0, false
	}
	v, err := n.Int64()
	if err != nil || v <= 0 {
		return 0, false
	}
	return v, true
}

// Bool returns row[key] and whether it is a real JSON boolean.
func Bool(row Row, key string) (value, present bool) {
	value, present = row[key].(bool)
	return value, present
}
