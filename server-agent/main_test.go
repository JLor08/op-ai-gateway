// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"op-ai-server-agent/internal/collector"
	"op-ai-server-agent/internal/config"
	runtimectl "op-ai-server-agent/internal/runtime"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// TestIsLoopbackHost pins the startup advisory's predicate. It only decides
// whether a warning is printed -- never how anything routes -- so the cost of
// being wrong is a missing or a spurious line, not a misdirected request. It
// still has to be right about the shapes an operator actually writes into
// runtime_router_bind.
func TestIsLoopbackHost(t *testing.T) {
	loopback := []string{"127.0.0.1", "127.0.0.53", "localhost", "LocalHost", "::1", "::ffff:127.0.0.1"}
	for _, host := range loopback {
		if !isLoopbackHost(host) {
			t.Errorf("isLoopbackHost(%q) = false, want true", host)
		}
	}
	other := []string{"", "0.0.0.0", "10.4.0.7", "192.168.1.10", "fd00::1", "agent.mesh.internal", "localhost.evil.com", "not-an-ip"}
	for _, host := range other {
		if isLoopbackHost(host) {
			t.Errorf("isLoopbackHost(%q) = true, want false", host)
		}
	}
}

// TestMeasurerWiringGoesThroughTheSelector pins the one line of this file that
// is platform-critical.
//
// On Windows, collector.NewNvidiaComputeApps is not a no-op but a hazard:
// nvidia-smi reports `[N/A]` for per-process memory under WDDM, which parses
// to 0, and a measured 0 OVERRIDES the operator's VRAM estimate in
// buildSnapshot -- so every managed model is charged 0 MB and the GPU budget
// looks free. collector.NewVRAMMeasurer is the platform split that keeps that
// measurer away from Windows, and calling the compute-apps constructor
// directly from here would route straight around it.
//
// CI compiles nothing for Windows, so no build or test on a runner can catch
// the mistake. Reading this file's own AST can. Mode 0 leaves comments
// unattached, so the prose above does not count as a reference.
func TestMeasurerWiringGoesThroughTheSelector(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	called := make(map[string]bool)
	ast.Inspect(f, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			called[id.Name] = true
		}
		return true
	})
	if called["NewNvidiaComputeApps"] {
		t.Error("main.go calls collector.NewNvidiaComputeApps directly -- it must go through collector.NewVRAMMeasurer, which keeps the compute-apps measurer (and its measured zeros) off Windows")
	}
	if !called["NewVRAMMeasurer"] {
		t.Error("main.go does not call collector.NewVRAMMeasurer -- the runtime manager would be left with no measurer at all")
	}
}

// TestGatewayFeaturesWiringReachesTheAgent pins the one line of main.go that
// turns the stable-diffusion.cpp capability probe on. The agent reads a nil
// Deps.GatewayFeatures as "the gateway declares nothing", which is what an
// older gateway expects, so without the line every production agent would
// silently never probe a stable_diffusion_cpp child, and every other test
// would stay green: nothing else runs main(). The agent must also be handed
// the SAME features client the runtime driver polls, so both read one
// gateway's answers through one ETag-conditional client.
//
// Read from this file's AST, like TestMeasurerWiringGoesThroughTheSelector
// above: main() builds everything inline, and extracting the assembly just to
// call it from here would move far more code than the one wire it pins.
func TestGatewayFeaturesWiringReachesTheAgent(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	ident := func(e ast.Expr) string {
		if id, ok := e.(*ast.Ident); ok {
			return id.Name
		}
		return ""
	}
	// calls reports whether e is a call of runtimectl.<name>; proxy has a
	// NewDriver of its own.
	calls := func(e ast.Expr, name string) bool {
		c, ok := e.(*ast.CallExpr)
		if !ok {
			return false
		}
		sel, ok := c.Fun.(*ast.SelectorExpr)
		return ok && ident(sel.X) == "runtimectl" && sel.Sel.Name == name
	}
	var built, polled, wired []string
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			if len(n.Lhs) != 1 || len(n.Rhs) != 1 {
				return true
			}
			if calls(n.Rhs[0], "NewFeaturesClient") {
				built = append(built, ident(n.Lhs[0]))
			}
			if sel, ok := n.Lhs[0].(*ast.SelectorExpr); ok && sel.Sel.Name == "GatewayFeatures" {
				wired = append(wired, ident(n.Rhs[0]))
			}
		case *ast.KeyValueExpr:
			if ident(n.Key) == "GatewayFeatures" {
				wired = append(wired, ident(n.Value))
			}
		case *ast.CallExpr:
			// runtimectl.NewDriver(mgr, src, features, reporter, bindHost)
			if calls(n, "NewDriver") && len(n.Args) >= 3 {
				polled = append(polled, ident(n.Args[2]))
			}
		}
		return true
	})
	if len(built) != 1 || built[0] == "" {
		t.Fatalf("main.go builds the features client as %q, want exactly one runtimectl.NewFeaturesClient assigned to a variable", built)
	}
	if len(polled) != 1 || polled[0] != built[0] {
		t.Fatalf("runtimectl.NewDriver is handed %q as its features client, want %q", polled, built[0])
	}
	if len(wired) != 1 || wired[0] != built[0] {
		t.Fatalf("agent.Deps.GatewayFeatures is set from %q in main.go, want exactly %q, the client the runtime driver polls -- "+
			"without it the agent reads the gateway as declaring nothing and never probes a stable_diffusion_cpp child", wired, built[0])
	}
}

func TestResolvedConfigAttrsNeverCarryToken(t *testing.T) {
	cfg := config.Config{HostpowerURL: "http://192.0.2.1:9873", HostpowerToken: "ophp_secret"}
	attrs := fmt.Sprint(resolvedConfigAttrs(cfg))
	if strings.Contains(attrs, "ophp_secret") {
		t.Fatalf("resolved config attrs leak the hostpower token: %s", attrs)
	}
	for _, want := range []string{"hostpower_token_set true", "hostpower_url http://192.0.2.1:9873"} {
		if !strings.Contains(attrs, want) {
			t.Fatalf("attrs %q lack %q", attrs, want)
		}
	}
}

func TestResolvedConfigAttrsCarryHelperSocket(t *testing.T) {
	attrs := fmt.Sprint(resolvedConfigAttrs(config.Config{HelperSocket: "/run/op-agent-helper/agent.sock"}))
	if !strings.Contains(attrs, "helper_socket /run/op-agent-helper/agent.sock") {
		t.Fatalf("attrs %q lack helper_socket", attrs)
	}
}

// attrValue returns the value logged under key in a resolvedConfigAttrs list.
func attrValue(t *testing.T, attrs []any, key string) any {
	t.Helper()
	for i := 0; i+1 < len(attrs); i += 2 {
		if attrs[i] == key {
			return attrs[i+1]
		}
	}
	t.Fatalf("attrs lack %q: %v", key, attrs)
	return nil
}

// The fingerprint is not a secret, but an invalid value may be one pasted into
// the wrong field (a hostpower token), so only a valid fingerprint is logged.
func TestResolvedConfigAttrsHostpowerTLSFingerprint(t *testing.T) {
	const valid = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	cases := []struct{ in, want string }{
		{valid, valid},
		{"", ""},
		{"ophp_secretsecretsecret", "(invalid)"},
		{valid[:62], "(invalid)"},
	}
	for _, tc := range cases {
		attrs := resolvedConfigAttrs(config.Config{HostpowerTLSFingerprint: tc.in})
		if got := attrValue(t, attrs, "hostpower_tls_fingerprint"); got != tc.want {
			t.Errorf("in %q: logged %q, want %q", tc.in, got, tc.want)
		}
		if tc.want == "(invalid)" && strings.Contains(fmt.Sprint(attrs), tc.in) {
			t.Errorf("in %q: attrs leak the value: %v", tc.in, attrs)
		}
	}
}

// powerConfig is the only place main hands config values to the power
// collectors; every field, the TLS pin included, must arrive unchanged.
func TestPowerConfigForwardsEveryField(t *testing.T) {
	cfg := config.Config{
		LHMURL:                  "http://127.0.0.1:8085/data.json",
		PowercapRoot:            "/sys/class/powercap",
		HostpowerURL:            "https://192.0.2.10:9873",
		HostpowerToken:          "ophp_token",
		HostpowerTLSFingerprint: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		HelperSocket:            "/run/op-agent-helper/agent.sock",
	}
	want := collector.PowerConfig{
		LHMURL:                  cfg.LHMURL,
		PowercapRoot:            cfg.PowercapRoot,
		HostpowerURL:            cfg.HostpowerURL,
		HostpowerToken:          cfg.HostpowerToken,
		HostpowerTLSFingerprint: cfg.HostpowerTLSFingerprint,
		HelperSocket:            cfg.HelperSocket,
	}
	if got := powerConfig(cfg); got != want {
		t.Fatalf("powerConfig = %+v, want %+v", got, want)
	}
}

// TestRuntimeMeasurerKeepsEachGPUsVendor: the adapter hands the manager the
// collector measurer's answer with every GPU's own vendor -- a mixed host's
// NVIDIA 0 and AMD 0 stay two GPUs -- and a host with no measurer keeps none.
func TestRuntimeMeasurerKeepsEachGPUsVendor(t *testing.T) {
	if runtimeMeasurer(collector.VRAMMeasurer{}) != nil {
		t.Fatal("a nil collector Measure must stay nil (no measurement)")
	}
	f := runtimeMeasurer(collector.VRAMMeasurer{Measure: func([]int) map[int]map[collector.GPUKey]int {
		return map[int]map[collector.GPUKey]int{4242: {
			{Vendor: collector.VendorNVIDIA, Index: 0}: 7874,
			{Vendor: collector.VendorAMD, Index: 0}:    3323,
			{Vendor: collector.VendorAMD, Index: 1}:    3461,
		}}
	}})
	want := map[int]map[runtimectl.GPUKey]int{4242: {
		{Vendor: runtimectl.GPUVendorNVIDIA, Index: 0}: 7874,
		{Vendor: runtimectl.GPUVendorAMD, Index: 0}:    3323,
		{Vendor: runtimectl.GPUVendorAMD, Index: 1}:    3461,
	}}
	if got := f([]int{4242}); !reflect.DeepEqual(got, want) {
		t.Errorf("measured = %v, want %v", got, want)
	}
	if got := runtimeMeasurer(collector.VRAMMeasurer{Measure: func([]int) map[int]map[collector.GPUKey]int { return nil }})([]int{1}); got != nil {
		t.Errorf("a nil answer must stay nil (no measurement), got %v", got)
	}
}

// TestWSLInstallTargetsWiring: every configured WSL install root becomes a
// helper client with its distro's helper, the WSL launcher settings and the
// streaming runner; none configured is nil (no targets, no checks).
func TestWSLInstallTargetsWiring(t *testing.T) {
	if got := wslInstallTargets(config.Config{}); got != nil {
		t.Fatalf("no roots: %v, want nil", got)
	}
	cfg := config.Config{
		RuntimeWSLExe:     `C:\wsl.exe`,
		RuntimeWSLUser:    "ai",
		InstallWSLRoots:   []string{"wsl://Ubuntu-24.04/home/ai/op"},
		InstallWSLHelpers: []string{"wsl://ubuntu-24.04/home/ai/bin/agent"},
	}
	got := wslInstallTargets(cfg)
	tg := got["Ubuntu-24.04"]
	if len(got) != 1 || tg == nil {
		t.Fatalf("targets = %v", got)
	}
	if tg.Distro != "Ubuntu-24.04" || tg.Root != "/home/ai/op" || tg.Helper != "/home/ai/bin/agent" || tg.Exe != `C:\wsl.exe` || tg.User != "ai" || tg.Run == nil {
		t.Fatalf("target = %+v", tg)
	}
	for _, kv := range tg.Env {
		if strings.HasPrefix(kv, "WSLENV=") {
			t.Fatalf("env carries %q: an install helper call carries nothing into the distro", kv)
		}
	}
	if !slices.Contains(tg.Env, "WSL_UTF8=1") {
		t.Fatalf("env = %q, want WSL_UTF8=1", tg.Env)
	}
}

// TestLedgerDirsCarryWSLRoots: the ledger validates WSL records against the
// configured install_wsl_roots, by the distro the targets are keyed by.
func TestLedgerDirsCarryWSLRoots(t *testing.T) {
	if d := ledgerDirs(config.Config{InstallBinariesDir: "/b"}); d.Binaries != "/b" || d.WSLRoots != nil {
		t.Fatalf("no roots: %+v", d)
	}
	cfg := config.Config{
		InstallBinariesDir: "/b", InstallModelsDir: "/m",
		InstallWSLRoots:   []string{"wsl://Ubuntu-24.04/home/ai/op"},
		InstallWSLHelpers: []string{"wsl://ubuntu-24.04/home/ai/bin/agent"},
	}
	d := ledgerDirs(cfg)
	if d.Binaries != "/b" || d.Models != "/m" || len(d.WSLRoots) != 1 || d.WSLRoots["Ubuntu-24.04"] != "/home/ai/op" {
		t.Fatalf("dirs = %+v", d)
	}
	if _, ok := wslInstallTargets(cfg)["Ubuntu-24.04"]; !ok {
		t.Fatal("the ledger and the targets key the distro differently")
	}
}
