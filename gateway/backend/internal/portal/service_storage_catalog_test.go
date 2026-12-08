// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/routing"
	"strings"
	"testing"
)

type catalogFixture struct {
	storageProvisionFixture
	changed []string
}

func newCatalogFixture(t *testing.T) *catalogFixture {
	t.Helper()
	f := &catalogFixture{storageProvisionFixture: newStorageProvisionFixture(t)}
	f.storageProvision(routing.ProvisionKindUser, "usr_member")
	f.e.svc.SetTransferDocumentChangedHook(func(id string) { f.changed = append(f.changed, id) })
	return f
}

func (f *catalogFixture) pkg(id, state string, files ...routing.StoragePackageFile) routing.StoragePackage {
	f.e.t.Helper()
	p := routing.StoragePackage{
		ID: id, ServerID: f.st.ID, Kind: routing.StorageKindModel, Category: "chat", Name: "n-" + id,
		Source: routing.StorageSourceUpload, State: state, Files: files, CreatedAt: f.e.now, UpdatedAt: f.e.now,
		EntriesJSON: `[{"p":"a"},{"p":"b"}]`,
	}
	for _, fl := range files {
		p.SizeBytes += fl.Size
	}
	if err := f.e.routes.CreateStoragePackage(f.e.ctx, p); err != nil {
		f.e.t.Fatal(err)
	}
	return p
}

func (f *catalogFixture) state(id string) string {
	f.e.t.Helper()
	p, err := f.e.routes.StoragePackage(f.e.ctx, id)
	if err != nil {
		f.e.t.Fatal(err)
	}
	return p.State
}

func fileOf(path string, size int64) routing.StoragePackageFile {
	return routing.StoragePackageFile{RelPath: path, Size: size, SHA256: strings.Repeat("a", 64)}
}

func TestCatalogVisibleButNotManageable(t *testing.T) {
	f := newCatalogFixture(t)
	f.pkg("spk_1", routing.StoragePackageReady, fileOf("a.gguf", 10))
	// Capabilities with a configured token: only a manager may learn that.
	caps := `{"binaries_dir":true,"models_dir":true,"listen_port":9,"listening":true,"hf_token_configured":true,"max_concurrent_transfers":2}`
	if err := f.e.routes.UpsertTransferCapabilities(f.e.ctx, f.st.ID, &caps, nil, f.e.now); err != nil {
		t.Fatal(err)
	}
	ctx, svc := f.e.ctx, f.e.svc

	cat, err := svc.StorageCatalog(ctx, f.member, f.st.ID)
	if err != nil || cat.CanManage || cat.Status.HFTokenConfigured || len(cat.Packages) != 1 {
		t.Fatalf("viewer catalog = %+v, %v", cat, err)
	}
	if cat.Packages[0].EntryCount != 2 || len(cat.Packages[0].Files) != 1 {
		t.Fatalf("package dto = %+v", cat.Packages[0])
	}
	if _, err := svc.DeleteStoragePackage(ctx, f.member, f.st.ID, "spk_1"); !errors.Is(err, ErrStorageManageForbidden) {
		t.Fatalf("viewer delete = %v", err)
	}
	if _, err := svc.StorageJobs(ctx, f.member, f.st.ID, false, 0); !errors.Is(err, ErrStorageManageForbidden) {
		t.Fatalf("viewer jobs = %v", err)
	}
	f.job("sjb_x", routing.StorageJobRunning)
	if err := svc.CancelStorageJob(ctx, f.member, "sjb_x"); !errors.Is(err, ErrStorageManageForbidden) {
		t.Fatalf("viewer cancel = %v", err)
	}

	if _, err := svc.StorageCatalog(ctx, f.stranger, f.st.ID); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("stranger catalog = %v", err)
	}
	if _, err := svc.DeleteStoragePackage(ctx, f.stranger, f.st.ID, "spk_1"); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("stranger delete = %v", err)
	}
	if _, err := svc.StorageJobs(ctx, f.stranger, f.st.ID, false, 0); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("stranger jobs = %v", err)
	}
	if err := svc.CancelStorageJob(ctx, f.stranger, "sjb_x"); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("stranger cancel = %v", err)
	}
	if err := svc.CancelStorageJob(ctx, f.stranger, "sjb_nope"); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("stranger cancel unknown = %v", err)
	}
	if _, err := svc.StorageCatalog(ctx, f.member, f.ai.ID); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("catalog of an ai-only server = %v", err)
	}

	mgr, err := svc.StorageCatalog(ctx, f.owner, f.st.ID)
	if err != nil || !mgr.CanManage || !mgr.Status.HFTokenConfigured {
		t.Fatalf("manager catalog = %+v, %v", mgr, err)
	}
	if _, err := svc.StorageJobs(ctx, f.owner, f.st.ID, false, 0); err != nil {
		t.Fatal(err)
	}
	if err := svc.CancelStorageJob(ctx, f.owner, "sjb_x"); err != nil {
		t.Fatal(err)
	}
}

func (f *catalogFixture) job(id, state string) {
	f.e.t.Helper()
	now := f.e.now
	j := routing.StorageJob{ID: id, Kind: routing.StorageJobUpload, State: state, SourceServerID: f.st.ID, PackageSnapshot: `{}`, CreatedAt: now}
	if state == routing.StorageJobRunning {
		j.StartedAt = &now
	}
	if err := f.e.routes.CreateStorageJob(f.e.ctx, j); err != nil {
		f.e.t.Fatal(err)
	}
}

func TestDeleteStoragePackageLifecycle(t *testing.T) {
	f := newCatalogFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	f.pkg("spk_1", routing.StoragePackageReady, fileOf("a.gguf", 10))
	f.pkg("spk_2", routing.StoragePackageMissing, fileOf("b.gguf", 5))

	dto, err := svc.DeleteStoragePackage(ctx, f.owner, f.st.ID, "spk_1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(dto.ID, "sjb_") || dto.Kind != routing.StorageJobStorageDelete || dto.State != routing.StorageJobRunning || dto.PackageID != "spk_1" {
		t.Fatalf("job = %+v", dto)
	}
	if f.state("spk_1") != routing.StoragePackageDeleting || len(f.changed) != 1 || f.changed[0] != f.st.ID {
		t.Fatalf("state = %s changed = %v", f.state("spk_1"), f.changed)
	}
	// The document carries the delete.
	doc, err := svc.AgentTransferDocument(ctx, f.st.ID)
	if err != nil || len(doc.Storage.Deletes) != 1 || doc.Storage.Deletes[0] != (AgentPackageDeleteDTO{JobID: dto.ID, PackageID: "spk_1"}) {
		t.Fatalf("document = %+v, %v", doc.Storage, err)
	}
	if _, err := svc.DeleteStoragePackage(ctx, f.owner, f.st.ID, "spk_1"); !errors.Is(err, ErrStoragePackageBusy) {
		t.Fatalf("second delete = %v", err)
	}
	if _, err := svc.DeleteStoragePackage(ctx, f.owner, f.st.ID, "spk_nope"); !errors.Is(err, routing.ErrStoragePackageNotFound) {
		t.Fatalf("unknown package = %v", err)
	}

	// Done: the row goes, the job and its snapshot stay.
	job, _ := f.e.routes.StorageJob(ctx, dto.ID)
	if err := svc.recordStorageDeleteOutcome(ctx, job, storageOutcome{State: routing.StorageJobDone}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.routes.StoragePackage(ctx, "spk_1"); !errors.Is(err, routing.ErrStoragePackageNotFound) {
		t.Fatalf("row still there: %v", err)
	}
	done, _ := f.e.routes.StorageJob(ctx, dto.ID)
	var snap StorageJobSnapshot
	if done.State != routing.StorageJobDone || json.Unmarshal([]byte(done.PackageSnapshot), &snap) != nil || snap.ID != "spk_1" || len(snap.Files) != 1 || snap.PreviousState != routing.StoragePackageReady {
		t.Fatalf("job = %+v snap = %+v", done, snap)
	}

	// Failed: back to the state it had (missing stays missing).
	dto2, err := svc.DeleteStoragePackage(ctx, f.owner, f.st.ID, "spk_2")
	if err != nil {
		t.Fatal(err)
	}
	job2, _ := f.e.routes.StorageJob(ctx, dto2.ID)
	if err := svc.recordStorageDeleteOutcome(ctx, job2, storageOutcome{State: routing.StorageJobFailed, ErrorCode: "x"}); err != nil {
		t.Fatal(err)
	}
	if f.state("spk_2") != routing.StoragePackageMissing {
		t.Fatalf("state = %s", f.state("spk_2"))
	}
	// A repeated outcome is harmless.
	if err := svc.recordStorageDeleteOutcome(ctx, job2, storageOutcome{State: routing.StorageJobFailed, ErrorCode: "x"}); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteFailedPackageIsImmediate(t *testing.T) {
	f := newCatalogFixture(t)
	f.pkg("spk_f", routing.StoragePackageFailed)
	f.pkg("spk_i", routing.StoragePackageIngesting)
	dto, err := f.e.svc.DeleteStoragePackage(f.e.ctx, f.owner, f.st.ID, "spk_f")
	if err != nil || dto.State != routing.StorageJobDone || dto.FinishedAt == nil {
		t.Fatalf("dto = %+v, %v", dto, err)
	}
	if _, err := f.e.routes.StoragePackage(f.e.ctx, "spk_f"); !errors.Is(err, routing.ErrStoragePackageNotFound) {
		t.Fatalf("row still there: %v", err)
	}
	if len(f.changed) != 0 {
		t.Fatalf("document pushed for an immediate delete: %v", f.changed)
	}
	if _, err := f.e.svc.DeleteStoragePackage(f.e.ctx, f.owner, f.st.ID, "spk_i"); !errors.Is(err, ErrStoragePackageBusy) {
		t.Fatalf("ingesting delete = %v", err)
	}
}

func inv(id string, files ...StorageInventoryFile) StorageInventoryEntry {
	return StorageInventoryEntry{PackageID: id, Files: files}
}

func TestDriftMarksMissingAndRestores(t *testing.T) {
	f := newCatalogFixture(t)
	f.pkg("spk_1", routing.StoragePackageReady, fileOf("a", 10), fileOf("b", 20))
	f.pkg("spk_2", routing.StoragePackageReady, fileOf("a", 10))
	ctx, svc := f.e.ctx, f.e.svc

	err := svc.RecordStorageInventory(ctx, f.st.ID, []StorageInventoryEntry{
		inv("spk_1", StorageInventoryFile{"a", 10}, StorageInventoryFile{"b", 21}), // size changed
		inv("spk_2", StorageInventoryFile{"a", 10}),
		inv("spk_unknown", StorageInventoryFile{"z", 1}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if f.state("spk_1") != routing.StoragePackageMissing || f.state("spk_2") != routing.StoragePackageReady {
		t.Fatalf("states = %s, %s", f.state("spk_1"), f.state("spk_2"))
	}
	// A file reported missing, and a package absent from the inventory.
	if err := svc.RecordStorageInventory(ctx, f.st.ID, []StorageInventoryEntry{inv("spk_2", StorageInventoryFile{"a", -1})}); err != nil {
		t.Fatal(err)
	}
	if f.state("spk_2") != routing.StoragePackageMissing {
		t.Fatalf("state = %s", f.state("spk_2"))
	}
	// The files return.
	if err := svc.RecordStorageInventory(ctx, f.st.ID, []StorageInventoryEntry{
		inv("spk_1", StorageInventoryFile{"a", 10}, StorageInventoryFile{"b", 20}),
		inv("spk_2", StorageInventoryFile{"a", 10}),
	}); err != nil {
		t.Fatal(err)
	}
	if f.state("spk_1") != routing.StoragePackageReady || f.state("spk_2") != routing.StoragePackageReady {
		t.Fatalf("states = %s, %s", f.state("spk_1"), f.state("spk_2"))
	}
	p, _ := f.e.routes.StoragePackage(ctx, "spk_1")
	if p.Error != "" {
		t.Fatalf("error = %q", p.Error)
	}
}

func TestDriftWaitsForFirstInventory(t *testing.T) {
	f := newCatalogFixture(t)
	f.pkg("spk_1", routing.StoragePackageReady, fileOf("a", 10))
	svc, ctx := f.e.svc, f.e.ctx
	if _, err := svc.StorageCatalog(ctx, f.owner, f.st.ID); err != nil {
		t.Fatal(err)
	}
	if svc.storage.inventoryKnown[f.st.ID] || f.state("spk_1") != routing.StoragePackageReady {
		t.Fatal("state flipped or inventory known before any inventory arrived")
	}
	if err := svc.RecordStorageInventory(ctx, f.st.ID, nil); err != nil {
		t.Fatal(err)
	}
	if !svc.storage.inventoryKnown[f.st.ID] || f.state("spk_1") != routing.StoragePackageMissing {
		t.Fatalf("known = %v state = %s", svc.storage.inventoryKnown[f.st.ID], f.state("spk_1"))
	}
	if svc.storage.inventoryKnown["srv_other"] {
		t.Fatal("inventory knowledge leaked to another server")
	}
}

func TestDriftIgnoresIngestingAndDeleting(t *testing.T) {
	f := newCatalogFixture(t)
	f.pkg("spk_i", routing.StoragePackageIngesting, fileOf("a", 10))
	f.pkg("spk_d", routing.StoragePackageDeleting, fileOf("a", 10))
	f.pkg("spk_f", routing.StoragePackageFailed, fileOf("a", 10))
	if err := f.e.svc.RecordStorageInventory(f.e.ctx, f.st.ID, nil); err != nil {
		t.Fatal(err)
	}
	if f.state("spk_i") != routing.StoragePackageIngesting || f.state("spk_d") != routing.StoragePackageDeleting || f.state("spk_f") != routing.StoragePackageFailed {
		t.Fatalf("states = %s %s %s", f.state("spk_i"), f.state("spk_d"), f.state("spk_f"))
	}
}

func TestCancelStorageJob(t *testing.T) {
	f := newCatalogFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	f.pkg("spk_up", routing.StoragePackageIngesting)
	up := routing.StorageJob{ID: "sjb_up", Kind: routing.StorageJobUpload, State: routing.StorageJobRunning, SourceServerID: f.st.ID, PackageID: "spk_up", PackageSnapshot: `{}`, CreatedAt: f.e.now, StartedAt: &f.e.now}
	if err := f.e.routes.CreateStorageJob(ctx, up); err != nil {
		t.Fatal(err)
	}
	if err := svc.CancelStorageJob(ctx, f.owner, "sjb_up"); err != nil {
		t.Fatal(err)
	}
	p, _ := f.e.routes.StoragePackage(ctx, "spk_up")
	j, _ := f.e.routes.StorageJob(ctx, "sjb_up")
	if p.State != routing.StoragePackageFailed || p.Error != StorageErrJobCancelled || j.State != routing.StorageJobCancelled || len(f.changed) != 1 {
		t.Fatalf("package = %+v job = %+v changed = %v", p, j, f.changed)
	}
	if err := svc.CancelStorageJob(ctx, f.owner, "sjb_up"); !errors.Is(err, routing.ErrStorageJobFinished) {
		t.Fatalf("second cancel = %v", err)
	}

	// A delete cancelled: the package returns to what it was.
	f.pkg("spk_m", routing.StoragePackageMissing, fileOf("a", 1))
	dto, err := svc.DeleteStoragePackage(ctx, f.owner, f.st.ID, "spk_m")
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.CancelStorageJob(ctx, f.owner, dto.ID); err != nil {
		t.Fatal(err)
	}
	if f.state("spk_m") != routing.StoragePackageMissing {
		t.Fatalf("state = %s", f.state("spk_m"))
	}
	doc, _ := svc.AgentTransferDocument(ctx, f.st.ID)
	if len(doc.Storage.Deletes) != 0 || len(doc.Storage.Uploads) != 0 {
		t.Fatalf("cancelled jobs still in the document: %+v", doc.Storage)
	}

	// A queued job cancels too; the list shows the history.
	f.job("sjb_q", routing.StorageJobQueued)
	if err := svc.CancelStorageJob(ctx, f.owner, "sjb_q"); err != nil {
		t.Fatal(err)
	}
	jobs, err := svc.StorageJobs(ctx, f.owner, f.st.ID, false, 0)
	if err != nil || len(jobs) != 3 {
		t.Fatalf("jobs = %+v, %v", jobs, err)
	}
	active, err := svc.StorageJobs(ctx, f.owner, f.st.ID, true, 1000)
	if err != nil || len(active) != 0 {
		t.Fatalf("active = %+v, %v", active, err)
	}
}
