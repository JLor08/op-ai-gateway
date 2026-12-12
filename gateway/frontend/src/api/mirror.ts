// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The storage mirror's portal routes: source types, sources, profiles and
// their prefill runs (/api/portal/mirror/...), a storage server's mirror
// settings and cache deletes, and an AI server's mirror assignment. Mirrors
// the Go DTOs in portal/service_mirror_types.go; open enums are typed as
// string on purpose (a newer gateway may add values).

import { type Fetcher, request, requestNoContent } from './transport';

// One config or target field of a source type. kind: string, url,
// host_list, enum or pattern.
export interface MirrorField {
  name: string;
  kind: string;
  required: boolean;
  enum?: string[];
  pattern?: string;
  default?: string;
}

export interface MirrorPreset {
  name: string;
  config: Record<string, string>;
  redirect_hosts: string[];
  variant_group?: string;
}

export interface MirrorType {
  type: string;
  adapter_version: number;
  tool?: string;
  // A profile with sources of this type names exactly one of them primary.
  primary?: boolean;
  // The type may store files without a published hash (the mirror cannot
  // check them against one; a prefill SHA-256 pins a file).
  unverified?: boolean;
  // The type's sources are served on a port of their own (an oci registry).
  own_port?: boolean;
  config_fields: MirrorField[];
  target_fields: MirrorField[];
  presets: MirrorPreset[];
}

export interface MirrorServedBy {
  server_id: string;
  name: string;
  priority: number;
}

export interface MirrorSource {
  id: string;
  name: string;
  type: string;
  config: Record<string, string>;
  redirect_hosts: string[];
  variant_group: string;
  sync: boolean;
  served_by: MirrorServedBy[];
  created_at: string;
  updated_at: string;
}

export interface MirrorSourceRequest {
  name: string;
  type: string;
  config: Record<string, string>;
  redirect_hosts: string[];
  variant_group: string;
  sync: boolean;
}

export interface MirrorProfileSource {
  source_id: string;
  name: string;
  type: string;
  primary: boolean;
  // The own-port source's port offset from the mirror's base port.
  port_offset?: number;
}

export interface MirrorPrefillEntry {
  type: string;
  spec: string;
}

export interface MirrorServerRef {
  server_id: string;
  name: string;
}

export interface MirrorProfile {
  id: string;
  name: string;
  target: Record<string, string>;
  sources: MirrorProfileSource[];
  prefill: MirrorPrefillEntry[];
  assigned_servers: MirrorServerRef[];
  created_at: string;
  updated_at: string;
}

export interface MirrorProfileRequest {
  name: string;
  target: Record<string, string>;
  sources: { source_id: string; primary: boolean }[];
  prefill: MirrorPrefillEntry[];
}

// One prefill entry's outcome by its position in the profile's list when
// the run started, with that entry's type and spec as the run had them (''
// when unknown); the profile's current list may differ. state: ok or failed.
export interface MirrorPrefillResult {
  position: number;
  type: string;
  spec: string;
  state: string;
  code: string;
  message: string;
}

// state: queued, running, done or failed.
export interface MirrorPrefillFill {
  server_id: string;
  name: string;
  source: string;
  holder_server_id: string;
  paths: number;
  state: string;
  done: number;
  failed: number;
  code: string;
}

// state: queued, resolving, filling, done or failed; trigger_kind: manual,
// list_changed, target_changed or sources_changed.
export interface MirrorPrefillRun {
  id: string;
  profile_id: string;
  resolver_server_id: string;
  resolver_name: string;
  state: string;
  code: string;
  trigger_kind: string;
  created_at: string;
  started_at: string | null;
  finished_at: string | null;
  results: MirrorPrefillResult[];
  failed_entries: number;
  fills: MirrorPrefillFill[];
}

export interface MirrorSourceUsage {
  source: string;
  entries: number;
  bytes: number;
  prefill_bytes: number;
}

export interface StorageMirrorSource {
  source_id: string;
  name: string;
  type: string;
  priority: number;
  credential_env: string;
}

export interface StorageMirrorAgent {
  declared: boolean;
  reported: boolean;
  local_internet: boolean;
  local_max_bytes: number;
  tools: Record<string, boolean> | null;
  listening: boolean;
  usage: MirrorSourceUsage[] | null;
  // The store's total, each blob counted once (what the cap applies to);
  // the per-source usage counts a blob shared by two sources per source.
  used_bytes: number;
  // The store refused a new file for lack of space and no room was made
  // since (the "store full" signal).
  space_exhausted: boolean;
}

// retention: keep or lru.
export interface StorageMirror {
  server_id: string;
  internet: boolean;
  effective_internet: boolean;
  retention: string;
  max_bytes: number;
  sources: StorageMirrorSource[];
  agent: StorageMirrorAgent;
  peer_key_created_at: string | null;
  can_manage: boolean;
}

export interface StorageMirrorRequest {
  internet: boolean;
  retention: string;
  max_bytes: number;
  sources: { source_id: string; priority: number; credential_env: string }[];
}

// state: queued until the agent reports done or failed.
export interface MirrorCacheDelete {
  id: string;
  server_id: string;
  source: string;
  prefix: string;
  // The delete removed the one entry whose key is prefix.
  exact?: boolean;
  state: string;
  entries: number;
  bytes: number;
  created_at: string;
  finished_at: string | null;
}

// One entry of a storage server's mirror cache. kind and origin are open
// enums: the known values, or any other token a newer agent reports (the
// gateway passes it through; the browser shows an unknown origin as sent).
export interface MirrorCacheEntry {
  key: string;
  size: number;
  kind: 'artifact' | 'meta' | (string & {});
  origin: 'on_demand' | 'prefill' | 'sync' | (string & {});
  fetched_at: string;
  last_access: string;
  unverified: boolean;
}

// A cache listing: pending until the agent answered, then ready (entries,
// next = cursor of the next page or "", matched = all matching entries) or
// failed (error_code).
export interface MirrorCacheListing {
  id: string;
  state: 'pending' | 'ready' | 'failed';
  source: string;
  prefix: string;
  after: string;
  next: string;
  matched: number;
  error_code: string;
  entries: MirrorCacheEntry[];
}

export interface MirrorCacheListingRequest {
  source: string;
  prefix: string;
  after: string;
  limit?: number;
}

export interface MirrorSourceStatus {
  name: string;
  state: string;
  active_server_id?: string;
  // The own-port (oci) source's local port; 0 when it cannot be served.
  port?: number;
  // Why the source is not served ('mirror.port_unavailable', ...).
  code?: string;
}

export interface MirrorConfigFile {
  name: string;
  state: string;
}

export interface MirrorConfigStatus {
  target: string;
  state: string;
  files: MirrorConfigFile[] | null;
}

export interface MirrorSetupStatus {
  target: string;
  binary: string;
  state: string;
  port: number;
  system_tools: boolean;
  containers: boolean;
  // The optional mirror-setup flags the target's binary supports.
  flags?: string[];
}

export interface MirrorClientCaps {
  port: number;
  listening: boolean;
  container_access: boolean;
  bridge_addr: string;
  // The environment a container on the Docker bridge passes: the agent's own
  // host environment with the bridge address. Absent without container access.
  container_env?: string[] | null;
  key_held: boolean;
  sources: MirrorSourceStatus[] | null;
  config: MirrorConfigStatus[] | null;
  setup: MirrorSetupStatus[] | null;
}

export interface MirrorSetupCommand {
  target: string;
  // Already shell-quoted by the gateway: shown and copied verbatim.
  command: string;
  // The command carries --apt: the apt-only toggles apply.
  apt_toggles?: boolean;
  // The command carries --docker: the Docker daemon needs a restart.
  docker_restart?: boolean;
}

// One oci source's route: the registry it replaces and the local port that
// serves it (0 when unusable or the agent lacks mirror_oci_ports).
export interface MirrorOCIRoute {
  source: string;
  port: number;
  registry: string;
  docker_hub: boolean;
}

export interface ServerMirror {
  server_id: string;
  profile_id: string | null;
  profile_name: string;
  container_access: boolean;
  key_created_at: string | null;
  declared: boolean;
  client: MirrorClientCaps | null;
  setup_commands: MirrorSetupCommand[];
  oci_routes?: MirrorOCIRoute[];
  // The profile's sources the server has no network path to.
  no_network_path: string[];
}

export interface ServerMirrorRequest {
  profile_id: string | null;
  container_access: boolean;
}

const mirrorBase = '/api/portal/mirror';
const enc = encodeURIComponent;

export function mirrorApi(fetcher: Fetcher) {
  return {
    listMirrorTypes: async (): Promise<MirrorType[]> =>
      (await request<{ data: MirrorType[] }>(fetcher, `${mirrorBase}/types`)).data,
    listMirrorSources: async (): Promise<MirrorSource[]> =>
      (await request<{ data: MirrorSource[] }>(fetcher, `${mirrorBase}/sources`)).data,
    createMirrorSource: (body: MirrorSourceRequest) =>
      request<MirrorSource>(fetcher, `${mirrorBase}/sources`, { method: 'POST', body }),
    updateMirrorSource: (id: string, body: MirrorSourceRequest) =>
      request<MirrorSource>(fetcher, `${mirrorBase}/sources/${enc(id)}`, { method: 'PUT', body }),
    deleteMirrorSource: (id: string) =>
      requestNoContent(fetcher, `${mirrorBase}/sources/${enc(id)}`, { method: 'DELETE' }),
    listMirrorProfiles: async (): Promise<MirrorProfile[]> =>
      (await request<{ data: MirrorProfile[] }>(fetcher, `${mirrorBase}/profiles`)).data,
    createMirrorProfile: (body: MirrorProfileRequest) =>
      request<MirrorProfile>(fetcher, `${mirrorBase}/profiles`, { method: 'POST', body }),
    updateMirrorProfile: (id: string, body: MirrorProfileRequest) =>
      request<MirrorProfile>(fetcher, `${mirrorBase}/profiles/${enc(id)}`, {
        method: 'PUT',
        body,
      }),
    deleteMirrorProfile: (id: string) =>
      requestNoContent(fetcher, `${mirrorBase}/profiles/${enc(id)}`, { method: 'DELETE' }),
    listMirrorPrefillRuns: async (profileId: string): Promise<MirrorPrefillRun[]> =>
      (
        await request<{ data: MirrorPrefillRun[] }>(
          fetcher,
          `${mirrorBase}/profiles/${enc(profileId)}/prefill-runs`,
        )
      ).data,
    startMirrorPrefill: (profileId: string) =>
      request<MirrorPrefillRun>(fetcher, `${mirrorBase}/profiles/${enc(profileId)}/prefill-runs`, {
        method: 'POST',
      }),
    getStorageMirror: (serverId: string) =>
      request<StorageMirror>(fetcher, `/api/portal/storage-servers/${enc(serverId)}/mirror`),
    putStorageMirror: (serverId: string, body: StorageMirrorRequest) =>
      request<StorageMirror>(fetcher, `/api/portal/storage-servers/${enc(serverId)}/mirror`, {
        method: 'PUT',
        body,
      }),
    // exact deletes the one entry whose key is prefix; without it everything
    // starting with prefix goes.
    deleteStorageMirrorCache: (serverId: string, source: string, prefix: string, exact = false) =>
      request<MirrorCacheDelete>(
        fetcher,
        `/api/portal/storage-servers/${enc(serverId)}/mirror/cache-deletes`,
        { method: 'POST', body: exact ? { source, prefix, exact } : { source, prefix } },
      ),
    requestMirrorCacheListing: (serverId: string, body: MirrorCacheListingRequest) =>
      request<MirrorCacheListing>(
        fetcher,
        `/api/portal/storage-servers/${enc(serverId)}/mirror/cache-listings`,
        { method: 'POST', body },
      ),
    getMirrorCacheListing: (serverId: string, listingId: string) =>
      request<MirrorCacheListing>(
        fetcher,
        `/api/portal/storage-servers/${enc(serverId)}/mirror/cache-listings/${enc(listingId)}`,
      ),
    getServerMirror: (serverId: string) =>
      request<ServerMirror>(fetcher, `/api/portal/servers/${enc(serverId)}/mirror`),
    putServerMirror: (serverId: string, body: ServerMirrorRequest) =>
      request<ServerMirror>(fetcher, `/api/portal/servers/${enc(serverId)}/mirror`, {
        method: 'PUT',
        body,
      }),
    rotateServerMirrorKey: (serverId: string) =>
      requestNoContent(fetcher, `/api/portal/servers/${enc(serverId)}/mirror/rotate-key`, {
        method: 'POST',
      }),
  };
}
