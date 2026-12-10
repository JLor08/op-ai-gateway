// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/routing"
	"strings"
	"testing"
	"time"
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
	if err := f.e.routes.UpsertTransferCapabilities(f.e.ctx, f.st.ID, &caps, nil, nil, nil, f.e.now); err != nil {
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
	up := routing.StorageJob{ID: "sjb_i", Kind: routing.StorageJobUpload, State: routing.StorageJobRunning, SourceServerID: f.st.ID, PackageID: "spk_i", PackageSnapshot: `{}`, CreatedAt: f.e.now, StartedAt: &f.e.now}
	if err := f.e.routes.CreateStorageJob(f.e.ctx, up); err != nil {
		t.Fatal(err)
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
	if f.state("spk_1") != routing.StoragePackageReady {
		t.Fatal("state flipped before any inventory arrived")
	}
	if err := svc.RecordStorageInventory(ctx, f.st.ID, nil); err != nil {
		t.Fatal(err)
	}
	if f.state("spk_1") != routing.StoragePackageMissing {
		t.Fatalf("state = %s", f.state("spk_1"))
	}
}

// restoreAfter deletes spk_1 and ends the delete with the given outcome.
func (f *catalogFixture) deleteThen(finish func(job routing.StorageJob)) {
	f.e.t.Helper()
	dto, err := f.e.svc.DeleteStoragePackage(f.e.ctx, f.owner, f.st.ID, "spk_1")
	if err != nil {
		f.e.t.Fatal(err)
	}
	job, _ := f.e.routes.StorageJob(f.e.ctx, dto.ID)
	finish(job)
}

func TestRestoreJudgesAgainstLastInventory(t *testing.T) {
	failed := func(f *catalogFixture) func(routing.StorageJob) {
		return func(job routing.StorageJob) {
			if err := f.e.svc.recordStorageDeleteOutcome(f.e.ctx, job, storageOutcome{State: routing.StorageJobFailed, ErrorCode: "x"}); err != nil {
				f.e.t.Fatal(err)
			}
		}
	}
	cancelled := func(f *catalogFixture) func(routing.StorageJob) {
		return func(job routing.StorageJob) {
			if err := f.e.svc.CancelStorageJob(f.e.ctx, f.owner, job.ID); err != nil {
				f.e.t.Fatal(err)
			}
		}
	}
	for name, finish := range map[string]func(*catalogFixture) func(routing.StorageJob){"failed": failed, "cancelled": cancelled} {
		t.Run(name+"/half-deleted", func(t *testing.T) {
			f := newCatalogFixture(t)
			f.pkg("spk_1", routing.StoragePackageReady, fileOf("a", 10), fileOf("b", 20))
			f.deleteThen(func(job routing.StorageJob) {
				// The agent removed b, reported the inventory while the package was deleting.
				if err := f.e.svc.RecordStorageInventory(f.e.ctx, f.st.ID, []StorageInventoryEntry{inv("spk_1", StorageInventoryFile{"a", 10})}); err != nil {
					t.Fatal(err)
				}
				finish(f)(job)
			})
			if f.state("spk_1") != routing.StoragePackageMissing {
				t.Fatalf("state = %s, want missing", f.state("spk_1"))
			}
		})
		t.Run(name+"/intact", func(t *testing.T) {
			f := newCatalogFixture(t)
			f.pkg("spk_1", routing.StoragePackageReady, fileOf("a", 10))
			f.deleteThen(func(job routing.StorageJob) {
				if err := f.e.svc.RecordStorageInventory(f.e.ctx, f.st.ID, []StorageInventoryEntry{inv("spk_1", StorageInventoryFile{"a", 10})}); err != nil {
					t.Fatal(err)
				}
				finish(f)(job)
			})
			if f.state("spk_1") != routing.StoragePackageReady {
				t.Fatalf("state = %s, want ready", f.state("spk_1"))
			}
		})
		t.Run(name+"/no-inventory", func(t *testing.T) {
			f := newCatalogFixture(t)
			f.pkg("spk_1", routing.StoragePackageReady, fileOf("a", 10))
			f.deleteThen(func(job routing.StorageJob) { finish(f)(job) })
			if f.state("spk_1") != routing.StoragePackageMissing {
				t.Fatalf("state = %s, want missing (fail closed)", f.state("spk_1"))
			}
		})
	}
}

// flakyStore fails chosen writes of the catalog store.
type flakyStore struct {
	routing.Store
	failSetState, failCreateJob, failFinishJob bool
}

func (s *flakyStore) SetStoragePackageState(ctx context.Context, id, state, msg string) error {
	if s.failSetState {
		return errors.New("injected state failure")
	}
	return s.Store.SetStoragePackageState(ctx, id, state, msg)
}

func (s *flakyStore) CreateStorageJob(ctx context.Context, j routing.StorageJob) error {
	if s.failCreateJob {
		return errors.New("injected create failure")
	}
	return s.Store.CreateStorageJob(ctx, j)
}

func (s *flakyStore) FinishStorageJob(ctx context.Context, id, state string, at time.Time, c, m, r string) error {
	if s.failFinishJob {
		return errors.New("injected finish failure")
	}
	return s.Store.FinishStorageJob(ctx, id, state, at, c, m, r)
}

func TestOrphanedPackageCanBeDeleted(t *testing.T) {
	f := newCatalogFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	flaky := &flakyStore{Store: svc.routes}
	svc.routes = flaky

	// (a) Cancel's second write fails: the job is cancelled, the package stays deleting.
	f.pkg("spk_1", routing.StoragePackageReady, fileOf("a", 1))
	dto, err := svc.DeleteStoragePackage(ctx, f.owner, f.st.ID, "spk_1")
	if err != nil {
		t.Fatal(err)
	}
	flaky.failSetState = true
	if err := svc.CancelStorageJob(ctx, f.owner, dto.ID); err == nil {
		t.Fatal("cancel did not report the failed package write")
	}
	flaky.failSetState = false
	if f.state("spk_1") != routing.StoragePackageDeleting {
		t.Fatalf("state = %s", f.state("spk_1"))
	}
	if _, err := svc.DeleteStoragePackage(ctx, f.owner, f.st.ID, "spk_1"); err != nil {
		t.Fatalf("orphan not deletable: %v", err)
	}
	if f.state("spk_1") != routing.StoragePackageDeleting {
		t.Fatalf("state = %s", f.state("spk_1"))
	}
	// A package with a live job stays busy.
	if _, err := svc.DeleteStoragePackage(ctx, f.owner, f.st.ID, "spk_1"); !errors.Is(err, ErrStoragePackageBusy) {
		t.Fatalf("delete with a live job = %v", err)
	}

	// (b) The state write after the job insert fails: the job is failed, the
	// package untouched, and a retry works.
	f.pkg("spk_2", routing.StoragePackageReady, fileOf("a", 1))
	flaky.failSetState = true
	if _, err := svc.DeleteStoragePackage(ctx, f.owner, f.st.ID, "spk_2"); err == nil {
		t.Fatal("delete did not report the failed state write")
	}
	flaky.failSetState = false
	jobs, _ := svc.routes.StorageJobsByServer(ctx, f.st.ID, true, 100)
	for _, j := range jobs {
		if j.PackageID == "spk_2" {
			t.Fatalf("job of an unmarked package left active: %+v", j)
		}
	}
	if f.state("spk_2") != routing.StoragePackageReady {
		t.Fatalf("state = %s", f.state("spk_2"))
	}
	if _, err := svc.DeleteStoragePackage(ctx, f.owner, f.st.ID, "spk_2"); err != nil {
		t.Fatal(err)
	}

	// (c) A failed job insert changes nothing.
	f.pkg("spk_3", routing.StoragePackageReady, fileOf("a", 1))
	flaky.failCreateJob = true
	if _, err := svc.DeleteStoragePackage(ctx, f.owner, f.st.ID, "spk_3"); err == nil {
		t.Fatal("delete did not report the failed job insert")
	}
	flaky.failCreateJob = false
	if f.state("spk_3") != routing.StoragePackageReady {
		t.Fatalf("state = %s", f.state("spk_3"))
	}

	// (d) Crash between the writes of the old order, and of the new one:
	// deleting without any job, or a running delete with the package still ready.
	f.pkg("spk_4", routing.StoragePackageDeleting, fileOf("a", 1))
	if _, err := svc.DeleteStoragePackage(ctx, f.owner, f.st.ID, "spk_4"); err != nil {
		t.Fatalf("deleting orphan: %v", err)
	}
	f.pkg("spk_5", routing.StoragePackageIngesting)
	if _, err := svc.DeleteStoragePackage(ctx, f.owner, f.st.ID, "spk_5"); err != nil {
		t.Fatalf("ingesting orphan: %v", err)
	}
	f.pkg("spk_6", routing.StoragePackageReady, fileOf("a", 1))
	dto6, err := svc.DeleteStoragePackage(ctx, f.owner, f.st.ID, "spk_6")
	if err != nil {
		t.Fatal(err)
	}
	f.e.routes.SetStoragePackageState(ctx, "spk_6", routing.StoragePackageReady, "") // as if the state write never happened
	job6, _ := f.e.routes.StorageJob(ctx, dto6.ID)
	if err := svc.recordStorageDeleteOutcome(ctx, job6, storageOutcome{State: routing.StorageJobDone}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.routes.StoragePackage(ctx, "spk_6"); !errors.Is(err, routing.ErrStoragePackageNotFound) {
		t.Fatalf("row survived the delete outcome: %v", err)
	}

	// Immediate failed-package delete: the audit job is inserted first, so a
	// failed insert leaves the row.
	f.pkg("spk_7", routing.StoragePackageFailed)
	flaky.failCreateJob = true
	if _, err := svc.DeleteStoragePackage(ctx, f.owner, f.st.ID, "spk_7"); err == nil {
		t.Fatal("expected failure")
	}
	flaky.failCreateJob = false
	if f.state("spk_7") != routing.StoragePackageFailed {
		t.Fatalf("failed row lost without an audit job: %s", f.state("spk_7"))
	}
}

func TestCancelThenStaleOutcomeKeepsPackage(t *testing.T) {
	f := newCatalogFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	f.pkg("spk_1", routing.StoragePackageReady, fileOf("a", 1))
	if err := svc.RecordStorageInventory(ctx, f.st.ID, []StorageInventoryEntry{inv("spk_1", StorageInventoryFile{"a", 1})}); err != nil {
		t.Fatal(err)
	}
	dto, err := svc.DeleteStoragePackage(ctx, f.owner, f.st.ID, "spk_1")
	if err != nil {
		t.Fatal(err)
	}
	stale, _ := f.e.routes.StorageJob(ctx, dto.ID) // read while still running
	if err := svc.CancelStorageJob(ctx, f.owner, dto.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.recordStorageDeleteOutcome(ctx, stale, storageOutcome{State: routing.StorageJobDone}); err != nil {
		t.Fatal(err)
	}
	if f.state("spk_1") != routing.StoragePackageReady {
		t.Fatalf("a cancelled delete removed or changed the package: %s", f.state("spk_1"))
	}
	j, _ := f.e.routes.StorageJob(ctx, dto.ID)
	if j.State != routing.StorageJobCancelled {
		t.Fatalf("job = %s", j.State)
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

func TestReportFirstThenCancelKeepsDone(t *testing.T) {
	f := newCatalogFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	f.pkg("spk_1", routing.StoragePackageReady, fileOf("a", 1))
	dto, err := svc.DeleteStoragePackage(ctx, f.owner, f.st.ID, "spk_1")
	if err != nil {
		t.Fatal(err)
	}
	job, _ := f.e.routes.StorageJob(ctx, dto.ID)
	if err := svc.recordStorageDeleteOutcome(ctx, job, storageOutcome{State: routing.StorageJobDone}); err != nil {
		t.Fatal(err)
	}
	if err := svc.CancelStorageJob(ctx, f.owner, dto.ID); !errors.Is(err, routing.ErrStorageJobFinished) {
		t.Fatalf("cancel after the outcome = %v", err)
	}
	j, _ := f.e.routes.StorageJob(ctx, dto.ID)
	if j.State != routing.StorageJobDone {
		t.Fatalf("history says %s, want done", j.State)
	}
}

func TestDeleteBusyWhileAnyJobActive(t *testing.T) {
	f := newCatalogFixture(t)
	f.pkg("spk_1", routing.StoragePackageReady, fileOf("a", 1))
	cp := routing.StorageJob{ID: "sjb_cp", Kind: routing.StorageJobHFImport, State: routing.StorageJobQueued, SourceServerID: f.st.ID, PackageID: "spk_1", PackageSnapshot: `{}`, CreatedAt: f.e.now}
	if err := f.e.routes.CreateStorageJob(f.e.ctx, cp); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.svc.DeleteStoragePackage(f.e.ctx, f.owner, f.st.ID, "spk_1"); !errors.Is(err, ErrStoragePackageBusy) {
		t.Fatalf("delete with a queued import = %v", err)
	}
}
