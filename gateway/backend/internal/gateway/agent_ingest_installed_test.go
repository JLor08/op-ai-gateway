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
