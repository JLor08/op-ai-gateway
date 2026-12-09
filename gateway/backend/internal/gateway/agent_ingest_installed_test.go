// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func ingestInstalledSample(t *testing.T, srv *Server, extra string) {
	t.Helper()
	raw := `{"host":{"cpu_util_pct":1}` + extra + `}`
	var req agentTelemetryRequest
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		t.Fatal(err)
	}
	if err := srv.ingestTelemetrySample(context.Background(), transfersServerID, req, json.RawMessage(raw)); err != nil {
		t.Fatalf("ingest: %v", err)
	}
}

func installedJobIDs(t *testing.T, srv *Server) []string {
	t.Helper()
	rows, err := srv.Routes.InstalledPackages(context.Background(), transfersServerID)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, r := range rows {
		ids = append(ids, r.InstallJobID)
	}
	return ids
}

func installedEntry(job, name string) string {
	return `{"job_id":"` + job + `","package_id":"spk_1","kind":"binary","name":"` + name + `","version":"b1","digest":"` +
		strings.Repeat("ab", 32) + `","path":"/opt/bin/` + name + `","files":2,"bytes":99,"installed_at":"2026-12-08T09:00:00Z"}`
}

// TestIngestInstalledPackagesDelta pins the three states of the field (absent
// keeps, [] clears), the validation (invalid entries are dropped, the rest kept)
// and the oversize rule (a list over the bound is ignored whole).
func TestIngestInstalledPackagesDelta(t *testing.T) {
	srv := NewTestServer()
	ingestInstalledSample(t, srv, `,"installed_packages":[`+installedEntry("sjb_a", "llama")+`,`+installedEntry("sjb_b", "vllm")+`]`)
	if got := strings.Join(installedJobIDs(t, srv), ","); got != "sjb_a,sjb_b" {
		t.Fatalf("after first delta = %s", got)
	}
	rows, _ := srv.Routes.InstalledPackages(context.Background(), transfersServerID)
	if r := rows[0]; r.Kind != "binary" || r.Name != "llama" || r.Version != "b1" || r.Path != "/opt/bin/llama" || r.Files != 2 ||
		r.Bytes != 99 || r.PackageID != "spk_1" || !r.InstalledAt.Equal(time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("row = %+v", r)
	}

	// Absent keeps.
	ingestInstalledSample(t, srv, ``)
	if got := strings.Join(installedJobIDs(t, srv), ","); got != "sjb_a,sjb_b" {
		t.Fatalf("an absent field must keep the inventory, got %s", got)
	}
	// A delta replaces wholesale.
	ingestInstalledSample(t, srv, `,"installed_packages":[`+installedEntry("sjb_b", "vllm")+`]`)
	if got := strings.Join(installedJobIDs(t, srv), ","); got != "sjb_b" {
		t.Fatalf("after replace = %s", got)
	}
	// [] clears.
	ingestInstalledSample(t, srv, `,"installed_packages":[]`)
	if got := installedJobIDs(t, srv); len(got) != 0 {
		t.Fatalf("[] must clear, got %v", got)
	}
}

func TestIngestInstalledPackagesDropsInvalidEntries(t *testing.T) {
	srv := NewTestServer()
	digest := strings.Repeat("ab", 32)
	entry := func(mod func(m map[string]any)) string {
		m := map[string]any{
			"job_id": "sjb_ok", "package_id": "spk_1", "kind": "model", "category": "chat", "name": "qwen",
			"digest": digest, "path": "/models/chat/qwen", "files": 1, "bytes": 5, "installed_at": "2026-12-08T09:00:00Z",
		}
		mod(m)
		raw, _ := json.Marshal(m)
		return string(raw)
	}
	var list []string
	add := func(mod func(m map[string]any)) { list = append(list, entry(mod)) }
	add(func(m map[string]any) {})                                              // valid
	add(func(m map[string]any) { m["job_id"] = "sjb_ok2"; m["name"] = "../x" }) // bad name
	add(func(m map[string]any) { m["job_id"] = "a/b" })                         // bad job id
	add(func(m map[string]any) { m["job_id"] = "sjb_k"; m["kind"] = "other" })  // bad kind
	add(func(m map[string]any) { m["job_id"] = "sjb_c"; m["category"] = "nope" })
	add(func(m map[string]any) { m["job_id"] = "sjb_v"; m["version"] = "a b" })
	add(func(m map[string]any) { m["job_id"] = "sjb_d"; m["digest"] = "ABCD" })
	add(func(m map[string]any) { m["job_id"] = "sjb_d2"; m["digest"] = strings.ToUpper(digest) })
	add(func(m map[string]any) { m["job_id"] = "sjb_p"; m["path"] = "relative/path" })
	add(func(m map[string]any) { m["job_id"] = "sjb_p2"; m["path"] = "" })
	add(func(m map[string]any) { m["job_id"] = "sjb_p3"; m["path"] = "/" + strings.Repeat("x", 5000) })
	add(func(m map[string]any) { m["job_id"] = "sjb_pk"; m["package_id"] = "bad id" })
	add(func(m map[string]any) { m["job_id"] = "sjb_ok"; m["name"] = "duplicate-job-id" }) // repeats the first
	add(func(m map[string]any) { m["job_id"] = "sjb_win"; m["path"] = `C:\opt\models\qwen` })
	add(func(m map[string]any) { m["job_id"] = "sjb_unc"; m["path"] = `\\host\share\qwen` })
	add(func(m map[string]any) {
		m["job_id"] = "sjb_neg"
		m["files"] = -3
		m["bytes"] = -9
		delete(m, "installed_at")
	})
	add(func(m map[string]any) { m["job_id"] = "sjb_big"; m["files"] = int64(1) << 40 })
	ingestInstalledSample(t, srv, `,"installed_packages":[`+strings.Join(list, ",")+`]`)
	if got := strings.Join(installedJobIDs(t, srv), ","); got != "sjb_big,sjb_neg,sjb_ok,sjb_unc,sjb_win" {
		t.Fatalf("kept = %s, want only the valid entries", got)
	}
	rows, _ := srv.Routes.InstalledPackages(context.Background(), transfersServerID)
	for _, r := range rows {
		switch r.InstallJobID {
		case "sjb_ok":
			if r.Name != "qwen" {
				t.Fatalf("a repeated job id must keep the first entry: %+v", r)
			}
		case "sjb_big":
			if r.Files != 1<<31-1 {
				t.Fatalf("files not clamped to int32: %+v", r)
			}
		case "sjb_neg":
			if r.Files != 0 || r.Bytes != 0 || r.InstalledAt.IsZero() {
				t.Fatalf("negative counts / missing time not normalised: %+v", r)
			}
		}
	}
}

func TestIngestInstalledPackagesOversizeIgnored(t *testing.T) {
	srv := NewTestServer()
	ingestInstalledSample(t, srv, `,"installed_packages":[`+installedEntry("sjb_keep", "llama")+`]`)
	var list []string
	for i := 0; i <= maxInstalledPackagesPerSample; i++ {
		list = append(list, `{}`)
	}
	ingestInstalledSample(t, srv, `,"installed_packages":[`+strings.Join(list, ",")+`]`)
	if got := strings.Join(installedJobIDs(t, srv), ","); got != "sjb_keep" {
		t.Fatalf("an oversized list must be ignored whole, got %s", got)
	}
}

// TestIngestInstallCapsKeepAllowInstalledBinaries pins that the agent-local
// opt-in survives in the stored install caps document.
func TestIngestInstallCapsKeepAllowInstalledBinaries(t *testing.T) {
	srv := NewTestServer()
	ingestInstalledSample(t, srv, `,"install":{"binaries_dir":true,"models_dir":true,"max_concurrent_transfers":2,"allow_installed_binaries":true}`)
	c, ok, err := srv.Routes.TransferCapabilities(context.Background(), transfersServerID)
	if err != nil || !ok || !strings.Contains(c.InstallJSON, `"allow_installed_binaries":true`) {
		t.Fatalf("stored = %+v ok=%v err=%v", c, ok, err)
	}
}

// TestIngestInstalledWitnessFields pins the witness fields: target, snapshot
// digest and verification round-trip; a missing target is native; a WSL
// entry's path is POSIX only; a malformed target, snapshot digest or
// verification drops the entry.
func TestIngestInstalledWitnessFields(t *testing.T) {
	srv := NewTestServer()
	digest, snap := strings.Repeat("ab", 32), strings.Repeat("cd", 32)
	entry := func(job string, mod func(m map[string]any)) string {
		m := map[string]any{
			"job_id": job, "package_id": "spk_1", "kind": "binary", "name": "llama", "version": "b1",
			"digest": digest, "path": "/opt/bin/llama", "files": 1, "bytes": 5, "installed_at": "2026-12-08T09:00:00Z",
		}
		mod(m)
		raw, _ := json.Marshal(m)
		return string(raw)
	}
	verif := func(state, class, at string) map[string]any {
		v := map[string]any{"state": state, "at": at}
		if class != "" {
			v["class"] = class
		}
		return v
	}
	const at = "2026-12-09T10:00:00Z"
	var list []string
	add := func(job string, mod func(m map[string]any)) { list = append(list, entry(job, mod)) }
	add("sjb_legacy", func(map[string]any) {}) // an older agent: no target, no witness
	add("sjb_wsl", func(m map[string]any) {
		m["target"], m["path"], m["snapshot_digest"] = "wsl:Ubuntu-24.04", "/opt/op/bin/llama", snap
		m["verification"] = verif("ok", "", at)
	})
	add("sjb_fail", func(m map[string]any) {
		m["target"] = "native"
		m["verification"] = verif("failed", "file changed", at)
	})
	add("sjb_t1", func(m map[string]any) { m["target"] = "wsl:-bad" })
	add("sjb_t2", func(m map[string]any) { m["target"] = "Ubuntu" })
	add("sjb_t3", func(m map[string]any) { m["target"] = "wsl:" })
	add("sjb_wp", func(m map[string]any) { m["target"], m["path"] = "wsl:Ubuntu", `C:\opt\llama` })
	add("sjb_wu", func(m map[string]any) { m["target"], m["path"] = "wsl:Ubuntu", `\\host\share\llama` })
	add("sjb_d1", func(m map[string]any) { m["snapshot_digest"] = "abcd" })
	add("sjb_d2", func(m map[string]any) { m["snapshot_digest"] = strings.ToUpper(snap) })
	add("sjb_d3", func(m map[string]any) { m["snapshot_digest"] = strings.Repeat("zz", 32) })
	add("sjb_v1", func(m map[string]any) { m["verification"] = verif("maybe", "", at) })
	add("sjb_v2", func(m map[string]any) { m["verification"] = verif("failed", "it broke at /etc", at) })
	add("sjb_v3", func(m map[string]any) { m["verification"] = verif("ok", "file missing", at) })
	add("sjb_v4", func(m map[string]any) { m["verification"] = verif("failed", "", at) })
	add("sjb_v5", func(m map[string]any) { m["verification"] = map[string]any{"state": "ok"} })
	add("sjb_v6", func(m map[string]any) { m["verification"] = verif("ok", "", "0001-01-01T00:00:00Z") })
	ingestInstalledSample(t, srv, `,"installed_packages":[`+strings.Join(list, ",")+`]`)
	if got := strings.Join(installedJobIDs(t, srv), ","); got != "sjb_fail,sjb_legacy,sjb_wsl" {
		t.Fatalf("kept = %s, want only the valid entries", got)
	}
	rows, _ := srv.Routes.InstalledPackages(context.Background(), transfersServerID)
	want := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	for _, r := range rows {
		switch r.InstallJobID {
		case "sjb_legacy":
			if r.Target != "native" || r.SnapshotDigest != "" || r.VerificationState != "" || r.VerificationClass != "" || r.VerifiedAt != nil {
				t.Fatalf("legacy = %+v", r)
			}
		case "sjb_wsl":
			if r.Target != "wsl:Ubuntu-24.04" || r.Path != "/opt/op/bin/llama" || r.SnapshotDigest != snap ||
				r.VerificationState != "ok" || r.VerificationClass != "" || r.VerifiedAt == nil || !r.VerifiedAt.Equal(want) {
				t.Fatalf("wsl = %+v", r)
			}
		case "sjb_fail":
			if r.Target != "native" || r.SnapshotDigest != "" || r.VerificationState != "failed" || r.VerificationClass != "file changed" ||
				r.VerifiedAt == nil || !r.VerifiedAt.Equal(want) {
				t.Fatalf("failed = %+v", r)
			}
		}
	}
}
