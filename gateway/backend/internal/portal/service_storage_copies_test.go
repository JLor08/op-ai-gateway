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
	"unicode/utf8"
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
	if err := f.e.routes.UpsertTransferCapabilities(f.e.ctx, id, nil, &s, nil, nil, f.e.now); err != nil {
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
	if j.State != routing.StorageJobRunning {
		t.Fatalf("a copy below both caps is released at creation, got %s", j.State)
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

	// The snapshot carries the binary's entries and unpacked size.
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
		if _, err := normalizeCopyTargets(CreateCopyJobsRequest{TargetServerIDs: []string{bad}}); !errors.Is(err, ErrStorageCopyInvalid) {
			t.Fatalf("%q = %v", bad, err)
		}
	}
	got, err := normalizeCopyTargets(CreateCopyJobsRequest{TargetServerIDs: []string{" srv_a ", "srv_a", "srv_b"}})
	if want := []CopyTargetRef{{ServerID: "srv_a", Target: "native"}, {ServerID: "srv_b", Target: "native"}}; err != nil || !reflect.DeepEqual(got, want) {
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

// wslFixture is a copy fixture whose AI target f.ai is a Windows agent with
// one WSL install root (wsl:Ubuntu-24.04, linux-x86_64) and the install
// features, plus a linux-x86_64 script package spk_s (and a legacy binary
// spk_l, a script-less linux binary spk_p).
type wslFixture struct {
	copyFixture
}

const wslTestTarget = "wsl:Ubuntu-24.04"

func newWSLFixture(t *testing.T) wslFixture {
	t.Helper()
	f := wslFixture{newCopyFixture(t)}
	f.e.svc.agentFeatures = fakeAgentFeatures{
		f.st.ID: {AgentFeatureStorageRole},
		f.ai.ID: {AgentFeatureStorageTarget, AgentFeatureInstalledBinaries, AgentFeatureInstallScripts, AgentFeatureInstallWSLTargets},
	}
	f.wslCaps(func(*InstallTarget) {})
	f.binary("spk_s", "s", `{"platform":"linux-x86_64","install_script":"install.sh","entrypoints":["bin/x"]}`, "linux-x86_64")
	f.binary("spk_l", "l", "", "")
	f.binary("spk_p", "p", `{"platform":"linux-x86_64","entrypoints":["bin/x"]}`, "linux-x86_64")
	return f
}

// wslCaps stores f.ai's install block: native windows-x86_64 with scripts
// allowed natively, and the WSL row (helper ok, scripts allowed, 100 GiB
// free) as edit leaves it.
func (f wslFixture) wslCaps(edit func(*InstallTarget)) {
	f.e.t.Helper()
	total, free := uint64(200*gib), uint64(100*gib)
	wsl := InstallTarget{Target: wslTestTarget, Platform: "linux-x86_64", Helper: "ok", LastStatus: "ok", AllowScripts: true, TotalBytes: &total, FreeBytes: &free}
	edit(&wsl)
	f.installCaps(f.ai.ID, InstallCaps{
		BinariesDir: true, ModelsDir: true, MaxConcurrentTransfers: 4, Platform: "windows-x86_64", AllowScripts: true,
		Targets: []InstallTarget{{Target: "native", Platform: "windows-x86_64"}, wsl},
	})
}

func (f wslFixture) binary(id, name, descriptor, platform string) {
	f.e.t.Helper()
	p := routing.StoragePackage{
		ID: id, ServerID: f.st.ID, Kind: routing.StorageKindBinary, Name: name, Version: "1", ArchiveFormat: routing.StorageArchiveTarGz,
		Source: routing.StorageSourceUpload, State: routing.StoragePackageReady, CreatedAt: f.e.now, UpdatedAt: f.e.now,
		EntriesJSON: `[{"path":"bin/x","size":1}]`, SizeBytes: 10, UnpackedBytes: 1, DescriptorJSON: descriptor, Platform: platform,
		Files: []routing.StoragePackageFile{fileOf("1.tar.gz", 10)},
	}
	if err := f.e.routes.CreateStoragePackage(f.e.ctx, p); err != nil {
		f.e.t.Fatal(err)
	}
}

// rows lists the copy-target rows of f.ai for pkgID by target.
func (f wslFixture) rows(pkgID string) map[string]CopyTargetDTO {
	f.e.t.Helper()
	got, err := f.e.svc.CopyTargets(f.e.ctx, f.owner, f.st.ID, pkgID)
	if err != nil {
		f.e.t.Fatal(err)
	}
	out := map[string]CopyTargetDTO{}
	for _, d := range got {
		if d.ServerID == f.ai.ID {
			if _, dup := out[d.Target]; dup {
				f.e.t.Fatalf("two rows for %s", d.Target)
			}
			out[d.Target] = d
		}
	}
	return out
}

func TestCopyTargetsPerTarget(t *testing.T) {
	f := newWSLFixture(t)
	rows := f.rows("spk_s")
	if len(rows) != 2 {
		t.Fatalf("rows = %+v", rows)
	}
	if d := rows["native"]; d.Eligible || d.Reason != CopyReasonPlatformMismatch || d.TargetLabel != "native" || d.Platform != "windows-x86_64" || d.PlatformWarning {
		t.Fatalf("native = %+v", d)
	}
	d := rows[wslTestTarget]
	if !d.Eligible || d.Reason != "" || d.TargetLabel != "Ubuntu-24.04" || d.Platform != "linux-x86_64" || d.Fits == nil || !*d.Fits || d.FreeBytes != 100*gib || d.DistroStopped {
		t.Fatalf("wsl = %+v", d)
	}

	f.wslCaps(func(w *InstallTarget) { w.AllowScripts = false })
	if d := f.rows("spk_s")[wslTestTarget]; d.Eligible || d.Reason != CopyReasonScriptsNotAllowed {
		t.Fatalf("scripts not allowed = %+v", d)
	}
	// A script-less package does not need the opt-in.
	if d := f.rows("spk_p")[wslTestTarget]; !d.Eligible {
		t.Fatalf("script-less = %+v", d)
	}

	// Stopped with a working helper at its last run: the copy may start the
	// distro; space unknown is accepted (the agent reserves at admission).
	f.wslCaps(func(w *InstallTarget) { w.Helper, w.TotalBytes, w.FreeBytes = "stopped", nil, nil })
	if d := f.rows("spk_s")[wslTestTarget]; !d.Eligible || d.Reason != "" || d.Fits != nil || d.RequiredBytes == 0 || !d.DistroStopped {
		t.Fatalf("stopped = %+v", d)
	}
	// The stopped marker also holds when another gate refuses the row (the
	// portal shows the reason then).
	f.wslCaps(func(w *InstallTarget) { w.Helper, w.AllowScripts = "stopped", false })
	if d := f.rows("spk_s")[wslTestTarget]; d.Eligible || d.Reason != CopyReasonScriptsNotAllowed || !d.DistroStopped {
		t.Fatalf("stopped, scripts off = %+v", d)
	}
	f.wslCaps(func(w *InstallTarget) { w.Helper, w.LastStatus = "stopped", "" })
	if d := f.rows("spk_s")[wslTestTarget]; d.Eligible || d.Reason != CopyReasonHelperUnavailable || d.DistroStopped {
		t.Fatalf("stopped without an ok last run = %+v", d)
	}
	for _, h := range []string{"missing", "version_mismatch", "unavailable"} {
		f.wslCaps(func(w *InstallTarget) { w.Helper = h })
		if d := f.rows("spk_s")[wslTestTarget]; d.Eligible || d.Reason != CopyReasonHelperUnavailable {
			t.Fatalf("helper %s = %+v", h, d)
		}
	}

	// WSL space reported and too small.
	f.wslCaps(func(w *InstallTarget) { small := uint64(1); w.FreeBytes = &small })
	if d := f.rows("spk_s")[wslTestTarget]; d.Eligible || d.Reason != CopyReasonSpaceInsufficient || d.Fits == nil || *d.Fits {
		t.Fatalf("wsl space = %+v", d)
	}

	// Gates by agent feature: a script package needs install_scripts, WSL
	// rows need install_wsl_targets.
	f.wslCaps(func(*InstallTarget) {})
	f.e.svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole}, f.ai.ID: {AgentFeatureStorageTarget, AgentFeatureInstallWSLTargets}}
	if d := f.rows("spk_s")[wslTestTarget]; d.Eligible || d.Reason != CopyReasonScriptsUnsupported {
		t.Fatalf("no install_scripts = %+v", d)
	}
	f.e.svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole}, f.ai.ID: {AgentFeatureStorageTarget, AgentFeatureInstallScripts}}
	if rows := f.rows("spk_p"); len(rows) != 1 || rows["native"].ServerID == "" {
		t.Fatalf("WSL rows of an agent without install_wsl_targets = %+v", rows)
	}

	// Native scripts follow the top-level allow_scripts.
	f.e.svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole}, f.ai.ID: {AgentFeatureStorageTarget, AgentFeatureInstallScripts}}
	f.installCaps(f.ai.ID, InstallCaps{BinariesDir: true, ModelsDir: true, MaxConcurrentTransfers: 2, Platform: "linux-x86_64"})
	if d := f.rows("spk_s")["native"]; d.Eligible || d.Reason != CopyReasonScriptsNotAllowed {
		t.Fatalf("native scripts off = %+v", d)
	}
	f.installCaps(f.ai.ID, InstallCaps{BinariesDir: true, ModelsDir: true, MaxConcurrentTransfers: 2, Platform: "linux-x86_64", AllowScripts: true})
	if d := f.rows("spk_s")["native"]; !d.Eligible || d.PlatformWarning {
		t.Fatalf("native scripts on = %+v", d)
	}
}

func TestLegacyPackageWarning(t *testing.T) {
	f := newWSLFixture(t)
	rows := f.rows("spk_l")
	if d := rows["native"]; !d.Eligible || !d.PlatformWarning || d.Platform != "windows-x86_64" {
		t.Fatalf("native = %+v", d)
	}
	if d := rows[wslTestTarget]; d.Eligible || d.Reason != CopyReasonPlatformMismatch || d.PlatformWarning {
		t.Fatalf("wsl = %+v", d)
	}
	// A model has no platform: offered everywhere, no warning.
	for target, d := range f.rows("spk_c") {
		if !d.Eligible || d.PlatformWarning {
			t.Fatalf("model %s = %+v", target, d)
		}
	}
	// Creating the legacy copy on the WSL row is refused the same way.
	res, err := f.e.svc.CreateCopyJobs(f.e.ctx, f.owner, f.st.ID, "spk_l", CreateCopyJobsRequest{Targets: []CopyTargetRef{{ServerID: f.ai.ID, Target: wslTestTarget}}})
	if err != nil || len(res) != 1 || res[0].ErrorCode != CopyReasonPlatformMismatch || res[0].Target != wslTestTarget {
		t.Fatalf("create = %+v, %v", res, err)
	}
}

func TestCreateCopyJobsTargets(t *testing.T) {
	f := newWSLFixture(t)
	ctx, svc := f.e.ctx, f.e.svc
	// The linux script package is a platform mismatch on the windows host, so
	// it goes into WSL; the model goes natively further down.
	res, err := svc.CreateCopyJobs(ctx, f.owner, f.st.ID, "spk_s", CreateCopyJobsRequest{Targets: []CopyTargetRef{{ServerID: f.ai.ID, Target: wslTestTarget}}})
	if err != nil || len(res) != 1 || res[0].Job == nil || res[0].Target != wslTestTarget || res[0].TargetServerID != f.ai.ID {
		t.Fatalf("create = %+v, %v", res, err)
	}
	stored, err := f.e.routes.StorageJob(ctx, res[0].Job.ID)
	if err != nil || stored.InstallTarget != wslTestTarget || res[0].Job.InstallTarget != wslTestTarget {
		t.Fatalf("stored = %+v, %v", stored, err)
	}
	doc, err := svc.AgentTransferDocument(ctx, f.ai.ID)
	if err != nil || doc.Target == nil || len(doc.Target.Copies) != 1 || doc.Target.Copies[0].Target != wslTestTarget {
		t.Fatalf("document = %+v, %v", doc, err)
	}
	// The same (server, target) again is already running; the model may go
	// natively at the same time.
	res, err = svc.CreateCopyJobs(ctx, f.owner, f.st.ID, "spk_s", CreateCopyJobsRequest{Targets: []CopyTargetRef{{ServerID: f.ai.ID, Target: wslTestTarget}}})
	if err != nil || res[0].ErrorCode != CopyReasonAlreadyRunning {
		t.Fatalf("again = %+v, %v", res, err)
	}

	// Legacy target_server_ids means native; a native copy omits target.
	res, err = svc.CreateCopyJobs(ctx, f.owner, f.st.ID, "spk_c", CreateCopyJobsRequest{TargetServerIDs: []string{f.ai.ID}})
	if err != nil || res[0].Job == nil || res[0].Target != "native" {
		t.Fatalf("legacy = %+v, %v", res, err)
	}
	if j, _ := f.e.routes.StorageJob(ctx, res[0].Job.ID); j.InstallTarget != "native" {
		t.Fatalf("legacy install target = %q", j.InstallTarget)
	}
	doc, _ = svc.AgentTransferDocument(ctx, f.ai.ID)
	for _, c := range doc.Target.Copies {
		if c.JobID == res[0].Job.ID && c.Target != "" {
			t.Fatalf("native entry target = %q", c.Target)
		}
	}
	raw, _ := json.Marshal(doc.Target.Copies)
	if strings.Count(string(raw), `"target"`) != 1 {
		t.Fatalf("only the WSL entry carries target: %s", raw)
	}

	// The installed check is per target: the model installed natively does
	// not block a WSL copy of it, but blocks the native one.
	pkg, _ := f.e.routes.StoragePackage(ctx, "spk_c")
	if err := f.e.routes.ReplaceInstalledPackages(ctx, f.ai.ID, []routing.InstalledPackage{{
		InstallJobID: "sjb_old", PackageID: pkg.ID, Kind: pkg.Kind, Category: pkg.Category, Name: pkg.Name, Version: pkg.Version,
		Digest: catalogPackageDigest(pkg.Files), Path: `C:\install\models\chat\n-spk_c`, Files: 1, Bytes: 10, InstalledAt: f.e.now,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := f.e.routes.FinishStorageJob(ctx, res[0].Job.ID, routing.StorageJobDone, f.e.now, "", "", ""); err != nil {
		t.Fatal(err)
	}
	rows := f.rows("spk_c")
	if rows["native"].Reason != CopyReasonAlreadyPresent || !rows[wslTestTarget].Eligible {
		t.Fatalf("installed per target = %+v", rows)
	}
	// ... and the other way round: installed in the distro, the WSL copy is
	// present (or collides) while the native one proceeds; another distro's
	// row judges neither.
	inWSL := routing.InstalledPackage{
		InstallJobID: "sjb_old", PackageID: pkg.ID, Kind: pkg.Kind, Category: pkg.Category, Name: pkg.Name, Version: pkg.Version,
		Digest: catalogPackageDigest(pkg.Files), Path: "/opt/op/models/chat/n-spk_c", Files: 1, Bytes: 10, InstalledAt: f.e.now,
		Target: wslTestTarget,
	}
	setRows := func(rows ...routing.InstalledPackage) {
		t.Helper()
		if err := f.e.routes.ReplaceInstalledPackages(ctx, f.ai.ID, rows); err != nil {
			t.Fatal(err)
		}
	}
	setRows(inWSL)
	if rows = f.rows("spk_c"); rows[wslTestTarget].Reason != CopyReasonAlreadyPresent || !rows["native"].Eligible {
		t.Fatalf("installed in WSL = %+v", rows)
	}
	collides := inWSL
	collides.Digest = strings.Repeat("0", 64)
	setRows(collides)
	if rows = f.rows("spk_c"); rows[wslTestTarget].Reason != CopyReasonCollision || !rows["native"].Eligible {
		t.Fatalf("collision in WSL = %+v", rows)
	}
	elsewhere := inWSL
	elsewhere.Target = "wsl:Debian"
	setRows(elsewhere)
	if rows = f.rows("spk_c"); !rows[wslTestTarget].Eligible || !rows["native"].Eligible {
		t.Fatalf("installed in another distro = %+v", rows)
	}
	setRows()

	// Request validation: both forms at once, a bad target, duplicates.
	for name, req := range map[string]CreateCopyJobsRequest{
		"both":       {Targets: []CopyTargetRef{{ServerID: f.ai.ID, Target: "native"}}, TargetServerIDs: []string{f.ai.ID}},
		"bad target": {Targets: []CopyTargetRef{{ServerID: f.ai.ID, Target: "wsl:-bad"}}},
		"no prefix":  {Targets: []CopyTargetRef{{ServerID: f.ai.ID, Target: "Ubuntu"}}},
		"empty":      {Targets: []CopyTargetRef{}},
	} {
		if _, err := svc.CreateCopyJobs(ctx, f.owner, f.st.ID, "spk_c", req); !errors.Is(err, ErrStorageCopyInvalid) {
			t.Fatalf("%s = %v", name, err)
		}
	}
	got, err := normalizeCopyTargets(CreateCopyJobsRequest{Targets: []CopyTargetRef{{ServerID: " srv_a ", Target: ""}, {ServerID: "srv_a", Target: "native"}, {ServerID: "srv_a", Target: wslTestTarget}}})
	if err != nil || !reflect.DeepEqual(got, []CopyTargetRef{{ServerID: "srv_a", Target: "native"}, {ServerID: "srv_a", Target: wslTestTarget}}) {
		t.Fatalf("normalize = %+v, %v", got, err)
	}

	// An unknown WSL target, and a WSL target of an agent without
	// install_wsl_targets, are not configured.
	res, _ = svc.CreateCopyJobs(ctx, f.owner, f.st.ID, "spk_p", CreateCopyJobsRequest{Targets: []CopyTargetRef{{ServerID: f.ai.ID, Target: "wsl:Debian"}}})
	if res[0].ErrorCode != CopyReasonTargetNotConfigured {
		t.Fatalf("unknown distro = %+v", res)
	}
	f.e.svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole}, f.ai.ID: {AgentFeatureStorageTarget, AgentFeatureInstallScripts}}
	res, _ = svc.CreateCopyJobs(ctx, f.owner, f.st.ID, "spk_p", CreateCopyJobsRequest{Targets: []CopyTargetRef{{ServerID: f.ai.ID, Target: wslTestTarget}}})
	if res[0].ErrorCode != CopyReasonTargetNotConfigured {
		t.Fatalf("no install_wsl_targets = %+v", res)
	}
	// The running WSL copy of an agent that stopped declaring the feature is
	// never handed out with its target: it leaves the document.
	doc, err = svc.AgentTransferDocument(ctx, f.ai.ID)
	if err != nil || doc.Target == nil {
		t.Fatalf("document = %+v, %v", doc, err)
	}
	for _, c := range doc.Target.Copies {
		if c.Target != "" {
			t.Fatalf("non-native entry for an agent without install_wsl_targets: %+v", c)
		}
	}
}

// wslScriptCopy queues the script package spk_s into f.ai's WSL distro and
// returns the job.
func wslScriptCopy(t *testing.T, f wslFixture) routing.StorageJob {
	t.Helper()
	res, err := f.e.svc.CreateCopyJobs(f.e.ctx, f.owner, f.st.ID, "spk_s", CreateCopyJobsRequest{Targets: []CopyTargetRef{{ServerID: f.ai.ID, Target: wslTestTarget}}})
	if err != nil || len(res) != 1 || res[0].Job == nil {
		t.Fatalf("create = %+v, %v", res, err)
	}
	job, err := f.e.routes.StorageJob(f.e.ctx, res[0].Job.ID)
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func TestScriptingCopySurvivesLostPath(t *testing.T) {
	sweep := func(f wslFixture, d time.Duration) {
		f.e.svc.SweepStorageJobs(f.e.ctx, f.e.now.Add(d), func(string) (time.Time, bool) { return f.e.now.Add(d), true })
	}
	scripting := func(t *testing.T, f wslFixture, job routing.StorageJob) {
		t.Helper()
		if _, err := f.e.svc.RecordTransferReport(f.e.ctx, f.ai.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: job.ID, Phase: "scripting", ScriptLog: "running\n"}}}); err != nil {
			t.Fatal(err)
		}
	}
	loseListener := func(f wslFixture) {
		f.caps(StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 7443, Listening: false})
	}
	entryOf := func(t *testing.T, f wslFixture, job routing.StorageJob) AgentCopyJobDTO {
		t.Helper()
		doc, err := f.e.svc.AgentTransferDocument(f.e.ctx, f.ai.ID)
		if err != nil || doc.AwaitsCopyDerivation || doc.Target == nil || len(doc.Target.Copies) != 1 || doc.Target.Copies[0].JobID != job.ID {
			t.Fatalf("target document = %+v, %v", doc, err)
		}
		return doc.Target.Copies[0]
	}
	grants := func(t *testing.T, f wslFixture) int {
		t.Helper()
		src, err := f.e.svc.AgentTransferDocument(f.e.ctx, f.st.ID)
		if err != nil || src.AwaitsCopyDerivation || src.Storage == nil {
			t.Fatalf("source document = %+v, %v", src, err)
		}
		return len(src.Storage.Grants)
	}

	t.Run("no earlier derivation", func(t *testing.T) {
		f := newWSLFixture(t)
		job := wslScriptCopy(t, f)
		scripting(t, f, job)
		// No path can be derived any more, and no earlier derivation exists in
		// this process.
		loseListener(f)
		sweep(f, time.Second)
		sweep(f, CopyDerivationGrace+time.Minute)
		if j, _ := f.e.routes.StorageJob(f.e.ctx, job.ID); j.State != routing.StorageJobRunning {
			t.Fatalf("scripting copy failed: %+v", j)
		}
		if e := entryOf(t, f, job); e.Source.Host != "" || e.Target != wslTestTarget {
			t.Fatalf("entry = %+v", e)
		}
		// The source needs no grant for a copy past its pull.
		if n := grants(t, f); n != 0 {
			t.Fatalf("source grants = %d", n)
		}
		// A copy still pulling is failed after the grace as before.
		if _, err := f.e.svc.RecordTransferReport(f.e.ctx, f.ai.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: job.ID, Phase: "transferring"}}}); err != nil {
			t.Fatal(err)
		}
		sweep(f, CopyDerivationGrace+2*time.Minute)
		sweep(f, 2*CopyDerivationGrace+3*time.Minute)
		if j, _ := f.e.routes.StorageJob(f.e.ctx, job.ID); j.State != routing.StorageJobFailed || j.ErrorCode != CopyErrNoNetworkPath {
			t.Fatalf("pulling copy = %+v", j)
		}
	})

	t.Run("earlier good derivation", func(t *testing.T) {
		f := newWSLFixture(t)
		job := wslScriptCopy(t, f)
		before := entryOf(t, f, job)
		if before.Source.Host == "" || grants(t, f) != 1 {
			t.Fatalf("healthy entry = %+v", before)
		}
		scripting(t, f, job)
		loseListener(f)
		sweep(f, time.Second)
		sweep(f, CopyDerivationGrace+time.Minute)
		if j, _ := f.e.routes.StorageJob(f.e.ctx, job.ID); j.State != routing.StorageJobRunning {
			t.Fatalf("scripting copy failed: %+v", j)
		}
		// Past the grace the last good derivation is still delivered, and the
		// source still serves its grant.
		if e := entryOf(t, f, job); e.Source != before.Source || e.Secret != before.Secret {
			t.Fatalf("entry = %+v, want the source of %+v", e, before)
		}
		if n := grants(t, f); n != 1 {
			t.Fatalf("source grants = %d", n)
		}
	})

	t.Run("source deleted", func(t *testing.T) {
		f := newWSLFixture(t)
		job := wslScriptCopy(t, f)
		pulling := copyJobOf(t, f.copyFixture, "spk_c", f.ai.ID)
		scripting(t, f, job)
		if err := f.e.routes.DeleteAIServer(f.e.ctx, f.st.ID); err != nil {
			t.Fatal(err)
		}
		sweep(f, time.Second)
		sweep(f, CopyDerivationGrace+time.Minute)
		if j, _ := f.e.routes.StorageJob(f.e.ctx, job.ID); j.State != routing.StorageJobRunning {
			t.Fatalf("scripting copy failed: %+v", j)
		}
		if j, _ := f.e.routes.StorageJob(f.e.ctx, pulling.ID); j.State != routing.StorageJobFailed || j.ErrorCode != StorageErrServerDeleted {
			t.Fatalf("pulling copy = %+v", j)
		}
		if e := entryOf(t, f, job); e.Source.Host != "" {
			t.Fatalf("entry = %+v", e)
		}
		// Its outcome is still recorded.
		if _, err := f.e.svc.RecordTransferReport(f.e.ctx, f.ai.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: job.ID, Phase: "failed", ErrorCode: "install.script_failed", ScriptLog: "boom\n"}}}); err != nil {
			t.Fatal(err)
		}
		if j, _ := f.e.routes.StorageJob(f.e.ctx, job.ID); j.State != routing.StorageJobFailed || j.ScriptLog != "boom\n" {
			t.Fatalf("outcome = %+v", j)
		}
	})
}

func TestScriptsWithdrawnAtDelivery(t *testing.T) {
	f := newWSLFixture(t)
	ctx, svc := f.e.ctx, f.e.svc
	scripted := wslScriptCopy(t, f)
	plain, err := svc.CreateCopyJobs(ctx, f.owner, f.st.ID, "spk_p", CreateCopyJobsRequest{Targets: []CopyTargetRef{{ServerID: f.ai.ID, Target: wslTestTarget}}})
	if err != nil || plain[0].Job == nil {
		t.Fatalf("create = %+v, %v", plain, err)
	}
	snap, ok := parseStorageSnapshot(scripted)
	if !ok || !snap.InstallScript {
		t.Fatalf("script snapshot = %+v", snap)
	}
	// The agent stops declaring install_scripts (a downgrade) after the job
	// was created: the script package is never handed to it.
	svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole}, f.ai.ID: {AgentFeatureStorageTarget, AgentFeatureInstalledBinaries, AgentFeatureInstallWSLTargets}}
	doc, err := svc.AgentTransferDocument(ctx, f.ai.ID)
	if err != nil || doc.Target == nil || len(doc.Target.Copies) != 1 || doc.Target.Copies[0].JobID != plain[0].Job.ID {
		t.Fatalf("document = %+v, %v", doc, err)
	}
	svc.SweepStorageJobs(ctx, f.e.now.Add(time.Second), func(string) (time.Time, bool) { return f.e.now.Add(time.Second), true })
	if j, _ := f.e.routes.StorageJob(ctx, scripted.ID); j.State != routing.StorageJobFailed || j.ErrorCode != CopyReasonScriptsUnsupported {
		t.Fatalf("script copy = %+v", j)
	}
	if j, _ := f.e.routes.StorageJob(ctx, plain[0].Job.ID); j.State != routing.StorageJobRunning {
		t.Fatalf("script-less copy = %+v", j)
	}
}

func TestCopyTargetsWithoutPlatform(t *testing.T) {
	f := newWSLFixture(t)
	// An agent before 0.29 reports no platform and no targets.
	f.installCaps(f.ai.ID, InstallCaps{BinariesDir: true, ModelsDir: true, MaxConcurrentTransfers: 2})
	f.e.svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole}, f.ai.ID: {AgentFeatureStorageTarget, AgentFeatureInstalledBinaries}}
	rows := f.rows("spk_p")
	if d := rows["native"]; len(rows) != 1 || !d.Eligible || !d.PlatformWarning || d.Platform != "" {
		t.Fatalf("script-less = %+v", rows)
	}
	if d := f.rows("spk_l")["native"]; !d.Eligible || !d.PlatformWarning {
		t.Fatalf("legacy = %+v", d)
	}
	if d := f.rows("spk_s")["native"]; d.Eligible || d.Reason != CopyReasonScriptsUnsupported {
		t.Fatalf("script package = %+v", d)
	}
	// An agent that runs scripts but reports no platform still gets no
	// script package.
	f.installCaps(f.ai.ID, InstallCaps{BinariesDir: true, ModelsDir: true, MaxConcurrentTransfers: 2, AllowScripts: true})
	f.e.svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole}, f.ai.ID: {AgentFeatureStorageTarget, AgentFeatureInstalledBinaries, AgentFeatureInstallScripts}}
	if d := f.rows("spk_s")["native"]; d.Eligible || d.Reason != CopyReasonPlatformMismatch {
		t.Fatalf("script package, no platform = %+v", d)
	}
	// A target that reports another platform refuses the script-less package.
	f.installCaps(f.ai.ID, InstallCaps{BinariesDir: true, ModelsDir: true, MaxConcurrentTransfers: 2, Platform: "windows-x86_64"})
	if d := f.rows("spk_p")["native"]; d.Eligible || d.Reason != CopyReasonPlatformMismatch || d.PlatformWarning {
		t.Fatalf("other platform = %+v", d)
	}
}

func TestUnparsableDescriptorIsNotCopied(t *testing.T) {
	f := newWSLFixture(t)
	f.binary("spk_x", "x", `{"platform":`, "linux-x86_64")
	if _, err := f.e.svc.CopyTargets(f.e.ctx, f.owner, f.st.ID, "spk_x"); !errors.Is(err, ErrStoragePackageNotReady) {
		t.Fatalf("copy targets = %v", err)
	}
	req := CreateCopyJobsRequest{Targets: []CopyTargetRef{{ServerID: f.ai.ID, Target: wslTestTarget}}}
	if _, err := f.e.svc.CreateCopyJobs(f.e.ctx, f.owner, f.st.ID, "spk_x", req); !errors.Is(err, ErrStoragePackageNotReady) {
		t.Fatalf("create = %v", err)
	}
	pkg, err := f.e.routes.StoragePackage(f.e.ctx, "spk_x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := copySnapshot(pkg); !errors.Is(err, ErrStoragePackageNotReady) {
		t.Fatalf("snapshot = %v", err)
	}
}

func TestScriptLogStoredAndGated(t *testing.T) {
	f := newWSLFixture(t)
	ctx, svc := f.e.ctx, f.e.svc
	job := copyJobOf(t, f.copyFixture, "spk_c", f.ai.ID)
	long := strings.Repeat("x", maxStorageScriptLogBytes) + "ta\x00il\xff"
	rep := AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: job.ID, Phase: "failed", ErrorCode: "install.script_failed", ScriptLog: long}}}
	if _, err := svc.RecordTransferReport(ctx, f.ai.ID, rep); err != nil {
		t.Fatal(err)
	}
	stored, _ := f.e.routes.StorageJob(ctx, job.ID)
	if stored.State != routing.StorageJobFailed || len(stored.ScriptLog) > maxStorageScriptLogBytes || !strings.HasSuffix(stored.ScriptLog, "tail\uFFFD") || !utf8.ValidString(stored.ScriptLog) || strings.ContainsRune(stored.ScriptLog, 0) {
		t.Fatalf("stored = %d bytes, suffix %q, state %s", len(stored.ScriptLog), stored.ScriptLog[max(0, len(stored.ScriptLog)-8):], stored.State)
	}
	// A manager of the target sees it.
	jobs, err := svc.ServerStorageJobs(ctx, f.aiCM, f.ai.ID, false, 0)
	if err != nil || len(jobs) != 1 || jobs[0].ScriptLog != stored.ScriptLog {
		t.Fatalf("manager jobs = %d, %v", len(jobs), err)
	}
	// The source's storage manager who cannot manage the target does not.
	jobs, err = svc.StorageJobs(ctx, f.stCM, f.st.ID, false, 0)
	if err != nil || len(jobs) != 1 || jobs[0].ScriptLog != "" {
		t.Fatalf("storage manager jobs = %+v, %v", jobs, err)
	}
	// An owner of both sees it in the source list too.
	jobs, err = svc.StorageJobs(ctx, f.owner, f.st.ID, false, 0)
	if err != nil || len(jobs) != 1 || jobs[0].ScriptLog == "" {
		t.Fatalf("owner jobs = %d, %v", len(jobs), err)
	}
}

func TestCopyDoneKeepsSnapshotDigest(t *testing.T) {
	f := newWSLFixture(t)
	ctx, svc := f.e.ctx, f.e.svc
	digest := strings.Repeat("b", 64)
	job := copyJobOf(t, f.copyFixture, "spk_c", f.ai.ID)
	res := copyDoneResult("/install/models/chat/n-spk_c")
	res.SnapshotDigest = digest
	if _, err := svc.RecordTransferReport(ctx, f.ai.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: job.ID, Phase: "done", ScriptLog: "ok\n", Result: res}}}); err != nil {
		t.Fatal(err)
	}
	stored, _ := f.e.routes.StorageJob(ctx, job.ID)
	if stored.State != routing.StorageJobDone || stored.SnapshotDigest != digest || stored.ScriptLog != "ok\n" || !strings.Contains(stored.ResultJSON, digest) {
		t.Fatalf("stored = %+v", stored)
	}
	// A malformed digest makes the result invalid.
	job = copyJobOf(t, f.copyFixture, "spk_c", f.ai.ID)
	res.SnapshotDigest = "nope"
	if _, err := svc.RecordTransferReport(ctx, f.ai.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: job.ID, Phase: "done", Result: res}}}); err != nil {
		t.Fatal(err)
	}
	if stored, _ = f.e.routes.StorageJob(ctx, job.ID); stored.State != routing.StorageJobFailed || stored.ErrorCode != CopyErrResultInvalid || stored.SnapshotDigest != "" {
		t.Fatalf("malformed digest = %+v", stored)
	}
}
