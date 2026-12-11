// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"slices"
	"strings"
)

// A storage server's mirror settings and served sources, and an AI server's
// profile assignment (service_mirror.go holds sources and profiles,
// service_mirror_keys.go keys and setup commands).

// mirrorServer reads a server for a mirror write; unknown is
// ErrServerNotFound.
func (s *Service) mirrorServer(ctx context.Context, serverID string) (routing.AIServer, error) {
	srv, err := s.routes.AIServerByID(ctx, serverID)
	if errors.Is(err, store.ErrNotFound) {
		return routing.AIServer{}, ErrServerNotFound
	}
	return srv, err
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
			return routing.StorageMirrorSettings{}, fmt.Errorf("%w: served source %q does not exist", ErrMirrorConfigInvalid, ss.SourceID)
		}
		env := strings.TrimSpace(ss.CredentialEnv)
		switch {
		case seen[ss.SourceID]:
			return routing.StorageMirrorSettings{}, fmt.Errorf("%w: source %q listed twice", ErrMirrorConfigInvalid, ss.SourceID)
		case ss.Priority < 0:
			return routing.StorageMirrorSettings{}, fmt.Errorf("%w: negative priority", ErrMirrorConfigInvalid)
		case env != "" && (len(env) > maxMirrorCredentialEnvLen || !mirrorCredentialEnvRE.MatchString(env)):
			return routing.StorageMirrorSettings{}, fmt.Errorf("%w: credential_env %q must start with OP_MIRROR_CRED_ and hold only letters, digits and underscores", ErrMirrorConfigInvalid, ss.CredentialEnv)
		}
		seen[ss.SourceID] = true
		out.Sources = append(out.Sources, routing.StorageMirrorSource{SourceID: ss.SourceID, Priority: ss.Priority, CredentialEnv: env})
	}
	return out, nil
}

// StorageMirror returns a storage server's mirror settings, served sources,
// peer key time and the agent's mirror report, to anyone who may see the
// storage server (authorizeStorageCatalog). The credential env names are a
// manager's knowledge only, like HFTokenConfigured in the catalog.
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
		dto.Sources = storageMirrorSourceRows(set, st, canManage)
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
		fillStorageMirrorAgent(&dto.Agent, serve)
	}
	dto.EffectiveInternet = dto.Internet && dto.Agent.LocalInternet
	return dto, nil
}

// storageMirrorSourceRows lists the sources a server serves; the credential
// env names go to a manager only.
func storageMirrorSourceRows(set routing.StorageMirrorSettings, st mirrorState, canManage bool) []StorageMirrorSourceDTO {
	rows := []StorageMirrorSourceDTO{}
	for _, ss := range set.Sources {
		src := st.byID[ss.SourceID]
		row := StorageMirrorSourceDTO{SourceID: ss.SourceID, Name: src.Name, Type: src.Type, Priority: ss.Priority}
		if canManage {
			row.CredentialEnv = ss.CredentialEnv
		}
		rows = append(rows, row)
	}
	return rows
}

// fillStorageMirrorAgent copies the agent's reported mirror block into the
// DTO's agent part.
func fillStorageMirrorAgent(agent *StorageMirrorAgentDTO, serve *MirrorCaps) {
	agent.Reported = true
	agent.LocalInternet, agent.LocalMaxBytes, agent.Listening = serve.Internet, serve.MaxBytes, serve.Listening
	agent.UsedBytes, agent.SpaceExhausted = serve.UsedBytes, serve.SpaceExhausted
	if serve.Tools != nil {
		agent.Tools = maps.Clone(serve.Tools)
	}
	if serve.Usage != nil {
		agent.Usage = slices.Clone(serve.Usage)
	}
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
		return s.putStorageMirrorLocked(ctx, st, srv, req)
	})
	if err != nil {
		return StorageMirrorDTO{}, err
	}
	return s.storageMirrorDTO(ctx, srv, true)
}

// putStorageMirrorLocked validates and stores srv's settings, issuing or
// deleting its storage identity key as the served sources require. It
// returns the servers to publish.
func (s *Service) putStorageMirrorLocked(ctx context.Context, st mirrorState, srv routing.AIServer, req StorageMirrorRequest) ([]string, error) {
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
	// The settings are stored: an identity failure from here on is a
	// partial write.
	extra := []string{srv.ID}
	switch {
	case issue != nil:
		if err := s.routes.PutMirrorIdentity(ctx, *issue); err != nil {
			return extra, partialMirrorWrite(mirrorStoreErr(err))
		}
	case len(settings.Sources) == 0 && hasKey:
		if err := s.routes.DeleteMirrorIdentity(ctx, srv.ID, routing.MirrorIdentityStorage); err != nil && !errors.Is(err, routing.ErrMirrorNotFound) {
			return extra, partialMirrorWrite(err)
		}
	}
	return extra, nil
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

// mirrorProfileAssigned reports whether the server has a mirror profile
// assigned (checkRemovedRolesUnused).
func (s *Service) mirrorProfileAssigned(ctx context.Context, serverID string) (bool, error) {
	ids, err := s.routes.MirrorIdentities(ctx)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(ids, func(id routing.MirrorIdentity) bool {
		return id.ServerID == serverID && id.Kind == routing.MirrorIdentityAI && id.ProfileID != ""
	}), nil
}

// ServerMirror returns a server's mirror assignment, its agent's client
// report, the setup commands and the oci routes, to anyone who may view the
// server (all derived from this server's profile and report). A
// source's active storage server the caller may not see is blanked
// (mirrorServerView).
func (s *Service) ServerMirror(ctx context.Context, p auth.Token, serverID string) (ServerMirrorDTO, error) {
	srv, err := s.authorizeServerView(ctx, p, serverID)
	if err != nil {
		return ServerMirrorDTO{}, err
	}
	view, err := s.mirrorServerViewOf(ctx, p, nil)
	if err != nil {
		return ServerMirrorDTO{}, err
	}
	return s.serverMirrorDTO(ctx, srv, view)
}

func (s *Service) serverMirrorDTO(ctx context.Context, srv routing.AIServer, view mirrorServerView) (ServerMirrorDTO, error) {
	in, err := s.loadMirrorDocBase(ctx)
	if err != nil {
		return ServerMirrorDTO{}, err
	}
	st := in.st
	_, client, err := s.mirrorCapsOf(ctx, srv.ID)
	if err != nil {
		return ServerMirrorDTO{}, err
	}
	if client != nil {
		// client is a clone (mirrorCapsOf): blanking edits no shared state.
		for i := range client.Sources {
			client.Sources[i].ActiveServerID, _ = view.ref(client.Sources[i].ActiveServerID)
		}
	}
	dto := ServerMirrorDTO{
		ServerID: srv.ID, Client: client, SetupCommands: []MirrorSetupCommandDTO{}, NoNetworkPath: []string{}, OCIRoutes: []MirrorOCIRouteDTO{},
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
	ociPorts := s.agentHas(srv.ID, AgentFeatureMirrorOCIPorts)
	setup := newMirrorSetupInput(prof, st.byID, in.configs)
	dto.SetupCommands = mirrorSetupCommands(setup, client, id.ContainerAccess, ociPorts)
	dto.OCIRoutes = mirrorOCIRoutes(setup, client, ociPorts)
	routes, err := s.mirrorClientRoutes(ctx, srv, prof, in)
	if err != nil {
		return ServerMirrorDTO{}, err
	}
	for _, r := range routes {
		if len(r.Endpoints) == 0 {
			dto.NoNetworkPath = append(dto.NoNetworkPath, r.Name)
		}
	}
	return dto, nil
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
		return s.putServerMirrorLocked(ctx, st, srv, req)
	})
	if err != nil {
		return ServerMirrorDTO{}, err
	}
	return s.serverMirrorDTO(ctx, srv, allServersView(nil))
}

// putServerMirrorLocked assigns the profile of req to srv (the ai identity),
// issuing its read key on the first assignment; no profile deletes the
// identity. It returns the servers to publish.
func (s *Service) putServerMirrorLocked(ctx context.Context, st mirrorState, srv routing.AIServer, req ServerMirrorRequest) ([]string, error) {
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
		return nil, fmt.Errorf("%w: profile %q does not exist", ErrMirrorConfigInvalid, profileID)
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
}
