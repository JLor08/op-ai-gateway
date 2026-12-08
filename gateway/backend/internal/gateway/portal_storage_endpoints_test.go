// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"net/http"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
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
	env := storageEndpointEnv{rolesEndpointEnv: newRolesEndpointEnv(t)}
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
