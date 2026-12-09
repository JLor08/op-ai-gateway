// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"op-ai-server-agent/internal/config"
	"op-ai-server-agent/internal/sample"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeInstalledSource is a ledger as the binary inventory sees it: paths and
// a per-path verification verdict.
type fakeInstalledSource struct {
	mu       sync.Mutex
	paths    []string
	verdict  map[string]error // absent: not installed; nil: verified
	verifies map[string]int
	sub      chan struct{}
	wslPaths []string
	marked   map[string]bool // WSL entry points a delete has marked
	failed   map[string]bool // WSL entry points whose last verdict failed
	// deadlines holds, per WSL verification, how long its ctx had left.
	deadlines []time.Duration
}

func newFakeInstalledSource() *fakeInstalledSource {
	return &fakeInstalledSource{verdict: map[string]error{}, verifies: map[string]int{}, sub: make(chan struct{}, 1), marked: map[string]bool{}, failed: map[string]bool{}}
}

func (f *fakeInstalledSource) Entrypoints() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.paths...)
}

func (f *fakeInstalledSource) VerifyInstalledBinary(p string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.verifies[p]++
	err, ok := f.verdict[p]
	return ok, err
}

func (f *fakeInstalledSource) Subscribe() <-chan struct{} { return f.sub }

func (f *fakeInstalledSource) WSLEntrypoints() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.wslPaths...)
}

func (f *fakeInstalledSource) VerifyInstalledWSLRunning(ctx context.Context, distro, p string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := "wsl://" + distro + p
	f.verifies[k]++
	if d, ok := ctx.Deadline(); ok {
		f.deadlines = append(f.deadlines, time.Until(d))
	} else {
		f.deadlines = append(f.deadlines, -1)
	}
	err, ok := f.verdict[k]
	if ok {
		f.failed[k] = err != nil // the ledger's verdict rule
	}
	return ok, err
}

func (f *fakeInstalledSource) WSLLastCheckFailed(distro, p string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.failed["wsl://"+distro+p]
}

// setVerdict changes an entry point's verdict for the next verification.
func (f *fakeInstalledSource) setVerdict(entry string, verdict error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.verdict[entry] = verdict
}

func (f *fakeInstalledSource) CheckInstalledWSLWarm(distro, p string) (bool, time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.verdict["wsl://"+distro+p]
	return ok && !f.marked["wsl://"+distro+p], time.Time{}, nil
}

// setWSL adds a WSL entry point (wsl://<distro><path>) with its verdict.
func (f *fakeInstalledSource) setWSL(entry string, verdict error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.wslPaths = append(f.wslPaths, entry)
	f.verdict[entry] = verdict
}

func (f *fakeInstalledSource) verifiesOf(k string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.verifies[k]
}

func (f *fakeInstalledSource) set(p string, verdict error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paths = append(f.paths, p)
	f.verdict[p] = verdict
}

func installedPath(parts ...string) string {
	base := "/srv/bin"
	if runtime.GOOS == "windows" {
		base = `C:\srv\bin`
	}
	return filepath.Join(append([]string{base}, parts...)...)
}

func exeName(n string) string {
	if runtime.GOOS == "windows" {
		return n + ".exe"
	}
	return n
}

// TestBinaryInventoryListsVerifiedInstalledBinaries: with the opt-in on the
// inventory is the allowlist plus the ledger's executable files. A verified
// one is probed (the very path) and listed allowed; a tampered one is listed
// allowed:false and never executed; with the opt-in off neither is listed.
func TestBinaryInventoryListsVerifiedInstalledBinaries(t *testing.T) {
	good := installedPath("llama.cpp", "b6100", exeName("llama-server"))
	bad := installedPath("llama.cpp", "b6200", exeName("llama-server"))
	allowed := installedPath("allowed", exeName("llama-server"))
	src := newFakeInstalledSource()
	src.set(good, nil)
	src.set(bad, errors.New("an installed package file changed"))
	src.set(allowed, nil) // also allowlisted: listed once, as the allowed entry

	var ran sync.Map
	probe := func(_ context.Context, p string) (string, error) {
		ran.Store(p, true)
		return llamaVersionOutput, nil
	}
	b := newBinaryInventory([]string{allowed}, wslProbeConfig{}).withInstalled(src)
	b.stat = statFake(fakeFileInfo{size: 1})
	b.runVersion = probe
	b.rescan(context.Background())

	byPath := map[string]BinaryInfo{}
	for _, bi := range b.current {
		if _, dup := byPath[bi.Path]; dup {
			t.Fatalf("%s listed twice", bi.Path)
		}
		byPath[bi.Path] = bi
	}
	if len(byPath) != 3 {
		t.Fatalf("inventory = %+v, want the allowed entry and both installed binaries", b.current)
	}
	if g := byPath[good]; !g.Allowed || g.Version != "0.9.0-dev" || g.VersionSource != versionSourceAgent || g.Kind != binaryKindLlamaServer {
		t.Fatalf("verified installed entry = %+v", g)
	}
	if _, ok := ran.Load(good); !ok {
		t.Fatal("the verified installed binary was not probed at its own path")
	}
	if g := byPath[bad]; g.Allowed || g.Version != "" || g.Kind != binaryKindLlamaServer {
		t.Fatalf("tampered entry = %+v, want listed allowed:false without a version", g)
	}
	if _, ok := ran.Load(bad); ok {
		t.Fatal("a binary that failed verification was executed")
	}
	if src.verifies[allowed] != 0 {
		t.Fatal("an allowlisted path went through the installed verification")
	}
	if !byPath[allowed].Allowed {
		t.Fatal("allowlisted entry not allowed")
	}

	// A binary that verified once and is then tampered with is not probed
	// again, and loses its listing as allowed.
	src.mu.Lock()
	src.verdict[good] = errors.New("an installed package file changed")
	src.mu.Unlock()
	ran = sync.Map{}
	if _, cached := b.cache[good]; !cached {
		t.Fatal("the verified probe was not cached")
	}
	b.rescan(context.Background())
	if _, cached := b.cache[good]; cached {
		t.Fatal("a failed verification left the cached probe of the binary")
	}
	for _, bi := range b.current {
		if bi.Path == good && (bi.Allowed || bi.Version != "") {
			t.Fatalf("tampered after verification = %+v", bi)
		}
	}
	if _, ok := ran.Load(good); ok {
		t.Fatal("a binary tampered with after its first probe was executed again")
	}

	// Opt-in off: no source, nothing installed listed.
	off := newBinaryInventory([]string{allowed}, wslProbeConfig{})
	off.stat = statFake(fakeFileInfo{size: 1})
	off.runVersion = probe
	off.rescan(context.Background())
	if len(off.current) != 1 || off.current[0].Path != allowed {
		t.Fatalf("opt-in off inventory = %+v, want only the allowlist", off.current)
	}
}

// TestBinaryInventoryInstalledNeedsExeOnWindows: Permit refuses an installed
// binary without .exe on Windows, so the inventory never probes one.
func TestBinaryInventoryInstalledNeedsExeOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-only naming rule")
	}
	p := installedPath("tool", "1", "run.bat")
	src := newFakeInstalledSource()
	src.set(p, nil)
	b := newBinaryInventory(nil, wslProbeConfig{}).withInstalled(src)
	b.stat = statFake(fakeFileInfo{size: 1})
	b.runVersion = func(context.Context, string) (string, error) { t.Fatal("probed a .bat"); return "", nil }
	b.rescan(context.Background())
	if len(b.current) != 1 || b.current[0].Allowed {
		t.Fatalf("inventory = %+v", b.current)
	}
}

// TestBinaryInventoryRescansOnLedgerChange: a ledger change rescans at once,
// long before the rescan interval.
func TestBinaryInventoryRescansOnLedgerChange(t *testing.T) {
	src := newFakeInstalledSource()
	b := newBinaryInventory(nil, wslProbeConfig{}).withInstalled(src)
	b.stat = statFake(fakeFileInfo{size: 1})
	b.runVersion = func(context.Context, string) (string, error) { return llamaVersionOutput, nil }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); b.run(ctx) }()
	defer func() { cancel(); <-done }()
	listed := func() int {
		b.mu.Lock()
		defer b.mu.Unlock()
		if !b.ready {
			return -1
		}
		return len(b.current)
	}
	waitUntil(t, 2*time.Second, func() bool { return listed() == 0 })
	src.set(installedPath("llama.cpp", "b1", exeName("llama-server")), nil)
	src.sub <- struct{}{}
	waitUntil(t, 2*time.Second, func() bool { return listed() == 1 })
	if listed() != 1 {
		t.Fatal("ledger change did not rescan")
	}
}

// fakeInstalledInventory is an installer whose inventory is delivered once and
// then only again after a resend.
type fakeInstalledInventory struct {
	sent    atomic.Bool
	resends atomic.Int32
}

func (f *fakeInstalledInventory) Caps() *sample.InstallCaps {
	return &sample.InstallCaps{BinariesDir: true}
}

func (f *fakeInstalledInventory) PendingInstalledPackages() (*[]sample.InstalledPackage, func()) {
	if f.sent.Load() {
		return nil, func() {}
	}
	l := []sample.InstalledPackage{{JobID: "j1", Name: "llama.cpp"}}
	return &l, func() { f.sent.Store(true) }
}
func (f *fakeInstalledInventory) ResendInstalledPackages() { f.resends.Add(1); f.sent.Store(false) }

// TestSampleCarriesInstalledPackagesDelta: the installed inventory rides the
// sample until a post succeeds, then not again until a resend, which a
// transport reconnect triggers.
func TestSampleCarriesInstalledPackagesDelta(t *testing.T) {
	cfg := config.Config{Interval: time.Hour, InstallBinariesDir: "/srv/bin"}
	poster := &flakyPoster{}
	fi := &fakeInstalledInventory{}
	a := NewFromDeps(cfg, Deps{Poster: poster, Install: fi})
	poster.fail.Store(true)
	a.collectOnce(context.Background())
	poster.fail.Store(false)
	a.collectOnce(context.Background())
	a.collectOnce(context.Background())
	if poster.samples[0].InstalledPackages == nil || poster.samples[1].InstalledPackages == nil {
		t.Fatal("inventory not resent after a failed post")
	}
	if poster.samples[2].InstalledPackages != nil {
		t.Fatal("inventory resent after a successful post")
	}

	// Reconnect: Run resends it.
	wp := &runtimeWakePoster{wake: make(chan json.RawMessage, 1)}
	fi2 := &fakeInstalledInventory{}
	a = NewFromDeps(config.Config{Interval: 5 * time.Millisecond, SystemReportInterval: time.Hour, InstallBinariesDir: "/srv/bin"}, Deps{Poster: wp, Install: fi2})
	with := func() int {
		wp.mu.Lock()
		defer wp.mu.Unlock()
		n := 0
		for _, s := range wp.samples {
			if s.InstalledPackages != nil {
				n++
			}
		}
		return n
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = a.Run(ctx) }()
	defer func() { cancel(); <-done }()
	waitUntil(t, 2*time.Second, func() bool { return with() == 1 })
	time.Sleep(50 * time.Millisecond)
	if n := with(); n != 1 {
		t.Fatalf("inventory attached %d times without a reconnect", n)
	}
	wp.wake <- nil
	waitUntil(t, 2*time.Second, func() bool { return with() >= 2 })
	if fi2.resends.Load() == 0 {
		t.Fatal("ResendInstalledPackages never called on reconnect")
	}
}
