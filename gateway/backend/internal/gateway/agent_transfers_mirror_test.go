// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"op-ai-gateway/internal/portal"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestGatewayDeclaresStorageMirror(t *testing.T) {
	if storageMirrorFeature != "storage_mirror" {
		t.Fatalf("storageMirrorFeature = %q", storageMirrorFeature)
	}
	if !slices.Contains(gatewayAgentFeatures, "storage_mirror") || !slices.Contains(gatewayAgentFeatures, "storage_transfers") {
		t.Fatalf("gatewayAgentFeatures = %v", gatewayAgentFeatures)
	}
}

func TestPushGateIncludesMirrorClient(t *testing.T) {
	srv := NewTestServer()
	srv.Portal = &fakePortalTransfers{doc: portal.AgentTransferDocumentDTO{ETag: "etag-m", Mirror: &portal.AgentMirrorClientSectionDTO{ReadKey: "k", Sources: []portal.AgentMirrorRouteSourceDTO{}}}}
	conn := &agentStreamConn{out: make(chan []byte, agentStreamQueueCapacity)}
	srv.AgentStreams.add(transfersServerID, conn)

	srv.AgentFeatures.Set(transfersServerID, []string{"runtime_manager", portal.AgentFeatureMirrorServe})
	srv.PushTransferDocument(transfersServerID)
	if raw, ok := confirmNoFrameArrives(conn); ok {
		t.Fatalf("an agent without storage_role, storage_target or mirror_client got a push: %s", raw)
	}
	srv.AgentFeatures.Set(transfersServerID, []string{portal.AgentFeatureMirrorClient})
	srv.PushTransferDocument(transfersServerID)
	raw, ok := waitForFrame(conn)
	if !ok {
		t.Fatal("a mirror_client agent never received the push")
	}
	var f streamFrame
	if err := json.Unmarshal(raw, &f); err != nil || f.Type != "transfer_config" {
		t.Fatalf("frame = %s (%v)", raw, err)
	}
	var got portal.AgentTransferDocumentDTO
	if err := json.Unmarshal(f.Data, &got); err != nil || got.Mirror == nil || got.Mirror.ReadKey != "k" {
		t.Fatalf("pushed doc = %s (%v)", f.Data, err)
	}
}

// mirrorFlipPortal records the document pushes' derivations and the mirror
// dependents notifications.
type mirrorFlipPortal struct {
	portal.API
	notified []string
}

func (p *mirrorFlipPortal) AgentTransferDocument(context.Context, string) (portal.AgentTransferDocumentDTO, error) {
	return portal.AgentTransferDocumentDTO{ETag: "etag-f"}, nil
}

func (p *mirrorFlipPortal) NotifyMirrorDependents(_ context.Context, serverID string) {
	p.notified = append(p.notified, serverID)
}

// A flip of mirror_serve or mirror_client pushes the transfer document; one
// of mirror_serve (and the first known declaration) also publishes the AI
// servers routing to this server's mirror.
func TestFeatureFlipPushesDocument(t *testing.T) {
	ctx := context.Background()
	srv := NewTestServer()
	fp := &mirrorFlipPortal{API: srv.Portal}
	srv.Portal = fp
	conn := &agentStreamConn{out: make(chan []byte, agentStreamQueueCapacity)}
	srv.AgentStreams.add(transfersServerID, conn)
	sample := func(features string) {
		t.Helper()
		raw := `{"host":{"cpu_util_pct":1},"capabilities":{"features":` + features + `}}`
		req, body := ingestReq(t, raw)
		if err := srv.ingestTelemetrySample(ctx, transfersServerID, req, body); err != nil {
			t.Fatal(err)
		}
	}
	sample(`["storage_role"]`)
	if _, ok := waitForFrame(conn); !ok {
		t.Fatal("the first known declaration did not push")
	}
	if len(fp.notified) != 1 {
		t.Fatalf("first declaration notified %v, want once", fp.notified)
	}
	sample(`["storage_role"]`)
	if raw, ok := confirmNoFrameArrives(conn); ok || len(fp.notified) != 1 {
		t.Fatalf("an unchanged declaration pushed (%s) or notified %v", raw, fp.notified)
	}
	sample(`["storage_role","mirror_client"]`)
	if _, ok := waitForFrame(conn); !ok {
		t.Fatal("a mirror_client flip did not push")
	}
	if len(fp.notified) != 1 {
		t.Fatalf("a mirror_client flip notified dependents: %v", fp.notified)
	}
	sample(`["storage_role","mirror_client","mirror_serve"]`)
	if _, ok := waitForFrame(conn); !ok {
		t.Fatal("a mirror_serve flip did not push")
	}
	if len(fp.notified) != 2 || fp.notified[1] != transfersServerID {
		t.Fatalf("a mirror_serve flip notified %v", fp.notified)
	}
	// mirror_cache_list decides whether exact cache deletes and cache
	// lists travel (held back without it), so its flip pushes too.
	sample(`["storage_role","mirror_client","mirror_serve","mirror_cache_list"]`)
	if _, ok := waitForFrame(conn); !ok {
		t.Fatal("a mirror_cache_list flip did not push")
	}
	sample(`["storage_role","mirror_client","mirror_serve"]`)
	if _, ok := waitForFrame(conn); !ok {
		t.Fatal("a mirror_cache_list drop did not push")
	}
}

func TestValidMirrorCapsDropsPartsOnly(t *testing.T) {
	typ := func(name string, fields, presets int) string {
		var f, p []string
		for i := range fields {
			f = append(f, fmt.Sprintf(`{"name":"f%d","kind":"string","required":false}`, i))
		}
		for i := range presets {
			p = append(p, fmt.Sprintf(`{"name":"p%d","config":null,"redirect_hosts":null}`, i))
		}
		return `{"type":"` + name + `","adapter_version":1,"config_fields":[` + strings.Join(f, ",") + `],"target_fields":null,"presets":[` + strings.Join(p, ",") + `]}`
	}
	usage := func(n int) string {
		rows := make([]string, n)
		for i := range rows {
			rows[i] = `{"source":"a","entries":1,"bytes":2,"prefill_bytes":0}`
		}
		return strings.Join(rows, ",")
	}
	raw := `{"types":[` + typ("pypi", 2, 1) + `,` + typ("big", maxMirrorCapsTypeFields+1, 0) + `,` + typ("presets", 0, maxMirrorCapsTypePresets+1) + `,` +
		typ("", 0, 0) + `,` + typ("pypi", 0, 0) + `],"internet":true,"max_bytes":-5,"tools":{"uv":true},` +
		`"usage":[{"source":"a","entries":1,"bytes":2,"prefill_bytes":0},{"source":"","entries":1,"bytes":2,"prefill_bytes":0},{"source":"b","entries":-1,"bytes":2,"prefill_bytes":0}],"listening":true,"used_bytes":-3}`
	c, ok := validMirrorCaps(json.RawMessage(raw))
	if !ok {
		t.Fatal("a block with malformed parts was refused whole")
	}
	if len(c.Types) != 1 || c.Types[0].Type != "pypi" || len(c.Types[0].ConfigFields) != 2 || c.Types[0].TargetFields == nil ||
		c.Types[0].Presets[0].Config == nil || c.Types[0].Presets[0].RedirectHosts == nil {
		t.Fatalf("types = %+v, want the first pypi only, normalized", c.Types)
	}
	if !c.Internet || c.MaxBytes != 0 || c.UsedBytes != 0 || !c.Tools["uv"] || !c.Listening || len(c.Usage) != 1 || c.Usage[0].Source != "a" {
		t.Fatalf("block = %+v", c)
	}

	// Lists over their bounds go whole; the rest stays.
	many := make([]string, maxMirrorCapsTypes+1)
	for i := range many {
		many[i] = typ(fmt.Sprintf("t%d", i), 0, 0)
	}
	tools := make([]string, maxMirrorCapsTools+1)
	for i := range tools {
		tools[i] = fmt.Sprintf(`"t%d":true`, i)
	}
	raw = `{"types":[` + strings.Join(many, ",") + `],"internet":true,"max_bytes":7,"tools":{` + strings.Join(tools, ",") + `},"usage":[` + usage(maxMirrorCapsUsage+1) + `],"listening":false,"used_bytes":9}`
	c, ok = validMirrorCaps(json.RawMessage(raw))
	if !ok || len(c.Types) != 0 || len(c.Tools) != 0 || len(c.Usage) != 0 || c.Types == nil || c.Usage == nil || c.Tools == nil || c.MaxBytes != 7 || c.UsedBytes != 9 || !c.Internet {
		t.Fatalf("over-bound block = %+v ok=%v", c, ok)
	}
	c, ok = validMirrorCaps(json.RawMessage(`{"types":[],"usage":[` + usage(maxMirrorCapsUsage) + `]}`))
	if !ok || len(c.Usage) != maxMirrorCapsUsage {
		t.Fatalf("usage at its bound = %d rows", len(c.Usage))
	}
	// String and map bounds: a field out of bounds drops its type, a preset
	// or a tool key out of bounds only itself.
	long := strings.Repeat("x", maxMirrorFieldPatternLen+1)
	fieldTypes := []string{
		`{"type":"ok","adapter_version":1,"config_fields":[{"name":"f","kind":"pattern","required":true,"pattern":"^a$"}],"target_fields":[],"presets":[` +
			`{"name":"good","config":{"f":"a"},"redirect_hosts":["h.example.test"]},` +
			`{"name":"hosts","config":{},"redirect_hosts":[` + strings.TrimSuffix(strings.Repeat(`"h.example.test",`, maxMirrorPresetRedirectHosts+1), ",") + `]},` +
			`{"name":"value","config":{"f":"` + strings.Repeat("v", maxMirrorValueLen+1) + `"},"redirect_hosts":[]}]}`,
		`{"type":"pattern","adapter_version":1,"config_fields":[{"name":"f","kind":"pattern","required":true,"pattern":"` + long + `"}],"target_fields":[],"presets":[]}`,
		`{"type":"enum","adapter_version":1,"config_fields":[],"target_fields":[{"name":"f","kind":"enum","required":true,"enum":["` + strings.Repeat("e", maxMirrorTokenLen+1) + `"]}],"presets":[]}`,
		`{"type":"noname","adapter_version":1,"config_fields":[{"name":"","kind":"string","required":false}],"target_fields":[],"presets":[]}`,
	}
	raw = `{"types":[` + strings.Join(fieldTypes, ",") + `],"tools":{"uv":true,"` + strings.Repeat("k", maxMirrorNameLen+1) + `":true},"usage":[]}`
	c, ok = validMirrorCaps(json.RawMessage(raw))
	if !ok || len(c.Types) != 1 || c.Types[0].Type != "ok" || len(c.Types[0].Presets) != 1 || c.Types[0].Presets[0].Name != "good" {
		t.Fatalf("types = %+v ok=%v, want type ok with preset good only", c.Types, ok)
	}
	if len(c.Tools) != 1 || !c.Tools["uv"] {
		t.Fatalf("tools = %v, want uv only", c.Tools)
	}
	for name, bad := range map[string]string{"not an object": `"x"`, "wrong type": `{"types":"pypi"}`} {
		if _, ok := validMirrorCaps(json.RawMessage(bad)); ok {
			t.Fatalf("%s: accepted", name)
		}
	}
}

func TestValidMirrorClientCapsDropsPartsOnly(t *testing.T) {
	setups := `{"target":"native","binary":"/opt/agent","state":"current","port":7480,"system_tools":true,"containers":false},` +
		`{"target":"wsl:Ubuntu","binary":"/opt/agent\nrm -rf /","state":"current","port":7480,"system_tools":true,"containers":false},` +
		`{"target":"wsl:Long","binary":"/` + strings.Repeat("a", maxMirrorClientBinaryLen) + `","state":"current","port":7480,"system_tools":true,"containers":false}`
	files := make([]string, maxMirrorClientFiles+1)
	for i := range files {
		files[i] = `{"name":"pip.conf","state":"written"}`
	}
	raw := `{"port":70000,"listening":true,"container_access":true,"bridge_addr":"not-an-ip","key_held":true,` +
		`"sources":[{"name":"a","state":"ok","active_server_id":"s"}],` +
		`"config":[{"target":"native","state":"current","files":null},{"target":"wsl:X","state":"current","files":[` + strings.Join(files, ",") + `]}],` +
		`"setup":[` + setups + `]}`
	c, ok := validMirrorClientCaps(json.RawMessage(raw))
	if !ok {
		t.Fatal("a block with malformed parts was refused whole")
	}
	if c.Port != 0 || c.BridgeAddr != "" || !c.Listening || !c.ContainerAccess || !c.KeyHeld || len(c.Sources) != 1 {
		t.Fatalf("block = %+v", c)
	}
	if len(c.Config) != 1 || c.Config[0].Target != "native" || c.Config[0].Files == nil {
		t.Fatalf("config = %+v", c.Config)
	}
	if len(c.Setup) != 1 || c.Setup[0].Target != "native" {
		t.Fatalf("setup = %+v, want the native row only", c.Setup)
	}
	longName := strings.Repeat("s", maxMirrorNameLen+1)
	c, ok = validMirrorClientCaps(json.RawMessage(`{"port":7480,` +
		`"sources":[{"name":"a","state":"ok"},{"name":"` + longName + `","state":"ok"},{"name":"b","state":"` + strings.Repeat("z", maxMirrorTokenLen+1) + `"}],` +
		`"config":[{"target":"native","state":"current","files":[{"name":"` + strings.Repeat("f", maxMirrorTokenLen+1) + `","state":"written"}]},{"target":"wsl:A","state":"current","files":[]}],` +
		`"setup":[{"target":"native","binary":"relative/agent","state":"absent"},{"target":"wsl:B","binary":"-u root /bin/sh","state":"absent"},` +
		`{"target":"wsl:C","binary":"","state":"unknown"},{"target":"` + strings.Repeat("t", maxMirrorTargetLen+1) + `","binary":"/a","state":"absent"},` +
		`{"target":"wsl:D","binary":"/opt/a $(id) ` + "`x`" + ` it's/agent","state":"absent"}]}`))
	if !ok || len(c.Sources) != 1 || c.Sources[0].Name != "a" || len(c.Config) != 1 || c.Config[0].Target != "wsl:A" {
		t.Fatalf("string bounds: sources %+v config %+v ok=%v", c.Sources, c.Config, ok)
	}
	if len(c.Setup) != 2 || c.Setup[0].Target != "wsl:C" || c.Setup[1].Target != "wsl:D" {
		t.Fatalf("setup = %+v, want the empty binary and the absolute one (quoted by the portal) only", c.Setup)
	}
	c, ok = validMirrorClientCaps(json.RawMessage(`{"port":7480,"bridge_addr":"172.17.0.1","sources":null,"config":null,"setup":null}`))
	if !ok || c.Port != 7480 || c.BridgeAddr != "172.17.0.1" || c.Sources == nil || c.Config == nil || c.Setup == nil {
		t.Fatalf("plain block = %+v ok=%v", c, ok)
	}
	if _, ok := validMirrorClientCaps(json.RawMessage(`{"port":"7480"}`)); ok {
		t.Fatal("a wrongly typed block was accepted")
	}
}

// TestValidMirrorClientCapsContainerEnv: the container environment is kept
// when every entry is a NAME=value line inside the bounds, and dropped as a
// whole otherwise (the rest of the block stays).
func TestValidMirrorClientCapsContainerEnv(t *testing.T) {
	block := func(env string) string {
		return `{"port":7480,"bridge_addr":"172.17.0.1","container_env":` + env + `,"sources":[],"config":[],"setup":[]}`
	}
	good := `["PIP_INDEX_URL=http://172.17.0.1:7480/pypi/simple/","OP_MIRROR_CA_FILE=","UV_INDEX=pytorch=http://172.17.0.1:7480/pytorch/simple/"]`
	c, ok := validMirrorClientCaps(json.RawMessage(block(good)))
	if !ok || len(c.ContainerEnv) != 3 || c.ContainerEnv[2] != "UV_INDEX=pytorch=http://172.17.0.1:7480/pytorch/simple/" {
		t.Fatalf("good env = %q ok=%v", c.ContainerEnv, ok)
	}
	tooMany := make([]string, maxMirrorClientEnvEntries+1)
	for i := range tooMany {
		tooMany[i] = `"A=b"`
	}
	for what, env := range map[string]string{
		"no name":     `["=x"]`,
		"no equals":   `["PIP_INDEX_URL"]`,
		"lower name":  `["pip=x"]`,
		"newline":     `["A=b\nB=c"]`,
		"too long":    `["A=` + strings.Repeat("x", maxMirrorClientEnvEntryLen) + `"]`,
		"too many":    `[` + strings.Join(tooMany, ",") + `]`,
		"wrong typed": `"A=b"`,
	} {
		c, ok := validMirrorClientCaps(json.RawMessage(block(env)))
		if what == "wrong typed" {
			if ok {
				t.Errorf("%s: accepted", what)
			}
			continue
		}
		if !ok || c.ContainerEnv != nil || c.BridgeAddr != "172.17.0.1" {
			t.Errorf("%s: env = %q ok=%v, want it dropped alone", what, c.ContainerEnv, ok)
		}
	}
}

// The telemetry's mirror blocks reach the portal canonical and validated, in
// the same combined call as the storage and install blocks.
func TestIngestMirrorCapsReachPortal(t *testing.T) {
	ctx := context.Background()
	srv := NewTestServer()
	rec := &capsRecorder{API: srv.Portal}
	srv.Portal = rec
	raw := `{"host":{"cpu_util_pct":1},"mirror":{"types":null,"internet":false,"max_bytes":0,"tools":null,"usage":null,"listening":true},` +
		`"mirror_client":{"port":7480,"listening":true,"container_access":false,"bridge_addr":"","key_held":false,"sources":[],"config":[],"setup":[]}}`
	req, body := ingestReq(t, raw)
	if err := srv.ingestTelemetrySample(ctx, transfersServerID, req, body); err != nil {
		t.Fatal(err)
	}
	if len(rec.calls) != 1 || rec.calls[0][0] != nil || rec.calls[0][2] == nil || rec.calls[0][3] == nil {
		t.Fatalf("calls = %+v", rec.calls)
	}
	if got := *rec.calls[0][2]; got != `{"types":[],"internet":false,"max_bytes":0,"tools":{},"usage":[],"listening":true,"used_bytes":0,"space_exhausted":false}` {
		t.Fatalf("mirror block = %s", got)
	}
	caps, ok, err := srv.Routes.TransferCapabilities(ctx, transfersServerID)
	if err != nil || !ok || caps.MirrorClientJSON == "" || caps.MirrorJSON == "" {
		t.Fatalf("stored = %+v ok=%v err=%v", caps, ok, err)
	}
}

// A mirror part over its bounds is dropped on its own; the rest of the
// report still reaches the portal.
func TestTransferReportMirrorBounds(t *testing.T) {
	srv := NewTestServer()
	fake := &fakePortalTransfers{}
	srv.Portal = fake
	ctx := context.Background()
	report := func(m portal.AgentMirrorReport) *portal.AgentMirrorReport {
		t.Helper()
		raw, _ := json.Marshal(portal.AgentTransferReport{Jobs: []portal.AgentTransferJobReport{}, Mirror: &m})
		if err := srv.ingestTransferReport(ctx, transfersServerID, raw); err != nil {
			t.Fatalf("report: %v", err)
		}
		return fake.reports[len(fake.reports)-1].Mirror
	}
	paths := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = "p"
		}
		return out
	}
	atBounds := portal.AgentMirrorReport{
		Prefill: make([]portal.AgentMirrorPrefillResult, maxTransferReportMirrorPrefill),
		Fills:   make([]portal.AgentMirrorFillResult, maxTransferReportMirrorFills), CacheDeletes: make([]portal.AgentMirrorCacheDeleteResult, maxTransferReportMirrorDeletes),
	}
	// Paths are bounded by the frame only: the portal fails a run over its
	// path cap, so an over-cap run must reach it.
	atBounds.Prefill[0].Artifacts = []portal.AgentMirrorArtifacts{{Paths: paths(20001)}}
	atBounds.Prefill[1].Artifacts = make([]portal.AgentMirrorArtifacts, maxTransferReportMirrorArtifacts)
	atBounds.Prefill[1].Artifacts[0].Paths = paths(1)
	atBounds.Prefill[2].Entries = make([]portal.AgentMirrorPrefillEntryResult, maxTransferReportMirrorEntries)
	if got := report(atBounds); got == nil || len(got.Fills) != maxTransferReportMirrorFills {
		t.Fatalf("the mirror part at its bounds did not reach the portal: %+v", got)
	}
	over := map[string]func(m *portal.AgentMirrorReport){
		"prefill": func(m *portal.AgentMirrorReport) { m.Prefill = append(m.Prefill, portal.AgentMirrorPrefillResult{}) },
		"fills":   func(m *portal.AgentMirrorReport) { m.Fills = append(m.Fills, portal.AgentMirrorFillResult{}) },
		"deletes": func(m *portal.AgentMirrorReport) {
			m.CacheDeletes = append(m.CacheDeletes, portal.AgentMirrorCacheDeleteResult{})
		},
		"entries per run": func(m *portal.AgentMirrorReport) {
			m.Prefill[4].Entries = make([]portal.AgentMirrorPrefillEntryResult, maxTransferReportMirrorEntries+1)
		},
		"artifacts per run": func(m *portal.AgentMirrorReport) {
			m.Prefill[4].Artifacts = make([]portal.AgentMirrorArtifacts, maxTransferReportMirrorArtifacts+1)
		},
	}
	for name, grow := range over {
		m := atBounds
		m.Prefill = slices.Clone(atBounds.Prefill)
		grow(&m)
		if got := report(m); got != nil {
			t.Fatalf("%s over its bound: the mirror part reached the portal", name)
		}
	}
}

// An over-bound mirror part does not cost the report its job progress.
func TestOverBoundMirrorReportStillRecordsJobProgress(t *testing.T) {
	srv := NewTestServer()
	seedTransferJob(t, srv, "job_m", transfersServerID)
	raw, _ := json.Marshal(portal.AgentTransferReport{
		Jobs:   []portal.AgentTransferJobReport{{JobID: "job_m", Phase: "transferring", BytesDone: 5, BytesTotal: 10, RateBPS: 1}},
		Mirror: &portal.AgentMirrorReport{Fills: make([]portal.AgentMirrorFillResult, maxTransferReportMirrorFills+1)},
	})
	if err := srv.ingestTransferReport(context.Background(), transfersServerID, raw); err != nil {
		t.Fatalf("report with an over-bound mirror part: %v", err)
	}
	if p, ok := srv.storageProgress.Get("job_m"); !ok || p.BytesDone != 5 {
		t.Fatalf("progress = %+v ok=%v", p, ok)
	}
}

func TestDiskKindStorageMirrorAccepted(t *testing.T) {
	req, _ := ingestReq(t, `{"host":{"cpu_util_pct":1},"disks":[{"volume":"/data","dirs":["storage_mirror","storage_models"],"total_bytes":10,"free_bytes":4}]}`)
	s, err := telemetrySampleFromRequest(req, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Disks) != 1 || !reflect.DeepEqual(s.Disks[0].Dirs, []string{"storage_mirror", "storage_models"}) {
		t.Fatalf("disks = %+v", s.Disks)
	}
}

// TestValidMirrorClientSetupFlags: a setup row's flags are at most 8 tokens
// of 1..32 bytes of [a-z0-9-] (the portal turns them into command-line
// flags); a row breaking that is dropped.
func TestValidMirrorClientSetupFlags(t *testing.T) {
	row := func(flags []string) portal.MirrorSetupStatus {
		return portal.MirrorSetupStatus{Target: "native", Binary: "/opt/agent", State: "current", Flags: flags}
	}
	eight := []string{"hf", "no-pypi", "a", "b", "c", "d", "e", strings.Repeat("z", 32)}
	for _, flags := range [][]string{nil, {}, {"hf", "no-pypi"}, eight} {
		if !validMirrorClientSetup(row(flags)) {
			t.Errorf("flags %q refused", flags)
		}
	}
	for _, flags := range [][]string{
		append(slices.Clone(eight), "f"),
		{""},
		{strings.Repeat("z", 33)},
		{"HF"},
		{"hf x"},
		{"hf;id"},
		{"no_pypi"},
	} {
		if validMirrorClientSetup(row(flags)) {
			t.Errorf("flags %q accepted", flags)
		}
	}
	c, ok := validMirrorClientCaps(json.RawMessage(`{"port":7480,"sources":[],"config":[],"setup":[` +
		`{"target":"native","binary":"/opt/agent","state":"current","flags":["hf","no-pypi"]},` +
		`{"target":"wsl:A","binary":"/opt/agent","state":"current","flags":["hf --pypi x"]}]}`))
	if !ok || len(c.Setup) != 1 || c.Setup[0].Target != "native" || !slices.Equal(c.Setup[0].Flags, []string{"hf", "no-pypi"}) {
		t.Fatalf("setup = %+v ok=%v", c.Setup, ok)
	}
}

// Cache list results: two per report (the agent answers two lists at a time),
// 200 entries each, keys and the cursor at most 1024 bytes. A report over a
// bound loses its mirror part only; its jobs are still ingested.
func TestMirrorReportBoundsCacheLists(t *testing.T) {
	srv := NewTestServer()
	fake := &fakePortalTransfers{}
	srv.Portal = fake
	ctx := context.Background()
	report := func(m portal.AgentMirrorReport) (*portal.AgentMirrorReport, int) {
		t.Helper()
		raw, _ := json.Marshal(portal.AgentTransferReport{Jobs: []portal.AgentTransferJobReport{{JobID: "job_1", Phase: "running"}}, Mirror: &m})
		if err := srv.ingestTransferReport(ctx, transfersServerID, raw); err != nil {
			t.Fatalf("report: %v", err)
		}
		last := fake.reports[len(fake.reports)-1]
		return last.Mirror, len(last.Jobs)
	}
	list := func(entries int, key, next string) portal.AgentMirrorCacheListResult {
		res := portal.AgentMirrorCacheListResult{ID: "mcl_x", State: "done", Next: next, Entries: make([]portal.AgentMirrorCacheEntryDTO, entries)}
		for i := range res.Entries {
			res.Entries[i].Key = key
		}
		return res
	}
	key := strings.Repeat("k", maxTransferReportMirrorListKey)
	atBounds := portal.AgentMirrorReport{CacheLists: []portal.AgentMirrorCacheListResult{
		list(maxTransferReportMirrorListEntries, key, key), list(0, "", ""),
	}}
	if got, jobs := report(atBounds); got == nil || len(got.CacheLists) != 2 || jobs != 1 {
		t.Fatalf("the mirror part at its bounds did not reach the portal: %+v (jobs %d)", got, jobs)
	}
	// One list result over a bound fails alone (mirror.bad_response, so its
	// listing ends instead of waiting out its TTL); the other list result
	// and the prefill, fill and delete results still reach the portal.
	rest := func(lists ...portal.AgentMirrorCacheListResult) portal.AgentMirrorReport {
		return portal.AgentMirrorReport{
			Fills:        []portal.AgentMirrorFillResult{{RunID: "r", Source: "a", State: "done"}},
			CacheDeletes: []portal.AgentMirrorCacheDeleteResult{{ID: "d", State: "done"}},
			CacheLists:   lists,
		}
	}
	good := list(1, "k", "")
	good.ID = "mcl_ok"
	over := map[string]portal.AgentMirrorCacheListResult{
		"entries": list(maxTransferReportMirrorListEntries+1, "k", ""),
		"key":     list(1, key+"k", ""),
		"next":    list(1, "k", key+"k"),
	}
	for name, bad := range over {
		got, jobs := report(rest(good, bad))
		if jobs != 1 {
			t.Fatalf("%s over its bound: the jobs were dropped with it", name)
		}
		if got == nil || len(got.Fills) != 1 || len(got.CacheDeletes) != 1 || len(got.CacheLists) != 2 {
			t.Fatalf("%s over its bound: the rest of the mirror part was dropped: %+v", name, got)
		}
		if l := got.CacheLists[0]; l.ID != "mcl_ok" || l.State != "done" || len(l.Entries) != 1 {
			t.Fatalf("%s over its bound: the good list result changed: %+v", name, l)
		}
		if l := got.CacheLists[1]; l.ID != "mcl_x" || l.State != "failed" || l.Code != "mirror.bad_response" || len(l.Entries) != 0 || l.Next != "" {
			t.Fatalf("%s over its bound: the offending result = %+v, want failed mirror.bad_response", name, l)
		}
	}
	// Too many list results: the list results go, the rest stays.
	got, jobs := report(rest(list(0, "", ""), list(0, "", ""), list(0, "", "")))
	if jobs != 1 || got == nil || len(got.CacheLists) != 0 || len(got.Fills) != 1 || len(got.CacheDeletes) != 1 {
		t.Fatalf("too many list results: %+v (jobs %d)", got, jobs)
	}
}

// mirror_oci_ports decides whether the client section's route sources carry
// their port offsets and client config (portal mirrorClientRoutes), so a
// flip of it pushes the transfer document, both ways.
func TestOCIPortsFeatureFlipPushesDocument(t *testing.T) {
	ctx := context.Background()
	srv := NewTestServer()
	fp := &mirrorFlipPortal{API: srv.Portal}
	srv.Portal = fp
	conn := &agentStreamConn{out: make(chan []byte, agentStreamQueueCapacity)}
	srv.AgentStreams.add(transfersServerID, conn)
	sample := func(features string) {
		t.Helper()
		raw := `{"host":{"cpu_util_pct":1},"capabilities":{"features":` + features + `}}`
		req, body := ingestReq(t, raw)
		if err := srv.ingestTelemetrySample(ctx, transfersServerID, req, body); err != nil {
			t.Fatal(err)
		}
	}
	sample(`["mirror_client"]`)
	if _, ok := waitForFrame(conn); !ok {
		t.Fatal("the first known declaration did not push")
	}
	sample(`["mirror_client","mirror_oci_ports"]`)
	if _, ok := waitForFrame(conn); !ok {
		t.Fatal("a mirror_oci_ports flip did not push")
	}
	sample(`["mirror_client","mirror_oci_ports"]`)
	if raw, ok := confirmNoFrameArrives(conn); ok {
		t.Fatalf("an unchanged declaration pushed: %s", raw)
	}
	sample(`["mirror_client"]`)
	if _, ok := waitForFrame(conn); !ok {
		t.Fatal("a mirror_oci_ports drop did not push")
	}
	if portal.AgentFeatureMirrorOCIPorts != "mirror_oci_ports" {
		t.Fatalf("AgentFeatureMirrorOCIPorts = %q", portal.AgentFeatureMirrorOCIPorts)
	}
}

// The OCI base port and a source row's own port read as 0 outside
// 0..65535; a source row's code is kept only as a short token of
// [a-z0-9_.] (the agent sends mirror.port_unavailable).
func TestMirrorClientCapsOCIBounds(t *testing.T) {
	c, ok := validMirrorClientCaps(json.RawMessage(`{"port":7480,"oci_base_port":70000,"sources":[` +
		`{"name":"hub","state":"down","port":70001,"code":"x y"},` +
		`{"name":"ghcr","state":"ok","port":7581,"code":"mirror.port_unavailable"},` +
		`{"name":"quay","state":"ok","port":-1,"code":"` + strings.Repeat("a", maxMirrorTokenLen+1) + `"}],"config":[],"setup":[]}`))
	if !ok {
		t.Fatal("block refused")
	}
	if c.OCIBasePort != 0 {
		t.Fatalf("oci_base_port = %d, want 0", c.OCIBasePort)
	}
	want := []portal.MirrorSourceStatus{
		{Name: "hub", State: "down"},
		{Name: "ghcr", State: "ok", Port: 7581, Code: "mirror.port_unavailable"},
		{Name: "quay", State: "ok"},
	}
	if !reflect.DeepEqual(c.Sources, want) {
		t.Fatalf("sources = %+v, want %+v", c.Sources, want)
	}
	c, ok = validMirrorClientCaps(json.RawMessage(`{"port":7480,"oci_base_port":7580,"sources":[],"config":[],"setup":[]}`))
	if !ok || c.OCIBasePort != 7580 {
		t.Fatalf("oci_base_port in range = %d ok=%v", c.OCIBasePort, ok)
	}
}
