// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package forward

import (
	"io"
	"net"
	"net/http"
	"op-ai-server-agent/internal/sample"
	"op-ai-server-agent/internal/transfer"
	"strconv"
	"strings"
	"testing"
)

// freePortPair is two consecutive free loopback ports (base and base+1),
// reserved for t like freePort's.
func freePortPair(t *testing.T) int { return reservePorts(t, 2) }

func intp(n int) *int { return &n }

// ociSection routes dockerhub (offset 0) and ghcr (offset 1) to ep.
func ociSection(ep transfer.MirrorEndpoint) *transfer.MirrorClientSection {
	eps := []transfer.MirrorEndpoint{ep}
	return &transfer.MirrorClientSection{ReadKey: testKey, Sources: []transfer.MirrorRouteSource{
		{Name: "dockerhub", Type: "oci", Primary: true, Endpoints: eps, PortOffset: intp(0)},
		{Name: "ghcr", Type: "oci", Endpoints: eps, PortOffset: intp(1)},
	}}
}

func startOCIClient(t *testing.T, o Options, sec *transfer.MirrorClientSection) *Client {
	t.Helper()
	c := newTestClient(t, o)
	c.Apply(docWith(sec))
	startClient(t, c)
	return c
}

func getURL(t *testing.T, method, url, host string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, url, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	if host != "" {
		req.Host = host
	}
	req.Header.Set("Accept", "application/vnd.oci.image.index.v1+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func ociRow(caps *sample.MirrorClientCaps, name string) sample.MirrorSourceStatus {
	for _, r := range caps.Sources {
		if r.Name == name {
			return r
		}
	}
	return sample.MirrorSourceStatus{}
}

func TestOCIPortRoutesV2(t *testing.T) {
	st := newStorage(t, ok("{}"))
	mainPort := freePort(t)
	base := freePortPair(t)
	c := startOCIClient(t, Options{Port: mainPort, OCIBasePort: base}, ociSection(st.endpoint(t, "s1")))

	resp := getURL(t, http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(base+1)+"/v2/library/ubuntu/manifests/24.04", "")
	if _, err := io.ReadAll(resp.Body); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, %v", resp.StatusCode, err)
	}
	last := st.lastRequest()
	if last.URL.Path != "/v1/mirror/ghcr/v2/library/ubuntu/manifests/24.04" {
		t.Fatalf("storage path = %q", last.URL.Path)
	}
	if last.Header.Get("Authorization") != "Bearer "+testKey || last.Header.Get("Accept") != "application/vnd.oci.image.index.v1+json" {
		t.Fatalf("headers = %v", last.Header)
	}
	getURL(t, http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(base)+"/v2/", "")
	if p := st.lastRequest().URL.Path; p != "/v1/mirror/dockerhub/v2/" {
		t.Fatalf("storage path = %q", p)
	}
	// The source stays routed on the main port too.
	getURL(t, http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(c.o.Port)+"/ghcr/v2/", "")
	if p := st.lastRequest().URL.Path; p != "/v1/mirror/ghcr/v2/" {
		t.Fatalf("main port path = %q", p)
	}
	caps := c.Caps()
	if r := ociRow(caps, "ghcr"); r.Port != base+1 || r.State != stateOK || r.Code != "" {
		t.Fatalf("ghcr row = %+v", r)
	}
}

func TestOCIPortRefusals(t *testing.T) {
	st := newStorage(t, ok("{}"))
	mainPort := freePort(t)
	base := freePortPair(t)
	startOCIClient(t, Options{Port: mainPort, OCIBasePort: base}, ociSection(st.endpoint(t, "s1")))
	root := "http://127.0.0.1:" + strconv.Itoa(base)
	before := st.hits.Load()
	for _, tc := range []struct {
		method, path, host string
		want               int
	}{
		{http.MethodPost, "/v2/", "", http.StatusMethodNotAllowed},
		{http.MethodGet, "/v2/", "evil.example", http.StatusMisdirectedRequest},
		{http.MethodGet, "/other", "", http.StatusNotFound},
		{http.MethodGet, "/v2/../x", "", http.StatusNotFound},
		{http.MethodGet, "/v20/x", "", http.StatusNotFound},
	} {
		if got := getURL(t, tc.method, root+tc.path, tc.host).StatusCode; got != tc.want {
			t.Errorf("%s %s host %q: %d, want %d", tc.method, tc.path, tc.host, got, tc.want)
		}
	}
	if st.hits.Load() != before {
		t.Error("a refused request reached the storage")
	}
}

func TestOCIPortCollision(t *testing.T) {
	st := newStorage(t, ok("{}"))
	mainPort := freePort(t)
	sec := &transfer.MirrorClientSection{ReadKey: testKey, Sources: []transfer.MirrorRouteSource{
		{Name: "dockerhub", Type: "oci", Endpoints: []transfer.MirrorEndpoint{st.endpoint(t, "s1")}, PortOffset: intp(0)},
	}}
	// The offset lands on the client's own port: no listener at all.
	c := startOCIClient(t, Options{Port: mainPort, OCIBasePort: mainPort}, sec)
	row := ociRow(c.Caps(), "dockerhub")
	if row.State != stateDown || row.Code != codePortUnavailable || row.Port != 0 {
		t.Fatalf("collision row = %+v", row)
	}
	// Out of range.
	c = startOCIClient(t, Options{Port: freePort(t), OCIBasePort: 80}, sec)
	if row := ociRow(c.Caps(), "dockerhub"); row.State != stateDown || row.Code != codePortUnavailable {
		t.Fatalf("range row = %+v", row)
	}

	// A port somebody else holds: down until it is freed and a tick binds.
	base := freePort(t)
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(base)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	c = startOCIClient(t, Options{Port: freePort(t), OCIBasePort: base}, sec)
	if row := ociRow(c.Caps(), "dockerhub"); row.State != stateDown || row.Code != codePortUnavailable || row.Port != 0 {
		t.Fatalf("in-use row = %+v", row)
	}
	// The configured set (what the setup status compares) ignores the bind
	// state.
	c.mu.Lock()
	if got := c.ociPortsConfiguredLocked(); len(got) != 1 || got[0] != (ociPort{Name: "dockerhub", Port: base}) {
		t.Errorf("configured ports = %v, want dockerhub despite the failed bind", got)
	}
	c.mu.Unlock()
	_ = ln.Close()
	c.retryBinds()
	row = ociRow(c.Caps(), "dockerhub")
	if row.State != stateOK || row.Code != "" || row.Port != base {
		t.Fatalf("recovered row = %+v", row)
	}
}

func TestOCIListenerFollowsDocument(t *testing.T) {
	st := newStorage(t, ok("{}"))
	mainPort := freePort(t)
	base := freePortPair(t)
	eps := []transfer.MirrorEndpoint{st.endpoint(t, "s1")}
	section := func(off int) *transfer.MirrorClientSection {
		return &transfer.MirrorClientSection{ReadKey: testKey, Sources: []transfer.MirrorRouteSource{
			{Name: "dockerhub", Type: "oci", Endpoints: eps, PortOffset: intp(off)},
		}}
	}
	addr := func(off int) string { return "127.0.0.1:" + strconv.Itoa(base+off) }
	c := startOCIClient(t, Options{Port: mainPort, OCIBasePort: base}, section(0))
	if !reachable(addr(0)) {
		t.Fatal("offset 0 not listening")
	}
	c.Apply(docWith(section(1)))
	if reachable(addr(0)) || !reachable(addr(1)) {
		t.Fatalf("after offset 1: old %v, new %v", reachable(addr(0)), reachable(addr(1)))
	}
	c.Apply(docWith(&transfer.MirrorClientSection{ReadKey: testKey}))
	if reachable(addr(1)) {
		t.Fatal("port still listening after the source left")
	}
	c.Apply(docWith(section(0)))
	if !reachable(addr(0)) {
		t.Fatal("source back: not listening")
	}
	c.Apply(transfer.Document{ETag: "e2"})
	if reachable(addr(0)) {
		t.Fatal("port still listening without a mirror section")
	}
}

func TestOCIWithoutOffsetMainPortOnly(t *testing.T) {
	st := newStorage(t, ok("{}"))
	mainPort := freePort(t)
	base := freePortPair(t)
	sec := &transfer.MirrorClientSection{ReadKey: testKey, Sources: []transfer.MirrorRouteSource{
		{Name: "dockerhub", Type: "oci", Endpoints: []transfer.MirrorEndpoint{st.endpoint(t, "s1")}},
	}}
	c := startOCIClient(t, Options{Port: mainPort, OCIBasePort: base}, sec)
	if reachable("127.0.0.1:" + strconv.Itoa(base)) {
		t.Fatal("an extra listener without an offset")
	}
	if r := ociRow(c.Caps(), "dockerhub"); r.Port != 0 || r.Code != "" || r.State != stateOK {
		t.Fatalf("row = %+v", r)
	}
	resp := getURL(t, http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(mainPort)+"/dockerhub/v2/", "")
	if resp.StatusCode != http.StatusOK || st.lastRequest().URL.Path != "/v1/mirror/dockerhub/v2/" {
		t.Fatalf("main port: %d %q", resp.StatusCode, st.lastRequest().URL.Path)
	}
	if !strings.HasPrefix(st.lastRequest().Header.Get("Authorization"), "Bearer ") {
		t.Fatal("no read key")
	}
}

func TestOCIBindFailedForgottenWhenPortLeaves(t *testing.T) {
	mainPort := freePort(t)
	base := freePortPair(t)
	sec := func(off int) *transfer.MirrorClientSection {
		return &transfer.MirrorClientSection{ReadKey: testKey, Sources: []transfer.MirrorRouteSource{
			{Name: "dockerhub", Type: "oci", PortOffset: intp(off)},
		}}
	}
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(base)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	c := startOCIClient(t, Options{Port: mainPort, OCIBasePort: base}, sec(0))
	c.mu.Lock()
	failed := len(c.bindFailed)
	c.mu.Unlock()
	if failed != 1 {
		t.Fatalf("bindFailed = %d, want 1", failed)
	}
	c.Apply(docWith(sec(1)))
	c.mu.Lock()
	failed = len(c.bindFailed)
	c.mu.Unlock()
	if failed != 0 {
		t.Fatalf("bindFailed after the port moved = %d, want 0", failed)
	}
}

// TestOCIPortSwapBindsAtOnce: two sources that swap ports both listen on
// their new port after the one Apply, without waiting for a bind tick, and
// the rows tell the truth (a failed bind's mark was once cleared by the
// other source leaving that port, so a row read ok without a listener).
func TestOCIPortSwapBindsAtOnce(t *testing.T) {
	st := newStorage(t, ok("{}"))
	base := freePortPair(t)
	eps := []transfer.MirrorEndpoint{st.endpoint(t, "s1")}
	sec := func(a, b int) *transfer.MirrorClientSection {
		return &transfer.MirrorClientSection{ReadKey: testKey, Sources: []transfer.MirrorRouteSource{
			{Name: "dockerhub", Type: "oci", Endpoints: eps, PortOffset: intp(a)},
			{Name: "ghcr", Type: "oci", Endpoints: eps, PortOffset: intp(b)},
		}}
	}
	c := startOCIClient(t, Options{Port: freePort(t), OCIBasePort: base}, sec(0, 1))
	listening := func(what string) {
		t.Helper()
		for _, p := range []int{base, base + 1} {
			if !reachable("127.0.0.1:" + strconv.Itoa(p)) {
				t.Fatalf("%s: port %d not listening", what, p)
			}
		}
	}
	for range 3 { // the map order is random: swap a few times
		c.Apply(docWith(sec(1, 0)))
		if hub, gh := ociRow(c.Caps(), "dockerhub"), ociRow(c.Caps(), "ghcr"); hub.Port != base+1 || gh.Port != base || hub.Code != "" || gh.Code != "" {
			t.Fatalf("after the swap: dockerhub %+v, ghcr %+v", hub, gh)
		}
		listening("after the swap")
		c.Apply(docWith(sec(0, 1)))
		if hub, gh := ociRow(c.Caps(), "dockerhub"), ociRow(c.Caps(), "ghcr"); hub.Port != base || gh.Port != base+1 || hub.Code != "" || gh.Code != "" {
			t.Fatalf("after the swap back: dockerhub %+v, ghcr %+v", hub, gh)
		}
		listening("after the swap back")
	}
	c.mu.Lock()
	failed := len(c.bindFailed)
	c.mu.Unlock()
	if failed != 0 {
		t.Fatalf("bindFailed = %d after the swaps, want 0", failed)
	}
}

func TestOCIDuplicatePortSecondUnavailable(t *testing.T) {
	got := ociWanted([]transfer.MirrorRouteSource{
		{Name: "a", Type: "oci", PortOffset: intp(2)},
		{Name: "b", Type: "oci", PortOffset: intp(2)},
		{Name: "c", Type: "pypi", PortOffset: intp(3)},
		{Name: "d", Type: "oci", PortOffset: intp(-1)},
		{Name: "e", Type: "oci"},
	}, 7481, 7480)
	if len(got) != 2 || !got[0].Valid || got[1].Valid || got[0].Port != 7483 {
		t.Fatalf("ociWanted = %+v", got)
	}
}
