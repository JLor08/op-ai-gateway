// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package archtest holds ArchUnit-style dependency-rule tests for the
// op-ai-server-agent module. It contains only _test.go files (see
// TestArchtestPackageIsTestOnly) -- it exists purely to be run by
// `go test ./...`, never imported.
//
// Two kinds of rule live here:
//
//  1. TestAllowlistFrozen compares the CURRENT module-internal import graph
//     against the checked-in allowedDeps literal below. Any import edge
//     that is not already in the allowlist fails the test, naming the
//     exact new edge and the allowedDeps entry to edit.
//
//  2. TestForbiddenEdges asserts specific import directions/leaf
//     properties that must never exist, independent of the allowlist
//     above -- these encode the load-bearing parts of the architecture
//     (mainly: gwapi, certfiles, wslentry and mirror/clientcfg are
//     stdlib-only transport/cert-path/entry-grammar/mirror-client
//     contracts, and
//     trust/proxy/certinstall must not depend on each other).
package archtest

import "testing"

// allowedDeps is the checked-in allowlist of op-ai-server-agent
// module-internal import edges. Keys are package paths relative to the
// module root (e.g. "internal/agent"), or mainPkgKey ("main") for the
// module-root main package; values are the OTHER module packages that
// package's PRODUCTION (non-test) code is currently allowed to import.
//
// CONTRACT:
//   - This map must equal reality. TestAllowlistFrozen fails in both
//     directions: a new import not listed here, or a listed import that no
//     longer exists.
//   - To add a new module-internal import edge: add the target to the
//     source package's slice below, in the SAME change that introduces the
//     import.
//   - Do not add edges speculatively. Only list what a package actually
//     imports today.
//   - Leaf packages (no module-internal imports) are still listed with an
//     empty slice, so the map documents the full package universe.
//
// Generated from `go list -f '{{join .Imports "\n"}}' <pkg>` for every
// package under ./internal/... and the module root, filtered to
// op-ai-server-agent/*, on 2026-08-21.
var allowedDeps = map[string][]string{
	mainPkgKey: {
		"internal/agent",
		"internal/agentkey",
		"internal/certinstall",
		"internal/client",
		"internal/collector",
		"internal/config",
		"internal/diskspace",
		"internal/helper",
		"internal/hostpower",
		"internal/install",
		"internal/installhelper",
		"internal/mirror",
		"internal/mirror/apt",
		"internal/mirror/clientcfg",
		"internal/mirror/files",
		"internal/mirror/forward",
		"internal/mirror/huggingface",
		"internal/mirror/oci",
		"internal/mirror/prefill",
		"internal/mirror/pypi",
		"internal/mirror/serve",
		"internal/mirrorsetup",
		"internal/proxy",
		"internal/runtime",
		"internal/sample",
		"internal/storage",
		"internal/transfer",
		"internal/trust",
	},
	"internal/agent": {
		"internal/certinstall",
		"internal/collector",
		"internal/config",
		"internal/proxy",
		"internal/rpcrelay",
		"internal/runtime",
		"internal/sample",
		"internal/transfer",
		"internal/wslentry",
	},
	"internal/agentkey":  {},
	"internal/cacheseal": {},
	"internal/certfiles": {},
	"internal/certinstall": {
		"internal/certfiles",
		"internal/gwapi",
	},
	"internal/client": {
		"internal/gwapi",
		"internal/sample",
	},
	"internal/collector": {
		"internal/diskspace",
		"internal/sample",
	},
	"internal/config": {
		"internal/agentkey",
		"internal/sample",
		"internal/wslentry",
	},
	"internal/diskspace": {},
	"internal/gwapi":     {},
	"internal/helper":    {"internal/collector", "internal/sample"},
	"internal/hostpower": {"internal/collector"},
	"internal/proxy": {
		"internal/certfiles",
		"internal/gwapi",
	},
	"internal/install": {
		"internal/diskspace",
		"internal/mirror/clientcfg",
		"internal/pkgfmt",
		"internal/resumable",
		"internal/sample",
		"internal/transfer",
		"internal/wslentry",
	},
	"internal/installhelper": {
		"internal/diskspace",
		"internal/install",
		"internal/mirror/clientcfg",
		"internal/pkgfmt",
	},
	"internal/mirror": {
		"internal/mirror/store",
		"internal/sample",
	},
	"internal/mirror/apt": {
		"internal/mirror",
		"internal/mirror/store",
		"internal/sample",
	},
	"internal/mirror/clientcfg": {},
	"internal/mirror/files": {
		"internal/mirror",
		"internal/mirror/store",
		"internal/sample",
	},
	"internal/mirror/forward": {
		"internal/mirror/clientcfg",
		"internal/sample",
		"internal/transfer",
	},
	"internal/mirror/huggingface": {
		"internal/mirror",
		"internal/mirror/store",
		"internal/sample",
	},
	"internal/mirror/oci": {
		"internal/mirror",
		"internal/mirror/store",
		"internal/sample",
	},
	"internal/mirror/prefill": {
		"internal/mirror",
		"internal/mirror/apt",
		"internal/mirror/clientcfg",
		"internal/mirror/files",
		"internal/mirror/huggingface",
		"internal/mirror/oci",
		"internal/mirror/pypi",
		"internal/transfer",
	},
	"internal/mirror/pypi": {
		"internal/mirror",
		"internal/mirror/store",
		"internal/sample",
	},
	"internal/mirror/serve": {
		"internal/mirror",
		"internal/mirror/clientcfg",
		"internal/mirror/store",
		"internal/sample",
		"internal/transfer",
	},
	"internal/mirror/store": {},
	"internal/mirrorsetup":  {"internal/mirror/clientcfg"},
	"internal/pkgfmt":       {},
	"internal/resumable":    {},
	"internal/rpcrelay":     {},
	"internal/runtime": {
		"internal/cacheseal",
		"internal/gwapi",
		"internal/mirror/clientcfg",
		"internal/pkgfmt",
		"internal/wslentry",
	},
	"internal/sample": {},
	"internal/storage": {
		"internal/diskspace",
		"internal/pkgfmt",
		"internal/resumable",
		"internal/sample",
		"internal/transfer",
	},
	"internal/transfer": {"internal/cacheseal", "internal/gwapi", "internal/pkgfmt"},
	"internal/trust": {
		"internal/certfiles",
		"internal/gwapi",
	},
	"internal/wslentry": {},
}

// TestAllowlistFrozen freezes the current module-internal import graph. Any
// new import edge that is not already in allowedDeps fails the test until
// a developer consciously adds it.
func TestAllowlistFrozen(t *testing.T) {
	graph := loadInternalGraph(t)

	// Forward direction: every edge that exists today must be allowed.
	for pkg, imports := range graph {
		allowed := make(map[string]bool, len(allowedDeps[pkg]))
		for _, a := range allowedDeps[pkg] {
			allowed[a] = true
		}
		for _, imp := range imports {
			if !allowed[imp] {
				t.Errorf(
					"NEW import edge %s -> %s is not in the allowedDeps allowlist "+
						"(server-agent/internal/archtest/arch_test.go). "+
						"If this edge is intentional, add %q to allowedDeps[%q]; "+
						"otherwise remove the import from %s.",
					pkg, imp, imp, pkg, pkg,
				)
			}
		}
	}

	// Reverse direction: every allowlist entry must still reflect reality,
	// so removed imports (or renamed/removed packages) don't linger.
	for pkg, allowed := range allowedDeps {
		actual, ok := graph[pkg]
		if !ok {
			t.Errorf("allowedDeps[%q] refers to a package that no longer exists; remove the entry", pkg)
			continue
		}
		actualSet := make(map[string]bool, len(actual))
		for _, a := range actual {
			actualSet[a] = true
		}
		for _, a := range allowed {
			if !actualSet[a] {
				t.Errorf(
					"allowedDeps[%q] lists %q but %s no longer imports it in production code; "+
						"remove it from the allowlist so it stays accurate",
					pkg, a, pkg,
				)
			}
		}
	}
}

// TestForbiddenEdges asserts explicit forbidden import directions and leaf
// properties that encode load-bearing architectural decisions in
// op-ai-server-agent. Unlike TestAllowlistFrozen, these rules are not meant
// to move just because the allowlist above is edited.
//
// Note: "nothing imports package main" is not asserted here because Go's
// compiler already makes it impossible to import a package declared as
// `package main` -- it is enforced automatically, not by this test suite.
func TestForbiddenEdges(t *testing.T) {
	pkgs := loadPackages(t)
	graph := loadInternalGraph(t)

	t.Run("gwapi, certfiles, wslentry and mirror/clientcfg are stdlib-only leaves", func(t *testing.T) {
		// internal/gwapi is the agent<->gateway transport contract and
		// internal/certfiles is the shared cert-path leaf, and
		// internal/wslentry is the wsl:// allowlist-entry grammar (config must
		// not import the runtime to read it), and internal/mirror/clientcfg
		// is the mirror client environment and config files the installer,
		// the install helper and the runtime share; all must stay free of any dependency (module-internal or third-party) so every
		// other package can depend on them without dragging anything else
		// in.
		for _, pkg := range []string{"internal/gwapi", "internal/certfiles", "internal/wslentry", "internal/mirror/clientcfg"} {
			info, ok := pkgs[pkg]
			if !ok {
				t.Fatalf("package %q not found in loaded packages", pkg)
			}
			for _, imp := range info.All {
				if isModulePkg(imp) {
					t.Errorf("%s must not import other module packages (found %s); it is a leaf transport/cert-path contract", pkg, imp)
					continue
				}
				if !isStdlib(imp) {
					t.Errorf("%s must be stdlib-only (leaf transport/cert-path contract), found third-party import %s", pkg, imp)
				}
			}
		}
	})

	t.Run("collector does not import proxy, trust, client or agent", func(t *testing.T) {
		toSet := map[string]bool{
			"internal/proxy":  true,
			"internal/trust":  true,
			"internal/client": true,
			"internal/agent":  true,
		}
		for _, e := range graph["internal/collector"] {
			if toSet[e] {
				t.Errorf("forbidden edge internal/collector -> %s: collector reports sampled data upward and must not depend on the proxy/trust/client/agent orchestration layers", e)
			}
		}
	})

	t.Run("hostpower does not import agent, client, config, proxy, runtime or trust", func(t *testing.T) {
		toSet := map[string]bool{
			"internal/agent":   true,
			"internal/client":  true,
			"internal/config":  true,
			"internal/proxy":   true,
			"internal/runtime": true,
			"internal/trust":   true,
		}
		for _, e := range graph["internal/hostpower"] {
			if toSet[e] {
				t.Errorf("forbidden edge internal/hostpower -> %s: the hostpower mode runs on a hypervisor host without gateway contact and must not depend on the agent's orchestration, transport, config or runtime layers", e)
			}
		}
	})

	t.Run("helper does not import agent, client, config, proxy, runtime, trust or hostpower", func(t *testing.T) {
		toSet := map[string]bool{
			"internal/agent":     true,
			"internal/client":    true,
			"internal/config":    true,
			"internal/proxy":     true,
			"internal/runtime":   true,
			"internal/trust":     true,
			"internal/hostpower": true,
		}
		for _, e := range graph["internal/helper"] {
			if toSet[e] {
				t.Errorf("forbidden edge internal/helper -> %s: the root helper must stay minimal and not depend on the agent's orchestration, transport, config or runtime layers", e)
			}
		}
	})

	t.Run("sample imports nothing module-internal", func(t *testing.T) {
		// Verified against `go list -f '{{join .Imports "\n"}}'` before
		// encoding: internal/sample has no module-internal edge today, so
		// it is held to the strict leaf rule.
		if edges := graph["internal/sample"]; len(edges) != 0 {
			t.Errorf("internal/sample is documented as a leaf package (no module-internal imports) but imports %v", edges)
		}
	})

	t.Run("trust/proxy/certinstall do not import each other", func(t *testing.T) {
		// internal/trust, internal/proxy and internal/certinstall each
		// depend on the shared leaves internal/certfiles and
		// internal/gwapi, but must not depend on EACH OTHER: certinstall
		// installs a trust anchor into the OS trust store, trust manages
		// the CA/cert material, and proxy terminates TLS using it. Keeping
		// them independent means none of the three needs to know how the
		// other two do their job.
		group := []string{"internal/trust", "internal/proxy", "internal/certinstall"}
		groupSet := make(map[string]bool, len(group))
		for _, p := range group {
			groupSet[p] = true
		}
		for _, from := range group {
			for _, e := range graph[from] {
				if groupSet[e] {
					t.Errorf("forbidden edge %s -> %s: trust/proxy/certinstall must not import each other", from, e)
				}
			}
		}
	})
}

// TestArchtestPackageIsTestOnly asserts that internal/archtest contains no
// non-test Go files. It exists purely to run architecture tests and must
// never itself be an importable production package.
func TestArchtestPackageIsTestOnly(t *testing.T) {
	assertPackageIsTestOnly(t)
}
