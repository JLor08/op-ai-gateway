// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// Bounds and fixed values of the mirror's portal objects.
const (
	// mirrorKeyBytes is the random length of a read key (64 hex chars).
	mirrorKeyBytes            = 32
	maxMirrorRedirectHosts    = 16
	maxMirrorPrefillEntries   = 500
	maxMirrorPrefillSpecBytes = 4 << 10
	maxMirrorFieldValueBytes  = 2048
	maxMirrorProfileNameRunes = 64
	maxMirrorCredentialEnvLen = 128
	// mirrorPrimaryType is the source type whose profile sources need one
	// default index (spec 5.2, Ruling 6).
	mirrorPrimaryType = "pypi"
	// The forwarder's port range (mirror_client_port).
	minMirrorClientPort = 1024
	maxMirrorClientPort = 65535
)

var (
	mirrorSourceNameRE    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	mirrorCredentialEnvRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	mirrorHostLabelRE     = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	mirrorShellSafeRE     = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)
	// mirrorReservedNames are the first path segments the storage listener
	// and the internal endpoint use themselves.
	mirrorReservedNames = []string{"v1", "r", "files"}
)

// mirrorRuntime is the mirror's volatile state on the Service. writeMu
// serializes the config writes (sources, profiles, settings, identities and
// the storage-role removal check), so an in-use check and the write it guards
// cannot interleave with another write. mu guards the agents' latest mirror
// capability blocks (Ruling 11: client status and live usage are in memory),
// which win over the stored copies.
type mirrorRuntime struct {
	writeMu sync.Mutex

	mu     sync.Mutex
	serve  map[string]MirrorCaps
	client map[string]MirrorClientCaps
}

// noteMirrorCaps records the agent's latest mirror (serve) and mirror_client
// blocks; a nil block leaves the previous one.
func (s *Service) noteMirrorCaps(serverID string, serve *MirrorCaps, client *MirrorClientCaps) {
	s.mirror.mu.Lock()
	defer s.mirror.mu.Unlock()
	if serve != nil {
		if s.mirror.serve == nil {
			s.mirror.serve = map[string]MirrorCaps{}
		}
		s.mirror.serve[serverID] = *serve
	}
	if client != nil {
		if s.mirror.client == nil {
			s.mirror.client = map[string]MirrorClientCaps{}
		}
		s.mirror.client[serverID] = *client
	}
}

// mirrorCapsOf returns the server's mirror blocks: the in-memory ones, else
// the stored copies (after a gateway restart, before the first report). A
// block never reported, or stored unreadable, is nil.
func (s *Service) mirrorCapsOf(ctx context.Context, serverID string) (*MirrorCaps, *MirrorClientCaps, error) {
	s.mirror.mu.Lock()
	serve, haveServe := s.mirror.serve[serverID]
	client, haveClient := s.mirror.client[serverID]
	s.mirror.mu.Unlock()
	var outServe *MirrorCaps
	var outClient *MirrorClientCaps
	if haveServe {
		outServe = &serve
	}
	if haveClient {
		outClient = &client
	}
	if haveServe && haveClient {
		return outServe, outClient, nil
	}
	caps, ok, err := s.routes.TransferCapabilities(ctx, serverID)
	if err != nil || !ok {
		return outServe, outClient, err
	}
	if !haveServe && caps.MirrorJSON != "" {
		var v MirrorCaps
		if err := json.Unmarshal([]byte(caps.MirrorJSON), &v); err != nil {
			slog.Warn("mirror: stored mirror capabilities unreadable", "server_id", serverID, "err", err)
		} else {
			outServe = &v
		}
	}
	if !haveClient && caps.MirrorClientJSON != "" {
		var v MirrorClientCaps
		if err := json.Unmarshal([]byte(caps.MirrorClientJSON), &v); err != nil {
			slog.Warn("mirror: stored mirror client capabilities unreadable", "server_id", serverID, "err", err)
		} else {
			outClient = &v
		}
	}
	return outServe, outClient, nil
}

// mirrorTypeUnion is the union of the source-type descriptors the storage
// servers report, the highest adapter_version per type (Ruling 5). A server
// counts while it carries the storage role and has not been heard to lack
// mirror_serve: one whose features are not known yet (a gateway restart)
// keeps its stored descriptors, so a restart does not make types unknown.
func (s *Service) mirrorTypeUnion(ctx context.Context) (map[string]MirrorTypeDTO, error) {
	servers, err := s.routes.AIServers(ctx)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(servers, func(a, b routing.AIServer) int { return strings.Compare(a.ID, b.ID) })
	out := map[string]MirrorTypeDTO{}
	for _, srv := range servers {
		if !srv.HasRole(routing.ServerRoleStorage) {
			continue
		}
		if s.agentFeatures != nil && s.agentFeatures.Known(srv.ID) && !s.agentFeatures.Has(srv.ID, AgentFeatureMirrorServe) {
			continue
		}
		serve, _, err := s.mirrorCapsOf(ctx, srv.ID)
		if err != nil {
			return nil, err
		}
		if serve == nil {
			continue
		}
		for _, t := range serve.Types {
			if t.Type == "" {
				continue
			}
			if cur, ok := out[t.Type]; !ok || t.AdapterVersion > cur.AdapterVersion {
				out[t.Type] = normalizeMirrorType(t)
			}
		}
	}
	return out, nil
}

// normalizeMirrorType gives a descriptor's lists non-nil values.
func normalizeMirrorType(t MirrorTypeDTO) MirrorTypeDTO {
	if t.ConfigFields == nil {
		t.ConfigFields = []MirrorFieldDTO{}
	}
	if t.TargetFields == nil {
		t.TargetFields = []MirrorFieldDTO{}
	}
	if t.Presets == nil {
		t.Presets = []MirrorPresetDTO{}
	}
	return t
}

// authorizeMirrorRead admits system scope and anyone who manages at least
// one storage server (they serve the sources, run prefills and delete cache
// entries); everyone else is ErrPrincipalForbidden.
func (s *Service) authorizeMirrorRead(ctx context.Context, p auth.Token) error {
	if isSystem(p) {
		return nil
	}
	servers, err := s.storageManagedServers(ctx, p)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(servers, func(srv routing.AIServer) bool { return srv.HasRole(routing.ServerRoleStorage) }) {
		return nil
	}
	return ErrPrincipalForbidden
}

// mirrorState is one read of the mirror's persisted desired state.
type mirrorState struct {
	sources    []routing.MirrorSource
	byID       map[string]routing.MirrorSource
	profiles   []routing.MirrorProfile
	settings   []routing.StorageMirrorSettings
	identities []routing.MirrorIdentity
}

func (s *Service) loadMirrorState(ctx context.Context) (mirrorState, error) {
	var st mirrorState
	var err error
	if st.sources, err = s.routes.MirrorSources(ctx); err != nil {
		return st, err
	}
	if st.profiles, err = s.routes.MirrorProfiles(ctx); err != nil {
		return st, err
	}
	if st.settings, err = s.routes.StorageMirrorSettingsAll(ctx); err != nil {
		return st, err
	}
	if st.identities, err = s.routes.MirrorIdentities(ctx); err != nil {
		return st, err
	}
	st.byID = make(map[string]routing.MirrorSource, len(st.sources))
	for _, src := range st.sources {
		st.byID[src.ID] = src
	}
	return st, nil
}

// serverIDs are the servers whose transfer document the mirror shapes: every
// server holding a mirror identity or serving a source.
func (st mirrorState) serverIDs() map[string]bool {
	out := map[string]bool{}
	for _, id := range st.identities {
		out[id.ServerID] = true
	}
	for _, set := range st.settings {
		if len(set.Sources) > 0 {
			out[set.ServerID] = true
		}
	}
	return out
}

func (st mirrorState) identity(serverID, kind string) (routing.MirrorIdentity, bool) {
	for _, id := range st.identities {
		if id.ServerID == serverID && id.Kind == kind {
			return id, true
		}
	}
	return routing.MirrorIdentity{}, false
}

func (st mirrorState) settingsOf(serverID string) (routing.StorageMirrorSettings, bool) {
	for _, set := range st.settings {
		if set.ServerID == serverID {
			return set, true
		}
	}
	return routing.StorageMirrorSettings{}, false
}

func (st mirrorState) profile(id string) (routing.MirrorProfile, bool) {
	for _, p := range st.profiles {
		if p.ID == id {
			return p, true
		}
	}
	return routing.MirrorProfile{}, false
}

// sourceInUse reports whether a profile or a storage server references the
// source.
func (st mirrorState) sourceInUse(id string) bool {
	for _, p := range st.profiles {
		if slices.ContainsFunc(p.Sources, func(ps routing.MirrorProfileSource) bool { return ps.SourceID == id }) {
			return true
		}
	}
	for _, set := range st.settings {
		if slices.ContainsFunc(set.Sources, func(ss routing.StorageMirrorSource) bool { return ss.SourceID == id }) {
			return true
		}
	}
	return false
}

// mirrorWrite runs one config write under writeMu with the state read under
// it. After a successful write it publishes the transfer document of every
// server the mirror shaped before or shapes after the write, plus extra (the
// hook runs outside the lock). A failed write publishes nothing.
func (s *Service) mirrorWrite(ctx context.Context, fn func(st mirrorState) (extra []string, err error)) error {
	s.mirror.writeMu.Lock()
	before, err := s.loadMirrorState(ctx)
	if err != nil {
		s.mirror.writeMu.Unlock()
		return err
	}
	extra, err := fn(before)
	if err != nil {
		s.mirror.writeMu.Unlock()
		return err
	}
	after, afterErr := s.loadMirrorState(ctx)
	s.mirror.writeMu.Unlock()
	ids := before.serverIDs()
	if afterErr == nil {
		maps.Copy(ids, after.serverIDs())
	}
	for _, id := range extra {
		ids[id] = true
	}
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		s.transferDocumentChanged(id)
	}
	return nil
}

// mirrorStoreErr maps the store's mirror sentinels onto the portal's.
func mirrorStoreErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, routing.ErrMirrorNotFound):
		return ErrMirrorNotFound
	case errors.Is(err, routing.ErrMirrorNameTaken):
		return ErrMirrorNameTaken
	case errors.Is(err, store.ErrNotFound):
		return ErrServerNotFound
	}
	return err
}

// newMirrorKey returns a fresh read key, sealed. A disk store without a
// cipher is ErrMirrorSecretKeyRequired.
func (s *Service) newMirrorKey() (string, error) {
	plain, err := compactRandomHexWithError(mirrorKeyBytes)
	if err != nil {
		return "", err
	}
	sealed, err := s.sealSecret(plain)
	if errors.Is(err, ErrSMTPKeyRequired) {
		return "", ErrMirrorSecretKeyRequired
	}
	return sealed, err
}

// mirrorServer reads a server for a mirror write; unknown is
// ErrServerNotFound.
func (s *Service) mirrorServer(ctx context.Context, serverID string) (routing.AIServer, error) {
	srv, err := s.routes.AIServerByID(ctx, serverID)
	if errors.Is(err, store.ErrNotFound) {
		return routing.AIServer{}, ErrServerNotFound
	}
	return srv, err
}

// serverNames maps every server id to its name, for the DTOs.
func (s *Service) serverNames(ctx context.Context) (map[string]string, error) {
	servers, err := s.routes.AIServers(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(servers))
	for _, srv := range servers {
		out[srv.ID] = srv.Name
	}
	return out, nil
}

// ---- validation ----

// validMirrorSourceName is the wire-name rule minus the reserved names.
func validMirrorSourceName(name string) bool {
	return mirrorSourceNameRE.MatchString(name) && !slices.Contains(mirrorReservedNames, name)
}

// validMirrorHost reports a bare DNS host name: lower case, no scheme, port,
// path or userinfo.
func validMirrorHost(h string) bool {
	if h == "" || len(h) > 253 {
		return false
	}
	for label := range strings.SplitSeq(h, ".") {
		if !mirrorHostLabelRE.MatchString(label) {
			return false
		}
	}
	return true
}

// normalizeMirrorHosts lower-cases and checks redirect hosts, dropping
// repeats; the list reads back non-nil.
func normalizeMirrorHosts(in []string) ([]string, error) {
	if len(in) > maxMirrorRedirectHosts {
		return nil, fmt.Errorf("%w: more than %d redirect hosts", ErrMirrorConfigInvalid, maxMirrorRedirectHosts)
	}
	out := make([]string, 0, len(in))
	for _, raw := range in {
		h := strings.ToLower(strings.TrimSpace(raw))
		if !validMirrorHost(h) {
			return nil, fmt.Errorf("%w: redirect host %q is not a bare host name", ErrMirrorConfigInvalid, raw)
		}
		if !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	return out, nil
}

// checkMirrorHTTPSURL accepts an absolute https URL with a host and no
// userinfo, query or fragment. net/url hides a bare "?" or "#", so the raw
// text is screened for them too.
func checkMirrorHTTPSURL(v string) error {
	u, err := url.Parse(v)
	if err != nil || strings.ContainsAny(v, "?# ") || u.Scheme != "https" || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("not an absolute https URL without userinfo, query or fragment")
	}
	return nil
}

// checkMirrorFieldValue checks one non-empty value against one field
// descriptor. An unknown kind or an unusable pattern fails closed.
func checkMirrorFieldValue(f MirrorFieldDTO, v string) error {
	if len(v) > maxMirrorFieldValueBytes || !utf8.ValidString(v) ||
		strings.ContainsFunc(v, unicode.IsControl) {
		return errors.New("value too long or not printable text")
	}
	switch f.Kind {
	case "string":
		return nil
	case "url":
		return checkMirrorHTTPSURL(v)
	case "host_list":
		for h := range strings.SplitSeq(v, ",") {
			if !validMirrorHost(strings.TrimSpace(h)) {
				return errors.New("not a comma-separated list of bare host names")
			}
		}
		return nil
	case "enum":
		if !slices.Contains(f.Enum, v) {
			return errors.New("not one of the allowed values")
		}
		return nil
	case "pattern":
		re, err := regexp.Compile(`^(?:` + f.Pattern + `)$`)
		if err != nil {
			return errors.New("the type's pattern is unusable")
		}
		if !re.MatchString(v) {
			return errors.New("does not match the pattern")
		}
		return nil
	}
	return fmt.Errorf("unknown field kind %q", f.Kind)
}

// checkMirrorFields checks values against field descriptors: an unknown
// key, a missing required field or a value a descriptor refuses is an error.
// A name may carry several descriptors (the target fields of several types);
// the value must pass each, and it is required when any requires it. Blank
// values count as absent. With fillDefaults an absent field takes its first
// non-empty default. The result is non-nil.
func checkMirrorFields(fields []MirrorFieldDTO, values map[string]string, fillDefaults bool) (map[string]string, error) {
	byName := map[string][]MirrorFieldDTO{}
	var order []string
	for _, f := range fields {
		if _, ok := byName[f.Name]; !ok {
			order = append(order, f.Name)
		}
		byName[f.Name] = append(byName[f.Name], f)
	}
	out := map[string]string{}
	for _, k := range slices.Sorted(maps.Keys(values)) {
		if _, ok := byName[k]; !ok {
			return nil, fmt.Errorf("unknown field %q", k)
		}
		if v := strings.TrimSpace(values[k]); v != "" {
			out[k] = v
		}
	}
	for _, name := range order {
		defs := byName[name]
		v, ok := out[name]
		if !ok && fillDefaults {
			for _, f := range defs {
				if f.Default != "" {
					v, ok = f.Default, true
					out[name] = v
					break
				}
			}
		}
		if !ok {
			if slices.ContainsFunc(defs, func(f MirrorFieldDTO) bool { return f.Required }) {
				return nil, fmt.Errorf("field %q is required", name)
			}
			continue
		}
		for _, f := range defs {
			if err := checkMirrorFieldValue(f, v); err != nil {
				return nil, fmt.Errorf("field %q: %w", name, err)
			}
		}
	}
	return out, nil
}

// validateMirrorSource checks a source request against the type union and
// returns the source to store (without id and times).
func validateMirrorSource(req MirrorSourceRequest, types map[string]MirrorTypeDTO) (routing.MirrorSource, error) {
	name := strings.TrimSpace(req.Name)
	if !validMirrorSourceName(name) {
		return routing.MirrorSource{}, fmt.Errorf("%w: %q", ErrMirrorNameInvalid, req.Name)
	}
	typ, ok := types[req.Type]
	if !ok {
		return routing.MirrorSource{}, fmt.Errorf("%w: %q", ErrMirrorTypeUnknown, req.Type)
	}
	config, err := checkMirrorFields(typ.ConfigFields, req.Config, false)
	if err != nil {
		return routing.MirrorSource{}, fmt.Errorf("%w: %w", ErrMirrorConfigInvalid, err)
	}
	hosts, err := normalizeMirrorHosts(req.RedirectHosts)
	if err != nil {
		return routing.MirrorSource{}, err
	}
	group := strings.TrimSpace(req.VariantGroup)
	if group != "" && !mirrorSourceNameRE.MatchString(group) {
		return routing.MirrorSource{}, fmt.Errorf("%w: variant group %q", ErrMirrorConfigInvalid, req.VariantGroup)
	}
	raw, err := json.Marshal(config)
	if err != nil {
		return routing.MirrorSource{}, err
	}
	return routing.MirrorSource{
		Name: name, Type: req.Type, ConfigJSON: string(raw), RedirectHosts: hosts,
		VariantGroup: group, Sync: req.Sync,
	}, nil
}

// validateMirrorProfileSources checks a profile's source list: the sources
// exist, none twice, at most one per variant group, and exactly one primary
// pypi source when any pypi source is present (primary only on pypi). It
// returns the links and the profile's types in first-use order.
func validateMirrorProfileSources(in []MirrorProfileSourceRequest, sources map[string]routing.MirrorSource) ([]routing.MirrorProfileSource, []string, error) {
	links := make([]routing.MirrorProfileSource, 0, len(in))
	var typeOrder []string
	seen := map[string]bool{}
	groups := map[string]bool{}
	primaryCount, primaryTypeCount := 0, 0
	for _, ps := range in {
		src, ok := sources[ps.SourceID]
		if !ok {
			return nil, nil, fmt.Errorf("%w: source %q", ErrMirrorNotFound, ps.SourceID)
		}
		if seen[src.ID] {
			return nil, nil, fmt.Errorf("%w: source %q listed twice", ErrMirrorProfileConflict, src.Name)
		}
		seen[src.ID] = true
		if src.VariantGroup != "" {
			if groups[src.VariantGroup] {
				return nil, nil, fmt.Errorf("%w: two sources of variant group %q", ErrMirrorProfileConflict, src.VariantGroup)
			}
			groups[src.VariantGroup] = true
		}
		if src.Type == mirrorPrimaryType {
			primaryTypeCount++
			if ps.Primary {
				primaryCount++
			}
		} else if ps.Primary {
			return nil, nil, fmt.Errorf("%w: only a %s source can be primary", ErrMirrorProfilePrimary, mirrorPrimaryType)
		}
		if !slices.Contains(typeOrder, src.Type) {
			typeOrder = append(typeOrder, src.Type)
		}
		links = append(links, routing.MirrorProfileSource{SourceID: src.ID, Primary: ps.Primary})
	}
	if primaryTypeCount > 0 && primaryCount != 1 {
		return nil, nil, fmt.Errorf("%w: %d primary sources, want exactly one", ErrMirrorProfilePrimary, primaryCount)
	}
	return links, typeOrder, nil
}

// validateMirrorTarget checks a target against the target fields of the
// profile's types, defaults filled.
func validateMirrorTarget(target map[string]string, typeOrder []string, types map[string]MirrorTypeDTO) (map[string]string, error) {
	var fields []MirrorFieldDTO
	for _, t := range typeOrder {
		typ, ok := types[t]
		if !ok {
			return nil, fmt.Errorf("%w: %q", ErrMirrorTypeUnknown, t)
		}
		fields = append(fields, typ.TargetFields...)
	}
	out, err := checkMirrorFields(fields, target, true)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrMirrorProfileTargetInvalid, err)
	}
	return out, nil
}

// validateMirrorPrefill checks the prefill list: at most 500 entries, each of
// one of the profile's types with a non-blank spec of at most 4 KiB.
func validateMirrorPrefill(in []MirrorPrefillEntryDTO, typeOrder []string) ([]routing.MirrorPrefillEntry, error) {
	if len(in) > maxMirrorPrefillEntries {
		return nil, fmt.Errorf("%w: more than %d prefill entries", ErrMirrorConfigInvalid, maxMirrorPrefillEntries)
	}
	out := make([]routing.MirrorPrefillEntry, 0, len(in))
	for i, e := range in {
		spec := strings.TrimSpace(e.Spec)
		switch {
		case !slices.Contains(typeOrder, e.Type):
			return nil, fmt.Errorf("%w: prefill entry %d has type %q, not one of the profile's", ErrMirrorConfigInvalid, i, e.Type)
		case spec == "" || len(spec) > maxMirrorPrefillSpecBytes || !utf8.ValidString(spec):
			return nil, fmt.Errorf("%w: prefill entry %d spec is blank, too long or not text", ErrMirrorConfigInvalid, i)
		}
		out = append(out, routing.MirrorPrefillEntry{Type: e.Type, Spec: spec})
	}
	return out, nil
}

// validateMirrorProfile checks a profile request and returns the profile to
// store (without id and times).
func validateMirrorProfile(req MirrorProfileRequest, sources map[string]routing.MirrorSource, types map[string]MirrorTypeDTO) (routing.MirrorProfile, error) {
	name := strings.TrimSpace(req.Name)
	if name == "" || utf8.RuneCountInString(name) > maxMirrorProfileNameRunes || !utf8.ValidString(name) || strings.ContainsFunc(name, unicode.IsControl) {
		return routing.MirrorProfile{}, fmt.Errorf("%w: profile name", ErrMirrorNameInvalid)
	}
	links, typeOrder, err := validateMirrorProfileSources(req.Sources, sources)
	if err != nil {
		return routing.MirrorProfile{}, err
	}
	target, err := validateMirrorTarget(req.Target, typeOrder, types)
	if err != nil {
		return routing.MirrorProfile{}, err
	}
	prefill, err := validateMirrorPrefill(req.Prefill, typeOrder)
	if err != nil {
		return routing.MirrorProfile{}, err
	}
	return routing.MirrorProfile{Name: name, Target: target, Sources: links, Prefill: prefill}, nil
}

func profileSourceRequests(p routing.MirrorProfile) []MirrorProfileSourceRequest {
	out := make([]MirrorProfileSourceRequest, 0, len(p.Sources))
	for _, ps := range p.Sources {
		out = append(out, MirrorProfileSourceRequest{SourceID: ps.SourceID, Primary: ps.Primary})
	}
	return out
}

// validateStorageMirror checks a settings request and returns the settings to
// store (without server id and time).
func validateStorageMirror(req StorageMirrorRequest, sources map[string]routing.MirrorSource) (routing.StorageMirrorSettings, error) {
	retention := req.Retention
	if retention == "" {
		retention = routing.MirrorRetentionKeep
	}
	if retention != routing.MirrorRetentionKeep && retention != routing.MirrorRetentionLRU {
		return routing.StorageMirrorSettings{}, fmt.Errorf("%w: retention %q", ErrMirrorConfigInvalid, req.Retention)
	}
	if req.MaxBytes < 0 {
		return routing.StorageMirrorSettings{}, fmt.Errorf("%w: negative max_bytes", ErrMirrorConfigInvalid)
	}
	out := routing.StorageMirrorSettings{Internet: req.Internet, Retention: retention, MaxBytes: req.MaxBytes, Sources: make([]routing.StorageMirrorSource, 0, len(req.Sources))}
	seen := map[string]bool{}
	for _, ss := range req.Sources {
		if _, ok := sources[ss.SourceID]; !ok {
			return routing.StorageMirrorSettings{}, fmt.Errorf("%w: source %q", ErrMirrorNotFound, ss.SourceID)
		}
		env := strings.TrimSpace(ss.CredentialEnv)
		switch {
		case seen[ss.SourceID]:
			return routing.StorageMirrorSettings{}, fmt.Errorf("%w: source %q listed twice", ErrMirrorConfigInvalid, ss.SourceID)
		case ss.Priority < 0:
			return routing.StorageMirrorSettings{}, fmt.Errorf("%w: negative priority", ErrMirrorConfigInvalid)
		case env != "" && (len(env) > maxMirrorCredentialEnvLen || !mirrorCredentialEnvRE.MatchString(env)):
			return routing.StorageMirrorSettings{}, fmt.Errorf("%w: credential_env %q", ErrMirrorConfigInvalid, ss.CredentialEnv)
		}
		seen[ss.SourceID] = true
		out.Sources = append(out.Sources, routing.StorageMirrorSource{SourceID: ss.SourceID, Priority: ss.Priority, CredentialEnv: env})
	}
	return out, nil
}

// ---- DTOs ----

func mirrorSourceConfig(src routing.MirrorSource) map[string]string {
	out := map[string]string{}
	if src.ConfigJSON != "" {
		if err := json.Unmarshal([]byte(src.ConfigJSON), &out); err != nil {
			slog.Warn("mirror: stored source config unreadable", "source_id", src.ID, "err", err)
			return map[string]string{}
		}
	}
	return out
}

func mirrorSourceDTO(src routing.MirrorSource, st mirrorState, names map[string]string) MirrorSourceDTO {
	served := []MirrorServedByDTO{}
	for _, set := range st.settings {
		for _, ss := range set.Sources {
			if ss.SourceID == src.ID {
				served = append(served, MirrorServedByDTO{ServerID: set.ServerID, Name: names[set.ServerID], Priority: ss.Priority})
			}
		}
	}
	slices.SortFunc(served, func(a, b MirrorServedByDTO) int {
		return cmp.Or(cmp.Compare(a.Priority, b.Priority), strings.Compare(a.ServerID, b.ServerID))
	})
	hosts := src.RedirectHosts
	if hosts == nil {
		hosts = []string{}
	}
	return MirrorSourceDTO{
		ID: src.ID, Name: src.Name, Type: src.Type, Config: mirrorSourceConfig(src), RedirectHosts: hosts,
		VariantGroup: src.VariantGroup, Sync: src.Sync, ServedBy: served, CreatedAt: src.CreatedAt, UpdatedAt: src.UpdatedAt,
	}
}

func mirrorProfileDTO(p routing.MirrorProfile, st mirrorState, names map[string]string) MirrorProfileDTO {
	dto := MirrorProfileDTO{
		ID: p.ID, Name: p.Name, Target: p.Target, Sources: make([]MirrorProfileSourceDTO, 0, len(p.Sources)),
		Prefill: make([]MirrorPrefillEntryDTO, 0, len(p.Prefill)), AssignedServers: []MirrorServerRefDTO{},
		CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt,
	}
	if dto.Target == nil {
		dto.Target = map[string]string{}
	}
	for _, ps := range p.Sources {
		src := st.byID[ps.SourceID]
		dto.Sources = append(dto.Sources, MirrorProfileSourceDTO{SourceID: ps.SourceID, Name: src.Name, Type: src.Type, Primary: ps.Primary})
	}
	for _, e := range p.Prefill {
		dto.Prefill = append(dto.Prefill, MirrorPrefillEntryDTO(e))
	}
	for _, id := range st.identities {
		if id.Kind == routing.MirrorIdentityAI && id.ProfileID == p.ID {
			dto.AssignedServers = append(dto.AssignedServers, MirrorServerRefDTO{ServerID: id.ServerID, Name: names[id.ServerID]})
		}
	}
	return dto
}

// mirrorSourceByID reads one source as a DTO.
func (s *Service) mirrorSourceByID(ctx context.Context, id string) (MirrorSourceDTO, error) {
	st, err := s.loadMirrorState(ctx)
	if err != nil {
		return MirrorSourceDTO{}, err
	}
	src, ok := st.byID[id]
	if !ok {
		return MirrorSourceDTO{}, ErrMirrorNotFound
	}
	names, err := s.serverNames(ctx)
	if err != nil {
		return MirrorSourceDTO{}, err
	}
	return mirrorSourceDTO(src, st, names), nil
}

// mirrorProfileByID reads one profile as a DTO.
func (s *Service) mirrorProfileByID(ctx context.Context, id string) (MirrorProfileDTO, error) {
	st, err := s.loadMirrorState(ctx)
	if err != nil {
		return MirrorProfileDTO{}, err
	}
	p, ok := st.profile(id)
	if !ok {
		return MirrorProfileDTO{}, ErrMirrorNotFound
	}
	names, err := s.serverNames(ctx)
	if err != nil {
		return MirrorProfileDTO{}, err
	}
	return mirrorProfileDTO(p, st, names), nil
}

// ---- service methods ----

// MirrorTypes lists the source types the storage servers report, the highest
// adapter_version per type, by type name. System scope or a storage manager.
func (s *Service) MirrorTypes(ctx context.Context, p auth.Token) ([]MirrorTypeDTO, error) {
	if err := s.authorizeMirrorRead(ctx, p); err != nil {
		return nil, err
	}
	types, err := s.mirrorTypeUnion(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]MirrorTypeDTO, 0, len(types))
	for _, name := range slices.Sorted(maps.Keys(types)) {
		out = append(out, types[name])
	}
	return out, nil
}

// MirrorSources lists every source by name, with the servers serving it.
// System scope or a storage manager.
func (s *Service) MirrorSources(ctx context.Context, p auth.Token) ([]MirrorSourceDTO, error) {
	if err := s.authorizeMirrorRead(ctx, p); err != nil {
		return nil, err
	}
	st, err := s.loadMirrorState(ctx)
	if err != nil {
		return nil, err
	}
	names, err := s.serverNames(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]MirrorSourceDTO, 0, len(st.sources))
	for _, src := range st.sources {
		out = append(out, mirrorSourceDTO(src, st, names))
	}
	return out, nil
}

// CreateMirrorSource adds a source (system scope only), validated against the
// reported descriptor of its type.
func (s *Service) CreateMirrorSource(ctx context.Context, p auth.Token, req MirrorSourceRequest) (MirrorSourceDTO, error) {
	if !isSystem(p) {
		return MirrorSourceDTO{}, ErrPrincipalForbidden
	}
	id := "msrc_" + compactRandomHex(16)
	err := s.mirrorWrite(ctx, func(mirrorState) ([]string, error) {
		types, err := s.mirrorTypeUnion(ctx)
		if err != nil {
			return nil, err
		}
		src, err := validateMirrorSource(req, types)
		if err != nil {
			return nil, err
		}
		now := s.clock().UTC()
		src.ID, src.CreatedAt, src.UpdatedAt = id, now, now
		return nil, mirrorStoreErr(s.routes.CreateMirrorSource(ctx, src))
	})
	if err != nil {
		return MirrorSourceDTO{}, err
	}
	return s.mirrorSourceByID(ctx, id)
}

// UpdateMirrorSource replaces a source (system scope only). The profiles
// holding it are checked again with the new source in place: its variant
// group and type must keep them free of conflicts and primary errors, and a
// changed type must accept their targets.
func (s *Service) UpdateMirrorSource(ctx context.Context, p auth.Token, id string, req MirrorSourceRequest) (MirrorSourceDTO, error) {
	if !isSystem(p) {
		return MirrorSourceDTO{}, ErrPrincipalForbidden
	}
	err := s.mirrorWrite(ctx, func(st mirrorState) ([]string, error) {
		cur, ok := st.byID[id]
		if !ok {
			return nil, ErrMirrorNotFound
		}
		types, err := s.mirrorTypeUnion(ctx)
		if err != nil {
			return nil, err
		}
		src, err := validateMirrorSource(req, types)
		if err != nil {
			return nil, err
		}
		src.ID, src.CreatedAt, src.UpdatedAt = id, cur.CreatedAt, s.clock().UTC()
		next := maps.Clone(st.byID)
		next[id] = src
		for _, prof := range st.profiles {
			if !slices.ContainsFunc(prof.Sources, func(ps routing.MirrorProfileSource) bool { return ps.SourceID == id }) {
				continue
			}
			_, typeOrder, err := validateMirrorProfileSources(profileSourceRequests(prof), next)
			if err != nil {
				return nil, fmt.Errorf("profile %q: %w", prof.Name, err)
			}
			if src.Type != cur.Type {
				if _, err := validateMirrorTarget(prof.Target, typeOrder, types); err != nil {
					return nil, fmt.Errorf("profile %q: %w", prof.Name, err)
				}
			}
		}
		return nil, mirrorStoreErr(s.routes.UpdateMirrorSource(ctx, src))
	})
	if err != nil {
		return MirrorSourceDTO{}, err
	}
	return s.mirrorSourceByID(ctx, id)
}

// DeleteMirrorSource removes a source (system scope only); one a profile or
// a storage server references is ErrMirrorSourceInUse.
func (s *Service) DeleteMirrorSource(ctx context.Context, p auth.Token, id string) error {
	if !isSystem(p) {
		return ErrPrincipalForbidden
	}
	return s.mirrorWrite(ctx, func(st mirrorState) ([]string, error) {
		if _, ok := st.byID[id]; !ok {
			return nil, ErrMirrorNotFound
		}
		if st.sourceInUse(id) {
			return nil, ErrMirrorSourceInUse
		}
		return nil, mirrorStoreErr(s.routes.DeleteMirrorSource(ctx, id))
	})
}

// MirrorProfiles lists every profile by name, with its sources, target,
// prefill list and the servers it is assigned to. System scope or a storage
// manager.
func (s *Service) MirrorProfiles(ctx context.Context, p auth.Token) ([]MirrorProfileDTO, error) {
	if err := s.authorizeMirrorRead(ctx, p); err != nil {
		return nil, err
	}
	st, err := s.loadMirrorState(ctx)
	if err != nil {
		return nil, err
	}
	names, err := s.serverNames(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]MirrorProfileDTO, 0, len(st.profiles))
	for _, prof := range st.profiles {
		out = append(out, mirrorProfileDTO(prof, st, names))
	}
	return out, nil
}

// CreateMirrorProfile adds a profile (system scope only).
func (s *Service) CreateMirrorProfile(ctx context.Context, p auth.Token, req MirrorProfileRequest) (MirrorProfileDTO, error) {
	if !isSystem(p) {
		return MirrorProfileDTO{}, ErrPrincipalForbidden
	}
	id := "mprf_" + compactRandomHex(16)
	err := s.mirrorWrite(ctx, func(st mirrorState) ([]string, error) {
		types, err := s.mirrorTypeUnion(ctx)
		if err != nil {
			return nil, err
		}
		prof, err := validateMirrorProfile(req, st.byID, types)
		if err != nil {
			return nil, err
		}
		now := s.clock().UTC()
		prof.ID, prof.CreatedAt, prof.UpdatedAt = id, now, now
		return nil, mirrorStoreErr(s.routes.CreateMirrorProfile(ctx, prof))
	})
	if err != nil {
		return MirrorProfileDTO{}, err
	}
	return s.mirrorProfileByID(ctx, id)
}

// UpdateMirrorProfile replaces a profile (system scope only).
func (s *Service) UpdateMirrorProfile(ctx context.Context, p auth.Token, id string, req MirrorProfileRequest) (MirrorProfileDTO, error) {
	if !isSystem(p) {
		return MirrorProfileDTO{}, ErrPrincipalForbidden
	}
	err := s.mirrorWrite(ctx, func(st mirrorState) ([]string, error) {
		cur, ok := st.profile(id)
		if !ok {
			return nil, ErrMirrorNotFound
		}
		types, err := s.mirrorTypeUnion(ctx)
		if err != nil {
			return nil, err
		}
		prof, err := validateMirrorProfile(req, st.byID, types)
		if err != nil {
			return nil, err
		}
		prof.ID, prof.CreatedAt, prof.UpdatedAt = id, cur.CreatedAt, s.clock().UTC()
		return nil, mirrorStoreErr(s.routes.UpdateMirrorProfile(ctx, prof))
	})
	if err != nil {
		return MirrorProfileDTO{}, err
	}
	return s.mirrorProfileByID(ctx, id)
}

// DeleteMirrorProfile removes a profile (system scope only); one assigned to
// a server is ErrMirrorProfileInUse.
func (s *Service) DeleteMirrorProfile(ctx context.Context, p auth.Token, id string) error {
	if !isSystem(p) {
		return ErrPrincipalForbidden
	}
	return s.mirrorWrite(ctx, func(st mirrorState) ([]string, error) {
		if _, ok := st.profile(id); !ok {
			return nil, ErrMirrorNotFound
		}
		if slices.ContainsFunc(st.identities, func(i routing.MirrorIdentity) bool {
			return i.Kind == routing.MirrorIdentityAI && i.ProfileID == id
		}) {
			return nil, ErrMirrorProfileInUse
		}
		return nil, mirrorStoreErr(s.routes.DeleteMirrorProfile(ctx, id))
	})
}

// StorageMirror returns a storage server's mirror settings, served sources,
// peer key time and the agent's mirror report, to anyone who may see the
// storage server (authorizeStorageCatalog).
func (s *Service) StorageMirror(ctx context.Context, p auth.Token, serverID string) (StorageMirrorDTO, error) {
	srv, canManage, err := s.authorizeStorageCatalog(ctx, p, serverID)
	if err != nil {
		return StorageMirrorDTO{}, err
	}
	return s.storageMirrorDTO(ctx, srv, canManage)
}

func (s *Service) storageMirrorDTO(ctx context.Context, srv routing.AIServer, canManage bool) (StorageMirrorDTO, error) {
	st, err := s.loadMirrorState(ctx)
	if err != nil {
		return StorageMirrorDTO{}, err
	}
	dto := StorageMirrorDTO{
		ServerID: srv.ID, Retention: routing.MirrorRetentionKeep, Sources: []StorageMirrorSourceDTO{}, CanManage: canManage,
		Agent: StorageMirrorAgentDTO{Tools: map[string]bool{}, Usage: []MirrorSourceUsage{}},
	}
	if set, ok := st.settingsOf(srv.ID); ok {
		dto.Internet, dto.Retention, dto.MaxBytes = set.Internet, set.Retention, set.MaxBytes
		for _, ss := range set.Sources {
			src := st.byID[ss.SourceID]
			dto.Sources = append(dto.Sources, StorageMirrorSourceDTO{
				SourceID: ss.SourceID, Name: src.Name, Type: src.Type, Priority: ss.Priority, CredentialEnv: ss.CredentialEnv,
			})
		}
	}
	if id, ok := st.identity(srv.ID, routing.MirrorIdentityStorage); ok {
		at := id.KeyCreatedAt
		dto.PeerKeyCreatedAt = &at
	}
	dto.Agent.Declared = s.agentFeatures != nil && s.agentFeatures.Has(srv.ID, AgentFeatureMirrorServe)
	serve, _, err := s.mirrorCapsOf(ctx, srv.ID)
	if err != nil {
		return StorageMirrorDTO{}, err
	}
	if serve != nil {
		dto.Agent.Reported = true
		dto.Agent.LocalInternet, dto.Agent.LocalMaxBytes, dto.Agent.Listening = serve.Internet, serve.MaxBytes, serve.Listening
		if serve.Tools != nil {
			dto.Agent.Tools = maps.Clone(serve.Tools)
		}
		if serve.Usage != nil {
			dto.Agent.Usage = slices.Clone(serve.Usage)
		}
	}
	dto.EffectiveInternet = dto.Internet && dto.Agent.LocalInternet
	return dto, nil
}

// PutStorageMirror replaces a storage server's mirror settings and served
// sources (system scope only; the server needs the storage role). The first
// served source issues the server's storage identity key; when none remain,
// the key is deleted. The ai identity of the same server is never touched.
func (s *Service) PutStorageMirror(ctx context.Context, p auth.Token, serverID string, req StorageMirrorRequest) (StorageMirrorDTO, error) {
	if !isSystem(p) {
		return StorageMirrorDTO{}, ErrPrincipalForbidden
	}
	var srv routing.AIServer
	err := s.mirrorWrite(ctx, func(st mirrorState) ([]string, error) {
		var err error
		if srv, err = s.mirrorServer(ctx, serverID); err != nil {
			return nil, err
		}
		if !srv.HasRole(routing.ServerRoleStorage) {
			return nil, ErrMirrorNotStorageServer
		}
		settings, err := validateStorageMirror(req, st.byID)
		if err != nil {
			return nil, err
		}
		now := s.clock().UTC()
		settings.ServerID, settings.UpdatedAt = srv.ID, now
		_, hasKey := st.identity(srv.ID, routing.MirrorIdentityStorage)
		var issue *routing.MirrorIdentity
		if len(settings.Sources) > 0 && !hasKey {
			sealed, err := s.newMirrorKey()
			if err != nil {
				return nil, err
			}
			issue = &routing.MirrorIdentity{ServerID: srv.ID, Kind: routing.MirrorIdentityStorage, KeySealed: sealed, KeyCreatedAt: now, UpdatedAt: now}
		}
		if err := s.routes.PutStorageMirrorSettings(ctx, settings); err != nil {
			return nil, mirrorStoreErr(err)
		}
		switch {
		case issue != nil:
			if err := s.routes.PutMirrorIdentity(ctx, *issue); err != nil {
				return nil, mirrorStoreErr(err)
			}
		case len(settings.Sources) == 0 && hasKey:
			if err := s.routes.DeleteMirrorIdentity(ctx, srv.ID, routing.MirrorIdentityStorage); err != nil && !errors.Is(err, routing.ErrMirrorNotFound) {
				return nil, err
			}
		}
		return []string{srv.ID}, nil
	})
	if err != nil {
		return StorageMirrorDTO{}, err
	}
	return s.storageMirrorDTO(ctx, srv, true)
}

// ServerMirror returns a server's mirror assignment, its agent's client
// report and the setup commands, to anyone who may view the server.
func (s *Service) ServerMirror(ctx context.Context, p auth.Token, serverID string) (ServerMirrorDTO, error) {
	srv, err := s.authorizeServerView(ctx, p, serverID)
	if err != nil {
		return ServerMirrorDTO{}, err
	}
	return s.serverMirrorDTO(ctx, srv)
}

func (s *Service) serverMirrorDTO(ctx context.Context, srv routing.AIServer) (ServerMirrorDTO, error) {
	st, err := s.loadMirrorState(ctx)
	if err != nil {
		return ServerMirrorDTO{}, err
	}
	_, client, err := s.mirrorCapsOf(ctx, srv.ID)
	if err != nil {
		return ServerMirrorDTO{}, err
	}
	dto := ServerMirrorDTO{
		ServerID: srv.ID, Client: client, SetupCommands: []MirrorSetupCommandDTO{},
		Declared: s.agentFeatures != nil && s.agentFeatures.Has(srv.ID, AgentFeatureMirrorClient),
	}
	id, ok := st.identity(srv.ID, routing.MirrorIdentityAI)
	if !ok {
		return dto, nil
	}
	at := id.KeyCreatedAt
	dto.KeyCreatedAt, dto.ContainerAccess = &at, id.ContainerAccess
	prof, ok := st.profile(id.ProfileID)
	if !ok {
		return dto, nil
	}
	pid := prof.ID
	dto.ProfileID, dto.ProfileName = &pid, prof.Name
	dto.SetupCommands = mirrorSetupCommands(prof, st.byID, client, id.ContainerAccess)
	return dto, nil
}

// mirrorSetupCommands builds the one-time system setup command of each
// target the client reports a setup binary for: native or wsl:<distro>, in
// the agent's order; a target without a binary is skipped. The pypi flags
// come from the profile (the primary, then the others in profile order); a
// profile without a pypi source, a client that never reported, or a port
// outside the forwarder's range yields none.
func mirrorSetupCommands(prof routing.MirrorProfile, sources map[string]routing.MirrorSource, client *MirrorClientCaps, containers bool) []MirrorSetupCommandDTO {
	out := []MirrorSetupCommandDTO{}
	if client == nil || client.Port < minMirrorClientPort || client.Port > maxMirrorClientPort {
		return out
	}
	primary := ""
	var extras []string
	for _, ps := range prof.Sources {
		src, ok := sources[ps.SourceID]
		if !ok || src.Type != mirrorPrimaryType {
			continue
		}
		if ps.Primary {
			primary = src.Name
		} else {
			extras = append(extras, src.Name)
		}
	}
	if primary == "" {
		return out
	}
	args := "mirror-setup --port " + strconv.Itoa(client.Port) + " --system-tools --pypi " + primary
	if len(extras) > 0 {
		args += " --pypi-extra " + strings.Join(extras, ",")
	}
	if containers {
		args += " --containers"
	}
	seen := map[string]bool{}
	for _, set := range client.Setup {
		native := set.Target == routing.StorageInstallTargetNative
		wsl := strings.HasPrefix(set.Target, "wsl:") && len(set.Target) > len("wsl:")
		if set.Binary == "" || (!native && !wsl) || seen[set.Target] {
			continue
		}
		seen[set.Target] = true
		out = append(out, MirrorSetupCommandDTO{Target: set.Target, Command: "sudo " + shellQuote(set.Binary) + " " + args})
	}
	return out
}

// shellQuote quotes s for a POSIX shell unless it is plainly safe.
func shellQuote(s string) string {
	if mirrorShellSafeRE.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// PutServerMirror assigns a profile and the container-access flag to an AI
// server (system scope only; the server needs the ai role). The first
// assignment issues the server's ai read key, a reassignment keeps it, and
// unassigning (nil or "" profile) deletes it. The server's storage identity
// is never touched.
func (s *Service) PutServerMirror(ctx context.Context, p auth.Token, serverID string, req ServerMirrorRequest) (ServerMirrorDTO, error) {
	if !isSystem(p) {
		return ServerMirrorDTO{}, ErrPrincipalForbidden
	}
	var srv routing.AIServer
	err := s.mirrorWrite(ctx, func(st mirrorState) ([]string, error) {
		var err error
		if srv, err = s.mirrorServer(ctx, serverID); err != nil {
			return nil, err
		}
		if !srv.HasRole(routing.ServerRoleAI) {
			return nil, ErrMirrorNotAIServer
		}
		profileID := ""
		if req.ProfileID != nil {
			profileID = strings.TrimSpace(*req.ProfileID)
		}
		cur, has := st.identity(srv.ID, routing.MirrorIdentityAI)
		if profileID == "" {
			if has {
				if err := s.routes.DeleteMirrorIdentity(ctx, srv.ID, routing.MirrorIdentityAI); err != nil && !errors.Is(err, routing.ErrMirrorNotFound) {
					return nil, err
				}
			}
			return []string{srv.ID}, nil
		}
		if _, ok := st.profile(profileID); !ok {
			return nil, fmt.Errorf("%w: profile %q", ErrMirrorNotFound, profileID)
		}
		now := s.clock().UTC()
		ident := cur
		if !has {
			sealed, err := s.newMirrorKey()
			if err != nil {
				return nil, err
			}
			ident = routing.MirrorIdentity{ServerID: srv.ID, Kind: routing.MirrorIdentityAI, KeySealed: sealed, KeyCreatedAt: now}
		}
		ident.ProfileID, ident.ContainerAccess, ident.UpdatedAt = profileID, req.ContainerAccess, now
		if err := s.routes.PutMirrorIdentity(ctx, ident); err != nil {
			return nil, mirrorStoreErr(err)
		}
		return []string{srv.ID}, nil
	})
	if err != nil {
		return ServerMirrorDTO{}, err
	}
	return s.serverMirrorDTO(ctx, srv)
}

// RotateServerMirrorKey replaces every mirror key the server holds, its ai
// read key and its storage peer key alike (system scope only). A server
// holding none is ErrMirrorNotFound.
func (s *Service) RotateServerMirrorKey(ctx context.Context, p auth.Token, serverID string) error {
	if !isSystem(p) {
		return ErrPrincipalForbidden
	}
	return s.mirrorWrite(ctx, func(st mirrorState) ([]string, error) {
		srv, err := s.mirrorServer(ctx, serverID)
		if err != nil {
			return nil, err
		}
		var rotated []routing.MirrorIdentity
		now := s.clock().UTC()
		for _, id := range st.identities {
			if id.ServerID != srv.ID {
				continue
			}
			sealed, err := s.newMirrorKey()
			if err != nil {
				return nil, err
			}
			id.KeySealed, id.KeyCreatedAt, id.UpdatedAt = sealed, now, now
			rotated = append(rotated, id)
		}
		if len(rotated) == 0 {
			return nil, ErrMirrorNotFound
		}
		for _, id := range rotated {
			if err := s.routes.PutMirrorIdentity(ctx, id); err != nil {
				return nil, mirrorStoreErr(err)
			}
		}
		return []string{srv.ID}, nil
	})
}

// mirrorServesSources reports whether the server serves at least one mirror
// source (checkRemovedRolesUnused).
func (s *Service) mirrorServesSources(ctx context.Context, serverID string) (bool, error) {
	all, err := s.routes.StorageMirrorSettingsAll(ctx)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(all, func(set routing.StorageMirrorSettings) bool {
		return set.ServerID == serverID && len(set.Sources) > 0
	}), nil
}
