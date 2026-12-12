// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package forward

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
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
	"time"
)

// TargetNative is the native target's name; a WSL distro's is
// "wsl:<distro>" (the install block's target names).
const TargetNative = "native"

// Config states (sample.MirrorConfigStatus.State).
const (
	configCurrent        = "current"
	configUserOwned      = "user_owned"
	configHelperOutdated = "helper_outdated"
	configPending        = "pending"
	configFailed         = "failed"
)

// Setup states (sample.MirrorSetupStatus.State).
const (
	setupAbsent   = "absent"
	setupCurrent  = "current"
	setupOutdated = "outdated"
	setupUnknown  = "unknown"
)

const (
	// bindRetryInterval is how often a listener that could not bind (or
	// whose bridge address changed) is retried.
	bindRetryInterval = 30 * time.Second
	// wslPassInterval is the WSL config pass's period.
	wslPassInterval = time.Minute
	// The forwarder listeners' HTTP server limits. No write timeout: a
	// large file streams as long as it takes.
	listenerReadHeaderTimeout = 10 * time.Second
	listenerIdleTimeout       = 120 * time.Second
	listenerMaxHeaderBytes    = 64 << 10
	// bridgePeersTTL is how long a BridgePeers answer is used: the bridge
	// listener's accept loop asks it for every peer outside docker0's
	// network, and an interface dump per connection would let a flood of
	// refused peers serialize the accepts.
	bridgePeersTTL = 2 * time.Second
	// maxSetupStateBytes bounds the native setup state read.
	maxSetupStateBytes = 64 << 10
	// setupStateVersion..setupStateVersionV3 are the state.json versions
	// mirror-setup writes: 3 when the state records apt, oci or Docker, 2
	// when it records the /etc/environment block, else 1. All are read.
	setupStateVersion   = 1
	setupStateVersionV3 = 3
	// maxContainerEnvEntryLen bounds one container environment entry, the
	// gateway's bound: a longer entry (hundreds of extra indexes) leaves the
	// container environment out of the report.
	maxContainerEnvEntryLen = 32 << 10
)

// Options configure a Client.
type Options struct {
	// Port is mirror_client_port, the forwarder's port on every address.
	Port int
	// OCIBasePort is mirror_client_oci_base_port: an oci source with a
	// port offset listens on OCIBasePort+offset.
	OCIBasePort int
	// TLS returns the client TLS config verifying a storage listener for
	// serverName; it is asked once per new connection, so root changes
	// apply to the next one. nil: the system roots.
	TLS func(serverName string) *tls.Config
	// Bridge is docker0's IPv4 address with its network: the bridge
	// listener binds the address and accepts peers of the network. nil:
	// DockerBridge.
	Bridge func() (netip.Prefix, bool)
	// BridgePeers are the other local bridge networks whose peers the
	// bridge listener accepts (Docker's br-* networks). The answer is
	// cached for bridgePeersTTL, so a new compose network is accepted
	// within one TTL. nil: LocalBridgePrefixes.
	BridgePeers func() []netip.Prefix
	// Home is the agent user's home; pip.conf and uv.toml are written
	// below it (.config/pip, .config/uv). "": no native config at all
	// (nothing written or removed, no native config row); the native
	// environment stays.
	Home string
	// WSL are the configured WSL distros' helpers.
	WSL []HelperCaller
	// SetupStatePath is mirror-setup's state file,
	// /etc/op-ai-mirror/state.json. With it or Home empty there is no
	// native setup row (mirror-setup is Linux-only).
	SetupStatePath string
	// Executable is the agent binary, the native setup Binary.
	Executable string
	// Now is the clock of the forwarder's backoff and of the bridge peer
	// cache; nil: time.Now.
	Now func() time.Time
}

// envSnapshot is the environment EnvFor reads without a lock: the native
// entries (nil while inactive) and the distros (lower-case) whose helper
// listed mirror_env on the last pass that reached it, each with the entries
// that helper takes: all of them with mirror_env_hf, else the pypi names.
type envSnapshot struct {
	native []string
	wsl    map[string][]string
}

// boundListener is one serving forwarder listener.
type boundListener struct {
	addr string
	ip   netip.Addr
	ln   net.Listener
	srv  *http.Server
}

// close closes the server, then the listener itself too, so the address
// is free at once (Serve may not have taken the listener over yet). The
// server first: Serve then ends with ErrServerClosed, not a listener error.
func (b *boundListener) close() {
	_ = b.srv.Close()
	_ = b.ln.Close()
}

// Client runs the mirror client from the transfer document's mirror section:
// the forwarder's listeners, the native and WSL user config, the mirror
// environment and the client capabilities. It is a transfer.Consumer.
type Client struct {
	o   Options
	fwd *forwarder
	env atomic.Pointer[envSnapshot]

	mu sync.Mutex
	// gen counts changes of the effective section (0: no document yet);
	// fingerprint is the effective section it was bumped for.
	gen         uint64
	fingerprint string
	// active: a section is present; key and containerAccess are its.
	active          bool
	key             string
	containerAccess bool
	profile         clientcfg.Profile
	pipConf, uvToml []byte
	native          *sample.MirrorConfigStatus // nil without Home
	wsl             []*wslState
	started         bool
	lo, br          *boundListener
	// oci are the per-source OCI listeners (oci.go); ociWant the ports the
	// current document asks for.
	oci     map[string]*ociBound
	ociWant []ociWant
	// aptWant are the document's apt sources and dockerNames its oci
	// sources with library_prefix, both for the setup status (setupWant).
	aptWant     []setupApt
	dockerNames []string
	// bindFailed holds the addresses whose last bind failed: the first
	// failure warns, retries log at debug, the recovery at info.
	bindFailed map[string]bool

	// peersMu guards the BridgePeers cache: peers as of peersAt.
	peersMu sync.Mutex
	peers   []netip.Prefix
	peersAt time.Time
}

// New builds a Client; nothing listens before Start and a document.
func New(o Options) *Client {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Bridge == nil {
		o.Bridge = DockerBridge
	}
	if o.BridgePeers == nil {
		o.BridgePeers = LocalBridgePrefixes
	}
	c := &Client{o: o, fwd: newForwarder(o.TLS, o.Now)}
	if o.Home != "" {
		c.native = &sample.MirrorConfigStatus{Target: TargetNative, State: configPending, Files: []sample.MirrorConfigFile{}}
	}
	for _, h := range o.WSL {
		c.wsl = append(c.wsl, &wslState{h: h})
	}
	c.env.Store(&envSnapshot{})
	return c
}

// Apply (re)configures the client from doc.Mirror. A section routes its
// valid sources with its read key, writes the native pip.conf and uv.toml
// (or removes the agent's own when the profile has no pypi source), sets
// the mirror environment and keeps the listeners up. A nil section stops
// the listeners, removes the agent's native files and clears the
// environment. The WSL distros follow on the next WSL pass; their
// generation moves only when the effective section (key, profile, file
// contents, container access) changed, so an unrelated document change
// neither resets them to pending nor resends a removal.
func (c *Client) Apply(doc transfer.Document) {
	sec := doc.Mirror
	c.mu.Lock()
	defer c.mu.Unlock()
	if sec == nil {
		c.active, c.key, c.containerAccess = false, "", false
		c.profile, c.pipConf, c.uvToml = clientcfg.Profile{}, nil, nil
		c.ociWant, c.aptWant, c.dockerNames = nil, nil, nil
		c.fwd.configure("", nil)
	} else {
		c.active, c.key, c.containerAccess = true, sec.ReadKey, sec.ContainerAccess
		c.profile = profileOf(sec.Sources, c.o.Port)
		c.pipConf, c.uvToml = clientcfg.PipConf(c.profile), clientcfg.UVToml(c.profile)
		c.ociWant = ociWanted(sec.Sources, c.o.OCIBasePort, c.o.Port)
		c.aptWant, c.dockerNames = setupSourcesOf(sec.Sources)
		c.fwd.configure(sec.ReadKey, sec.Sources)
	}
	if fp := c.fingerprintLocked(); c.gen == 0 || fp != c.fingerprint {
		c.gen++
		c.fingerprint = fp
	}
	if c.o.Home != "" {
		row := c.writeNative()
		c.native = &row
	}
	c.publishEnvLocked()
	c.reconcileLocked()
}

// fingerprintLocked identifies the effective section: whether one is
// present, its key, container access, profile and file contents.
func (c *Client) fingerprintLocked() string {
	b, _ := json.Marshal(struct {
		Active          bool
		Key             string
		ContainerAccess bool
		Profile         clientcfg.Profile
		PipConf, UVToml []byte
	}{c.active, c.key, c.containerAccess, c.profile, c.pipConf, c.uvToml})
	return string(b)
}

// Report is empty: the client's state travels in the capabilities.
func (c *Client) Report() transfer.Report { return transfer.Report{} }

// Start serves the listeners (retrying a failed bind every 30 s) and runs
// the WSL config pass now and every minute, until ctx ends; then the
// listeners close. It returns at once.
func (c *Client) Start(ctx context.Context) {
	c.mu.Lock()
	if c.started {
		c.mu.Unlock()
		return
	}
	c.started = true
	c.reconcileLocked()
	c.mu.Unlock()
	go c.bindLoop(ctx)
	if len(c.wsl) > 0 {
		go c.wslLoop(ctx)
	}
}

// close stops the listeners and drops idle upstream connections (ctx's end
// does the same for a started client).
func (c *Client) close() {
	c.mu.Lock()
	c.started = false
	c.reconcileLocked()
	c.mu.Unlock()
	c.fwd.close()
}

func (c *Client) bindLoop(ctx context.Context) {
	t := time.NewTicker(bindRetryInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			c.close()
			return
		case <-t.C:
			c.retryBinds()
		}
	}
}

// retryBinds binds what should listen and does not (and follows a changed
// bridge address).
func (c *Client) retryBinds() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reconcileLocked()
}

// Env is EnvFor(TargetNative).
func (c *Client) Env() []string { return c.EnvFor(TargetNative) }

// EnvFor is the mirror environment for target: clientcfg.Env of the current
// profile for "native"; for "wsl:<distro>" (the forwarder at 127.0.0.1: WSL
// runs in mirrored networking mode) the same entries when that distro's
// helper listed mirror_env_hf on the last pass that reached it, only the
// clientcfg.EnvNamesV1 subset when it lists mirror_env alone, else nil. nil
// while no section is present. It reads a snapshot and never blocks.
func (c *Client) EnvFor(target string) []string {
	s := c.env.Load()
	if s.native == nil {
		return nil
	}
	if target == TargetNative {
		return slices.Clone(s.native)
	}
	if distro, ok := strings.CutPrefix(target, "wsl:"); ok {
		if names, listed := s.wsl[strings.ToLower(distro)]; listed {
			return clientcfg.FilterEnv(s.native, names)
		}
	}
	return nil
}

// publishEnvLocked stores the environment snapshot of the current state.
func (c *Client) publishEnvLocked() {
	if !c.active {
		c.env.Store(&envSnapshot{})
		return
	}
	s := &envSnapshot{native: clientcfg.Env(c.profile), wsl: map[string][]string{}}
	for _, st := range c.wsl {
		if !st.known || !slices.Contains(st.features, featureMirrorEnv) {
			continue
		}
		if slices.Contains(st.features, featureMirrorEnvHF) {
			s.wsl[strings.ToLower(st.h.Distro())] = clientcfg.EnvNames
		} else {
			s.wsl[strings.ToLower(st.h.Distro())] = clientcfg.EnvNamesV1
		}
	}
	c.env.Store(s)
}

// Caps is the client's capability block. It never carries the read key.
// Without Home there is no native config row; without Home or
// SetupStatePath no native setup row.
func (c *Client) Caps() *sample.MirrorClientCaps {
	native := c.o.Home != "" && c.o.SetupStatePath != ""
	var nativeRaw []byte
	var nativeErr error
	if native {
		nativeRaw, nativeErr = readSetupState(c.o.SetupStatePath)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	want := c.setupWantLocked()
	setup := []sample.MirrorSetupStatus{}
	if native {
		row := sample.MirrorSetupStatus{Target: TargetNative, Binary: c.o.Executable, State: setupUnknown, Flags: setupFlags()}
		if nativeErr == nil {
			row = setupStatus(TargetNative, c.o.Executable, nativeRaw, want, setupFlags())
		}
		setup = append(setup, row)
	}
	caps := &sample.MirrorClientCaps{
		Port:            c.o.Port,
		Listening:       c.lo != nil,
		ContainerAccess: c.active && c.containerAccess,
		KeyHeld:         c.active && c.key != "",
		Sources:         c.overlayOCIStatusLocked(c.fwd.sourceStatus()),
		OCIBasePort:     c.o.OCIBasePort,
	}
	if c.br != nil {
		caps.BridgeAddr = c.br.ip.String()
		if c.active && c.containerAccess {
			caps.ContainerEnv = containerEnv(c.profile, caps.BridgeAddr)
		}
	}
	caps.Config = []sample.MirrorConfigStatus{}
	if c.native != nil {
		native := *c.native
		native.Files = slices.Clone(native.Files)
		caps.Config = append(caps.Config, native)
	}
	caps.Setup = setup
	for _, st := range c.wsl {
		caps.Config = append(caps.Config, st.configRow(c.gen))
		caps.Setup = append(caps.Setup, st.setupRow(want))
	}
	return caps
}

// containerEnv is the host's mirror environment (clientcfg.Env of the
// profile) with the forwarder at the bridge address, so a container
// resolves exactly as the host does: the primary, the extras and the uv
// settings. nil when an entry exceeds the report's bound.
func containerEnv(p clientcfg.Profile, bridge string) []string {
	p.Host = bridge
	env := clientcfg.Env(p)
	for _, kv := range env {
		if len(kv) > maxContainerEnvEntryLen {
			return nil
		}
	}
	return env
}

// profileOf is the client profile of sources: the forwarder at
// 127.0.0.1:port and the pypi sources with a valid name, first of a name
// only, in profile order. HF and Files are the type's primary source, else
// the first of the type.
func profileOf(sources []transfer.MirrorRouteSource, port int) clientcfg.Profile {
	p := clientcfg.Profile{Host: "127.0.0.1", Port: port}
	seen := map[string]bool{}
	var hf, files storageSource
	for _, s := range sources {
		if !clientcfg.ValidSourceName(s.Name) || seen[s.Name] {
			continue
		}
		seen[s.Name] = true
		switch s.Type {
		case "pypi":
			p.PyPI = append(p.PyPI, clientcfg.PySource{Name: s.Name, Primary: s.Primary})
		case "huggingface":
			hf.consider(s)
		case "files":
			files.consider(s)
		}
	}
	p.HF, p.Files = hf.name, files.name
	return p
}

// storageSource picks the primary source of one type: the first flagged
// Primary, else the first.
type storageSource struct {
	name    string
	primary bool
}

func (c *storageSource) consider(s transfer.MirrorRouteSource) {
	if c.name == "" || (s.Primary && !c.primary) {
		c.name, c.primary = s.Name, s.Primary
	}
}

// setupFlags are the optional mirror-setup flags a current binary supports:
// setupFlagsHF of a binary with the hf flag, then setupFlagsAptOCI of one
// with the apt, oci and docker flags.
func setupFlags() []string { return append(setupFlagsHF(), setupFlagsAptOCI()...) }

func setupFlagsHF() []string { return []string{"hf", "no-pypi"} }

func setupFlagsAptOCI() []string { return []string{flagApt, flagOCI, flagDocker} }

// The mirror-setup flags whose parts setupMatches compares only for a
// target that has them.
const (
	flagApt    = "apt"
	flagOCI    = "oci"
	flagDocker = "docker"
)

// typeApt is the apt source type.
const typeApt = "apt"

// setupSourcesOf are the setup status's view of sources (valid names, first
// of a name, document order): the apt sources with their upstream
// (Config["base_url"]) and the names of the oci sources whose images are
// Docker Hub's (Config["library_prefix"] == "true").
func setupSourcesOf(sources []transfer.MirrorRouteSource) (apt []setupApt, docker []string) {
	seen := map[string]bool{}
	for _, s := range sources {
		if !clientcfg.ValidSourceName(s.Name) || seen[s.Name] {
			continue
		}
		seen[s.Name] = true
		switch {
		case s.Type == typeApt:
			apt = append(apt, setupApt{Name: s.Name, URL: s.Config["base_url"]})
		case s.Type == typeOCI && s.Config["library_prefix"] == "true":
			docker = append(docker, s.Name)
		}
	}
	return apt, docker
}

// writeNative writes (or, without content, removes) the native pip.conf and
// uv.toml below Home (set) and returns the native config status.
func (c *Client) writeNative() sample.MirrorConfigStatus {
	targets := []struct {
		name, path string
		content    []byte
	}{
		{"pip.conf", filepath.Join(c.o.Home, ".config", "pip", "pip.conf"), c.pipConf},
		{"uv.toml", filepath.Join(c.o.Home, ".config", "uv", "uv.toml"), c.uvToml},
	}
	files := make([]clientcfg.FileStatus, 0, len(targets))
	var failed error
	for _, f := range targets {
		var st clientcfg.FileState
		var err error
		if f.content == nil {
			st, err = clientcfg.RemoveManaged(f.path)
		} else {
			st, err = clientcfg.WriteManaged(f.path, f.content)
		}
		if err != nil {
			slog.Warn("mirror client: writing the client config failed", "file", f.name, "error", err)
			failed = err
			continue
		}
		files = append(files, clientcfg.FileStatus{Name: f.name, State: st})
	}
	return configStatus(TargetNative, files, failed)
}

// configStatus is a target's config status from its file outcomes: failed
// when err is set (keeping the files that succeeded), user_owned when the
// user owns a file, else current.
func configStatus(target string, files []clientcfg.FileStatus, err error) sample.MirrorConfigStatus {
	row := sample.MirrorConfigStatus{Target: target, State: configCurrent, Files: make([]sample.MirrorConfigFile, 0, len(files))}
	for _, f := range files {
		row.Files = append(row.Files, sample.MirrorConfigFile{Name: f.Name, State: string(f.State)})
		if f.State == clientcfg.StateUserOwned {
			row.State = configUserOwned
		}
	}
	if err != nil {
		row.State = configFailed
	}
	return row
}

// readSetupState reads the native setup state: nil without one, an error
// when it cannot be read or exceeds maxSetupStateBytes.
func readSetupState(path string) ([]byte, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxSetupStateBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxSetupStateBytes {
		return nil, errors.New("setup state too large")
	}
	if raw == nil {
		raw = []byte{}
	}
	return raw, nil
}

// setupState is the part of mirror-setup's state.json the status reads.
type setupState struct {
	Version     int      `json:"version"`
	Port        int      `json:"port"`
	SystemTools bool     `json:"system_tools"`
	Containers  bool     `json:"containers"`
	PyPI        string   `json:"pypi"`
	PyPIExtra   []string `json:"pypi_extra"`
	HF          string   `json:"hf,omitempty"`
	// Apt is the --apt record; its requested list is what was set up.
	Apt *struct {
		Requested []setupApt `json:"requested"`
	} `json:"apt"`
	OCI    []setupOCI `json:"oci"`
	Docker string     `json:"docker"`
	// Incomplete is set on every state mirror-setup writes while a run is
	// under way and on the state of a run that failed (restore or apply):
	// the host does not fully have the recorded setup, so it is outdated
	// whatever the other fields say.
	Incomplete bool `json:"incomplete"`
}

// setupApt is one apt source of a setup: its name and upstream URL.
type setupApt struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

// setupOCI is one oci source of a setup: its name and forwarder port.
type setupOCI struct {
	Name string `json:"name"`
	Port int    `json:"port"`
}

// setupWant is what a current mirror-setup has written for the client's
// document: the port, and with a mirror section (Known) the profile's pypi
// primary, its extras in order, container access, the apt sources, the oci
// ports and the Docker Hub source, the values of the command the portal
// prints.
type setupWant struct {
	Port       int
	Known      bool
	Primary    string
	Extras     []string
	Containers bool
	// HF is the profile's hf primary; only set for a target whose
	// mirror-setup supports the hf flag.
	HF string
	// Apt, OCI and Docker are only set for a target whose mirror-setup
	// supports the apt, oci and docker flags: the apt sources in profile
	// order with their base_url, the oci sources with a valid port
	// (ociPortsConfiguredLocked: the static rule, bind state ignored), and
	// the first of those with library_prefix.
	Apt    []setupApt
	OCI    []setupOCI
	Docker string
}

// setupWantLocked is setupWant for the current state. Called with c.mu
// held.
func (c *Client) setupWantLocked() setupWant {
	w := setupWant{Port: c.o.Port, Known: c.active}
	if !c.active {
		return w
	}
	w.Primary, w.Extras = c.profile.PyPINames()
	w.HF = c.profile.HF
	w.Containers = c.containerAccess
	w.Apt = slices.Clone(c.aptWant)
	for _, p := range c.ociPortsConfiguredLocked() {
		w.OCI = append(w.OCI, setupOCI(p))
		if w.Docker == "" && slices.Contains(c.dockerNames, p.Name) {
			w.Docker = p.Name
		}
	}
	return w
}

// setupStatus is a target's setup status from its state file: absent
// without one (raw nil), unknown when it is not a version 1..3 state
// object, outdated when it is marked incomplete (a run failed or was killed
// part way) or what it recorded no longer matches want (setupMatches), else
// current.
func setupStatus(target, binary string, raw []byte, want setupWant, flags []string) sample.MirrorSetupStatus {
	row := sample.MirrorSetupStatus{Target: target, Binary: binary, State: setupAbsent, Flags: flags}
	if raw == nil {
		return row
	}
	var s setupState
	if err := json.Unmarshal(raw, &s); err != nil || s.Version < setupStateVersion || s.Version > setupStateVersionV3 {
		row.State = setupUnknown
		return row
	}
	row.Port, row.SystemTools, row.Containers = s.Port, s.SystemTools, s.Containers
	row.State = setupCurrent
	if s.Incomplete || !setupMatches(s, want, flags) {
		row.State = setupOutdated
	}
	return row
}

// setupMatches reports whether a recorded setup still fits the document:
// the same port; and with a mirror section, the same container access, the
// same pypi sources (pypiMatches) and, for a target whose mirror-setup has
// the flags (flags), the same apt sources (aptMatches) and oci ports and
// Docker source (ociMatches). An absent recorded list reads as empty.
func setupMatches(s setupState, want setupWant, flags []string) bool {
	if s.Port != want.Port {
		return false
	}
	if !want.Known {
		return true
	}
	return s.Containers == want.Containers && pypiMatches(s, want) && aptMatches(s, want, flags) && ociMatches(s, want, flags)
}

// pypiMatches: when the system tools were set up, the same pypi primary,
// extras in the same order and hf source (the system files name the
// sources, so a renamed, removed or added source leaves them pointing at
// the wrong indexes).
func pypiMatches(s setupState, want setupWant) bool {
	return !s.SystemTools || (s.PyPI == want.Primary && slices.Equal(s.PyPIExtra, want.Extras) && s.HF == want.HF)
}

// aptMatches: with the apt flag, the same apt sources, name and URL, in the
// same order.
func aptMatches(s setupState, want setupWant, flags []string) bool {
	if !slices.Contains(flags, flagApt) {
		return true
	}
	var recorded []setupApt
	if s.Apt != nil {
		recorded = s.Apt.Requested
	}
	return slices.Equal(recorded, want.Apt)
}

// ociMatches: with the oci flag, the same oci sources and ports in the
// same order; with the docker flag, the same Docker Hub source.
func ociMatches(s setupState, want setupWant, flags []string) bool {
	if slices.Contains(flags, flagOCI) && !slices.Equal(s.OCI, want.OCI) {
		return false
	}
	return !slices.Contains(flags, flagDocker) || s.Docker == want.Docker
}

// reconcileLocked brings the listeners to the wanted state: the loopback
// listener while started and active, the bridge listener too with
// container access and a bridge address. A listener whose address changed
// is rebound; a bind failure is logged and retried by the next tick.
func (c *Client) reconcileLocked() {
	port := strconv.Itoa(c.o.Port)
	var wantLo, wantBr string
	var bridge netip.Prefix
	if c.started && c.active {
		wantLo = net.JoinHostPort("127.0.0.1", port)
		if c.containerAccess {
			if p, ok := c.o.Bridge(); ok && p.IsValid() {
				bridge, wantBr = p, net.JoinHostPort(p.Addr().String(), port)
			}
		}
	}
	c.lo = c.ensureLocked(c.lo, wantLo, netip.AddrFrom4([4]byte{127, 0, 0, 1}), nil, c.fwd)
	c.br = c.ensureLocked(c.br, wantBr, bridge.Addr(), c.bridgePeerAllowed(bridge), c.fwd)
	c.reconcileOCILocked(c.started && c.active, bridge)
}

// bridgePeerAllowed accepts a peer of bridge's network or of a local
// bridge network (BridgePeers through the cache, so a new compose network
// is accepted within bridgePeersTTL): Linux accepts packets for the docker0
// address on every interface (weak host model), so without this check an
// off-host peer routing the bridge network through this host would read
// the mirror with the agent's key.
func (c *Client) bridgePeerAllowed(bridge netip.Prefix) func(netip.Addr) bool {
	return func(peer netip.Addr) bool {
		peer = peer.Unmap()
		if bridge.Contains(peer) {
			return true
		}
		for _, p := range c.bridgePeers() {
			if p.Contains(peer) {
				return true
			}
		}
		return false
	}
}

// bridgePeers is BridgePeers' answer, asked again at most once per
// bridgePeersTTL.
func (c *Client) bridgePeers() []netip.Prefix {
	c.peersMu.Lock()
	defer c.peersMu.Unlock()
	now := c.o.Now()
	if c.peersAt.IsZero() || now.Sub(c.peersAt) >= bridgePeersTTL || now.Before(c.peersAt) {
		c.peers, c.peersAt = c.o.BridgePeers(), now
	}
	return c.peers
}

// ensureLocked returns cur when it already listens on want, else closes it
// and binds want (none for ""), served by h. allow, when set, filters the
// peers.
func (c *Client) ensureLocked(cur *boundListener, want string, ip netip.Addr, allow func(netip.Addr) bool, h http.Handler) *boundListener {
	if cur != nil && cur.addr != want {
		cur.close()
		cur = nil
	}
	if cur != nil || want == "" {
		return cur
	}
	ln, err := net.Listen("tcp", want)
	if err != nil {
		if c.bindFailed[want] {
			slog.Debug("mirror client: forwarder bind failed again", "addr", want, "error", err)
			return nil
		}
		if c.bindFailed == nil {
			c.bindFailed = map[string]bool{}
		}
		c.bindFailed[want] = true
		slog.Warn("mirror client: forwarder bind failed; retrying", "addr", want, "error", err)
		return nil
	}
	if c.bindFailed[want] {
		delete(c.bindFailed, want)
		slog.Info("mirror client: forwarder bound after a failed bind", "addr", want)
	}
	if allow != nil {
		ln = &peerFilter{Listener: ln, allow: allow}
	}
	b := &boundListener{addr: want, ip: ip, ln: ln, srv: &http.Server{
		Handler:           h,
		ReadHeaderTimeout: listenerReadHeaderTimeout,
		IdleTimeout:       listenerIdleTimeout,
		MaxHeaderBytes:    listenerMaxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(slog.Default().Handler(), slog.LevelDebug),
	}}
	go c.serve(b, ln)
	return b
}

// peerFilter closes every accepted connection whose peer allow refuses,
// before any byte is read from it.
type peerFilter struct {
	net.Listener
	allow func(netip.Addr) bool
}

func (l *peerFilter) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if tcp, ok := conn.RemoteAddr().(*net.TCPAddr); ok && l.allow(tcp.AddrPort().Addr()) {
			return conn, nil
		}
		slog.Debug("mirror client: refused a bridge peer outside the local bridge networks", "peer", conn.RemoteAddr().String())
		_ = conn.Close()
	}
}

// serve serves b until it is closed; a listener that fails on its own is
// dropped, so the next tick binds it again.
func (c *Client) serve(b *boundListener, ln net.Listener) {
	err := b.srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return
	}
	slog.Warn("mirror client: forwarder listener stopped; retrying", "addr", b.addr, "error", err)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lo == b {
		c.lo = nil
	}
	if c.br == b {
		c.br = nil
	}
	c.dropOCIListenerLocked(b)
}
