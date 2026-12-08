// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"net/http"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"strings"
	"testing"
	"time"
)

// TestInstalledPackagesEndpoints pins GET .../installed-packages (200, 404 for
// an invisible or storage-only server) and DELETE
// .../installed-packages/{installJobId} (202 with the job, 404 unknown, 409
// unsupported agent, 405 wrong method).
func TestInstalledPackagesEndpoints(t *testing.T) {
	env := copyReadyEnv(t)
	ctx := context.Background()
	base := "/api/portal/servers/" + env.aiServer + "/installed-packages"
	if err := env.srv.Routes.ReplaceInstalledPackages(ctx, env.aiServer, []routing.InstalledPackage{{
		InstallJobID: "sjb_i1", PackageID: "spk_1", Kind: routing.StorageKindBinary, Name: "llama", Version: "b1",
		Digest: strings.Repeat("ab", 32), Path: "/opt/bin/llama", Files: 2, Bytes: 99, InstalledAt: time.Now().UTC(),
	}}); err != nil {
		t.Fatal(err)
	}

	// Unsupported agent: the list says so, a delete is 409.
	var list portal.InstalledPackagesDTO
	doGroupReq(t, env.srv, env.owner, http.MethodGet, base, nil, http.StatusOK, &list)
	if list.Supported || len(list.Packages) != 1 || list.Packages[0].Path != "/opt/bin/llama" {
		t.Fatalf("unsupported list = %+v", list)
	}
	doGroupReq(t, env.srv, env.owner, http.MethodDelete, base+"/sjb_i1", nil, http.StatusConflict, nil)

	env.srv.AgentFeatures.Set(env.aiServer, []string{portal.AgentFeatureStorageTarget, portal.AgentFeatureInstalledBinaries})
	doGroupReq(t, env.srv, env.owner, http.MethodGet, base, nil, http.StatusOK, &list)
	if !list.Supported || len(list.Packages) != 1 || list.Packages[0].DeleteJob != nil {
		t.Fatalf("supported list = %+v", list)
	}
	doGroupReq(t, env.srv, env.owner, http.MethodDelete, base+"/sjb_nope", nil, http.StatusNotFound, nil)
	doGroupReq(t, env.srv, env.stranger, http.MethodDelete, base+"/sjb_i1", nil, http.StatusNotFound, nil)

	var job portal.StorageJobDTO
	doGroupReq(t, env.srv, env.owner, http.MethodDelete, base+"/sjb_i1", nil, http.StatusAccepted, &job)
	if job.Kind != routing.StorageJobInstalledDelete || job.State != routing.StorageJobRunning || job.TargetServerID != env.aiServer || job.SourceServerID != "" {
		t.Fatalf("job = %+v", job)
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, base, nil, http.StatusOK, &list)
	if list.Packages[0].DeleteJob == nil || list.Packages[0].DeleteJob.ID != job.ID {
		t.Fatalf("list after delete = %+v", list)
	}

	// Access and method gates.
	doGroupReq(t, env.srv, env.stranger, http.MethodGet, base, nil, http.StatusNotFound, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodGet, "/api/portal/servers/"+env.storageServer+"/installed-packages", nil, http.StatusNotFound, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodPost, base, nil, http.StatusMethodNotAllowed, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodGet, base+"/sjb_i1", nil, http.StatusMethodNotAllowed, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodDelete, base+"/sjb_i1/extra", nil, http.StatusNotFound, nil)

	// The cancel endpoint accepts a delete_installed job (no source server).
	doGroupReq(t, env.srv, env.owner, http.MethodPost, "/api/portal/storage-jobs/"+job.ID+"/cancel", nil, http.StatusNoContent, nil)
}
