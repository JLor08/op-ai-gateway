// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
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
		// An upload's done result must name exactly its snapshot's files
		// (recordUploadOutcome); Path rides along into the stored result.
		{JobID: "job_mine", Phase: "done", Result: &AgentTransferJobResult{Path: "p", Files: []AgentFileSpecDTO{
			{RelPath: "a.gguf", Size: 10, SHA256: strings.Repeat("a", 64)}, {RelPath: "b.gguf", Size: 20, SHA256: strings.Repeat("b", 64)},
		}}},
		{JobID: "job_foreign", Phase: "done"},
		{JobID: "job_done", Phase: "done"},
		{JobID: "job_unknown", Phase: "done"},
	}}
	accepted, err := e.svc.RecordTransferReport(ctx, "srv_s", rep)
	if err != nil {
		t.Fatal(err)
	}
	if len(accepted) != 1 || accepted[0].JobID != "job_mine" {
		t.Fatalf("accepted = %+v", accepted)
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
	accepted, err = e.svc.RecordTransferReport(ctx, "srv_s", AgentTransferReport{Jobs: []AgentTransferJobReport{
		{JobID: "job_f", Phase: "failed"}, {JobID: "job_p", Phase: "transferring"},
	}})
	if err != nil || len(accepted) != 2 {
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
	if err := e.svc.RecordTransferCapabilities(ctx, "srv_s", &first, nil, nil, nil); err != nil {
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
	if err := e.routes.UpsertTransferCapabilities(ctx, "srv_s", &tampered, nil, nil, nil, at); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.RecordTransferCapabilities(ctx, "srv_s", &first, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if caps, _, _ = e.routes.TransferCapabilities(ctx, "srv_s"); caps.StorageJSON != tampered {
		t.Fatal("an unchanged document was written again")
	}
	second := `{"binaries_dir":true,"models_dir":true,"listen_port":8443}`
	if err := e.svc.RecordTransferCapabilities(ctx, "srv_s", &second, nil, nil, nil); err != nil {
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
	if err := e.routes.UpsertTransferCapabilities(ctx, "srv_s", &caps, nil, nil, nil, storageDocNow); err != nil {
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
	_ = e.routes.UpsertTransferCapabilities(ctx, "srv_s", &none, nil, nil, nil, storageDocNow)
	if st := e.svc.storageStatus(ctx, srv); st.Effective {
		t.Fatalf("no dirs = %+v", st)
	}
	// An AI-only server has no storage status.
	srv.Roles = []string{routing.ServerRoleAI}
	if st := e.svc.storageStatus(ctx, srv); st != (StorageAgentStatusDTO{}) {
		t.Fatalf("ai-only = %+v", st)
	}
}

func TestSweepNeverMeasuresFromBeforeProcessStart(t *testing.T) {
	e := newStorageDocEnv(t)
	ctx := context.Background()
	processStart := storageDocNow.Add(2 * time.Hour)
	e.svc.storage.processStart = processStart
	// started_at is storageDocNow: 2 h before the process started.
	e.job(t, "job_hf", routing.StorageJobHFImport, routing.StorageJobRunning, "srv_s", modelSnap("pkg_1"), "")
	e.job(t, "job_up", routing.StorageJobUpload, routing.StorageJobRunning, "srv_s", modelSnap("pkg_2"), "s")
	none := func(string) (time.Time, bool) { return time.Time{}, false }
	state := func(id string) string {
		j, _ := e.routes.StorageJob(ctx, id)
		return j.State
	}
	e.svc.SweepStorageJobs(ctx, processStart.Add(9*time.Minute), none)
	if state("job_hf") != routing.StorageJobRunning {
		t.Fatal("job failed 9 min after process start")
	}
	e.svc.SweepStorageJobs(ctx, processStart.Add(StorageJobSilentTimeout+time.Second), none)
	if state("job_hf") != routing.StorageJobFailed {
		t.Fatal("job survived a full timeout of watched silence")
	}
	// An upload started 2 h before process start is not expired by the restart.
	e.svc.SweepStorageJobs(ctx, processStart.Add(StorageUploadIdleTimeout-time.Second), none)
	if state("job_up") != routing.StorageJobRunning {
		t.Fatal("upload expired before a full idle timeout of watched silence")
	}
	e.svc.SweepStorageJobs(ctx, processStart.Add(StorageUploadIdleTimeout+time.Second), none)
	if state("job_up") != routing.StorageJobFailed {
		t.Fatal("upload never expired")
	}
}

func TestClampTextIsRuneSafe(t *testing.T) {
	in := strings.Repeat("a", 511) + "ä" // the 2-byte rune straddles byte 512
	got := clampText(in, 512)
	if len(got) != 511 || !utf8.ValidString(got) {
		t.Fatalf("clamped = %d bytes, valid=%v", len(got), utf8.ValidString(got))
	}
	if clampText("héllo", 512) != "héllo" {
		t.Fatal("short text changed")
	}
	e := newStorageDocEnv(t)
	e.job(t, "job_f", routing.StorageJobHFImport, routing.StorageJobRunning, "srv_s", modelSnap("pkg_1"), "")
	_, err := e.svc.RecordTransferReport(context.Background(), "srv_s", AgentTransferReport{Jobs: []AgentTransferJobReport{
		{JobID: "job_f", Phase: "failed", ErrorCode: "x", ErrorMessage: in + in},
	}})
	if err != nil {
		t.Fatal(err)
	}
	j, _ := e.routes.StorageJob(context.Background(), "job_f")
	if !utf8.ValidString(j.ErrorMessage) || len(j.ErrorMessage) > 512 {
		t.Fatalf("stored message invalid or too long: %d", len(j.ErrorMessage))
	}
}

func TestSetServerRolesPushesDocumentOnStorageChange(t *testing.T) {
	e := newStorageDocEnv(t)
	ctx := context.Background()
	if err := e.routes.CreateAIServer(ctx, routing.AIServer{ID: "srv_r", Name: "r", Domain: "r.test", Status: routing.ServerStatusActive, CreatedAt: storageDocNow, UpdatedAt: storageDocNow}); err != nil {
		t.Fatal(err)
	}
	admin := auth.Token{Scopes: []string{"admin", "system"}}
	if _, err := e.svc.SetServerRoles(ctx, admin, "srv_r", []string{"ai", "storage"}); err != nil {
		t.Fatalf("add storage: %v", err)
	}
	if len(e.changed) != 1 || e.changed[0] != "srv_r" {
		t.Fatalf("hook calls after add = %v", e.changed)
	}
	if _, err := e.svc.SetServerRoles(ctx, admin, "srv_r", []string{"ai", "storage"}); err != nil {
		t.Fatal(err)
	}
	if len(e.changed) != 1 {
		t.Fatalf("unchanged roles pushed: %v", e.changed)
	}
	if _, err := e.svc.SetServerRoles(ctx, admin, "srv_r", []string{"ai"}); err != nil {
		t.Fatalf("remove storage: %v", err)
	}
	if len(e.changed) != 2 {
		t.Fatalf("hook calls after remove = %v", e.changed)
	}
}

func TestAgentTransferDocumentFailsJobWithBadSnapshot(t *testing.T) {
	e := newStorageDocEnv(t)
	ctx := context.Background()
	e.job(t, "job_ok", routing.StorageJobStorageDelete, routing.StorageJobRunning, "srv_s", modelSnap("pkg_ok"), "")
	bad := routing.StorageJob{ID: "job_bad", Kind: routing.StorageJobHFImport, State: routing.StorageJobRunning, SourceServerID: "srv_s", PackageSnapshot: "{not json", CreatedAt: storageDocNow, StartedAt: &storageDocNow}
	if err := e.routes.CreateStorageJob(ctx, bad); err != nil {
		t.Fatal(err)
	}
	doc, err := e.svc.AgentTransferDocument(ctx, "srv_s")
	if err != nil || doc.Storage == nil || len(doc.Storage.Deletes) != 1 || len(doc.Storage.HFImports) != 0 {
		t.Fatalf("doc = %+v err = %v", doc, err)
	}
	j, _ := e.routes.StorageJob(ctx, "job_bad")
	if j.State != routing.StorageJobFailed || j.ErrorCode != StorageErrSnapshotInvalid {
		t.Fatalf("job = %+v", j)
	}
	if len(e.changed) != 1 || e.changed[0] != "srv_s" {
		t.Fatalf("hook calls = %v", e.changed)
	}
}

func TestAgentTransferDocumentUnopenableSecretIsError(t *testing.T) {
	e := newStorageDocEnv(t)
	snap, _ := json.Marshal(modelSnap("pkg_1"))
	err := e.routes.CreateStorageJob(context.Background(), routing.StorageJob{
		ID: "job_up", Kind: routing.StorageJobUpload, State: routing.StorageJobRunning, SourceServerID: "srv_s",
		PackageSnapshot: string(snap), SecretSealed: "garbage-not-sealed", CreatedAt: storageDocNow, StartedAt: &storageDocNow,
	})
	if err != nil {
		t.Fatal(err)
	}
	doc, err := e.svc.AgentTransferDocument(context.Background(), "srv_s")
	if err == nil || doc.ETag != "" || doc.Storage != nil {
		t.Fatalf("doc = %+v err = %v", doc, err)
	}
}

type failingServerStore struct{ *routing.MemoryStore }

func (failingServerStore) AIServerByID(context.Context, string) (routing.AIServer, error) {
	return routing.AIServer{}, errors.New("boom")
}

func TestAgentTransferDocumentServerLookupErrorIsError(t *testing.T) {
	e := newStorageDocEnv(t)
	svc := NewService(ServiceDeps{Routes: failingServerStore{e.routes}, SettingsVolatile: true})
	doc, err := svc.AgentTransferDocument(context.Background(), "srv_s")
	if err == nil || doc.ETag != "" {
		t.Fatalf("doc = %+v err = %v", doc, err)
	}
}

func TestSweepPrunesChunkTimesOfFinishedJobs(t *testing.T) {
	e := newStorageDocEnv(t)
	e.svc.NoteUploadChunk("job_gone", storageDocNow)
	e.svc.SweepStorageJobs(context.Background(), storageDocNow, nil)
	if _, ok := e.svc.lastUploadChunk("job_gone"); ok {
		t.Fatal("chunk time of a job that is not running was kept")
	}
}

func TestStorageTargetStatus(t *testing.T) {
	e := newStorageDocEnv(t)
	ctx := context.Background()
	srv, _ := e.routes.AIServerByID(ctx, "srv_t")
	if st := e.svc.storageTargetStatus(ctx, srv); st != (StorageTargetStatusDTO{}) {
		t.Fatalf("no report = %+v", st)
	}
	install := `{"binaries_dir":false,"models_dir":true,"max_concurrent_transfers":4}`
	if err := e.svc.RecordTransferCapabilities(ctx, "srv_t", nil, &install, nil, nil); err != nil {
		t.Fatal(err)
	}
	// Reported but not declared.
	if st := e.svc.storageTargetStatus(ctx, srv); st.Declared || !st.ModelsDir || st.BinariesDir || st.MaxConcurrentTransfers != 4 {
		t.Fatalf("undeclared = %+v", st)
	}
	e.svc.agentFeatures = fakeAgentFeatures{"srv_t": {AgentFeatureStorageTarget}}
	if st := e.svc.storageTargetStatus(ctx, srv); !st.Declared || !st.ModelsDir || st.MaxConcurrentTransfers != 4 {
		t.Fatalf("declared = %+v", st)
	}
	// A storage-only report leaves the install half alone.
	storage := `{"binaries_dir":true,"models_dir":false,"listen_port":8443}`
	if err := e.svc.RecordTransferCapabilities(ctx, "srv_t", &storage, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if st := e.svc.storageTargetStatus(ctx, srv); st.MaxConcurrentTransfers != 4 {
		t.Fatalf("storage report wiped install caps: %+v", st)
	}
	// An ai-only server (a target without the storage role) gets a document
	// with an ETag but no storage section; the target section stays absent
	// until copies are derived.
	if err := e.routes.CreateAIServer(ctx, routing.AIServer{ID: "srv_a", Name: "a", Domain: "a.test", Roles: []string{routing.ServerRoleAI}, Status: routing.ServerStatusActive, CreatedAt: storageDocNow, UpdatedAt: storageDocNow}); err != nil {
		t.Fatal(err)
	}
	e.svc.agentFeatures.(fakeAgentFeatures)["srv_a"] = []string{} // declared, nothing
	doc, err := e.svc.AgentTransferDocument(ctx, "srv_a")
	if err != nil || doc.ETag == "" || doc.Storage != nil || doc.Target != nil {
		t.Fatalf("doc = %+v, %v", doc, err)
	}
}

func TestRecordTransferCapabilitiesDedupsPerBlock(t *testing.T) {
	e := newStorageDocEnv(t)
	ctx := context.Background()
	st := `{"binaries_dir":true,"models_dir":false,"listen_port":8443}`
	in := `{"binaries_dir":false,"models_dir":true,"max_concurrent_transfers":4}`
	rec := func(a, b *string) {
		t.Helper()
		if err := e.svc.RecordTransferCapabilities(ctx, "srv_s", a, b, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	// writes counts upserts by tampering with the row and seeing whether it is restored.
	tamper := func() {
		t.Helper()
		x, y := `{"t":1}`, `{"t":2}`
		_ = e.routes.UpsertTransferCapabilities(ctx, "srv_s", &x, &y, nil, nil, storageDocNow)
	}
	wrote := func() bool {
		c, _, _ := e.routes.TransferCapabilities(ctx, "srv_s")
		return c.StorageJSON != `{"t":1}` || c.InstallJSON != `{"t":2}`
	}
	rec(&st, &in)
	tamper()
	rec(&st, &in)
	if wrote() {
		t.Fatal("both then both wrote again")
	}
	rec(&st, nil)
	if wrote() {
		t.Fatal("storage-only after both, unchanged, wrote")
	}
	rec(nil, &in)
	if wrote() {
		t.Fatal("install-only after both, unchanged, wrote")
	}
	in2 := `{"binaries_dir":true,"models_dir":true,"max_concurrent_transfers":4}`
	rec(&st, &in2)
	c, _, _ := e.routes.TransferCapabilities(ctx, "srv_s")
	if c.StorageJSON != st || c.InstallJSON != in2 {
		t.Fatalf("a change in one block must write: %+v", c)
	}
	// Storage-only after a dual write must not wipe the install block.
	st2 := `{"binaries_dir":false,"models_dir":true,"listen_port":8443}`
	rec(&st2, nil)
	c, _, _ = e.routes.TransferCapabilities(ctx, "srv_s")
	if c.StorageJSON != st2 || c.InstallJSON != in2 {
		t.Fatalf("storage-only wiped install: %+v", c)
	}
}

func TestCopyDTOJSONShape(t *testing.T) {
	exp := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	pkg := AgentPackageSpecDTO{ID: "p1", Kind: "binary", Name: "llama", Version: "1", ArchiveFormat: "tar.gz", Files: []AgentFileSpecDTO{{RelPath: "a.tgz", Size: 3, SHA256: "ab"}}}
	doc := AgentTransferDocumentDTO{ETag: "e", Target: &AgentTargetSectionDTO{Copies: []AgentCopyJobDTO{{
		JobID: "j1", Package: pkg, Source: AgentSourceEndpointDTO{Host: "10.0.0.2", Port: 8700, TLS: true, ServerName: "s.example"}, Secret: "x", ExpiresAt: exp,
	}}, Deletes: []AgentInstalledDeleteDTO{{JobID: "d1", InstallJobID: "j0"}}}}
	raw, _ := json.Marshal(doc)
	want := `{"etag":"e","target":{"copies":[{"job_id":"j1","package":{"id":"p1","kind":"binary","category":"","name":"llama","version":"1","archive_format":"tar.gz","files":[{"rel_path":"a.tgz","size":3,"sha256":"ab"}]},"source":{"host":"10.0.0.2","port":8700,"tls":true,"server_name":"s.example"},"secret":"x","expires_at":"2026-12-08T10:00:00Z"}],"deletes":[{"job_id":"d1","install_job_id":"j0"}]}}`
	if string(raw) != want {
		t.Errorf("copy shape:\n got %s\nwant %s", raw, want)
	}
	g := AgentTransferDocumentDTO{ETag: "g", Storage: &AgentStorageSectionDTO{
		Uploads: []AgentUploadSessionDTO{}, HFLists: []AgentHFListRequestDTO{}, HFImports: []AgentHFImportDTO{}, Deletes: []AgentPackageDeleteDTO{},
		Grants: []AgentCopyGrantDTO{{JobID: "j1", PackageID: "p1", Files: []AgentFileSpecDTO{{RelPath: "a", Size: 1}}, RequesterAddrs: []string{"10.0.0.3"}, SecretSHA256: "ff", ExpiresAt: exp}},
	}}
	raw, _ = json.Marshal(g)
	want = `{"etag":"g","storage":{"uploads":[],"hf_lists":[],"hf_imports":[],"deletes":[],"grants":[{"job_id":"j1","package_id":"p1","files":[{"rel_path":"a","size":1}],"requester_addrs":["10.0.0.3"],"secret_sha256":"ff","expires_at":"2026-12-08T10:00:00Z"}]}}`
	if string(raw) != want {
		t.Errorf("grant shape:\n got %s\nwant %s", raw, want)
	}
}

// copyJobOf creates a copy of spk_c onto target as the owner and returns the
// job as the store holds it after the release.
func copyJobOf(t *testing.T, f copyFixture, pkgID, target string) routing.StorageJob {
	t.Helper()
	res, err := f.e.svc.CreateCopyJobs(f.e.ctx, f.owner, f.st.ID, pkgID, CreateCopyJobsRequest{TargetServerIDs: []string{target}})
	if err != nil || len(res) != 1 || res[0].Job == nil {
		t.Fatalf("CreateCopyJobs(%s -> %s) = %+v, %v", pkgID, target, res, err)
	}
	job, err := f.e.routes.StorageJob(f.e.ctx, res[0].Job.ID)
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func copyDoneResult(path string) *AgentTransferJobResult {
	return &AgentTransferJobResult{Path: path, Files: []AgentFileSpecDTO{{RelPath: "a.gguf", Size: 10, SHA256: strings.Repeat("a", 64)}}}
}

func TestTransferDocumentCarriesGrantAndCopy(t *testing.T) {
	f := newCopyFixture(t)
	ctx, svc := f.e.ctx, f.e.svc
	job := copyJobOf(t, f, "spk_c", f.ai.ID)
	if job.State != routing.StorageJobRunning || job.ExpiresAt == nil || !job.ExpiresAt.Equal(job.StartedAt.Add(CopyGrantTTL)) {
		t.Fatalf("job = %+v", job)
	}
	secret, err := svc.openSecret(job.SecretSealed)
	if err != nil || secret == "" {
		t.Fatalf("secret = %q, %v", secret, err)
	}
	// The package row changes after the job was created: the documents keep
	// the snapshot's files and hashes.
	if err := f.e.routes.SetStoragePackageReady(ctx, "spk_c", routing.StoragePackageContent{Files: []routing.StoragePackageFile{{RelPath: "other.gguf", Size: 99, SHA256: strings.Repeat("b", 64)}}, SizeBytes: 99}); err != nil {
		t.Fatal(err)
	}

	src, err := svc.AgentTransferDocument(ctx, f.st.ID)
	if err != nil {
		t.Fatal(err)
	}
	if src.Target != nil || src.Storage == nil || len(src.Storage.Grants) != 1 {
		t.Fatalf("source doc = %+v", src)
	}
	g := src.Storage.Grants[0]
	sum := sha256.Sum256([]byte(secret))
	if g.JobID != job.ID || g.PackageID != "spk_c" || g.SecretSHA256 != hex.EncodeToString(sum[:]) || !g.ExpiresAt.Equal(*job.ExpiresAt) {
		t.Fatalf("grant = %+v", g)
	}
	if len(g.Files) != 1 || g.Files[0] != (AgentFileSpecDTO{RelPath: "a.gguf", Size: 10, SHA256: strings.Repeat("a", 64)}) {
		t.Fatalf("grant files = %+v", g.Files)
	}
	if len(g.RequesterAddrs) != 1 || g.RequesterAddrs[0] != "127.0.0.1" {
		t.Fatalf("requester addrs = %v", g.RequesterAddrs)
	}
	rawSrc, _ := json.Marshal(src)
	if strings.Contains(string(rawSrc), secret) {
		t.Fatalf("the source document carries the secret: %s", rawSrc)
	}

	tgt, err := svc.AgentTransferDocument(ctx, f.ai.ID)
	if err != nil {
		t.Fatal(err)
	}
	if tgt.Storage != nil || tgt.Target == nil || len(tgt.Target.Copies) != 1 {
		t.Fatalf("target doc = %+v", tgt)
	}
	c := tgt.Target.Copies[0]
	if c.JobID != job.ID || c.Secret != secret || c.Source != (AgentSourceEndpointDTO{Host: "127.0.0.1", Port: 7443}) || !c.ExpiresAt.Equal(*job.ExpiresAt) {
		t.Fatalf("copy = %+v", c)
	}
	if c.Package.ID != "spk_c" || len(c.Package.Files) != 1 || c.Package.Files[0].SHA256 != strings.Repeat("a", 64) || c.Package.Files[0].RelPath != "a.gguf" {
		t.Fatalf("copy package = %+v", c.Package)
	}
	rawTgt, _ := json.Marshal(tgt)
	if strings.Contains(string(rawTgt), hex.EncodeToString(sum[:])) {
		t.Fatalf("the target document carries the secret hash: %s", rawTgt)
	}

	// An agent that did not declare storage_target gets no target section.
	svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole}}
	if doc, err := svc.AgentTransferDocument(ctx, f.ai.ID); err != nil || doc.Target != nil {
		t.Fatalf("undeclared target doc = %+v, %v", doc, err)
	}
	// A declared target with nothing to do carries an empty array.
	svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole}, f.both.ID: {AgentFeatureStorageTarget}}
	doc, err := svc.AgentTransferDocument(ctx, f.both.ID)
	raw, _ := json.Marshal(doc)
	if err != nil || !strings.Contains(string(raw), `"copies":[]`) {
		t.Fatalf("idle target doc = %s, %v", raw, err)
	}
}

func TestCopyQueueHonorsSourceAndTargetCaps(t *testing.T) {
	f := newCopyFixture(t)
	ctx := f.e.ctx
	f.setLAN(f.both.ID, "127.0.0.1")
	f.installCaps(f.both.ID, InstallCaps{BinariesDir: true, ModelsDir: true, MaxConcurrentTransfers: 2})
	f.installDisk(f.both.ID, f.e.now.Add(-time.Minute), uint64(100*gib), storageDirInstallBinaries, storageDirInstallModels)

	// Source cap 2 with one Hugging Face import running: one copy runs.
	f.caps(StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 7443, Listening: true, MaxConcurrentTransfers: 2})
	started := f.e.now
	if err := f.e.routes.CreateStorageJob(ctx, routing.StorageJob{ID: "sjb_hf", Kind: routing.StorageJobHFImport, State: routing.StorageJobRunning, SourceServerID: f.st.ID, PackageID: "spk_x", PackageSnapshot: `{}`, CreatedAt: f.e.now, StartedAt: &started}); err != nil {
		t.Fatal(err)
	}
	first := copyJobOf(t, f, "spk_c", f.ai.ID)
	second := copyJobOf(t, f, "spk_c", f.both.ID)
	if first.State != routing.StorageJobRunning || second.State != routing.StorageJobQueued {
		t.Fatalf("states = %s, %s; want running, queued", first.State, second.State)
	}
	// The import finishing frees the slot for the queued copy.
	if err := f.e.routes.FinishStorageJob(ctx, "sjb_hf", routing.StorageJobDone, f.e.now, "", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := f.e.svc.releaseQueuedStorageJobs(ctx, f.st.ID); err != nil {
		t.Fatal(err)
	}
	if j, _ := f.e.routes.StorageJob(ctx, second.ID); j.State != routing.StorageJobRunning || j.ExpiresAt == nil {
		t.Fatalf("second = %+v", j)
	}
}

func TestCopyQueueTargetCapReleasesOnOutcome(t *testing.T) {
	f := newCopyFixture(t)
	ctx, svc := f.e.ctx, f.e.svc
	f.installCaps(f.ai.ID, InstallCaps{BinariesDir: true, ModelsDir: true, MaxConcurrentTransfers: 1})
	f.caps(StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 7443, Listening: true, MaxConcurrentTransfers: 5})
	f.pkg("spk_d", routing.StoragePackageReady, fileOf("a.gguf", 10))
	first := copyJobOf(t, f, "spk_c", f.ai.ID)
	second := copyJobOf(t, f, "spk_d", f.ai.ID)
	if first.State != routing.StorageJobRunning || second.State != routing.StorageJobQueued {
		t.Fatalf("states = %s, %s; want running, queued", first.State, second.State)
	}
	// A queued report of the target never changes a state.
	if accepted, err := svc.RecordTransferReport(ctx, f.ai.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: first.ID, Phase: "queued"}}}); err != nil || len(accepted) != 1 {
		t.Fatalf("a queued report must be accepted (progress, sign of life): %+v, %v", accepted, err)
	}
	if j, _ := f.e.routes.StorageJob(ctx, first.ID); j.State != routing.StorageJobRunning {
		t.Fatalf("a queued report moved the job to %s", j.State)
	}
	// The target's done report frees its slot: the second copy starts.
	accepted, err := svc.RecordTransferReport(ctx, f.ai.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: first.ID, Phase: "done", Result: copyDoneResult("/models/chat/n-spk_c")}}})
	if err != nil || len(accepted) != 1 {
		t.Fatalf("accepted = %+v, %v", accepted, err)
	}
	if j, _ := f.e.routes.StorageJob(ctx, second.ID); j.State != routing.StorageJobRunning {
		t.Fatalf("second = %s, want running", j.State)
	}
}

func TestRecordCopyOutcomeOnlyFromTarget(t *testing.T) {
	f := newCopyFixture(t)
	ctx, svc := f.e.ctx, f.e.svc
	job := copyJobOf(t, f, "spk_c", f.ai.ID)
	get := func() routing.StorageJob {
		j, err := f.e.routes.StorageJob(ctx, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	done := AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: job.ID, Phase: "done", Result: copyDoneResult("/models/chat/n-spk_c")}}}
	for _, other := range []string{f.st.ID, f.both.ID} {
		accepted, err := svc.RecordTransferReport(ctx, other, done)
		if err != nil || len(accepted) != 0 || get().State != routing.StorageJobRunning {
			t.Fatalf("report from %s: accepted %+v, err %v, state %s", other, accepted, err, get().State)
		}
	}
	f.changed = nil
	if accepted, err := svc.RecordTransferReport(ctx, f.ai.ID, done); err != nil || len(accepted) != 1 {
		t.Fatalf("target report: %+v, %v", accepted, err)
	}
	j := get()
	if j.State != routing.StorageJobDone || !strings.Contains(j.ResultJSON, `"path":"/models/chat/n-spk_c"`) || !strings.Contains(j.ResultJSON, `"a.gguf"`) {
		t.Fatalf("job = %+v", j)
	}
	if !slices.Contains(f.changed, f.st.ID) || !slices.Contains(f.changed, f.ai.ID) {
		t.Fatalf("both documents are pushed, got %v", f.changed)
	}

	// A result that does not match the snapshot fails the job.
	for _, res := range []*AgentTransferJobResult{
		nil,
		{Path: "", Files: copyDoneResult("p").Files},
		{Path: "/p", Files: []AgentFileSpecDTO{{RelPath: "a.gguf", Size: 11, SHA256: strings.Repeat("a", 64)}}},
		{Path: "/p", Files: []AgentFileSpecDTO{{RelPath: "a.gguf", Size: 10, SHA256: strings.Repeat("c", 64)}}},
		{Path: "/p"},
	} {
		bad := copyJobOf(t, f, "spk_c", f.ai.ID)
		if err := svc.recordCopyOutcome(ctx, bad, storageOutcome{State: routing.StorageJobDone, Result: res}); err != nil {
			t.Fatal(err)
		}
		cur, _ := f.e.routes.StorageJob(ctx, bad.ID)
		if cur.State != routing.StorageJobFailed || cur.ErrorCode != CopyErrResultInvalid {
			t.Fatalf("result %+v -> %+v", res, cur)
		}
	}
}

func TestCancelCopyByTargetManager(t *testing.T) {
	f := newCopyFixture(t)
	ctx, svc := f.e.ctx, f.e.svc
	job := copyJobOf(t, f, "spk_c", f.ai.ID)
	if err := svc.CancelStorageJob(ctx, f.stranger, job.ID); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("stranger = %v", err)
	}
	// The manager of the storage side only (source manager) may cancel too;
	// first the target's manager.
	f.changed = nil
	if err := svc.CancelStorageJob(ctx, f.aiCM, job.ID); err != nil {
		t.Fatalf("target manager cancel = %v", err)
	}
	if j, _ := f.e.routes.StorageJob(ctx, job.ID); j.State != routing.StorageJobCancelled {
		t.Fatalf("job = %+v", j)
	}
	if !slices.Contains(f.changed, f.st.ID) || !slices.Contains(f.changed, f.ai.ID) {
		t.Fatalf("both documents are pushed, got %v", f.changed)
	}
	if err := svc.CancelStorageJob(ctx, f.aiCM, job.ID); !errors.Is(err, routing.ErrStorageJobFinished) {
		t.Fatalf("second cancel = %v", err)
	}
	again := copyJobOf(t, f, "spk_c", f.ai.ID)
	if err := svc.CancelStorageJob(ctx, f.stCM, again.ID); err != nil {
		t.Fatalf("source manager cancel = %v", err)
	}
	// A viewer of the source who does not manage the target is refused.
	third := copyJobOf(t, f, "spk_c", f.ai.ID)
	if err := svc.CancelStorageJob(ctx, f.member, third.ID); !errors.Is(err, ErrStorageManageForbidden) {
		t.Fatalf("viewer = %v", err)
	}
}

func TestDeletePackageCancelsCopies(t *testing.T) {
	f := newCopyFixture(t)
	ctx, svc := f.e.ctx, f.e.svc
	f.installCaps(f.ai.ID, InstallCaps{BinariesDir: true, ModelsDir: true, MaxConcurrentTransfers: 1})
	f.setLAN(f.both.ID, "127.0.0.1")
	f.installCaps(f.both.ID, InstallCaps{BinariesDir: true, ModelsDir: true, MaxConcurrentTransfers: 1})
	f.installDisk(f.both.ID, f.e.now.Add(-time.Minute), uint64(100*gib), storageDirInstallBinaries, storageDirInstallModels)
	f.pkg("spk_d", routing.StoragePackageReady, fileOf("a.gguf", 10))
	running := copyJobOf(t, f, "spk_c", f.ai.ID)
	queuedBehind := copyJobOf(t, f, "spk_d", f.ai.ID) // target cap 1: queued
	other := copyJobOf(t, f, "spk_c", f.both.ID)
	if running.State != routing.StorageJobRunning || queuedBehind.State != routing.StorageJobQueued {
		t.Fatalf("setup: %s / %s", running.State, queuedBehind.State)
	}
	// A queued copy of the deleted package (behind the target's cap).
	queuedSame := routing.StorageJob{ID: "sjb_qs", Kind: routing.StorageJobCopy, State: routing.StorageJobQueued, SourceServerID: f.st.ID, TargetServerID: f.both.ID, PackageID: "spk_c", PackageSnapshot: `{}`, CreatedAt: f.e.now.Add(time.Second)}
	if err := f.e.routes.CreateStorageJob(ctx, queuedSame); err != nil {
		t.Fatal(err)
	}
	f.changed = nil
	dto, err := svc.DeleteStoragePackage(ctx, f.owner, f.st.ID, "spk_c")
	if err != nil {
		t.Fatalf("delete = %v", err)
	}
	if dto.Kind != routing.StorageJobStorageDelete {
		t.Fatalf("dto = %+v", dto)
	}
	for _, id := range []string{running.ID, other.ID, queuedSame.ID} {
		if j, _ := f.e.routes.StorageJob(ctx, id); j.State != routing.StorageJobCancelled || j.ErrorCode != CopyErrPackageDeleted {
			t.Fatalf("copy %s = %+v", id, j)
		}
	}
	// The freed target slot starts the queued copy of the other package.
	if j, _ := f.e.routes.StorageJob(ctx, queuedBehind.ID); j.State != routing.StorageJobRunning {
		t.Fatalf("queued copy = %s, want running", j.State)
	}
	if f.state("spk_c") != routing.StoragePackageDeleting {
		t.Fatalf("package state = %s", f.state("spk_c"))
	}
	if !slices.Contains(f.changed, f.ai.ID) || !slices.Contains(f.changed, f.st.ID) {
		t.Fatalf("documents pushed = %v", f.changed)
	}
}

// A held document (no last good derivation) becomes servable when the address heals, with no
// capability report to say so: the derivation that observes the recovery
// pushes both documents of the copy, once.
func TestHealedCopyDerivationPushesBothDocuments(t *testing.T) {
	f := newCopyFixture(t)
	job := copyJobOf(t, f, "spk_c", f.ai.ID)
	f.caps(StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 7443, Listening: false})
	// No earlier derivation in this process: the failure holds the document.
	if doc, err := f.e.svc.AgentTransferDocument(f.e.ctx, f.ai.ID); err != nil || !doc.AwaitsCopyDerivation {
		t.Fatalf("not held: %+v, %v", doc, err)
	}
	f.changed = nil
	// Still failing: nothing is pushed.
	f.e.svc.SweepStorageJobs(f.e.ctx, f.e.now.Add(time.Second), func(string) (time.Time, bool) { return f.e.now, true })
	if len(f.changed) != 0 {
		t.Fatalf("pushed while still failing: %v", f.changed)
	}
	// The listener heals; the next sweep observes it.
	f.caps(StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 7443, Listening: true})
	f.e.svc.SweepStorageJobs(f.e.ctx, f.e.now.Add(2*time.Second), func(string) (time.Time, bool) { return f.e.now, true })
	if !slices.Contains(f.changed, f.st.ID) || !slices.Contains(f.changed, f.ai.ID) {
		t.Fatalf("both documents are pushed after the heal, got %v (job %s)", f.changed, job.ID)
	}
	// A steady derivation pushes nothing more.
	f.changed = nil
	f.e.svc.SweepStorageJobs(f.e.ctx, f.e.now.Add(3*time.Second), func(string) (time.Time, bool) { return f.e.now, true })
	if len(f.changed) != 0 {
		t.Fatalf("pushed without a change: %v", f.changed)
	}
}

func TestSweepExpiresGrantAndFailsOrphans(t *testing.T) {
	sweepAt := func(f copyFixture, d time.Duration) {
		f.e.svc.SweepStorageJobs(f.e.ctx, f.e.now.Add(d), func(string) (time.Time, bool) { return f.e.now.Add(d), true })
	}
	jobState := func(f copyFixture, id string) routing.StorageJob {
		j, err := f.e.routes.StorageJob(f.e.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	t.Run("grant expired", func(t *testing.T) {
		f := newCopyFixture(t)
		job := copyJobOf(t, f, "spk_c", f.ai.ID)
		sweepAt(f, CopyGrantTTL-time.Minute)
		if jobState(f, job.ID).State != routing.StorageJobRunning {
			t.Fatal("failed before the grant expired")
		}
		sweepAt(f, CopyGrantTTL+time.Minute)
		if j := jobState(f, job.ID); j.State != routing.StorageJobFailed || j.ErrorCode != CopyErrGrantExpired {
			t.Fatalf("job = %+v", j)
		}
	})
	// A path or secret that cannot be derived is a transient condition: the
	// documents are held (no earlier derivation, a restart) and the sweeper
	// fails the job only after CopyDerivationGrace.
	t.Run("no network path", func(t *testing.T) {
		f := newCopyFixture(t)
		job := copyJobOf(t, f, "spk_c", f.ai.ID)
		f.caps(StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 7443, Listening: false})
		for _, id := range []string{f.st.ID, f.ai.ID} {
			if doc, err := f.e.svc.AgentTransferDocument(f.e.ctx, id); err != nil || !doc.AwaitsCopyDerivation {
				t.Fatalf("%s doc not held: %+v, %v", id, doc, err)
			}
		}
		sweepAt(f, CopyDerivationGrace-time.Second)
		if jobState(f, job.ID).State != routing.StorageJobRunning {
			t.Fatal("failed within the grace")
		}
		sweepAt(f, CopyDerivationGrace+time.Second)
		if j := jobState(f, job.ID); j.State != routing.StorageJobFailed || j.ErrorCode != CopyErrNoNetworkPath {
			t.Fatalf("job = %+v", j)
		}
		doc, err := f.e.svc.AgentTransferDocument(f.e.ctx, f.ai.ID)
		if err != nil || doc.AwaitsCopyDerivation || doc.Target == nil || len(doc.Target.Copies) != 0 {
			t.Fatalf("doc after the failure = %+v, %v", doc, err)
		}
	})
	t.Run("secret unavailable", func(t *testing.T) {
		f := newCopyFixture(t)
		job := copyJobOf(t, f, "spk_c", f.ai.ID)
		// Replace the sealed secret with one this process cannot open.
		if err := f.e.routes.SetStorageJobSecret(f.e.ctx, job.ID, "enc:AAAA"); err != nil {
			t.Fatal(err)
		}
		if doc, err := f.e.svc.AgentTransferDocument(f.e.ctx, f.ai.ID); err != nil || !doc.AwaitsCopyDerivation {
			t.Fatalf("target doc not held: %+v, %v", doc, err)
		}
		sweepAt(f, time.Minute)
		if jobState(f, job.ID).State != routing.StorageJobRunning {
			t.Fatal("failed within the grace")
		}
		sweepAt(f, CopyDerivationGrace+time.Second)
		if j := jobState(f, job.ID); j.State != routing.StorageJobFailed || j.ErrorCode != CopyErrSecretUnavailable {
			t.Fatalf("job = %+v", j)
		}
	})
	t.Run("last good survives a blip", func(t *testing.T) {
		f := newCopyFixture(t)
		job := copyJobOf(t, f, "spk_c", f.ai.ID)
		for _, id := range []string{f.st.ID, f.ai.ID} { // a good derivation first
			if _, err := f.e.svc.AgentTransferDocument(f.e.ctx, id); err != nil {
				t.Fatal(err)
			}
		}
		secret, _ := f.e.svc.openSecret(job.SecretSealed)
		f.caps(StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 7443, Listening: false})
		src, err := f.e.svc.AgentTransferDocument(f.e.ctx, f.st.ID)
		if err != nil || src.AwaitsCopyDerivation || len(src.Storage.Grants) != 1 {
			t.Fatalf("source doc = %+v, %v", src, err)
		}
		tgt, err := f.e.svc.AgentTransferDocument(f.e.ctx, f.ai.ID)
		if err != nil || tgt.AwaitsCopyDerivation || len(tgt.Target.Copies) != 1 || tgt.Target.Copies[0].Secret != secret || tgt.Target.Copies[0].Source.Port != 7443 {
			t.Fatalf("target doc = %+v, %v", tgt, err)
		}
		sweepAt(f, CopyDerivationGrace-time.Second)
		if jobState(f, job.ID).State != routing.StorageJobRunning {
			t.Fatal("failed within the grace")
		}
		// The listener comes back: the failure run ends and starts over.
		f.caps(StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 7443, Listening: true, MaxConcurrentTransfers: 3})
		sweepAt(f, CopyDerivationGrace+time.Minute)
		if jobState(f, job.ID).State != routing.StorageJobRunning {
			t.Fatal("failed although the derivation healed")
		}
		f.caps(StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 7443, Listening: false, MaxConcurrentTransfers: 4})
		sweepAt(f, CopyDerivationGrace+2*time.Minute) // a new run begins here
		if jobState(f, job.ID).State != routing.StorageJobRunning {
			t.Fatal("grace not restarted")
		}
		sweepAt(f, 2*CopyDerivationGrace+3*time.Minute)
		if j := jobState(f, job.ID); j.State != routing.StorageJobFailed || j.ErrorCode != CopyErrNoNetworkPath {
			t.Fatalf("job = %+v", j)
		}
	})
	t.Run("role removed", func(t *testing.T) {
		f := newCopyFixture(t)
		job := copyJobOf(t, f, "spk_c", f.ai.ID)
		queuedHF := routing.StorageJob{ID: "sjb_q", Kind: routing.StorageJobCopy, State: routing.StorageJobQueued, SourceServerID: f.st.ID, TargetServerID: f.ai.ID, PackageID: "spk_x", PackageSnapshot: `{}`, CreatedAt: f.e.now}
		if err := f.e.routes.CreateStorageJob(f.e.ctx, queuedHF); err != nil {
			t.Fatal(err)
		}
		if err := f.e.routes.UpdateServerRoles(f.e.ctx, f.ai.ID, []string{routing.ServerRoleStorage}); err != nil {
			t.Fatal(err)
		}
		sweepAt(f, time.Minute)
		for _, id := range []string{job.ID, "sjb_q"} {
			if j := jobState(f, id); j.State != routing.StorageJobFailed || j.ErrorCode != "server.not_found" {
				t.Fatalf("%s = %+v", id, j)
			}
		}
	})
	t.Run("server deleted", func(t *testing.T) {
		f := newCopyFixture(t)
		running := routing.StorageJob{ID: "sjb_gone", Kind: routing.StorageJobCopy, State: routing.StorageJobQueued, SourceServerID: f.st.ID, TargetServerID: "srv_gone", PackageID: "spk_c", PackageSnapshot: `{}`, CreatedAt: f.e.now}
		hf := routing.StorageJob{ID: "sjb_hfgone", Kind: routing.StorageJobHFImport, State: routing.StorageJobRunning, SourceServerID: "srv_gone2", PackageID: "spk_c", PackageSnapshot: `{}`, CreatedAt: f.e.now, StartedAt: &f.e.now}
		for _, j := range []routing.StorageJob{running, hf} {
			if err := f.e.routes.CreateStorageJob(f.e.ctx, j); err != nil {
				t.Fatal(err)
			}
		}
		sweepAt(f, time.Minute)
		for _, id := range []string{"sjb_gone", "sjb_hfgone"} {
			if j := jobState(f, id); j.State != routing.StorageJobFailed || j.ErrorCode != StorageErrServerDeleted {
				t.Fatalf("%s = %+v", id, j)
			}
		}
	})
}

func TestAgentTransferDocumentHeldWhileFeaturesUnknown(t *testing.T) {
	f := newCopyFixture(t)
	ctx, svc := f.e.ctx, f.e.svc
	copyJobOf(t, f, "spk_c", f.ai.ID)
	// The registry has not heard from the target since the gateway started.
	svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole}}
	doc, err := svc.AgentTransferDocument(ctx, f.ai.ID)
	if err != nil || !doc.AwaitsAgentFeatures || doc.Target != nil || doc.Storage != nil {
		t.Fatalf("doc = %+v, %v", doc, err)
	}
	// Known with nothing declared: a document without a target section.
	svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole}, f.ai.ID: {}}
	doc, err = svc.AgentTransferDocument(ctx, f.ai.ID)
	if err != nil || doc.AwaitsAgentFeatures || doc.Target != nil {
		t.Fatalf("known doc = %+v, %v", doc, err)
	}
}

// A restart loses the derivation memory: with a failing derivation and no
// last good one the documents are held, not served without the copy.
func TestCopyDerivationRestartHoldsThenGivesUp(t *testing.T) {
	f := newCopyFixture(t)
	ctx, svc := f.e.ctx, f.e.svc
	job := copyJobOf(t, f, "spk_c", f.ai.ID)
	if _, err := svc.AgentTransferDocument(ctx, f.ai.ID); err != nil {
		t.Fatal(err)
	}
	svc.storage.mu.Lock()
	svc.storage.copyGood, svc.storage.copyFailSince = nil, nil // process restart
	svc.storage.mu.Unlock()
	f.caps(StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 7443, Listening: false})
	if doc, err := svc.AgentTransferDocument(ctx, f.ai.ID); err != nil || !doc.AwaitsCopyDerivation {
		t.Fatalf("after restart: %+v, %v", doc, err)
	}
	svc.SweepStorageJobs(ctx, f.e.now.Add(CopyDerivationGrace+time.Second), func(string) (time.Time, bool) { return f.e.now.Add(CopyDerivationGrace), true })
	if j, _ := f.e.routes.StorageJob(ctx, job.ID); j.State != routing.StorageJobFailed || j.ErrorCode != CopyErrNoNetworkPath {
		t.Fatalf("job = %+v", j)
	}
	doc, err := svc.AgentTransferDocument(ctx, f.ai.ID)
	if err != nil || doc.AwaitsCopyDerivation || doc.Target == nil || len(doc.Target.Copies) != 0 {
		t.Fatalf("doc after giving up = %+v, %v", doc, err)
	}
}

func TestCapabilityChangePushesCopyCounterparts(t *testing.T) {
	f := newCopyFixture(t)
	copyJobOf(t, f, "spk_c", f.ai.ID)
	f.changed = nil
	s := `{"binaries_dir":true,"models_dir":true,"listen_port":7443,"listening":true,"max_concurrent_transfers":9}`
	if err := f.e.svc.RecordTransferCapabilities(f.e.ctx, f.st.ID, &s, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(f.changed, f.st.ID) || !slices.Contains(f.changed, f.ai.ID) {
		t.Fatalf("pushed = %v", f.changed)
	}
	f.changed = nil
	if err := f.e.svc.RecordTransferCapabilities(f.e.ctx, f.st.ID, &s, nil, nil, nil); err != nil || len(f.changed) != 0 {
		t.Fatalf("an unchanged report pushed: %v, %v", f.changed, err)
	}
}

func TestSharedSourceCapHoldsBackImportBehindCopies(t *testing.T) {
	f := newCopyFixture(t)
	ctx := f.e.ctx
	f.caps(StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 7443, Listening: true, MaxConcurrentTransfers: 1})
	copyJobOf(t, f, "spk_c", f.ai.ID) // takes the only source slot
	hf := routing.StorageJob{ID: "sjb_hfq", Kind: routing.StorageJobHFImport, State: routing.StorageJobQueued, SourceServerID: f.st.ID, PackageID: "spk_h", PackageSnapshot: `{}`, CreatedAt: f.e.now}
	if err := f.e.routes.CreateStorageJob(ctx, hf); err != nil {
		t.Fatal(err)
	}
	if err := f.e.svc.releaseQueuedStorageJobs(ctx, f.st.ID); err != nil {
		t.Fatal(err)
	}
	if j, _ := f.e.routes.StorageJob(ctx, hf.ID); j.State != routing.StorageJobQueued {
		t.Fatalf("import = %s, want queued behind the running copy", j.State)
	}
}

// binaryCopy creates a ready binary package with an archive manifest (one
// directory, a file with a hash, a file without) and a running copy of it.
func binaryCopy(t *testing.T, f copyFixture) (routing.StorageJob, string) {
	t.Helper()
	entries := `[{"path":"bin","size":0,"dir":true},{"path":"bin/tool","size":7,"sha256":"` + strings.Repeat("d", 64) + `","executable":true},{"path":"README","size":3}]`
	pkg := routing.StoragePackage{
		ID: "spk_bin", ServerID: f.st.ID, Kind: routing.StorageKindBinary, Name: "tool", Version: "1.0", ArchiveFormat: "tar.gz",
		Source: routing.StorageSourceUpload, State: routing.StoragePackageReady, EntriesJSON: entries, UnpackedBytes: 10, SizeBytes: 5,
		Files: []routing.StoragePackageFile{{RelPath: "tool.tar.gz", Size: 5, SHA256: strings.Repeat("e", 64)}}, CreatedAt: f.e.now, UpdatedAt: f.e.now,
	}
	if err := f.e.routes.CreateStoragePackage(f.e.ctx, pkg); err != nil {
		t.Fatal(err)
	}
	return copyJobOf(t, f, "spk_bin", f.ai.ID), entries
}

func TestBinaryCopyCarriesSnapshotEntriesAndValidatesExtractedFiles(t *testing.T) {
	f := newCopyFixture(t)
	ctx, svc := f.e.ctx, f.e.svc
	job, entries := binaryCopy(t, f)
	// The live row changes after the job was created.
	if err := f.e.routes.SetStoragePackageReady(ctx, "spk_bin", routing.StoragePackageContent{Files: []routing.StoragePackageFile{{RelPath: "x", Size: 1, SHA256: strings.Repeat("f", 64)}}, EntriesJSON: `[]`, SizeBytes: 1, UnpackedBytes: 99}); err != nil {
		t.Fatal(err)
	}
	doc, err := svc.AgentTransferDocument(ctx, f.ai.ID)
	if err != nil || len(doc.Target.Copies) != 1 {
		t.Fatalf("doc = %+v, %v", doc, err)
	}
	c := doc.Target.Copies[0]
	if string(c.Entries) != entries || c.UnpackedBytes != 10 || c.Package.Kind != routing.StorageKindBinary || c.Package.Files[0].SHA256 != strings.Repeat("e", 64) {
		t.Fatalf("copy = %+v", c)
	}
	// What the agent sends: the non-dir entries, an entry the manifest has no
	// hash for with an empty sha256 (server-agent/internal/install/finalize.go).
	good := &AgentTransferJobResult{Path: "/opt/tool/1.0", Files: []AgentFileSpecDTO{
		{RelPath: "bin/tool", Size: 7, SHA256: strings.Repeat("d", 64)},
		{RelPath: "README", Size: 3},
	}}
	for name, res := range map[string]*AgentTransferJobResult{
		"directory entry": {Path: "/p", Files: append(slices.Clone(good.Files), AgentFileSpecDTO{RelPath: "bin", Size: 0})},
		"archive file":    {Path: "/p", Files: []AgentFileSpecDTO{{RelPath: "tool.tar.gz", Size: 5, SHA256: strings.Repeat("e", 64)}}},
		"wrong hash":      {Path: "/p", Files: []AgentFileSpecDTO{{RelPath: "bin/tool", Size: 7, SHA256: strings.Repeat("c", 64)}, good.Files[1]}},
		"invalid hash":    {Path: "/p", Files: []AgentFileSpecDTO{good.Files[0], {RelPath: "README", Size: 3, SHA256: "zz"}}},
		"unknown file":    {Path: "/p", Files: []AgentFileSpecDTO{good.Files[0], {RelPath: "other", Size: 3}}},
		"file twice":      {Path: "/p", Files: []AgentFileSpecDTO{good.Files[0], good.Files[0]}},
	} {
		if msg := copyResultMismatch(job, res); msg == "" {
			t.Errorf("%s accepted", name)
		}
	}
	if msg := copyResultMismatch(job, good); msg != "" {
		t.Fatalf("the agent's result was refused: %s", msg)
	}
	if accepted, err := svc.RecordTransferReport(ctx, f.ai.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: job.ID, Phase: "done", Result: good}}}); err != nil || len(accepted) != 1 {
		t.Fatalf("accepted = %+v, %v", accepted, err)
	}
	if j, _ := f.e.routes.StorageJob(ctx, job.ID); j.State != routing.StorageJobDone {
		t.Fatalf("job = %+v", j)
	}
}

func TestRecordCopyOutcomeRejectsUnknownAndRepeatedFiles(t *testing.T) {
	f := newCopyFixture(t)
	job := copyJobOf(t, f, "spk_c", f.ai.ID)
	for name, res := range map[string]*AgentTransferJobResult{
		"unknown": {Path: "/p", Files: []AgentFileSpecDTO{{RelPath: "zzz", Size: 10, SHA256: strings.Repeat("a", 64)}}},
		"twice":   {Path: "/p", Files: []AgentFileSpecDTO{copyDoneResult("p").Files[0], copyDoneResult("p").Files[0]}},
	} {
		if msg := copyResultMismatch(job, res); msg == "" {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestDeleteRefusedByBusyJobCancelsNoCopies(t *testing.T) {
	f := newCopyFixture(t)
	ctx := f.e.ctx
	job := copyJobOf(t, f, "spk_c", f.ai.ID)
	hf := routing.StorageJob{ID: "sjb_hfb", Kind: routing.StorageJobHFImport, State: routing.StorageJobQueued, SourceServerID: f.st.ID, PackageID: "spk_c", PackageSnapshot: `{}`, CreatedAt: f.e.now}
	if err := f.e.routes.CreateStorageJob(ctx, hf); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.svc.DeleteStoragePackage(ctx, f.owner, f.st.ID, "spk_c"); !errors.Is(err, ErrStoragePackageBusy) {
		t.Fatalf("delete = %v", err)
	}
	if j, _ := f.e.routes.StorageJob(ctx, job.ID); j.State != routing.StorageJobRunning {
		t.Fatalf("the refused delete cancelled the copy: %s", j.State)
	}
}

// TestValidTransferPhaseScripting: an agent running a package's install
// script reports phase scripting; the gateway must accept it, or a long
// script's progress would be dropped and the job look silent.
func TestValidTransferPhaseScripting(t *testing.T) {
	if !ValidTransferPhase("scripting") {
		t.Fatal("scripting is refused")
	}
	if ValidTransferPhase("bogus") {
		t.Fatal("an unknown phase is accepted")
	}
}
