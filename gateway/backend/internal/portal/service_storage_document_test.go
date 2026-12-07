// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/routing"
	"strings"
	"testing"
	"time"
)

var storageDocNow = time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

type storageDocEnv struct {
	svc     *Service
	routes  *routing.MemoryStore
	changed []string
}

func newStorageDocEnv(t *testing.T) *storageDocEnv {
	t.Helper()
	routes := routing.NewMemoryStore()
	env := &storageDocEnv{routes: routes}
	env.svc = NewService(ServiceDeps{Routes: routes, SettingsVolatile: true, Clock: func() time.Time { return storageDocNow }})
	env.svc.SetTransferDocumentChangedHook(func(id string) { env.changed = append(env.changed, id) })
	for _, id := range []string{"srv_s", "srv_t"} {
		if err := routes.CreateAIServer(context.Background(), routing.AIServer{ID: id, Name: id, Domain: id + ".test", Roles: []string{routing.ServerRoleStorage}, Status: routing.ServerStatusActive, CreatedAt: storageDocNow, UpdatedAt: storageDocNow}); err != nil {
			t.Fatalf("CreateAIServer: %v", err)
		}
	}
	return env
}

func (e *storageDocEnv) job(t *testing.T, id, kind, state, source string, snap StorageJobSnapshot, secret string) {
	t.Helper()
	raw, _ := json.Marshal(snap)
	sealed := ""
	if secret != "" {
		var err error
		if sealed, err = e.svc.sealSecret(secret); err != nil {
			t.Fatal(err)
		}
	}
	started := storageDocNow
	j := routing.StorageJob{ID: id, Kind: kind, State: state, SourceServerID: source, PackageID: snap.ID, PackageSnapshot: string(raw), SecretSealed: sealed, CreatedAt: storageDocNow}
	if state == routing.StorageJobRunning {
		j.StartedAt = &started
	}
	if err := e.routes.CreateStorageJob(context.Background(), j); err != nil {
		t.Fatalf("CreateStorageJob: %v", err)
	}
}

func modelSnap(id string) StorageJobSnapshot {
	return StorageJobSnapshot{
		ID: id, Kind: "model", Category: "chat", Name: "llama", Version: "",
		Files:    []StorageSnapshotFile{{RelPath: "a.gguf", Size: 10, SHA256: strings.Repeat("a", 64)}, {RelPath: "b.gguf", Size: 20}},
		HFRepo:   "org/repo",
		HFCommit: strings.Repeat("c", 40),
		HFFiles:  []AgentHFFileSpecDTO{{Path: "a.gguf", RelPath: "a.gguf", Size: 10}},
	}
}

func TestAgentTransferDocumentDerivesStorageEntries(t *testing.T) {
	e := newStorageDocEnv(t)
	e.job(t, "job_up", routing.StorageJobUpload, routing.StorageJobRunning, "srv_s", modelSnap("pkg_1"), "topsecret")
	e.job(t, "job_hfq", routing.StorageJobHFImport, routing.StorageJobQueued, "srv_s", modelSnap("pkg_2"), "")
	e.job(t, "job_hf", routing.StorageJobHFImport, routing.StorageJobRunning, "srv_s", modelSnap("pkg_3"), "")
	e.job(t, "job_del", routing.StorageJobStorageDelete, routing.StorageJobRunning, "srv_s", modelSnap("pkg_4"), "")
	e.job(t, "job_other", routing.StorageJobUpload, routing.StorageJobRunning, "srv_t", modelSnap("pkg_5"), "other")

	doc, err := e.svc.AgentTransferDocument(context.Background(), "srv_s")
	if err != nil {
		t.Fatal(err)
	}
	sec := doc.Storage
	if sec == nil || len(sec.Uploads) != 1 || len(sec.HFImports) != 1 || len(sec.Deletes) != 1 || len(sec.HFLists) != 0 {
		t.Fatalf("storage section = %+v", sec)
	}
	up := sec.Uploads[0]
	sum := sha256.Sum256([]byte("topsecret"))
	if up.JobID != "job_up" || up.SecretSHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("upload = %+v", up)
	}
	if up.ExpectedSHA256["a.gguf"] != strings.Repeat("a", 64) || len(up.ExpectedSHA256) != 1 {
		t.Fatalf("expected hashes = %v", up.ExpectedSHA256)
	}
	if len(up.Package.Files) != 2 || up.Package.Files[0].SHA256 != "" {
		t.Fatalf("package files = %+v", up.Package.Files)
	}
	if sec.HFImports[0].JobID != "job_hf" || sec.HFImports[0].Repo != "org/repo" || len(sec.HFImports[0].Files) != 1 {
		t.Fatalf("hf import = %+v", sec.HFImports[0])
	}
	if sec.Deletes[0] != (AgentPackageDeleteDTO{JobID: "job_del", PackageID: "pkg_4"}) {
		t.Fatalf("delete = %+v", sec.Deletes[0])
	}
	raw, _ := json.Marshal(doc)
	if strings.Contains(string(raw), "topsecret") || strings.Contains(string(raw), `"target"`) {
		t.Fatalf("document leaks: %s", raw)
	}
	if !strings.Contains(string(raw), `"hf_lists":[]`) {
		t.Fatalf("hf_lists must be an empty array: %s", raw)
	}
}

func TestAgentTransferDocumentNoStorageSectionForAIOnlyServer(t *testing.T) {
	e := newStorageDocEnv(t)
	if err := e.routes.CreateAIServer(context.Background(), routing.AIServer{ID: "srv_ai", Name: "ai", Domain: "ai.test", Status: routing.ServerStatusActive, CreatedAt: storageDocNow, UpdatedAt: storageDocNow}); err != nil {
		t.Fatal(err)
	}
	doc, err := e.svc.AgentTransferDocument(context.Background(), "srv_ai")
	if err != nil || doc.Storage != nil || doc.ETag == "" {
		t.Fatalf("doc = %+v, err = %v", doc, err)
	}
}

func TestAgentTransferDocumentETagStable(t *testing.T) {
	e := newStorageDocEnv(t)
	e.job(t, "job_up", routing.StorageJobUpload, routing.StorageJobRunning, "srv_s", modelSnap("pkg_1"), "s1")
	a, _ := e.svc.AgentTransferDocument(context.Background(), "srv_s")
	b, _ := e.svc.AgentTransferDocument(context.Background(), "srv_s")
	if a.ETag == "" || a.ETag != b.ETag {
		t.Fatalf("etags = %q, %q", a.ETag, b.ETag)
	}
	e.job(t, "job_del", routing.StorageJobStorageDelete, routing.StorageJobRunning, "srv_s", modelSnap("pkg_4"), "")
	c, _ := e.svc.AgentTransferDocument(context.Background(), "srv_s")
	if c.ETag == a.ETag {
		t.Fatal("etag did not change with the document")
	}
	if agentTransferDocumentETag(c) != c.ETag {
		t.Fatal("etag is not the digest of the document with etag blanked")
	}
}

type failingActiveJobsStore struct {
	*routing.MemoryStore
}

func (failingActiveJobsStore) ActiveStorageJobs(context.Context) ([]routing.StorageJob, error) {
	return nil, errors.New("boom")
}

func TestAgentTransferDocumentStoreErrorIsError(t *testing.T) {
	e := newStorageDocEnv(t)
	svc := NewService(ServiceDeps{Routes: failingActiveJobsStore{e.routes}, SettingsVolatile: true})
	doc, err := svc.AgentTransferDocument(context.Background(), "srv_s")
	if err == nil || doc.ETag != "" || doc.Storage != nil {
		t.Fatalf("doc = %+v, err = %v", doc, err)
	}
}

func TestRecordTransferReportIgnoresForeignAndFinishedJobs(t *testing.T) {
	e := newStorageDocEnv(t)
	ctx := context.Background()
	e.job(t, "job_mine", routing.StorageJobUpload, routing.StorageJobRunning, "srv_s", modelSnap("pkg_1"), "x")
	e.job(t, "job_foreign", routing.StorageJobUpload, routing.StorageJobRunning, "srv_t", modelSnap("pkg_2"), "x")
	e.job(t, "job_done", routing.StorageJobUpload, routing.StorageJobRunning, "srv_s", modelSnap("pkg_3"), "x")
	if err := e.routes.FinishStorageJob(ctx, "job_done", routing.StorageJobFailed, storageDocNow, "x", "y", ""); err != nil {
		t.Fatal(err)
	}
	rep := AgentTransferReport{Jobs: []AgentTransferJobReport{
		{JobID: "job_mine", Phase: "done", Result: &AgentTransferJobResult{Path: "p"}},
		{JobID: "job_foreign", Phase: "done"},
		{JobID: "job_done", Phase: "done"},
		{JobID: "job_unknown", Phase: "done"},
	}}
	if err := e.svc.RecordTransferReport(ctx, "srv_s", rep); err != nil {
		t.Fatal(err)
	}
	get := func(id string) routing.StorageJob {
		j, err := e.routes.StorageJob(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	if j := get("job_mine"); j.State != routing.StorageJobDone || !strings.Contains(j.ResultJSON, `"path":"p"`) {
		t.Fatalf("mine = %+v", j)
	}
	if j := get("job_foreign"); j.State != routing.StorageJobRunning {
		t.Fatalf("foreign job finished: %+v", j)
	}
	if j := get("job_done"); j.State != routing.StorageJobFailed || j.ErrorCode != "x" {
		t.Fatalf("finished job rewritten: %+v", j)
	}
	if len(e.changed) != 1 || e.changed[0] != "srv_s" {
		t.Fatalf("hook calls = %v", e.changed)
	}
	// A failed phase without a code gets the generic code; progress phases do nothing.
	e.job(t, "job_f", routing.StorageJobHFImport, routing.StorageJobRunning, "srv_s", modelSnap("pkg_6"), "")
	e.job(t, "job_p", routing.StorageJobHFImport, routing.StorageJobRunning, "srv_s", modelSnap("pkg_7"), "")
	err := e.svc.RecordTransferReport(ctx, "srv_s", AgentTransferReport{Jobs: []AgentTransferJobReport{
		{JobID: "job_f", Phase: "failed"}, {JobID: "job_p", Phase: "transferring"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if j := get("job_f"); j.State != routing.StorageJobFailed || j.ErrorCode != "job.failed" {
		t.Fatalf("failed = %+v", j)
	}
	if j := get("job_p"); j.State != routing.StorageJobRunning {
		t.Fatalf("progress finished the job: %+v", j)
	}
}

func TestSweepFailsSilentJob(t *testing.T) {
	e := newStorageDocEnv(t)
	ctx := context.Background()
	e.job(t, "job_hf", routing.StorageJobHFImport, routing.StorageJobRunning, "srv_s", modelSnap("pkg_1"), "")
	state := func() string {
		j, _ := e.routes.StorageJob(ctx, "job_hf")
		return j.State
	}
	none := func(string) (time.Time, bool) { return time.Time{}, false }
	e.svc.SweepStorageJobs(ctx, storageDocNow.Add(StorageJobSilentTimeout-time.Second), none)
	if state() != routing.StorageJobRunning {
		t.Fatal("failed before the timeout")
	}
	// A report resets the clock.
	e.svc.SweepStorageJobs(ctx, storageDocNow.Add(StorageJobSilentTimeout+time.Second), func(string) (time.Time, bool) { return storageDocNow.Add(5 * time.Minute), true })
	if state() != routing.StorageJobRunning {
		t.Fatal("failed despite a recent report")
	}
	e.svc.SweepStorageJobs(ctx, storageDocNow.Add(StorageJobSilentTimeout+time.Second), none)
	j, _ := e.routes.StorageJob(ctx, "job_hf")
	if j.State != routing.StorageJobFailed || j.ErrorCode != StorageErrAgentSilent {
		t.Fatalf("job = %+v", j)
	}
	if len(e.changed) != 1 {
		t.Fatalf("hook calls = %v", e.changed)
	}
}

func TestSweepExpiresIdleUpload(t *testing.T) {
	e := newStorageDocEnv(t)
	ctx := context.Background()
	e.job(t, "job_up", routing.StorageJobUpload, routing.StorageJobRunning, "srv_s", modelSnap("pkg_1"), "s")
	none := func(string) (time.Time, bool) { return time.Time{}, false }
	// The agent's reports do not keep an upload alive: only chunks do.
	reported := func(string) (time.Time, bool) { return storageDocNow.Add(23 * time.Hour), true }
	e.svc.SweepStorageJobs(ctx, storageDocNow.Add(StorageUploadIdleTimeout-time.Second), none)
	j, _ := e.routes.StorageJob(ctx, "job_up")
	if j.State != routing.StorageJobRunning {
		t.Fatal("expired before the idle timeout (a silent agent must not fail an upload)")
	}
	e.svc.NoteUploadChunk("job_up", storageDocNow.Add(20*time.Hour))
	e.svc.SweepStorageJobs(ctx, storageDocNow.Add(StorageUploadIdleTimeout+time.Second), reported)
	j, _ = e.routes.StorageJob(ctx, "job_up")
	if j.State != routing.StorageJobRunning {
		t.Fatal("expired although a chunk arrived 20 h in")
	}
	e.svc.SweepStorageJobs(ctx, storageDocNow.Add(20*time.Hour+StorageUploadIdleTimeout+time.Second), none)
	j, _ = e.routes.StorageJob(ctx, "job_up")
	if j.State != routing.StorageJobFailed || j.ErrorCode != StorageErrUploadExpired {
		t.Fatalf("job = %+v", j)
	}
}

func TestRecordTransferCapabilitiesWritesOnlyOnChange(t *testing.T) {
	e := newStorageDocEnv(t)
	ctx := context.Background()
	first := `{"binaries_dir":true,"models_dir":false,"listen_port":8443}`
	if err := e.svc.RecordTransferCapabilities(ctx, "srv_s", &first, nil); err != nil {
		t.Fatal(err)
	}
	caps, ok, _ := e.routes.TransferCapabilities(ctx, "srv_s")
	if !ok || caps.StorageJSON != first {
		t.Fatalf("caps = %+v ok=%v", caps, ok)
	}
	at := caps.UpdatedAt
	// Unchanged: no write (UpdatedAt stays) even though the clock is the same;
	// prove it by tampering with the row and seeing it left alone.
	tampered := `{"tampered":true}`
	if err := e.routes.UpsertTransferCapabilities(ctx, "srv_s", &tampered, nil, at); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.RecordTransferCapabilities(ctx, "srv_s", &first, nil); err != nil {
		t.Fatal(err)
	}
	if caps, _, _ = e.routes.TransferCapabilities(ctx, "srv_s"); caps.StorageJSON != tampered {
		t.Fatal("an unchanged document was written again")
	}
	second := `{"binaries_dir":true,"models_dir":true,"listen_port":8443}`
	if err := e.svc.RecordTransferCapabilities(ctx, "srv_s", &second, nil); err != nil {
		t.Fatal(err)
	}
	if caps, _, _ = e.routes.TransferCapabilities(ctx, "srv_s"); caps.StorageJSON != second {
		t.Fatal("a changed document was not written")
	}
}

func TestStorageStatusEffective(t *testing.T) {
	e := newStorageDocEnv(t)
	ctx := context.Background()
	srv, _ := e.routes.AIServerByID(ctx, "srv_s")
	caps := `{"binaries_dir":true,"models_dir":false,"listen_port":8443,"listening":true,"tls":true,"hf_token_configured":true,"max_concurrent_transfers":3,"max_transfer_mbps":50}`
	if err := e.routes.UpsertTransferCapabilities(ctx, "srv_s", &caps, nil, storageDocNow); err != nil {
		t.Fatal(err)
	}
	// Not declared: not effective.
	if st := e.svc.storageStatus(ctx, srv); st.Effective || st.Declared || !st.BinariesDir || st.ListenPort != 8443 {
		t.Fatalf("undeclared = %+v", st)
	}
	e.svc.agentFeatures = fakeAgentFeatures{"srv_s": {AgentFeatureStorageRole}}
	st := e.svc.storageStatus(ctx, srv)
	if !st.Effective || !st.Declared || !st.TLS || !st.HFTokenConfigured || st.MaxConcurrentTransfers != 3 || st.MaxTransferMbps != 50 {
		t.Fatalf("declared = %+v", st)
	}
	// Neither directory: not effective.
	none := `{"binaries_dir":false,"models_dir":false}`
	_ = e.routes.UpsertTransferCapabilities(ctx, "srv_s", &none, nil, storageDocNow)
	if st := e.svc.storageStatus(ctx, srv); st.Effective {
		t.Fatalf("no dirs = %+v", st)
	}
	// An AI-only server has no storage status.
	srv.Roles = []string{routing.ServerRoleAI}
	if st := e.svc.storageStatus(ctx, srv); st != (StorageAgentStatusDTO{}) {
		t.Fatalf("ai-only = %+v", st)
	}
}
