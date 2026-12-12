// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build linux

package serve

import (
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/apt"
	"op-ai-server-agent/internal/mirror/prefill"
	"op-ai-server-agent/internal/transfer"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// realAptEnv opts in to TestRealAptPrefill: it needs the host's apt-get, a
// non-root user and access to deb.debian.org.
const realAptEnv = "OP_TEST_REAL_APT"

// TestRealAptPrefill runs the real apt prefill path end to end: the prefill
// runner drives the system apt-get, as a non-root user, through the
// internal endpoint and the apt adapter, against the real Debian archive
// (trixie, main, amd64). One entry fetches hello with its dependencies; one
// misspelled spec holding a regular-expression character must fail rather
// than download every package it matches (APT::Cmd::Pattern-Only). Every
// reported path is in this server's store and the run's tree is removed.
//
// Opt in with OP_TEST_REAL_APT=1 on a Debian-family host with apt-get, as a
// non-root user, with internet access, for example in the golang image:
//
//	OP_TEST_REAL_APT=1 go test -run TestRealAptPrefill -v ./internal/mirror/serve/
func TestRealAptPrefill(t *testing.T) {
	if os.Getenv(realAptEnv) != "1" {
		t.Skipf("set %s=1 to run against the real Debian archive", realAptEnv)
	}
	aptGet, err := exec.LookPath("apt-get")
	if err != nil || !mirror.DebianFamily() {
		t.Skipf("needs a Debian-family host with apt-get (%v)", err)
	}
	if os.Geteuid() == 0 {
		t.Skip("runs only as a non-root user: the prefill's primary path never runs apt-get as root")
	}
	if aptGet, err = filepath.Abs(aptGet); err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	runner := prefill.New(prefill.Options{AptGet: aptGet, TempDir: tmp, Timeout: 10 * time.Minute})
	e := newSvc(t, func(o *Options) {
		o.Adapters = []mirror.Adapter{apt.New()}
		o.Prefill = runner
		o.upstream = nil // the real network
	})
	src := transfer.MirrorSourceSpec{
		Name: "debian", Type: "apt",
		Config:        map[string]string{apt.BaseURLField: "https://deb.debian.org/debian/", apt.SuiteSuffixesField: "", apt.ComponentsField: "main"},
		RedirectHosts: []string{},
	}
	m := &transfer.MirrorServeSection{
		Internet: true, Retention: transfer.MirrorRetention{Mode: "keep"},
		Sources: []transfer.MirrorSourceSpec{src},
		Keys:    []transfer.MirrorKeyGrant{grant(aiKey, "ai", "debian"), grant(storageKey, "storage", "debian")},
		PeerKey: peerSecret,
		Prefill: []transfer.MirrorPrefillRun{{
			RunID:   "pre-apt",
			Target:  map[string]string{apt.TargetCodename: "trixie", apt.TargetArch: "amd64"},
			Sources: []transfer.MirrorRouteSource{{Name: "debian", Type: "apt", Config: src.Config}},
			Entries: []transfer.MirrorPrefillEntry{
				{Index: 0, Type: "apt", Spec: "hello"},
				{Index: 1, Type: "apt", Spec: "hell.o"},
			},
		}},
	}
	e.s.Apply(docOf(m))
	r := waitReportFor(t, e.s, 15*time.Minute, func(m *transfer.MirrorReport) bool {
		return len(m.Prefill) == 1 && m.Prefill[0].State != "running"
	})
	p := r.Prefill[0]
	t.Logf("result: state %s code %q entries %+v", p.State, p.Code, p.Entries)
	if p.State != "done" || len(p.Entries) != 2 {
		t.Fatalf("prefill result %+v", p)
	}
	if p.Entries[0].State != "ok" {
		t.Fatalf("hello: %+v", p.Entries[0])
	}
	if p.Entries[1].State == "ok" {
		t.Fatalf("the misspelled spec hell.o succeeded: apt-get read it as a regular expression")
	}
	checkRealAptArtifacts(t, e, p.Artifacts)
	left, _ := filepath.Glob(filepath.Join(tmp, "op-mirror-apt-*"))
	if len(left) != 0 {
		t.Fatalf("the run's apt-get tree was not removed: %v", left)
	}
}

// checkRealAptArtifacts: the run reported the release, an index and the
// hello package (amd64) of the debian source, each a key of the store.
func checkRealAptArtifacts(t *testing.T, e *svcEnv, arts []transfer.MirrorArtifacts) {
	t.Helper()
	if len(arts) != 1 || arts[0].Source != "debian" || arts[0].HolderServerID != "" {
		t.Fatalf("artifacts %+v", arts)
	}
	var release, index, hello bool
	for _, path := range arts[0].Paths {
		if _, ok := e.s.st.Lookup("debian", path); !ok {
			t.Errorf("reported path %s is not stored", path)
		}
		switch {
		case path == "dists/trixie/InRelease":
			release = true
		case strings.Contains(path, "/by-hash/SHA256/"):
			index = true
		case strings.HasPrefix(path, "pool/main/h/hello/hello_") && strings.HasSuffix(path, "_amd64.deb"):
			hello = true
		}
	}
	t.Logf("%d paths reported: %v", len(arts[0].Paths), arts[0].Paths)
	if !release || !index || !hello {
		t.Fatalf("paths lack the release (%v), an index (%v) or hello (%v): %v", release, index, hello, arts[0].Paths)
	}
}

// waitReportFor is waitReport with a caller's deadline.
func waitReportFor(t *testing.T, s *Service, d time.Duration, ok func(*transfer.MirrorReport) bool) *transfer.MirrorReport {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		r := s.Report()
		if r.Mirror != nil && ok(r.Mirror) {
			return r.Mirror
		}
		if time.Now().After(deadline) {
			t.Fatalf("report never matched; last %+v", r.Mirror)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
