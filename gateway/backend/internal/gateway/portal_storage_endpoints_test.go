// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"strings"
	"testing"
	"time"
)

// storageEndpointEnv is the roles environment plus a resource group that
// provisions storage access for the stranger (a viewer).
type storageEndpointEnv struct {
	rolesEndpointEnv
	viewer *http.Cookie // storage-provisioned stranger
	other  *http.Cookie // sees nothing
}

func newStorageEndpointEnv(t *testing.T) storageEndpointEnv {
	t.Helper()
	return newStorageEndpointEnvOn(t, newRolesEndpointEnv(t))
}

// newStorageEndpointEnvOn adds the storage provisioning to a roles environment.
func newStorageEndpointEnvOn(t *testing.T, roles rolesEndpointEnv) storageEndpointEnv {
	t.Helper()
	env := storageEndpointEnv{rolesEndpointEnv: roles}
	env.viewer, env.other = env.stranger, env.aiMgr
	ctx := context.Background()
	now := time.Now().UTC()
	routes := env.srv.Routes
	if err := routes.CreateResourceGroup(ctx, routing.ResourceGroup{ID: "rgrp_ep", Name: "ep", Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := routes.SetResourceGroupServer(ctx, "rgrp_ep", env.storageServer); err != nil {
		t.Fatal(err)
	}
	if err := routes.SetResourceGroupStorageProvisions(ctx, "rgrp_ep", []routing.ResourceGroupProvision{{Kind: routing.ProvisionKindUser, TargetID: "usr_stranger"}}); err != nil {
		t.Fatal(err)
	}
	return env
}

func (e storageEndpointEnv) pkg(t *testing.T, id, state string) {
	t.Helper()
	now := time.Now().UTC()
	if err := e.srv.Routes.CreateStoragePackage(context.Background(), routing.StoragePackage{
		ID: id, ServerID: e.storageServer, Kind: routing.StorageKindModel, Category: "chat", Name: "n-" + id,
		Source: routing.StorageSourceUpload, State: state, CreatedAt: now, UpdatedAt: now,
		Files: []routing.StoragePackageFile{{RelPath: "a.gguf", Size: 4}},
	}); err != nil {
		t.Fatal(err)
	}
}

func TestStorageCatalogEndpoint(t *testing.T) {
	env := newStorageEndpointEnv(t)
	env.pkg(t, "spk_1", routing.StoragePackageReady)
	base := "/api/portal/storage-servers/" + env.storageServer

	var cat portal.StorageCatalogDTO
	doGroupReq(t, env.srv, env.owner, http.MethodGet, base+"/packages", nil, http.StatusOK, &cat)
	if !cat.CanManage || len(cat.Packages) != 1 || cat.Packages[0].ID != "spk_1" {
		t.Fatalf("manager catalog = %+v", cat)
	}
	var viewer portal.StorageCatalogDTO
	doGroupReq(t, env.srv, env.viewer, http.MethodGet, base+"/packages", nil, http.StatusOK, &viewer)
	if viewer.CanManage || len(viewer.Packages) != 1 {
		t.Fatalf("viewer catalog = %+v", viewer)
	}
	doGroupReq(t, env.srv, env.other, http.MethodGet, base+"/packages", nil, http.StatusNotFound, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodGet, "/api/portal/storage-servers/"+env.aiServer+"/packages", nil, http.StatusNotFound, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodPost, base+"/packages", nil, http.StatusMethodNotAllowed, nil)

	var job portal.StorageJobDTO
	doGroupReq(t, env.srv, env.owner, http.MethodDelete, base+"/packages/spk_1", nil, http.StatusOK, &job)
	if job.Kind != routing.StorageJobStorageDelete || job.State != routing.StorageJobRunning {
		t.Fatalf("delete job = %+v", job)
	}
	doGroupReq(t, env.srv, env.owner, http.MethodDelete, base+"/packages/spk_1", nil, http.StatusConflict, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodDelete, base+"/packages/spk_nope", nil, http.StatusNotFound, nil)
	doGroupReq(t, env.srv, env.viewer, http.MethodDelete, base+"/packages/spk_1", nil, http.StatusForbidden, nil)
}

func TestStorageJobsEndpointOverlaysProgress(t *testing.T) {
	env := newStorageEndpointEnv(t)
	env.pkg(t, "spk_1", routing.StoragePackageReady)
	base := "/api/portal/storage-servers/" + env.storageServer
	var job portal.StorageJobDTO
	doGroupReq(t, env.srv, env.owner, http.MethodDelete, base+"/packages/spk_1", nil, http.StatusOK, &job)
	env.srv.storageProgress.Set(env.storageServer, portal.AgentTransferJobReport{JobID: job.ID, Phase: "queued", BytesDone: 1, BytesTotal: 4}, time.Now())

	var list struct {
		Data []portal.StorageJobDTO `json:"data"`
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, base+"/jobs?active=1&limit=5", nil, http.StatusOK, &list)
	if len(list.Data) != 1 || list.Data[0].ID != job.ID || list.Data[0].Progress == nil || list.Data[0].Progress.Phase != "queued" {
		t.Fatalf("jobs = %+v", list.Data)
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, base+"/jobs?limit=abc", nil, http.StatusBadRequest, nil)
	doGroupReq(t, env.srv, env.viewer, http.MethodGet, base+"/jobs", nil, http.StatusForbidden, nil)
	doGroupReq(t, env.srv, env.other, http.MethodGet, base+"/jobs", nil, http.StatusNotFound, nil)

	// Cancelling drops the job from the active list and its progress.
	doGroupReq(t, env.srv, env.owner, http.MethodPost, "/api/portal/storage-jobs/"+job.ID+"/cancel", nil, http.StatusNoContent, nil)
	if _, ok := env.srv.storageProgress.Get(job.ID); ok {
		t.Fatal("progress kept after cancel")
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, base+"/jobs?active=1", nil, http.StatusOK, &list)
	if len(list.Data) != 0 {
		t.Fatalf("active jobs after cancel = %+v", list.Data)
	}
}

func TestStorageCancelEndpointErrors(t *testing.T) {
	env := newStorageEndpointEnv(t)
	env.pkg(t, "spk_1", routing.StoragePackageReady)
	base := "/api/portal/storage-servers/" + env.storageServer
	var job portal.StorageJobDTO
	doGroupReq(t, env.srv, env.owner, http.MethodDelete, base+"/packages/spk_1", nil, http.StatusOK, &job)
	cancel := "/api/portal/storage-jobs/" + job.ID + "/cancel"

	doGroupReq(t, env.srv, env.viewer, http.MethodPost, cancel, nil, http.StatusForbidden, nil)
	doGroupReq(t, env.srv, env.other, http.MethodPost, cancel, nil, http.StatusNotFound, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodPost, "/api/portal/storage-jobs/sjb_nope/cancel", nil, http.StatusNotFound, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodGet, cancel, nil, http.StatusMethodNotAllowed, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodPost, cancel, nil, http.StatusNoContent, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodPost, cancel, nil, http.StatusConflict, nil)
}

// hfEndpointEnv is a storage server whose role is effective with a models
// directory and whose disk has room, so listings and imports are accepted.
func newHFEndpointEnv(t *testing.T) storageEndpointEnv {
	t.Helper()
	srv, dir := newAuthTestServerWithFeatures(t, newAgentFeaturesRegistry())
	env := newStorageEndpointEnvOn(t, newRolesEndpointEnvOn(t, srv, dir))
	ctx := context.Background()
	now := time.Now().UTC()
	env.srv.AgentFeatures.Set(env.storageServer, []string{portal.AgentFeatureStorageRole})
	caps, _ := json.Marshal(portal.StorageCaps{ModelsDir: true, ListenPort: 7443, Listening: true, MaxConcurrentTransfers: 1})
	s := string(caps)
	if err := env.srv.Routes.UpsertTransferCapabilities(ctx, env.storageServer, &s, nil, nil, nil, now); err != nil {
		t.Fatal(err)
	}
	if err := env.srv.Routes.InsertTelemetrySample(ctx, routing.TelemetrySample{
		ServerID: env.storageServer, ReportedAt: now,
		Disks: []routing.DiskSample{{Volume: "/data", Dirs: []string{"storage_models"}, TotalBytes: 1 << 40, FreeBytes: 1 << 39}},
	}); err != nil {
		t.Fatal(err)
	}
	return env
}

func TestHFEndpoints(t *testing.T) {
	env := newHFEndpointEnv(t)
	base := "/api/portal/storage-servers/" + env.storageServer + "/hf"

	var listing portal.HFListingDTO
	doGroupReq(t, env.srv, env.owner, http.MethodPost, base+"/listings", portal.HFListingRequest{Repo: "org/repo"}, http.StatusCreated, &listing)
	if listing.State != portal.HFListingPending || listing.Revision != "main" || listing.RequestID == "" {
		t.Fatalf("listing = %+v", listing)
	}
	doGroupReq(t, env.srv, env.owner, http.MethodPost, base+"/listings", portal.HFListingRequest{Repo: "a/b/c"}, http.StatusBadRequest, nil)
	doGroupReq(t, env.srv, env.viewer, http.MethodPost, base+"/listings", portal.HFListingRequest{Repo: "org/repo"}, http.StatusForbidden, nil)
	doGroupReq(t, env.srv, env.other, http.MethodPost, base+"/listings", portal.HFListingRequest{Repo: "org/repo"}, http.StatusNotFound, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodGet, base+"/listings", nil, http.StatusMethodNotAllowed, nil)

	// The agent's document carries the request; its result lands through the
	// transfer report.
	doc, err := env.srv.Portal.AgentTransferDocument(context.Background(), env.storageServer)
	if err != nil || doc.Storage == nil || len(doc.Storage.HFLists) != 1 || doc.Storage.HFLists[0].RequestID != listing.RequestID {
		t.Fatalf("document = %+v, %v", doc, err)
	}
	importReq := portal.CreateHFImportRequest{RequestID: listing.RequestID, Category: "chat", Name: "qwen3", Paths: []string{"model.gguf"}}
	doGroupReq(t, env.srv, env.owner, http.MethodPost, base+"/imports", importReq, http.StatusConflict, nil) // still pending
	rep, _ := json.Marshal(portal.AgentTransferReport{HFLists: []portal.AgentHFListResult{{
		RequestID: listing.RequestID, Commit: strings.Repeat("c", 40),
		Files: []portal.AgentHFFileSpecDTO{{Path: "model.gguf", Size: 10, LFSSHA256: strings.Repeat("a", 64)}},
	}}})
	if err := env.srv.ingestTransferReport(context.Background(), env.storageServer, rep); err != nil {
		t.Fatal(err)
	}
	var ready portal.HFListingDTO
	rec := doGroupReqRecorder(t, env.srv, env.owner, http.MethodGet, base+"/listings/"+listing.RequestID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET listing = %d %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &ready); err != nil {
		t.Fatal(err)
	}
	if ready.State != portal.HFListingReady || len(ready.Files) != 1 || !ready.Files[0].LFS || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("ready listing = %+v (%v)", ready, rec.Header())
	}
	doGroupReq(t, env.srv, env.viewer, http.MethodGet, base+"/listings/"+listing.RequestID, nil, http.StatusForbidden, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodGet, base+"/listings/hfl_nope", nil, http.StatusGone, nil)

	var job portal.StorageJobDTO
	doGroupReq(t, env.srv, env.owner, http.MethodPost, base+"/imports", importReq, http.StatusCreated, &job)
	if job.Kind != routing.StorageJobHFImport || job.State != routing.StorageJobRunning {
		t.Fatalf("import job = %+v", job)
	}
	// Cap 1: the next import is queued.
	importReq.Name = "other"
	var queued portal.StorageJobDTO
	doGroupReq(t, env.srv, env.owner, http.MethodPost, base+"/imports", importReq, http.StatusCreated, &queued)
	if queued.State != routing.StorageJobQueued {
		t.Fatalf("second import = %+v", queued)
	}
	importReq.Name = "third"
	importReq.Paths = []string{"nope.gguf"}
	doGroupReq(t, env.srv, env.owner, http.MethodPost, base+"/imports", importReq, http.StatusBadRequest, nil)
	importReq.RequestID = "hfl_nope"
	doGroupReq(t, env.srv, env.owner, http.MethodPost, base+"/imports", importReq, http.StatusGone, nil)
	doGroupReq(t, env.srv, env.viewer, http.MethodPost, base+"/imports", importReq, http.StatusForbidden, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodPost, base+"/nope", nil, http.StatusNotFound, nil)
}

func TestCopyTargetsEndpoint(t *testing.T) {
	env := newStorageEndpointEnv(t)
	env.pkg(t, "spk_1", routing.StoragePackageReady)
	env.pkg(t, "spk_busy", routing.StoragePackageIngesting)
	base := "/api/portal/storage-servers/" + env.storageServer + "/packages/"

	var list struct {
		Data []portal.CopyTargetDTO `json:"data"`
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, base+"spk_1/copy-targets", nil, http.StatusOK, &list)
	got := map[string]portal.CopyTargetDTO{}
	for _, d := range list.Data {
		got[d.ServerID] = d
	}
	// Every AI-role server the caller manages is listed, the storage-only
	// server is not; none has install directories configured.
	if len(got) != 3 || got[env.dualWithApplications].Reason != portal.CopyReasonTargetNotConfigured || got[env.aiServer].Eligible || got[env.aiServer].Reason != portal.CopyReasonTargetNotConfigured || got[env.dualServer].Reason != portal.CopyReasonTargetNotConfigured {
		t.Fatalf("targets = %+v", list.Data)
	}
	// A viewer of the catalog sees the dialog but manages no target.
	doGroupReq(t, env.srv, env.viewer, http.MethodGet, base+"spk_1/copy-targets", nil, http.StatusOK, &list)
	if len(list.Data) != 0 {
		t.Fatalf("viewer targets = %+v", list.Data)
	}
	doGroupReq(t, env.srv, env.other, http.MethodGet, base+"spk_1/copy-targets", nil, http.StatusNotFound, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodGet, base+"spk_nope/copy-targets", nil, http.StatusNotFound, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodGet, base+"spk_busy/copy-targets", nil, http.StatusConflict, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodPost, base+"spk_1/copy-targets", nil, http.StatusMethodNotAllowed, nil)
}

func TestCreateCopiesEndpointPerTargetResults(t *testing.T) {
	env := newStorageEndpointEnv(t)
	env.pkg(t, "spk_1", routing.StoragePackageReady)
	url := "/api/portal/storage-servers/" + env.storageServer + "/packages/spk_1/copies"

	var res struct {
		Data []portal.CopyJobResultDTO `json:"data"`
	}
	body := portal.CreateCopyJobsRequest{TargetServerIDs: []string{env.aiServer, "srv_missing", env.storageServer}}
	doGroupReq(t, env.srv, env.owner, http.MethodPost, url, body, http.StatusOK, &res)
	want := []portal.CopyJobResultDTO{
		{TargetServerID: env.aiServer, ErrorCode: portal.CopyReasonTargetNotConfigured},
		{TargetServerID: "srv_missing", ErrorCode: "server.not_found"},
		{TargetServerID: env.storageServer, ErrorCode: "server.not_found"},
	}
	if len(res.Data) != len(want) {
		t.Fatalf("results = %+v", res.Data)
	}
	for i, w := range want {
		if res.Data[i].TargetServerID != w.TargetServerID || res.Data[i].ErrorCode != w.ErrorCode || res.Data[i].Job != nil {
			t.Fatalf("result %d = %+v, want %+v", i, res.Data[i], w)
		}
	}
	// A target the caller cannot manage is refused per target, not the call.
	doGroupReq(t, env.srv, env.viewer, http.MethodPost, url, portal.CreateCopyJobsRequest{TargetServerIDs: []string{env.aiServer}}, http.StatusOK, &res)
	if len(res.Data) != 1 || res.Data[0].ErrorCode != "server.not_found" {
		t.Fatalf("viewer results = %+v", res.Data)
	}
	doGroupReq(t, env.srv, env.owner, http.MethodPost, url, portal.CreateCopyJobsRequest{}, http.StatusBadRequest, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodPost, url, map[string]any{"target_server_ids": []string{"../x"}}, http.StatusBadRequest, nil)
	// Both request forms at once are refused for the whole call.
	both := map[string]any{"targets": []map[string]string{{"server_id": env.aiServer, "target": "native"}}, "target_server_ids": []string{env.aiServer}}
	if rec := doGroupReqRecorder(t, env.srv, env.owner, http.MethodPost, url, both); rec.Code != http.StatusBadRequest || errorCode(t, rec) != "storage.copy_invalid" {
		t.Fatalf("both forms = %d %s", rec.Code, rec.Body.String())
	}
	doGroupReq(t, env.srv, env.other, http.MethodPost, url, body, http.StatusNotFound, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodGet, url, nil, http.StatusMethodNotAllowed, nil)
}

func TestServerStorageJobsEndpointGate(t *testing.T) {
	env := newStorageEndpointEnv(t)
	now := time.Now().UTC()
	mk := func(id, kind, state, src, dst string) {
		t.Helper()
		if err := env.srv.Routes.CreateStorageJob(context.Background(), routing.StorageJob{
			ID: id, Kind: kind, State: state, InitiatedBy: "usr_owner", SourceServerID: src, TargetServerID: dst,
			PackageID: "spk_x", PackageSnapshot: "{}", CreatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	mk("sjb_copy", routing.StorageJobCopy, routing.StorageJobRunning, env.storageServer, env.aiServer)
	mk("sjb_done", routing.StorageJobCopy, routing.StorageJobDone, env.storageServer, env.aiServer)
	mk("sjb_elsewhere", routing.StorageJobCopy, routing.StorageJobRunning, env.storageServer, env.dualServer)
	env.srv.storageProgress.Set(env.aiServer, portal.AgentTransferJobReport{JobID: "sjb_copy", Phase: "transferring", BytesDone: 2, BytesTotal: 4}, now)
	url := "/api/portal/servers/" + env.aiServer + "/storage-jobs"

	var list struct {
		Data []portal.StorageJobDTO `json:"data"`
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, url+"?active=1&limit=5", nil, http.StatusOK, &list)
	if len(list.Data) != 1 || list.Data[0].ID != "sjb_copy" || list.Data[0].Progress == nil || list.Data[0].Progress.Phase != "transferring" {
		t.Fatalf("active jobs = %+v", list.Data)
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, url, nil, http.StatusOK, &list)
	if len(list.Data) != 2 {
		t.Fatalf("all jobs = %+v", list.Data)
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, url+"?limit=abc", nil, http.StatusBadRequest, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodPost, url, nil, http.StatusMethodNotAllowed, nil)
	// No access to the server: indistinguishable from a missing one; a
	// storage-only server has no AI view.
	doGroupReq(t, env.srv, env.stranger, http.MethodGet, url, nil, http.StatusNotFound, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodGet, "/api/portal/servers/"+env.storageServer+"/storage-jobs", nil, http.StatusNotFound, nil)
}

// copyReadyEnv is a storage environment whose storage server listens
// (plaintext on loopback) and whose AI server declared the copy-target role
// with install directories, a loopback LAN address and plenty of free space,
// so the AI server is an eligible copy target.
func copyReadyEnv(t *testing.T) storageEndpointEnv {
	t.Helper()
	reg := NewAgentFeaturesRegistry()
	// The in-memory settings store seals job secrets as volatile plaintext.
	srv, dir := newAuthTestServerWithDeps(t, reg, func(d *portal.ServiceDeps) { d.SettingsVolatile = true })
	env := newStorageEndpointEnvOn(t, newRolesEndpointEnvOn(t, srv, dir))
	ctx := context.Background()
	now := time.Now().UTC()
	reg.Set(env.storageServer, []string{portal.AgentFeatureStorageRole})
	reg.Set(env.aiServer, []string{portal.AgentFeatureStorageTarget})
	storageCaps := `{"listening":true,"listen_port":7443,"binaries_dir":true,"models_dir":true}`
	installCaps := `{"binaries_dir":true,"models_dir":true,"max_concurrent_transfers":2}`
	if err := srv.Routes.UpsertTransferCapabilities(ctx, env.storageServer, &storageCaps, nil, nil, nil, now); err != nil {
		t.Fatal(err)
	}
	if err := srv.Routes.UpsertTransferCapabilities(ctx, env.aiServer, nil, &installCaps, nil, nil, now); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{env.storageServer, env.aiServer} {
		s, err := srv.Routes.AIServerByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		s.LANAddress, s.LANSource = "127.0.0.1", routing.LANSourceManual
		if err := srv.Routes.UpdateAIServer(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	const free = 100 << 30
	if err := srv.Routes.InsertTelemetrySample(ctx, routing.TelemetrySample{
		ServerID: env.aiServer, ReportedAt: now.Add(-time.Minute),
		Disks: []routing.DiskSample{{Volume: "/data", Dirs: []string{"install_models", "install_binaries"}, TotalBytes: 2 * free, FreeBytes: free}},
	}); err != nil {
		t.Fatal(err)
	}
	return env
}

func TestCopyEndpointsEligibleTargetAndQueuedJob(t *testing.T) {
	env := copyReadyEnv(t)
	env.pkg(t, "spk_1", routing.StoragePackageReady)
	env.pkg(t, "spk_busy", routing.StoragePackageIngesting)
	base := "/api/portal/storage-servers/" + env.storageServer + "/packages/"

	var targets struct {
		Data []portal.CopyTargetDTO `json:"data"`
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, base+"spk_1/copy-targets", nil, http.StatusOK, &targets)
	var ai portal.CopyTargetDTO
	for _, d := range targets.Data {
		if d.ServerID == env.aiServer {
			ai = d
		}
	}
	if !ai.Eligible || ai.Reason != "" || ai.Fits == nil || !*ai.Fits || ai.FreeBytes != 100<<30 || ai.RequiredBytes <= 0 {
		t.Fatalf("ai target = %+v (all %+v)", ai, targets.Data)
	}

	var res struct {
		Data []portal.CopyJobResultDTO `json:"data"`
	}
	req := portal.CreateCopyJobsRequest{TargetServerIDs: []string{env.aiServer}}
	doGroupReq(t, env.srv, env.owner, http.MethodPost, base+"spk_1/copies", req, http.StatusOK, &res)
	if len(res.Data) != 1 || res.Data[0].ErrorCode != "" || res.Data[0].Job == nil {
		t.Fatalf("results = %+v", res.Data)
	}
	job := res.Data[0].Job
	if job.Kind != routing.StorageJobCopy || job.TargetServerID != env.aiServer || job.SourceServerID != env.storageServer ||
		job.PackageID != "spk_1" || job.InitiatedBy != "usr_owner" ||
		(job.State != routing.StorageJobQueued && job.State != routing.StorageJobRunning) {
		t.Fatalf("job = %+v", job)
	}
	// The same copy again is refused for that target, not the call.
	var repeat struct {
		Data []portal.CopyJobResultDTO `json:"data"`
	}
	doGroupReq(t, env.srv, env.owner, http.MethodPost, base+"spk_1/copies", req, http.StatusOK, &repeat)
	if len(repeat.Data) != 1 || repeat.Data[0].Job != nil || repeat.Data[0].ErrorCode != portal.CopyReasonAlreadyRunning {
		t.Fatalf("repeat results = %+v", repeat.Data)
	}
	// A package that is not ready is 409 for the whole call.
	doGroupReq(t, env.srv, env.owner, http.MethodPost, base+"spk_busy/copies", req, http.StatusConflict, nil)
}

// A manager of the target who cannot see the source's catalog gets the
// server-scope job without the source id and without the package manifest;
// one who also sees the source gets the full job.
func TestServerStorageJobsReducedWithoutSourceVisibility(t *testing.T) {
	env := newStorageEndpointEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()
	// A storage server the owner (who manages the AI server) cannot see.
	if err := env.srv.Routes.CreateAIServer(ctx, routing.AIServer{
		ID: "srv_hidden_st", Name: "hidden", Domain: "hidden.example.test", Status: routing.ServerStatusActive,
		Roles: []string{routing.ServerRoleStorage}, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	snapshot := `{"id":"x","kind":"model","category":"chat","name":"qwen","version":"","files":[{"rel_path":"secret/a.gguf","size":4,"sha256":"` + strings.Repeat("ab", 32) + `"}],"hf_repo":"private/repo","hf_commit":"c0ffee"}`
	mk := func(id, src string) {
		t.Helper()
		if err := env.srv.Routes.CreateStorageJob(ctx, routing.StorageJob{
			ID: id, Kind: routing.StorageJobCopy, State: routing.StorageJobQueued, InitiatedBy: "usr_other",
			SourceServerID: src, TargetServerID: env.aiServer, PackageID: "spk_x", PackageSnapshot: snapshot,
			BytesTotal: 4, CreatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	mk("sjb_hidden", "srv_hidden_st")
	mk("sjb_visible", env.storageServer)
	// The free-text message may name a source address or path; only the code
	// survives the reduction.
	for _, id := range []string{"sjb_hidden", "sjb_visible"} {
		if err := env.srv.Routes.FinishStorageJob(ctx, id, routing.StorageJobFailed, now, "copy.source_unreachable", "dial 10.9.8.7:18381 failed", ""); err != nil {
			t.Fatal(err)
		}
	}

	var list struct {
		Data []portal.StorageJobDTO `json:"data"`
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, "/api/portal/servers/"+env.aiServer+"/storage-jobs", nil, http.StatusOK, &list)
	got := map[string]portal.StorageJobDTO{}
	for _, j := range list.Data {
		got[j.ID] = j
	}
	hidden, visible := got["sjb_hidden"], got["sjb_visible"]
	if hidden.ID == "" || visible.ID == "" {
		t.Fatalf("jobs = %+v", list.Data)
	}
	if hidden.SourceServerID != "" || hidden.PackageID != "" || hidden.BytesTotal != 4 || hidden.State != routing.StorageJobFailed || hidden.ErrorCode != "copy.source_unreachable" || hidden.ErrorMessage != "" || hidden.InitiatedBy != "usr_other" || hidden.TargetServerID != env.aiServer {
		t.Fatalf("hidden-source job = %+v", hidden)
	}
	var pkg map[string]any
	if err := json.Unmarshal(hidden.Package, &pkg); err != nil {
		t.Fatal(err)
	}
	if len(pkg) != 3 || pkg["kind"] != "model" || pkg["category"] != "chat" || pkg["name"] != "qwen" {
		t.Fatalf("reduced package = %v", pkg)
	}
	for _, leak := range []string{"secret/a.gguf", "private/repo", "c0ffee", strings.Repeat("ab", 32), "srv_hidden_st", "10.9.8.7"} {
		raw, _ := json.Marshal(hidden)
		if strings.Contains(string(raw), leak) {
			t.Fatalf("reduced job leaks %q: %s", leak, raw)
		}
	}
	if visible.SourceServerID != env.storageServer || visible.PackageID != "spk_x" || !strings.Contains(string(visible.Package), "secret/a.gguf") || visible.ErrorMessage == "" {
		t.Fatalf("visible-source job = %+v", visible)
	}

	// Dual-role target: the storage-scope list of the dual server lists the
	// jobs whose source is the dual server itself, never the copies onto it
	// from another storage server (those are AI-side and belong to the
	// server-scope list above, reduced there). Otherwise a storage-side
	// manager of the dual server would read the hidden source's catalog data.
	if err := env.srv.Routes.CreateStorageJob(ctx, routing.StorageJob{
		ID: "sjb_dual_in", Kind: routing.StorageJobCopy, State: routing.StorageJobQueued, InitiatedBy: "usr_other",
		SourceServerID: "srv_hidden_st", TargetServerID: env.dualServer, PackageID: "spk_x", PackageSnapshot: snapshot,
		BytesTotal: 4, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := env.srv.Routes.CreateStorageJob(ctx, routing.StorageJob{
		ID: "sjb_dual_out", Kind: routing.StorageJobCopy, State: routing.StorageJobQueued, InitiatedBy: "usr_owner",
		SourceServerID: env.dualServer, TargetServerID: env.aiServer, PackageID: "spk_y", PackageSnapshot: snapshot,
		BytesTotal: 4, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	var storageScope struct {
		Data []portal.StorageJobDTO `json:"data"`
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, "/api/portal/storage-servers/"+env.dualServer+"/jobs", nil, http.StatusOK, &storageScope)
	if len(storageScope.Data) != 1 || storageScope.Data[0].ID != "sjb_dual_out" {
		t.Fatalf("dual storage-scope jobs = %+v, want only the copy served by the dual server", storageScope.Data)
	}
	raw, _ := json.Marshal(storageScope.Data)
	if strings.Contains(string(raw), "srv_hidden_st") {
		t.Fatalf("dual storage-scope list leaks the hidden source: %s", raw)
	}
	var aiScope struct {
		Data []portal.StorageJobDTO `json:"data"`
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, "/api/portal/servers/"+env.dualServer+"/storage-jobs", nil, http.StatusOK, &aiScope)
	if len(aiScope.Data) != 1 || aiScope.Data[0].ID != "sjb_dual_in" || aiScope.Data[0].SourceServerID != "" {
		t.Fatalf("dual server-scope jobs = %+v, want the incoming copy, reduced", aiScope.Data)
	}
}
