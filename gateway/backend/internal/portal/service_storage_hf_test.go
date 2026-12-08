// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
	"fmt"
	"op-ai-gateway/internal/routing"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	hfCommit = strings.Repeat("c", 40)
	hfBlob   = strings.Repeat("d", 40)
)

// hfFiles is a listing with one LFS file, one plain file, a zero-byte file
// and a file whose path is not a valid rel_path (a leading dot).
func hfFiles() []AgentHFFileSpecDTO {
	return []AgentHFFileSpecDTO{
		{Path: "model.gguf", Size: 100, LFSSHA256: hexOf("a")},
		{Path: "cfg/config.json", Size: 20, BlobID: hfBlob},
		{Path: "empty.txt", Size: 0, BlobID: hfBlob},
		{Path: ".gitattributes", Size: 5, BlobID: hfBlob},
	}
}

// listing requests a listing of org/repo and returns its request id.
func (f uploadFixture) listing(t *testing.T) string {
	t.Helper()
	dto, err := f.e.svc.RequestHFListing(f.e.ctx, f.owner, f.st.ID, HFListingRequest{Repo: "org/repo"})
	if err != nil {
		t.Fatal(err)
	}
	return dto.RequestID
}

func (f uploadFixture) reportListing(t *testing.T, res AgentHFListResult) {
	t.Helper()
	if _, err := f.e.svc.RecordTransferReport(f.e.ctx, f.st.ID, AgentTransferReport{HFLists: []AgentHFListResult{res}}); err != nil {
		t.Fatal(err)
	}
}

// readyListing is a listing the agent answered with hfFiles.
func (f uploadFixture) readyListing(t *testing.T) string {
	t.Helper()
	rid := f.listing(t)
	f.reportListing(t, AgentHFListResult{RequestID: rid, Commit: hfCommit, Files: hfFiles()})
	return rid
}

func (f uploadFixture) doc(t *testing.T) *AgentStorageSectionDTO {
	t.Helper()
	doc, err := f.e.svc.AgentTransferDocument(f.e.ctx, f.st.ID)
	if err != nil || doc.Storage == nil {
		t.Fatalf("document = %+v, %v", doc, err)
	}
	return doc.Storage
}

func (f uploadFixture) importModel(t *testing.T, rid, name string, paths ...string) StorageJobDTO {
	t.Helper()
	if len(paths) == 0 {
		paths = []string{"model.gguf"}
	}
	job, err := f.e.svc.CreateHFImport(f.e.ctx, f.owner, f.st.ID, CreateHFImportRequest{RequestID: rid, Category: "chat", Name: name, Paths: paths})
	if err != nil {
		t.Fatal(err)
	}
	return job
}

// tick makes the service clock advance a second on every read, so jobs
// created one after the other are ordered by their creation time.
func (f uploadFixture) tick() {
	var mu sync.Mutex
	now := f.e.now
	f.e.svc.clock = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(time.Second)
		return now
	}
}

func (f uploadFixture) jobState(t *testing.T, id string) routing.StorageJob {
	t.Helper()
	j, err := f.e.routes.StorageJob(f.e.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func TestHFListingRoundTrip(t *testing.T) {
	f := newUploadFixture(t)
	svc, ctx := f.e.svc, f.e.ctx

	dto, err := svc.RequestHFListing(ctx, f.owner, f.st.ID, HFListingRequest{Repo: "org/repo"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(dto.RequestID, "hfl_") || len(dto.RequestID) != 36 || dto.State != HFListingPending || dto.Revision != "main" || dto.Repo != "org/repo" {
		t.Fatalf("pending listing = %+v", dto)
	}
	if !reflect.DeepEqual(f.changed, []string{f.st.ID}) {
		t.Fatalf("pushes after the request = %v", f.changed)
	}
	sec := f.doc(t)
	if !reflect.DeepEqual(sec.HFLists, []AgentHFListRequestDTO{{RequestID: dto.RequestID, Repo: "org/repo", Revision: "main"}}) {
		t.Fatalf("document lists = %+v", sec.HFLists)
	}

	// A result from another server is not accepted.
	if _, err := svc.RecordTransferReport(ctx, "srv_other", AgentTransferReport{HFLists: []AgentHFListResult{{RequestID: dto.RequestID, Commit: hfCommit}}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := svc.HFListing(ctx, f.owner, f.st.ID, dto.RequestID); got.State != HFListingPending {
		t.Fatalf("listing after a foreign result = %+v", got)
	}

	f.changed = nil
	f.reportListing(t, AgentHFListResult{RequestID: dto.RequestID, Commit: hfCommit, Files: hfFiles(), Truncated: true})
	got, err := svc.HFListing(ctx, f.owner, f.st.ID, dto.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	wantFiles := []HFFileDTO{{"model.gguf", 100, true, true}, {"cfg/config.json", 20, false, true}, {"empty.txt", 0, false, true}, {".gitattributes", 5, false, false}}
	if got.State != HFListingReady || got.Commit != hfCommit || !got.Truncated || !reflect.DeepEqual(got.Files, wantFiles) {
		t.Fatalf("ready listing = %+v", got)
	}
	if !reflect.DeepEqual(f.changed, []string{f.st.ID}) {
		t.Fatalf("pushes after the result = %v", f.changed)
	}
	if sec := f.doc(t); len(sec.HFLists) != 0 {
		t.Fatalf("answered request still in the document: %+v", sec.HFLists)
	}

	// The agent re-sends the result until the request leaves its document:
	// repeats change nothing and push nothing.
	f.changed = nil
	f.reportListing(t, AgentHFListResult{RequestID: dto.RequestID, ErrorCode: "hf.not_found"})
	if again, _ := svc.HFListing(ctx, f.owner, f.st.ID, dto.RequestID); !reflect.DeepEqual(again, got) || f.changed != nil {
		t.Fatalf("listing after a repeat = %+v (pushes %v)", again, f.changed)
	}

	// Failures keep a known code; anything else is hf.bad_response.
	for _, c := range []struct {
		res  AgentHFListResult
		want string
	}{
		{AgentHFListResult{ErrorCode: "hf.unauthorized", ErrorMessage: "gated"}, "hf.unauthorized"},
		{AgentHFListResult{ErrorCode: "something.else"}, "hf.bad_response"},
		{AgentHFListResult{Commit: "main"}, "hf.bad_response"},
		{AgentHFListResult{Commit: hfCommit, Files: []AgentHFFileSpecDTO{{Path: "a", Size: 1}}}, "hf.bad_response"},
		{AgentHFListResult{Commit: hfCommit, Files: []AgentHFFileSpecDTO{{Path: "../a", Size: 1, BlobID: hfBlob}}}, "hf.bad_response"},
		{AgentHFListResult{Commit: hfCommit, Files: []AgentHFFileSpecDTO{{Path: "a", Size: 1, BlobID: hfBlob}, {Path: "a", Size: 1, BlobID: hfBlob}}}, "hf.bad_response"},
		{AgentHFListResult{Commit: hfCommit, Files: make([]AgentHFFileSpecDTO, hfMaxListingFiles+1)}, "hf.bad_response"},
	} {
		rid := f.listing(t)
		c.res.RequestID = rid
		f.reportListing(t, c.res)
		got, _ := svc.HFListing(ctx, f.owner, f.st.ID, rid)
		if got.State != HFListingFailed || got.ErrorCode != c.want || len(got.Files) != 0 {
			t.Fatalf("listing for %+v = %+v, want failed %s", c.res, got, c.want)
		}
	}
}

func TestHFListingValidationAndBounds(t *testing.T) {
	f := newUploadFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	for _, req := range []HFListingRequest{
		{Repo: ""}, {Repo: "a/b/c"}, {Repo: "-x"}, {Repo: "org/repo", Revision: "a..b"}, {Repo: "org/repo", Revision: "a b"},
	} {
		if _, err := svc.RequestHFListing(ctx, f.owner, f.st.ID, req); !errors.Is(err, ErrStorageHFInvalidRepo) {
			t.Fatalf("listing %+v = %v", req, err)
		}
	}
	if _, err := svc.RequestHFListing(ctx, f.member, f.st.ID, HFListingRequest{Repo: "org/repo"}); !errors.Is(err, ErrStorageManageForbidden) {
		t.Fatalf("viewer listing = %v", err)
	}
	rid := f.listing(t)
	if _, err := svc.HFListing(ctx, f.member, f.st.ID, rid); !errors.Is(err, ErrStorageManageForbidden) {
		t.Fatalf("viewer read = %v", err)
	}
	if _, err := svc.HFListing(ctx, f.owner, f.st.ID, "hfl_nope"); !errors.Is(err, ErrStorageHFListingExpired) {
		t.Fatalf("unknown listing = %v", err)
	}

	// Per-server bound on pending requests.
	for range hfMaxPendingListingsPerServer - 1 {
		f.listing(t)
	}
	if _, err := svc.RequestHFListing(ctx, f.owner, f.st.ID, HFListingRequest{Repo: "org/repo"}); !errors.Is(err, ErrStorageHFListingLimit) {
		t.Fatalf("listing beyond the per-server bound = %v", err)
	}
	// An answered request frees its pending slot.
	f.reportListing(t, AgentHFListResult{RequestID: rid, Commit: hfCommit})
	f.listing(t)

	// The global bound evicts the oldest answered listing first, and refuses
	// when every cached listing is pending. Fill the cache with pending
	// requests of other servers around one answered listing of this one.
	svc.storage.mu.Lock()
	clear(svc.storage.hfListings)
	answered := &hfListing{requestID: "hfl_answered", serverID: f.st.ID, state: HFListingReady, createdAt: f.e.now.Add(-time.Minute), expiresAt: f.e.now.Add(hfListingTTL)}
	svc.storage.hfListings[answered.requestID] = answered
	for i := range hfMaxCachedListings - 1 {
		id := fmt.Sprintf("hfl_fill%02d", i)
		svc.storage.hfListings[id] = &hfListing{requestID: id, serverID: fmt.Sprintf("srv_%d", i), state: HFListingPending, createdAt: f.e.now, expiresAt: f.e.now.Add(hfListingTTL)}
	}
	svc.storage.mu.Unlock()
	if _, err := svc.RequestHFListing(ctx, f.owner, f.st.ID, HFListingRequest{Repo: "org/repo"}); err != nil {
		t.Fatalf("listing at the global bound with an answered one to evict = %v", err)
	}
	if _, err := svc.HFListing(ctx, f.owner, f.st.ID, answered.requestID); !errors.Is(err, ErrStorageHFListingExpired) {
		t.Fatalf("the answered listing was not evicted: %v", err)
	}
	svc.storage.mu.Lock()
	n := len(svc.storage.hfListings)
	svc.storage.mu.Unlock()
	if n != hfMaxCachedListings {
		t.Fatalf("cached listings = %d, want %d", n, hfMaxCachedListings)
	}
	if _, err := svc.RequestHFListing(ctx, f.owner, f.st.ID, HFListingRequest{Repo: "org/repo"}); !errors.Is(err, ErrStorageHFListingLimit) {
		t.Fatalf("listing with only pending ones cached = %v", err)
	}

	// No models directory: nothing to list into.
	g := newUploadFixture(t)
	g.caps(StorageCaps{BinariesDir: true, ListenPort: 7443, Listening: true})
	if _, err := g.e.svc.RequestHFListing(g.e.ctx, g.owner, g.st.ID, HFListingRequest{Repo: "org/repo"}); !errors.Is(err, ErrStorageDirNotConfigured) {
		t.Fatalf("listing without a models dir = %v", err)
	}
}

func TestHFListingExpires(t *testing.T) {
	f := newUploadFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	now := f.e.now
	svc.clock = func() time.Time { return now }

	pending := f.listing(t)
	ready := f.readyListing(t)
	now = now.Add(hfListingTTL - time.Second)
	if sec := f.doc(t); len(sec.HFLists) != 1 || sec.HFLists[0].RequestID != pending {
		t.Fatalf("lists before the TTL = %+v", sec.HFLists)
	}
	if _, err := svc.HFListing(ctx, f.owner, f.st.ID, ready); err != nil {
		t.Fatalf("ready listing before the TTL = %v", err)
	}
	// A ready listing lives a full TTL from its result; a pending request
	// expires a TTL after it was made and leaves the document.
	now = now.Add(time.Second)
	if sec := f.doc(t); len(sec.HFLists) != 0 {
		t.Fatalf("expired request still in the document: %+v", sec.HFLists)
	}
	if _, err := svc.HFListing(ctx, f.owner, f.st.ID, pending); !errors.Is(err, ErrStorageHFListingExpired) {
		t.Fatalf("expired pending listing = %v", err)
	}
	// A late result for an expired request is ignored.
	f.reportListing(t, AgentHFListResult{RequestID: pending, Commit: hfCommit})
	if _, err := svc.HFListing(ctx, f.owner, f.st.ID, pending); !errors.Is(err, ErrStorageHFListingExpired) {
		t.Fatalf("late result revived the listing: %v", err)
	}
	// The sweeper drops expired entries and pushes the documents that lost a
	// pending request.
	f.listing(t)
	now = now.Add(hfListingTTL)
	f.changed = nil
	svc.SweepStorageJobs(ctx, now, nil)
	if !reflect.DeepEqual(f.changed, []string{f.st.ID}) {
		t.Fatalf("pushes after the sweep = %v", f.changed)
	}
	svc.storage.mu.Lock()
	n := len(svc.storage.hfListings)
	svc.storage.mu.Unlock()
	if n != 0 {
		t.Fatalf("cached listings after the sweep = %d", n)
	}
	if _, err := svc.CreateHFImport(ctx, f.owner, f.st.ID, CreateHFImportRequest{RequestID: ready, Category: "chat", Name: "m", Paths: []string{"model.gguf"}}); !errors.Is(err, ErrStorageHFListingExpired) {
		t.Fatalf("import from an expired listing = %v", err)
	}
}

func TestCreateHFImportRequiresCachedListingAndKnownPaths(t *testing.T) {
	f := newUploadFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	rid := f.readyListing(t)
	pending := f.listing(t)
	failed := f.listing(t)
	f.reportListing(t, AgentHFListResult{RequestID: failed, ErrorCode: "hf.not_found"})

	imp := func(rid, category, name string, paths ...string) error {
		_, err := svc.CreateHFImport(ctx, f.owner, f.st.ID, CreateHFImportRequest{RequestID: rid, Category: category, Name: name, Paths: paths})
		return err
	}
	cases := []struct {
		name string
		err  error
		want error
	}{
		{"unknown listing", imp("hfl_nope", "chat", "m", "model.gguf"), ErrStorageHFListingExpired},
		{"pending listing", imp(pending, "chat", "m", "model.gguf"), ErrStorageHFListingNotReady},
		{"failed listing", imp(failed, "chat", "m", "model.gguf"), ErrStorageHFListingNotReady},
		{"no paths", imp(rid, "chat", "m"), ErrStorageHFImportInvalid},
		{"unlisted path", imp(rid, "chat", "m", "other.gguf"), ErrStorageHFImportInvalid},
		{"invalid rel_path", imp(rid, "chat", "m", ".gitattributes"), ErrStorageHFImportInvalid},
		{"duplicate path", imp(rid, "chat", "m", "model.gguf", "model.gguf"), ErrStorageHFImportInvalid},
		{"bad category", imp(rid, "llm", "m", "model.gguf"), ErrStorageHFImportInvalid},
		{"bad name", imp(rid, "chat", "../m", "model.gguf"), ErrStorageHFImportInvalid},
	}
	for _, c := range cases {
		if !errors.Is(c.err, c.want) {
			t.Fatalf("%s: %v, want %v", c.name, c.err, c.want)
		}
	}
	if _, err := svc.CreateHFImport(ctx, f.member, f.st.ID, CreateHFImportRequest{RequestID: rid, Category: "chat", Name: "m", Paths: []string{"model.gguf"}}); !errors.Is(err, ErrStorageManageForbidden) {
		t.Fatalf("viewer import = %v", err)
	}
	// A listing of another server is not this server's.
	svc.storage.mu.Lock()
	svc.storage.hfListings[rid].serverID = "srv_other"
	svc.storage.mu.Unlock()
	if err := imp(rid, "chat", "m", "model.gguf"); !errors.Is(err, ErrStorageHFListingExpired) {
		t.Fatalf("foreign listing = %v", err)
	}
	svc.storage.mu.Lock()
	svc.storage.hfListings[rid].serverID = f.st.ID
	svc.storage.mu.Unlock()

	// Space is checked like an upload's.
	f.disk(f.e.now, uint64(gib), storageDirModels)
	if err := imp(rid, "chat", "m", "model.gguf"); !errors.Is(err, ErrStorageSpaceInsufficient) {
		t.Fatalf("import without space = %v", err)
	}
	f.disk(f.e.now, uint64(100*gib), storageDirModels)

	f.changed = nil
	job := f.importModel(t, rid, "qwen3", "model.gguf", "cfg/config.json", "empty.txt")
	if job.Kind != routing.StorageJobHFImport || job.State != routing.StorageJobRunning || job.BytesTotal != 120 || job.SourceServerID != f.st.ID {
		t.Fatalf("import job = %+v", job)
	}
	if !strings.HasPrefix(job.ID, "sjb_") || !strings.HasPrefix(job.PackageID, "spk_") {
		t.Fatalf("ids = %s, %s", job.ID, job.PackageID)
	}
	pkg, err := f.e.routes.StoragePackage(ctx, job.PackageID)
	if err != nil {
		t.Fatal(err)
	}
	wantPkgFiles := []routing.StoragePackageFile{
		{RelPath: "cfg/config.json", Size: 20, HFPath: "cfg/config.json"},
		{RelPath: "empty.txt", Size: 0, HFPath: "empty.txt"},
		{RelPath: "model.gguf", Size: 100, HFPath: "model.gguf"},
	}
	if pkg.State != routing.StoragePackageIngesting || pkg.Source != routing.StorageSourceHuggingFace || pkg.HFRepo != "org/repo" ||
		pkg.HFRevision != hfCommit || pkg.Kind != routing.StorageKindModel || pkg.Version != "" || !reflect.DeepEqual(pkg.Files, wantPkgFiles) {
		t.Fatalf("package = %+v", pkg)
	}
	sec := f.doc(t)
	if len(sec.HFImports) != 1 {
		t.Fatalf("document imports = %+v", sec.HFImports)
	}
	entry := sec.HFImports[0]
	wantFiles := []AgentHFFileSpecDTO{
		{Path: "cfg/config.json", RelPath: "cfg/config.json", Size: 20, BlobID: hfBlob},
		{Path: "empty.txt", RelPath: "empty.txt", Size: 0, BlobID: hfBlob},
		{Path: "model.gguf", RelPath: "model.gguf", Size: 100, LFSSHA256: hexOf("a")},
	}
	if entry.JobID != job.ID || entry.Repo != "org/repo" || entry.Commit != hfCommit || !reflect.DeepEqual(entry.Files, wantFiles) ||
		entry.Package.Kind != routing.StorageKindModel || entry.Package.Version != "" || entry.Package.ID != job.PackageID || len(entry.Package.Files) != 3 {
		t.Fatalf("document import = %+v", entry)
	}
	if !slices.Contains(f.changed, f.st.ID) {
		t.Fatalf("no push after the import: %v", f.changed)
	}
	// The same model again is refused while it exists.
	if err := imp(rid, "chat", "qwen3", "model.gguf"); !errors.Is(err, routing.ErrStoragePackageExists) {
		t.Fatalf("second import of the same model = %v", err)
	}
}

func TestHFImportQueuedBeyondCap(t *testing.T) {
	f := newUploadFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	f.caps(StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 7443, Listening: true, MaxConcurrentTransfers: 2})
	rid := f.readyListing(t)
	f.tick()

	a, b := f.importModel(t, rid, "a"), f.importModel(t, rid, "b")
	c := f.importModel(t, rid, "c")
	if a.State != routing.StorageJobRunning || b.State != routing.StorageJobRunning || c.State != routing.StorageJobQueued {
		t.Fatalf("states = %s %s %s", a.State, b.State, c.State)
	}
	if c.StartedAt != nil {
		t.Fatalf("queued job has a start: %+v", c)
	}
	importIDs := func() []string {
		var ids []string
		for _, i := range f.doc(t).HFImports {
			ids = append(ids, i.JobID)
		}
		slices.Sort(ids)
		return ids
	}
	want := []string{a.ID, b.ID}
	slices.Sort(want)
	if got := importIDs(); !reflect.DeepEqual(got, want) {
		t.Fatalf("document imports = %v, want %v (a queued job is not in the document)", got, want)
	}

	// Uploads neither count nor queue.
	up, err := svc.CreateStorageUpload(ctx, f.owner, f.st.ID, modelUpload())
	if err != nil {
		t.Fatal(err)
	}
	if j := f.jobState(t, up.JobID); j.State != routing.StorageJobRunning {
		t.Fatalf("upload beside full imports = %+v", j)
	}
	if j := f.jobState(t, c.ID); j.State != routing.StorageJobQueued {
		t.Fatalf("an upload started a queued import: %+v", j)
	}
	// An upload outcome releases nothing while the imports are at the cap.
	if _, err := svc.RecordTransferReport(ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: up.JobID, Phase: transferPhaseFailed, ErrorCode: "upload.io_failed"}}}); err != nil {
		t.Fatal(err)
	}
	if j := f.jobState(t, c.ID); j.State != routing.StorageJobQueued {
		t.Fatalf("queued import after an upload outcome = %+v", j)
	}

	// One import outcome releases the queued one.
	f.changed = nil
	if _, err := svc.RecordTransferReport(ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: a.ID, Phase: transferPhaseFailed, ErrorCode: "hf.unavailable"}}}); err != nil {
		t.Fatal(err)
	}
	if j := f.jobState(t, c.ID); j.State != routing.StorageJobRunning || j.StartedAt == nil {
		t.Fatalf("queued import after an outcome = %+v", j)
	}
	want = []string{b.ID, c.ID}
	slices.Sort(want)
	if got := importIDs(); !reflect.DeepEqual(got, want) {
		t.Fatalf("document imports after the release = %v, want %v", got, want)
	}
	if !slices.Contains(f.changed, f.st.ID) {
		t.Fatalf("no push after the release: %v", f.changed)
	}

	// A cancel frees a slot too; a cancelled queued job never starts.
	d, e := f.importModel(t, rid, "d"), f.importModel(t, rid, "e")
	if d.State != routing.StorageJobQueued || e.State != routing.StorageJobQueued {
		t.Fatalf("states = %s %s", d.State, e.State)
	}
	if err := svc.CancelStorageJob(ctx, f.owner, d.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.CancelStorageJob(ctx, f.owner, b.ID); err != nil {
		t.Fatal(err)
	}
	if j := f.jobState(t, d.ID); j.State != routing.StorageJobCancelled {
		t.Fatalf("cancelled queued job = %+v", j)
	}
	if j := f.jobState(t, e.ID); j.State != routing.StorageJobRunning {
		t.Fatalf("queued import after a cancel = %+v", j)
	}
	if pkg, _ := f.e.routes.StoragePackage(ctx, d.PackageID); pkg.State != routing.StoragePackageFailed || pkg.Error != StorageErrJobCancelled {
		t.Fatalf("package of a cancelled queued import = %+v", pkg)
	}

	// The sweeper releases what an outcome could not (a cap raised later).
	g1, g2 := f.importModel(t, rid, "g1"), f.importModel(t, rid, "g2")
	if g1.State != routing.StorageJobQueued || g2.State != routing.StorageJobQueued {
		t.Fatalf("states = %s %s", g1.State, g2.State)
	}
	f.caps(StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 7443, Listening: true, MaxConcurrentTransfers: 3})
	svc.SweepStorageJobs(ctx, f.e.now, nil)
	if j1, j2 := f.jobState(t, g1.ID), f.jobState(t, g2.ID); j1.State != routing.StorageJobRunning || j2.State != routing.StorageJobQueued {
		t.Fatalf("after the sweep: oldest %s, newest %s", j1.State, j2.State)
	}
}

func TestHFImportDefaultCapAndConcurrentRelease(t *testing.T) {
	f := newUploadFixture(t) // capabilities without max_concurrent_transfers
	svc, ctx := f.e.svc, f.e.ctx
	rid := f.readyListing(t)
	f.tick()
	var jobs []StorageJobDTO
	for i := range 3 {
		jobs = append(jobs, f.importModel(t, rid, fmt.Sprintf("m%d", i)))
	}
	if jobs[0].State != routing.StorageJobRunning || jobs[1].State != routing.StorageJobRunning || jobs[2].State != routing.StorageJobQueued {
		t.Fatalf("default cap 2: %s %s %s", jobs[0].State, jobs[1].State, jobs[2].State)
	}

	// Queue three more at the default cap, then raise the cap by one: many
	// releases at once find room for exactly one start.
	for i := 3; i < 6; i++ {
		jobs = append(jobs, f.importModel(t, rid, fmt.Sprintf("m%d", i)))
	}
	for _, j := range jobs[2:] {
		if got := f.jobState(t, j.ID).State; got != routing.StorageJobQueued {
			t.Fatalf("%s before the cap change = %s, want queued", j.ID, got)
		}
	}
	f.caps(StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 7443, Listening: true, MaxConcurrentTransfers: 3})
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := svc.releaseQueuedStorageJobs(ctx, f.st.ID); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	running := 0
	for _, j := range jobs {
		if f.jobState(t, j.ID).State == routing.StorageJobRunning {
			running++
		}
	}
	if running != 3 {
		t.Fatalf("running imports after concurrent releases = %d, want 3", running)
	}
	if f.jobState(t, jobs[2].ID).State != routing.StorageJobRunning {
		t.Fatal("the oldest queued import was not the one started")
	}
}

func TestRecordHFImportOutcome(t *testing.T) {
	done := func(files ...AgentFileSpecDTO) *AgentTransferJobResult {
		return &AgentTransferJobResult{Files: files}
	}
	good := []AgentFileSpecDTO{
		{RelPath: "model.gguf", Size: 100, SHA256: hexOf("a")},
		{RelPath: "cfg/config.json", Size: 20, SHA256: hexOf("e")},
		{RelPath: "empty.txt", Size: 0, SHA256: hexOf("f")},
	}
	cases := []struct {
		name     string
		rep      AgentTransferJobReport
		wantJob  string
		wantCode string
		wantPkg  string
	}{
		{"done", AgentTransferJobReport{Phase: transferPhaseDone, Result: done(good...)}, routing.StorageJobDone, "", routing.StoragePackageReady},
		{"failed", AgentTransferJobReport{Phase: transferPhaseFailed, ErrorCode: "hf.hash_mismatch", ErrorMessage: "x"}, routing.StorageJobFailed, "hf.hash_mismatch", routing.StoragePackageFailed},
		{"failed without a code", AgentTransferJobReport{Phase: transferPhaseFailed}, routing.StorageJobFailed, storageErrJobFailed, routing.StoragePackageFailed},
		{"done without a result", AgentTransferJobReport{Phase: transferPhaseDone}, routing.StorageJobFailed, StorageErrHFResultMismatch, routing.StoragePackageDeleting},
		{"not the LFS hash", AgentTransferJobReport{Phase: transferPhaseDone, Result: done(
			AgentFileSpecDTO{RelPath: "model.gguf", Size: 100, SHA256: hexOf("b")}, good[1], good[2])}, routing.StorageJobFailed, StorageErrHFResultMismatch, routing.StoragePackageDeleting},
		{"a size changed", AgentTransferJobReport{Phase: transferPhaseDone, Result: done(
			good[0], AgentFileSpecDTO{RelPath: "cfg/config.json", Size: 21, SHA256: hexOf("e")}, good[2])}, routing.StorageJobFailed, StorageErrHFResultMismatch, routing.StoragePackageDeleting},
		{"a file missing", AgentTransferJobReport{Phase: transferPhaseDone, Result: done(good[0], good[1])}, routing.StorageJobFailed, StorageErrHFResultMismatch, routing.StoragePackageDeleting},
		{"an extra file", AgentTransferJobReport{Phase: transferPhaseDone, Result: done(
			good[0], good[1], AgentFileSpecDTO{RelPath: "other", Size: 0, SHA256: hexOf("f")})}, routing.StorageJobFailed, StorageErrHFResultMismatch, routing.StoragePackageDeleting},
		{"an uppercase hash", AgentTransferJobReport{Phase: transferPhaseDone, Result: done(
			good[0], AgentFileSpecDTO{RelPath: "cfg/config.json", Size: 20, SHA256: hexOf("E")}, good[2])}, routing.StorageJobFailed, StorageErrHFResultMismatch, routing.StoragePackageDeleting},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newUploadFixture(t)
			svc, ctx := f.e.svc, f.e.ctx
			job := f.importModel(t, f.readyListing(t), "qwen3", "model.gguf", "cfg/config.json", "empty.txt")
			c.rep.JobID = job.ID
			f.changed = nil
			if _, err := svc.RecordTransferReport(ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{c.rep}}); err != nil {
				t.Fatal(err)
			}
			j := f.jobState(t, job.ID)
			if j.State != c.wantJob || j.ErrorCode != c.wantCode {
				t.Fatalf("job = %+v", j)
			}
			pkg, _ := f.e.routes.StoragePackage(ctx, job.PackageID)
			if pkg.State != c.wantPkg || pkg.Error != c.wantCode {
				t.Fatalf("package = %+v", pkg)
			}
			if !slices.Contains(f.changed, f.st.ID) {
				t.Fatalf("no push: %v", f.changed)
			}
			switch c.wantPkg {
			case routing.StoragePackageReady:
				want := []routing.StoragePackageFile{
					{RelPath: "cfg/config.json", Size: 20, SHA256: hexOf("e"), HFPath: "cfg/config.json"},
					{RelPath: "empty.txt", Size: 0, SHA256: hexOf("f"), HFPath: "empty.txt"},
					{RelPath: "model.gguf", Size: 100, SHA256: hexOf("a"), HFPath: "model.gguf"},
				}
				if !reflect.DeepEqual(pkg.Files, want) || pkg.SizeBytes != 120 || pkg.HFRevision != hfCommit {
					t.Fatalf("ready package = %+v", pkg)
				}
			case routing.StoragePackageDeleting:
				// A rejected result: the installed files go back to the agent for removal.
				del := activeDeleteJob(t, f.e, job.PackageID)
				if snap, ok := parseStorageSnapshot(del); !ok || snap.PreviousState != routing.StoragePackageFailed {
					t.Fatalf("delete job = %+v", del)
				}
				// The agent repeats its report: no second delete.
				if _, err := svc.RecordTransferReport(ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{c.rep}}); err != nil {
					t.Fatal(err)
				}
				if got := activeDeleteJob(t, f.e, job.PackageID); got.ID != del.ID {
					t.Fatalf("a repeated report created delete %s", got.ID)
				}
			}
		})
	}

	t.Run("a failed removal restores failed and keeps the name taken", func(t *testing.T) {
		f := newUploadFixture(t)
		svc, ctx := f.e.svc, f.e.ctx
		rid := f.readyListing(t)
		job := f.importModel(t, rid, "qwen3")
		if _, err := svc.RecordTransferReport(ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: job.ID, Phase: transferPhaseDone}}}); err != nil {
			t.Fatal(err)
		}
		del := activeDeleteJob(t, f.e, job.PackageID)
		if _, err := svc.RecordTransferReport(ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: del.ID, Phase: transferPhaseFailed, ErrorCode: "delete.io_failed"}}}); err != nil {
			t.Fatal(err)
		}
		pkg, _ := f.e.routes.StoragePackage(ctx, job.PackageID)
		if pkg.State != routing.StoragePackageFailed || pkg.Error != StorageErrHFResultMismatch {
			t.Fatalf("package after a failed removal = %+v", pkg)
		}
		if _, err := svc.CreateHFImport(ctx, f.owner, f.st.ID, CreateHFImportRequest{RequestID: rid, Category: "chat", Name: "qwen3", Paths: []string{"model.gguf"}}); !errors.Is(err, routing.ErrStoragePackageExists) {
			t.Fatalf("replacing a rejected import with files on disk = %v", err)
		}
		again, err := svc.DeleteStoragePackage(ctx, f.owner, f.st.ID, job.PackageID)
		if err != nil || again.State != routing.StorageJobRunning || f.state(job.PackageID) != routing.StoragePackageDeleting {
			t.Fatalf("delete of a rejected import = %+v, %v", again, err)
		}
	})

	t.Run("a failed import is replaced by a new one", func(t *testing.T) {
		f := newUploadFixture(t)
		svc, ctx := f.e.svc, f.e.ctx
		rid := f.readyListing(t)
		job := f.importModel(t, rid, "qwen3")
		if _, err := svc.RecordTransferReport(ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: job.ID, Phase: transferPhaseFailed, ErrorCode: "hf.unauthorized"}}}); err != nil {
			t.Fatal(err)
		}
		again := f.importModel(t, rid, "qwen3")
		if again.PackageID == job.PackageID {
			t.Fatal("the failed package was not replaced")
		}
		if _, err := f.e.routes.StoragePackage(ctx, job.PackageID); !errors.Is(err, routing.ErrStoragePackageNotFound) {
			t.Fatalf("old package = %v", err)
		}
	})
}

// TestLateDoneAfterCancelRemovesFiles covers a late done: the agent finished an upload
// or import the gateway had already cancelled, so its files are on disk; one
// storage_delete per job sends them to the agent for removal.
func TestLateDoneAfterCancelRemovesFiles(t *testing.T) {
	kinds := map[string]func(f uploadFixture) (jobID, pkgID string, rep AgentTransferJobReport){
		routing.StorageJobUpload: func(f uploadFixture) (string, string, AgentTransferJobReport) {
			dto, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, modelUpload())
			if err != nil {
				f.e.t.Fatal(err)
			}
			return dto.JobID, dto.PackageID, AgentTransferJobReport{JobID: dto.JobID, Phase: transferPhaseDone, Result: &AgentTransferJobResult{
				Files: []AgentFileSpecDTO{{RelPath: "a.gguf", Size: 10, SHA256: hexOf("a")}},
			}}
		},
		routing.StorageJobHFImport: func(f uploadFixture) (string, string, AgentTransferJobReport) {
			job := f.importModel(f.e.t, f.readyListing(f.e.t), "qwen3")
			return job.ID, job.PackageID, AgentTransferJobReport{JobID: job.ID, Phase: transferPhaseDone, Result: &AgentTransferJobResult{
				Files: []AgentFileSpecDTO{{RelPath: "model.gguf", Size: 100, SHA256: hexOf("a")}},
			}}
		},
	}
	for kind, create := range kinds {
		t.Run(kind, func(t *testing.T) {
			f := newUploadFixture(t)
			svc, ctx := f.e.svc, f.e.ctx
			jobID, pkgID, rep := create(f)
			if err := svc.CancelStorageJob(ctx, f.owner, jobID); err != nil {
				t.Fatal(err)
			}
			report := func() {
				t.Helper()
				if _, err := svc.RecordTransferReport(ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{rep}}); err != nil {
					t.Fatal(err)
				}
			}
			// A foreign server's late done does nothing.
			if _, err := svc.RecordTransferReport(ctx, "srv_other", AgentTransferReport{Jobs: []AgentTransferJobReport{rep}}); err != nil {
				t.Fatal(err)
			}
			if _, err := f.e.routes.StorageJob(ctx, lateIngestDeleteJobID(jobID)); !errors.Is(err, routing.ErrStorageJobNotFound) {
				t.Fatalf("a foreign report created a delete: %v", err)
			}

			f.changed = nil
			report()
			del := activeDeleteJob(t, f.e, pkgID)
			if del.ID != lateIngestDeleteJobID(jobID) || !strings.HasPrefix(del.ID, "sjb_") || len(del.ID) != 36 || del.SourceServerID != f.st.ID {
				t.Fatalf("delete job = %+v", del)
			}
			if snap, ok := parseStorageSnapshot(del); !ok || snap.PreviousState != routing.StoragePackageFailed || snap.ID != pkgID {
				t.Fatalf("delete snapshot = %+v", snap)
			}
			pkg, _ := f.e.routes.StoragePackage(ctx, pkgID)
			if pkg.State != routing.StoragePackageDeleting || pkg.Error != StorageErrJobCancelledInstalled {
				t.Fatalf("package = %+v", pkg)
			}
			if j := f.jobState(t, jobID); j.State != routing.StorageJobCancelled {
				t.Fatalf("the cancelled job changed: %+v", j)
			}
			if !reflect.DeepEqual(f.changed, []string{f.st.ID}) {
				t.Fatalf("pushes = %v", f.changed)
			}
			sec := f.doc(t)
			if len(sec.Deletes) != 1 || sec.Deletes[0] != (AgentPackageDeleteDTO{JobID: del.ID, PackageID: pkgID}) {
				t.Fatalf("document deletes = %+v", sec.Deletes)
			}

			// Repeats create nothing more, also after the delete finished.
			report()
			activeDeleteJob(t, f.e, pkgID)
			if _, err := svc.RecordTransferReport(ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: del.ID, Phase: transferPhaseFailed, ErrorCode: "delete.io_failed"}}}); err != nil {
				t.Fatal(err)
			}
			report()
			if jobs, _ := f.e.routes.ActiveStorageJobs(ctx); len(jobs) != 0 {
				t.Fatalf("a repeat after the delete created %+v", jobs)
			}
			// The failed removal restores failed with the code that keeps the
			// package from being removed or replaced without the agent.
			pkg, _ = f.e.routes.StoragePackage(ctx, pkgID)
			if pkg.State != routing.StoragePackageFailed || pkg.Error != StorageErrJobCancelledInstalled {
				t.Fatalf("package after a failed removal = %+v", pkg)
			}
			again, err := svc.DeleteStoragePackage(ctx, f.owner, f.st.ID, pkgID)
			if err != nil || again.State != routing.StorageJobRunning {
				t.Fatalf("delete of a late-installed package = %+v, %v", again, err)
			}
		})
	}

	t.Run("package already removed", func(t *testing.T) {
		f := newUploadFixture(t)
		svc, ctx := f.e.svc, f.e.ctx
		jobID, pkgID, rep := kinds[routing.StorageJobUpload](f)
		if err := svc.CancelStorageJob(ctx, f.owner, jobID); err != nil {
			t.Fatal(err)
		}
		// failed job.cancelled has nothing on disk by the catalog: removed at once.
		if _, err := svc.DeleteStoragePackage(ctx, f.owner, f.st.ID, pkgID); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.RecordTransferReport(ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{rep}}); err != nil {
			t.Fatal(err)
		}
		del := activeDeleteJob(t, f.e, pkgID)
		if snap, ok := parseStorageSnapshot(del); !ok || snap.ID != pkgID || len(snap.Files) != 1 {
			t.Fatalf("delete snapshot from the job = %+v", snap)
		}
		if _, err := svc.RecordTransferReport(ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: del.ID, Phase: transferPhaseDone}}}); err != nil {
			t.Fatal(err)
		}
		if j := f.jobState(t, del.ID); j.State != routing.StorageJobDone {
			t.Fatalf("delete job = %+v", j)
		}
	})

	t.Run("a late failure changes nothing", func(t *testing.T) {
		f := newUploadFixture(t)
		svc, ctx := f.e.svc, f.e.ctx
		jobID, pkgID, _ := kinds[routing.StorageJobUpload](f)
		if err := svc.CancelStorageJob(ctx, f.owner, jobID); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.RecordTransferReport(ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: jobID, Phase: transferPhaseFailed, ErrorCode: "x"}}}); err != nil {
			t.Fatal(err)
		}
		if jobs, _ := f.e.routes.ActiveStorageJobs(ctx); len(jobs) != 0 || f.state(pkgID) != routing.StoragePackageFailed {
			t.Fatalf("jobs %+v, state %s", jobs, f.state(pkgID))
		}
	})
}

// TestOrphanedMismatchDeleteFailureRestoresFailed: a deleting package whose
// files were never catalogued and whose delete job is gone (an orphan)
// returns to failed with its error when the agent's delete fails, not to
// missing.
func TestOrphanedMismatchDeleteFailureRestoresFailed(t *testing.T) {
	for _, code := range []string{StorageErrUploadResultMismatch, StorageErrHFResultMismatch, StorageErrJobCancelledInstalled} {
		t.Run(code, func(t *testing.T) {
			f := newUploadFixture(t)
			svc, ctx := f.e.svc, f.e.ctx
			f.pkg("spk_o", routing.StoragePackageDeleting, fileOf("a.gguf", 10))
			if err := f.e.routes.SetStoragePackageState(ctx, "spk_o", routing.StoragePackageDeleting, code); err != nil {
				t.Fatal(err)
			}
			dto, err := svc.DeleteStoragePackage(ctx, f.owner, f.st.ID, "spk_o")
			if err != nil {
				t.Fatal(err)
			}
			job := f.jobState(t, dto.ID)
			if snap, ok := parseStorageSnapshot(job); !ok || snap.PreviousState != routing.StoragePackageFailed {
				t.Fatalf("snapshot = %+v", snap)
			}
			if err := svc.recordStorageDeleteOutcome(ctx, job, storageOutcome{State: routing.StorageJobFailed, ErrorCode: "x"}); err != nil {
				t.Fatal(err)
			}
			pkg, _ := f.e.routes.StoragePackage(ctx, "spk_o")
			if pkg.State != routing.StoragePackageFailed || pkg.Error != code {
				t.Fatalf("package = %+v", pkg)
			}
		})
	}
	// Any other orphan still restores against the inventory (missing without one).
	f := newUploadFixture(t)
	f.pkg("spk_p", routing.StoragePackageDeleting, fileOf("a.gguf", 10))
	dto, err := f.e.svc.DeleteStoragePackage(f.e.ctx, f.owner, f.st.ID, "spk_p")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.e.svc.recordStorageDeleteOutcome(f.e.ctx, f.jobState(t, dto.ID), storageOutcome{State: routing.StorageJobFailed}); err != nil {
		t.Fatal(err)
	}
	if got := f.state("spk_p"); got != routing.StoragePackageMissing {
		t.Fatalf("plain orphan after a failed delete = %s", got)
	}
}

// TestLateDoneAfterSweeperFailureRemovesFiles extends the late done to an ingest the
// sweeper failed while the agent was still working: a later done report
// sends the installed files to the agent for removal, once per job. A job
// the agent itself failed is not affected.
func TestLateDoneAfterSweeperFailureRemovesFiles(t *testing.T) {
	cases := []struct {
		kind, code string
		after      time.Duration
		create     func(f uploadFixture) (jobID, pkgID string, rep AgentTransferJobReport)
	}{
		{routing.StorageJobUpload, StorageErrUploadExpired, StorageUploadIdleTimeout, func(f uploadFixture) (string, string, AgentTransferJobReport) {
			dto, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, modelUpload())
			if err != nil {
				f.e.t.Fatal(err)
			}
			return dto.JobID, dto.PackageID, AgentTransferJobReport{JobID: dto.JobID, Phase: transferPhaseDone, Result: &AgentTransferJobResult{
				Files: []AgentFileSpecDTO{{RelPath: "a.gguf", Size: 10, SHA256: hexOf("a")}},
			}}
		}},
		{routing.StorageJobHFImport, StorageErrAgentSilent, StorageJobSilentTimeout, func(f uploadFixture) (string, string, AgentTransferJobReport) {
			job := f.importModel(f.e.t, f.readyListing(f.e.t), "qwen3")
			return job.ID, job.PackageID, AgentTransferJobReport{JobID: job.ID, Phase: transferPhaseDone, Result: &AgentTransferJobResult{
				Files: []AgentFileSpecDTO{{RelPath: "model.gguf", Size: 100, SHA256: hexOf("a")}},
			}}
		}},
	}
	for _, c := range cases {
		t.Run(c.kind, func(t *testing.T) {
			f := newUploadFixture(t)
			svc, ctx := f.e.svc, f.e.ctx
			svc.storage.processStart = f.e.now
			jobID, pkgID, rep := c.create(f)
			svc.SweepStorageJobs(ctx, f.e.now.Add(c.after+time.Second), nil)
			if j := f.jobState(t, jobID); j.State != routing.StorageJobFailed || j.ErrorCode != c.code {
				t.Fatalf("swept job = %+v", j)
			}
			if pkg, _ := f.e.routes.StoragePackage(ctx, pkgID); pkg.State != routing.StoragePackageFailed || pkg.Error != c.code {
				t.Fatalf("package of the swept job = %+v", pkg)
			}
			report := func() {
				t.Helper()
				if _, err := svc.RecordTransferReport(ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{rep}}); err != nil {
					t.Fatal(err)
				}
			}
			report()
			del := activeDeleteJob(t, f.e, pkgID)
			if del.ID != lateIngestDeleteJobID(jobID) {
				t.Fatalf("delete job id = %s, want %s", del.ID, lateIngestDeleteJobID(jobID))
			}
			if pkg, _ := f.e.routes.StoragePackage(ctx, pkgID); pkg.State != routing.StoragePackageDeleting || pkg.Error != StorageErrJobCancelledInstalled {
				t.Fatalf("package = %+v", pkg)
			}
			if j := f.jobState(t, jobID); j.State != routing.StorageJobFailed || j.ErrorCode != c.code {
				t.Fatalf("the swept job changed: %+v", j)
			}
			report()
			if got := activeDeleteJob(t, f.e, pkgID); got.ID != del.ID {
				t.Fatalf("a repeat created delete %s", got.ID)
			}
		})
	}

	t.Run("a job the agent failed", func(t *testing.T) {
		f := newUploadFixture(t)
		svc, ctx := f.e.svc, f.e.ctx
		job := f.importModel(t, f.readyListing(t), "qwen3")
		if _, err := svc.RecordTransferReport(ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: job.ID, Phase: transferPhaseFailed, ErrorCode: "hf.unavailable"}}}); err != nil {
			t.Fatal(err)
		}
		done := AgentTransferJobReport{JobID: job.ID, Phase: transferPhaseDone, Result: &AgentTransferJobResult{
			Files: []AgentFileSpecDTO{{RelPath: "model.gguf", Size: 100, SHA256: hexOf("a")}},
		}}
		if _, err := svc.RecordTransferReport(ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{done}}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.e.routes.StorageJob(ctx, lateIngestDeleteJobID(job.ID)); !errors.Is(err, routing.ErrStorageJobNotFound) {
			t.Fatalf("a done after the agent's own failure created a delete: %v", err)
		}
	})
}

// TestHFFileImportable: a listing marks each file with whether
// CreateHFImport accepts its path as a rel_path, and the import agrees.
func TestHFFileImportable(t *testing.T) {
	f := newUploadFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	paths := map[string]bool{
		"model.gguf":             true,
		"sub/dir/weights.bin":    true,
		".gitattributes":         false,
		"docs/.hidden":           false,
		"CON.txt":                false,
		"has space.txt":          false,
		"trailing.":              false,
		"a/b/c/d/e/f/g/h/i.bin":  false,
		strings.Repeat("x", 129): false,
	}
	var files []AgentHFFileSpecDTO
	for p := range paths {
		files = append(files, AgentHFFileSpecDTO{Path: p, Size: 1, BlobID: hfBlob})
	}
	rid := f.listing(t)
	f.reportListing(t, AgentHFListResult{RequestID: rid, Commit: hfCommit, Files: files})
	got, err := svc.HFListing(ctx, f.owner, f.st.ID, rid)
	if err != nil || len(got.Files) != len(paths) {
		t.Fatalf("listing = %+v, %v", got, err)
	}
	for i, file := range got.Files {
		if file.Importable != paths[file.Path] {
			t.Fatalf("%q importable = %v, want %v", file.Path, file.Importable, paths[file.Path])
		}
		_, err := svc.CreateHFImport(ctx, f.owner, f.st.ID, CreateHFImportRequest{RequestID: rid, Category: "chat", Name: fmt.Sprintf("m%d", i), Paths: []string{file.Path}})
		if file.Importable && err != nil {
			t.Fatalf("import of importable %q = %v", file.Path, err)
		}
		if !file.Importable && !errors.Is(err, ErrStorageHFImportInvalid) {
			t.Fatalf("import of unimportable %q = %v", file.Path, err)
		}
	}
}

// TestLateDoneRacingCancelOrSweep covers I1: the agent's done report was read
// while its job was running, but a cancel or the sweeper finished the job
// before the outcome took catalogMu. The agent will not report the job again
// once it has left the document, so the outcome itself must send the files
// back, once, whether or not the result check accepts the result.
func TestLateDoneRacingCancelOrSweep(t *testing.T) {
	type ingest struct {
		jobID, pkgID string
		good, bad    *AgentTransferJobResult
		timeout      time.Duration
		sweptCode    string
	}
	kinds := map[string]func(f uploadFixture) ingest{
		routing.StorageJobUpload: func(f uploadFixture) ingest {
			dto, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, modelUpload())
			if err != nil {
				f.e.t.Fatal(err)
			}
			return ingest{
				jobID: dto.JobID, pkgID: dto.PackageID,
				good:    &AgentTransferJobResult{Files: []AgentFileSpecDTO{{RelPath: "a.gguf", Size: 10, SHA256: hexOf("a")}}},
				bad:     &AgentTransferJobResult{Files: []AgentFileSpecDTO{{RelPath: "a.gguf", Size: 11, SHA256: hexOf("a")}}},
				timeout: StorageUploadIdleTimeout, sweptCode: StorageErrUploadExpired,
			}
		},
		routing.StorageJobHFImport: func(f uploadFixture) ingest {
			job := f.importModel(f.e.t, f.readyListing(f.e.t), "qwen3")
			return ingest{
				jobID: job.ID, pkgID: job.PackageID,
				good:    &AgentTransferJobResult{Files: []AgentFileSpecDTO{{RelPath: "model.gguf", Size: 100, SHA256: hexOf("a")}}},
				bad:     &AgentTransferJobResult{Files: []AgentFileSpecDTO{{RelPath: "model.gguf", Size: 100, SHA256: hexOf("b")}}},
				timeout: StorageJobSilentTimeout, sweptCode: StorageErrAgentSilent,
			}
		},
	}
	finishers := map[string]func(f uploadFixture, in ingest){
		"cancel": func(f uploadFixture, in ingest) {
			if err := f.e.svc.CancelStorageJob(f.e.ctx, f.owner, in.jobID); err != nil {
				f.e.t.Fatal(err)
			}
		},
		"sweep": func(f uploadFixture, in ingest) {
			f.e.svc.SweepStorageJobs(f.e.ctx, f.e.now.Add(in.timeout+time.Second), nil)
			if j, _ := f.e.routes.StorageJob(f.e.ctx, in.jobID); j.ErrorCode != in.sweptCode {
				f.e.t.Fatalf("swept job = %+v", j)
			}
		},
	}
	for kind, create := range kinds {
		for how, finish := range finishers {
			for _, verdict := range []string{"accepted", "rejected"} {
				t.Run(kind+"/"+how+"/"+verdict, func(t *testing.T) {
					f := newUploadFixture(t)
					svc, ctx := f.e.svc, f.e.ctx
					svc.storage.processStart = f.e.now
					in := create(f)
					stale := f.jobState(t, in.jobID) // RecordTransferReport's read
					if stale.State != routing.StorageJobRunning {
						t.Fatalf("job = %+v", stale)
					}
					finish(f, in)
					res := in.good
					if verdict == "rejected" {
						res = in.bad
					}
					f.changed = nil
					out := storageOutcome{State: routing.StorageJobDone, Result: res}
					if err := svc.dispatchStorageOutcome(ctx, stale, out); err != nil {
						t.Fatal(err)
					}
					del := activeDeleteJob(t, f.e, in.pkgID)
					if del.ID != lateIngestDeleteJobID(in.jobID) {
						t.Fatalf("delete id = %s, want the deterministic %s", del.ID, lateIngestDeleteJobID(in.jobID))
					}
					pkg, _ := f.e.routes.StoragePackage(ctx, in.pkgID)
					if pkg.State != routing.StoragePackageDeleting || pkg.Error != StorageErrJobCancelledInstalled {
						t.Fatalf("package = %+v", pkg)
					}
					if j := f.jobState(t, in.jobID); j.State == routing.StorageJobDone {
						t.Fatalf("the finished job was overwritten: %+v", j)
					}
					if !slices.Contains(f.changed, f.st.ID) {
						t.Fatalf("no push: %v", f.changed)
					}
					// The same outcome again, raced or through the late-report
					// path, creates nothing more.
					if err := svc.dispatchStorageOutcome(ctx, stale, out); err != nil {
						t.Fatal(err)
					}
					rep := AgentTransferJobReport{JobID: in.jobID, Phase: transferPhaseDone, Result: res}
					if _, err := svc.RecordTransferReport(ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{rep}}); err != nil {
						t.Fatal(err)
					}
					if got := activeDeleteJob(t, f.e, in.pkgID); got.ID != del.ID {
						t.Fatalf("a repeat created delete %s", got.ID)
					}
				})
			}
		}
	}

	t.Run("a raced failure changes nothing", func(t *testing.T) {
		f := newUploadFixture(t)
		svc, ctx := f.e.svc, f.e.ctx
		in := kinds[routing.StorageJobHFImport](f)
		stale := f.jobState(t, in.jobID)
		finishers["cancel"](f, in)
		if err := svc.dispatchStorageOutcome(ctx, stale, storageOutcome{State: routing.StorageJobFailed, ErrorCode: "hf.unavailable"}); err != nil {
			t.Fatal(err)
		}
		if jobs, _ := f.e.routes.ActiveStorageJobs(ctx); len(jobs) != 0 {
			t.Fatalf("a raced failure created %+v", jobs)
		}
		if pkg, _ := f.e.routes.StoragePackage(ctx, in.pkgID); pkg.State != routing.StoragePackageFailed || pkg.Error != StorageErrJobCancelled {
			t.Fatalf("package = %+v", pkg)
		}
	})
}

// TestLateIngestMarkRetried covers M2: when marking the package deleting
// fails after the late-done delete was created, a repeated done report retries the
// mark while the delete still runs.
func TestLateIngestMarkRetried(t *testing.T) {
	f := newUploadFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	dto, err := svc.CreateStorageUpload(ctx, f.owner, f.st.ID, modelUpload())
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.CancelStorageJob(ctx, f.owner, dto.JobID); err != nil {
		t.Fatal(err)
	}
	flaky := &flakyStore{Store: svc.routes}
	svc.routes = flaky
	rep := AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: dto.JobID, Phase: transferPhaseDone, Result: &AgentTransferJobResult{
		Files: []AgentFileSpecDTO{{RelPath: "a.gguf", Size: 10, SHA256: hexOf("a")}},
	}}}}
	flaky.failSetState = true
	if _, err := svc.RecordTransferReport(ctx, f.st.ID, rep); err == nil {
		t.Fatal("the failed mark was not reported")
	}
	flaky.failSetState = false
	del := activeDeleteJob(t, f.e, dto.PackageID)
	if pkg, _ := f.e.routes.StoragePackage(ctx, dto.PackageID); pkg.State != routing.StoragePackageFailed || pkg.Error != StorageErrJobCancelled {
		t.Fatalf("package after the failed mark = %+v", pkg)
	}
	if _, err := svc.RecordTransferReport(ctx, f.st.ID, rep); err != nil {
		t.Fatal(err)
	}
	if pkg, _ := f.e.routes.StoragePackage(ctx, dto.PackageID); pkg.State != routing.StoragePackageDeleting || pkg.Error != StorageErrJobCancelledInstalled {
		t.Fatalf("package after the retried mark = %+v", pkg)
	}
	if got := activeDeleteJob(t, f.e, dto.PackageID); got.ID != del.ID {
		t.Fatalf("the retry created delete %s", got.ID)
	}
	// Once the delete has failed and restored failed/job.cancelled_installed,
	// a repeat changes nothing.
	if _, err := svc.RecordTransferReport(ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: del.ID, Phase: transferPhaseFailed, ErrorCode: "x"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RecordTransferReport(ctx, f.st.ID, rep); err != nil {
		t.Fatal(err)
	}
	if pkg, _ := f.e.routes.StoragePackage(ctx, dto.PackageID); pkg.State != routing.StoragePackageFailed || pkg.Error != StorageErrJobCancelledInstalled {
		t.Fatalf("package after a failed delete and a repeat = %+v", pkg)
	}
}

// TestHFListingAnsweredBounds covers M4: one server keeps at most
// hfMaxAnsweredListingsPerServer answered listings (its own oldest leave, not
// another server's), and the answered listings of all servers stay within
// hfMaxCachedListingBytes.
func TestHFListingAnsweredBounds(t *testing.T) {
	f := newUploadFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	f.tick()
	svc.storage.mu.Lock()
	svc.storage.hfListings = map[string]*hfListing{"hfl_foreign": {
		requestID: "hfl_foreign", serverID: "srv_other", state: HFListingReady,
		createdAt: f.e.now.Add(-time.Hour), expiresAt: f.e.now.Add(time.Hour), bytes: 10,
	}}
	svc.storage.mu.Unlock()
	var rids []string
	for range hfMaxAnsweredListingsPerServer + 1 {
		rids = append(rids, f.readyListing(t))
	}
	if _, err := svc.HFListing(ctx, f.owner, f.st.ID, rids[0]); !errors.Is(err, ErrStorageHFListingExpired) {
		t.Fatalf("the server's oldest answered listing was kept: %v", err)
	}
	for _, rid := range rids[1:] {
		if _, err := svc.HFListing(ctx, f.owner, f.st.ID, rid); err != nil {
			t.Fatalf("listing %s = %v", rid, err)
		}
	}
	svc.storage.mu.Lock()
	_, foreign := svc.storage.hfListings["hfl_foreign"]
	svc.storage.mu.Unlock()
	if !foreign {
		t.Fatal("another server's listing was evicted by this server's churn")
	}

	// The byte budget: a big foreign listing leaves when a new result would
	// exceed it; the new result stays.
	svc.storage.mu.Lock()
	svc.storage.hfListings["hfl_foreign"].bytes = hfMaxCachedListingBytes
	svc.storage.mu.Unlock()
	rid := f.readyListing(t)
	if _, err := svc.HFListing(ctx, f.owner, f.st.ID, rid); err != nil {
		t.Fatalf("new listing = %v", err)
	}
	svc.storage.mu.Lock()
	_, foreign = svc.storage.hfListings["hfl_foreign"]
	total := 0
	for _, l := range svc.storage.hfListings {
		total += l.bytes
	}
	svc.storage.mu.Unlock()
	if foreign || total > hfMaxCachedListingBytes {
		t.Fatalf("foreign kept = %v, cached bytes = %d", foreign, total)
	}
	if got := hfListingBytes(hfFiles()); got <= 0 {
		t.Fatalf("listing bytes = %d", got)
	}
}

// TestHFImportSpaceCountsActiveImports covers M6: each import is checked
// against the free space minus what the server's queued and running imports
// will need.
func TestHFImportSpaceCountsActiveImports(t *testing.T) {
	f := newUploadFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	f.disk(f.e.now, uint64(12*gib), storageDirModels)
	rid := f.listing(t)
	f.reportListing(t, AgentHFListResult{RequestID: rid, Commit: hfCommit, Files: []AgentHFFileSpecDTO{{Path: "big.gguf", Size: 10 * gib, LFSSHA256: hexOf("a")}}})
	first := f.importModel(t, rid, "one", "big.gguf")
	_, err := svc.CreateHFImport(ctx, f.owner, f.st.ID, CreateHFImportRequest{RequestID: rid, Category: "chat", Name: "two", Paths: []string{"big.gguf"}})
	if !errors.Is(err, ErrStorageSpaceInsufficient) {
		t.Fatalf("second import against the same free bytes = %v", err)
	}
	if err := svc.CancelStorageJob(ctx, f.owner, first.ID); err != nil {
		t.Fatal(err)
	}
	f.importModel(t, rid, "two", "big.gguf")
}
