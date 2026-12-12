// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"op-ai-gateway/internal/routing"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// mirrorPypiType is the pypi descriptor as the agent's adapter reports it.
func mirrorPypiType(version int) MirrorTypeDTO {
	return MirrorTypeDTO{
		Type: "pypi", AdapterVersion: version, Tool: "uv",
		ConfigFields: []MirrorFieldDTO{{Name: "index_url", Kind: "url", Required: true}},
		TargetFields: []MirrorFieldDTO{
			{Name: "platform", Kind: "enum", Required: true, Enum: []string{"linux-x86_64", "linux-aarch64"}},
			{Name: "python_version", Kind: "pattern", Required: true, Pattern: `^3\.[0-9]{1,2}$`},
			{Name: "manylinux", Kind: "enum", Enum: []string{"2_17", "2_28", "2_34", "2_40"}, Default: "2_28"},
		},
		Presets: []MirrorPresetDTO{{Name: "pypi", Config: map[string]string{"index_url": "https://pypi.org/simple"}, RedirectHosts: []string{"files.pythonhosted.org"}}},
	}
}

type mirrorFixture struct {
	accessFixture
	svc      *Service
	features fakeAgentFeatures
	notified []string
}

func newMirrorFixture(t *testing.T) *mirrorFixture {
	t.Helper()
	f := newAccessFixture(t)
	m := &mirrorFixture{accessFixture: f, svc: f.e.svc}
	m.svc.settingsVolatile = true
	m.features = fakeAgentFeatures{
		f.st.ID:   {AgentFeatureStorageRole, AgentFeatureMirrorServe},
		f.both.ID: {AgentFeatureStorageRole, AgentFeatureMirrorServe, AgentFeatureMirrorClient},
		f.ai.ID:   {AgentFeatureMirrorClient},
	}
	m.svc.agentFeatures = m.features
	m.svc.SetTransferDocumentChangedHook(func(id string) { m.notified = append(m.notified, id) })
	m.reportServe(t, f.st.ID, mirrorPypiType(1))
	return m
}

// reportServe stores a mirror capability block for serverID, as Task 12's
// ingestion does.
func (m *mirrorFixture) reportServe(t *testing.T, serverID string, types ...MirrorTypeDTO) {
	t.Helper()
	raw, err := json.Marshal(MirrorCaps{Types: types, Internet: true, Tools: map[string]bool{"uv": true}, Usage: []MirrorSourceUsage{}})
	if err != nil {
		t.Fatal(err)
	}
	js := string(raw)
	if err := m.e.routes.UpsertTransferCapabilities(m.e.ctx, serverID, nil, nil, &js, nil, m.e.now); err != nil {
		t.Fatal(err)
	}
}

func (m *mirrorFixture) reportClient(t *testing.T, serverID string, caps MirrorClientCaps) {
	t.Helper()
	raw, err := json.Marshal(caps)
	if err != nil {
		t.Fatal(err)
	}
	js := string(raw)
	if err := m.e.routes.UpsertTransferCapabilities(m.e.ctx, serverID, nil, nil, nil, &js, m.e.now); err != nil {
		t.Fatal(err)
	}
}

func (m *mirrorFixture) source(t *testing.T, name, url, group string) MirrorSourceDTO {
	t.Helper()
	dto, err := m.svc.CreateMirrorSource(m.e.ctx, m.system, MirrorSourceRequest{
		Name: name, Type: "pypi", Config: map[string]string{"index_url": url}, VariantGroup: group,
	})
	if err != nil {
		t.Fatalf("create source %s: %v", name, err)
	}
	return dto
}

func pypiTarget() map[string]string {
	return map[string]string{"platform": "linux-x86_64", "python_version": "3.12"}
}

func (m *mirrorFixture) profile(t *testing.T, name string, sources ...MirrorProfileSourceRequest) MirrorProfileDTO {
	t.Helper()
	dto, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{Name: name, Target: pypiTarget(), Sources: sources})
	if err != nil {
		t.Fatalf("create profile %s: %v", name, err)
	}
	return dto
}

func (m *mirrorFixture) identity(t *testing.T, serverID, kind string) (routing.MirrorIdentity, bool) {
	t.Helper()
	ids, err := m.e.routes.MirrorIdentities(m.e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if id.ServerID == serverID && id.Kind == kind {
			return id, true
		}
	}
	return routing.MirrorIdentity{}, false
}

func (m *mirrorFixture) keyHash(t *testing.T, id routing.MirrorIdentity) string {
	t.Helper()
	plain, err := m.svc.openSecret(id.KeySealed)
	if err != nil {
		t.Fatal(err)
	}
	if len(plain) != 64 {
		t.Fatalf("key length = %d, want 64 hex chars", len(plain))
	}
	sum := sha256.Sum256([]byte(plain))
	return hex.EncodeToString(sum[:])
}

// wantMirrorRefErr asserts a request body's reference to a missing source or
// profile: mirror.config_invalid (a 400, unlike a missing id in the path),
// with the reference named in the message.
func wantMirrorRefErr(t *testing.T, what string, err error, ref string) {
	t.Helper()
	if !errors.Is(err, ErrMirrorConfigInvalid) || errors.Is(err, ErrMirrorNotFound) || !strings.Contains(err.Error(), ref) {
		t.Fatalf("%s = %v, want %v naming %q", what, err, ErrMirrorConfigInvalid, ref)
	}
}

func TestMirrorConfigRequiresSystem(t *testing.T) {
	m := newMirrorFixture(t)
	src := m.source(t, "pypi", "https://pypi.org/simple", "")
	prof := m.profile(t, "base", MirrorProfileSourceRequest{SourceID: src.ID, Primary: true})
	none := ""
	for name, p := range m.principals() {
		if name == "system" {
			continue
		}
		ctx := m.e.ctx
		_, err := m.svc.CreateMirrorSource(ctx, p, MirrorSourceRequest{Name: "x", Type: "pypi", Config: map[string]string{"index_url": "https://x.example"}})
		wantErr(t, name+" create source", err, ErrPrincipalForbidden)
		_, err = m.svc.UpdateMirrorSource(ctx, p, src.ID, MirrorSourceRequest{Name: "pypi", Type: "pypi", Config: map[string]string{"index_url": "https://x.example"}})
		wantErr(t, name+" update source", err, ErrPrincipalForbidden)
		wantErr(t, name+" delete source", m.svc.DeleteMirrorSource(ctx, p, src.ID), ErrPrincipalForbidden)
		_, err = m.svc.CreateMirrorProfile(ctx, p, MirrorProfileRequest{Name: "p2"})
		wantErr(t, name+" create profile", err, ErrPrincipalForbidden)
		_, err = m.svc.UpdateMirrorProfile(ctx, p, prof.ID, MirrorProfileRequest{Name: "p2"})
		wantErr(t, name+" update profile", err, ErrPrincipalForbidden)
		wantErr(t, name+" delete profile", m.svc.DeleteMirrorProfile(ctx, p, prof.ID), ErrPrincipalForbidden)
		_, err = m.svc.PutStorageMirror(ctx, p, m.st.ID, StorageMirrorRequest{})
		wantErr(t, name+" put storage mirror", err, ErrPrincipalForbidden)
		_, err = m.svc.PutServerMirror(ctx, p, m.ai.ID, ServerMirrorRequest{ProfileID: &none})
		wantErr(t, name+" put server mirror", err, ErrPrincipalForbidden)
		wantErr(t, name+" rotate", m.svc.RotateServerMirrorKey(ctx, p, m.ai.ID), ErrPrincipalForbidden)
	}
	// Reads: types, sources and profiles are open to system and storage
	// managers only.
	readers := map[string]bool{"system": true, "owner": true, "stCM": true, "bothCM": true}
	for name, p := range m.principals() {
		var want error
		if !readers[name] {
			want = ErrPrincipalForbidden
		}
		_, err := m.svc.MirrorTypes(m.e.ctx, p)
		wantErr(t, name+" types", err, want)
		_, err = m.svc.MirrorSources(m.e.ctx, p)
		wantErr(t, name+" sources", err, want)
		_, err = m.svc.MirrorProfiles(m.e.ctx, p)
		wantErr(t, name+" profiles", err, want)
	}
}

func TestCreateSourceValidatesAgainstDescriptor(t *testing.T) {
	m := newMirrorFixture(t)
	create := func(req MirrorSourceRequest) error {
		_, err := m.svc.CreateMirrorSource(m.e.ctx, m.system, req)
		return err
	}
	base := func() MirrorSourceRequest {
		return MirrorSourceRequest{Name: "pypi", Type: "pypi", Config: map[string]string{"index_url": "https://pypi.org/simple"}}
	}
	cases := []struct {
		what string
		edit func(*MirrorSourceRequest)
		want error
	}{
		{"missing index_url", func(r *MirrorSourceRequest) { r.Config = map[string]string{} }, ErrMirrorConfigInvalid},
		{"blank index_url", func(r *MirrorSourceRequest) { r.Config["index_url"] = " " }, ErrMirrorConfigInvalid},
		{"http url", func(r *MirrorSourceRequest) { r.Config["index_url"] = "http://pypi.org/simple" }, ErrMirrorConfigInvalid},
		{"userinfo", func(r *MirrorSourceRequest) { r.Config["index_url"] = "https://u:p@pypi.org/simple" }, ErrMirrorConfigInvalid},
		{"query", func(r *MirrorSourceRequest) { r.Config["index_url"] = "https://pypi.org/simple?x=1" }, ErrMirrorConfigInvalid},
		{"bare query mark", func(r *MirrorSourceRequest) { r.Config["index_url"] = "https://pypi.org/simple?" }, ErrMirrorConfigInvalid},
		{"fragment", func(r *MirrorSourceRequest) { r.Config["index_url"] = "https://pypi.org/simple#a" }, ErrMirrorConfigInvalid},
		{"relative", func(r *MirrorSourceRequest) { r.Config["index_url"] = "/simple" }, ErrMirrorConfigInvalid},
		{"unknown config key", func(r *MirrorSourceRequest) { r.Config["mode"] = "x" }, ErrMirrorConfigInvalid},
		{"unknown type", func(r *MirrorSourceRequest) { r.Type = "apt" }, ErrMirrorTypeUnknown},
		{"redirect host with scheme", func(r *MirrorSourceRequest) { r.RedirectHosts = []string{"https://files.example"} }, ErrMirrorConfigInvalid},
		{"redirect host with port", func(r *MirrorSourceRequest) { r.RedirectHosts = []string{"files.example:443"} }, ErrMirrorConfigInvalid},
		{"redirect host blank", func(r *MirrorSourceRequest) { r.RedirectHosts = []string{""} }, ErrMirrorConfigInvalid},
		{"too many redirect hosts", func(r *MirrorSourceRequest) {
			for i := range 17 {
				r.RedirectHosts = append(r.RedirectHosts, "h"+strings.Repeat("x", i)+".example")
			}
		}, ErrMirrorConfigInvalid},
		{"variant group invalid", func(r *MirrorSourceRequest) { r.VariantGroup = "Py Torch" }, ErrMirrorConfigInvalid},
	}
	for _, c := range cases {
		req := base()
		c.edit(&req)
		wantErr(t, c.what, create(req), c.want)
	}
	// A server that no longer declares mirror_serve does not count: its type
	// is unknown.
	m.features[m.st.ID] = []string{AgentFeatureStorageRole}
	wantErr(t, "type of a server without mirror_serve", create(base()), ErrMirrorTypeUnknown)
	m.features[m.st.ID] = []string{AgentFeatureStorageRole, AgentFeatureMirrorServe}

	req := base()
	req.RedirectHosts = []string{"Files.PythonHosted.org", "files.pythonhosted.org"}
	req.VariantGroup = "pypi-main"
	dto, err := m.svc.CreateMirrorSource(m.e.ctx, m.system, req)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(dto.ID, "msrc_") || dto.Name != "pypi" || dto.Config["index_url"] != "https://pypi.org/simple" ||
		!slices.Equal(dto.RedirectHosts, []string{"files.pythonhosted.org"}) || dto.VariantGroup != "pypi-main" || len(dto.ServedBy) != 0 || dto.ServedBy == nil {
		t.Fatalf("created = %+v", dto)
	}
}

func TestSourceNameRules(t *testing.T) {
	m := newMirrorFixture(t)
	create := func(name string) error {
		_, err := m.svc.CreateMirrorSource(m.e.ctx, m.system, MirrorSourceRequest{Name: name, Type: "pypi", Config: map[string]string{"index_url": "https://pypi.org/simple"}})
		return err
	}
	for _, name := range []string{"pypi", "pytorch-cu128", "a", "0", "x-", strings.Repeat("a", 32)} {
		wantErr(t, "valid name "+name, create(name), nil)
	}
	for _, name := range []string{"", "-x", "Pypi", "a_b", "a.b", "a b", strings.Repeat("a", 33), "v1", "r", "files"} {
		wantErr(t, "invalid name "+name, create(name), ErrMirrorNameInvalid)
	}
	wantErr(t, "duplicate", create("pypi"), ErrMirrorNameTaken)
	list, err := m.svc.MirrorSources(m.e.ctx, m.system)
	if err != nil {
		t.Fatal(err)
	}
	var a MirrorSourceDTO
	for _, s := range list {
		if s.Name == "a" {
			a = s
		}
	}
	_, err = m.svc.UpdateMirrorSource(m.e.ctx, m.system, a.ID, MirrorSourceRequest{Name: "pypi", Type: "pypi", Config: map[string]string{"index_url": "https://pypi.org/simple"}})
	wantErr(t, "rename to a taken name", err, ErrMirrorNameTaken)
	_, err = m.svc.UpdateMirrorSource(m.e.ctx, m.system, a.ID, MirrorSourceRequest{Name: "files", Type: "pypi", Config: map[string]string{"index_url": "https://pypi.org/simple"}})
	wantErr(t, "rename to a reserved name", err, ErrMirrorNameInvalid)
	_, err = m.svc.UpdateMirrorSource(m.e.ctx, m.system, "msrc_missing", MirrorSourceRequest{Name: "zz", Type: "pypi", Config: map[string]string{"index_url": "https://pypi.org/simple"}})
	wantErr(t, "update unknown", err, ErrMirrorNotFound)
}

func TestProfileVariantConflict(t *testing.T) {
	m := newMirrorFixture(t)
	pypi := m.source(t, "pypi", "https://pypi.org/simple", "")
	cu126 := m.source(t, "pytorch-cu126", "https://download.pytorch.org/whl/cu126", "pytorch")
	cu128 := m.source(t, "pytorch-cu128", "https://download.pytorch.org/whl/cu128", "pytorch")
	create := func(srcs ...MirrorProfileSourceRequest) error {
		_, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{Name: "p", Target: pypiTarget(), Sources: srcs})
		return err
	}
	wantErr(t, "two of one variant group", create(
		MirrorProfileSourceRequest{SourceID: pypi.ID, Primary: true},
		MirrorProfileSourceRequest{SourceID: cu126.ID}, MirrorProfileSourceRequest{SourceID: cu128.ID},
	), ErrMirrorProfileConflict)
	wantErr(t, "a source twice", create(
		MirrorProfileSourceRequest{SourceID: pypi.ID, Primary: true}, MirrorProfileSourceRequest{SourceID: pypi.ID},
	), ErrMirrorProfileConflict)
	wantMirrorRefErr(t, "unknown profile source", create(MirrorProfileSourceRequest{SourceID: "msrc_missing", Primary: true}), "msrc_missing")
	prof := m.profile(t, "ok", MirrorProfileSourceRequest{SourceID: pypi.ID, Primary: true}, MirrorProfileSourceRequest{SourceID: cu128.ID})
	// A source update that moves pypi into the group of another source of
	// the profile is checked against the profiles that hold it.
	upd := MirrorSourceRequest{Name: "pypi", Type: "pypi", Config: map[string]string{"index_url": "https://pypi.org/simple"}, VariantGroup: "pytorch"}
	_, err := m.svc.UpdateMirrorSource(m.e.ctx, m.system, pypi.ID, upd)
	wantErr(t, "source update creating a conflict in "+prof.Name, err, ErrMirrorProfileConflict)
}

func TestProfilePrimaryRequired(t *testing.T) {
	m := newMirrorFixture(t)
	pypi := m.source(t, "pypi", "https://pypi.org/simple", "")
	cu128 := m.source(t, "pytorch-cu128", "https://download.pytorch.org/whl/cu128", "pytorch")
	create := func(srcs ...MirrorProfileSourceRequest) (MirrorProfileDTO, error) {
		return m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{Name: "p", Target: pypiTarget(), Sources: srcs})
	}
	_, err := create(MirrorProfileSourceRequest{SourceID: pypi.ID}, MirrorProfileSourceRequest{SourceID: cu128.ID})
	wantErr(t, "no primary", err, ErrMirrorProfilePrimary)
	_, err = create(MirrorProfileSourceRequest{SourceID: pypi.ID, Primary: true}, MirrorProfileSourceRequest{SourceID: cu128.ID, Primary: true})
	wantErr(t, "two primaries", err, ErrMirrorProfilePrimary)
	dto, err := create(MirrorProfileSourceRequest{SourceID: cu128.ID}, MirrorProfileSourceRequest{SourceID: pypi.ID, Primary: true})
	if err != nil {
		t.Fatal(err)
	}
	want := []MirrorProfileSourceDTO{
		{SourceID: cu128.ID, Name: "pytorch-cu128", Type: "pypi"},
		{SourceID: pypi.ID, Name: "pypi", Type: "pypi", Primary: true},
	}
	if !strings.HasPrefix(dto.ID, "mprf_") || !slices.Equal(dto.Sources, want) || dto.AssignedServers == nil || dto.Prefill == nil {
		t.Fatalf("profile = %+v", dto)
	}
	// A profile without pypi sources needs no primary.
	if _, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{Name: "empty"}); err != nil {
		t.Fatalf("empty profile: %v", err)
	}
}

func TestProfileTargetDefaults(t *testing.T) {
	m := newMirrorFixture(t)
	pypi := m.source(t, "pypi", "https://pypi.org/simple", "")
	srcs := []MirrorProfileSourceRequest{{SourceID: pypi.ID, Primary: true}}
	dto, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{Name: "p", Target: pypiTarget(), Sources: srcs})
	if err != nil {
		t.Fatal(err)
	}
	if dto.Target["manylinux"] != "2_28" || dto.Target["platform"] != "linux-x86_64" || dto.Target["python_version"] != "3.12" || len(dto.Target) != 3 {
		t.Fatalf("target = %v", dto.Target)
	}
	stored, err := m.e.routes.MirrorProfiles(m.e.ctx)
	if err != nil || len(stored) != 1 || stored[0].Target["manylinux"] != "2_28" {
		t.Fatalf("stored = %+v, %v", stored, err)
	}
	bad := []map[string]string{
		{"platform": "windows-x86_64", "python_version": "3.12"},
		{"platform": "linux-x86_64"},
		{"platform": "linux-x86_64", "python_version": "3.12a"},
		{"platform": "linux-x86_64", "python_version": "3.12", "manylinux": "2_99"},
		{"platform": "linux-x86_64", "python_version": "3.12", "distro": "noble"},
	}
	for i, target := range bad {
		_, err := m.svc.UpdateMirrorProfile(m.e.ctx, m.system, dto.ID, MirrorProfileRequest{Name: "p", Target: target, Sources: srcs})
		wantErr(t, "bad target "+string(rune('0'+i)), err, ErrMirrorProfileTargetInvalid)
	}
	// Prefill entries: bounded, of the profile's types.
	prefill := func(entries ...MirrorPrefillEntryDTO) error {
		_, err := m.svc.UpdateMirrorProfile(m.e.ctx, m.system, dto.ID, MirrorProfileRequest{Name: "p", Target: pypiTarget(), Sources: srcs, Prefill: entries})
		return err
	}
	wantErr(t, "prefill of another type", prefill(MirrorPrefillEntryDTO{Type: "apt", Spec: "curl"}), ErrMirrorConfigInvalid)
	wantErr(t, "prefill spec too long", prefill(MirrorPrefillEntryDTO{Type: "pypi", Spec: strings.Repeat("a", 4097)}), ErrMirrorConfigInvalid)
	wantErr(t, "prefill spec blank", prefill(MirrorPrefillEntryDTO{Type: "pypi", Spec: " "}), ErrMirrorConfigInvalid)
	wantErr(t, "prefill spec with a newline", prefill(MirrorPrefillEntryDTO{Type: "pypi", Spec: "torch\n--index-url https://evil.example"}), ErrMirrorConfigInvalid)
	wantErr(t, "prefill spec with a CR", prefill(MirrorPrefillEntryDTO{Type: "pypi", Spec: "torch\r--extra-index-url https://evil.example"}), ErrMirrorConfigInvalid)
	many := make([]MirrorPrefillEntryDTO, 501)
	for i := range many {
		many[i] = MirrorPrefillEntryDTO{Type: "pypi", Spec: "torch"}
	}
	wantErr(t, "too many prefill entries", prefill(many...), ErrMirrorConfigInvalid)
	wantErr(t, "500 prefill entries", prefill(many[:500]...), nil)
}

func TestDeleteSourceInUse(t *testing.T) {
	m := newMirrorFixture(t)
	inProfile := m.source(t, "pypi", "https://pypi.org/simple", "")
	served := m.source(t, "served", "https://served.example/simple", "")
	free := m.source(t, "free", "https://free.example/simple", "")
	m.profile(t, "p", MirrorProfileSourceRequest{SourceID: inProfile.ID, Primary: true})
	if _, err := m.svc.PutStorageMirror(m.e.ctx, m.system, m.st.ID, StorageMirrorRequest{Sources: []StorageMirrorSourceRequest{{SourceID: served.ID}}}); err != nil {
		t.Fatal(err)
	}
	wantErr(t, "delete profile source", m.svc.DeleteMirrorSource(m.e.ctx, m.system, inProfile.ID), ErrMirrorSourceInUse)
	wantErr(t, "delete served source", m.svc.DeleteMirrorSource(m.e.ctx, m.system, served.ID), ErrMirrorSourceInUse)
	wantErr(t, "delete free source", m.svc.DeleteMirrorSource(m.e.ctx, m.system, free.ID), nil)
	wantErr(t, "delete unknown source", m.svc.DeleteMirrorSource(m.e.ctx, m.system, free.ID), ErrMirrorNotFound)
	list, err := m.svc.MirrorSources(m.e.ctx, m.system)
	if err != nil || len(list) != 2 {
		t.Fatalf("sources = %+v, %v", list, err)
	}
	for _, s := range list {
		if s.ID == served.ID && !slices.Equal(s.ServedBy, []MirrorServedByDTO{{ServerID: m.st.ID, Name: m.st.Name}}) {
			t.Fatalf("served_by = %+v", s.ServedBy)
		}
	}
}

func TestPutStorageMirrorIssuesStorageKey(t *testing.T) {
	m := newMirrorFixture(t)
	src := m.source(t, "pypi", "https://pypi.org/simple", "")
	put := func(serverID string, req StorageMirrorRequest) (StorageMirrorDTO, error) {
		return m.svc.PutStorageMirror(m.e.ctx, m.system, serverID, req)
	}
	_, err := put(m.ai.ID, StorageMirrorRequest{})
	wantErr(t, "ai-only server", err, ErrMirrorNotStorageServer)
	_, err = put("srv_missing", StorageMirrorRequest{})
	wantErr(t, "unknown server", err, ErrServerNotFound)
	for what, req := range map[string]StorageMirrorRequest{
		"bad retention":       {Retention: "fifo"},
		"negative max bytes":  {MaxBytes: -1},
		"bad credential env":  {Sources: []StorageMirrorSourceRequest{{SourceID: src.ID, CredentialEnv: "1TOKEN"}}},
		"credential env dash": {Sources: []StorageMirrorSourceRequest{{SourceID: src.ID, CredentialEnv: "OP_MIRROR_CRED_MY-TOKEN"}}},
		"agent secret env":    {Sources: []StorageMirrorSourceRequest{{SourceID: src.ID, CredentialEnv: "OP_AGENT_TOKEN"}}},
		"outside namespace":   {Sources: []StorageMirrorSourceRequest{{SourceID: src.ID, CredentialEnv: "PYPI_TOKEN"}}},
		"bare prefix":         {Sources: []StorageMirrorSourceRequest{{SourceID: src.ID, CredentialEnv: "OP_MIRROR_CRED_"}}},
		"negative priority":   {Sources: []StorageMirrorSourceRequest{{SourceID: src.ID, Priority: -1}}},
		"source twice":        {Sources: []StorageMirrorSourceRequest{{SourceID: src.ID}, {SourceID: src.ID}}},
	} {
		_, err := put(m.st.ID, req)
		wantErr(t, what, err, ErrMirrorConfigInvalid)
	}
	_, err = put(m.st.ID, StorageMirrorRequest{Sources: []StorageMirrorSourceRequest{{SourceID: "msrc_missing"}}})
	wantMirrorRefErr(t, "unknown served source", err, "msrc_missing")
	if _, ok := m.identity(t, m.st.ID, routing.MirrorIdentityStorage); ok {
		t.Fatal("a refused write issued a key")
	}

	dto, err := put(m.st.ID, StorageMirrorRequest{Internet: true, Retention: "lru", MaxBytes: 1 << 30, Sources: []StorageMirrorSourceRequest{{SourceID: src.ID, Priority: 5, CredentialEnv: "OP_MIRROR_CRED_PYPI"}}})
	if err != nil {
		t.Fatal(err)
	}
	if !dto.Internet || !dto.EffectiveInternet || dto.Retention != "lru" || dto.MaxBytes != 1<<30 || dto.PeerKeyCreatedAt == nil ||
		!slices.Equal(dto.Sources, []StorageMirrorSourceDTO{{SourceID: src.ID, Name: "pypi", Type: "pypi", Priority: 5, CredentialEnv: "OP_MIRROR_CRED_PYPI"}}) ||
		!dto.Agent.Declared || !dto.Agent.Reported || !dto.Agent.Tools["uv"] || !dto.CanManage {
		t.Fatalf("dto = %+v", dto)
	}
	id, ok := m.identity(t, m.st.ID, routing.MirrorIdentityStorage)
	if !ok {
		t.Fatal("no storage identity issued")
	}
	first := m.keyHash(t, id)
	plain, _ := m.svc.openSecret(id.KeySealed)
	raw, _ := json.Marshal(dto)
	if strings.Contains(string(raw), plain) {
		t.Fatalf("response leaks the key: %s", raw)
	}
	// A second write with sources keeps the key.
	if _, err := put(m.st.ID, StorageMirrorRequest{Sources: []StorageMirrorSourceRequest{{SourceID: src.ID, CredentialEnv: "OP_MIRROR_CRED_PYPI"}}}); err != nil {
		t.Fatal(err)
	}
	id, _ = m.identity(t, m.st.ID, routing.MirrorIdentityStorage)
	if m.keyHash(t, id) != first {
		t.Fatal("the key changed on a settings write")
	}
	// A storage manager reads the same view; an AI-side manager cannot see it.
	view, err := m.svc.StorageMirror(m.e.ctx, m.stCM, m.st.ID)
	if err != nil || !view.CanManage || len(view.Sources) != 1 || view.Sources[0].CredentialEnv != "OP_MIRROR_CRED_PYPI" {
		t.Fatalf("stCM view = %+v, %v", view, err)
	}
	_, err = m.svc.StorageMirror(m.e.ctx, m.aiCM, m.st.ID)
	wantErr(t, "aiCM storage view", err, ErrServerNotFound)
	// A viewer (no manage right) never learns the credential env names.
	viewer, err := m.svc.storageMirrorDTO(m.e.ctx, m.st, false)
	if err != nil || viewer.CanManage || len(viewer.Sources) != 1 || viewer.Sources[0].CredentialEnv != "" {
		t.Fatalf("viewer view = %+v, %v", viewer, err)
	}
	// No source left: the key goes.
	dto, err = put(m.st.ID, StorageMirrorRequest{})
	if err != nil || dto.PeerKeyCreatedAt != nil || dto.Retention != routing.MirrorRetentionKeep {
		t.Fatalf("dto = %+v, %v", dto, err)
	}
	if _, ok := m.identity(t, m.st.ID, routing.MirrorIdentityStorage); ok {
		t.Fatal("storage identity kept without a served source")
	}
}

// TestStorageMirrorReportsSpaceExhausted: the agent's "store full" signal
// reaches the storage server's mirror view.
func TestStorageMirrorReportsSpaceExhausted(t *testing.T) {
	m := newMirrorFixture(t)
	if dto, err := m.svc.StorageMirror(m.e.ctx, m.system, m.st.ID); err != nil || dto.Agent.SpaceExhausted {
		t.Fatalf("before: %+v, %v", dto.Agent, err)
	}
	m.svc.noteMirrorCaps(m.st.ID, &MirrorCaps{Types: []MirrorTypeDTO{mirrorPypiType(1)}, Tools: map[string]bool{}, Usage: []MirrorSourceUsage{{Source: "pypi", Bytes: 1 << 30}, {Source: "pytorch", Bytes: 1 << 29}}, UsedBytes: 1 << 30, SpaceExhausted: true}, nil)
	dto, err := m.svc.StorageMirror(m.e.ctx, m.system, m.st.ID)
	if err != nil || !dto.Agent.SpaceExhausted || len(dto.Agent.Usage) != 2 {
		t.Fatalf("after: %+v, %v", dto.Agent, err)
	}
	// The deduplicated total travels as reported, not as the usage sum.
	if dto.Agent.UsedBytes != 1<<30 {
		t.Fatalf("UsedBytes = %d, want the agent's total", dto.Agent.UsedBytes)
	}
}

func TestMirrorKeyNeedsSecretKey(t *testing.T) {
	m := newMirrorFixture(t)
	src := m.source(t, "pypi", "https://pypi.org/simple", "")
	prof := m.profile(t, "p", MirrorProfileSourceRequest{SourceID: src.ID, Primary: true})
	m.svc.settingsVolatile = false // a disk store without a cipher
	_, err := m.svc.PutStorageMirror(m.e.ctx, m.system, m.st.ID, StorageMirrorRequest{Sources: []StorageMirrorSourceRequest{{SourceID: src.ID}}})
	wantErr(t, "storage key", err, ErrMirrorSecretKeyRequired)
	all, _ := m.e.routes.StorageMirrorSettingsAll(m.e.ctx)
	if len(all) != 0 {
		t.Fatalf("settings written although the key could not be sealed: %+v", all)
	}
	_, err = m.svc.PutServerMirror(m.e.ctx, m.system, m.ai.ID, ServerMirrorRequest{ProfileID: &prof.ID})
	wantErr(t, "ai key", err, ErrMirrorSecretKeyRequired)
	if _, ok := m.identity(t, m.ai.ID, routing.MirrorIdentityAI); ok {
		t.Fatal("ai identity written without a sealed key")
	}
}

func TestPutServerMirrorIssuesAIKeyAndCommands(t *testing.T) {
	m := newMirrorFixture(t)
	pypi := m.source(t, "pypi", "https://pypi.org/simple", "")
	cu128 := m.source(t, "pytorch-cu128", "https://download.pytorch.org/whl/cu128", "pytorch")
	prof := m.profile(t, "cuda", MirrorProfileSourceRequest{SourceID: pypi.ID, Primary: true}, MirrorProfileSourceRequest{SourceID: cu128.ID})
	// srv_both also serves a source: its storage identity must survive the
	// ai writes.
	if _, err := m.svc.PutStorageMirror(m.e.ctx, m.system, m.both.ID, StorageMirrorRequest{Sources: []StorageMirrorSourceRequest{{SourceID: pypi.ID}}}); err != nil {
		t.Fatal(err)
	}
	storageID, _ := m.identity(t, m.both.ID, routing.MirrorIdentityStorage)
	m.reportClient(t, m.both.ID, MirrorClientCaps{
		Port: 7480, Listening: true, KeyHeld: true, Sources: []MirrorSourceStatus{}, Config: []MirrorConfigStatus{},
		Setup: []MirrorSetupStatus{
			{Target: "native", Binary: "/usr/local/bin/op-ai-server-agent", State: "absent"},
			{Target: "wsl:Ubuntu-24.04", Binary: "/opt/op ai/op-ai-server-agent", State: "absent"},
			{Target: "wsl:NoBinary", State: "unknown"},
		},
	})

	_, err := m.svc.PutServerMirror(m.e.ctx, m.system, m.st.ID, ServerMirrorRequest{ProfileID: &prof.ID})
	wantErr(t, "storage-only server", err, ErrMirrorNotAIServer)
	missing := "mprf_missing"
	_, err = m.svc.PutServerMirror(m.e.ctx, m.system, m.both.ID, ServerMirrorRequest{ProfileID: &missing})
	wantMirrorRefErr(t, "unknown profile", err, "mprf_missing")

	dto, err := m.svc.PutServerMirror(m.e.ctx, m.system, m.both.ID, ServerMirrorRequest{ProfileID: &prof.ID, ContainerAccess: true})
	if err != nil {
		t.Fatal(err)
	}
	want := []MirrorSetupCommandDTO{
		{Target: "native", Command: "sudo /usr/local/bin/op-ai-server-agent mirror-setup --port 7480 --system-tools --pypi pypi --pypi-extra pytorch-cu128 --containers"},
		{Target: "wsl:Ubuntu-24.04", Command: "sudo '/opt/op ai/op-ai-server-agent' mirror-setup --port 7480 --system-tools --pypi pypi --pypi-extra pytorch-cu128 --containers"},
	}
	if !slices.Equal(dto.SetupCommands, want) {
		t.Fatalf("setup commands = %#v", dto.SetupCommands)
	}
	if dto.ProfileID == nil || *dto.ProfileID != prof.ID || dto.ProfileName != "cuda" || !dto.ContainerAccess || dto.KeyCreatedAt == nil || !dto.Declared || dto.Client == nil || dto.Client.Port != 7480 {
		t.Fatalf("dto = %+v", dto)
	}
	id, ok := m.identity(t, m.both.ID, routing.MirrorIdentityAI)
	if !ok || id.ProfileID != prof.ID || !id.ContainerAccess {
		t.Fatalf("ai identity = %+v, %v", id, ok)
	}
	first := m.keyHash(t, id)
	plain, _ := m.svc.openSecret(id.KeySealed)
	raw, _ := json.Marshal(dto)
	if strings.Contains(string(raw), plain) {
		t.Fatalf("response leaks the key: %s", raw)
	}
	// Without container access and with the pypi source alone, the optional
	// flags are dropped; the key stays.
	solo := m.profile(t, "solo", MirrorProfileSourceRequest{SourceID: pypi.ID, Primary: true})
	dto, err = m.svc.PutServerMirror(m.e.ctx, m.system, m.both.ID, ServerMirrorRequest{ProfileID: &solo.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(dto.SetupCommands) != 2 || dto.SetupCommands[0].Command != "sudo /usr/local/bin/op-ai-server-agent mirror-setup --port 7480 --system-tools --pypi pypi" {
		t.Fatalf("setup commands = %#v", dto.SetupCommands)
	}
	id, _ = m.identity(t, m.both.ID, routing.MirrorIdentityAI)
	if m.keyHash(t, id) != first {
		t.Fatal("reassignment changed the key")
	}
	// A server viewer reads it.
	view, err := m.svc.ServerMirror(m.e.ctx, m.aiCM, m.ai.ID)
	if err != nil || view.ProfileID != nil || len(view.SetupCommands) != 0 || view.SetupCommands == nil {
		t.Fatalf("aiCM view of an unassigned server = %+v, %v", view, err)
	}
	_, err = m.svc.ServerMirror(m.e.ctx, m.stranger, m.ai.ID)
	wantErr(t, "stranger view", err, ErrServerNotFound)
	// Unassigning removes the ai key and the commands, not the storage key.
	dto, err = m.svc.PutServerMirror(m.e.ctx, m.system, m.both.ID, ServerMirrorRequest{})
	if err != nil || dto.ProfileID != nil || dto.KeyCreatedAt != nil || len(dto.SetupCommands) != 0 {
		t.Fatalf("unassigned = %+v, %v", dto, err)
	}
	if _, ok := m.identity(t, m.both.ID, routing.MirrorIdentityAI); ok {
		t.Fatal("ai identity kept after unassigning")
	}
	if got, ok := m.identity(t, m.both.ID, routing.MirrorIdentityStorage); !ok || got.KeySealed != storageID.KeySealed {
		t.Fatalf("storage identity touched: %+v, %v", got, ok)
	}
	// Unassigning twice is fine.
	if _, err := m.svc.PutServerMirror(m.e.ctx, m.system, m.both.ID, ServerMirrorRequest{}); err != nil {
		t.Fatal(err)
	}
}

func TestRotateKeyChangesHash(t *testing.T) {
	m := newMirrorFixture(t)
	src := m.source(t, "pypi", "https://pypi.org/simple", "")
	prof := m.profile(t, "p", MirrorProfileSourceRequest{SourceID: src.ID, Primary: true})
	wantErr(t, "rotate without identities", m.svc.RotateServerMirrorKey(m.e.ctx, m.system, m.both.ID), ErrMirrorNotFound)
	wantErr(t, "rotate unknown server", m.svc.RotateServerMirrorKey(m.e.ctx, m.system, "srv_missing"), ErrServerNotFound)
	if _, err := m.svc.PutStorageMirror(m.e.ctx, m.system, m.both.ID, StorageMirrorRequest{Sources: []StorageMirrorSourceRequest{{SourceID: src.ID}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.svc.PutServerMirror(m.e.ctx, m.system, m.both.ID, ServerMirrorRequest{ProfileID: &prof.ID, ContainerAccess: true}); err != nil {
		t.Fatal(err)
	}
	aiBefore, _ := m.identity(t, m.both.ID, routing.MirrorIdentityAI)
	stBefore, _ := m.identity(t, m.both.ID, routing.MirrorIdentityStorage)
	if err := m.svc.RotateServerMirrorKey(m.e.ctx, m.system, m.both.ID); err != nil {
		t.Fatal(err)
	}
	aiAfter, _ := m.identity(t, m.both.ID, routing.MirrorIdentityAI)
	stAfter, _ := m.identity(t, m.both.ID, routing.MirrorIdentityStorage)
	if m.keyHash(t, aiBefore) == m.keyHash(t, aiAfter) || m.keyHash(t, stBefore) == m.keyHash(t, stAfter) {
		t.Fatal("rotation kept a key")
	}
	if aiAfter.ProfileID != prof.ID || !aiAfter.ContainerAccess {
		t.Fatalf("rotation changed the assignment: %+v", aiAfter)
	}
}

func TestMirrorTypesHighestVersionWins(t *testing.T) {
	m := newMirrorFixture(t)
	v2 := mirrorPypiType(2)
	v2.ConfigFields = append(v2.ConfigFields, MirrorFieldDTO{Name: "mode", Kind: "enum", Enum: []string{"a", "b"}})
	m.reportServe(t, m.both.ID, v2)
	// A newer descriptor from a server that does not declare mirror_serve
	// does not count.
	v9 := mirrorPypiType(9)
	m.features[m.ai.ID] = []string{AgentFeatureMirrorClient}
	m.reportServe(t, m.ai.ID, v9)
	types, err := m.svc.MirrorTypes(m.e.ctx, m.stCM)
	if err != nil {
		t.Fatal(err)
	}
	if len(types) != 1 || types[0].Type != "pypi" || types[0].AdapterVersion != 2 || len(types[0].ConfigFields) != 2 {
		t.Fatalf("types = %+v", types)
	}
	// The winning descriptor's fields validate sources.
	_, err = m.svc.CreateMirrorSource(m.e.ctx, m.system, MirrorSourceRequest{Name: "pypi", Type: "pypi", Config: map[string]string{"index_url": "https://pypi.org/simple", "mode": "c"}})
	wantErr(t, "v2 enum", err, ErrMirrorConfigInvalid)
	_, err = m.svc.CreateMirrorSource(m.e.ctx, m.system, MirrorSourceRequest{Name: "pypi", Type: "pypi", Config: map[string]string{"index_url": "https://pypi.org/simple", "mode": "b"}})
	wantErr(t, "v2 enum ok", err, nil)
	// A server whose features are not known yet (gateway restart) still
	// counts.
	delete(m.features, m.both.ID)
	types, _ = m.svc.MirrorTypes(m.e.ctx, m.system)
	if len(types) != 1 || types[0].AdapterVersion != 2 {
		t.Fatalf("types with unknown features = %+v", types)
	}
}

func TestRemoveStorageRoleBlockedWhileServing(t *testing.T) {
	m := newMirrorFixture(t)
	src := m.source(t, "pypi", "https://pypi.org/simple", "")
	if _, err := m.svc.PutStorageMirror(m.e.ctx, m.system, m.st.ID, StorageMirrorRequest{Sources: []StorageMirrorSourceRequest{{SourceID: src.ID}}}); err != nil {
		t.Fatal(err)
	}
	_, err := m.svc.SetServerRoles(m.e.ctx, m.system, m.st.ID, []string{routing.ServerRoleAI})
	wantErr(t, "remove storage while serving", err, ErrServerRoleInUse)
	if _, err := m.svc.PutStorageMirror(m.e.ctx, m.system, m.st.ID, StorageMirrorRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.svc.SetServerRoles(m.e.ctx, m.system, m.st.ID, []string{routing.ServerRoleAI}); err != nil {
		t.Fatalf("remove storage after serving stopped: %v", err)
	}
}

func TestMirrorWritesNotifyDocuments(t *testing.T) {
	m := newMirrorFixture(t)
	src := m.source(t, "pypi", "https://pypi.org/simple", "")
	prof := m.profile(t, "p", MirrorProfileSourceRequest{SourceID: src.ID, Primary: true})
	expect := func(what string, want ...string) {
		t.Helper()
		got := slices.Clone(m.notified)
		slices.Sort(got)
		got = slices.Compact(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("%s notified %v, want %v", what, got, want)
		}
		m.notified = nil
	}
	m.notified = nil
	_, err := m.svc.PutStorageMirror(m.e.ctx, m.system, m.st.ID, StorageMirrorRequest{Sources: []StorageMirrorSourceRequest{{SourceID: src.ID}}})
	if err != nil {
		t.Fatal(err)
	}
	expect("storage settings", m.st.ID)
	if _, err := m.svc.PutServerMirror(m.e.ctx, m.system, m.ai.ID, ServerMirrorRequest{ProfileID: &prof.ID}); err != nil {
		t.Fatal(err)
	}
	expect("profile assignment", m.ai.ID, m.st.ID)
	upd := MirrorSourceRequest{Name: "pypi", Type: "pypi", Config: map[string]string{"index_url": "https://pypi.org/simple/"}}
	if _, err := m.svc.UpdateMirrorSource(m.e.ctx, m.system, src.ID, upd); err != nil {
		t.Fatal(err)
	}
	expect("source update", m.ai.ID, m.st.ID)
	if _, err := m.svc.UpdateMirrorProfile(m.e.ctx, m.system, prof.ID, MirrorProfileRequest{Name: "p2", Target: pypiTarget(), Sources: []MirrorProfileSourceRequest{{SourceID: src.ID, Primary: true}}}); err != nil {
		t.Fatal(err)
	}
	expect("profile update", m.ai.ID, m.st.ID)
	if err := m.svc.RotateServerMirrorKey(m.e.ctx, m.system, m.ai.ID); err != nil {
		t.Fatal(err)
	}
	expect("rotation", m.ai.ID, m.st.ID)
	other, err := m.svc.CreateMirrorSource(m.e.ctx, m.system, MirrorSourceRequest{Name: "other", Type: "pypi", Config: map[string]string{"index_url": "https://other.example/simple"}})
	if err != nil {
		t.Fatal(err)
	}
	expect("source create", m.ai.ID, m.st.ID)
	spare, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{Name: "spare", Target: pypiTarget(), Sources: []MirrorProfileSourceRequest{{SourceID: other.ID, Primary: true}}})
	if err != nil {
		t.Fatal(err)
	}
	expect("profile create", m.ai.ID, m.st.ID)
	if err := m.svc.DeleteMirrorProfile(m.e.ctx, m.system, spare.ID); err != nil {
		t.Fatal(err)
	}
	expect("profile delete", m.ai.ID, m.st.ID)
	if err := m.svc.DeleteMirrorSource(m.e.ctx, m.system, other.ID); err != nil {
		t.Fatal(err)
	}
	expect("source delete", m.ai.ID, m.st.ID)
	if _, err := m.svc.PutServerMirror(m.e.ctx, m.system, m.ai.ID, ServerMirrorRequest{}); err != nil {
		t.Fatal(err)
	}
	expect("unassignment", m.ai.ID, m.st.ID)
	if _, err := m.svc.PutStorageMirror(m.e.ctx, m.system, m.st.ID, StorageMirrorRequest{}); err != nil {
		t.Fatal(err)
	}
	expect("serving stopped", m.st.ID)
	// A failed write notifies no one.
	_, err = m.svc.PutStorageMirror(m.e.ctx, m.system, m.st.ID, StorageMirrorRequest{Retention: "fifo"})
	if !errors.Is(err, ErrMirrorConfigInvalid) {
		t.Fatal(err)
	}
	expect("refused write")
}

func TestMirrorRuntimeCapsWinOverStored(t *testing.T) {
	m := newMirrorFixture(t)
	view, err := m.svc.StorageMirror(m.e.ctx, m.system, m.st.ID)
	if err != nil || !view.Agent.Reported || !view.Agent.LocalInternet {
		t.Fatalf("stored caps view = %+v, %v", view.Agent, err)
	}
	m.svc.noteMirrorCaps(m.st.ID, &MirrorCaps{Types: []MirrorTypeDTO{mirrorPypiType(1)}, Usage: []MirrorSourceUsage{{Source: "pypi", Entries: 3, Bytes: 42}}}, nil)
	view, err = m.svc.StorageMirror(m.e.ctx, m.system, m.st.ID)
	if err != nil || view.Agent.LocalInternet || len(view.Agent.Usage) != 1 || view.Agent.Usage[0].Bytes != 42 || view.Agent.Tools == nil {
		t.Fatalf("runtime caps view = %+v, %v", view.Agent, err)
	}
	// The client block falls back to the stored copy until one is noted.
	m.reportClient(t, m.ai.ID, MirrorClientCaps{Port: 7480})
	sm, err := m.svc.ServerMirror(m.e.ctx, m.system, m.ai.ID)
	if err != nil || sm.Client == nil || sm.Client.Port != 7480 {
		t.Fatalf("stored client = %+v, %v", sm.Client, err)
	}
	noted := MirrorClientCaps{Port: 7999, Setup: []MirrorSetupStatus{{Target: "native", Binary: "/bin/agent"}}, Config: []MirrorConfigStatus{{Target: "native", Files: []MirrorConfigFile{{Name: "pip.conf"}}}}}
	m.svc.noteMirrorCaps(m.ai.ID, nil, &noted)
	sm, _ = m.svc.ServerMirror(m.e.ctx, m.system, m.ai.ID)
	if sm.Client == nil || sm.Client.Port != 7999 {
		t.Fatalf("runtime client = %+v", sm.Client)
	}
	// Neither the noting caller nor a DTO shares memory with the cache.
	noted.Setup[0].Binary = "/tmp/evil"
	noted.Config[0].Files[0].Name = "changed"
	sm.Client.Setup[0].Binary = "/tmp/evil2"
	sm.Client.Config[0].Files[0].State = "changed"
	sm, _ = m.svc.ServerMirror(m.e.ctx, m.system, m.ai.ID)
	if sm.Client.Setup[0].Binary != "/bin/agent" || sm.Client.Config[0].Files[0] != (MirrorConfigFile{Name: "pip.conf"}) {
		t.Fatalf("client cache shares memory: %+v", sm.Client)
	}
	types, err := m.svc.MirrorTypes(m.e.ctx, m.system)
	if err != nil || len(types) != 1 {
		t.Fatalf("types = %+v, %v", types, err)
	}
	types[0].TargetFields[0].Enum[0] = "changed"
	types[0].Presets[0].Config["index_url"] = "https://evil.example"
	view, _ = m.svc.StorageMirror(m.e.ctx, m.system, m.st.ID)
	view.Agent.Usage[0].Bytes = 1
	types, _ = m.svc.MirrorTypes(m.e.ctx, m.system)
	view, _ = m.svc.StorageMirror(m.e.ctx, m.system, m.st.ID)
	if types[0].TargetFields[0].Enum[0] != "linux-x86_64" || types[0].Presets[0].Config["index_url"] != "https://pypi.org/simple" || view.Agent.Usage[0].Bytes != 42 {
		t.Fatalf("serve cache shares memory: %+v, %+v", types[0], view.Agent.Usage)
	}
}

func TestRemoveAIRoleBlockedWhileProfileAssigned(t *testing.T) {
	m := newMirrorFixture(t)
	src := m.source(t, "pypi", "https://pypi.org/simple", "")
	prof := m.profile(t, "p", MirrorProfileSourceRequest{SourceID: src.ID, Primary: true})
	if _, err := m.svc.PutServerMirror(m.e.ctx, m.system, m.both.ID, ServerMirrorRequest{ProfileID: &prof.ID}); err != nil {
		t.Fatal(err)
	}
	_, err := m.svc.SetServerRoles(m.e.ctx, m.system, m.both.ID, []string{routing.ServerRoleStorage})
	wantErr(t, "remove ai while a profile is assigned", err, ErrServerRoleInUse)
	// The storage side of the same server is unaffected by the assignment.
	if _, err := m.svc.PutServerMirror(m.e.ctx, m.system, m.both.ID, ServerMirrorRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.svc.SetServerRoles(m.e.ctx, m.system, m.both.ID, []string{routing.ServerRoleStorage}); err != nil {
		t.Fatalf("remove ai after unassigning: %v", err)
	}
}

func TestProfileNameTaken(t *testing.T) {
	m := newMirrorFixture(t)
	src := m.source(t, "pypi", "https://pypi.org/simple", "")
	srcs := []MirrorProfileSourceRequest{{SourceID: src.ID, Primary: true}}
	m.profile(t, "base", srcs...)
	other := m.profile(t, "other", srcs...)
	_, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{Name: "base", Target: pypiTarget(), Sources: srcs})
	wantErr(t, "create with a taken name", err, ErrMirrorNameTaken)
	_, err = m.svc.UpdateMirrorProfile(m.e.ctx, m.system, other.ID, MirrorProfileRequest{Name: " base ", Target: pypiTarget(), Sources: srcs})
	wantErr(t, "rename to a taken name", err, ErrMirrorNameTaken)
	if _, err := m.svc.UpdateMirrorProfile(m.e.ctx, m.system, other.ID, MirrorProfileRequest{Name: "other", Target: pypiTarget(), Sources: srcs}); err != nil {
		t.Fatalf("keeping its own name: %v", err)
	}
}

func TestUpdateSourceTypeChecksPrefill(t *testing.T) {
	m := newMirrorFixture(t)
	files := MirrorTypeDTO{
		Type: "files", AdapterVersion: 1,
		ConfigFields: []MirrorFieldDTO{{Name: "base_url", Kind: "url", Required: true}},
		TargetFields: []MirrorFieldDTO{}, Presets: []MirrorPresetDTO{},
	}
	m.reportServe(t, m.both.ID, mirrorPypiType(1), files)
	pypi := m.source(t, "pypi", "https://pypi.org/simple", "")
	gh, err := m.svc.CreateMirrorSource(m.e.ctx, m.system, MirrorSourceRequest{Name: "gh", Type: "files", Config: map[string]string{"base_url": "https://github.com"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{
		Name: "p", Target: pypiTarget(),
		Sources: []MirrorProfileSourceRequest{{SourceID: pypi.ID, Primary: true}, {SourceID: gh.ID}},
		Prefill: []MirrorPrefillEntryDTO{{Type: "files", Spec: `{"url":"https://github.com/org/repo/releases/download/v1/tool.tar.gz"}`}},
	}); err != nil {
		t.Fatal(err)
	}
	// Turning gh into a pypi source leaves the profile without a files
	// source, so its files prefill entry would dangle.
	_, err = m.svc.UpdateMirrorSource(m.e.ctx, m.system, gh.ID, MirrorSourceRequest{Name: "gh", Type: "pypi", Config: map[string]string{"index_url": "https://gh.example/simple"}})
	wantErr(t, "type change orphaning a prefill entry", err, ErrMirrorConfigInvalid)
	if err == nil || !strings.Contains(err.Error(), `profile "p"`) {
		t.Fatalf("error does not name the profile: %v", err)
	}
}

// failingMirrorStore fails PutMirrorIdentity from its failFrom-th call on
// (1-based; 0 never fails).
type failingMirrorStore struct {
	routing.Store
	calls, failFrom int
}

var errMirrorStoreDown = errors.New("store down")

func (f *failingMirrorStore) PutMirrorIdentity(ctx context.Context, id routing.MirrorIdentity) error {
	f.calls++
	if f.failFrom > 0 && f.calls >= f.failFrom {
		return errMirrorStoreDown
	}
	return f.Store.PutMirrorIdentity(ctx, id)
}

func TestMirrorPartialWriteStillNotifies(t *testing.T) {
	m := newMirrorFixture(t)
	src := m.source(t, "pypi", "https://pypi.org/simple", "")
	prof := m.profile(t, "p", MirrorProfileSourceRequest{SourceID: src.ID, Primary: true})
	fs := &failingMirrorStore{Store: m.e.routes}
	m.svc.routes = fs

	// The settings land, the key does not: the server's document is still
	// published.
	fs.failFrom = 1
	m.notified = nil
	_, err := m.svc.PutStorageMirror(m.e.ctx, m.system, m.st.ID, StorageMirrorRequest{Sources: []StorageMirrorSourceRequest{{SourceID: src.ID}}})
	wantErr(t, "identity put fails after the settings", err, errMirrorStoreDown)
	if all, _ := m.e.routes.StorageMirrorSettingsAll(m.e.ctx); len(all) != 1 || len(all[0].Sources) != 1 {
		t.Fatalf("settings = %+v", all)
	}
	if !slices.Contains(m.notified, m.st.ID) {
		t.Fatalf("partial storage write notified %v", m.notified)
	}

	// Rotation: the first key rotates, the second fails.
	fs.failFrom = 0
	if _, err := m.svc.PutStorageMirror(m.e.ctx, m.system, m.both.ID, StorageMirrorRequest{Sources: []StorageMirrorSourceRequest{{SourceID: src.ID}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.svc.PutServerMirror(m.e.ctx, m.system, m.both.ID, ServerMirrorRequest{ProfileID: &prof.ID}); err != nil {
		t.Fatal(err)
	}
	fs.calls, fs.failFrom = 0, 2
	m.notified = nil
	wantErr(t, "second rotation fails", m.svc.RotateServerMirrorKey(m.e.ctx, m.system, m.both.ID), errMirrorStoreDown)
	if !slices.Contains(m.notified, m.both.ID) {
		t.Fatalf("partial rotation notified %v", m.notified)
	}

	// A failure before any store write notifies no one.
	fs.calls, fs.failFrom = 0, 1
	m.notified = nil
	wantErr(t, "first rotation fails", m.svc.RotateServerMirrorKey(m.e.ctx, m.system, m.both.ID), errMirrorStoreDown)
	if len(m.notified) != 0 {
		t.Fatalf("failed rotation notified %v", m.notified)
	}
}

// The setup command's binary is single-quoted against every shell
// metacharacter, and a binary that is not an absolute path (a leading dash
// would read as a sudo option) yields no command.
func TestMirrorSetupCommandQuotesShellMetacharacters(t *testing.T) {
	src := routing.MirrorSource{ID: "s1", Name: "pypi", Type: "pypi"}
	prof := routing.MirrorProfile{Sources: []routing.MirrorProfileSource{{SourceID: src.ID, Primary: true}}}
	binary := "/opt/a $(id) `id`; it's \"x\"/agent"
	client := &MirrorClientCaps{Port: 7480, Setup: []MirrorSetupStatus{
		{Target: "native", Binary: binary},
		{Target: "wsl:A", Binary: "-u root /bin/sh"},
		{Target: "wsl:B", Binary: "relative/agent"},
	}}
	cmds := testSetupCommands(prof, map[string]routing.MirrorSource{src.ID: src}, client, false, false)
	want := `sudo '/opt/a $(id) ` + "`id`" + `; it'\''s "x"/agent' mirror-setup --port 7480 --system-tools --pypi pypi`
	if len(cmds) != 1 || cmds[0].Target != "native" || cmds[0].Command != want {
		t.Fatalf("commands = %#v, want only\n%s", cmds, want)
	}
	if runtime.GOOS == "windows" {
		return
	}
	// A POSIX shell reads the quoted word back as the binary, unexpanded.
	quoted := strings.TrimSuffix(strings.TrimPrefix(cmds[0].Command, "sudo "), " mirror-setup --port 7480 --system-tools --pypi pypi")
	out, err := exec.Command("/bin/sh", "-c", "printf '%s' "+quoted).Output()
	if err != nil || string(out) != binary {
		t.Fatalf("the shell read %q (%v), want %q", out, err, binary)
	}
}

// mirrorHFTypeDTO and mirrorFilesTypeDTO are the huggingface and files descriptors
// as the agent's adapters report them (primary-capable; files unverified).
func mirrorHFTypeDTO() MirrorTypeDTO {
	return MirrorTypeDTO{
		Type: "huggingface", AdapterVersion: 1, Primary: true,
		ConfigFields: []MirrorFieldDTO{{Name: "base_url", Kind: "url", Required: true}},
		TargetFields: []MirrorFieldDTO{}, Presets: []MirrorPresetDTO{},
	}
}

func mirrorFilesTypeDTO() MirrorTypeDTO {
	return MirrorTypeDTO{
		Type: "files", AdapterVersion: 1, Primary: true, Unverified: true,
		ConfigFields: []MirrorFieldDTO{
			{Name: "base_url", Kind: "url", Required: true},
			{Name: "mutable_paths", Kind: "pattern", Pattern: "[A-Za-z0-9._*/,-]{0,1024}"},
		},
		TargetFields: []MirrorFieldDTO{}, Presets: []MirrorPresetDTO{},
	}
}

// TestProfilePrimaryPerDescriptor: the primary rule follows the descriptors'
// primary flag per type -- exactly one primary per primary-capable type the
// profile holds, none on a type without the flag -- and a pypi descriptor of
// adapter version 1 (0.30.0 agents) counts as primary-capable.
func TestProfilePrimaryPerDescriptor(t *testing.T) {
	pypi2 := mirrorPypiType(2)
	pypi2.Primary = true
	types := map[string]MirrorTypeDTO{
		"pypi": pypi2, "huggingface": mirrorHFTypeDTO(), "files": mirrorFilesTypeDTO(),
		"x": {Type: "x", AdapterVersion: 1},
	}
	sources := map[string]routing.MirrorSource{
		"p1": {ID: "p1", Name: "pypi", Type: "pypi"},
		"p2": {ID: "p2", Name: "cu128", Type: "pypi"},
		"h1": {ID: "h1", Name: "hf", Type: "huggingface"},
		"f1": {ID: "f1", Name: "github", Type: "files"},
		"x1": {ID: "x1", Name: "x", Type: "x"},
	}
	check := func(srcs ...MirrorProfileSourceRequest) error {
		_, _, err := validateMirrorProfileSources(srcs, sources, types)
		return err
	}
	ps := func(id string, primary bool) MirrorProfileSourceRequest {
		return MirrorProfileSourceRequest{SourceID: id, Primary: primary}
	}
	wantErr(t, "a pypi source without a primary", check(ps("p1", false)), ErrMirrorProfilePrimary)
	wantErr(t, "an hf source without a primary", check(ps("p1", true), ps("h1", false)), ErrMirrorProfilePrimary)
	wantErr(t, "two pypi primaries", check(ps("p1", true), ps("p2", true), ps("h1", true)), ErrMirrorProfilePrimary)
	if err := check(ps("p1", true), ps("p2", false), ps("h1", true), ps("f1", true), ps("x1", false)); err != nil {
		t.Fatalf("one primary per type: %v", err)
	}
	if err := check(ps("h1", true)); err != nil {
		t.Fatalf("an hf-only profile: %v", err)
	}
	wantErr(t, "a primary x source", check(ps("p1", true), ps("x1", true)), ErrMirrorProfilePrimary)
	// A type the union does not know (no storage server reports it right
	// now) is not checked: neither a primary flag nor a missing primary is
	// refused here (a profile write refuses the unknown type itself in
	// validateMirrorTarget; a source write's recheck keeps the profile).
	sources["u1"] = routing.MirrorSource{ID: "u1", Name: "u1", Type: "gone"}
	sources["u2"] = routing.MirrorSource{ID: "u2", Name: "u2", Type: "gone"}
	if err := check(ps("p1", true), ps("u1", true), ps("u2", true)); err != nil {
		t.Fatalf("primaries on an unknown type: %v", err)
	}
	if err := check(ps("p1", true), ps("u1", false)); err != nil {
		t.Fatalf("no primary on an unknown type: %v", err)
	}
	// The descriptor of 0.30.0 agents: pypi version 1 without the flag.
	types["pypi"] = normalizeMirrorType(mirrorPypiType(1))
	if !types["pypi"].Primary {
		t.Fatal("pypi v1 not normalized to primary")
	}
	wantErr(t, "pypi v1 without a primary", check(ps("p1", false)), ErrMirrorProfilePrimary)
	if err := check(ps("p1", true)); err != nil {
		t.Fatalf("pypi v1 with a primary: %v", err)
	}
	// A pypi descriptor of version 2 without the flag is taken as reported.
	if normalizeMirrorType(mirrorPypiType(2)).Primary {
		t.Fatal("pypi v2 without the flag normalized to primary")
	}
}

// TestFilesPrefillNeedsCoveringSource: a files prefill entry's URL must lie
// below the base URL of one of the profile's files sources, at save time and
// when a files source's config changes later.
func TestFilesPrefillNeedsCoveringSource(t *testing.T) {
	m := newMirrorFixture(t)
	m.reportServe(t, m.both.ID, mirrorPypiType(1), mirrorFilesTypeDTO())
	gh, err := m.svc.CreateMirrorSource(m.e.ctx, m.system, MirrorSourceRequest{Name: "github", Type: "files", Config: map[string]string{"base_url": "https://github.com"}})
	if err != nil {
		t.Fatal(err)
	}
	create := func(name, url string) error {
		_, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{
			Name: name, Sources: []MirrorProfileSourceRequest{{SourceID: gh.ID, Primary: true}},
			Prefill: []MirrorPrefillEntryDTO{{Type: "files", Spec: `{"url":"` + url + `"}`}},
		})
		return err
	}
	err = create("a", "https://example.org/x")
	wantErr(t, "an uncovered URL", err, ErrMirrorConfigInvalid)
	if err == nil || !strings.Contains(err.Error(), "prefill entry 0: no files source of the profile covers the URL") {
		t.Fatalf("error = %v", err)
	}
	wantErr(t, "a host sharing the base's prefix", create("b", "https://github.comx/y"), ErrMirrorConfigInvalid)
	if err := create("c", "https://github.com/o/r/releases/download/v1/x"); err != nil {
		t.Fatalf("a covered URL: %v", err)
	}
	// Moving the source's base away from the stored entry is refused (a
	// config change of a files source rechecks coverage, no type change
	// needed); a base that still covers it is fine.
	_, err = m.svc.UpdateMirrorSource(m.e.ctx, m.system, gh.ID, MirrorSourceRequest{Name: "github", Type: "files", Config: map[string]string{"base_url": "https://gitlab.com"}})
	wantErr(t, "a base no longer covering the entry", err, ErrMirrorConfigInvalid)
	if err == nil || !strings.Contains(err.Error(), `profile "c"`) {
		t.Fatalf("error does not name the profile: %v", err)
	}
	if _, err := m.svc.UpdateMirrorSource(m.e.ctx, m.system, gh.ID, MirrorSourceRequest{Name: "github", Type: "files", Config: map[string]string{"base_url": "https://github.com/o/"}}); err != nil {
		t.Fatalf("a base still covering the entry: %v", err)
	}
}

// TestSetupCommandsHF: the setup command carries --hf for the profile's
// primary huggingface source on a target whose binary reports the hf flag,
// and --no-pypi for a profile without pypi on a binary that knows it; a
// target that cannot express the profile gets no command.
func TestSetupCommandsHF(t *testing.T) {
	sources := map[string]routing.MirrorSource{
		"p": {ID: "p", Name: "pypi", Type: "pypi"},
		"h": {ID: "h", Name: "hf", Type: "huggingface"},
		"g": {ID: "g", Name: "github", Type: "files"},
	}
	both := routing.MirrorProfile{Sources: []routing.MirrorProfileSource{{SourceID: "p", Primary: true}, {SourceID: "h", Primary: true}}}
	hfOnly := routing.MirrorProfile{Sources: []routing.MirrorProfileSource{{SourceID: "g", Primary: true}, {SourceID: "h", Primary: true}}}
	client := func(flags ...string) *MirrorClientCaps {
		return &MirrorClientCaps{Port: 7480, Setup: []MirrorSetupStatus{{Target: "native", Binary: "/opt/a", Flags: flags}}}
	}
	cases := []struct {
		what string
		prof routing.MirrorProfile
		c    *MirrorClientCaps
		want string // "" = no command
	}{
		{"pypi and hf, new binary", both, client("hf", "no-pypi"), "sudo /opt/a mirror-setup --port 7480 --system-tools --pypi pypi --hf hf"},
		{"pypi and hf, old binary", both, client(), "sudo /opt/a mirror-setup --port 7480 --system-tools --pypi pypi"},
		{"hf only, new binary", hfOnly, client("hf", "no-pypi"), "sudo /opt/a mirror-setup --port 7480 --system-tools --no-pypi --hf hf"},
		{"hf only, old binary", hfOnly, client(), ""},
		{"hf only, hf without no-pypi", hfOnly, client("hf"), ""},
	}
	for _, tc := range cases {
		cmds := testSetupCommands(tc.prof, sources, tc.c, false, false)
		switch {
		case tc.want == "" && len(cmds) != 0:
			t.Errorf("%s: commands %#v, want none", tc.what, cmds)
		case tc.want != "" && (len(cmds) != 1 || cmds[0].Command != tc.want):
			t.Errorf("%s: commands %#v, want %q", tc.what, cmds, tc.want)
		}
	}
	cmds := testSetupCommands(hfOnly, sources, client("hf", "no-pypi"), true, false)
	if len(cmds) != 1 || cmds[0].Command != "sudo /opt/a mirror-setup --port 7480 --system-tools --no-pypi --hf hf --containers" {
		t.Fatalf("with containers: %#v", cmds)
	}
}

// TestAssignPortOffsets: an own-port source keeps its offset across
// reorders, a new one takes the lowest free offset, every other source gets
// -1, and a request's own offsets are ignored.
func TestAssignPortOffsets(t *testing.T) {
	types := map[string]MirrorTypeDTO{"oci": mirrorOCITypeDTO(), "pypi": mirrorPypiType(1)}
	sources := map[string]routing.MirrorSource{}
	for id, typ := range map[string]string{"a": "oci", "b": "oci", "c": "oci", "d": "oci", "p": "pypi", "u": "unknown"} {
		sources[id] = routing.MirrorSource{ID: id, Name: id, Type: typ}
	}
	links := func(ids ...string) []routing.MirrorProfileSource {
		out := make([]routing.MirrorProfileSource, 0, len(ids))
		for _, id := range ids {
			// The zero offset and a forged one must both be overwritten.
			out = append(out, routing.MirrorProfileSource{SourceID: id, PortOffset: 7})
		}
		return out
	}
	offsets := func(list []routing.MirrorProfileSource) map[string]int {
		out := map[string]int{}
		for _, ps := range list {
			out[ps.SourceID] = ps.PortOffset
		}
		return out
	}
	want := func(what string, got []routing.MirrorProfileSource, exp map[string]int) {
		t.Helper()
		if g := offsets(got); !maps.Equal(g, exp) {
			t.Fatalf("%s: offsets = %v, want %v", what, g, exp)
		}
	}
	step1 := assignMirrorPortOffsets(nil, links("a", "b", "p"), sources, types)
	want("create", step1, map[string]int{"a": 0, "b": 1, "p": -1})
	step2 := assignMirrorPortOffsets(step1, links("b", "a", "p"), sources, types)
	want("reorder", step2, map[string]int{"b": 1, "a": 0, "p": -1})
	if step2[0].SourceID != "b" || step2[1].SourceID != "a" {
		t.Fatalf("order not kept: %+v", step2)
	}
	step3 := assignMirrorPortOffsets(step2, links("b", "c", "p"), sources, types)
	want("replace a by c", step3, map[string]int{"b": 1, "c": 0, "p": -1})
	step4 := assignMirrorPortOffsets(step3, links("b", "c", "p", "d"), sources, types)
	want("add d", step4, map[string]int{"b": 1, "c": 0, "p": -1, "d": 2})
	// A source of a type no storage server reports right now keeps the
	// offset it had (none when new): the gateway cannot tell its port rule.
	held := []routing.MirrorProfileSource{{SourceID: "u", PortOffset: 4}}
	want("unknown type kept", assignMirrorPortOffsets(held, links("u", "a"), sources, types), map[string]int{"u": 4, "a": 0})
	want("unknown type new", assignMirrorPortOffsets(nil, links("u"), sources, types), map[string]int{"u": -1})
	// Primary flags pass through.
	in := []routing.MirrorProfileSource{{SourceID: "p", Primary: true}}
	if got := assignMirrorPortOffsets(nil, in, sources, types); !got[0].Primary || got[0].PortOffset != -1 {
		t.Fatalf("primary lost: %+v", got)
	}
}

// storedProfile reads a profile as the store holds it.
func (m *mirrorFixture) storedProfile(t *testing.T, id string) routing.MirrorProfile {
	t.Helper()
	list, err := m.e.routes.MirrorProfiles(m.e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range list {
		if p.ID == id {
			return p
		}
	}
	t.Fatalf("profile %s not stored", id)
	return routing.MirrorProfile{}
}

func profileDTOOffsets(dto MirrorProfileDTO) map[string]int {
	out := map[string]int{}
	for _, s := range dto.Sources {
		if s.PortOffset != nil {
			out[s.Name] = *s.PortOffset
		}
	}
	return out
}

// TestMirrorProfilePortOffsetsPersisted: create and update assign the
// offsets, the store keeps them (-1 for a source without an own port) and
// the DTO shows port_offset only on own-port sources.
func TestMirrorProfilePortOffsetsPersisted(t *testing.T) {
	m := newMirrorFixture(t)
	m.reportAptOCI(t)
	pypi := m.source(t, "pypi", "https://pypi.org/simple", "")
	hub := m.typedSource(t, "dockerhub", "oci", dockerHubConfig())
	ghcr := m.typedSource(t, "ghcr", "oci", map[string]string{"base_url": "https://ghcr.io"})
	nvcr := m.typedSource(t, "nvcr", "oci", map[string]string{"base_url": "https://nvcr.io"})
	req := MirrorProfileRequest{Name: "p", Target: pypiTarget(), Sources: []MirrorProfileSourceRequest{
		{SourceID: pypi.ID, Primary: true}, {SourceID: hub.ID}, {SourceID: ghcr.ID},
	}}
	dto, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, req)
	if err != nil {
		t.Fatal(err)
	}
	if got := profileDTOOffsets(dto); !maps.Equal(got, map[string]int{"dockerhub": 0, "ghcr": 1}) {
		t.Fatalf("created offsets = %v", got)
	}
	raw, _ := json.Marshal(dto.Sources[0])
	if strings.Contains(string(raw), "port_offset") {
		t.Fatalf("a pypi source shows a port offset: %s", raw)
	}
	if st := m.storedProfile(t, dto.ID); st.Sources[0].PortOffset != -1 || st.Sources[2].PortOffset != 1 {
		t.Fatalf("stored = %+v", st.Sources)
	}
	// Drop dockerhub, add nvcr in front: ghcr keeps 1, nvcr takes 0.
	req.Sources = []MirrorProfileSourceRequest{{SourceID: nvcr.ID}, {SourceID: pypi.ID, Primary: true}, {SourceID: ghcr.ID}}
	dto, err = m.svc.UpdateMirrorProfile(m.e.ctx, m.system, dto.ID, req)
	if err != nil {
		t.Fatal(err)
	}
	if got := profileDTOOffsets(dto); !maps.Equal(got, map[string]int{"nvcr": 0, "ghcr": 1}) {
		t.Fatalf("updated offsets = %v", got)
	}
}

// A type change of a source between an own-port type and another is refused
// while a profile holds it (its profiles' offsets would no longer fit); an
// unheld source may change, and a held one may change between types without
// an own port.
func TestMirrorSourceOwnPortTypeChangeRefused(t *testing.T) {
	m := newMirrorFixture(t)
	m.reportServe(t, m.st.ID, mirrorPypiType(1), mirrorOCITypeDTO(), mirrorFilesTypeDTO())
	ghcr := m.typedSource(t, "ghcr", "oci", map[string]string{"base_url": "https://ghcr.io"})
	files := m.typedSource(t, "github", "files", map[string]string{"base_url": "https://github.com"})
	toFiles := MirrorSourceRequest{Name: "ghcr", Type: "files", Config: map[string]string{"base_url": "https://ghcr.io"}}
	// Unheld: allowed both ways.
	if _, err := m.svc.UpdateMirrorSource(m.e.ctx, m.system, ghcr.ID, toFiles); err != nil {
		t.Fatalf("an unheld type change refused: %v", err)
	}
	toOCI := MirrorSourceRequest{Name: "ghcr", Type: "oci", Config: map[string]string{"base_url": "https://ghcr.io"}}
	if _, err := m.svc.UpdateMirrorSource(m.e.ctx, m.system, ghcr.ID, toOCI); err != nil {
		t.Fatalf("an unheld type change back refused: %v", err)
	}
	if _, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{
		Name: "p", Sources: []MirrorProfileSourceRequest{{SourceID: ghcr.ID}, {SourceID: files.ID, Primary: true}},
	}); err != nil {
		t.Fatal(err)
	}
	_, err := m.svc.UpdateMirrorSource(m.e.ctx, m.system, ghcr.ID, toFiles)
	if !errors.Is(err, ErrMirrorProfileConflict) || !strings.Contains(err.Error(), "own port") {
		t.Fatalf("a held oci source turned files = %v", err)
	}
	_, err = m.svc.UpdateMirrorSource(m.e.ctx, m.system, files.ID, MirrorSourceRequest{Name: "github", Type: "oci", Config: map[string]string{"base_url": "https://github.com"}})
	if !errors.Is(err, ErrMirrorProfileConflict) {
		t.Fatalf("a held files source turned oci = %v", err)
	}
}

// The source recheck assigns offsets too: a profile written while its
// source's type had no own port gets an offset once the type reports one
// and the source is written again.
func TestMirrorSourceRecheckAssignsPortOffsets(t *testing.T) {
	m := newMirrorFixture(t)
	plain := MirrorTypeDTO{Type: "reg", AdapterVersion: 1, ConfigFields: []MirrorFieldDTO{{Name: "base_url", Kind: "url", Required: true}}}
	m.reportServe(t, m.st.ID, mirrorPypiType(1), plain)
	src := m.typedSource(t, "reg", "reg", map[string]string{"base_url": "https://r.example.com"})
	dto, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{Name: "p", Sources: []MirrorProfileSourceRequest{{SourceID: src.ID}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := m.storedProfile(t, dto.ID).Sources[0].PortOffset; got != -1 {
		t.Fatalf("offset before = %d", got)
	}
	owned := plain
	owned.AdapterVersion, owned.OwnPort = 2, true
	m.reportServe(t, m.st.ID, mirrorPypiType(1), owned)
	if _, err := m.svc.UpdateMirrorSource(m.e.ctx, m.system, src.ID, MirrorSourceRequest{Name: "reg", Type: "reg", Config: map[string]string{"base_url": "https://r2.example.com"}}); err != nil {
		t.Fatal(err)
	}
	if got := m.storedProfile(t, dto.ID).Sources[0].PortOffset; got != 0 {
		t.Fatalf("offset after the recheck = %d, want 0", got)
	}
}

// TestMirrorProfileTwoDockerHubSourcesRefused: a profile holds at most one
// oci source with library_prefix true (Docker Hub's), on a profile write and
// on a source edit that flips the flag.
func TestMirrorProfileTwoDockerHubSourcesRefused(t *testing.T) {
	m := newMirrorFixture(t)
	m.reportAptOCI(t)
	hub := m.typedSource(t, "dockerhub", "oci", dockerHubConfig())
	hub2 := m.typedSource(t, "dockerhub2", "oci", dockerHubConfig())
	other := m.typedSource(t, "mirror", "oci", map[string]string{"base_url": "https://mirror.example.com", "library_prefix": "false"})
	_, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{Name: "two", Sources: []MirrorProfileSourceRequest{{SourceID: hub.ID}, {SourceID: hub2.ID}}})
	if !errors.Is(err, ErrMirrorProfileConflict) || !strings.Contains(err.Error(), "two Docker Hub sources (library_prefix) in one profile") {
		t.Fatalf("two Docker Hub sources = %v", err)
	}
	if _, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{Name: "one", Sources: []MirrorProfileSourceRequest{{SourceID: hub.ID}, {SourceID: other.ID}}}); err != nil {
		t.Fatalf("one Docker Hub source refused: %v", err)
	}
	_, err = m.svc.UpdateMirrorSource(m.e.ctx, m.system, other.ID, MirrorSourceRequest{
		Name: "mirror", Type: "oci", Config: map[string]string{"base_url": "https://mirror.example.com", "library_prefix": "true"},
	})
	if !errors.Is(err, ErrMirrorProfileConflict) || !strings.Contains(err.Error(), "Docker Hub") {
		t.Fatalf("a source edit making a second Docker Hub source = %v", err)
	}
}

// A port offset is no prefill input: a profile whose offsets alone differ
// (one written before its source's type had an own port) restarts nothing.
func TestPrefillRestartTriggerIgnoresPortOffsets(t *testing.T) {
	cur := routing.MirrorProfile{Sources: []routing.MirrorProfileSource{{SourceID: "a", PortOffset: -1}}}
	next := routing.MirrorProfile{Sources: []routing.MirrorProfileSource{{SourceID: "a", PortOffset: 0}}}
	if got := prefillRestartTrigger(cur, next); got != "" {
		t.Fatalf("offset change trigger = %q", got)
	}
	next.Sources[0].Primary = true
	if got := prefillRestartTrigger(cur, next); got != routing.MirrorPrefillTriggerSourcesChanged {
		t.Fatalf("primary change trigger = %q", got)
	}
}

// checkOwnPortTypeChange reads a held link's offset as an own port when no
// storage server reports the source's current type right now: changing it to
// a type without an own port is refused, to an own-port type allowed; an
// unheld source or an unchanged type is never refused.
func TestOwnPortTypeChangeUnknownCurrentType(t *testing.T) {
	types := map[string]MirrorTypeDTO{"oci": mirrorOCITypeDTO(), "files": mirrorFilesTypeDTO()}
	cur := routing.MirrorSource{ID: "s", Name: "reg", Type: "gone"}
	held := []routing.MirrorProfile{{Name: "p", Sources: []routing.MirrorProfileSource{{SourceID: "s", PortOffset: 2}}}}
	toFiles, toOCI := cur, cur
	toFiles.Type, toOCI.Type = "files", "oci"
	if err := checkOwnPortTypeChange(cur, toFiles, held, types); !errors.Is(err, ErrMirrorProfileConflict) || !strings.Contains(err.Error(), `profile "p"`) {
		t.Fatalf("unknown type with a held offset to files = %v", err)
	}
	if err := checkOwnPortTypeChange(cur, toOCI, held, types); err != nil {
		t.Fatalf("unknown type with a held offset to oci = %v", err)
	}
	noOffset := []routing.MirrorProfile{{Name: "p", Sources: []routing.MirrorProfileSource{{SourceID: "s", PortOffset: -1}}}}
	if err := checkOwnPortTypeChange(cur, toFiles, noOffset, types); err != nil {
		t.Fatalf("unknown type without an offset to files = %v", err)
	}
	if err := checkOwnPortTypeChange(cur, toOCI, noOffset, types); !errors.Is(err, ErrMirrorProfileConflict) {
		t.Fatalf("unknown type without an offset to oci = %v", err)
	}
	if err := checkOwnPortTypeChange(cur, toFiles, nil, types); err != nil {
		t.Fatalf("unheld source = %v", err)
	}
	if err := checkOwnPortTypeChange(cur, cur, held, types); err != nil {
		t.Fatalf("unchanged type = %v", err)
	}
}

// decodedConfigs are the readable configs of sources by id, as the client
// document's loader decodes them (an unreadable one is missing).
func decodedConfigs(sources map[string]routing.MirrorSource) map[string]map[string]string {
	out := map[string]map[string]string{}
	for id, src := range sources {
		if cfg, err := decodeMirrorSourceConfig(src); err == nil {
			out[id] = cfg
		}
	}
	return out
}

// testSetupCommands is mirrorSetupCommands over prof's sources, configs
// decoded as the document's loader does.
func testSetupCommands(prof routing.MirrorProfile, sources map[string]routing.MirrorSource, client *MirrorClientCaps, containers, ociPorts bool) []MirrorSetupCommandDTO {
	return mirrorSetupCommands(newMirrorSetupInput(prof, sources, decodedConfigs(sources)), client, containers, ociPorts)
}

// setupSource is a stored source of typ with config, for the setup command
// tests that call mirrorSetupCommands directly.
func setupSource(t *testing.T, id, name, typ string, config map[string]string) routing.MirrorSource {
	t.Helper()
	raw, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	return routing.MirrorSource{ID: id, Name: name, Type: typ, ConfigJSON: string(raw)}
}

// setupSourcesAptOCI are pypi (primary), hf, the ubuntu and ubuntu-security
// presets, dockerhub (offset 0) and ghcr (offset 1), with the profile listing
// them in that order.
func setupSourcesAptOCI(t *testing.T) (map[string]routing.MirrorSource, routing.MirrorProfile) {
	t.Helper()
	sources := map[string]routing.MirrorSource{}
	for _, s := range []routing.MirrorSource{
		setupSource(t, "p", "pypi", "pypi", map[string]string{"index_url": "https://pypi.org/simple"}),
		setupSource(t, "h", "hf", "huggingface", map[string]string{"base_url": "https://huggingface.co"}),
		setupSource(t, "u", "ubuntu", "apt", ubuntuAptConfig()),
		setupSource(t, "us", "ubuntu-security", "apt", map[string]string{"base_url": "https://security.ubuntu.com/ubuntu/", "suite_suffixes": "-security", "components": "main,universe"}),
		setupSource(t, "d", "dockerhub", "oci", dockerHubConfig()),
		setupSource(t, "g", "ghcr", "oci", map[string]string{"base_url": "https://ghcr.io", "auth_host": "ghcr.io", "library_prefix": "false"}),
	} {
		sources[s.ID] = s
	}
	prof := routing.MirrorProfile{Sources: []routing.MirrorProfileSource{
		{SourceID: "p", Primary: true, PortOffset: -1},
		{SourceID: "h", PortOffset: -1},
		{SourceID: "u", PortOffset: -1},
		{SourceID: "us", PortOffset: -1},
		{SourceID: "d", PortOffset: 0},
		{SourceID: "g", PortOffset: 1},
	}}
	return sources, prof
}

// setupClient is a client report of port 7480 with OCI base port base and
// one native target whose binary reports flags.
func setupClient(base int, flags ...string) *MirrorClientCaps {
	return &MirrorClientCaps{Port: 7480, OCIBasePort: base, Setup: []MirrorSetupStatus{{Target: "native", Binary: "/opt/a", Flags: flags}}}
}

var setupAllFlags = []string{"hf", "no-pypi", "apt", "oci", "docker"}

// oneSetupCommand is the only command of cmds.
func oneSetupCommand(t *testing.T, what string, cmds []MirrorSetupCommandDTO) MirrorSetupCommandDTO {
	t.Helper()
	if len(cmds) != 1 {
		t.Fatalf("%s: commands = %#v, want one", what, cmds)
	}
	return cmds[0]
}

// TestSetupCommandsAptOCI: with every flag, the command lists the system
// tools, the apt sources with their base URLs, the oci ports (base plus
// offset) in profile order and the Docker Hub source; apt_toggles and
// docker_restart follow --apt and --docker. A row without a flag, or an
// agent without mirror_oci_ports, drops that part.
func TestSetupCommandsAptOCI(t *testing.T) {
	sources, prof := setupSourcesAptOCI(t)
	got := oneSetupCommand(t, "all flags", testSetupCommands(prof, sources, setupClient(7481, setupAllFlags...), false, true))
	want := MirrorSetupCommandDTO{
		Target:        "native",
		Command:       "sudo /opt/a mirror-setup --port 7480 --system-tools --pypi pypi --hf hf --apt ubuntu=https://archive.ubuntu.com/ubuntu/,ubuntu-security=https://security.ubuntu.com/ubuntu/ --oci dockerhub=7481,ghcr=7482 --docker dockerhub",
		AptToggles:    true,
		DockerRestart: true,
	}
	if got != want {
		t.Fatalf("command = %#v\nwant %#v", got, want)
	}
	raw, _ := json.Marshal(got)
	if !strings.Contains(string(raw), `"apt_toggles":true,"docker_restart":true`) {
		t.Fatalf("JSON = %s", raw)
	}
	got = oneSetupCommand(t, "containers", testSetupCommands(prof, sources, setupClient(7481, setupAllFlags...), true, true))
	if !strings.HasSuffix(got.Command, " --docker dockerhub --containers") {
		t.Fatalf("with containers: %q", got.Command)
	}
	cases := []struct {
		what     string
		flags    []string
		declared bool
		want     string
		apt, dr  bool
	}{
		{"no docker flag", []string{"hf", "apt", "oci"}, true, "sudo /opt/a mirror-setup --port 7480 --system-tools --pypi pypi --hf hf --apt ubuntu=https://archive.ubuntu.com/ubuntu/,ubuntu-security=https://security.ubuntu.com/ubuntu/ --oci dockerhub=7481,ghcr=7482", true, false},
		{"no oci flag", []string{"hf", "apt", "docker"}, true, "sudo /opt/a mirror-setup --port 7480 --system-tools --pypi pypi --hf hf --apt ubuntu=https://archive.ubuntu.com/ubuntu/,ubuntu-security=https://security.ubuntu.com/ubuntu/", true, false},
		{"no apt flag", []string{"oci", "docker"}, true, "sudo /opt/a mirror-setup --port 7480 --system-tools --pypi pypi --oci dockerhub=7481,ghcr=7482 --docker dockerhub", false, true},
		{"agent without mirror_oci_ports", setupAllFlags, false, "sudo /opt/a mirror-setup --port 7480 --system-tools --pypi pypi --hf hf --apt ubuntu=https://archive.ubuntu.com/ubuntu/,ubuntu-security=https://security.ubuntu.com/ubuntu/", true, false},
	}
	for _, tc := range cases {
		got := oneSetupCommand(t, tc.what, testSetupCommands(prof, sources, setupClient(7481, tc.flags...), false, tc.declared))
		if got.Command != tc.want || got.AptToggles != tc.apt || got.DockerRestart != tc.dr {
			t.Errorf("%s: %#v\nwant %q apt_toggles=%v docker_restart=%v", tc.what, got, tc.want, tc.apt, tc.dr)
		}
	}
}

// TestSetupCommandsAptOnly: a profile of apt sources alone gets a command
// without --system-tools on a row with the apt flag, and none without it;
// an oci-only profile likewise needs the oci flag.
func TestSetupCommandsAptOnly(t *testing.T) {
	deb := setupSource(t, "deb", "debian", "apt", map[string]string{"base_url": "https://deb.debian.org/debian/", "components": "main"})
	sources := map[string]routing.MirrorSource{deb.ID: deb}
	prof := routing.MirrorProfile{Sources: []routing.MirrorProfileSource{{SourceID: deb.ID, PortOffset: -1}}}
	got := oneSetupCommand(t, "apt only", testSetupCommands(prof, sources, setupClient(7481, setupAllFlags...), false, true))
	if got.Command != "sudo /opt/a mirror-setup --port 7480 --apt debian=https://deb.debian.org/debian/" || !got.AptToggles || got.DockerRestart {
		t.Fatalf("apt only: %#v", got)
	}
	if cmds := testSetupCommands(prof, sources, setupClient(7481, "hf", "no-pypi", "oci", "docker"), false, true); len(cmds) != 0 {
		t.Fatalf("apt only without the apt flag: %#v", cmds)
	}
	hub := setupSource(t, "d", "dockerhub", "oci", dockerHubConfig())
	sources[hub.ID] = hub
	oci := routing.MirrorProfile{Sources: []routing.MirrorProfileSource{{SourceID: hub.ID, PortOffset: 0}}}
	got = oneSetupCommand(t, "oci only", testSetupCommands(oci, sources, setupClient(7481, setupAllFlags...), true, true))
	if got.Command != "sudo /opt/a mirror-setup --port 7480 --oci dockerhub=7481 --docker dockerhub --containers" || got.AptToggles || !got.DockerRestart {
		t.Fatalf("oci only: %#v", got)
	}
	if cmds := testSetupCommands(oci, sources, setupClient(7481, "apt", "docker"), false, true); len(cmds) != 0 {
		t.Fatalf("oci only without the oci flag: %#v", cmds)
	}
}

// TestSetupCommandsOCIWithoutBasePort: an agent that reports no OCI base
// port gets neither --oci nor --docker.
func TestSetupCommandsOCIWithoutBasePort(t *testing.T) {
	sources, prof := setupSourcesAptOCI(t)
	got := oneSetupCommand(t, "no base port", testSetupCommands(prof, sources, setupClient(0, setupAllFlags...), false, true))
	if strings.Contains(got.Command, "--oci") || strings.Contains(got.Command, "--docker") || got.DockerRestart {
		t.Fatalf("without a base port: %#v", got)
	}
	if !strings.HasSuffix(got.Command, "--apt ubuntu=https://archive.ubuntu.com/ubuntu/,ubuntu-security=https://security.ubuntu.com/ubuntu/") {
		t.Fatalf("without a base port: %q", got.Command)
	}
}

// TestSetupCommandsOCIPortRule: the agent's static port rule (1024..65535,
// not the client port, no port twice) leaves an unusable source out of
// --oci, and out of --docker when it is the Docker Hub source.
func TestSetupCommandsOCIPortRule(t *testing.T) {
	sources, prof := setupSourcesAptOCI(t)
	ociPart := func(c *MirrorClientCaps) MirrorSetupCommandDTO {
		t.Helper()
		got := oneSetupCommand(t, "port rule", testSetupCommands(prof, sources, c, false, true))
		_, part, found := strings.Cut(got.Command, " --apt ubuntu=https://archive.ubuntu.com/ubuntu/,ubuntu-security=https://security.ubuntu.com/ubuntu/")
		if !found {
			t.Fatalf("no --apt part in %q", got.Command)
		}
		got.Command = strings.TrimSpace(part)
		return got
	}
	// Base 65535: offset 1 lands on 65536.
	if got := ociPart(setupClient(65535, setupAllFlags...)); got.Command != "--oci dockerhub=65535 --docker dockerhub" || !got.DockerRestart {
		t.Fatalf("base 65535: %#v", got)
	}
	// Base 7479: ghcr's offset 1 lands on the client port 7480.
	if got := ociPart(setupClient(7479, setupAllFlags...)); got.Command != "--oci dockerhub=7479 --docker dockerhub" {
		t.Fatalf("offset on the client port: %#v", got)
	}
	// Base 7480: Docker Hub's offset 0 is the client port, so no --docker.
	if got := ociPart(setupClient(7480, setupAllFlags...)); got.Command != "--oci ghcr=7481" || got.DockerRestart {
		t.Fatalf("Docker Hub on the client port: %#v", got)
	}
	// A base outside 1024..65535 names no port.
	if got := ociPart(setupClient(1023, setupAllFlags...)); got.Command != "" {
		t.Fatalf("base 1023: %#v", got)
	}
	// Two sources on one port (offsets the gateway never assigns): the
	// first keeps it.
	twice := prof
	twice.Sources = slices.Clone(prof.Sources)
	twice.Sources[5].PortOffset = 0
	got := oneSetupCommand(t, "port twice", testSetupCommands(twice, sources, setupClient(7481, "oci"), false, true))
	if !strings.HasSuffix(got.Command, " --oci dockerhub=7481") {
		t.Fatalf("port twice: %q", got.Command)
	}
	routes := mirrorOCIRoutes(newMirrorSetupInput(twice, sources, decodedConfigs(sources)), setupClient(7481), true)
	if len(routes) != 2 || routes[0].Port != 7481 || routes[1].Port != 0 {
		t.Fatalf("routes with a port twice = %+v", routes)
	}
}

// TestSetupCommandQuotesURL: an apt base URL holding a shell metacharacter
// single-quotes the whole --apt value.
func TestSetupCommandQuotesURL(t *testing.T) {
	src := setupSource(t, "a", "local", "apt", map[string]string{"base_url": "https://apt.example.org/~ops/debian/", "components": "main"})
	prof := routing.MirrorProfile{Sources: []routing.MirrorProfileSource{{SourceID: src.ID, PortOffset: -1}}}
	got := oneSetupCommand(t, "quoted", testSetupCommands(prof, map[string]routing.MirrorSource{src.ID: src}, setupClient(7481, "apt"), false, true))
	if got.Command != "sudo /opt/a mirror-setup --port 7480 --apt 'local=https://apt.example.org/~ops/debian/'" {
		t.Fatalf("command = %q", got.Command)
	}
}

// TestSetupCommandsListCap: mirror-setup takes at most 16 apt and 16 oci
// sources; the command lists the first 16 of each in profile order (a
// profile write refuses more, TestMirrorProfileSetupListCap).
func TestSetupCommandsListCap(t *testing.T) {
	sources := map[string]routing.MirrorSource{}
	var prof routing.MirrorProfile
	var want []string
	for i := range 17 {
		name := "apt" + strconv.Itoa(i)
		src := setupSource(t, name, name, "apt", map[string]string{"base_url": "https://apt.example.org/" + name + "/", "components": "main"})
		sources[src.ID] = src
		prof.Sources = append(prof.Sources, routing.MirrorProfileSource{SourceID: src.ID, PortOffset: -1})
		if i < 16 {
			want = append(want, name+"=https://apt.example.org/"+name+"/")
		}
	}
	got := oneSetupCommand(t, "17 apt sources", testSetupCommands(prof, sources, setupClient(7481, "apt"), false, true))
	if got.Command != "sudo /opt/a mirror-setup --port 7480 --apt "+strings.Join(want, ",") {
		t.Fatalf("command = %q", got.Command)
	}
	// --oci likewise: the first 16 usable ports.
	prof, want = routing.MirrorProfile{}, nil
	for i := range 17 {
		name := "oci" + strconv.Itoa(i)
		src := setupSource(t, name, name, "oci", map[string]string{"base_url": "https://" + name + ".example.org"})
		sources[src.ID] = src
		prof.Sources = append(prof.Sources, routing.MirrorProfileSource{SourceID: src.ID, PortOffset: i})
		if i < 16 {
			want = append(want, name+"="+strconv.Itoa(7481+i))
		}
	}
	got = oneSetupCommand(t, "17 oci sources", testSetupCommands(prof, sources, setupClient(7481, "oci"), false, true))
	if got.Command != "sudo /opt/a mirror-setup --port 7480 --oci "+strings.Join(want, ",") {
		t.Fatalf("command = %q", got.Command)
	}
}

// TestMirrorProfileSetupListCap: a profile holds at most 16 apt and at most
// 16 oci sources, mirror-setup's --apt and --oci limits.
func TestMirrorProfileSetupListCap(t *testing.T) {
	m := newMirrorFixture(t)
	m.reportAptOCI(t)
	create := func(typ string, n int) error {
		var srcs []MirrorProfileSourceRequest
		for range n {
			name := typ + strconv.Itoa(len(srcs)) + "-" + strconv.Itoa(n)
			cfg := map[string]string{"base_url": "https://" + name + ".example.org/", "components": "main"}
			if typ == "oci" {
				cfg = map[string]string{"base_url": "https://" + name + ".example.org"}
			}
			src := m.typedSource(t, name, typ, cfg)
			srcs = append(srcs, MirrorProfileSourceRequest{SourceID: src.ID})
		}
		target := map[string]string{}
		if typ == "apt" {
			target["codename"] = "noble"
		}
		_, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{Name: typ + strconv.Itoa(n), Target: target, Sources: srcs})
		return err
	}
	for _, typ := range []string{"apt", "oci"} {
		if err := create(typ, 16); err != nil {
			t.Fatalf("16 %s sources: %v", typ, err)
		}
		err := create(typ, 17)
		if !errors.Is(err, ErrMirrorProfileConflict) || !strings.Contains(err.Error(), "more than 16 "+typ+" sources in one profile") {
			t.Fatalf("17 %s sources = %v", typ, err)
		}
	}
}

// TestServerMirrorOCIRoutes: the server's mirror lists each oci source with
// its forwarder port, upstream registry and Docker Hub flag, to a viewer of
// the server; the port is 0 while the agent lacks mirror_oci_ports, and the
// list is empty for a profile without oci sources.
func TestServerMirrorOCIRoutes(t *testing.T) {
	m := newMirrorFixture(t)
	m.reportAptOCI(t)
	hub := m.typedSource(t, "dockerhub", "oci", dockerHubConfig())
	ghcr := m.typedSource(t, "ghcr", "oci", map[string]string{"base_url": "https://ghcr.io", "auth_host": "ghcr.io", "library_prefix": "false"})
	prof, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{Name: "oci", Sources: []MirrorProfileSourceRequest{{SourceID: hub.ID}, {SourceID: ghcr.ID}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.svc.PutServerMirror(m.e.ctx, m.system, m.ai.ID, ServerMirrorRequest{ProfileID: &prof.ID}); err != nil {
		t.Fatal(err)
	}
	m.reportClient(t, m.ai.ID, MirrorClientCaps{
		Port: 7480, OCIBasePort: 7481, Sources: []MirrorSourceStatus{}, Config: []MirrorConfigStatus{},
		Setup: []MirrorSetupStatus{{Target: "native", Binary: "/opt/a", State: "absent", Flags: []string{"oci", "docker"}}},
	})
	m.features[m.ai.ID] = []string{AgentFeatureMirrorClient, AgentFeatureMirrorOCIPorts}
	dto, err := m.svc.ServerMirror(m.e.ctx, m.aiCM, m.ai.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := []MirrorOCIRouteDTO{
		{Source: "dockerhub", Port: 7481, Registry: "registry-1.docker.io", DockerHub: true},
		{Source: "ghcr", Port: 7482, Registry: "ghcr.io", DockerHub: false},
	}
	if !slices.Equal(dto.OCIRoutes, want) {
		t.Fatalf("oci routes = %+v", dto.OCIRoutes)
	}
	cmd := oneSetupCommand(t, "viewer", dto.SetupCommands)
	if cmd.Command != "sudo /opt/a mirror-setup --port 7480 --oci dockerhub=7481,ghcr=7482 --docker dockerhub" || !cmd.DockerRestart {
		t.Fatalf("setup command = %#v", cmd)
	}
	raw, _ := json.Marshal(dto.OCIRoutes[0])
	if string(raw) != `{"source":"dockerhub","port":7481,"registry":"registry-1.docker.io","docker_hub":true}` {
		t.Fatalf("route JSON = %s", raw)
	}
	// Without mirror_oci_ports the agent binds no oci port.
	m.features[m.ai.ID] = []string{AgentFeatureMirrorClient}
	if dto, err = m.svc.ServerMirror(m.e.ctx, m.aiCM, m.ai.ID); err != nil || len(dto.OCIRoutes) != 2 || dto.OCIRoutes[0].Port != 0 || dto.OCIRoutes[1].Port != 0 {
		t.Fatalf("without mirror_oci_ports: %+v, %v", dto.OCIRoutes, err)
	}
	// A profile without oci sources lists none, as [].
	pypi := m.source(t, "pypi", "https://pypi.org/simple", "")
	plain := m.profile(t, "plain", MirrorProfileSourceRequest{SourceID: pypi.ID, Primary: true})
	if _, err := m.svc.PutServerMirror(m.e.ctx, m.system, m.ai.ID, ServerMirrorRequest{ProfileID: &plain.ID}); err != nil {
		t.Fatal(err)
	}
	dto, err = m.svc.ServerMirror(m.e.ctx, m.aiCM, m.ai.ID)
	raw, _ = json.Marshal(dto)
	if err != nil || dto.OCIRoutes == nil || len(dto.OCIRoutes) != 0 || !strings.Contains(string(raw), `"oci_routes":[]`) {
		t.Fatalf("without oci sources: %s, %v", raw, err)
	}
	// An unassigned server lists none either.
	if _, err := m.svc.PutServerMirror(m.e.ctx, m.system, m.ai.ID, ServerMirrorRequest{}); err != nil {
		t.Fatal(err)
	}
	if dto, err = m.svc.ServerMirror(m.e.ctx, m.aiCM, m.ai.ID); err != nil || dto.OCIRoutes == nil || len(dto.OCIRoutes) != 0 {
		t.Fatalf("unassigned: %+v, %v", dto.OCIRoutes, err)
	}
}

// TestMirrorProfileSetupListCapOnRecheck: a source edit that would make a
// profile hold a 17th apt source (a pypi extra turned apt) is refused by the
// recheck of the profiles holding it. (A 17th oci source cannot arise this
// way: a held source's change to an own-port type is refused first,
// checkOwnPortTypeChange.)
func TestMirrorProfileSetupListCapOnRecheck(t *testing.T) {
	m := newMirrorFixture(t)
	m.reportAptOCI(t)
	pypi := m.source(t, "pypi", "https://pypi.org/simple", "")
	extra := m.source(t, "extra", "https://pypi.example.org/simple", "")
	srcs := []MirrorProfileSourceRequest{{SourceID: pypi.ID, Primary: true}, {SourceID: extra.ID}}
	for i := range 16 {
		name := "apt" + strconv.Itoa(i)
		src := m.typedSource(t, name, "apt", map[string]string{"base_url": "https://" + name + ".example.org/", "components": "main"})
		srcs = append(srcs, MirrorProfileSourceRequest{SourceID: src.ID})
	}
	target := map[string]string{"platform": "linux-x86_64", "python_version": "3.12", "codename": "noble"}
	if _, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{Name: "full", Target: target, Sources: srcs}); err != nil {
		t.Fatalf("16 apt sources: %v", err)
	}
	_, err := m.svc.UpdateMirrorSource(m.e.ctx, m.system, extra.ID, MirrorSourceRequest{
		Name: "extra", Type: "apt", Config: map[string]string{"base_url": "https://extra.example.org/", "components": "main"},
	})
	if !errors.Is(err, ErrMirrorProfileConflict) || !strings.Contains(err.Error(), "more than 16 apt sources in one profile") {
		t.Fatalf("a source edit making a 17th apt source = %v", err)
	}
}

// TestSetupUnreadableOCIConfigFollowsDocument: an oci source whose stored
// config cannot be read still routes with its port offset in the client
// document (without config, so without library_prefix). The setup command
// and the oci routes follow the document: the source stays in --oci with
// its port, as a source that is not Docker Hub's (no --docker), with no
// registry.
func TestSetupUnreadableOCIConfigFollowsDocument(t *testing.T) {
	m := newMirrorDocFixture(t)
	m.reportAptOCI(t)
	hub := m.typedSource(t, "dockerhub", "oci", dockerHubConfig())
	ghcr := m.typedSource(t, "ghcr", "oci", map[string]string{"base_url": "https://ghcr.io", "auth_host": "ghcr.io", "library_prefix": "false"})
	p, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{Name: "oci", Sources: []MirrorProfileSourceRequest{{SourceID: hub.ID}, {SourceID: ghcr.ID}}})
	if err != nil {
		t.Fatal(err)
	}
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: hub.ID}, StorageMirrorSourceRequest{SourceID: ghcr.ID})
	m.assign(t, m.ai.ID, p.ID, false)
	m.features[m.ai.ID] = []string{AgentFeatureMirrorClient, AgentFeatureMirrorOCIPorts}
	m.reportClient(t, m.ai.ID, MirrorClientCaps{
		Port: 7480, OCIBasePort: 7481, Sources: []MirrorSourceStatus{}, Config: []MirrorConfigStatus{},
		Setup: []MirrorSetupStatus{{Target: "native", Binary: "/opt/a", State: "absent", Flags: []string{"oci", "docker"}}},
	})
	stored, err := m.e.routes.MirrorSources(m.e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, src := range stored {
		if src.ID == hub.ID {
			src.ConfigJSON = "{not json"
			if err := m.e.routes.UpdateMirrorSource(m.e.ctx, src); err != nil {
				t.Fatal(err)
			}
		}
	}
	doc := m.doc(t, m.ai.ID)
	if doc.Mirror == nil || len(doc.Mirror.Sources) != 2 {
		t.Fatalf("client section = %+v", doc.Mirror)
	}
	if r := doc.Mirror.Sources[0]; r.Name != "dockerhub" || r.PortOffset == nil || *r.PortOffset != 0 || r.Config != nil {
		t.Fatalf("document route of the unreadable source = %+v", r)
	}
	dto, err := m.svc.ServerMirror(m.e.ctx, m.aiCM, m.ai.ID)
	if err != nil {
		t.Fatal(err)
	}
	cmd := oneSetupCommand(t, "unreadable config", dto.SetupCommands)
	if cmd.Command != "sudo /opt/a mirror-setup --port 7480 --oci dockerhub=7481,ghcr=7482" || cmd.DockerRestart {
		t.Fatalf("setup command = %#v", cmd)
	}
	want := []MirrorOCIRouteDTO{
		{Source: "dockerhub", Port: 7481, Registry: "", DockerHub: false},
		{Source: "ghcr", Port: 7482, Registry: "ghcr.io", DockerHub: false},
	}
	if !slices.Equal(dto.OCIRoutes, want) {
		t.Fatalf("oci routes = %+v", dto.OCIRoutes)
	}
}
