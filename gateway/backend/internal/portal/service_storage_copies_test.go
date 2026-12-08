// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/routing"
	"reflect"
	"strings"
	"testing"
	"time"
)

// copyFixture is an upload fixture (storage server f.st, plaintext loopback
// listener) plus a copy-ready AI target f.ai: storage_target declared, both
// install directories, a loopback LAN address and 100 GiB free.
type copyFixture struct {
	uploadFixture
}

func newCopyFixture(t *testing.T) copyFixture {
	t.Helper()
	f := copyFixture{newUploadFixture(t)}
	f.e.svc.agentFeatures = fakeAgentFeatures{
		f.st.ID: {AgentFeatureStorageRole}, f.ai.ID: {AgentFeatureStorageTarget}, f.both.ID: {AgentFeatureStorageTarget},
	}
	f.installCaps(f.ai.ID, InstallCaps{BinariesDir: true, ModelsDir: true, MaxConcurrentTransfers: 2})
	f.setLAN(f.ai.ID, "127.0.0.1")
	f.installDisk(f.ai.ID, f.e.now.Add(-time.Minute), uint64(100*gib), storageDirInstallBinaries, storageDirInstallModels)
	f.pkg("spk_c", routing.StoragePackageReady, fileOf("a.gguf", 10))
	return f
}

func (f copyFixture) installCaps(id string, c InstallCaps) {
	f.e.t.Helper()
	raw, _ := json.Marshal(c)
	s := string(raw)
	if err := f.e.routes.UpsertTransferCapabilities(f.e.ctx, id, nil, &s, f.e.now); err != nil {
		f.e.t.Fatal(err)
	}
}

func (f copyFixture) setLAN(id, addr string) {
	f.e.t.Helper()
	srv, err := f.e.routes.AIServerByID(f.e.ctx, id)
	if err != nil {
		f.e.t.Fatal(err)
	}
	srv.LANAddress, srv.LANSource = addr, routing.LANSourceManual
	if err := f.e.routes.UpdateAIServer(f.e.ctx, srv); err != nil {
		f.e.t.Fatal(err)
	}
}

func (f copyFixture) installDisk(id string, at time.Time, free uint64, dirs ...string) {
	f.e.t.Helper()
	if err := f.e.routes.InsertTelemetrySample(f.e.ctx, routing.TelemetrySample{
		ServerID: id, ReportedAt: at,
		Disks: []routing.DiskSample{{Volume: "/data", Dirs: dirs, TotalBytes: free * 2, FreeBytes: free}},
	}); err != nil {
		f.e.t.Fatal(err)
	}
}

func (f copyFixture) meshBoth() {
	f.e.t.Helper()
	for id, ip := range map[string]string{f.st.ID: "100.64.0.1", f.ai.ID: "100.64.0.2"} {
		srv, err := f.e.routes.AIServerByID(f.e.ctx, id)
		if err != nil {
			f.e.t.Fatal(err)
		}
		srv.NetbirdEnabled, srv.NetbirdGroupID = true, "grp_"+id
		if err := f.e.routes.UpdateAIServer(f.e.ctx, srv); err != nil {
			f.e.t.Fatal(err)
		}
		if err := f.e.routes.UpdateServerNetbirdState(f.e.ctx, id, srv.Domain, "peer_"+id, ip, true); err != nil {
			f.e.t.Fatal(err)
		}
	}
}

func (f copyFixture) target() routing.AIServer {
	f.e.t.Helper()
	srv, err := f.e.routes.AIServerByID(f.e.ctx, f.ai.ID)
	if err != nil {
		f.e.t.Fatal(err)
	}
	return srv
}

func TestCreateCopyJobsAuthorizationTriple(t *testing.T) {
	f := newCopyFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	req := CreateCopyJobsRequest{TargetServerIDs: []string{f.ai.ID}}

	// A manager of the AI server who sees the source only as a viewer.
	f.storageProvision(routing.ProvisionKindUser, "usr_ai")
	res, err := svc.CreateCopyJobs(ctx, f.aiCM, f.st.ID, "spk_c", req)
	if err != nil || len(res) != 1 || res[0].Job == nil || res[0].ErrorCode != "" {
		t.Fatalf("viewer+target manager = %+v, %v", res, err)
	}
	j := res[0].Job
	if j.InitiatedBy != "usr_ai" || j.Kind != routing.StorageJobCopy || j.SourceServerID != f.st.ID || j.TargetServerID != f.ai.ID || j.BytesTotal != 10 {
		t.Fatalf("job = %+v", j)
	}
	if j.State != routing.StorageJobQueued {
		t.Fatalf("copy jobs stay queued until Task 7 releases them, got %s", j.State)
	}
	stored, _ := f.e.routes.StorageJob(ctx, j.ID)
	if stored.SecretSealed == "" {
		t.Fatal("secret not sealed")
	}

	// A target the caller does not manage: no job.
	f.storageProvision(routing.ProvisionKindUser, "usr_member")
	res, err = svc.CreateCopyJobs(ctx, f.member, f.st.ID, "spk_c", req)
	if err != nil || len(res) != 1 || res[0].ErrorCode != "server.not_found" || res[0].Job != nil {
		t.Fatalf("unmanaged target = %+v, %v", res, err)
	}
	// A storage-only target is server.not_found even for the owner.
	res, err = svc.CreateCopyJobs(ctx, f.owner, f.st.ID, "spk_c", CreateCopyJobsRequest{TargetServerIDs: []string{f.outsider.ID, "srv_nope"}})
	if err != nil || len(res) != 2 || res[0].ErrorCode != "server.not_found" || res[1].ErrorCode != "server.not_found" {
		t.Fatalf("storage-only target = %+v, %v", res, err)
	}
	// Source invisible: whole call fails.
	if _, err := svc.CreateCopyJobs(ctx, f.stranger, f.st.ID, "spk_c", req); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("invisible source = %v", err)
	}
	jobs, _ := f.e.routes.StorageJobsByServer(ctx, f.ai.ID, false, 50)
	if len(jobs) != 1 {
		t.Fatalf("jobs on target = %d, want 1", len(jobs))
	}
}

func TestCreateCopyJobsRefusesNotReadyAndMissing(t *testing.T) {
	f := newCopyFixture(t)
	req := CreateCopyJobsRequest{TargetServerIDs: []string{f.ai.ID}}
	for _, st := range []string{routing.StoragePackageMissing, routing.StoragePackageIngesting, routing.StoragePackageFailed, routing.StoragePackageDeleting} {
		f.pkg("spk_"+st, st, fileOf("a.gguf", 10))
		if _, err := f.e.svc.CreateCopyJobs(f.e.ctx, f.owner, f.st.ID, "spk_"+st, req); !errors.Is(err, ErrStoragePackageNotReady) {
			t.Fatalf("%s: %v", st, err)
		}
		if _, err := f.e.svc.CopyTargets(f.e.ctx, f.owner, f.st.ID, "spk_"+st); !errors.Is(err, ErrStoragePackageNotReady) {
			t.Fatalf("%s targets: %v", st, err)
		}
	}
	if _, err := f.e.svc.CreateCopyJobs(f.e.ctx, f.owner, f.st.ID, "spk_none", req); !errors.Is(err, routing.ErrStoragePackageNotFound) {
		t.Fatalf("unknown package: %v", err)
	}
	if _, err := f.e.svc.CreateCopyJobs(f.e.ctx, f.owner, f.st.ID, "spk_c", CreateCopyJobsRequest{}); !errors.Is(err, ErrStorageCopyInvalid) {
		t.Fatalf("no targets: %v", err)
	}
}

func TestCreateCopyJobsSpaceCheck(t *testing.T) {
	f := newCopyFixture(t)
	// A 5 GiB binary: size 2 GiB + unpacked 3 GiB.
	bin := routing.StoragePackage{
		ID: "spk_bin", ServerID: f.st.ID, Kind: routing.StorageKindBinary, Name: "llama.cpp", Version: "b1", ArchiveFormat: routing.StorageArchiveZip,
		Source: routing.StorageSourceUpload, State: routing.StoragePackageReady, CreatedAt: f.e.now, UpdatedAt: f.e.now,
		EntriesJSON: `[{"p":"bin/x"}]`, SizeBytes: 2 * gib, UnpackedBytes: 3 * gib,
		Files: []routing.StoragePackageFile{fileOf("b1.zip", 2*gib)},
	}
	if err := f.e.routes.CreateStoragePackage(f.e.ctx, bin); err != nil {
		t.Fatal(err)
	}
	need := bin.SizeBytes + bin.UnpackedBytes
	required := need + storageSafetyMargin(need)
	req := CreateCopyJobsRequest{TargetServerIDs: []string{f.ai.ID}}
	n := 0
	run := func(free uint64) string {
		n++ // each sample is newer than the one before (fixed clock)
		f.installDisk(f.ai.ID, f.e.now.Add(-time.Duration(10-n)*time.Second), free, storageDirInstallBinaries)
		res, err := f.e.svc.CreateCopyJobs(f.e.ctx, f.owner, f.st.ID, "spk_bin", req)
		if err != nil {
			t.Fatal(err)
		}
		return res[0].ErrorCode
	}
	if c := run(uint64(required) - 1); c != CopyReasonSpaceInsufficient {
		t.Fatalf("1 byte short = %q", c)
	}
	if c := run(uint64(required)); c != "" {
		t.Fatalf("exact fit = %q", c)
	}

	// No sample listing the kind within 10 minutes.
	f.installCaps(f.both.ID, InstallCaps{BinariesDir: true, ModelsDir: true})
	f.setLAN(f.both.ID, "127.0.0.1")
	f.installDisk(f.both.ID, f.e.now.Add(-11*time.Minute), uint64(100*gib), storageDirInstallBinaries)
	res, err := f.e.svc.CreateCopyJobs(f.e.ctx, f.owner, f.st.ID, "spk_bin", CreateCopyJobsRequest{TargetServerIDs: []string{f.both.ID}})
	if err != nil || res[0].ErrorCode != CopyReasonSpaceUnknown {
		t.Fatalf("stale sample = %+v, %v", res, err)
	}

	// The snapshot carries the binary's entries and unpacked size (R34).
	jobs, _ := f.e.routes.StorageJobsByServer(f.e.ctx, f.ai.ID, false, 10)
	if len(jobs) != 1 {
		t.Fatalf("jobs = %d", len(jobs))
	}
	var snap StorageJobSnapshot
	if err := json.Unmarshal([]byte(jobs[0].PackageSnapshot), &snap); err != nil || snap.UnpackedBytes != 3*gib || string(snap.Entries) != `[{"p":"bin/x"}]` || snap.ID != "spk_bin" {
		t.Fatalf("snapshot = %+v, %v", snap, err)
	}
}

func TestCopyNetworkPathPrefersMesh(t *testing.T) {
	f := newCopyFixture(t)
	f.meshBoth()
	f.cert("st.example.test")
	f.caps(StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 7443, Listening: true, TLS: true})
	p, err := f.e.svc.copyNetworkPath(f.e.ctx, f.server(), f.target())
	if err != nil {
		t.Fatal(err)
	}
	want := copyPath{Host: "100.64.0.1", Port: 7443, TLS: true, ServerName: "st.example.test", RequesterAddrs: []string{"100.64.0.2"}, Mesh: true}
	if !reflect.DeepEqual(p, want) {
		t.Fatalf("path = %+v, want %+v", p, want)
	}
	// Plaintext is fine on the mesh.
	f.caps(StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 7443, Listening: true})
	if p, err = f.e.svc.copyNetworkPath(f.e.ctx, f.server(), f.target()); err != nil || !p.Mesh || p.TLS || p.ServerName != "" {
		t.Fatalf("plain mesh = %+v, %v", p, err)
	}
	// One side without a mesh address falls back to the loopback LAN.
	f.e.routes.ClearServerNetbirdIP(f.e.ctx, f.ai.ID)
	if p, err = f.e.svc.copyNetworkPath(f.e.ctx, f.server(), f.target()); err != nil || p.Mesh || p.Host != "127.0.0.1" {
		t.Fatalf("fallback = %+v, %v", p, err)
	}
}

func TestCopyNetworkPathLANNeedsTLS(t *testing.T) {
	f := newCopyFixture(t)
	ctx, svc := f.e.ctx, f.e.svc
	// Both loopback, plaintext: ok.
	p, err := svc.copyNetworkPath(ctx, f.server(), f.target())
	if err != nil || p.Mesh || p.TLS || p.Host != "127.0.0.1" || p.Port != 7443 || !reflect.DeepEqual(p.RequesterAddrs, []string{"127.0.0.1"}) {
		t.Fatalf("loopback = %+v, %v", p, err)
	}
	// LAN addresses without TLS: no path.
	f.lan("192.168.1.10")
	f.setLAN(f.ai.ID, "192.168.1.20")
	if _, err := svc.copyNetworkPath(ctx, f.server(), f.target()); !errors.Is(err, errCopyNoNetworkPath) {
		t.Fatalf("plain LAN = %v", err)
	}
	res, err := svc.CreateCopyJobs(ctx, f.owner, f.st.ID, "spk_c", CreateCopyJobsRequest{TargetServerIDs: []string{f.ai.ID}})
	if err != nil || res[0].ErrorCode != CopyReasonNoNetworkPath || res[0].Job != nil {
		t.Fatalf("create = %+v, %v", res, err)
	}
	// Loopback source but a LAN requester is not loopback-to-loopback.
	f.lan("127.0.0.1")
	if _, err := svc.copyNetworkPath(ctx, f.server(), f.target()); !errors.Is(err, errCopyNoNetworkPath) {
		t.Fatalf("mixed = %v", err)
	}
	// TLS on the LAN needs the certificate; with it the name is the cert domain.
	f.lan("192.168.1.10")
	f.caps(StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 7443, Listening: true, TLS: true})
	if _, err := svc.copyNetworkPath(ctx, f.server(), f.target()); !errors.Is(err, errCopyNoNetworkPath) {
		t.Fatalf("TLS without certificate = %v", err)
	}
	f.cert("st.example.test")
	p, err = svc.copyNetworkPath(ctx, f.server(), f.target())
	if err != nil || !p.TLS || p.ServerName != "st.example.test" || p.Host != "192.168.1.10" || p.Mesh {
		t.Fatalf("TLS LAN = %+v, %v", p, err)
	}
	// A listener that is not listening has no path at all.
	f.caps(StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 7443, TLS: true})
	if _, err := svc.copyNetworkPath(ctx, f.server(), f.target()); !errors.Is(err, errCopyNoNetworkPath) {
		t.Fatalf("not listening = %v", err)
	}
}

func TestCopyTargetsEligibility(t *testing.T) {
	f := newCopyFixture(t)
	ctx, svc := f.e.ctx, f.e.svc
	// srv_both: a second AI target that declares nothing usable.
	f.installCaps(f.both.ID, InstallCaps{ModelsDir: true})
	f.setLAN(f.both.ID, "127.0.0.1")
	got, err := svc.CopyTargets(ctx, f.owner, f.st.ID, "spk_c")
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]CopyTargetDTO{}
	for _, d := range got {
		by[d.ServerID] = d
	}
	if _, ok := by[f.st.ID]; ok {
		t.Fatal("a storage-only server is not a target")
	}
	if d := by[f.ai.ID]; !d.Eligible || d.Fits == nil || !*d.Fits || d.Reason != "" || d.RequiredBytes != 10+gib {
		t.Fatalf("ai = %+v", d)
	}
	if d := by[f.both.ID]; d.Eligible || d.Reason != CopyReasonSpaceUnknown {
		t.Fatalf("both = %+v", d)
	}
	// Not declared.
	f.e.svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole}, f.both.ID: {AgentFeatureStorageTarget}}
	got, _ = svc.CopyTargets(ctx, f.owner, f.st.ID, "spk_c")
	for _, d := range got {
		if d.ServerID == f.ai.ID && d.Reason != CopyReasonTargetNotConfigured {
			t.Fatalf("undeclared = %+v", d)
		}
	}
	// Binary on a models-only target.
	f.e.svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole}, f.ai.ID: {AgentFeatureStorageTarget}, f.both.ID: {AgentFeatureStorageTarget}}
	bin := routing.StoragePackage{
		ID: "spk_b2", ServerID: f.st.ID, Kind: routing.StorageKindBinary, Name: "x", Version: "1", ArchiveFormat: routing.StorageArchiveZip,
		Source: routing.StorageSourceUpload, State: routing.StoragePackageReady, CreatedAt: f.e.now, UpdatedAt: f.e.now, SizeBytes: 1,
		Files: []routing.StoragePackageFile{fileOf("1.zip", 1)},
	}
	if err := f.e.routes.CreateStoragePackage(ctx, bin); err != nil {
		t.Fatal(err)
	}
	got, _ = svc.CopyTargets(ctx, f.owner, f.st.ID, "spk_b2")
	for _, d := range got {
		if d.ServerID == f.both.ID && d.Reason != CopyReasonKindNotConfigured {
			t.Fatalf("kind = %+v", d)
		}
	}
	// A viewer who manages no AI server sees no targets; a stranger no source.
	if got, err = svc.CopyTargets(ctx, f.member, f.st.ID, "spk_c"); err != nil || len(got) != 0 {
		t.Fatalf("viewer = %+v, %v", got, err)
	}
	if _, err = svc.CopyTargets(ctx, f.stranger, f.st.ID, "spk_c"); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("stranger = %v", err)
	}
	// Insufficient space.
	f.installDisk(f.ai.ID, f.e.now, uint64(gib), storageDirInstallModels)
	got, _ = svc.CopyTargets(ctx, f.owner, f.st.ID, "spk_c")
	for _, d := range got {
		if d.ServerID == f.ai.ID && (d.Reason != CopyReasonSpaceInsufficient || d.Fits == nil || *d.Fits) {
			t.Fatalf("space = %+v", d)
		}
	}
}

func TestCreateCopyJobsDedupesRunning(t *testing.T) {
	f := newCopyFixture(t)
	ctx, svc := f.e.ctx, f.e.svc
	req := CreateCopyJobsRequest{TargetServerIDs: []string{f.ai.ID, f.ai.ID}}
	res, err := svc.CreateCopyJobs(ctx, f.owner, f.st.ID, "spk_c", req)
	if err != nil || len(res) != 1 || res[0].Job == nil {
		t.Fatalf("first = %+v, %v", res, err)
	}
	res, err = svc.CreateCopyJobs(ctx, f.owner, f.st.ID, "spk_c", req)
	if err != nil || len(res) != 1 || res[0].ErrorCode != CopyReasonAlreadyRunning || res[0].Job != nil {
		t.Fatalf("second = %+v, %v", res, err)
	}
	targets, _ := svc.CopyTargets(ctx, f.owner, f.st.ID, "spk_c")
	for _, d := range targets {
		if d.ServerID == f.ai.ID && d.Reason != CopyReasonAlreadyRunning {
			t.Fatalf("target = %+v", d)
		}
	}
	tooMany := make([]string, maxCopyTargets+1)
	for i := range tooMany {
		tooMany[i] = "srv_" + string(rune('a'+i%26)) + string(rune('a'+i/26))
	}
	if _, err := svc.CreateCopyJobs(ctx, f.owner, f.st.ID, "spk_c", CreateCopyJobsRequest{TargetServerIDs: tooMany}); !errors.Is(err, ErrStorageCopyInvalid) {
		t.Fatalf("33 targets = %v", err)
	}
}

// failNthJobStore fails the n-th CreateStorageJob.
type failNthJobStore struct {
	routing.Store
	n, seen int
}

func (s *failNthJobStore) CreateStorageJob(ctx context.Context, j routing.StorageJob) error {
	s.seen++
	if s.seen == s.n {
		return errors.New("boom")
	}
	return s.Store.CreateStorageJob(ctx, j)
}

func TestCreateCopyJobsKeepsPartialResultsOnStoreError(t *testing.T) {
	f := newCopyFixture(t)
	ctx, svc := f.e.ctx, f.e.svc
	f.installCaps(f.both.ID, InstallCaps{BinariesDir: true, ModelsDir: true})
	f.setLAN(f.both.ID, "127.0.0.1")
	f.installDisk(f.both.ID, f.e.now.Add(-time.Minute), uint64(100*gib), storageDirInstallModels)
	svc.routes = &failNthJobStore{Store: svc.routes, n: 2}
	res, err := svc.CreateCopyJobs(ctx, f.owner, f.st.ID, "spk_c", CreateCopyJobsRequest{TargetServerIDs: []string{f.ai.ID, f.both.ID}})
	if err != nil || len(res) != 2 {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if res[0].Job == nil || res[0].ErrorCode != "" || res[1].Job != nil || res[1].ErrorCode != CopyResultFailed {
		t.Fatalf("results = %+v", res)
	}
	jobs, _ := f.e.routes.StorageJobsByServer(ctx, f.ai.ID, false, 10)
	if len(jobs) != 1 {
		t.Fatalf("jobs = %d", len(jobs))
	}
}

func TestCreateCopyJobsRefusesBinaryWithoutManifest(t *testing.T) {
	f := newCopyFixture(t)
	bin := routing.StoragePackage{
		ID: "spk_bad", ServerID: f.st.ID, Kind: routing.StorageKindBinary, Name: "x", Version: "1", ArchiveFormat: routing.StorageArchiveZip,
		Source: routing.StorageSourceUpload, State: routing.StoragePackageReady, CreatedAt: f.e.now, UpdatedAt: f.e.now, SizeBytes: 1,
		EntriesJSON: `{not json`, Files: []routing.StoragePackageFile{fileOf("1.zip", 1)},
	}
	if err := f.e.routes.CreateStoragePackage(f.e.ctx, bin); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.svc.CreateCopyJobs(f.e.ctx, f.owner, f.st.ID, "spk_bad", CreateCopyJobsRequest{TargetServerIDs: []string{f.ai.ID}}); !errors.Is(err, ErrStoragePackageNotReady) {
		t.Fatalf("create = %v", err)
	}
	if _, err := f.e.svc.CopyTargets(f.e.ctx, f.owner, f.st.ID, "spk_bad"); !errors.Is(err, ErrStoragePackageNotReady) {
		t.Fatalf("targets = %v", err)
	}
	if _, err := copySnapshot(bin); !errors.Is(err, ErrStoragePackageNotReady) {
		t.Fatalf("snapshot = %v", err)
	}
	if jobs, _ := f.e.routes.StorageJobsByServer(f.e.ctx, f.ai.ID, false, 10); len(jobs) != 0 {
		t.Fatalf("jobs = %d", len(jobs))
	}
}

func TestNormalizeCopyTargetsValidatesIDs(t *testing.T) {
	for _, bad := range []string{"", "  ", strings.Repeat("a", 129), "../x", "a b", "a/b"} {
		if _, err := normalizeCopyTargets([]string{bad}); !errors.Is(err, ErrStorageCopyInvalid) {
			t.Fatalf("%q = %v", bad, err)
		}
	}
	if got, err := normalizeCopyTargets([]string{" srv_a ", "srv_a", "srv_b"}); err != nil || !reflect.DeepEqual(got, []string{"srv_a", "srv_b"}) {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestCreateCopyJobsTargetViewableButNotManageable(t *testing.T) {
	f := newCopyFixture(t)
	// stCM manages storage servers only: it sees the source, and the AI
	// server is not one it manages.
	res, err := f.e.svc.CreateCopyJobs(f.e.ctx, f.stCM, f.st.ID, "spk_c", CreateCopyJobsRequest{TargetServerIDs: []string{f.ai.ID}})
	if err != nil || len(res) != 1 || res[0].ErrorCode != "server.not_found" || res[0].Job != nil {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if jobs, _ := f.e.routes.StorageJobsByServer(f.e.ctx, f.ai.ID, false, 10); len(jobs) != 0 {
		t.Fatalf("jobs = %d", len(jobs))
	}
}
