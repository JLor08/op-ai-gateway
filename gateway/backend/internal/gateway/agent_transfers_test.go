// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

const transfersServerID = "mock-host-qwen"

type fakePortalTransfers struct {
	portal.API
	doc     portal.AgentTransferDocumentDTO
	err     error
	reports []portal.AgentTransferReport
}

func (f *fakePortalTransfers) AgentTransferDocument(context.Context, string) (portal.AgentTransferDocumentDTO, error) {
	return f.doc, f.err
}

func (f *fakePortalTransfers) RecordTransferReport(_ context.Context, _ string, rep portal.AgentTransferReport) ([]portal.AgentTransferJobReport, error) {
	f.reports = append(f.reports, rep)
	return rep.Jobs, nil
}
func (f *fakePortalTransfers) NetbirdOnly(context.Context) bool { return false }
func (f *fakePortalTransfers) CertMeshRequireTLSChecked(context.Context) bool {
	return false
}

func transfersRequest(method, path, secret, ifNoneMatch string, body []byte) *http.Request {
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	return req
}

func TestAgentTransfersEndpointConditional(t *testing.T) {
	fake := &fakePortalTransfers{doc: portal.AgentTransferDocumentDTO{ETag: "abc123"}}
	srv := NewTestServer()
	seedTestAgentToken(t, srv, "agt_transfers", transfersServerID, "transfers-secret")
	srv.Portal = fake

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, transfersRequest(http.MethodGet, "/api/agent/v1/transfers", "transfers-secret", "", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("ETag") != `"abc123"` || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("200: status %d, headers %v, body %s", rec.Code, rec.Header(), rec.Body.String())
	}
	var got portal.AgentTransferDocumentDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.ETag != "abc123" {
		t.Fatalf("body = %s (%v)", rec.Body.String(), err)
	}

	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, transfersRequest(http.MethodGet, "/api/agent/v1/transfers", "transfers-secret", `"abc123"`, nil))
	if rec.Code != http.StatusNotModified || rec.Body.Len() != 0 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("304: status %d, body %q", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, transfersRequest(http.MethodGet, "/api/agent/v1/transfers", "", "", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no bearer: status %d", rec.Code)
	}

	fake.err = errors.New("sqlite: database is locked")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, transfersRequest(http.MethodGet, "/api/agent/v1/transfers", "transfers-secret", "", nil))
	if rec.Code != http.StatusInternalServerError || rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("ETag") != "" {
		t.Fatalf("500: status %d headers %v", rec.Code, rec.Header())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "transfers.read_failed") || strings.Contains(body, "locked") {
		t.Fatalf("500 body not the static error: %s", body)
	}
}

func seedTransferJob(t *testing.T, srv *Server, id, source string) {
	t.Helper()
	snap, _ := json.Marshal(portal.StorageJobSnapshot{ID: "pkg_" + id, Kind: "model", Category: "chat", Name: "m", Files: []portal.StorageSnapshotFile{{RelPath: "a.gguf", Size: 1}}})
	started := time.Now().UTC()
	err := srv.Routes.CreateStorageJob(context.Background(), routing.StorageJob{
		ID: id, Kind: routing.StorageJobHFImport, State: routing.StorageJobRunning, SourceServerID: source,
		PackageID: "pkg_" + id, PackageSnapshot: string(snap), CreatedAt: started, StartedAt: &started,
	})
	if err != nil {
		t.Fatalf("CreateStorageJob: %v", err)
	}
}

func TestAgentTransferReportPostAndFrame(t *testing.T) {
	srv := NewTestServer()
	srv.SetBaseContext(context.Background())
	seedTestAgentToken(t, srv, "agt_tr", transfersServerID, "tr-secret")
	seedTransferJob(t, srv, "job_a", transfersServerID)
	seedTransferJob(t, srv, "job_b", transfersServerID)
	seedTransferJob(t, srv, "job_foreign", "some-other-server")

	// POST: progress for a running job, a terminal report for another, and a
	// foreign job whose progress must not be recorded.
	body := []byte(`{"jobs":[
		{"job_id":"job_a","phase":"transferring","bytes_done":50,"bytes_total":100,"rate_bps":10,"current_file":"a.gguf"},
		{"job_id":"job_b","phase":"done","bytes_done":1,"bytes_total":1,
		 "result":{"files":[{"rel_path":"a.gguf","size":1,"sha256":"` + strings.Repeat("a", 64) + `"}]}},
		{"job_id":"job_foreign","phase":"transferring","bytes_done":9,"bytes_total":10}]}`)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, transfersRequest(http.MethodPost, "/api/agent/v1/transfer-report", "tr-secret", "", body))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST status %d: %s", rec.Code, rec.Body.String())
	}
	if p, ok := srv.storageProgress.Get("job_a"); !ok || p.BytesDone != 50 || p.ETASeconds == nil || *p.ETASeconds != 5 {
		t.Fatalf("progress a = %+v ok=%v", p, ok)
	}
	if _, ok := srv.storageProgress.Get("job_foreign"); ok {
		t.Fatal("progress of a foreign job was recorded")
	}
	if j, _ := srv.Routes.StorageJob(context.Background(), "job_b"); j.State != routing.StorageJobDone {
		t.Fatalf("job_b = %+v", j)
	}
	if j, _ := srv.Routes.StorageJob(context.Background(), "job_foreign"); j.State != routing.StorageJobRunning {
		t.Fatalf("foreign job touched: %+v", j)
	}

	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, transfersRequest(http.MethodPost, "/api/agent/v1/transfer-report", "tr-secret", "", []byte(`{"jobs":`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed POST status %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, transfersRequest(http.MethodPost, "/api/agent/v1/transfer-report", "", "", body))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated POST status %d", rec.Code)
	}

	// Frame: the same ingest through the stream; a malformed frame is skipped
	// and the stream keeps going.
	ts := httptest.NewServer(srv)
	defer ts.Close()
	ctx := context.Background()
	conn, _, err := dialAgentStream(t, ctx, wsURL(ts.URL, "/api/agent/v1/stream"), "tr-secret")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.CloseNow()
	if err := wsjson.Write(ctx, conn, streamFrame{Type: "transfer_report", Data: json.RawMessage(`"not an object"`)}); err != nil {
		t.Fatal(err)
	}
	good := `{"jobs":[{"job_id":"job_a","phase":"transferring","bytes_done":80,"bytes_total":100,"rate_bps":20}]}`
	if err := wsjson.Write(ctx, conn, streamFrame{Type: "transfer_report", Data: json.RawMessage(good)}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if p, ok := srv.storageProgress.Get("job_a"); ok && p.BytesDone == 80 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the frame never reached the progress registry")
		}
		time.Sleep(5 * time.Millisecond)
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")
}

func TestPushTransferDocumentOnlyToDeclaringAgent(t *testing.T) {
	doc := portal.AgentTransferDocumentDTO{ETag: "etag1", Storage: &portal.AgentStorageSectionDTO{
		Uploads: []portal.AgentUploadSessionDTO{}, HFLists: []portal.AgentHFListRequestDTO{},
		HFImports: []portal.AgentHFImportDTO{}, Deletes: []portal.AgentPackageDeleteDTO{},
	}}
	srv := NewTestServer()
	srv.Portal = &fakePortalTransfers{doc: doc}
	conn := &agentStreamConn{out: make(chan []byte, agentStreamQueueCapacity)}
	srv.AgentStreams.add(transfersServerID, conn)

	srv.PushTransferDocument(transfersServerID)
	if raw, ok := confirmNoFrameArrives(conn); ok {
		t.Fatalf("an agent without storage_role got a push: %s", raw)
	}
	// runtime_manager alone does not unlock it either.
	srv.AgentFeatures.Set(transfersServerID, []string{"runtime_manager"})
	srv.PushTransferDocument(transfersServerID)
	if raw, ok := confirmNoFrameArrives(conn); ok {
		t.Fatalf("a runtime_manager-only agent got a push: %s", raw)
	}

	srv.AgentFeatures.Set(transfersServerID, []string{portal.AgentFeatureStorageRole})
	srv.PushTransferDocument(transfersServerID)
	raw, ok := waitForFrame(conn)
	if !ok {
		t.Fatal("a declaring agent never received the push")
	}
	var f streamFrame
	if err := json.Unmarshal(raw, &f); err != nil || f.Type != "transfer_config" {
		t.Fatalf("frame = %s (%v)", raw, err)
	}
	var got portal.AgentTransferDocumentDTO
	if err := json.Unmarshal(f.Data, &got); err != nil || got.ETag != "etag1" || got.Storage == nil {
		t.Fatalf("pushed doc = %s (%v)", f.Data, err)
	}

	// A failed derivation pushes nothing.
	srv.Portal = &fakePortalTransfers{err: errors.New("boom")}
	srv.PushTransferDocument(transfersServerID)
	if raw, ok := confirmNoFrameArrives(conn); ok {
		t.Fatalf("a failed derivation pushed: %s", raw)
	}
}

func TestGatewayDeclaresStorageTransfers(t *testing.T) {
	if storageTransfersFeature != "storage_transfers" {
		t.Fatalf("storageTransfersFeature = %q", storageTransfersFeature)
	}
	srv := NewTestServer()
	seedTestAgentToken(t, srv, "agt_features", transfersServerID, "features-secret")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, agentFeaturesRequest("features-secret", ""))
	var got agentFeaturesDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got.Features, "storage_transfers") {
		t.Fatalf("features = %v", got.Features)
	}
}

func TestIngestStorageCapsValidated(t *testing.T) {
	ctx := context.Background()
	ingest := func(srv *Server, storage, inventory string) {
		t.Helper()
		raw := `{"host":{"cpu_util_pct":1}`
		if storage != "" {
			raw += `,"storage":` + storage
		}
		if inventory != "" {
			raw += `,"storage_inventory":` + inventory
		}
		raw += `}`
		var req agentTelemetryRequest
		if err := json.Unmarshal([]byte(raw), &req); err != nil {
			t.Fatal(err)
		}
		if err := srv.ingestTelemetrySample(ctx, transfersServerID, req, json.RawMessage(raw)); err != nil {
			t.Fatalf("ingest: %v", err)
		}
	}
	caps := func(srv *Server) (string, bool) {
		c, ok, err := srv.Routes.TransferCapabilities(ctx, transfersServerID)
		if err != nil {
			t.Fatal(err)
		}
		return c.StorageJSON, ok
	}

	srv := NewTestServer()
	valid := `{"binaries_dir":true,"models_dir":false,"listen_port":8443,"listening":true,"tls":true,"hf_token_configured":false,"max_concurrent_transfers":2,"max_transfer_mbps":0}`
	ingest(srv, valid, "")
	if got, ok := caps(srv); !ok || got != valid {
		t.Fatalf("stored caps = %q ok=%v", got, ok)
	}

	for name, bad := range map[string]string{
		"port zero":        `{"listen_port":0,"max_concurrent_transfers":2}`,
		"port too big":     `{"listen_port":70000,"max_concurrent_transfers":2}`,
		"concurrency 0":    `{"listen_port":8443,"max_concurrent_transfers":0}`,
		"concurrency 17":   `{"listen_port":8443,"max_concurrent_transfers":17}`,
		"negative mbps":    `{"listen_port":8443,"max_concurrent_transfers":2,"max_transfer_mbps":-1}`,
		"not an object":    `"x"`,
		"wrong field type": `{"listen_port":"8443","max_concurrent_transfers":2}`,
	} {
		fresh := NewTestServer()
		ingest(fresh, bad, "")
		if got, ok := caps(fresh); ok {
			t.Fatalf("%s: invalid block stored as %q", name, got)
		}
	}

	// The inventory: bounded and cleaned, handed to the portal.
	rec := &inventoryRecorder{API: srv.Portal}
	srv.Portal = rec
	ingest(srv, "", `[{"package_id":"p1","files":[{"rel_path":"a/b.gguf","size":5},{"rel_path":"../x","size":1},{"rel_path":"c.gguf","size":-7}]},{"package_id":"","files":[]},{"package_id":"p1","files":[]}]`)
	if len(rec.calls) != 1 || len(rec.calls[0]) != 1 {
		t.Fatalf("inventory calls = %+v", rec.calls)
	}
	files := rec.calls[0][0].Files
	if len(files) != 2 || files[0].RelPath != "a/b.gguf" || files[1].Size != -1 {
		t.Fatalf("files = %+v", files)
	}
	// An empty inventory still arrives (it means "no packages").
	ingest(srv, "", `[]`)
	if len(rec.calls) != 2 || len(rec.calls[1]) != 0 {
		t.Fatalf("empty inventory calls = %+v", rec.calls)
	}
	// Over the file bound: ignored as a whole.
	var many strings.Builder
	many.WriteString(`[{"package_id":"big","files":[`)
	for i := range maxStorageFilesPerPackage + 1 {
		if i > 0 {
			many.WriteByte(',')
		}
		many.WriteString(`{"rel_path":"f.gguf","size":1}`)
	}
	many.WriteString(`]}]`)
	ingest(srv, "", many.String())
	if len(rec.calls) != 2 {
		t.Fatal("an oversized inventory was handed to the portal")
	}
	// Absent: untouched.
	ingest(srv, "", "")
	if len(rec.calls) != 2 {
		t.Fatal("an absent inventory reached the portal")
	}
}

type inventoryRecorder struct {
	portal.API
	calls [][]portal.StorageInventoryEntry
}

func (r *inventoryRecorder) RecordStorageInventory(_ context.Context, _ string, inv []portal.StorageInventoryEntry) error {
	r.calls = append(r.calls, inv)
	return nil
}

func TestStorageSweeperFailsSilentJob(t *testing.T) {
	srv := NewTestServer()
	seedTransferJob(t, srv, "job_s", transfersServerID)
	srv.sweepStorageOnce(context.Background(), time.Now().UTC().Add(portal.StorageJobSilentTimeout+time.Minute))
	j, _ := srv.Routes.StorageJob(context.Background(), "job_s")
	if j.State != routing.StorageJobFailed || j.ErrorCode != portal.StorageErrAgentSilent {
		t.Fatalf("job = %+v", j)
	}
}

func TestIngestInstallCapsValidated(t *testing.T) {
	ctx := context.Background()
	ingest := func(srv *Server, storage, install string) {
		t.Helper()
		raw := `{"host":{"cpu_util_pct":1}`
		if storage != "" {
			raw += `,"storage":` + storage
		}
		if install != "" {
			raw += `,"install":` + install
		}
		raw += `}`
		var req agentTelemetryRequest
		if err := json.Unmarshal([]byte(raw), &req); err != nil {
			t.Fatal(err)
		}
		if err := srv.ingestTelemetrySample(ctx, transfersServerID, req, json.RawMessage(raw)); err != nil {
			t.Fatalf("ingest: %v", err)
		}
	}
	caps := func(srv *Server) (routing.TransferCapabilities, bool) {
		c, ok, err := srv.Routes.TransferCapabilities(ctx, transfersServerID)
		if err != nil {
			t.Fatal(err)
		}
		return c, ok
	}

	srv := NewTestServer()
	valid := `{"binaries_dir":true,"models_dir":false,"max_concurrent_transfers":3}`
	ingest(srv, "", `{"models_dir":false,"binaries_dir":true,"max_concurrent_transfers":3,"extra":1}`)
	if c, ok := caps(srv); !ok || c.InstallJSON != valid || c.StorageJSON != "" {
		t.Fatalf("stored = %+v ok=%v, want canonical install only", c, ok)
	}

	// An absent block keeps the caps, and a storage-only report does not wipe
	// the install half (nor the other way round).
	storage := `{"binaries_dir":true,"models_dir":false,"listen_port":8443,"listening":true,"tls":true,"hf_token_configured":false,"max_concurrent_transfers":2,"max_transfer_mbps":0}`
	ingest(srv, storage, "")
	if c, _ := caps(srv); c.InstallJSON != valid || c.StorageJSON != storage {
		t.Fatalf("after a storage-only report = %+v", c)
	}
	ingest(srv, "", "")
	if c, _ := caps(srv); c.InstallJSON != valid || c.StorageJSON != storage {
		t.Fatalf("an absent block must keep the caps: %+v", c)
	}

	for name, bad := range map[string]string{
		"concurrency 0":    `{"binaries_dir":true,"max_concurrent_transfers":0}`,
		"concurrency 17":   `{"binaries_dir":true,"max_concurrent_transfers":17}`,
		"not an object":    `"x"`,
		"wrong field type": `{"binaries_dir":"yes","max_concurrent_transfers":2}`,
	} {
		fresh := NewTestServer()
		ingest(fresh, "", bad)
		if c, ok := caps(fresh); ok && c.InstallJSON != "" {
			t.Fatalf("%s: invalid block stored as %q", name, c.InstallJSON)
		}
	}
}

func TestPushTransferDocumentToTargetAgent(t *testing.T) {
	doc := portal.AgentTransferDocumentDTO{ETag: "etag-t", Target: &portal.AgentTargetSectionDTO{Copies: []portal.AgentCopyJobDTO{}}}
	srv := NewTestServer()
	srv.Portal = &fakePortalTransfers{doc: doc}
	conn := &agentStreamConn{out: make(chan []byte, agentStreamQueueCapacity)}
	srv.AgentStreams.add(transfersServerID, conn)

	srv.PushTransferDocument(transfersServerID)
	if raw, ok := confirmNoFrameArrives(conn); ok {
		t.Fatalf("an agent without either feature got a push: %s", raw)
	}
	srv.AgentFeatures.Set(transfersServerID, []string{portal.AgentFeatureStorageTarget})
	srv.PushTransferDocument(transfersServerID)
	raw, ok := waitForFrame(conn)
	if !ok {
		t.Fatal("a storage_target agent never received the push")
	}
	var f streamFrame
	if err := json.Unmarshal(raw, &f); err != nil || f.Type != "transfer_config" {
		t.Fatalf("frame = %s (%v)", raw, err)
	}
	var got portal.AgentTransferDocumentDTO
	if err := json.Unmarshal(f.Data, &got); err != nil || got.ETag != "etag-t" || got.Storage != nil || got.Target == nil {
		t.Fatalf("pushed doc = %s (%v)", f.Data, err)
	}
}

type capsRecorder struct {
	portal.API
	calls [][4]*string
}

func (r *capsRecorder) RecordTransferCapabilities(ctx context.Context, id string, st, in, mirror, mirrorClient *string) error {
	r.calls = append(r.calls, [4]*string{st, in, mirror, mirrorClient})
	return r.API.RecordTransferCapabilities(ctx, id, st, in, mirror, mirrorClient)
}

func TestIngestCapsOneCombinedCallPerSample(t *testing.T) {
	ctx := context.Background()
	srv := NewTestServer()
	rec := &capsRecorder{API: srv.Portal}
	srv.Portal = rec
	raw := `{"host":{"cpu_util_pct":1},"storage":{"binaries_dir":true,"listen_port":8443,"max_concurrent_transfers":2},"install":{"models_dir":true,"max_concurrent_transfers":3}}`
	var req agentTelemetryRequest
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := srv.ingestTelemetrySample(ctx, transfersServerID, req, json.RawMessage(raw)); err != nil {
			t.Fatal(err)
		}
	}
	if len(rec.calls) != 2 || rec.calls[0][0] == nil || rec.calls[0][1] == nil {
		t.Fatalf("calls = %+v, want one combined call per sample", rec.calls)
	}
}

func TestAgentTransfersHeldWhileDeclarationUnknownOrCopyUnderivable(t *testing.T) {
	srv := NewTestServer()
	seedTestAgentToken(t, srv, "agt_transfers", transfersServerID, "transfers-secret")
	fake := &fakePortalTransfers{doc: portal.AgentTransferDocumentDTO{ETag: "abc", AwaitsAgentFeatures: true}}
	srv.Portal = fake
	for name, tc := range map[string]struct {
		doc  portal.AgentTransferDocumentDTO
		code string
	}{
		"features unknown": {portal.AgentTransferDocumentDTO{ETag: "abc", AwaitsAgentFeatures: true}, "transfers.agent_features_pending"},
		"copy held":        {portal.AgentTransferDocumentDTO{ETag: "abc", AwaitsCopyDerivation: true}, "transfers.copy_derivation_pending"},
	} {
		fake.doc = tc.doc
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, transfersRequest(http.MethodGet, "/api/agent/v1/transfers", "transfers-secret", "", nil))
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "1" || rec.Header().Get("ETag") != "" || !strings.Contains(rec.Body.String(), tc.code) {
			t.Fatalf("%s: status %d, headers %v, body %s", name, rec.Code, rec.Header(), rec.Body.String())
		}
	}
	// The held document is not pushed either.
	srv.AgentFeatures.Set(transfersServerID, []string{portal.AgentFeatureStorageTarget})
	conn := &agentStreamConn{out: make(chan []byte, agentStreamQueueCapacity)}
	srv.AgentStreams.add(transfersServerID, conn)
	srv.PushTransferDocument(transfersServerID)
	if raw, ok := confirmNoFrameArrives(conn); ok {
		t.Fatalf("a held document was pushed: %s", raw)
	}
}

type transferDocOverride struct {
	portal.API
	doc portal.AgentTransferDocumentDTO
}

func (o *transferDocOverride) AgentTransferDocument(context.Context, string) (portal.AgentTransferDocumentDTO, error) {
	return o.doc, nil
}

// The first sample after a gateway start makes the declaration known and
// pushes the transfer document that was held until then; a repeat does not,
// a flip of storage_target does.
func TestIngestPushesTransferDocumentWhenDeclarationBecomesKnown(t *testing.T) {
	ctx := context.Background()
	srv := NewTestServer()
	srv.Portal = &transferDocOverride{API: srv.Portal, doc: portal.AgentTransferDocumentDTO{ETag: "etag-k", Target: &portal.AgentTargetSectionDTO{Copies: []portal.AgentCopyJobDTO{}}}}
	conn := &agentStreamConn{out: make(chan []byte, agentStreamQueueCapacity)}
	srv.AgentStreams.add(transfersServerID, conn)
	sample := func(features string) {
		raw := `{"host":{"cpu_util_pct":1},"capabilities":{"features":` + features + `}}`
		var req agentTelemetryRequest
		if err := json.Unmarshal([]byte(raw), &req); err != nil {
			t.Fatal(err)
		}
		if err := srv.ingestTelemetrySample(ctx, transfersServerID, req, json.RawMessage(raw)); err != nil {
			t.Fatal(err)
		}
	}
	sample(`["storage_target"]`)
	if _, ok := waitForFrame(conn); !ok {
		t.Fatal("the sample that made the declaration known did not push the transfer document")
	}
	sample(`["storage_target"]`)
	if raw, ok := confirmNoFrameArrives(conn); ok {
		t.Fatalf("an unchanged declaration pushed: %s", raw)
	}
	sample(`["storage_target","storage_role"]`)
	if _, ok := waitForFrame(conn); !ok {
		t.Fatal("a storage_role flip did not push")
	}
}

func TestValidInstallCapsTargets(t *testing.T) {
	wsl := func(name, platform, helper string) string {
		return `{"target":"` + name + `","platform":"` + platform + `","helper":"` + helper + `","last_status":"ok","allow_scripts":true,"total_bytes":10,"free_bytes":5}`
	}
	native := `{"target":"native","platform":"windows-x86_64"}`
	block := func(platform string, targets ...string) json.RawMessage {
		return json.RawMessage(`{"binaries_dir":true,"max_concurrent_transfers":2,"platform":"` + platform + `","allow_scripts":true,"targets":[` + strings.Join(targets, ",") + `]}`)
	}
	c, ok := validInstallCaps(block("windows-x86_64", native, wsl("wsl:Ubuntu-24.04", "linux-x86_64", "ok"), wsl("wsl:Debian", "", "stopped")))
	if !ok || c.Platform != "windows-x86_64" || !c.AllowScripts || len(c.Targets) != 3 {
		t.Fatalf("valid = %+v, %v", c, ok)
	}
	w := c.Targets[1]
	if w.Target != "wsl:Ubuntu-24.04" || w.Platform != "linux-x86_64" || w.Helper != "ok" || w.LastStatus != "ok" || !w.AllowScripts || w.TotalBytes == nil || *w.FreeBytes != 5 {
		t.Fatalf("wsl row = %+v", w)
	}

	ten := make([]string, 0, 10)
	ten = append(ten, native)
	for i := range 9 {
		ten = append(ten, wsl("wsl:d"+string(rune('a'+i)), "linux-x86_64", "ok"))
	}
	for name, raw := range map[string]json.RawMessage{
		"ten targets":      block("windows-x86_64", ten...),
		"bad distro":       block("windows-x86_64", native, wsl("wsl:-x", "linux-x86_64", "ok")),
		"long distro":      block("windows-x86_64", native, wsl("wsl:"+strings.Repeat("a", 65), "linux-x86_64", "ok")),
		"no prefix":        block("windows-x86_64", native, wsl("Ubuntu", "linux-x86_64", "ok")),
		"bad platform":     block("windows-x86_64", native, wsl("wsl:Ubuntu", "linux-riscv64", "ok")),
		"bad helper":       block("windows-x86_64", native, wsl("wsl:Ubuntu", "linux-x86_64", "fine")),
		"no helper":        block("windows-x86_64", native, wsl("wsl:Ubuntu", "linux-x86_64", "")),
		"duplicate target": block("windows-x86_64", native, wsl("wsl:Ubuntu", "linux-x86_64", "ok"), wsl("wsl:Ubuntu", "linux-x86_64", "ok")),
		"two natives":      block("windows-x86_64", native, native),
		"no native":        block("windows-x86_64", wsl("wsl:Ubuntu", "linux-x86_64", "ok")),
		"native helper":    block("windows-x86_64", `{"target":"native","platform":"windows-x86_64","helper":"ok"}`),
	} {
		c, ok := validInstallCaps(raw)
		if !ok || c.Targets != nil || c.MaxConcurrentTransfers != 2 || !c.BinariesDir || c.Platform != "windows-x86_64" {
			t.Fatalf("%s: targets must be dropped, the block kept: %+v, %v", name, c, ok)
		}
	}
	// An unknown host platform is kept as unknown, never dropping the block.
	if c, ok := validInstallCaps(block("plan9-mips", `{"target":"native","platform":"plan9-mips"}`)); !ok || c.Platform != "" || c.Targets != nil {
		t.Fatalf("unknown platform = %+v, %v", c, ok)
	}
	// The canonical document keeps the new fields.
	doc := capabilityDoc("srv", "install", ptrRaw(block("windows-x86_64", native, wsl("wsl:Ubuntu", "linux-x86_64", "ok"))), validInstallCaps)
	if doc == nil || !strings.Contains(*doc, `"targets":[{"target":"native"`) || !strings.Contains(*doc, `"platform":"windows-x86_64"`) {
		t.Fatalf("canonical = %v", doc)
	}
}

func ptrRaw(r json.RawMessage) *json.RawMessage { return &r }

func TestValidTransferPhaseScripting(t *testing.T) {
	if !portal.ValidTransferPhase("scripting") {
		t.Fatal("scripting is a valid phase")
	}
	var reg storageProgressRegistry
	now := time.Now()
	reg.Set("srv", portal.AgentTransferJobReport{JobID: "j", Phase: "scripting", ScriptLog: "secret output"}, now)
	p, ok := reg.Get("j")
	if !ok || p.Phase != "scripting" {
		t.Fatalf("progress = %+v, %v", p, ok)
	}
	if raw, _ := json.Marshal(p); strings.Contains(string(raw), "secret output") {
		t.Fatalf("the progress overlay must not carry the script log: %s", raw)
	}
}
