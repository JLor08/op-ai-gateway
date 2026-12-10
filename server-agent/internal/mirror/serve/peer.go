// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package serve

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/transfer"
	"strconv"
	"sync"
	"time"
)

// Peer request timeouts (the forwarder's).
const (
	peerDialTimeout   = 5 * time.Second
	peerHeaderTimeout = 120 * time.Second
)

// peerClients makes requests to other mirror servers' storage listeners:
// TLS verified against the endpoint's certificate name (Options.PeerTLS),
// never through an environment proxy, redirects relayed rather than
// followed. One client per certificate name.
type peerClients struct {
	tlsFor func(serverName string) *tls.Config

	mu      sync.Mutex
	clients map[string]*http.Client
}

func newPeerClients(tlsFor func(string) *tls.Config) *peerClients {
	return &peerClients{tlsFor: tlsFor, clients: map[string]*http.Client{}}
}

// client returns the client for ep.
func (p *peerClients) client(ep transfer.MirrorEndpoint) *http.Client {
	key := ""
	if ep.TLS {
		key = "tls:" + serverName(ep)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if c := p.clients[key]; c != nil {
		return c
	}
	tr := &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: peerDialTimeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: peerHeaderTimeout,
		DisableCompression:    true,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       90 * time.Second,
	}
	if ep.TLS {
		var cfg *tls.Config
		if p.tlsFor != nil {
			cfg = p.tlsFor(serverName(ep))
		}
		if cfg == nil {
			cfg = &tls.Config{MinVersion: tls.VersionTLS12}
		} else {
			cfg = cfg.Clone()
		}
		if cfg.ServerName == "" {
			cfg.ServerName = serverName(ep)
		}
		if cfg.MinVersion < tls.VersionTLS12 {
			cfg.MinVersion = tls.VersionTLS12
		}
		tr.TLSClientConfig = cfg
	}
	c := &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	p.clients[key] = c
	return c
}

func serverName(ep transfer.MirrorEndpoint) string {
	if ep.ServerName != "" {
		return ep.ServerName
	}
	return ep.Host
}

// errNoPeerKey: the document carries no peer key, so no peer is asked.
var errNoPeerKey = errors.New("mirror serve: no peer key")

// do sends method to ep's listener at escapedPath (below the host, already
// escaped) with the peer key and the prefill origin. h is copied first.
// Without a peer key nothing is sent.
func (p *peerClients) do(ctx context.Context, ep transfer.MirrorEndpoint, method, escapedPath, rawQuery string, h http.Header, peerKey string) (*http.Response, error) {
	if peerKey == "" {
		return nil, errNoPeerKey
	}
	scheme := "http"
	if ep.TLS {
		scheme = "https"
	}
	u := scheme + "://" + net.JoinHostPort(ep.Host, strconv.Itoa(ep.Port)) + escapedPath
	if rawQuery != "" {
		u += "?" + rawQuery
	}
	req, err := http.NewRequestWithContext(ctx, method, u, http.NoBody)
	if err != nil {
		return nil, err
	}
	for k, v := range h {
		req.Header[k] = v
	}
	req.Header.Set("Authorization", "Bearer "+peerKey)
	req.Header.Set(mirror.HeaderOrigin, mirror.PrefillOrigin)
	resp, err := p.client(ep).Do(req)
	if err != nil {
		// A *url.Error repeats the URL; keep the cause only.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, err
	}
	return resp, nil
}

func (p *peerClients) closeIdle() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.clients {
		c.CloseIdleConnections()
	}
}

// mirrorPath is the escaped listener path of key (a path below /<source>/,
// without a query: a "?" in key is escaped as part of the path, so callers
// split a query off first and pass it to do as rawQuery).
func mirrorPath(source, key string) string {
	return (&url.URL{Path: listenerPrefix + source + "/" + key}).EscapedPath()
}
