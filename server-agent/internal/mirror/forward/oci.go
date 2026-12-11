// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package forward

import (
	"net"
	"net/http"
	"net/netip"
	"op-ai-server-agent/internal/mirror/clientcfg"
	"op-ai-server-agent/internal/sample"
	"op-ai-server-agent/internal/transfer"
	"strconv"
	"strings"
)

// typeOCI is the oci source type.
const typeOCI = "oci"

// ociPathPrefix is the root of the registry API every OCI listener serves.
const ociPathPrefix = "/v2"

// ociWant is the port one oci source of the document asks for: the base plus
// its offset. Valid is false when the port is outside 1024..65535, equals
// the main port or is already taken by an earlier source of the document.
type ociWant struct {
	Name  string
	Port  int
	Valid bool
}

// ociBound is one source's bound listeners (loopback, and the bridge with
// container access).
type ociBound struct {
	port   int
	lo, br *boundListener
	// brAddr is the bridge address last wanted ("" without container
	// access or a bridge), so a failed bridge bind shows on the status row.
	brAddr string
}

// ociWanted lists the oci sources with a port offset (first of a name only,
// valid names only, document order) with the port each gets.
func ociWanted(sources []transfer.MirrorRouteSource, base, mainPort int) []ociWant {
	var out []ociWant
	seen := map[string]bool{}
	taken := map[int]bool{}
	for _, s := range sources {
		if !clientcfg.ValidSourceName(s.Name) || seen[s.Name] {
			continue
		}
		seen[s.Name] = true
		if s.Type != typeOCI || s.PortOffset == nil || *s.PortOffset < 0 {
			continue
		}
		w := ociWant{Name: s.Name}
		if *s.PortOffset <= 65535 {
			w.Port = base + *s.PortOffset
		}
		w.Valid = w.Port >= 1024 && w.Port <= 65535 && w.Port != mainPort && !taken[w.Port]
		if w.Valid {
			taken[w.Port] = true
		}
		out = append(out, w)
	}
	return out
}

// ociPort is the OCI port of one source.
type ociPort struct {
	Name string
	Port int
}

// ociPortsConfiguredLocked is the OCI ports the current document asks for
// by the static rule: sources whose port is within 1024..65535, differs
// from the main port and from an earlier source's. The bind state is
// ignored -- a port in use stays in the list -- because this is the set the
// portal's mirror-setup command names (the gateway applies the same rule),
// which the setup status compares; a port that cannot be bound shows on
// the source's status row instead (overlayOCIStatusLocked). Called with
// c.mu held.
func (c *Client) ociPortsConfiguredLocked() []ociPort {
	var out []ociPort
	for _, w := range c.ociWant {
		if w.Valid {
			out = append(out, ociPort{Name: w.Name, Port: w.Port})
		}
	}
	return out
}

// ociBindFailedLocked reports whether w's port could not be bound on the
// last attempt: on loopback, or on the bridge address when container access
// wants it there (containers could not reach the source otherwise).
func (c *Client) ociBindFailedLocked(w ociWant) bool {
	if c.bindFailed[net.JoinHostPort("127.0.0.1", strconv.Itoa(w.Port))] {
		return true
	}
	b := c.oci[w.Name]
	return b != nil && b.port == w.Port && b.brAddr != "" && c.bindFailed[b.brAddr]
}

// overlayOCIStatusLocked adds each oci source's port to its status row: Port
// when usable, else state down with Code mirror.port_unavailable.
func (c *Client) overlayOCIStatusLocked(rows []sample.MirrorSourceStatus) []sample.MirrorSourceStatus {
	if len(c.ociWant) == 0 {
		return rows
	}
	want := map[string]ociWant{}
	for _, w := range c.ociWant {
		want[w.Name] = w
	}
	for i := range rows {
		w, ok := want[rows[i].Name]
		if !ok {
			continue
		}
		if !w.Valid || c.ociBindFailedLocked(w) {
			rows[i].State, rows[i].Code = stateDown, codePortUnavailable
			continue
		}
		rows[i].Port = w.Port
	}
	return rows
}

// reconcileOCILocked brings the per-source listeners to the wanted state:
// with listen set, every valid ociWant on loopback and, when bridge is
// valid, on the bridge address; everything else is closed (a source that
// left the document, a changed port).
func (c *Client) reconcileOCILocked(listen bool, bridge netip.Prefix) {
	wanted := c.wantedOCI(listen)
	c.closeGoneOCILocked(wanted)
	c.closeMovedOCILocked(wanted)
	for name, w := range wanted {
		b := c.oci[name]
		if b == nil {
			b = &ociBound{port: w.Port}
			if c.oci == nil {
				c.oci = map[string]*ociBound{}
			}
			c.oci[name] = b
		}
		c.ensureOCILocked(b, name, bridge)
	}
}

// wantedOCI is the valid ociWant set by source name; empty unless listen.
func (c *Client) wantedOCI(listen bool) map[string]ociWant {
	wanted := map[string]ociWant{}
	if !listen {
		return wanted
	}
	for _, w := range c.ociWant {
		if w.Valid {
			wanted[w.Name] = w
		}
	}
	return wanted
}

// closeGoneOCILocked closes and forgets every source that is no longer wanted.
func (c *Client) closeGoneOCILocked(wanted map[string]ociWant) {
	for name, b := range c.oci {
		if _, ok := wanted[name]; !ok {
			b.closeAll()
			c.forgetBindFailedLocked(b.port)
			delete(c.oci, name)
		}
	}
}

// closeMovedOCILocked closes every listener whose port moved, before any is
// bound, so two sources that swap ports both bind in this pass (the map's
// order is random) instead of one waiting for the next tick.
func (c *Client) closeMovedOCILocked(wanted map[string]ociWant) {
	for name, w := range wanted {
		if b := c.oci[name]; b != nil && b.port != w.Port {
			b.closeAll()
			b.lo, b.br = nil, nil
			c.forgetBindFailedLocked(b.port)
			b.port = w.Port
		}
	}
}

// ensureOCILocked binds (or keeps, or rebinds after a port change) b's
// listeners.
func (c *Client) ensureOCILocked(b *ociBound, name string, bridge netip.Prefix) {
	port := strconv.Itoa(b.port)
	h := c.fwd.ociHandler(name)
	b.lo = c.ensureLocked(b.lo, net.JoinHostPort("127.0.0.1", port), netip.AddrFrom4([4]byte{127, 0, 0, 1}), nil, h)
	var wantBr string
	if bridge.IsValid() {
		wantBr = net.JoinHostPort(bridge.Addr().String(), port)
	}
	b.brAddr = wantBr
	b.br = c.ensureLocked(b.br, wantBr, bridge.Addr(), c.bridgePeerAllowed(bridge), h)
}

// forgetBindFailedLocked clears the failed-bind marks of an OCI port that is
// closed or moved, so the same port failing again later warns again. A zero
// port (never bound) is a no-op.
func (c *Client) forgetBindFailedLocked(port int) {
	if port == 0 {
		return
	}
	suffix := ":" + strconv.Itoa(port)
	for addr := range c.bindFailed {
		if strings.HasSuffix(addr, suffix) {
			delete(c.bindFailed, addr)
		}
	}
}

func (b *ociBound) closeAll() {
	if b.lo != nil {
		b.lo.close()
	}
	if b.br != nil {
		b.br.close()
	}
}

// dropOCIListenerLocked forgets a listener that stopped on its own, so the
// next tick binds it again.
func (c *Client) dropOCIListenerLocked(l *boundListener) {
	for _, b := range c.oci {
		if b.lo == l {
			b.lo = nil
		}
		if b.br == l {
			b.br = nil
		}
	}
}

// ociHandler serves one oci source at the root /v2/ of its own port.
func (f *forwarder) ociHandler(name string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.serveOCI(w, r, name)
	})
}

// serveOCI forwards GET and HEAD /v2[/...] to source name's endpoints with
// the same failover, headers and bookkeeping as the main port.
func (f *forwarder) serveOCI(w http.ResponseWriter, r *http.Request, name string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, http.StatusMethodNotAllowed, codeMethodNotAllowed)
		return
	}
	if !localHost(r.Host) {
		writeError(w, http.StatusMisdirectedRequest, codeBadRequest)
		return
	}
	t := f.table.Load()
	eps, routed := t.sources[name]
	if !routed || !ociPath(r.URL.Path) {
		writeError(w, http.StatusNotFound, codeSourceUnknown)
		return
	}
	rest := strings.TrimPrefix(r.URL.EscapedPath(), "/")
	base, err := upstreamRequest(r, t.key, name, rest)
	if err != nil {
		writeError(w, http.StatusBadRequest, codeBadRequest)
		return
	}
	f.forward(w, r, base, t.key, name, eps)
}

// ociPath reports whether p is /v2 or below it with no "." or ".." segment
// and no empty one but the last (the storage's router would clean those
// into another route).
func ociPath(p string) bool {
	if p != ociPathPrefix && !strings.HasPrefix(p, ociPathPrefix+"/") {
		return false
	}
	segs := strings.Split(p[1:], "/")
	for i, seg := range segs {
		if seg == "." || seg == ".." || (seg == "" && i < len(segs)-1) {
			return false
		}
	}
	return true
}
