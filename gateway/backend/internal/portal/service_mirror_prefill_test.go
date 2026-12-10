// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"testing"
	"time"
)

// prefillFixture is a mirror document fixture whose storage servers all
// report a mirror block (internet on, uv usable), with a clock that moves a
// second per read so runs and deletes order by creation.
type prefillFixture struct {
	*mirrorDocFixture
	tick time.Time
}

func newPrefillFixture(t *testing.T) *prefillFixture {
	t.Helper()
	m := &prefillFixture{mirrorDocFixture: newMirrorDocFixture(t), tick: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)}
	m.svc.clock = func() time.Time {
		m.tick = m.tick.Add(time.Second)
		return m.tick
	}
	for _, id := range []string{m.st.ID, m.both.ID, m.st2.ID} {
		m.caps(id, true, true)
	}
	return m
}

// caps sets a server's in-memory mirror block, as a capability report does.
func (m *prefillFixture) caps(serverID string, internet, uv bool) {
	m.svc.noteMirrorCaps(serverID, &MirrorCaps{
		Types: []MirrorTypeDTO{mirrorPypiType(1)}, Internet: internet, Tools: map[string]bool{"uv": uv}, Usage: []MirrorSourceUsage{},
	}, nil)
}

func (m *prefillFixture) prefillProfile(t *testing.T, name string, specs []string, sources ...MirrorProfileSourceRequest) MirrorProfileDTO {
	t.Helper()
	dto, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{Name: name, Target: pypiTarget(), Sources: sources, Prefill: pypiEntries(specs...)})
	if err != nil {
		t.Fatalf("create profile %s: %v", name, err)
	}
	return dto
}

func pypiEntries(specs ...string) []MirrorPrefillEntryDTO {
	out := []MirrorPrefillEntryDTO{}
	for _, s := range specs {
		out = append(out, MirrorPrefillEntryDTO{Type: "pypi", Spec: s})
	}
	return out
}

func (m *prefillFixture) setPrefill(t *testing.T, prof MirrorProfileDTO, specs ...string) {
	t.Helper()
	srcs := []MirrorProfileSourceRequest{}
	for _, ps := range prof.Sources {
		srcs = append(srcs, MirrorProfileSourceRequest{SourceID: ps.SourceID, Primary: ps.Primary})
	}
	if _, err := m.svc.UpdateMirrorProfile(m.e.ctx, m.system, prof.ID, MirrorProfileRequest{Name: prof.Name, Target: prof.Target, Sources: srcs, Prefill: pypiEntries(specs...)}); err != nil {
		t.Fatalf("update profile %s: %v", prof.Name, err)
	}
}

func (m *prefillFixture) start(t *testing.T, profileID string) MirrorPrefillRunDTO {
	t.Helper()
	run, err := m.svc.StartMirrorPrefill(m.e.ctx, m.system, profileID)
	if err != nil {
		t.Fatalf("start prefill: %v", err)
	}
	return run
}

func (m *prefillFixture) report(t *testing.T, serverID string, rep AgentMirrorReport) {
	t.Helper()
	if _, err := m.svc.RecordTransferReport(m.e.ctx, serverID, AgentTransferReport{Mirror: &rep}); err != nil {
		t.Fatalf("report of %s: %v", serverID, err)
	}
}

func (m *prefillFixture) runs(t *testing.T, profileID string) []MirrorPrefillRunDTO {
	t.Helper()
	runs, err := m.svc.MirrorPrefillRuns(m.e.ctx, m.system, profileID)
	if err != nil {
		t.Fatal(err)
	}
	return runs
}

func (m *prefillFixture) latest(t *testing.T, profileID string) MirrorPrefillRunDTO {
	t.Helper()
	runs := m.runs(t, profileID)
	if len(runs) == 0 {
		t.Fatal("no run")
	}
	return runs[0]
}

func (m *prefillFixture) serveSection(t *testing.T, serverID string) *AgentMirrorServeSectionDTO {
	t.Helper()
	doc := m.doc(t, serverID)
	if doc.Storage == nil {
		return nil
	}
	return doc.Storage.Mirror
}

func prefillRunIDs(sec *AgentMirrorServeSectionDTO) []string {
	out := []string{}
	if sec != nil {
		for _, r := range sec.Prefill {
			out = append(out, r.RunID)
		}
	}
	return out
}

func doneReport(runID string, arts ...AgentMirrorArtifacts) AgentMirrorReport {
	return AgentMirrorReport{Prefill: []AgentMirrorPrefillResult{{
		RunID: runID, State: "done", Entries: []AgentMirrorPrefillEntryResult{{Index: 0, State: "ok"}}, Artifacts: arts,
	}}}
}

func TestResolverChoice(t *testing.T) {
	m := newPrefillFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	b := m.source(t, "b", "https://b.example.test/simple", "")
	prof := m.prefillProfile(t, "p", []string{"torch==2.8.0"}, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true}, MirrorProfileSourceRequest{SourceID: b.ID})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	m.serve(t, m.st2.ID, true, StorageMirrorSourceRequest{SourceID: a.ID}, StorageMirrorSourceRequest{SourceID: b.ID})
	choose := func() string {
		t.Helper()
		in, err := m.svc.loadMirrorDocInputs(m.e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		p, _ := in.st.profile(prof.ID)
		srv, ok, err := m.svc.chooseMirrorResolver(m.e.ctx, in, p)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			return ""
		}
		return srv.ID
	}
	// Most served sources wins over the lower id.
	if got := choose(); got != m.st2.ID {
		t.Fatalf("resolver = %q, want %s (serves both sources)", got, m.st2.ID)
	}
	// No effective internet (the agent's switch): skipped; st reaches b on st2.
	m.caps(m.st2.ID, false, true)
	if got := choose(); got != m.st.ID {
		t.Fatalf("st2 offline: resolver = %q, want %s", got, m.st.ID)
	}
	m.caps(m.st2.ID, true, true)
	// No tool: skipped.
	m.caps(m.st2.ID, true, false)
	if got := choose(); got != m.st.ID {
		t.Fatalf("st2 without uv: resolver = %q, want %s", got, m.st.ID)
	}
	m.caps(m.st2.ID, true, true)
	// The portal's internet switch off: skipped too.
	m.serve(t, m.st2.ID, false, StorageMirrorSourceRequest{SourceID: a.ID}, StorageMirrorSourceRequest{SourceID: b.ID})
	if got := choose(); got != m.st.ID {
		t.Fatalf("st2 internet off: resolver = %q, want %s", got, m.st.ID)
	}
	// mirror_serve not declared: st2 is skipped, and as it no longer
	// counts as serving b, st cannot reach b either -- nobody.
	m.serve(t, m.st2.ID, true, StorageMirrorSourceRequest{SourceID: a.ID}, StorageMirrorSourceRequest{SourceID: b.ID})
	m.features[m.st2.ID] = []string{AgentFeatureStorageRole}
	if got := choose(); got != "" {
		t.Fatalf("st2 without mirror_serve: resolver = %q, want none", got)
	}
	m.features[m.st2.ID] = []string{AgentFeatureStorageRole, AgentFeatureMirrorServe}
	if got := choose(); got != m.st2.ID {
		t.Fatalf("resolver = %q, want %s", got, m.st2.ID)
	}
	m.serve(t, m.st2.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	if got := choose(); got != "" {
		t.Fatalf("b served by nobody: resolver = %q, want none", got)
	}
	_, err := m.svc.StartMirrorPrefill(m.e.ctx, m.system, prof.ID)
	wantErr(t, "start without a resolver", err, ErrMirrorNoResolver)
	if runs := m.runs(t, prof.ID); len(runs) != 0 {
		t.Fatalf("a manual start without a resolver recorded %+v", runs)
	}
	// A source reachable only over a path the copy rule refuses: st2's
	// listener moves off loopback without TLS, so st cannot reach b there.
	m.serve(t, m.st2.ID, true, StorageMirrorSourceRequest{SourceID: b.ID})
	m.caps(m.st2.ID, false, true)
	if got := choose(); got != m.st.ID {
		t.Fatalf("b reachable on st2: resolver = %q, want %s", got, m.st.ID)
	}
	m.setLAN(t, m.st2.ID, "10.0.0.2")
	if got := choose(); got != "" {
		t.Fatalf("b unreachable: resolver = %q, want none", got)
	}
}

func TestPrefillRunDeliveredToResolverOnly(t *testing.T) {
	m := newPrefillFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	b := m.source(t, "b", "https://b.example.test/simple", "")
	prof := m.prefillProfile(t, "p", []string{"torch==2.8.0", "numpy"}, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true}, MirrorProfileSourceRequest{SourceID: b.ID})
	m.serve(t, m.st2.ID, true, StorageMirrorSourceRequest{SourceID: a.ID}, StorageMirrorSourceRequest{SourceID: b.ID})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: b.ID})
	m.notified = nil
	run := m.start(t, prof.ID)
	if run.State != routing.MirrorPrefillQueued || run.ResolverServerID != m.st2.ID || run.TriggerKind != routing.MirrorPrefillTriggerManual || run.ResolverName != m.st2.Name {
		t.Fatalf("run = %+v", run)
	}
	if !slices.Equal(m.notified, []string{m.st2.ID}) {
		t.Fatalf("notified %v, want the resolver only", m.notified)
	}
	sec := m.serveSection(t, m.st2.ID)
	if len(sec.Prefill) != 1 {
		t.Fatalf("resolver prefill = %+v", sec.Prefill)
	}
	got := sec.Prefill[0]
	if got.RunID != run.ID || got.Target["python_version"] != "3.12" || got.Target["manylinux"] != "2_28" {
		t.Fatalf("run document = %+v", got)
	}
	if len(got.Entries) != 2 || got.Entries[1] != (AgentMirrorPrefillEntryDTO{Index: 1, Type: "pypi", Spec: "numpy"}) {
		t.Fatalf("entries = %+v", got.Entries)
	}
	if len(got.Sources) != 2 || got.Sources[0].Name != "a" || !got.Sources[0].Primary || len(got.Sources[0].Endpoints) != 0 ||
		!slices.Equal(endpointIDs(got.Sources[1].Endpoints), []string{m.st.ID}) {
		t.Fatalf("sources = %+v (the resolver's own endpoint never, the other server serving b yes)", got.Sources)
	}
	for _, id := range []string{m.st.ID, m.both.ID} {
		if ids := prefillRunIDs(m.serveSection(t, id)); len(ids) != 0 {
			t.Fatalf("%s carries prefill runs %v", id, ids)
		}
	}
	// The first report makes it resolving and stores entry results.
	m.report(t, m.st2.ID, AgentMirrorReport{Prefill: []AgentMirrorPrefillResult{{
		RunID: run.ID, State: "running", Entries: []AgentMirrorPrefillEntryResult{{Index: 0, State: "ok"}},
	}}})
	cur := m.latest(t, prof.ID)
	if cur.State != routing.MirrorPrefillResolving || cur.StartedAt == nil || len(cur.Results) != 1 {
		t.Fatalf("after the first report: %+v", cur)
	}
	// A report from another server for the run changes nothing.
	m.report(t, m.st.ID, doneReport(run.ID))
	if cur := m.latest(t, prof.ID); cur.State != routing.MirrorPrefillResolving {
		t.Fatalf("a foreign report moved the run: %+v", cur)
	}
}

func TestPrefillReportCreatesFillsPerOtherServer(t *testing.T) {
	m := newPrefillFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	b := m.source(t, "b", "https://b.example.test/simple", "")
	prof := m.prefillProfile(t, "p", []string{"torch==2.8.0", "sdistonly"}, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true}, MirrorProfileSourceRequest{SourceID: b.ID})
	m.serve(t, m.st2.ID, true, StorageMirrorSourceRequest{SourceID: a.ID}, StorageMirrorSourceRequest{SourceID: b.ID})
	m.serve(t, m.both.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: b.ID})
	run := m.start(t, prof.ID)
	if run.ResolverServerID != m.st2.ID {
		t.Fatalf("resolver = %s", run.ResolverServerID)
	}
	m.notified = nil
	rep := AgentMirrorReport{Prefill: []AgentMirrorPrefillResult{{
		RunID: run.ID, State: "done",
		Entries: []AgentMirrorPrefillEntryResult{{Index: 0, State: "ok"}, {Index: 1, State: "failed", Code: "mirror.prefill_no_wheel", Message: "no wheel for this platform"}},
		Artifacts: []AgentMirrorArtifacts{
			{Source: "a", HolderServerID: "", Paths: []string{"files/torch/h/torch 2.8.0+cu128.whl", "files/x/h/x.whl"}},
			{Source: "a", HolderServerID: m.both.ID, Paths: []string{"files/y/h/y.whl"}},
			{Source: "b", HolderServerID: "", Paths: []string{"files/z/h/z.whl"}},
			{Source: "gone", HolderServerID: "", Paths: []string{"files/q/h/q.whl"}},
		},
	}}}
	m.report(t, m.st2.ID, rep)
	cur := m.latest(t, prof.ID)
	if cur.State != routing.MirrorPrefillFilling || cur.FailedEntries != 1 || len(cur.Results) != 2 || cur.Results[1].Code != "mirror.prefill_no_wheel" {
		t.Fatalf("run = %+v", cur)
	}
	type fillKey struct{ server, source, holder string }
	got := map[fillKey]int{}
	for _, f := range cur.Fills {
		got[fillKey{f.ServerID, f.Source, f.HolderServerID}] = f.Paths
		if f.State != mirrorFillQueued {
			t.Fatalf("fill %+v not queued", f)
		}
	}
	want := map[fillKey]int{
		{m.both.ID, "a", m.st2.ID}: 2, // the resolver's two, not the one both holds
		{m.st2.ID, "a", m.both.ID}: 1, // the one the peer took
		{m.st.ID, "b", m.st2.ID}:   1,
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("fills = %v, want %v", got, want)
	}
	slices.Sort(m.notified)
	if !slices.Equal(m.notified, []string{m.both.ID, m.st.ID, m.st2.ID}) {
		t.Fatalf("notified %v", m.notified)
	}
	// The resolver no longer carries the run; each server carries its fill
	// with the holder's endpoint as it reaches it, paths verbatim.
	if ids := prefillRunIDs(m.serveSection(t, m.st2.ID)); len(ids) != 0 {
		t.Fatalf("resolver still carries %v", ids)
	}
	fills := m.serveSection(t, m.both.ID).Fills
	if len(fills) != 1 || fills[0].RunID != run.ID || fills[0].Source != "a" ||
		!slices.Equal(fills[0].Paths, []string{"files/torch/h/torch 2.8.0+cu128.whl", "files/x/h/x.whl"}) ||
		fills[0].Holder != (AgentMirrorEndpointDTO{ServerID: m.st2.ID, Host: "127.0.0.1", Port: 7443}) {
		t.Fatalf("both's fills = %+v", fills)
	}
	if fills := m.serveSection(t, m.st2.ID).Fills; len(fills) != 1 || fills[0].Holder.ServerID != m.both.ID || !slices.Equal(fills[0].Paths, []string{"files/y/h/y.whl"}) {
		t.Fatalf("st2's fills = %+v", fills)
	}
	// A holder without a path to the filling server: the fill still goes,
	// with no endpoint (the agent then fetches upstream).
	m.setLAN(t, m.st2.ID, "10.0.0.2")
	if fills := m.serveSection(t, m.st.ID).Fills; len(fills) != 1 || fills[0].Holder != (AgentMirrorEndpointDTO{ServerID: m.st2.ID}) {
		t.Fatalf("st's fills without a path = %+v", fills)
	}
}

func TestPrefillRunCompletesAfterFills(t *testing.T) {
	m := newPrefillFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	prof := m.prefillProfile(t, "p", []string{"torch"}, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	m.serve(t, m.st2.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	m.serve(t, m.both.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	run := m.start(t, prof.ID)
	resolver := run.ResolverServerID
	m.report(t, resolver, doneReport(run.ID, AgentMirrorArtifacts{Source: "a", Paths: []string{"p1", "p2", "p3"}}))
	others := []string{}
	for _, id := range []string{m.both.ID, m.st.ID, m.st2.ID} {
		if id != resolver {
			others = append(others, id)
		}
	}
	if cur := m.latest(t, prof.ID); cur.State != routing.MirrorPrefillFilling || len(cur.Fills) != 2 {
		t.Fatalf("run = %+v", cur)
	}
	fill := func(id, state string, done, failed int) {
		m.report(t, id, AgentMirrorReport{Fills: []AgentMirrorFillResult{{RunID: run.ID, Source: "a", State: state, Done: done, Failed: failed}}})
	}
	fill(others[0], "running", 1, 0)
	cur := m.latest(t, prof.ID)
	if f := cur.Fills[slices.IndexFunc(cur.Fills, func(f MirrorPrefillFillDTO) bool { return f.ServerID == others[0] })]; f.State != mirrorFillRunning || f.Done != 1 {
		t.Fatalf("fill after progress = %+v", f)
	}
	m.notified = nil
	fill(others[0], "done", 3, 0)
	if !slices.Equal(m.notified, []string{others[0]}) {
		t.Fatalf("notified %v", m.notified)
	}
	if fills := m.serveSection(t, others[0]).Fills; len(fills) != 0 {
		t.Fatalf("a finished fill stays in the document: %+v", fills)
	}
	if cur := m.latest(t, prof.ID); cur.State != routing.MirrorPrefillFilling {
		t.Fatalf("run done with a fill open: %+v", cur)
	}
	// A report from the resolver, which holds no fill, changes nothing.
	m.report(t, resolver, AgentMirrorReport{Fills: []AgentMirrorFillResult{{RunID: run.ID, Source: "a", State: "done"}}})
	if cur := m.latest(t, prof.ID); cur.State != routing.MirrorPrefillFilling {
		t.Fatalf("a foreign fill report ended the run: %+v", cur)
	}
	// A failed fill is terminal too: the run ends done.
	fill(others[1], "failed", 1, 99)
	cur = m.latest(t, prof.ID)
	if cur.State != routing.MirrorPrefillDone || cur.FinishedAt == nil {
		t.Fatalf("run = %+v", cur)
	}
	if f := cur.Fills[slices.IndexFunc(cur.Fills, func(f MirrorPrefillFillDTO) bool { return f.ServerID == others[1] })]; f.State != mirrorFillFailed || f.Failed != 3 {
		t.Fatalf("failed fill = %+v (counts clamped to its paths)", f)
	}
	// A run whose artifacts fill nobody is done at once.
	prof2 := m.prefillProfile(t, "p2", []string{"numpy"}, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	run2 := m.start(t, prof2.ID)
	m.report(t, run2.ResolverServerID, doneReport(run2.ID))
	if cur := m.latest(t, prof2.ID); cur.State != routing.MirrorPrefillDone || len(cur.Fills) != 0 {
		t.Fatalf("empty run = %+v", cur)
	}
}

func TestPrefillTooLarge(t *testing.T) {
	m := newPrefillFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	prof := m.prefillProfile(t, "p", []string{"torch"}, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	m.serve(t, m.st2.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	for name, paths := range map[string][]string{
		"paths": func() []string {
			out := make([]string, maxMirrorPrefillPaths+1)
			for i := range out {
				out[i] = fmt.Sprint(i)
			}
			return out
		}(),
		"bytes": {strings.Repeat("x", maxMirrorPrefillPathBytes)},
	} {
		run := m.start(t, prof.ID)
		m.report(t, run.ResolverServerID, doneReport(run.ID, AgentMirrorArtifacts{Source: "a", Paths: paths}))
		cur := m.latest(t, prof.ID)
		if cur.State != routing.MirrorPrefillFailed || cur.Code != mirrorCodePrefillTooLarge || len(cur.Fills) != 0 {
			t.Fatalf("%s over the cap: run = %+v", name, cur)
		}
	}
	// At the path cap the run fans out.
	at := make([]string, maxMirrorPrefillPaths)
	for i := range at {
		at[i] = fmt.Sprint(i)
	}
	run := m.start(t, prof.ID)
	m.report(t, run.ResolverServerID, doneReport(run.ID, AgentMirrorArtifacts{Source: "a", Paths: at}))
	if cur := m.latest(t, prof.ID); cur.State != routing.MirrorPrefillFilling {
		t.Fatalf("at the cap: run = %+v", cur)
	}
}

func TestPrefillSingleActivePerProfile(t *testing.T) {
	m := newPrefillFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	prof := m.prefillProfile(t, "p", []string{"torch"}, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	other := m.prefillProfile(t, "q", []string{"numpy"}, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	run := m.start(t, prof.ID)
	_, err := m.svc.StartMirrorPrefill(m.e.ctx, m.system, prof.ID)
	wantErr(t, "second start", err, ErrMirrorPrefillRunning)
	// Another profile is independent.
	m.start(t, other.ID)
	// A run is active through filling.
	m.serve(t, m.st2.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	m.report(t, run.ResolverServerID, doneReport(run.ID, AgentMirrorArtifacts{Source: "a", Paths: []string{"p"}}))
	if cur := m.latest(t, prof.ID); cur.State != routing.MirrorPrefillFilling {
		t.Fatalf("run = %+v", cur)
	}
	_, err = m.svc.StartMirrorPrefill(m.e.ctx, m.system, prof.ID)
	wantErr(t, "start while filling", err, ErrMirrorPrefillRunning)
	m.report(t, m.st2.ID, AgentMirrorReport{Fills: []AgentMirrorFillResult{{RunID: run.ID, Source: "a", State: "done", Done: 1}}})
	if cur := m.latest(t, prof.ID); cur.State != routing.MirrorPrefillDone {
		t.Fatalf("run = %+v", cur)
	}
	again := m.start(t, prof.ID)
	// A failed run frees the profile too; the code is kept.
	m.report(t, again.ResolverServerID, AgentMirrorReport{Prefill: []AgentMirrorPrefillResult{{RunID: again.ID, State: "failed", Code: "mirror.prefill_tool_missing"}}})
	if cur := m.latest(t, prof.ID); cur.State != routing.MirrorPrefillFailed || cur.Code != "mirror.prefill_tool_missing" {
		t.Fatalf("failed run = %+v", cur)
	}
	m.start(t, prof.ID)
	// A profile without entries cannot start.
	empty := m.prefillProfile(t, "e", nil, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	_, err = m.svc.StartMirrorPrefill(m.e.ctx, m.system, empty.ID)
	wantErr(t, "start without entries", err, ErrMirrorConfigInvalid)
	_, err = m.svc.StartMirrorPrefill(m.e.ctx, m.system, "mprf_missing")
	wantErr(t, "start of an unknown profile", err, ErrMirrorNotFound)
}

func TestPrefillRights(t *testing.T) {
	m := newPrefillFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	c := m.source(t, "c", "https://c.example.test/simple", "")
	mine := m.prefillProfile(t, "mine", []string{"torch"}, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	theirs := m.prefillProfile(t, "theirs", []string{"torch"}, MirrorProfileSourceRequest{SourceID: c.ID, Primary: true})
	// stCM manages st and both (not st2); st serves a, only st2 serves c.
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	m.serve(t, m.st2.ID, true, StorageMirrorSourceRequest{SourceID: c.ID})
	if _, err := m.svc.StartMirrorPrefill(m.e.ctx, m.stCM, mine.ID); err != nil {
		t.Fatalf("a manager of a serving storage server: %v", err)
	}
	_, err := m.svc.StartMirrorPrefill(m.e.ctx, m.stCM, theirs.ID)
	wantErr(t, "a manager of unrelated storage servers", err, ErrPrincipalForbidden)
	for _, name := range []string{"aiCM", "stranger"} {
		_, err := m.svc.StartMirrorPrefill(m.e.ctx, m.principals()[name], mine.ID)
		wantErr(t, name+" start", err, ErrPrincipalForbidden)
		_, err = m.svc.MirrorPrefillRuns(m.e.ctx, m.principals()[name], mine.ID)
		wantErr(t, name+" runs", err, ErrPrincipalForbidden)
	}
	if _, err := m.svc.StartMirrorPrefill(m.e.ctx, m.system, theirs.ID); err != nil {
		t.Fatalf("system: %v", err)
	}
	// Any storage manager reads the runs.
	runs, err := m.svc.MirrorPrefillRuns(m.e.ctx, m.stCM, theirs.ID)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs = %+v, %v", runs, err)
	}
	_, err = m.svc.MirrorPrefillRuns(m.e.ctx, m.system, "mprf_missing")
	wantErr(t, "runs of an unknown profile", err, ErrMirrorNotFound)
}

func TestListChangeStartsRun(t *testing.T) {
	m := newPrefillFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	prof := m.prefillProfile(t, "p", []string{"torch"}, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	if runs := m.runs(t, prof.ID); len(runs) != 0 {
		t.Fatalf("creating a profile started %+v", runs)
	}
	m.setPrefill(t, prof, "torch", "numpy")
	first := m.latest(t, prof.ID)
	if first.TriggerKind != routing.MirrorPrefillTriggerListChanged || first.State != routing.MirrorPrefillQueued || first.ResolverServerID != m.st.ID {
		t.Fatalf("run = %+v", first)
	}
	if sec := m.serveSection(t, m.st.ID); len(sec.Prefill) != 1 || len(sec.Prefill[0].Entries) != 2 {
		t.Fatalf("resolver document = %+v", sec.Prefill)
	}
	// An update that keeps the list starts nothing.
	m.setPrefill(t, prof, "torch", "numpy")
	if runs := m.runs(t, prof.ID); len(runs) != 1 {
		t.Fatalf("an unchanged list started a run: %+v", runs)
	}
	// A reordered list is a change: the active run is superseded.
	m.setPrefill(t, prof, "numpy", "torch")
	runs := m.runs(t, prof.ID)
	if len(runs) != 2 || runs[1].ID != first.ID || runs[1].State != routing.MirrorPrefillFailed || runs[1].Code != mirrorCodePrefillSuperseded ||
		runs[0].State != routing.MirrorPrefillQueued || runs[0].TriggerKind != routing.MirrorPrefillTriggerListChanged {
		t.Fatalf("runs = %+v", runs)
	}
	if ids := prefillRunIDs(m.serveSection(t, m.st.ID)); !slices.Equal(ids, []string{runs[0].ID}) {
		t.Fatalf("resolver carries %v, want only the new run", ids)
	}
	// Without a resolver a change records a failed run, not an error.
	m.serve(t, m.st.ID, false, StorageMirrorSourceRequest{SourceID: a.ID})
	if cur := m.latest(t, prof.ID); cur.Code != mirrorCodeResolverLost {
		t.Fatalf("resolver turned offline: run = %+v", cur)
	}
	m.setPrefill(t, prof, "numpy")
	cur := m.latest(t, prof.ID)
	if cur.State != routing.MirrorPrefillFailed || cur.Code != ErrMirrorNoResolver.Error() || cur.ResolverServerID != "" || cur.TriggerKind != routing.MirrorPrefillTriggerListChanged {
		t.Fatalf("run without a resolver = %+v", cur)
	}
	// An emptied list supersedes the active run and starts none.
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	m.setPrefill(t, prof, "torch")
	active := m.latest(t, prof.ID)
	m.setPrefill(t, prof)
	runs = m.runs(t, prof.ID)
	if runs[0].ID != active.ID || runs[0].Code != mirrorCodePrefillSuperseded {
		t.Fatalf("emptied list: runs = %+v", runs)
	}
}

// TestTargetOrSourceChangeRestartsRun: a changed target or source set is a
// change of what the profile prefills, so it supersedes the active run and
// starts one (target_changed, sources_changed); the run document then always
// matches the run. A list change keeps list_changed.
func TestTargetOrSourceChangeRestartsRun(t *testing.T) {
	m := newPrefillFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	b := m.source(t, "b", "https://b.example.test/simple", "")
	prof := m.prefillProfile(t, "p", []string{"torch"}, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID}, StorageMirrorSourceRequest{SourceID: b.ID})
	first := m.start(t, prof.ID)
	update := func(target map[string]string, specs []string, sources ...MirrorProfileSourceRequest) {
		t.Helper()
		if _, err := m.svc.UpdateMirrorProfile(m.e.ctx, m.system, prof.ID, MirrorProfileRequest{Name: "p", Target: target, Sources: sources, Prefill: pypiEntries(specs...)}); err != nil {
			t.Fatal(err)
		}
	}
	onlyA := MirrorProfileSourceRequest{SourceID: a.ID, Primary: true}
	// The same profile again (the stored target carries the default
	// manylinux) starts nothing.
	update(pypiTarget(), []string{"torch"}, onlyA)
	if runs := m.runs(t, prof.ID); len(runs) != 1 {
		t.Fatalf("an unchanged profile started a run: %+v", runs)
	}
	target := pypiTarget()
	target["python_version"] = "3.11"
	update(target, []string{"torch"}, onlyA)
	runs := m.runs(t, prof.ID)
	if len(runs) != 2 || runs[1].ID != first.ID || runs[1].Code != mirrorCodePrefillSuperseded ||
		runs[0].TriggerKind != routing.MirrorPrefillTriggerTargetChanged || runs[0].State != routing.MirrorPrefillQueued {
		t.Fatalf("target change: runs = %+v", runs)
	}
	sec := m.serveSection(t, m.st.ID)
	if len(sec.Prefill) != 1 || sec.Prefill[0].RunID != runs[0].ID || sec.Prefill[0].Target["python_version"] != "3.11" {
		t.Fatalf("resolver document = %+v", sec.Prefill)
	}
	update(target, []string{"torch"}, onlyA, MirrorProfileSourceRequest{SourceID: b.ID})
	runs = m.runs(t, prof.ID)
	if len(runs) != 3 || runs[1].Code != mirrorCodePrefillSuperseded || runs[0].TriggerKind != routing.MirrorPrefillTriggerSourcesChanged {
		t.Fatalf("source change: runs = %+v", runs)
	}
	// A changed primary is a source change too.
	update(target, []string{"torch"}, MirrorProfileSourceRequest{SourceID: a.ID}, MirrorProfileSourceRequest{SourceID: b.ID, Primary: true})
	if runs = m.runs(t, prof.ID); len(runs) != 4 || runs[0].TriggerKind != routing.MirrorPrefillTriggerSourcesChanged {
		t.Fatalf("primary change: runs = %+v", runs)
	}
	// A list change together with a target change is list_changed.
	target["python_version"] = "3.12"
	update(target, []string{"numpy"}, MirrorProfileSourceRequest{SourceID: a.ID}, MirrorProfileSourceRequest{SourceID: b.ID, Primary: true})
	if runs = m.runs(t, prof.ID); len(runs) != 5 || runs[0].TriggerKind != routing.MirrorPrefillTriggerListChanged {
		t.Fatalf("list and target change: runs = %+v", runs)
	}
}

// TestStorageSweepEndsStalledMirrorWork: the storage sweeper's tick
// reconciles prefill work, so a run whose resolver never reports again fails
// stalled within a tick, without any other event.
func TestStorageSweepEndsStalledMirrorWork(t *testing.T) {
	m := newPrefillFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	prof := m.prefillProfile(t, "p", []string{"torch"}, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	m.start(t, prof.ID)
	m.advance(mirrorPrefillStallAfter + time.Minute)
	m.svc.SweepStorageJobs(m.e.ctx, m.tick, func(string) (time.Time, bool) { return time.Time{}, false })
	if cur := m.latest(t, prof.ID); cur.State != routing.MirrorPrefillFailed || cur.Code != mirrorCodePrefillStalled {
		t.Fatalf("after a sweep: run = %+v", cur)
	}
}

func TestPrefillResolverLost(t *testing.T) {
	m := newPrefillFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	prof := m.prefillProfile(t, "p", []string{"torch"}, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	run := m.start(t, prof.ID)
	// Unknown features (a gateway restart) do not cost the run its resolver.
	saved := m.features[m.st.ID]
	delete(m.features, m.st.ID)
	m.svc.NotifyMirrorDependents(m.e.ctx, m.st.ID)
	if cur := m.latest(t, prof.ID); cur.State != routing.MirrorPrefillQueued {
		t.Fatalf("unknown features: run = %+v", cur)
	}
	m.features[m.st.ID] = saved
	// The tool disappears from the capability report: the run fails.
	m.notified = nil
	raw := `{"types":[{"type":"pypi","adapter_version":1,"tool":"uv","config_fields":[],"target_fields":[],"presets":[]}],"internet":true,"max_bytes":0,"tools":{"uv":false},"usage":[],"listening":true}`
	if err := m.svc.RecordTransferCapabilities(m.e.ctx, m.st.ID, nil, nil, &raw, nil); err != nil {
		t.Fatal(err)
	}
	cur := m.latest(t, prof.ID)
	if cur.ID != run.ID || cur.State != routing.MirrorPrefillFailed || cur.Code != mirrorCodeResolverLost {
		t.Fatalf("run = %+v", cur)
	}
	if !slices.Contains(m.notified, m.st.ID) {
		t.Fatalf("resolver not notified: %v", m.notified)
	}
	if ids := prefillRunIDs(m.serveSection(t, m.st.ID)); len(ids) != 0 {
		t.Fatalf("lost run still delivered: %v", ids)
	}
	// A fill whose server stops serving the source fails; the run ends.
	m.caps(m.st.ID, true, true)
	m.serve(t, m.st2.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	run = m.start(t, prof.ID)
	m.report(t, run.ResolverServerID, doneReport(run.ID, AgentMirrorArtifacts{Source: "a", Paths: []string{"p"}}))
	other := m.st.ID
	if run.ResolverServerID == m.st.ID {
		other = m.st2.ID
	}
	m.serve(t, other, true)
	cur = m.latest(t, prof.ID)
	if cur.State != routing.MirrorPrefillDone || cur.Fills[0].State != mirrorFillFailed || cur.Fills[0].Code != mirrorCodeSourceUnknown {
		t.Fatalf("run after the fill's source left = %+v", cur)
	}
	// A deleted profile fails its active run.
	prof2 := m.prefillProfile(t, "p2", []string{"torch"}, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	run2 := m.start(t, prof2.ID)
	if err := m.svc.DeleteMirrorProfile(m.e.ctx, m.system, prof2.ID); err != nil {
		t.Fatal(err)
	}
	all, err := m.e.routes.MirrorPrefillRuns(m.e.ctx, prof2.ID, 0)
	if err != nil || len(all) != 1 || all[0].ID != run2.ID || all[0].State != routing.MirrorPrefillFailed || all[0].Code != ErrMirrorNotFound.Error() {
		t.Fatalf("run of a deleted profile = %+v, %v", all, err)
	}
}

// finishRecorder records the store's cache-delete finishes (no store reader
// returns a finished delete).
type finishRecorder struct {
	routing.Store
	finished []routing.MirrorCacheDelete
}

func (r *finishRecorder) FinishMirrorCacheDelete(ctx context.Context, id, state, code string, entries, bytes int64, at time.Time) error {
	r.finished = append(r.finished, routing.MirrorCacheDelete{ID: id, State: state, Code: code, Entries: entries, Bytes: bytes, FinishedAt: &at})
	return r.Store.FinishMirrorCacheDelete(ctx, id, state, code, entries, bytes, at)
}

func TestCacheDeleteLifecycle(t *testing.T) {
	m := newPrefillFixture(t)
	rec := &finishRecorder{Store: m.svc.routes}
	m.svc.routes = rec
	a := m.source(t, "a", "https://a.example.test/simple", "")
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	m.notified = nil
	d, err := m.svc.DeleteMirrorCache(m.e.ctx, m.stCM, m.st.ID, "a", "files/torch/", false)
	if err != nil {
		t.Fatal(err)
	}
	if d.State != routing.MirrorCacheDeleteQueued || d.ServerID != m.st.ID || d.Source != "a" || d.Prefix != "files/torch/" || d.FinishedAt != nil {
		t.Fatalf("delete = %+v", d)
	}
	if !slices.Equal(m.notified, []string{m.st.ID}) {
		t.Fatalf("notified %v", m.notified)
	}
	sec := m.serveSection(t, m.st.ID)
	if len(sec.CacheDeletes) != 1 || sec.CacheDeletes[0] != (AgentMirrorCacheDeleteDTO{ID: d.ID, Source: "a", Prefix: "files/torch/"}) {
		t.Fatalf("cache deletes = %+v", sec.CacheDeletes)
	}
	// Running and foreign reports leave it in place.
	m.report(t, m.st.ID, AgentMirrorReport{CacheDeletes: []AgentMirrorCacheDeleteResult{{ID: d.ID, State: "running"}}})
	m.report(t, m.st2.ID, AgentMirrorReport{CacheDeletes: []AgentMirrorCacheDeleteResult{{ID: d.ID, State: "done", Entries: 9}}})
	if len(m.serveSection(t, m.st.ID).CacheDeletes) != 1 || len(rec.finished) != 0 {
		t.Fatal("a running or foreign report finished the delete")
	}
	m.notified = nil
	m.report(t, m.st.ID, AgentMirrorReport{CacheDeletes: []AgentMirrorCacheDeleteResult{{ID: d.ID, State: "done", Entries: 3, Bytes: 4096}}})
	if len(rec.finished) != 1 || rec.finished[0].ID != d.ID || rec.finished[0].State != "done" || rec.finished[0].Entries != 3 || rec.finished[0].Bytes != 4096 {
		t.Fatalf("finished = %+v", rec.finished)
	}
	if !slices.Equal(m.notified, []string{m.st.ID}) || len(m.serveSection(t, m.st.ID).CacheDeletes) != 0 {
		t.Fatalf("finished delete: notified %v, still delivered", m.notified)
	}
	// A repeated terminal report is dropped.
	m.report(t, m.st.ID, AgentMirrorReport{CacheDeletes: []AgentMirrorCacheDeleteResult{{ID: d.ID, State: "done", Entries: 3, Bytes: 4096}}})
	if len(rec.finished) != 1 {
		t.Fatal("a repeated report finished the delete twice")
	}
	// A server serving no source (no storage.mirror section), and a server
	// whose agent lacks mirror_serve, are refused: no agent would act on
	// the delete.
	_, err = m.svc.DeleteMirrorCache(m.e.ctx, m.system, m.st2.ID, "a", "", false)
	wantErr(t, "server serving nothing", err, ErrMirrorConfigInvalid)
	m.features[m.st.ID] = []string{AgentFeatureStorageRole}
	_, err = m.svc.DeleteMirrorCache(m.e.ctx, m.system, m.st.ID, "a", "", false)
	wantErr(t, "agent without mirror_serve", err, ErrMirrorConfigInvalid)
	m.features[m.st.ID] = []string{AgentFeatureStorageRole, AgentFeatureMirrorServe}
	if active, _ := m.e.routes.ActiveMirrorCacheDeletes(m.e.ctx); len(active) != 0 {
		t.Fatalf("refused deletes were recorded: %+v", active)
	}
	// Validation and rights.
	_, err = m.svc.DeleteMirrorCache(m.e.ctx, m.system, m.st.ID, "Bad Name", "", false)
	wantErr(t, "bad source", err, ErrMirrorConfigInvalid)
	_, err = m.svc.DeleteMirrorCache(m.e.ctx, m.system, m.st.ID, "a", "x\ny", false)
	wantErr(t, "control prefix", err, ErrMirrorConfigInvalid)
	_, err = m.svc.DeleteMirrorCache(m.e.ctx, m.system, m.st.ID, "a", strings.Repeat("x", maxMirrorCachePrefixBytes+1), false)
	wantErr(t, "long prefix", err, ErrMirrorConfigInvalid)
	_, err = m.svc.DeleteMirrorCache(m.e.ctx, m.aiCM, m.st.ID, "a", "", false)
	if err == nil {
		t.Fatal("a manager of AI servers only deleted cache entries")
	}
	_, err = m.svc.DeleteMirrorCache(m.e.ctx, m.stCM, m.st2.ID, "a", "", false)
	if err == nil {
		t.Fatal("a storage manager deleted the cache of a server it does not manage")
	}
}

func TestMirrorDocumentWorkBounds(t *testing.T) {
	m := newPrefillFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	prof := m.prefillProfile(t, "p", []string{"torch"}, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	ctx := m.e.ctx
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var runIDs []string
	for i := range maxMirrorDocPrefill + 1 {
		id := fmt.Sprintf("mpfr_%03d", maxMirrorDocPrefill-i) // ids against creation order
		runIDs = append(runIDs, id)
		if err := m.e.routes.CreateMirrorPrefillRun(ctx, routing.MirrorPrefillRun{
			ID: id, ProfileID: prof.ID, ResolverServerID: m.st.ID, State: routing.MirrorPrefillQueued,
			TriggerKind: routing.MirrorPrefillTriggerManual, CreatedAt: base.Add(time.Duration(i) * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	}
	fills := make([]routing.MirrorPrefillFill, 0, maxMirrorDocFills+1)
	for i := range maxMirrorDocFills + 1 {
		fills = append(fills, routing.MirrorPrefillFill{ServerID: m.st.ID, SourceName: fmt.Sprintf("s%03d", i), HolderServerID: m.st2.ID, Paths: []string{"p"}, State: mirrorFillQueued})
	}
	if err := m.e.routes.CreateMirrorPrefillRun(ctx, routing.MirrorPrefillRun{
		ID: "mpfr_fill", ProfileID: prof.ID, State: routing.MirrorPrefillFilling, TriggerKind: routing.MirrorPrefillTriggerManual,
		CreatedAt: base, Fills: fills,
	}); err != nil {
		t.Fatal(err)
	}
	for i := range maxMirrorDocDeletes + 1 {
		if err := m.e.routes.CreateMirrorCacheDelete(ctx, routing.MirrorCacheDelete{
			ID: fmt.Sprintf("mcdl_%03d", maxMirrorDocDeletes-i), ServerID: m.st.ID, SourceName: "a", State: routing.MirrorCacheDeleteQueued,
			CreatedAt: base.Add(time.Duration(i) * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	}
	sec := m.serveSection(t, m.st.ID)
	if !slices.Equal(prefillRunIDs(sec), runIDs[:maxMirrorDocPrefill]) {
		t.Fatalf("prefill = %v, want the %d oldest", prefillRunIDs(sec), maxMirrorDocPrefill)
	}
	if len(sec.Fills) != maxMirrorDocFills || sec.Fills[0].Source != "s000" {
		t.Fatalf("fills = %d, first %+v", len(sec.Fills), sec.Fills[0])
	}
	if len(sec.CacheDeletes) != maxMirrorDocDeletes || sec.CacheDeletes[0].ID != fmt.Sprintf("mcdl_%03d", maxMirrorDocDeletes) {
		t.Fatalf("deletes = %d, first %+v", len(sec.CacheDeletes), sec.CacheDeletes[0])
	}

	// The byte budget: two fills of 400 KiB each -- only the older travels,
	// and the deletes still do.
	m2 := newPrefillFixture(t)
	a2 := m2.source(t, "a", "https://a.example.test/simple", "")
	prof2 := m2.prefillProfile(t, "p", []string{"torch"}, MirrorProfileSourceRequest{SourceID: a2.ID, Primary: true})
	m2.serve(t, m2.st.ID, true, StorageMirrorSourceRequest{SourceID: a2.ID})
	big := []string{strings.Repeat("y", 400<<10)}
	for i, id := range []string{"mpfr_b", "mpfr_a"} {
		if err := m2.e.routes.CreateMirrorPrefillRun(ctx, routing.MirrorPrefillRun{
			ID: id, ProfileID: prof2.ID, State: routing.MirrorPrefillFilling, TriggerKind: routing.MirrorPrefillTriggerManual,
			CreatedAt: base.Add(time.Duration(i) * time.Minute),
			Fills:     []routing.MirrorPrefillFill{{ServerID: m2.st.ID, SourceName: "a", HolderServerID: m2.st2.ID, Paths: big, State: mirrorFillQueued}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m2.svc.DeleteMirrorCache(ctx, m2.system, m2.st.ID, "a", "", false); err != nil {
		t.Fatal(err)
	}
	sec = m2.serveSection(t, m2.st.ID)
	if len(sec.Fills) != 1 || sec.Fills[0].RunID != "mpfr_b" || len(sec.CacheDeletes) != 1 {
		t.Fatalf("budget: fills %d (first %q), deletes %d", len(sec.Fills), sec.Fills[0].RunID, len(sec.CacheDeletes))
	}
}

func TestPrefillSpecValidationMirrorsAgent(t *testing.T) {
	m := newMirrorFixture(t)
	src := m.source(t, "pypi", "https://pypi.org/simple", "")
	create := func(i int, spec string) error {
		_, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{
			Name: fmt.Sprintf("p%d", i), Target: pypiTarget(),
			Sources: []MirrorProfileSourceRequest{{SourceID: src.ID, Primary: true}}, Prefill: pypiEntries(spec),
		})
		return err
	}
	// The agent's refused specs (TestPrefillRefusesUnsafeSpecs) that hold
	// no control character (the gateway refuses those already).
	for i, spec := range []string{
		"--index-url=https://host.example/simple/",
		"--find-links /srv/wheels",
		"-f ./wheels",
		"-r /etc/requirements.txt",
		"-c constraints.txt",
		"-e .",
		"  --trusted-host host.example",
		"pkg @ https://host.example/pkg-1.0-py3-none-any.whl",
		"pkg@ git+ssh://git@host.example/pkg.git",
		"pkg @ ./local/pkg",
		"https://host.example/pkg-1.0-py3-none-any.whl",
		"file:///srv/pkg-1.0-py3-none-any.whl",
		"pkg @ FILE:/srv/pkg.whl",
		"./local/pkg",
		"/srv/pkg-1.0-py3-none-any.whl",
		"C:\\wheels\\pkg.whl",
		"pkg-1.0-py3-none-any.whl",
		"pkg-1.0.tar.gz",
		"torch==2.8.0 \\",
		"torch==2.8.0 --hash=sha256:00",
		"torch==2.8.0 ; python_version >= '3.10' --config-settings x=y",
		"torch (>=2.0)",
		"pkg; python_version > '3' https:/evil.example/x.whl",
		"pkg; python_version > 'https:/evil.example'",
		"pkg; python_version > '3\\x'",
		"pkg; python_version > 'a@b'",
		"pkg; python_version > '3",
		"pkg; python_version > '3'; os_name == 'posix'",
		"pkg; python_version > '3' /srv/x.whl",
		"pkg.tar",
		"pkg.TGZ",
		"pkg\u2028x",
		"pkg # a comment\u2029x",
	} {
		if err := create(i, spec); !errors.Is(err, ErrMirrorConfigInvalid) {
			t.Errorf("%q: %v, want %v", spec, err, ErrMirrorConfigInvalid)
		}
	}
	// The agent's accepted single-line specs (tabs are refused as control
	// characters by the gateway's own rule).
	for i, spec := range []string{
		"torch==2.8.0",
		`vllm>=0.11; python_version >= "3.10"`,
		"numpy[extra]~=2.0",
		"Typing_Extensions >= 4.0, < 5 ; sys_platform == 'linux'",
		"torch==2.8.0+cu128  # the CUDA 12.8 build",
		"torch==2.8.0+cu128",
		`pkg[a,b]>=1; sys_platform == "linux"`,
		"pkg===1.0",
		"pkg >=1.0, <2.0",
		"pkg ~= 1.0",
		`pkg; python_version >= "3.10" and (sys_platform == 'linux' or platform_machine != "aarch64")  # pinned`,
		"pkg; platform_release >= '5.4.0-generic'",
		"# only a comment",
	} {
		if err := create(100+i, spec); err != nil {
			t.Errorf("%q: %v, want accepted", spec, err)
		}
	}
	// The specs of one list total at most 256 KiB.
	spec := "a" + strings.Repeat("b", maxMirrorPrefillSpecBytes-1)
	specs := make([]string, maxMirrorPrefillListBytes/maxMirrorPrefillSpecBytes)
	for i := range specs {
		specs[i] = spec
	}
	req := MirrorProfileRequest{Name: "big", Target: pypiTarget(), Sources: []MirrorProfileSourceRequest{{SourceID: src.ID, Primary: true}}, Prefill: pypiEntries(specs...)}
	if _, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, req); err != nil {
		t.Fatalf("at the list bound: %v", err)
	}
	req.Name, req.Prefill = "bigger", append(req.Prefill, MirrorPrefillEntryDTO{Type: "pypi", Spec: "x"})
	_, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, req)
	wantErr(t, "over the list bound", err, ErrMirrorConfigInvalid)
}

// advance moves the fixture clock.
func (m *prefillFixture) advance(d time.Duration) { m.tick = m.tick.Add(d) }

func fillOf(t *testing.T, run MirrorPrefillRunDTO, serverID string) MirrorPrefillFillDTO {
	t.Helper()
	i := slices.IndexFunc(run.Fills, func(f MirrorPrefillFillDTO) bool { return f.ServerID == serverID })
	if i < 0 {
		t.Fatalf("no fill for %s in %+v", serverID, run.Fills)
	}
	return run.Fills[i]
}

func TestPrefillStalled(t *testing.T) {
	m := newPrefillFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	prof := m.prefillProfile(t, "p", []string{"torch", "numpy"}, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	reconcile := func() { m.svc.NotifyMirrorDependents(m.e.ctx, m.st.ID) }
	running := func(runID string, entries int) AgentMirrorReport {
		res := AgentMirrorPrefillResult{RunID: runID, State: "running"}
		for i := range entries {
			res.Entries = append(res.Entries, AgentMirrorPrefillEntryResult{Index: i, State: "ok"})
		}
		return AgentMirrorReport{Prefill: []AgentMirrorPrefillResult{res}}
	}

	// Resolving: a repeated report without change is no progress; one that
	// adds an entry result is.
	run := m.start(t, prof.ID)
	m.report(t, m.st.ID, running(run.ID, 0))
	m.advance(5 * time.Hour)
	m.report(t, m.st.ID, running(run.ID, 0))
	m.report(t, m.st.ID, running(run.ID, 1))
	m.advance(5 * time.Hour)
	reconcile()
	if cur := m.latest(t, prof.ID); cur.State != routing.MirrorPrefillResolving {
		t.Fatalf("a run with progress 5 h ago: %+v", cur)
	}
	m.report(t, m.st.ID, running(run.ID, 1)) // unchanged: no progress
	m.advance(time.Hour + time.Minute)
	m.notified = nil
	reconcile()
	cur := m.latest(t, prof.ID)
	if cur.State != routing.MirrorPrefillFailed || cur.Code != mirrorCodePrefillStalled {
		t.Fatalf("stalled resolving run = %+v", cur)
	}
	if !slices.Contains(m.notified, m.st.ID) {
		t.Fatalf("resolver not notified: %v", m.notified)
	}

	// A queued run whose resolver never reports stalls too, and a manual
	// start after the window supersedes it instead of being refused.
	stale := m.start(t, prof.ID)
	m.advance(mirrorPrefillStallAfter - time.Minute)
	_, err := m.svc.StartMirrorPrefill(m.e.ctx, m.system, prof.ID)
	wantErr(t, "start inside the window", err, ErrMirrorPrefillRunning)
	m.advance(2 * time.Minute)
	fresh := m.start(t, prof.ID)
	runs := m.runs(t, prof.ID)
	if runs[0].ID != fresh.ID || runs[1].ID != stale.ID || runs[1].State != routing.MirrorPrefillFailed || runs[1].Code != mirrorCodePrefillStalled {
		t.Fatalf("runs after a start past the window = %+v", runs)
	}
	m.report(t, m.st.ID, AgentMirrorReport{Prefill: []AgentMirrorPrefillResult{{RunID: fresh.ID, State: "failed", Code: "mirror.prefill_tool_missing"}}})

	// Filling: a fill without progress stalls on its own while another
	// progresses; the run then ends done.
	m.serve(t, m.st2.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	m.serve(t, m.both.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	run = m.start(t, prof.ID)
	m.report(t, run.ResolverServerID, doneReport(run.ID, AgentMirrorArtifacts{Source: "a", Paths: []string{"p1", "p2"}}))
	var others []string
	for _, id := range []string{m.both.ID, m.st.ID, m.st2.ID} {
		if id != run.ResolverServerID {
			others = append(others, id)
		}
	}
	m.advance(5 * time.Hour)
	m.report(t, others[0], AgentMirrorReport{Fills: []AgentMirrorFillResult{{RunID: run.ID, Source: "a", State: "running", Done: 1}}})
	m.advance(time.Hour + time.Minute)
	reconcile()
	cur = m.latest(t, prof.ID)
	if cur.State != routing.MirrorPrefillFilling || fillOf(t, cur, others[1]).State != mirrorFillFailed ||
		fillOf(t, cur, others[1]).Code != mirrorCodePrefillStalled || fillOf(t, cur, others[0]).State != mirrorFillRunning {
		t.Fatalf("one fill stalled: %+v", cur)
	}
	if fills := m.serveSection(t, others[1]).Fills; len(fills) != 0 {
		t.Fatalf("a stalled fill stays in the document: %+v", fills)
	}
	m.report(t, others[0], AgentMirrorReport{Fills: []AgentMirrorFillResult{{RunID: run.ID, Source: "a", State: "done", Done: 2}}})
	if cur := m.latest(t, prof.ID); cur.State != routing.MirrorPrefillDone {
		t.Fatalf("run after the last fill = %+v", cur)
	}

	// Filling without any progress: every fill fails stalled on its own
	// and the completion rule ends the run done, as for fills their agents
	// reported failed.
	run = m.start(t, prof.ID)
	m.report(t, run.ResolverServerID, doneReport(run.ID, AgentMirrorArtifacts{Source: "a", Paths: []string{"p1"}}))
	m.advance(mirrorPrefillStallAfter + time.Minute)
	reconcile()
	cur = m.latest(t, prof.ID)
	if cur.State != routing.MirrorPrefillDone || cur.Code != "" ||
		slices.ContainsFunc(cur.Fills, func(f MirrorPrefillFillDTO) bool {
			return f.State != mirrorFillFailed || f.Code != mirrorCodePrefillStalled
		}) {
		t.Fatalf("stalled filling run = %+v", cur)
	}
}

// TestStalledFillsEndTheSameInEitherOrder pins that a run's outcome does
// not depend on the order its fills end in. One fill's server never
// reports; the other fill finishes either before that fill stalls or
// after. Both orders end the run done, the silent fill failed
// mirror.prefill_stalled and the other done.
func TestStalledFillsEndTheSameInEitherOrder(t *testing.T) {
	outcome := func(t *testing.T, doneFirst bool) (MirrorPrefillRunDTO, string, string) {
		t.Helper()
		m := newPrefillFixture(t)
		a := m.source(t, "a", "https://a.example.test/simple", "")
		prof := m.prefillProfile(t, "p", []string{"torch"}, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
		for _, id := range []string{m.st.ID, m.st2.ID, m.both.ID} {
			m.serve(t, id, true, StorageMirrorSourceRequest{SourceID: a.ID})
		}
		run := m.start(t, prof.ID)
		m.report(t, run.ResolverServerID, doneReport(run.ID, AgentMirrorArtifacts{Source: "a", Paths: []string{"p1", "p2"}}))
		var others []string
		for _, id := range []string{m.both.ID, m.st.ID, m.st2.ID} {
			if id != run.ResolverServerID {
				others = append(others, id)
			}
		}
		if len(others) != 2 {
			t.Fatalf("fill targets = %v", others)
		}
		silent, busy := others[0], others[1]
		finish := func() {
			m.report(t, busy, AgentMirrorReport{Fills: []AgentMirrorFillResult{{RunID: run.ID, Source: "a", State: "done", Done: 2}}})
		}
		if doneFirst {
			// The busy fill is done, then the silent one stalls: the
			// last open fill stalls alone.
			finish()
			m.advance(mirrorPrefillStallAfter + time.Minute)
			m.svc.reconcileMirrorPrefill(m.e.ctx)
		} else {
			// The silent fill stalls while the busy one still progresses,
			// then the busy one is done.
			m.advance(5 * time.Hour)
			m.report(t, busy, AgentMirrorReport{Fills: []AgentMirrorFillResult{{RunID: run.ID, Source: "a", State: "running", Done: 1}}})
			m.advance(time.Hour + time.Minute)
			m.svc.reconcileMirrorPrefill(m.e.ctx)
			if cur := m.latest(t, prof.ID); cur.State != routing.MirrorPrefillFilling || fillOf(t, cur, silent).Code != mirrorCodePrefillStalled {
				t.Fatalf("after the stall: %+v", cur)
			}
			finish()
		}
		return m.latest(t, prof.ID), silent, busy
	}
	for _, doneFirst := range []bool{true, false} {
		cur, silent, busy := outcome(t, doneFirst)
		if cur.State != routing.MirrorPrefillDone || cur.Code != "" ||
			fillOf(t, cur, silent).State != mirrorFillFailed || fillOf(t, cur, silent).Code != mirrorCodePrefillStalled ||
			fillOf(t, cur, busy).State != mirrorFillDone {
			t.Fatalf("doneFirst=%v: run = %+v", doneFirst, cur)
		}
	}
}

func TestPrefillFillTargetGoneFailsAtOnce(t *testing.T) {
	m := newPrefillFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	prof := m.prefillProfile(t, "p", []string{"torch"}, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	// st serves a and resolves; both and st2 take fills; ai routes to all
	// three.
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	m.serve(t, m.both.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	m.serve(t, m.st2.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	m.caps(m.both.ID, false, true)
	m.caps(m.st2.ID, false, true)
	m.assign(t, m.ai.ID, prof.ID, false)
	routed := func() []string {
		t.Helper()
		doc := m.doc(t, m.ai.ID)
		if doc.Mirror == nil || len(doc.Mirror.Sources) != 1 {
			t.Fatalf("ai's mirror section = %+v", doc.Mirror)
		}
		ids := endpointIDs(doc.Mirror.Sources[0].Endpoints)
		slices.Sort(ids)
		return ids
	}
	if got, want := routed(), []string{m.both.ID, m.st.ID, m.st2.ID}; !slices.Equal(got, want) {
		t.Fatalf("ai routes to %v, want %v", got, want)
	}
	run := m.start(t, prof.ID)
	if run.ResolverServerID != m.st.ID {
		t.Fatalf("resolver = %s", run.ResolverServerID)
	}
	m.report(t, m.st.ID, doneReport(run.ID, AgentMirrorArtifacts{Source: "a", Paths: []string{"p"}}))
	// both loses mirror_serve: its fill fails on the hook of that flip.
	m.features[m.both.ID] = []string{AgentFeatureStorageRole, AgentFeatureMirrorClient}
	m.svc.NotifyMirrorDependents(m.e.ctx, m.both.ID)
	cur := m.latest(t, prof.ID)
	if f := fillOf(t, cur, m.both.ID); f.State != mirrorFillFailed || f.Code != mirrorCodeSourceUnknown {
		t.Fatalf("fill of a server without mirror_serve = %+v", f)
	}
	if f := fillOf(t, cur, m.st2.ID); f.State != mirrorFillQueued {
		t.Fatalf("other fill = %+v", f)
	}
	m.features[m.both.ID] = []string{AgentFeatureStorageRole, AgentFeatureMirrorServe}
	// st2 is deleted: its fill fails at once, the run ends, and ai's
	// document is republished without st2.
	m.notified = nil
	if _, err := m.svc.DeleteServer(m.e.ctx, m.system, m.st2.ID, false); err != nil {
		t.Fatalf("delete st2: %v", err)
	}
	cur = m.latest(t, prof.ID)
	if f := fillOf(t, cur, m.st2.ID); f.State != mirrorFillFailed || f.Code != mirrorCodeSourceUnknown || cur.State != routing.MirrorPrefillDone {
		t.Fatalf("run after the fill's server was deleted = %+v", cur)
	}
	if !slices.Contains(m.notified, m.ai.ID) {
		t.Fatalf("ai not republished after st2's delete: %v", m.notified)
	}
	// The other storage servers drop st2's peer key from their grants now,
	// not at their next poll.
	for _, id := range []string{m.st.ID, m.both.ID} {
		if !slices.Contains(m.notified, id) {
			t.Fatalf("%s not republished after st2's delete: %v", id, m.notified)
		}
	}
	if got, want := routed(), []string{m.both.ID, m.st.ID}; !slices.Equal(got, want) {
		t.Fatalf("ai routes to %v after st2's delete, want %v", got, want)
	}
	// The resolver is deleted: its run fails at once.
	run = m.start(t, prof.ID)
	if run.ResolverServerID != m.st.ID {
		t.Fatalf("resolver = %s", run.ResolverServerID)
	}
	m.notified = nil
	if _, err := m.svc.DeleteServer(m.e.ctx, m.system, m.st.ID, false); err != nil {
		t.Fatalf("delete st: %v", err)
	}
	if cur := m.latest(t, prof.ID); cur.ID != run.ID || cur.State != routing.MirrorPrefillFailed || cur.Code != mirrorCodeResolverLost {
		t.Fatalf("run after its resolver was deleted = %+v", cur)
	}
	if !slices.Contains(m.notified, m.ai.ID) {
		t.Fatalf("ai not republished after st's delete: %v", m.notified)
	}
	if got, want := routed(), []string{m.both.ID}; !slices.Equal(got, want) {
		t.Fatalf("ai routes to %v after st's delete, want %v", got, want)
	}
}

// TestPrefillEndFailsOpenFills pins that a filling run's end takes its open
// fills along with the run's code: a superseded run and an orphaned one
// (its profile deleted) alike.
func TestPrefillEndFailsOpenFills(t *testing.T) {
	m := newPrefillFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	prof := m.prefillProfile(t, "p", []string{"torch"}, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	m.serve(t, m.st2.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	m.caps(m.st2.ID, false, true)
	fill := func() MirrorPrefillRunDTO {
		t.Helper()
		run := m.latest(t, prof.ID)
		m.report(t, run.ResolverServerID, doneReport(run.ID, AgentMirrorArtifacts{Source: "a", Paths: []string{"p"}}))
		cur := m.latest(t, prof.ID)
		if cur.State != routing.MirrorPrefillFilling || fillOf(t, cur, m.st2.ID).State != mirrorFillQueued {
			t.Fatalf("run not filling: %+v", cur)
		}
		return cur
	}
	m.start(t, prof.ID)
	first := fill()
	m.notified = nil
	m.setPrefill(t, prof, "numpy")
	runs := m.runs(t, prof.ID)
	if runs[1].ID != first.ID || runs[1].Code != mirrorCodePrefillSuperseded {
		t.Fatalf("runs after a list change = %+v", runs)
	}
	if f := fillOf(t, runs[1], m.st2.ID); f.State != mirrorFillFailed || f.Code != mirrorCodePrefillSuperseded {
		t.Fatalf("fill of a superseded run = %+v", f)
	}
	if !slices.Contains(m.notified, m.st2.ID) || len(m.serveSection(t, m.st2.ID).Fills) != 0 {
		t.Fatalf("superseded fill still delivered (notified %v)", m.notified)
	}
	second := fill()
	// The profile goes (the store keeps its runs): the run fails
	// mirror.not_found and so does its fill.
	if err := m.e.routes.DeleteMirrorProfile(m.e.ctx, prof.ID); err != nil {
		t.Fatal(err)
	}
	m.svc.reconcileMirrorPrefill(m.e.ctx)
	stored, err := m.e.routes.MirrorPrefillRuns(m.e.ctx, prof.ID, 1)
	if err != nil || len(stored) != 1 || stored[0].ID != second.ID || stored[0].Code != ErrMirrorNotFound.Error() ||
		len(stored[0].Fills) != 1 || stored[0].Fills[0].State != mirrorFillFailed || stored[0].Fills[0].Code != ErrMirrorNotFound.Error() {
		t.Fatalf("orphaned run = %+v, %v", stored, err)
	}
	if len(m.serveSection(t, m.st2.ID).Fills) != 0 {
		t.Fatal("fill of an orphaned run still delivered")
	}
}

// A bare running result (the agent defers one its report has no room for)
// never wipes the stored entry results.
func TestPrefillDeferredResultKeepsResults(t *testing.T) {
	m := newPrefillFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	prof := m.prefillProfile(t, "p", []string{"torch", "numpy"}, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	run := m.start(t, prof.ID)
	m.report(t, m.st.ID, AgentMirrorReport{Prefill: []AgentMirrorPrefillResult{{
		RunID: run.ID, State: "running", Entries: []AgentMirrorPrefillEntryResult{{Index: 0, State: "ok"}, {Index: 1, State: "failed", Code: "mirror.prefill_no_wheel"}},
	}}})
	m.report(t, m.st.ID, AgentMirrorReport{Prefill: []AgentMirrorPrefillResult{{RunID: run.ID, State: "running"}}})
	if cur := m.latest(t, prof.ID); len(cur.Results) != 2 || cur.FailedEntries != 1 {
		t.Fatalf("results after a bare running report = %+v", cur.Results)
	}
}

// TestMirrorDeliveredWorkKeepsItsPlace pins the document budget's priority:
// a fill the document already carried keeps its place against a newer
// prefill run that would come first, and the run the budget holds back does
// not age toward the stall until a document carries it.
func TestMirrorDeliveredWorkKeepsItsPlace(t *testing.T) {
	m := newPrefillFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	small := m.prefillProfile(t, "small", []string{"torch"}, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	spec := "a" + strings.Repeat("b", maxMirrorPrefillSpecBytes-1)
	specs := make([]string, (230<<10)/maxMirrorPrefillSpecBytes)
	for i := range specs {
		specs[i] = spec
	}
	big := m.prefillProfile(t, "big", specs, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	// A 450 KiB fill on st, delivered by the next reconcile.
	if err := m.e.routes.CreateMirrorPrefillRun(m.e.ctx, routing.MirrorPrefillRun{
		ID: "mpfr_fill", ProfileID: small.ID, State: routing.MirrorPrefillFilling, TriggerKind: routing.MirrorPrefillTriggerManual,
		CreatedAt: m.tick, ProgressAt: &m.tick,
		Fills: []routing.MirrorPrefillFill{{ServerID: m.st.ID, SourceName: "a", HolderServerID: m.st2.ID, Paths: []string{strings.Repeat("y", 450<<10)}, State: mirrorFillQueued}},
	}); err != nil {
		t.Fatal(err)
	}
	m.svc.reconcileMirrorPrefill(m.e.ctx)
	if sec := m.serveSection(t, m.st.ID); len(sec.Fills) != 1 {
		t.Fatalf("fill not delivered: %+v", sec.Fills)
	}
	// The big run (about 230 KiB) would come first and push the fill out;
	// the delivered fill keeps its place and the run waits.
	run := m.start(t, big.ID)
	if run.ResolverServerID != m.st.ID {
		t.Fatalf("resolver = %s", run.ResolverServerID)
	}
	sec := m.serveSection(t, m.st.ID)
	if len(sec.Fills) != 1 || sec.Fills[0].RunID != "mpfr_fill" || len(sec.Prefill) != 0 {
		t.Fatalf("delivered fill lost its place: fills %d, prefill %v", len(sec.Fills), prefillRunIDs(sec))
	}
	// Past the window the delivered fill stalls (its run then ends by the
	// completion rule), while the held-back run is not stalled: it is
	// delivered now instead.
	m.advance(mirrorPrefillStallAfter + time.Hour)
	m.svc.reconcileMirrorPrefill(m.e.ctx)
	stored, err := m.e.routes.MirrorPrefillRuns(m.e.ctx, small.ID, 1)
	if err != nil || len(stored) != 1 || stored[0].State != routing.MirrorPrefillDone ||
		len(stored[0].Fills) != 1 || stored[0].Fills[0].State != mirrorFillFailed || stored[0].Fills[0].Code != mirrorCodePrefillStalled {
		t.Fatalf("stalled fill run = %+v, %v", stored, err)
	}
	if cur := m.latest(t, big.ID); cur.ID != run.ID || cur.State != routing.MirrorPrefillQueued {
		t.Fatalf("held-back run = %+v", cur)
	}
	if ids := prefillRunIDs(m.serveSection(t, m.st.ID)); !slices.Equal(ids, []string{run.ID}) {
		t.Fatalf("run not delivered once room freed: %v", ids)
	}
	// Its clock started at that delivery.
	m.advance(mirrorPrefillStallAfter - time.Minute)
	m.svc.reconcileMirrorPrefill(m.e.ctx)
	if cur := m.latest(t, big.ID); cur.State != routing.MirrorPrefillQueued {
		t.Fatalf("run inside its window = %+v", cur)
	}
	m.advance(2 * time.Minute)
	m.svc.reconcileMirrorPrefill(m.e.ctx)
	if cur := m.latest(t, big.ID); cur.State != routing.MirrorPrefillFailed || cur.Code != mirrorCodePrefillStalled {
		t.Fatalf("run past its window = %+v", cur)
	}
}

// TestCacheDeleteStalled pins mirror.delete_stalled: a delete its agent has
// not reported on for the window after its document carried it fails, a
// report restarts the window, and a delete the document bound holds back
// does not age.
func TestCacheDeleteStalled(t *testing.T) {
	m := newPrefillFixture(t)
	rec := &finishRecorder{Store: m.svc.routes}
	m.svc.routes = rec
	a := m.source(t, "a", "https://a.example.test/simple", "")
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	var ids []string
	for range maxMirrorDocDeletes + 1 {
		d, err := m.svc.DeleteMirrorCache(m.e.ctx, m.system, m.st.ID, "a", "", false)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, d.ID)
	}
	if sec := m.serveSection(t, m.st.ID); len(sec.CacheDeletes) != maxMirrorDocDeletes {
		t.Fatalf("deletes delivered = %d", len(sec.CacheDeletes))
	}
	// A report on the first one is its progress.
	m.advance(5 * time.Hour)
	m.report(t, m.st.ID, AgentMirrorReport{CacheDeletes: []AgentMirrorCacheDeleteResult{{ID: ids[0], State: "running"}}})
	m.advance(time.Hour + time.Minute)
	m.notified = nil
	m.svc.reconcileMirrorPrefill(m.e.ctx)
	if len(rec.finished) != maxMirrorDocDeletes-1 || slices.ContainsFunc(rec.finished, func(d routing.MirrorCacheDelete) bool {
		return d.ID == ids[0] || d.ID == ids[maxMirrorDocDeletes] || d.State != routing.MirrorCacheDeleteFailed || d.Code != mirrorCodeDeleteStalled
	}) {
		t.Fatalf("finished = %d %+v", len(rec.finished), rec.finished[:min(len(rec.finished), 2)])
	}
	if !slices.Equal(m.notified, []string{m.st.ID}) {
		t.Fatalf("notified %v", m.notified)
	}
	// The held-back one is delivered now, beside the reported one.
	sec := m.serveSection(t, m.st.ID)
	got := []string{}
	for _, d := range sec.CacheDeletes {
		got = append(got, d.ID)
	}
	if !slices.Equal(got, []string{ids[0], ids[maxMirrorDocDeletes]}) {
		t.Fatalf("deletes after the stall = %v", got)
	}
	m.advance(5 * time.Hour)
	m.svc.reconcileMirrorPrefill(m.e.ctx)
	if len(rec.finished) != maxMirrorDocDeletes {
		t.Fatalf("the reported delete did not stall alone: %d finished", len(rec.finished))
	}
	m.advance(time.Hour)
	m.svc.reconcileMirrorPrefill(m.e.ctx)
	if active, _ := m.e.routes.ActiveMirrorCacheDeletes(m.e.ctx); len(active) != 0 {
		t.Fatalf("active after every window = %+v", active)
	}
}

// TestCacheDeleteOfSourceNoLongerServed pins that a left-over cache stays
// deletable: a source the server stopped serving (and one the gateway no
// longer knows) is accepted while the server serves another source,
// delivered, and finished by the agent's report.
func TestCacheDeleteOfSourceNoLongerServed(t *testing.T) {
	m := newPrefillFixture(t)
	rec := &finishRecorder{Store: m.svc.routes}
	m.svc.routes = rec
	a := m.source(t, "a", "https://a.example.test/simple", "")
	b := m.source(t, "b", "https://b.example.test/simple", "")
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID}, StorageMirrorSourceRequest{SourceID: b.ID})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: b.ID})
	stopped, err := m.svc.DeleteMirrorCache(m.e.ctx, m.stCM, m.st.ID, "a", "", false)
	if err != nil {
		t.Fatalf("delete of a source no longer served: %v", err)
	}
	unknown, err := m.svc.DeleteMirrorCache(m.e.ctx, m.stCM, m.st.ID, "gone", "files/", false)
	if err != nil {
		t.Fatalf("delete of a source the gateway no longer knows: %v", err)
	}
	sec := m.serveSection(t, m.st.ID)
	if len(sec.Sources) != 1 || sec.Sources[0].Name != "b" || len(sec.CacheDeletes) != 2 ||
		sec.CacheDeletes[0] != (AgentMirrorCacheDeleteDTO{ID: stopped.ID, Source: "a"}) ||
		sec.CacheDeletes[1] != (AgentMirrorCacheDeleteDTO{ID: unknown.ID, Source: "gone", Prefix: "files/"}) {
		t.Fatalf("section = sources %+v, deletes %+v", sec.Sources, sec.CacheDeletes)
	}
	m.report(t, m.st.ID, AgentMirrorReport{CacheDeletes: []AgentMirrorCacheDeleteResult{
		{ID: stopped.ID, State: "done", Entries: 7, Bytes: 1 << 20}, {ID: unknown.ID, State: "done"},
	}})
	if len(rec.finished) != 2 || rec.finished[0].ID != stopped.ID || rec.finished[0].State != routing.MirrorCacheDeleteDone || rec.finished[0].Entries != 7 {
		t.Fatalf("finished = %+v", rec.finished)
	}
	if len(m.serveSection(t, m.st.ID).CacheDeletes) != 0 {
		t.Fatal("finished deletes still delivered")
	}
}

// TestMirrorDeliveryNeedsACarryingDocument pins the aging gate (ruling
// R-T13g) for a cache delete: created while its server's declaration is
// unknown (as after a gateway restart) it is delivered for aging at once,
// though the document carries no section for the unknown agent; a report in
// an unknown or empty state is no progress; and once the server is known to
// lack mirror_serve, the next reconcile fails it (mirror.source_unknown).
func TestMirrorDeliveryNeedsACarryingDocument(t *testing.T) {
	m := newPrefillFixture(t)
	rec := &finishRecorder{Store: m.svc.routes}
	m.svc.routes = rec
	a := m.source(t, "a", "https://a.example.test/simple", "")
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	delete(m.features, m.st.ID)
	d, err := m.svc.DeleteMirrorCache(m.e.ctx, m.system, m.st.ID, "a", "", false)
	if err != nil {
		t.Fatalf("delete while the declaration is unknown: %v", err)
	}
	stamped := func() *time.Time {
		t.Helper()
		dels, err := m.e.routes.ActiveMirrorCacheDeletes(m.e.ctx)
		if err != nil || len(dels) != 1 || dels[0].ID != d.ID {
			t.Fatalf("deletes = %+v, %v", dels, err)
		}
		return dels[0].ProgressAt
	}
	first := stamped()
	if first == nil {
		t.Fatal("delete of a server with an unknown declaration not delivered for aging")
	}
	if doc := m.doc(t, m.st.ID); doc.Storage != nil && doc.Storage.Mirror != nil {
		t.Fatalf("section for an unknown agent: %+v", doc.Storage.Mirror)
	}
	m.advance(time.Hour)
	m.report(t, m.st.ID, AgentMirrorReport{CacheDeletes: []AgentMirrorCacheDeleteResult{{ID: d.ID, State: ""}, {ID: d.ID, State: "paused"}}})
	if at := stamped(); !at.Equal(*first) {
		t.Fatalf("an unknown-state report moved the progress: %v -> %v", first, at)
	}
	// The declaration arrives without mirror_serve: the delete fails at
	// the next reconcile instead of waiting for the stall.
	m.features[m.st.ID] = []string{AgentFeatureStorageRole}
	m.notified = nil
	m.svc.reconcileMirrorPrefill(m.e.ctx)
	if len(rec.finished) != 1 || rec.finished[0].ID != d.ID || rec.finished[0].State != routing.MirrorCacheDeleteFailed || rec.finished[0].Code != mirrorCodeSourceUnknown {
		t.Fatalf("finished = %+v", rec.finished)
	}
	if active, _ := m.e.routes.ActiveMirrorCacheDeletes(m.e.ctx); len(active) != 0 {
		t.Fatalf("active = %+v", active)
	}
	if !slices.Equal(m.notified, []string{m.st.ID}) {
		t.Fatalf("notified %v", m.notified)
	}
}

// TestMirrorUnknownFeaturesWorkAges pins that a server whose mirror_serve
// declaration is unknown (the in-memory registry after a gateway restart,
// the agent offline) cannot block a profile: its fill stalls after the
// window, the run ends, and a manual start succeeds; its cache delete
// stalls alike.
func TestMirrorUnknownFeaturesWorkAges(t *testing.T) {
	m := newPrefillFixture(t)
	rec := &finishRecorder{Store: m.svc.routes}
	m.svc.routes = rec
	a := m.source(t, "a", "https://a.example.test/simple", "")
	prof := m.prefillProfile(t, "p", []string{"torch"}, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	m.serve(t, m.st2.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	m.caps(m.st2.ID, false, true)
	delete(m.features, m.st2.ID)
	run := m.start(t, prof.ID)
	if run.ResolverServerID != m.st.ID {
		t.Fatalf("resolver = %s", run.ResolverServerID)
	}
	m.report(t, m.st.ID, doneReport(run.ID, AgentMirrorArtifacts{Source: "a", Paths: []string{"p"}}))
	cur := m.latest(t, prof.ID)
	if cur.State != routing.MirrorPrefillFilling || fillOf(t, cur, m.st2.ID).State != mirrorFillQueued {
		t.Fatalf("run = %+v", cur)
	}
	d, err := m.svc.DeleteMirrorCache(m.e.ctx, m.system, m.st2.ID, "a", "", false)
	if err != nil {
		t.Fatalf("delete on a server with unknown features: %v", err)
	}
	m.advance(mirrorPrefillStallAfter - time.Minute)
	m.svc.reconcileMirrorPrefill(m.e.ctx)
	if cur := m.latest(t, prof.ID); cur.State != routing.MirrorPrefillFilling || len(rec.finished) != 0 {
		t.Fatalf("inside the window: run %+v, finished %+v", cur, rec.finished)
	}
	_, err = m.svc.StartMirrorPrefill(m.e.ctx, m.system, prof.ID)
	wantErr(t, "start inside the window", err, ErrMirrorPrefillRunning)
	m.advance(2 * time.Minute)
	m.svc.reconcileMirrorPrefill(m.e.ctx)
	cur = m.latest(t, prof.ID)
	if cur.State != routing.MirrorPrefillDone ||
		fillOf(t, cur, m.st2.ID).State != mirrorFillFailed || fillOf(t, cur, m.st2.ID).Code != mirrorCodePrefillStalled {
		t.Fatalf("run past the window = %+v", cur)
	}
	if len(rec.finished) != 1 || rec.finished[0].ID != d.ID || rec.finished[0].Code != mirrorCodeDeleteStalled {
		t.Fatalf("finished = %+v", rec.finished)
	}
	if fresh := m.start(t, prof.ID); fresh.ID == run.ID || fresh.State != routing.MirrorPrefillQueued {
		t.Fatalf("start after the stall = %+v", fresh)
	}
}

// A result names its entry by the type and spec of the run's list, stored
// with it, so it keeps naming the right package after the profile's list is
// edited (positions then point into a different list).
func TestPrefillResultKeepsItsSpecAfterListEdit(t *testing.T) {
	m := newPrefillFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	prof := m.prefillProfile(t, "p", []string{"torch==2.8.0", "legacy-pkg"}, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	run := m.start(t, prof.ID)
	m.report(t, run.ResolverServerID, AgentMirrorReport{Prefill: []AgentMirrorPrefillResult{{
		RunID: run.ID, State: "failed", Code: "mirror.prefill_resolve_failed",
		Entries: []AgentMirrorPrefillEntryResult{
			{Index: 0, State: "ok"},
			{Index: 1, State: "failed", Code: "mirror.prefill_no_wheel", Message: "sdist only"},
			{Index: 7, State: "failed"}, // past the run's list: no type or spec
		},
	}}})
	want := []MirrorPrefillResultDTO{
		{Position: 0, Type: "pypi", Spec: "torch==2.8.0", State: "ok"},
		{Position: 1, Type: "pypi", Spec: "legacy-pkg", State: "failed", Code: "mirror.prefill_no_wheel", Message: "sdist only"},
		{Position: 7, State: "failed"},
	}
	byID := func() MirrorPrefillRunDTO {
		t.Helper()
		for _, r := range m.runs(t, prof.ID) {
			if r.ID == run.ID {
				return r
			}
		}
		t.Fatalf("run %s gone", run.ID)
		return MirrorPrefillRunDTO{}
	}
	if got := byID().Results; !slices.Equal(got, want) {
		t.Fatalf("results = %+v, want %+v", got, want)
	}

	m.setPrefill(t, prof, "numpy", "torch==2.8.0")
	if got := byID().Results; !slices.Equal(got, want) {
		t.Fatalf("results after the list edit = %+v, want %+v", got, want)
	}
	raw, _ := json.Marshal(want[1])
	if !strings.Contains(string(raw), `"type":"pypi","spec":"legacy-pkg"`) {
		t.Fatalf("wire shape = %s", raw)
	}
}

// TestPrefillResultUsesTheRunSnapshot stores a list change straight in the
// store, as a profile update whose supersede then fails leaves it: the run
// stays active under the changed list. Its results and its resolver document
// still name the entries the run started with.
func TestPrefillResultUsesTheRunSnapshot(t *testing.T) {
	m := newPrefillFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	prof := m.prefillProfile(t, "p", []string{"torch==2.8.0", "legacy-pkg"}, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	run := m.start(t, prof.ID)

	profiles, err := m.e.routes.MirrorProfiles(m.e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(profiles, func(p routing.MirrorProfile) bool { return p.ID == prof.ID })
	if i < 0 {
		t.Fatalf("profile %s gone", prof.ID)
	}
	changed := profiles[i]
	changed.Prefill = []routing.MirrorPrefillEntry{{Type: "pypi", Spec: "numpy"}, {Type: "pypi", Spec: "scipy"}, {Type: "pypi", Spec: "extra"}}
	if err := m.e.routes.UpdateMirrorProfile(m.e.ctx, changed); err != nil {
		t.Fatal(err)
	}

	var docEntries []AgentMirrorPrefillEntryDTO
	if sec := m.serveSection(t, run.ResolverServerID); sec != nil {
		for _, r := range sec.Prefill {
			if r.RunID == run.ID {
				docEntries = r.Entries
			}
		}
	}
	wantDoc := []AgentMirrorPrefillEntryDTO{{Index: 0, Type: "pypi", Spec: "torch==2.8.0"}, {Index: 1, Type: "pypi", Spec: "legacy-pkg"}}
	if !slices.Equal(docEntries, wantDoc) {
		t.Fatalf("resolver document entries = %+v, want %+v", docEntries, wantDoc)
	}

	m.report(t, run.ResolverServerID, AgentMirrorReport{Prefill: []AgentMirrorPrefillResult{{
		RunID: run.ID, State: "failed", Code: "mirror.prefill_resolve_failed",
		Entries: []AgentMirrorPrefillEntryResult{
			{Index: 0, State: "ok"},
			{Index: 1, State: "failed", Code: "mirror.prefill_no_wheel"},
			{Index: 2, State: "failed"}, // in the changed list, past the run's
		},
	}}})
	want := []MirrorPrefillResultDTO{
		{Position: 0, Type: "pypi", Spec: "torch==2.8.0", State: "ok"},
		{Position: 1, Type: "pypi", Spec: "legacy-pkg", State: "failed", Code: "mirror.prefill_no_wheel"},
		{Position: 2, State: "failed"},
	}
	for _, r := range m.runs(t, prof.ID) {
		if r.ID == run.ID {
			if !slices.Equal(r.Results, want) {
				t.Fatalf("results = %+v, want %+v", r.Results, want)
			}
			return
		}
	}
	t.Fatalf("run %s gone", run.ID)
}

// TestMirrorReadsHideServersTheCallerCannotSee: a manager of one storage
// server reads the mirror's sources, profiles and runs without learning the
// id or name of any server they cannot view (the portal's no-leak rule);
// system scope still sees every server.
func TestMirrorReadsHideServersTheCallerCannotSee(t *testing.T) {
	m := newPrefillFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	prof := m.prefillProfile(t, "p", []string{"torch"}, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	m.serve(t, m.st2.ID, true, StorageMirrorSourceRequest{SourceID: a.ID, Priority: 1})
	m.assign(t, m.both.ID, prof.ID, false)
	m.assign(t, m.ai2.ID, prof.ID, false)
	if err := m.e.routes.CreateMirrorPrefillRun(m.e.ctx, routing.MirrorPrefillRun{
		ID: "mpfr_hidden", ProfileID: prof.ID, ResolverServerID: m.st2.ID, State: routing.MirrorPrefillDone,
		TriggerKind: routing.MirrorPrefillTriggerManual, CreatedAt: m.e.now,
		Fills: []routing.MirrorPrefillFill{
			{ServerID: m.st.ID, SourceName: "a", HolderServerID: m.st2.ID, Paths: []string{"p"}, State: mirrorFillDone, Done: 1},
			{ServerID: m.st2.ID, SourceName: "a", HolderServerID: m.st.ID, Paths: []string{"p"}, State: mirrorFillDone, Done: 1},
		},
	}); err != nil {
		t.Fatal(err)
	}
	ctx := m.e.ctx
	sources, err := m.svc.MirrorSources(ctx, m.stCM)
	if err != nil {
		t.Fatal(err)
	}
	profiles, err := m.svc.MirrorProfiles(ctx, m.stCM)
	if err != nil {
		t.Fatal(err)
	}
	runs, err := m.svc.MirrorPrefillRuns(ctx, m.stCM, prof.ID)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal([]any{sources, profiles, runs})
	for _, hidden := range []string{m.st2.ID, m.ai2.ID} {
		if strings.Contains(string(raw), hidden) {
			t.Fatalf("storage manager learns %s: %s", hidden, raw)
		}
	}
	if !slices.Equal(sources[0].ServedBy, []MirrorServedByDTO{{ServerID: m.st.ID, Name: m.st.Name}}) {
		t.Fatalf("served_by = %+v", sources[0].ServedBy)
	}
	if !slices.Equal(profiles[0].AssignedServers, []MirrorServerRefDTO{{ServerID: m.both.ID, Name: m.both.Name}}) {
		t.Fatalf("assigned = %+v", profiles[0].AssignedServers)
	}
	run := runs[0]
	if run.ResolverServerID != "" || run.ResolverName != "" || len(run.Fills) != 2 {
		t.Fatalf("run = %+v", run)
	}
	if f := run.Fills[0]; f.ServerID != m.st.ID || f.Name != m.st.Name || f.HolderServerID != "" || f.Done != 1 {
		t.Fatalf("visible fill = %+v", f)
	}
	if f := run.Fills[1]; f.ServerID != "" || f.Name != "" || f.HolderServerID != m.st.ID || f.Done != 1 {
		t.Fatalf("hidden fill = %+v", f)
	}

	// System scope sees every server.
	all, err := m.svc.MirrorPrefillRuns(ctx, m.system, prof.ID)
	if err != nil || all[0].ResolverServerID != m.st2.ID || all[0].ResolverName != m.st2.Name || all[0].Fills[1].ServerID != m.st2.ID {
		t.Fatalf("system runs = %+v, %v", all, err)
	}
	sysSources, err := m.svc.MirrorSources(ctx, m.system)
	if err != nil || len(sysSources[0].ServedBy) != 2 {
		t.Fatalf("system sources = %+v, %v", sysSources, err)
	}

	// An AI server's client report names each source's active storage
	// server; one the caller may not see reads blank.
	m.svc.noteMirrorCaps(m.both.ID, nil, &MirrorClientCaps{Sources: []MirrorSourceStatus{
		{Name: "a", State: "ok", ActiveServerID: m.st.ID},
		{Name: "b", State: "ok", ActiveServerID: m.st2.ID},
	}})
	sm, err := m.svc.ServerMirror(ctx, m.stCM, m.both.ID)
	if err != nil || sm.Client == nil || len(sm.Client.Sources) != 2 {
		t.Fatalf("server mirror = %+v, %v", sm, err)
	}
	if got := sm.Client.Sources; got[0].ActiveServerID != m.st.ID || got[1].ActiveServerID != "" || got[1].State != "ok" {
		t.Fatalf("client sources = %+v, want st2 blanked", got)
	}
	sysSM, err := m.svc.ServerMirror(ctx, m.system, m.both.ID)
	if err != nil || sysSM.Client.Sources[1].ActiveServerID != m.st2.ID {
		t.Fatalf("system server mirror = %+v, %v", sysSM.Client, err)
	}
}

// hfFilesCaps sets a server's in-memory mirror block with the huggingface and
// files types only: no prefill tool reported at all.
func (m *prefillFixture) hfFilesCaps(serverID string) {
	m.svc.noteMirrorCaps(serverID, &MirrorCaps{
		Types: []MirrorTypeDTO{mirrorHFTypeDTO(), mirrorFilesTypeDTO()}, Internet: true, Tools: map[string]bool{}, Usage: []MirrorSourceUsage{},
	}, nil)
}

// hfFilesProfile creates an hf and a github source and a profile prefilling
// one entry of each.
func (m *prefillFixture) hfFilesProfile(t *testing.T) (hf, gh MirrorSourceDTO, prof MirrorProfileDTO) {
	t.Helper()
	var err error
	if hf, err = m.svc.CreateMirrorSource(m.e.ctx, m.system, MirrorSourceRequest{Name: "hf", Type: "huggingface", Config: map[string]string{"base_url": "https://huggingface.co"}, RedirectHosts: []string{"*.hf.co"}}); err != nil {
		t.Fatal(err)
	}
	if gh, err = m.svc.CreateMirrorSource(m.e.ctx, m.system, MirrorSourceRequest{Name: "github", Type: "files", Config: map[string]string{"base_url": "https://github.com"}}); err != nil {
		t.Fatal(err)
	}
	prof, err = m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{
		Name:    "models",
		Sources: []MirrorProfileSourceRequest{{SourceID: hf.ID, Primary: true}, {SourceID: gh.ID, Primary: true}},
		Prefill: []MirrorPrefillEntryDTO{
			{Type: "huggingface", Spec: `{"repo":"org/m","include":["*.json"]}`},
			{Type: "files", Spec: `{"url":"https://github.com/o/r/releases/download/v1/x"}`},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return hf, gh, prof
}

// A server reporting the huggingface and files types, which name no prefill
// tool, can resolve their entries: only a type's named tool must be usable.
func TestResolverForHFAndFilesNeedsNoTool(t *testing.T) {
	m := newPrefillFixture(t)
	m.hfFilesCaps(m.st.ID)
	hf, gh, prof := m.hfFilesProfile(t)
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: hf.ID}, StorageMirrorSourceRequest{SourceID: gh.ID})
	in, err := m.svc.loadMirrorDocInputs(m.e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := in.st.profile(prof.ID)
	srv, ok, err := m.svc.chooseMirrorResolver(m.e.ctx, in, p)
	if err != nil || !ok || srv.ID != m.st.ID {
		t.Fatalf("resolver = %q, %v, %v; want %s", srv.ID, ok, err, m.st.ID)
	}
}

// A running report whose artifact path count grew past the run's last seen
// count is progress: a long Hugging Face entry reports files, not entry
// results, and must not stall.
func TestRunningArtifactGrowthIsProgress(t *testing.T) {
	m := newPrefillFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	prof := m.prefillProfile(t, "p", []string{"torch==2.8.0"}, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	run := m.start(t, prof.ID)
	progressAt := func() time.Time {
		t.Helper()
		runs, err := m.e.routes.ActiveMirrorPrefillRuns(m.e.ctx)
		if err != nil || len(runs) != 1 || runs[0].ProgressAt == nil {
			t.Fatalf("active runs = %+v, %v", runs, err)
		}
		return *runs[0].ProgressAt
	}
	running := func(n int) AgentMirrorReport {
		paths := make([]string, n)
		for i := range paths {
			paths[i] = fmt.Sprintf("files/f%d", i)
		}
		return AgentMirrorReport{Prefill: []AgentMirrorPrefillResult{{
			RunID: run.ID, State: "running", Entries: []AgentMirrorPrefillEntryResult{},
			Artifacts: []AgentMirrorArtifacts{{Source: "a", Paths: paths}},
		}}}
	}
	m.report(t, m.st.ID, running(3))
	first := progressAt()
	m.report(t, m.st.ID, running(5))
	second := progressAt()
	if !second.After(first) {
		t.Fatalf("5 paths after 3: progress %v, was %v", second, first)
	}
	m.report(t, m.st.ID, running(5))
	if third := progressAt(); !third.Equal(second) {
		t.Fatalf("5 paths again: progress moved to %v from %v", third, second)
	}
	// The resolver restarted the run and counts from scratch: a drop is no
	// progress, but the next rise above the new count is (not only one past
	// the old maximum).
	m.report(t, m.st.ID, running(1))
	if got := progressAt(); !got.Equal(second) {
		t.Fatalf("1 path after 5: progress moved to %v", got)
	}
	m.report(t, m.st.ID, running(2))
	if got := progressAt(); !got.After(second) {
		t.Fatalf("2 paths after a drop to 1: progress %v, was %v", got, second)
	}
	// Ending the run forgets its count.
	m.report(t, m.st.ID, AgentMirrorReport{Prefill: []AgentMirrorPrefillResult{{RunID: run.ID, State: "failed", Code: "mirror.prefill_failed", Entries: []AgentMirrorPrefillEntryResult{}}}})
	m.svc.mirror.prefillMu.Lock()
	_, kept := m.svc.mirror.prefillPaths[run.ID]
	m.svc.mirror.prefillMu.Unlock()
	if kept {
		t.Fatal("the ended run's path count is kept")
	}
}
