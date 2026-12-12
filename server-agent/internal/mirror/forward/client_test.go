// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package forward

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"op-ai-server-agent/internal/mirror/clientcfg"
	"op-ai-server-agent/internal/sample"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// testSection routes pypi (primary) and pytorch-cu128 to ep, plus a source
// with an invalid name the client must skip.
func testSection(ep transfer.MirrorEndpoint) *transfer.MirrorClientSection {
	eps := []transfer.MirrorEndpoint{ep}
	return &transfer.MirrorClientSection{ReadKey: testKey, Sources: []transfer.MirrorRouteSource{
		{Name: "pytorch-cu128", Type: "pypi", Endpoints: eps},
		{Name: "pypi", Type: "pypi", Primary: true, Endpoints: eps},
		{Name: "Bad Name", Type: "pypi", Endpoints: eps},
	}}
}

// testProfile is the profile testSection gives on port.
func testProfile(port int) clientcfg.Profile {
	return clientcfg.Profile{Host: "127.0.0.1", Port: port, PyPI: []clientcfg.PySource{
		{Name: "pytorch-cu128"}, {Name: "pypi", Primary: true},
	}}
}

func docWith(sec *transfer.MirrorClientSection) transfer.Document {
	return transfer.Document{ETag: "e", Mirror: sec}
}

// Test ports come from below every system's ephemeral port range (Linux
// starts at 32768, macOS and Windows at 49152), so the kernel never hands
// one to a listener on port 0 or to an outgoing connection, and they are
// reserved per process (testPorts). That avoids the collisions ports picked
// from the ephemeral range had: under a full "go test ./..." other
// processes' port-0 listeners took a port between the check and the bind
// (and after a listener closed it), so a test reached a stranger's
// listener. It does not guard against a process that binds fixed ports in
// this range, such as a concurrent run of these same tests elsewhere.
const (
	testPortLow  = 20000
	testPortHigh = 32000
)

// testPorts are the ports handed out to running tests of this process.
var testPorts = struct {
	sync.Mutex
	taken map[int]bool
}{taken: map[int]bool{}}

// freePort is a loopback port nothing listens on, reserved for t.
func freePort(t *testing.T) int { return reservePorts(t, 1) }

// reservePorts returns the first of n consecutive free loopback ports of
// the test range, none handed out to another running test; they are
// released when t ends.
func reservePorts(t *testing.T, n int) int {
	t.Helper()
	testPorts.Lock()
	defer testPorts.Unlock()
	span := testPortHigh - testPortLow - n
	start := rand.IntN(span)
	for i := range span {
		p := testPortLow + (start+i)%span
		if !portsFree(p, n) {
			continue
		}
		for k := range n {
			testPorts.taken[p+k] = true
		}
		t.Cleanup(func() {
			testPorts.Lock()
			defer testPorts.Unlock()
			for k := range n {
				delete(testPorts.taken, p+k)
			}
		})
		return p
	}
	t.Fatalf("no %d consecutive free test ports", n)
	return 0
}

// portsFree reports whether ports p..p+n-1 are neither reserved nor bound.
// Called with testPorts held.
func portsFree(p, n int) bool {
	for k := range n {
		if testPorts.taken[p+k] {
			return false
		}
		ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(p+k)))
		if err != nil {
			return false
		}
		_ = ln.Close()
	}
	return true
}

func newTestClient(t *testing.T, o Options) *Client {
	t.Helper()
	if o.Home == "" {
		o.Home = t.TempDir()
	}
	if o.SetupStatePath == "" {
		o.SetupStatePath = filepath.Join(t.TempDir(), "state.json")
	}
	if o.Bridge == nil {
		o.Bridge = func() (netip.Prefix, bool) { return netip.Prefix{}, false }
	}
	if o.BridgePeers == nil {
		o.BridgePeers = func() []netip.Prefix { return nil }
	}
	if o.Executable == "" {
		o.Executable = "/opt/op/op-ai-server-agent"
	}
	c := New(o)
	t.Cleanup(c.close)
	return c
}

func startClient(t *testing.T, c *Client) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	c.Start(ctx)
}

func configRow(caps *sample.MirrorClientCaps, target string) sample.MirrorConfigStatus {
	for _, r := range caps.Config {
		if r.Target == target {
			return r
		}
	}
	return sample.MirrorConfigStatus{}
}

func setupRow(caps *sample.MirrorClientCaps, target string) sample.MirrorSetupStatus {
	for _, r := range caps.Setup {
		if r.Target == target {
			return r
		}
	}
	return sample.MirrorSetupStatus{}
}

func reachable(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func TestClientApplyWritesConfigAndEnv(t *testing.T) {
	st := newStorage(t, ok("index"))
	port := freePort(t)
	home := t.TempDir()
	c := newTestClient(t, Options{Port: port, Home: home})
	if c.Env() != nil {
		t.Fatalf("Env before Apply = %v, want nil", c.Env())
	}
	c.Apply(docWith(testSection(st.endpoint(t, "s1"))))

	want := clientcfg.Env(testProfile(port))
	if got := c.Env(); !slices.Equal(got, want) {
		t.Fatalf("Env =\n%v\nwant\n%v", got, want)
	}
	if got := c.EnvFor(TargetNative); !slices.Equal(got, want) {
		t.Fatalf("EnvFor(native) = %v", got)
	}
	pip, err := os.ReadFile(filepath.Join(home, ".config", "pip", "pip.conf"))
	if err != nil || string(pip) != string(clientcfg.PipConf(testProfile(port))) {
		t.Fatalf("pip.conf = %q, %v", pip, err)
	}
	uv, err := os.ReadFile(filepath.Join(home, ".config", "uv", "uv.toml"))
	if err != nil || string(uv) != string(clientcfg.UVToml(testProfile(port))) {
		t.Fatalf("uv.toml = %q, %v", uv, err)
	}
	caps := c.Caps()
	if row := configRow(caps, TargetNative); row.State != configCurrent || len(row.Files) != 2 ||
		row.Files[0] != (sample.MirrorConfigFile{Name: "pip.conf", State: "written"}) ||
		row.Files[1] != (sample.MirrorConfigFile{Name: "uv.toml", State: "written"}) {
		t.Fatalf("native config row = %+v", row)
	}
	if !caps.KeyHeld || caps.Port != port {
		t.Fatalf("caps = %+v", caps)
	}
	var names []string
	for _, s := range caps.Sources {
		names = append(names, s.Name)
	}
	if !slices.Equal(names, []string{"pytorch-cu128", "pypi"}) {
		t.Fatalf("caps sources = %v, want the valid names only", names)
	}
	b, _ := json.Marshal(caps)
	if strings.Contains(string(b), testKey) {
		t.Fatal("caps carry the read key")
	}

	// A file the user owns is left alone and reported.
	user := "[global]\nindex-url = https://example.invalid/simple/\n"
	if err := os.WriteFile(filepath.Join(home, ".config", "pip", "pip.conf"), []byte(user), 0o644); err != nil {
		t.Fatal(err)
	}
	c.Apply(docWith(testSection(st.endpoint(t, "s1"))))
	if row := configRow(c.Caps(), TargetNative); row.State != configUserOwned {
		t.Fatalf("native config row = %+v, want user_owned", row)
	}
	if got, _ := os.ReadFile(filepath.Join(home, ".config", "pip", "pip.conf")); string(got) != user {
		t.Fatal("the user's pip.conf was changed")
	}
}

func TestClientServesThroughTheLoopbackListener(t *testing.T) {
	st := newStorage(t, ok("index"))
	port := freePort(t)
	c := newTestClient(t, Options{Port: port})
	c.Apply(docWith(testSection(st.endpoint(t, "s1"))))
	startClient(t, c)
	if !c.Caps().Listening {
		t.Fatal("not listening after Start")
	}
	resp, body := get(t, http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(port)+"/pypi/simple/", nil)
	if resp.StatusCode != http.StatusOK || body != "index" {
		t.Fatalf("status %d body %q", resp.StatusCode, body)
	}
	if got := st.lastRequest().Header.Get("Authorization"); got != "Bearer "+testKey {
		t.Fatalf("upstream Authorization = %q", got)
	}
}

func TestClientNilSectionStops(t *testing.T) {
	st := newStorage(t, ok("index"))
	port := freePort(t)
	home := t.TempDir()
	c := newTestClient(t, Options{Port: port, Home: home})
	c.Apply(docWith(testSection(st.endpoint(t, "s1"))))
	startClient(t, c)
	addr := "127.0.0.1:" + strconv.Itoa(port)
	if !reachable(addr) {
		t.Fatal("forwarder not listening")
	}

	c.Apply(docWith(nil))
	if reachable(addr) {
		t.Fatal("forwarder still listening after a nil section")
	}
	if c.Env() != nil {
		t.Fatalf("Env = %v, want nil", c.Env())
	}
	for _, p := range []string{filepath.Join(home, ".config", "pip", "pip.conf"), filepath.Join(home, ".config", "uv", "uv.toml")} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("%s still there: %v", filepath.Base(p), err)
		}
	}
	caps := c.Caps()
	if caps.Listening || caps.KeyHeld || len(caps.Sources) != 0 {
		t.Fatalf("caps after stop = %+v", caps)
	}
	if row := configRow(caps, TargetNative); row.State != configCurrent || row.Files[0].State != "removed" {
		t.Fatalf("native config row = %+v", row)
	}
	// A retry tick does not bring the listener back while inactive.
	c.retryBinds()
	if reachable(addr) {
		t.Fatal("a retry bound the listener while inactive")
	}
}

func TestClientBindFailureRetries(t *testing.T) {
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := blocker.Addr().(*net.TCPAddr).Port
	st := newStorage(t, ok("index"))
	c := newTestClient(t, Options{Port: port})
	c.Apply(docWith(testSection(st.endpoint(t, "s1"))))
	startClient(t, c)
	if c.Caps().Listening {
		t.Fatal("Listening with the port taken")
	}
	_ = blocker.Close()
	c.retryBinds()
	if !c.Caps().Listening {
		t.Fatal("not listening after the retry")
	}
	if resp, body := get(t, http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(port)+"/pypi/simple/", nil); resp.StatusCode != http.StatusOK || body != "index" {
		t.Fatalf("status %d body %q", resp.StatusCode, body)
	}
}

func TestClientContainerBind(t *testing.T) {
	probe, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skip("no IPv6 loopback to stand in for docker0:", err)
	}
	_ = probe.Close()
	st := newStorage(t, ok("index"))
	port := freePort(t)
	bridge := netip.MustParsePrefix("::1/128")
	c := newTestClient(t, Options{Port: port, Bridge: func() (netip.Prefix, bool) { return bridge, true }})
	sec := testSection(st.endpoint(t, "s1"))
	sec.ContainerAccess = true
	c.Apply(docWith(sec))
	startClient(t, c)

	bridgeAddr := net.JoinHostPort("::1", strconv.Itoa(port))
	if !reachable("127.0.0.1:"+strconv.Itoa(port)) || !reachable(bridgeAddr) {
		t.Fatal("not listening on both addresses")
	}
	caps := c.Caps()
	if !caps.Listening || !caps.ContainerAccess || caps.BridgeAddr != "::1" {
		t.Fatalf("caps = %+v", caps)
	}
	// The container environment is the host's, with the bridge address.
	want := testProfile(port)
	want.Host = "::1"
	if !slices.Equal(caps.ContainerEnv, clientcfg.Env(want)) || !slices.Contains(caps.ContainerEnv, "UV_INDEX_STRATEGY=unsafe-best-match") {
		t.Fatalf("container env = %q, want %q", caps.ContainerEnv, clientcfg.Env(want))
	}
	if resp, body := get(t, http.MethodGet, "http://"+bridgeAddr+"/pypi/simple/", nil); resp.StatusCode != http.StatusOK || body != "index" {
		t.Fatalf("via the bridge: status %d body %q", resp.StatusCode, body)
	}

	// Container access off: the bridge listener closes, loopback stays.
	sec.ContainerAccess = false
	c.Apply(docWith(sec))
	if reachable(bridgeAddr) || !reachable("127.0.0.1:"+strconv.Itoa(port)) {
		t.Fatal("container access off did not close only the bridge listener")
	}
	if caps := c.Caps(); caps.ContainerAccess || caps.BridgeAddr != "" || caps.ContainerEnv != nil {
		t.Fatalf("caps = %+v", caps)
	}
}

// fakeHelper is a HelperCaller.
type fakeHelper struct {
	distro   string
	mu       sync.Mutex
	running  bool
	features []string
	featErr  error
	files    []clientcfg.FileStatus
	setup    json.RawMessage
	err      error
	headers  []mirrorConfigHeader
	asked    int // Features calls
}

func (h *fakeHelper) Distro() string     { return h.distro }
func (h *fakeHelper) HelperPath() string { return "/opt/op/op-ai-server-agent" }

func (h *fakeHelper) Running(context.Context) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.running
}

func (h *fakeHelper) Features(context.Context) ([]string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.asked++
	return h.features, h.featErr
}

func (h *fakeHelper) MirrorConfig(_ context.Context, header any) ([]clientcfg.FileStatus, json.RawMessage, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	hdr, ok := header.(mirrorConfigHeader)
	if !ok {
		return nil, nil, errors.New("unexpected header type")
	}
	h.headers = append(h.headers, hdr)
	return h.files, h.setup, h.err
}

func (h *fakeHelper) calls() (features int, configs []mirrorConfigHeader) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.asked, slices.Clone(h.headers)
}

var bothFeatures = []string{"mirror_env", "mirror_config"}

func writtenFiles() []clientcfg.FileStatus {
	return []clientcfg.FileStatus{{Name: "pip.conf", State: clientcfg.StateWritten}, {Name: "uv.toml", State: clientcfg.StateWritten}}
}

func TestClientWSLOnlyWhenRunning(t *testing.T) {
	st := newStorage(t, ok("index"))
	port := freePort(t)
	stopped := &fakeHelper{distro: "Stopped", features: bothFeatures}
	running := &fakeHelper{distro: "Ubuntu", running: true, features: bothFeatures, files: writtenFiles(), setup: json.RawMessage(`{"version":1,"port":` + strconv.Itoa(port) + `,"system_tools":true,"pypi":"pypi","pypi_extra":["pytorch-cu128"]}`)}
	c := newTestClient(t, Options{Port: port, WSL: []HelperCaller{stopped, running}})
	c.Apply(docWith(testSection(st.endpoint(t, "s1"))))

	if got := c.EnvFor("wsl:Ubuntu"); got != nil {
		t.Fatalf("EnvFor before any pass = %v, want nil", got)
	}
	caps := c.Caps()
	if row := configRow(caps, "wsl:Ubuntu"); row.State != configPending {
		t.Fatalf("Ubuntu config before the pass = %+v, want pending", row)
	}
	c.wslPass(context.Background())

	if n, cfgs := stopped.calls(); n != 0 || len(cfgs) != 0 {
		t.Fatalf("a stopped distro was addressed: %d features calls, %d configs", n, len(cfgs))
	}
	_, cfgs := running.calls()
	if len(cfgs) != 1 || cfgs[0].PipConf != string(clientcfg.PipConf(testProfile(port))) ||
		cfgs[0].UVToml != string(clientcfg.UVToml(testProfile(port))) || cfgs[0].Remove {
		t.Fatalf("Ubuntu got %+v, want the native file contents", cfgs)
	}
	caps = c.Caps()
	if row := configRow(caps, "wsl:Ubuntu"); row.State != configCurrent || len(row.Files) != 2 || row.Files[0].State != "written" {
		t.Fatalf("Ubuntu config = %+v", row)
	}
	if row := configRow(caps, "wsl:Stopped"); row.State != configPending {
		t.Fatalf("Stopped config = %+v, want pending", row)
	}
	if row := setupRow(caps, "wsl:Ubuntu"); row.State != setupCurrent || row.Port != port || !row.SystemTools || row.Binary != "/opt/op/op-ai-server-agent" {
		t.Fatalf("Ubuntu setup = %+v", row)
	}
	if row := setupRow(caps, "wsl:Stopped"); row.State != setupUnknown {
		t.Fatalf("Stopped setup = %+v, want unknown", row)
	}
	want := clientcfg.Env(testProfile(port))
	if got := c.EnvFor("wsl:Ubuntu"); !slices.Equal(got, want) {
		t.Fatalf("EnvFor(wsl:Ubuntu) = %v, want the native entries (127.0.0.1)", got)
	}
	if got := c.EnvFor("wsl:Stopped"); got != nil {
		t.Fatalf("EnvFor(wsl:Stopped) = %v, want nil", got)
	}
	if got := c.EnvFor("wsl:Other"); got != nil {
		t.Fatalf("EnvFor(an unknown distro) = %v, want nil", got)
	}

	// A partial failure: failed, with the file that succeeded.
	running.mu.Lock()
	running.files = []clientcfg.FileStatus{{Name: "pip.conf", State: clientcfg.StateUnchanged}}
	running.err = errors.New("copy.io_failed")
	running.mu.Unlock()
	c.wslPass(context.Background())
	if row := configRow(c.Caps(), "wsl:Ubuntu"); row.State != configFailed || len(row.Files) != 1 || row.Files[0] != (sample.MirrorConfigFile{Name: "pip.conf", State: "unchanged"}) {
		t.Fatalf("Ubuntu config after a partial failure = %+v", row)
	}

	// Inactive: one remove per distro, then nothing more; the env is gone.
	running.mu.Lock()
	running.files = []clientcfg.FileStatus{{Name: "pip.conf", State: clientcfg.StateRemoved}, {Name: "uv.toml", State: clientcfg.StateRemoved}}
	running.err = nil
	running.mu.Unlock()
	c.Apply(docWith(nil))
	if got := c.EnvFor("wsl:Ubuntu"); got != nil {
		t.Fatalf("EnvFor after a nil section = %v", got)
	}
	c.wslPass(context.Background())
	c.wslPass(context.Background())
	_, cfgs = running.calls()
	removes := 0
	for _, h := range cfgs {
		if h.Remove {
			removes++
			if h.PipConf != "" || h.UVToml != "" {
				t.Fatalf("a remove header with contents: %+v", h)
			}
		}
	}
	if removes != 1 {
		t.Fatalf("remove sent %d times, want once", removes)
	}
	if row := configRow(c.Caps(), "wsl:Ubuntu"); row.State != configCurrent {
		t.Fatalf("Ubuntu config after the remove = %+v", row)
	}
}

func TestClientWSLHelperOutdated(t *testing.T) {
	st := newStorage(t, ok("index"))
	port := freePort(t)
	old := &fakeHelper{distro: "Old", running: true}                                     // no features at all
	half := &fakeHelper{distro: "Half", running: true, features: []string{"mirror_env"}} // no mirror_config
	c := newTestClient(t, Options{Port: port, WSL: []HelperCaller{old, half}})
	c.Apply(docWith(testSection(st.endpoint(t, "s1"))))
	c.wslPass(context.Background())

	caps := c.Caps()
	for _, h := range []*fakeHelper{old, half} {
		if _, cfgs := h.calls(); len(cfgs) != 0 {
			t.Errorf("%s: mirror-config called on an outdated helper", h.distro)
		}
		if row := configRow(caps, "wsl:"+h.distro); row.State != configHelperOutdated {
			t.Errorf("%s config = %+v, want helper_outdated", h.distro, row)
		}
	}
	if got := c.EnvFor("wsl:Old"); got != nil {
		t.Errorf("EnvFor(wsl:Old) = %v, want nil without mirror_env", got)
	}
	// mirror_env alone gates the env (the helper takes the entries).
	if got := c.EnvFor("wsl:Half"); got == nil {
		t.Error("EnvFor(wsl:Half) = nil, want the entries: its helper lists mirror_env")
	}

	// A failing features call changes nothing.
	old.mu.Lock()
	old.featErr = errors.New("wsl.exe failed")
	old.features = bothFeatures
	old.mu.Unlock()
	c.wslPass(context.Background())
	if row := configRow(c.Caps(), "wsl:Old"); row.State != configHelperOutdated {
		t.Errorf("Old config after a failed features call = %+v", row)
	}
	// An updated helper is used on the next pass.
	old.mu.Lock()
	old.featErr = nil
	old.files = writtenFiles()
	old.mu.Unlock()
	c.wslPass(context.Background())
	if row := configRow(c.Caps(), "wsl:Old"); row.State != configCurrent {
		t.Errorf("Old config after the update = %+v", row)
	}
	if c.EnvFor("wsl:Old") == nil {
		t.Error("EnvFor(wsl:Old) = nil after the update")
	}
}

func TestClientSetupStatus(t *testing.T) {
	st := newStorage(t, ok("index"))
	port := freePort(t)
	statePath := filepath.Join(t.TempDir(), "state.json")
	c := newTestClient(t, Options{Port: port, SetupStatePath: statePath, Executable: "/usr/local/bin/op-ai-server-agent"})
	c.Apply(docWith(testSection(st.endpoint(t, "s1"))))

	if row := setupRow(c.Caps(), TargetNative); row.State != setupAbsent || row.Binary != "/usr/local/bin/op-ai-server-agent" {
		t.Fatalf("missing state: %+v, want absent", row)
	}
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(statePath, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	p := strconv.Itoa(port)
	write(`{"version":1,"port":` + p + `,"system_tools":true,"containers":false,"pypi":"pypi","pypi_extra":["pytorch-cu128"],"files":[],"at":"2026-12-10T12:00:00Z"}`)
	if row := setupRow(c.Caps(), TargetNative); row.State != setupCurrent || row.Port != port || !row.SystemTools || row.Containers {
		t.Fatalf("current state: %+v", row)
	}
	// A state a failed restore left behind (incomplete) is outdated even
	// though every recorded field still matches the document: the restore
	// already took parts of that setup away.
	write(`{"version":1,"port":` + p + `,"system_tools":true,"containers":false,"pypi":"pypi","pypi_extra":["pytorch-cu128"],"files":[],"incomplete":true,"at":"2026-12-10T12:00:00Z"}`)
	if row := setupRow(c.Caps(), TargetNative); row.State != setupOutdated || row.Port != port || !row.SystemTools {
		t.Fatalf("incomplete state: %+v, want outdated", row)
	}
	write(`{"version":1,"port":7481}`)
	if row := setupRow(c.Caps(), TargetNative); row.State != setupOutdated || row.Port != 7481 {
		t.Fatalf("other port: %+v, want outdated", row)
	}
	// What mirror-setup wrote no longer matches the profile: the primary,
	// the extras (in order) or container access.
	for what, state := range map[string]string{
		"other primary":   `{"version":1,"port":` + p + `,"system_tools":true,"pypi":"pypi-old","pypi_extra":["pytorch-cu128"]}`,
		"missing extra":   `{"version":1,"port":` + p + `,"system_tools":true,"pypi":"pypi"}`,
		"extra too many":  `{"version":1,"port":` + p + `,"system_tools":true,"pypi":"pypi","pypi_extra":["pytorch-cu128","pytorch-cu126"]}`,
		"containers kept": `{"version":1,"port":` + p + `,"system_tools":true,"containers":true,"pypi":"pypi","pypi_extra":["pytorch-cu128"]}`,
	} {
		write(state)
		if row := setupRow(c.Caps(), TargetNative); row.State != setupOutdated {
			t.Errorf("%s: %+v, want outdated", what, row)
		}
	}
	// Container access turned on in the portal: a setup without
	// --containers is outdated, one with it current.
	sec := testSection(st.endpoint(t, "s1"))
	sec.ContainerAccess = true
	c.Apply(docWith(sec))
	write(`{"version":1,"port":` + p + `,"system_tools":true,"pypi":"pypi","pypi_extra":["pytorch-cu128"]}`)
	if row := setupRow(c.Caps(), TargetNative); row.State != setupOutdated {
		t.Fatalf("containers missing: %+v, want outdated", row)
	}
	write(`{"version":1,"port":` + p + `,"system_tools":true,"containers":true,"pypi":"pypi","pypi_extra":["pytorch-cu128"]}`)
	if row := setupRow(c.Caps(), TargetNative); row.State != setupCurrent {
		t.Fatalf("containers recorded: %+v, want current", row)
	}
	// Without system tools the pypi sources are not compared.
	write(`{"version":1,"port":` + p + `,"containers":true}`)
	if row := setupRow(c.Caps(), TargetNative); row.State != setupCurrent {
		t.Fatalf("containers only: %+v, want current", row)
	}
	c.Apply(docWith(testSection(st.endpoint(t, "s1"))))
	write(`not json`)
	if row := setupRow(c.Caps(), TargetNative); row.State != setupUnknown {
		t.Fatalf("garbage: %+v, want unknown", row)
	}

	// WSL: the same rule over the helper's setup.
	for _, tc := range []struct {
		setup string
		want  string
	}{
		{"", setupAbsent},
		{"null", setupAbsent},
		{`{"version":1,"port":` + strconv.Itoa(port) + `}`, setupCurrent},
		{`{"version":1,"port":1}`, setupOutdated},
		{`{"version":2,"port":` + strconv.Itoa(port) + `}`, setupCurrent},
		{`{"version":3,"port":` + strconv.Itoa(port) + `}`, setupCurrent},
		{`{"version":3,"port":` + strconv.Itoa(port) + `,"incomplete":true}`, setupOutdated},
		{`{"version":3,"port":` + strconv.Itoa(port) + `,"incomplete":false}`, setupCurrent},
		{`{"version":4,"port":` + strconv.Itoa(port) + `}`, setupUnknown},
		{`[1]`, setupUnknown},
	} {
		h := &fakeHelper{distro: "Ubuntu", running: true, features: bothFeatures, files: writtenFiles(), setup: json.RawMessage(tc.setup)}
		wc := newTestClient(t, Options{Port: port, WSL: []HelperCaller{h}})
		wc.Apply(docWith(testSection(st.endpoint(t, "s1"))))
		wc.wslPass(context.Background())
		if row := setupRow(wc.Caps(), "wsl:Ubuntu"); row.State != tc.want || row.Binary != "/opt/op/op-ai-server-agent" {
			t.Errorf("setup %q: %+v, want %s", tc.setup, row, tc.want)
		}
	}

	// A WSL setup follows a profile change at once, before the next pass.
	h := &fakeHelper{
		distro: "Ubuntu", running: true, features: bothFeatures, files: writtenFiles(),
		setup: json.RawMessage(`{"version":1,"port":` + p + `,"system_tools":true,"pypi":"pypi","pypi_extra":["pytorch-cu128"]}`),
	}
	wc := newTestClient(t, Options{Port: port, WSL: []HelperCaller{h}})
	wc.Apply(docWith(testSection(st.endpoint(t, "s1"))))
	wc.wslPass(context.Background())
	if row := setupRow(wc.Caps(), "wsl:Ubuntu"); row.State != setupCurrent {
		t.Fatalf("wsl before the change: %+v, want current", row)
	}
	eps := []transfer.MirrorEndpoint{st.endpoint(t, "s1")}
	wc.Apply(docWith(&transfer.MirrorClientSection{ReadKey: testKey, Sources: []transfer.MirrorRouteSource{
		{Name: "pypi", Type: "pypi", Primary: true, Endpoints: eps},
		{Name: "pytorch-cu126", Type: "pypi", Endpoints: eps},
	}}))
	if row := setupRow(wc.Caps(), "wsl:Ubuntu"); row.State != setupOutdated {
		t.Fatalf("wsl after an extra changed: %+v, want outdated", row)
	}
}

func TestClientEnvForNeverBlocks(t *testing.T) {
	st := newStorage(t, ok("index"))
	block := make(chan struct{})
	h := &blockingHelper{fakeHelper: fakeHelper{distro: "Ubuntu", running: true, features: bothFeatures, files: writtenFiles()}, block: block, entered: make(chan struct{})}
	c := newTestClient(t, Options{Port: freePort(t), WSL: []HelperCaller{h}})
	c.Apply(docWith(testSection(st.endpoint(t, "s1"))))
	c.wslPass(context.Background()) // learn the features
	h.armed.Store(true)
	done := make(chan struct{})
	go func() {
		c.wslPass(context.Background()) // blocks in MirrorConfig
		close(done)
	}()
	<-h.entered
	got := make(chan []string, 1)
	go func() { got <- c.EnvFor("wsl:Ubuntu") }()
	select {
	case env := <-got:
		if env == nil {
			t.Error("EnvFor = nil during a pass")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("EnvFor blocked behind a helper call")
	}
	// Caps and Apply do not wait for the helper either.
	capsDone := make(chan struct{})
	go func() {
		c.Caps()
		c.Apply(docWith(testSection(st.endpoint(t, "s1"))))
		close(capsDone)
	}()
	select {
	case <-capsDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Caps or Apply blocked behind a helper call")
	}
	close(block)
	<-done
}

// blockingHelper blocks in MirrorConfig once armed, until block closes.
type blockingHelper struct {
	fakeHelper
	block   chan struct{}
	entered chan struct{}
	armed   atomic.Bool
	once    sync.Once
}

func (h *blockingHelper) MirrorConfig(ctx context.Context, header any) ([]clientcfg.FileStatus, json.RawMessage, error) {
	if h.armed.Load() {
		h.once.Do(func() { close(h.entered) })
		<-h.block
	}
	return h.fakeHelper.MirrorConfig(ctx, header)
}

func TestClientReportIsEmpty(t *testing.T) {
	c := newTestClient(t, Options{Port: freePort(t)})
	r := c.Report()
	if len(r.Jobs) != 0 || len(r.HFLists) != 0 || r.Mirror != nil {
		t.Fatalf("Report = %+v, want empty", r)
	}
	var _ transfer.Consumer = c
}

func TestClientBridgePeerFilter(t *testing.T) {
	var mu sync.Mutex
	peers := []netip.Prefix{netip.MustParsePrefix("172.18.0.0/16")}
	asked := 0
	clock := newFakeClock()
	c := newTestClient(t, Options{Port: freePort(t), Now: clock.Now, BridgePeers: func() []netip.Prefix {
		mu.Lock()
		defer mu.Unlock()
		asked++
		return slices.Clone(peers)
	}})
	allow := c.bridgePeerAllowed(netip.MustParsePrefix("172.17.0.1/16"))
	for addr, want := range map[string]bool{
		"172.17.0.2":        true, // docker0's network
		"::ffff:172.17.0.9": true, // the same, v4-mapped
		"172.18.0.3":        true, // a compose network
		"198.51.100.7":      false,
		"172.19.0.2":        false,
		"::1":               false,
	} {
		if got := allow(netip.MustParseAddr(addr)); got != want {
			t.Errorf("allow(%s) = %v, want %v", addr, got, want)
		}
	}
	// The peer list is cached: refused peers do not dump the interfaces
	// per connection.
	for range 100 {
		allow(netip.MustParseAddr("198.51.100.7"))
	}
	mu.Lock()
	if asked != 1 {
		t.Errorf("BridgePeers asked %d times within one TTL, want 1", asked)
	}
	peers = append(peers, netip.MustParsePrefix("172.19.0.0/16"))
	mu.Unlock()
	clock.Advance(bridgePeersTTL - time.Millisecond)
	if allow(netip.MustParseAddr("172.19.0.2")) {
		t.Error("the cached list already knows the new network")
	}
	// A new compose network is accepted within one TTL.
	clock.Advance(time.Millisecond)
	if !allow(netip.MustParseAddr("172.19.0.2")) {
		t.Error("a new bridge network's peer is refused after the TTL")
	}
	mu.Lock()
	defer mu.Unlock()
	if asked != 2 {
		t.Errorf("BridgePeers asked %d times, want 2", asked)
	}
}

func TestPeerFilterClosesRefusedConnections(t *testing.T) {
	st := newStorage(t, ok("index"))
	f := newForwarder(nil, time.Now)
	f.configure(testKey, testSection(st.endpoint(t, "s1")).Sources)
	t.Cleanup(f.close)
	for _, tc := range []struct {
		allowed []netip.Prefix
		served  bool
	}{
		{[]netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")}, false},
		{[]netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}, true},
	} {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		allowed := tc.allowed
		srv := &http.Server{Handler: f, ReadHeaderTimeout: time.Second}
		go func() {
			_ = srv.Serve(&peerFilter{Listener: ln, allow: func(a netip.Addr) bool {
				return slices.ContainsFunc(allowed, func(p netip.Prefix) bool { return p.Contains(a) })
			}})
		}()
		req, _ := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/pypi/simple/", nil)
		resp, err := http.DefaultTransport.RoundTrip(req)
		switch {
		case tc.served && (err != nil || resp.StatusCode != http.StatusOK):
			t.Errorf("an allowed peer was not served: %v", err)
		case !tc.served && err == nil:
			t.Errorf("a refused peer got an answer: %d", resp.StatusCode)
		}
		if resp != nil {
			_ = resp.Body.Close()
		}
		_ = srv.Close()
	}
	if st.hits.Load() != 1 {
		t.Fatalf("storage hits = %d, want only the allowed peer's", st.hits.Load())
	}
}

func TestClientNoHomeNoNativeConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home) // no fallback to the process's home either
	st := newStorage(t, ok("index"))
	port := freePort(t)
	c := New(Options{
		Port: port, SetupStatePath: filepath.Join(t.TempDir(), "state.json"),
		Bridge: func() (netip.Prefix, bool) { return netip.Prefix{}, false }, BridgePeers: func() []netip.Prefix { return nil },
	})
	t.Cleanup(c.close)
	c.Apply(docWith(testSection(st.endpoint(t, "s1"))))
	if row := configRow(c.Caps(), TargetNative); row.Target != "" {
		t.Fatalf("native config row without Home: %+v", row)
	}
	if len(c.Caps().Config) != 0 {
		t.Fatalf("config rows = %+v, want none", c.Caps().Config)
	}
	if setup := c.Caps().Setup; len(setup) != 0 {
		t.Fatalf("setup rows without Home = %+v, want none", setup)
	}
	if got, want := c.EnvFor(TargetNative), clientcfg.Env(testProfile(port)); !slices.Equal(got, want) {
		t.Fatalf("EnvFor(native) = %v, want %v", got, want)
	}
	c.Apply(docWith(nil))
	if entries, _ := os.ReadDir(home); len(entries) != 0 {
		t.Fatalf("something was written below $HOME: %v", entries)
	}
	if len(c.Caps().Config) != 0 {
		t.Fatal("a nil section added a native config row")
	}
}

func TestClientUnrelatedApplyKeepsWSLState(t *testing.T) {
	st := newStorage(t, ok("index"))
	other := newStorage(t, ok("index"))
	port := freePort(t)
	h := &fakeHelper{distro: "Ubuntu", running: true, features: bothFeatures, files: writtenFiles()}
	c := newTestClient(t, Options{Port: port, WSL: []HelperCaller{h}})
	c.Apply(docWith(testSection(st.endpoint(t, "s1"))))
	c.wslPass(context.Background())
	// Another etag, the same section; then other endpoints only (they
	// change no file): the distro stays current.
	c.Apply(transfer.Document{ETag: "e2", Mirror: testSection(st.endpoint(t, "s1"))})
	if row := configRow(c.Caps(), "wsl:Ubuntu"); row.State != configCurrent {
		t.Fatalf("after an unrelated Apply: %+v, want current", row)
	}
	c.Apply(docWith(testSection(other.endpoint(t, "s2"))))
	if row := configRow(c.Caps(), "wsl:Ubuntu"); row.State != configCurrent {
		t.Fatalf("after an endpoint change: %+v, want current", row)
	}
	// A changed key is a new generation.
	sec := testSection(st.endpoint(t, "s1"))
	sec.ReadKey = "another-key"
	c.Apply(docWith(sec))
	if row := configRow(c.Caps(), "wsl:Ubuntu"); row.State != configPending {
		t.Fatalf("after a key change: %+v, want pending", row)
	}

	// Inactive: the removal goes once, and a second nil document does not
	// send it again.
	h.mu.Lock()
	h.files = []clientcfg.FileStatus{{Name: "pip.conf", State: clientcfg.StateRemoved}, {Name: "uv.toml", State: clientcfg.StateRemoved}}
	h.mu.Unlock()
	c.Apply(docWith(nil))
	c.wslPass(context.Background())
	c.Apply(transfer.Document{ETag: "e3"})
	c.wslPass(context.Background())
	_, cfgs := h.calls()
	removes := 0
	for _, hdr := range cfgs {
		if hdr.Remove {
			removes++
		}
	}
	if removes != 1 {
		t.Fatalf("remove sent %d times, want once", removes)
	}
	if row := configRow(c.Caps(), "wsl:Ubuntu"); row.State != configCurrent {
		t.Fatalf("after the second nil document: %+v, want current", row)
	}
}

func TestClientApplyMidPassDiscardsTheStaleResult(t *testing.T) {
	st := newStorage(t, ok("index"))
	block := make(chan struct{})
	h := &blockingHelper{fakeHelper: fakeHelper{distro: "Ubuntu", running: true, features: bothFeatures, files: writtenFiles()}, block: block, entered: make(chan struct{})}
	c := newTestClient(t, Options{Port: freePort(t), WSL: []HelperCaller{h}})
	c.Apply(docWith(testSection(st.endpoint(t, "s1"))))
	h.armed.Store(true)
	done := make(chan struct{})
	go func() {
		c.wslPass(context.Background())
		close(done)
	}()
	<-h.entered
	sec := testSection(st.endpoint(t, "s1"))
	sec.Sources = append(sec.Sources, transfer.MirrorRouteSource{Name: "extra", Type: "pypi", Endpoints: sec.Sources[0].Endpoints})
	c.Apply(docWith(sec)) // new file contents: a new generation
	close(block)
	<-done
	if row := configRow(c.Caps(), "wsl:Ubuntu"); row.State != configPending {
		t.Fatalf("the stale pass result was kept: %+v, want pending", row)
	}
	// The stale outcome is not stored at all (configRow's own generation
	// check would hide a stored one).
	c.mu.Lock()
	defer c.mu.Unlock()
	if got := c.wsl[0].config; got != nil {
		t.Fatalf("the stale pass result was stored: %+v", got)
	}
}

func TestClientNoSetupStatePathNoNativeSetupRow(t *testing.T) {
	h := &fakeHelper{distro: "Ubuntu"}
	c := New(Options{
		Port: freePort(t), Home: t.TempDir(), WSL: []HelperCaller{h},
		Bridge: func() (netip.Prefix, bool) { return netip.Prefix{}, false }, BridgePeers: func() []netip.Prefix { return nil },
	})
	t.Cleanup(c.close)
	setup := c.Caps().Setup
	if len(setup) != 1 || setup[0].Target != "wsl:Ubuntu" {
		t.Fatalf("setup rows = %+v, want only the WSL row", setup)
	}
}

// TestBindFailureLogsOnce pins that a taken forwarder port warns once and
// logs its recovery, not a warning on every 30 s retry.
func TestBindFailureLogsOnce(t *testing.T) {
	var buf bytes.Buffer
	var bufMu sync.Mutex
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&lockedWriter{w: &buf, mu: &bufMu}, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := taken.Addr().String()
	c := newTestClient(t, Options{})
	c.mu.Lock()
	for range 3 {
		if b := c.ensureLocked(nil, addr, netip.Addr{}, nil, c.fwd); b != nil {
			t.Fatal("bound a taken port")
		}
	}
	c.mu.Unlock()
	_ = taken.Close()
	c.mu.Lock()
	b := c.ensureLocked(nil, addr, netip.Addr{}, nil, c.fwd)
	c.mu.Unlock()
	if b == nil {
		t.Fatal("no bind after the port came free")
	}
	b.close()

	bufMu.Lock()
	out := buf.String()
	bufMu.Unlock()
	if n := strings.Count(out, "level=WARN msg=\"mirror client: forwarder bind failed; retrying\" addr="+addr); n != 1 {
		t.Fatalf("bind warnings = %d, want 1:\n%s", n, out)
	}
	if !strings.Contains(out, "level=INFO msg=\"mirror client: forwarder bound after a failed bind\" addr="+addr) {
		t.Fatalf("no recovery line:\n%s", out)
	}
}

type lockedWriter struct {
	w  *bytes.Buffer
	mu *sync.Mutex
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func hfSection(ep transfer.MirrorEndpoint) *transfer.MirrorClientSection {
	sec := testSection(ep)
	eps := []transfer.MirrorEndpoint{ep}
	sec.Sources = append(sec.Sources,
		transfer.MirrorRouteSource{Name: "hf", Type: "huggingface", Endpoints: eps},
		transfer.MirrorRouteSource{Name: "hf2", Type: "huggingface", Primary: true, Endpoints: eps},
		transfer.MirrorRouteSource{Name: "github", Type: "files", Endpoints: eps})
	return sec
}

func hasName(env []string, name string) bool {
	for _, kv := range env {
		if strings.HasPrefix(kv, name+"=") {
			return true
		}
	}
	return false
}

func TestEnvForWSLByHelperFeatures(t *testing.T) {
	st := newStorage(t, ok("index"))
	full := &fakeHelper{distro: "Full", running: true, features: []string{"mirror_env", "mirror_config", "mirror_env_hf"}, files: writtenFiles()}
	v1 := &fakeHelper{distro: "V1", running: true, features: bothFeatures, files: writtenFiles()}
	none := &fakeHelper{distro: "None", running: true, features: []string{"mirror_config"}}
	c := newTestClient(t, Options{Port: freePort(t), WSL: []HelperCaller{full, v1, none}})
	c.Apply(docWith(hfSection(st.endpoint(t, "s1"))))
	c.wslPass(context.Background())

	native := c.Env()
	if !hasName(native, "HF_ENDPOINT") || !slices.Contains(native, "HF_ENDPOINT=http://127.0.0.1:"+strconv.Itoa(c.o.Port)+"/hf2") {
		t.Fatalf("native env lacks the primary hf source: %v", native)
	}
	if got := c.EnvFor("wsl:Full"); !slices.Equal(got, native) {
		t.Errorf("EnvFor(wsl:Full) = %v, want the native env", got)
	}
	got := c.EnvFor("wsl:V1")
	if !hasName(got, "PIP_INDEX_URL") || hasName(got, "HF_ENDPOINT") || hasName(got, "OP_MIRROR_FILES_URL") || hasName(got, "OP_MIRROR_HUGGINGFACE_URL") || hasName(got, "HF_HUB_DISABLE_XET") {
		t.Errorf("EnvFor(wsl:V1) = %v, want the pypi names only", got)
	}
	if got := c.EnvFor("wsl:None"); got != nil {
		t.Errorf("EnvFor(wsl:None) = %v, want nil", got)
	}
}

func TestSetupOutdatedOnHFChange(t *testing.T) {
	st := newStorage(t, ok("index"))
	port := freePort(t)
	p := strconv.Itoa(port)
	statePath := filepath.Join(t.TempDir(), "state.json")
	state := `{"version":1,"port":` + p + `,"system_tools":true,"pypi":"pypi","pypi_extra":["pytorch-cu128"],"hf":"hf"}`
	if err := os.WriteFile(statePath, []byte(state), 0o644); err != nil {
		t.Fatal(err)
	}
	wslSetup := json.RawMessage(`{"version":1,"port":` + p + `,"system_tools":true,"pypi":"pypi","pypi_extra":["pytorch-cu128"],"hf":"hf"}`)
	oldSetup := json.RawMessage(`{"version":1,"port":` + p + `,"system_tools":true,"pypi":"pypi","pypi_extra":["pytorch-cu128"]}`)
	oldHelper := &fakeHelper{distro: "Old", running: true, features: bothFeatures, files: writtenFiles(), setup: oldSetup}
	newHelper := &fakeHelper{distro: "New", running: true, features: []string{"mirror_env", "mirror_config", "mirror_env_hf"}, files: writtenFiles(), setup: wslSetup}
	c := newTestClient(t, Options{Port: port, SetupStatePath: statePath, WSL: []HelperCaller{oldHelper, newHelper}})
	c.Apply(docWith(hfSection(st.endpoint(t, "s1")))) // primary hf2
	c.wslPass(context.Background())

	caps := c.Caps()
	if row := setupRow(caps, TargetNative); row.State != setupOutdated {
		t.Errorf("native: %+v, want outdated (recorded hf, primary hf2)", row)
	}
	if row := setupRow(caps, "wsl:New"); row.State != setupOutdated {
		t.Errorf("wsl:New: %+v, want outdated", row)
	}
	if row := setupRow(caps, "wsl:Old"); row.State != setupCurrent {
		t.Errorf("wsl:Old: %+v, want current (its setup has no hf flag)", row)
	}
	// The recorded primary matches again.
	sec := hfSection(st.endpoint(t, "s1"))
	for i := range sec.Sources {
		switch sec.Sources[i].Name {
		case "hf":
			sec.Sources[i].Primary = true
		case "hf2":
			sec.Sources[i].Primary = false
		}
	}
	c.Apply(docWith(sec))
	if row := setupRow(c.Caps(), TargetNative); row.State != setupCurrent {
		t.Errorf("native after the primary is hf: %+v, want current", row)
	}
}

func TestSetupFlagsReported(t *testing.T) {
	st := newStorage(t, ok("index"))
	full := &fakeHelper{distro: "Full", running: true, features: []string{"mirror_env", "mirror_config", "mirror_env_hf"}, files: writtenFiles()}
	old := &fakeHelper{distro: "Old", running: true, features: bothFeatures, files: writtenFiles()}
	c := newTestClient(t, Options{Port: freePort(t), WSL: []HelperCaller{full, old}})
	c.Apply(docWith(testSection(st.endpoint(t, "s1"))))
	c.wslPass(context.Background())
	caps := c.Caps()
	if row, want := setupRow(caps, TargetNative), allSetupFlags; !slices.Equal(row.Flags, want) {
		t.Errorf("native flags = %v, want %v", row.Flags, want)
	}
	if row, want := setupRow(caps, "wsl:Full"), []string{"hf", "no-pypi"}; !slices.Equal(row.Flags, want) {
		t.Errorf("wsl:Full flags = %v, want %v", row.Flags, want)
	}
	if row := setupRow(caps, "wsl:Old"); len(row.Flags) != 0 {
		t.Errorf("wsl:Old flags = %v, want none", row.Flags)
	}
}

func TestCapsReportOCIBasePort(t *testing.T) {
	c := newTestClient(t, Options{Port: freePort(t), OCIBasePort: 7481})
	if got := c.Caps().OCIBasePort; got != 7481 {
		t.Fatalf("OCIBasePort = %d, want 7481", got)
	}
}

// allSetupFlags are the optional flags of a current mirror-setup.
var allSetupFlags = []string{"hf", "no-pypi", "apt", "oci", "docker"}

// goldenAptState is mirrorsetup's goldenAptState (internal/mirrorsetup/
// apt_test.go), the state.json of an --apt --exclusive run on port 7480;
// keep the two in step.
const goldenAptState = `{"version":3,"port":7480,"system_tools":false,"containers":false,"pypi":"pypi","pypi_extra":[],` +
	`"files":[{"path":"/etc/apt/sources.list.d/op-ai-mirror.sources"}],` +
	`"apt":{"requested":[{"name":"ubuntu","url":"https://archive.ubuntu.com/ubuntu/"},` +
	`{"name":"ubuntu-security","url":"https://security.ubuntu.com/ubuntu/"}],` +
	`"disabled":[{"path":"/etc/apt/sources.list","backup":"/etc/op-ai-mirror/backup/sources.list"},` +
	`{"path":"/etc/apt/sources.list.d/ubuntu.sources","backup":"/etc/op-ai-mirror/backup/ubuntu.sources"}]},` +
	`"at":"2026-12-10T09:30:00Z"}`

const archiveURL = "https://archive.ubuntu.com/ubuntu/"

// aptSection is testSection plus the apt sources of goldenAptState, each
// with its base_url.
func aptSection(ep transfer.MirrorEndpoint, archive string) *transfer.MirrorClientSection {
	sec := testSection(ep)
	eps := []transfer.MirrorEndpoint{ep}
	sec.Sources = append(sec.Sources,
		transfer.MirrorRouteSource{Name: "ubuntu", Type: "apt", Endpoints: eps, Config: map[string]string{"base_url": archive}},
		transfer.MirrorRouteSource{Name: "ubuntu-security", Type: "apt", Endpoints: eps, Config: map[string]string{"base_url": "https://security.ubuntu.com/ubuntu/"}})
	return sec
}

// dockerSection is testSection plus dockerhub (library_prefix, offset
// dockerOffset) and ghcr (offset 5).
func dockerSection(ep transfer.MirrorEndpoint, dockerOffset int) *transfer.MirrorClientSection {
	sec := testSection(ep)
	eps := []transfer.MirrorEndpoint{ep}
	ghcr := 5
	sec.Sources = append(sec.Sources,
		transfer.MirrorRouteSource{Name: "dockerhub", Type: "oci", Endpoints: eps, PortOffset: &dockerOffset, Config: map[string]string{"library_prefix": "true"}},
		transfer.MirrorRouteSource{Name: "ghcr", Type: "oci", Endpoints: eps, PortOffset: &ghcr})
	return sec
}

func writeState(t *testing.T, path, s string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestSetupReadsV3State: Task 8's version 3 state is read: current while
// the profile's apt sources match it, outdated after one changes.
func TestSetupReadsV3State(t *testing.T) {
	st := newStorage(t, ok("index"))
	statePath := filepath.Join(t.TempDir(), "state.json")
	writeState(t, statePath, goldenAptState)
	// Not started: nothing binds port 7480.
	c := newTestClient(t, Options{Port: 7480, SetupStatePath: statePath})
	c.Apply(docWith(aptSection(st.endpoint(t, "s1"), archiveURL)))
	if row := setupRow(c.Caps(), TargetNative); row.State != setupCurrent || row.Port != 7480 {
		t.Fatalf("v3 state: %+v, want current", row)
	}
	c.Apply(docWith(aptSection(st.endpoint(t, "s1"), "https://deb.example/ubuntu/")))
	if row := setupRow(c.Caps(), TargetNative); row.State != setupOutdated {
		t.Fatalf("after an apt change: %+v, want outdated", row)
	}
}

func TestSetupOutdatedOnAptChange(t *testing.T) {
	st := newStorage(t, ok("index"))
	port := freePort(t)
	p := strconv.Itoa(port)
	statePath := filepath.Join(t.TempDir(), "state.json")
	writeState(t, statePath, `{"version":3,"port":`+p+`,"system_tools":false,"containers":false,"pypi":"pypi","pypi_extra":[],"files":[],`+
		`"apt":{"requested":[{"name":"ubuntu","url":"https://archive.ubuntu.com/ubuntu/"},{"name":"ubuntu-security","url":"https://security.ubuntu.com/ubuntu/"}]},"at":"2026-12-10T09:30:00Z"}`)
	c := newTestClient(t, Options{Port: port, SetupStatePath: statePath})
	c.Apply(docWith(aptSection(st.endpoint(t, "s1"), "https://deb.example/ubuntu/")))
	row := setupRow(c.Caps(), TargetNative)
	if row.State != setupOutdated {
		t.Fatalf("changed base_url: %+v, want outdated", row)
	}
	if !slices.Equal(row.Flags, allSetupFlags) {
		t.Fatalf("native flags = %v, want %v", row.Flags, allSetupFlags)
	}
	c.Apply(docWith(aptSection(st.endpoint(t, "s1"), archiveURL)))
	if row := setupRow(c.Caps(), TargetNative); row.State != setupCurrent {
		t.Fatalf("equal apt sources: %+v, want current", row)
	}
	// The order counts, and a setup without --apt is outdated too.
	sec := aptSection(st.endpoint(t, "s1"), archiveURL)
	n := len(sec.Sources)
	sec.Sources[n-2], sec.Sources[n-1] = sec.Sources[n-1], sec.Sources[n-2]
	c.Apply(docWith(sec))
	if row := setupRow(c.Caps(), TargetNative); row.State != setupOutdated {
		t.Fatalf("swapped apt sources: %+v, want outdated", row)
	}
	c.Apply(docWith(aptSection(st.endpoint(t, "s1"), archiveURL)))
	writeState(t, statePath, `{"version":1,"port":`+p+`}`)
	if row := setupRow(c.Caps(), TargetNative); row.State != setupOutdated {
		t.Fatalf("no apt recorded: %+v, want outdated", row)
	}
}

func TestSetupOutdatedOnOCIPortOrDocker(t *testing.T) {
	st := newStorage(t, ok("index"))
	port := freePort(t)
	p := strconv.Itoa(port)
	statePath := filepath.Join(t.TempDir(), "state.json")
	c := newTestClient(t, Options{Port: port, OCIBasePort: 7481, SetupStatePath: statePath})
	c.Apply(docWith(dockerSection(st.endpoint(t, "s1"), 0)))
	const oci = `"oci":[{"name":"dockerhub","port":7481},{"name":"ghcr","port":7486}]`
	writeState(t, statePath, `{"version":3,"port":`+p+`,"files":[],`+oci+`,"docker":"dockerhub"}`)
	if row := setupRow(c.Caps(), TargetNative); row.State != setupCurrent {
		t.Fatalf("recorded ports: %+v, want current", row)
	}
	c.Apply(docWith(dockerSection(st.endpoint(t, "s1"), 1)))
	if row := setupRow(c.Caps(), TargetNative); row.State != setupOutdated {
		t.Fatalf("dockerhub offset 1: %+v, want outdated", row)
	}
	c.Apply(docWith(dockerSection(st.endpoint(t, "s1"), 0)))
	writeState(t, statePath, `{"version":3,"port":`+p+`,"files":[],`+oci+`,"docker":""}`)
	if row := setupRow(c.Caps(), TargetNative); row.State != setupOutdated {
		t.Fatalf("no --docker recorded: %+v, want outdated", row)
	}
	// A dockerhub port that cannot be used (the main port) is neither
	// wanted as an oci port nor as the docker source.
	c2 := newTestClient(t, Options{Port: port, OCIBasePort: port, SetupStatePath: statePath})
	c2.Apply(docWith(dockerSection(st.endpoint(t, "s1"), 0)))
	writeState(t, statePath, `{"version":3,"port":`+p+`,"files":[],"oci":[{"name":"ghcr","port":`+strconv.Itoa(port+5)+`}]}`)
	if row := setupRow(c2.Caps(), TargetNative); row.State != setupCurrent {
		t.Fatalf("unusable dockerhub port: %+v, want current", row)
	}
}

func TestSetupWSLAptGatedByHelperFeature(t *testing.T) {
	st := newStorage(t, ok("index"))
	port := freePort(t)
	p := strconv.Itoa(port)
	setup := json.RawMessage(`{"version":3,"port":` + p + `,"files":[],"apt":{"requested":[{"name":"ubuntu","url":"https://archive.ubuntu.com/ubuntu/"},` +
		`{"name":"ubuntu-security","url":"https://security.ubuntu.com/ubuntu/"}]}}`)
	hfOnly := &fakeHelper{distro: "HF", running: true, features: []string{"mirror_env", "mirror_config", "mirror_env_hf"}, files: writtenFiles(), setup: setup}
	full := &fakeHelper{distro: "Full", running: true, features: []string{"mirror_env", "mirror_config", "mirror_env_hf", "mirror_setup_apt_oci"}, files: writtenFiles(), setup: setup}
	c := newTestClient(t, Options{Port: port, WSL: []HelperCaller{hfOnly, full}})
	c.Apply(docWith(aptSection(st.endpoint(t, "s1"), "https://deb.example/ubuntu/")))
	c.wslPass(context.Background())
	caps := c.Caps()
	if row := setupRow(caps, "wsl:HF"); row.State != setupCurrent || !slices.Equal(row.Flags, []string{"hf", "no-pypi"}) {
		t.Errorf("wsl:HF: %+v, want current with flags [hf no-pypi]", row)
	}
	if row := setupRow(caps, "wsl:Full"); row.State != setupOutdated || !slices.Equal(row.Flags, allSetupFlags) {
		t.Errorf("wsl:Full: %+v, want outdated with all flags", row)
	}
}

// TestSetupIgnoresOCIBindState: a recorded oci port whose loopback bind
// failed is still current: the portal's command names it all the same (the
// static rule), so a re-run could not change anything; the source's row
// reports the port instead.
func TestSetupIgnoresOCIBindState(t *testing.T) {
	st := newStorage(t, ok("index"))
	port := freePort(t)
	statePath := filepath.Join(t.TempDir(), "state.json")
	c := newTestClient(t, Options{Port: port, OCIBasePort: 7481, SetupStatePath: statePath})
	c.Apply(docWith(dockerSection(st.endpoint(t, "s1"), 0)))
	writeState(t, statePath, `{"version":3,"port":`+strconv.Itoa(port)+`,"files":[],`+
		`"oci":[{"name":"dockerhub","port":7481},{"name":"ghcr","port":7486}],"docker":"dockerhub"}`)
	c.mu.Lock()
	c.bindFailed = map[string]bool{"127.0.0.1:7481": true}
	c.mu.Unlock()
	caps := c.Caps()
	if row := ociRow(caps, "dockerhub"); row.State != stateDown || row.Code != codePortUnavailable {
		t.Fatalf("dockerhub row = %+v, want the failed bind reported", row)
	}
	if row := setupRow(caps, TargetNative); row.State != setupCurrent {
		t.Fatalf("setup with a bind-failed port: %+v, want current", row)
	}
}

// TestSetupStatusIncompleteIsOutdated: a state with every description field
// matching want -- port, container access, pypi, hf, apt, oci and Docker --
// is current, and the same state marked incomplete (a restore failed part
// way) is outdated.
func TestSetupStatusIncompleteIsOutdated(t *testing.T) {
	want := setupWant{
		Port: 7480, Known: true, Primary: "pypi", Extras: []string{"pytorch-cu128"}, Containers: true, HF: "hf",
		Apt:    []setupApt{{Name: "ubuntu", URL: "https://archive.ubuntu.com/ubuntu/"}},
		OCI:    []setupOCI{{Name: "dockerhub", Port: 7481}},
		Docker: "dockerhub",
	}
	const full = `{"version":3,"port":7480,"system_tools":true,"containers":true,"pypi":"pypi","pypi_extra":["pytorch-cu128"],` +
		`"hf":"hf","apt":{"requested":[{"name":"ubuntu","url":"https://archive.ubuntu.com/ubuntu/"}]},` +
		`"oci":[{"name":"dockerhub","port":7481}],"docker":"dockerhub"`
	if row := setupStatus(TargetNative, "/bin/agent", []byte(full+`}`), want, setupFlags()); row.State != setupCurrent {
		t.Fatalf("complete state: %+v, want current", row)
	}
	row := setupStatus(TargetNative, "/bin/agent", []byte(full+`,"incomplete":true}`), want, setupFlags())
	if row.State != setupOutdated || row.Port != 7480 || !row.SystemTools || !row.Containers {
		t.Fatalf("incomplete state: %+v, want outdated with the recorded port and flags", row)
	}
}
