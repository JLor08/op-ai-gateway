// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The storage-server catalog, upload, Hugging Face import and job routes.
// Mirrors the Go DTOs in portal/service_storage_catalog.go, _jobs.go,
// _uploads.go, _hf.go and _document.go (StorageAgentStatusDTO).

import {
  type Fetcher,
  buildQueryString,
  request,
  requestNoContent,
  requestRawBody,
} from './transport';

// The seven model categories (they mirror the routing model roles).
export const STORAGE_MODEL_CATEGORIES = [
  'chat',
  'embedding',
  'reranker',
  'image',
  'asr',
  'tts',
  'other',
] as const;
export type StorageModelCategory = (typeof STORAGE_MODEL_CATEGORIES)[number];

export type StoragePackageKind = 'binary' | 'model';
export type StorageArchiveFormat = 'zip' | 'tar.gz';

export interface StoragePackageFile {
  rel_path: string;
  size_bytes: number;
  sha256?: string;
}

export interface StoragePackage {
  id: string;
  kind: string;
  category: string;
  name: string;
  version: string;
  archive_format: string;
  // 'upload', 'hf' or another source a newer gateway adds.
  source: string;
  hf_repo: string;
  hf_revision: string;
  // ingesting, ready, failed, deleting ... typed wide on purpose.
  state: string;
  error: string;
  size_bytes: number;
  unpacked_bytes: number;
  files: StoragePackageFile[];
  entry_count: number;
  // Descriptor platform; empty for a legacy package without op-package.json.
  platform: string;
  install_script: boolean;
  entrypoints: string[];
  network: boolean;
  created_at: string;
}

export interface StorageAgentStatus {
  effective: boolean;
  declared: boolean;
  binaries_dir: boolean;
  models_dir: boolean;
  listening: boolean;
  tls: boolean;
  hf_token_configured: boolean;
  listen_port: number;
  max_concurrent_transfers: number;
  max_transfer_mbps: number;
}

export interface StorageCatalog {
  packages: StoragePackage[];
  can_manage: boolean;
  status: StorageAgentStatus;
}

export interface StorageJobProgress {
  phase: string;
  bytes_done: number;
  bytes_total: number;
  rate_bps: number;
  eta_seconds: number | null;
  current_file?: string;
  updated_at: string;
}

export interface StorageJob {
  id: string;
  // upload, hf_import, delete ... typed wide on purpose.
  kind: string;
  // queued, running, done, failed, cancelled ...
  state: string;
  initiated_by: string;
  initiated_by_name: string;
  source_server_id: string;
  target_server_id: string;
  package_id: string;
  error_code: string;
  error_message: string;
  // The job's package snapshot (opaque JSON).
  package: unknown;
  bytes_total: number;
  created_at: string;
  started_at: string | null;
  finished_at: string | null;
  progress?: StorageJobProgress;
  // A copy's install target: native or wsl:<distro> (absent for other kinds
  // and for an older gateway).
  install_target?: string;
  // The tail of the install script's output; sent only to callers who can
  // manage the server. Free text from the script: render as plain text only.
  script_log?: string;
}

export interface UploadFileRequest {
  rel_path: string;
  size: number;
  // Optional: 64 lowercase hex digits; the agent fails the upload on a mismatch.
  expected_sha256: string;
}

export interface StorageUploadRequest {
  kind: StoragePackageKind;
  // A model's category; '' for a binary.
  category: string;
  name: string;
  // A binary's version (required); '' for a model (models carry no version).
  version: string;
  // A binary's archive format; '' for a model.
  archive_format: StorageArchiveFormat | '';
  files: UploadFileRequest[];
}

export interface StorageUpload {
  job_id: string;
  package_id: string;
  chunk_bytes: number;
  files: UploadFileRequest[];
}

export interface StorageUploadFileStatus {
  rel_path: string;
  received_bytes: number;
  complete: boolean;
}

export interface StorageUploadStatus {
  files: StorageUploadFileStatus[];
  state: string;
  error_code?: string;
}

export interface StorageChunkResult {
  received_bytes: number;
  complete: boolean;
}

export interface HFFile {
  path: string;
  size: number;
  lfs: boolean;
  // False for a path the storage layout cannot hold (e.g. .gitattributes).
  importable: boolean;
}

export interface HFListing {
  request_id: string;
  // pending, ready or failed.
  state: string;
  repo: string;
  revision: string;
  commit: string;
  error_code: string;
  files: HFFile[];
  truncated: boolean;
}

export interface HFListingRequest {
  repo: string;
  revision: string;
}

export interface HFImportRequest {
  request_id: string;
  category: string;
  name: string;
  paths: string[];
}

// The install target of an AI server's native install directories.
export const COPY_TARGET_NATIVE = 'native';

// One copy target of a package (CopyTargetDTO): an AI server and native or
// one of its WSL distros.
export interface CopyTarget {
  server_id: string;
  name: string;
  // native or wsl:<distro>.
  target: string;
  // native, or the distro of a WSL target.
  target_label: string;
  // The target's package platform; empty when it reports none.
  platform: string;
  // A package without a matching platform is offered natively anyway.
  platform_warning: boolean;
  // A stopped WSL distro whose helper was ok at its last run: the copy starts it.
  distro_stopped?: boolean;
  eligible: boolean;
  // copy.target_not_configured, copy.space_insufficient ... typed wide.
  reason?: string;
  fits?: boolean;
  free_bytes?: number;
  required_bytes?: number;
}

// One requested copy target (CopyTargetRef).
export interface CopyTargetRef {
  server_id: string;
  target: string;
}

// The outcome for one requested target (CopyJobResultDTO): the queued job or
// the code it was refused with.
export interface CopyJobResult {
  target_server_id: string;
  target: string;
  job?: StorageJob;
  error_code?: string;
}

// One package the AI server's agent reports as installed (InstalledPackageDTO).
export interface InstalledPackage {
  install_job_id: string;
  package_id: string;
  // binary | model
  kind: string;
  category: string;
  name: string;
  version: string;
  digest: string;
  // Absolute path on the AI server (what a runtime spec's binary points at).
  path: string;
  files: number;
  bytes: number;
  installed_at: string;
  // The running delete, else the newest failed/cancelled one.
  delete_job?: StorageJob;
  // native or wsl:<distro> (path is then a POSIX path inside the distro).
  target: string;
  // Display-only witness: the digest recomputed from the tree on disk and the
  // install job's (both empty when unknown), and whether the state differs
  // from the install (digests differ, or the verification failed).
  snapshot_digest: string;
  install_snapshot_digest: string;
  state_changed: boolean;
  verification?: InstalledVerification;
}

// The agent's last verification result of an installed snapshot package.
export interface InstalledVerification {
  // ok | failed
  state: string;
  // The failure class (failed only): file missing, file changed ...
  class?: string;
  // Since when this result holds; not the time of the last check.
  at: string;
}

export interface InstalledPackages {
  // False: the agent is too old to report installed packages.
  supported: boolean;
  // The agent's runtime_allow_installed_binaries opt-in.
  allow_installed_binaries: boolean;
  packages: InstalledPackage[];
}

const base = (serverId: string) => `/api/portal/storage-servers/${encodeURIComponent(serverId)}`;

export function storageApi(fetcher: Fetcher) {
  return {
    getStorageCatalog: (serverId: string) =>
      request<StorageCatalog>(fetcher, `${base(serverId)}/packages`),
    deleteStoragePackage: (serverId: string, packageId: string) =>
      request<StorageJob>(fetcher, `${base(serverId)}/packages/${encodeURIComponent(packageId)}`, {
        method: 'DELETE',
      }),
    createStorageUpload: (serverId: string, body: StorageUploadRequest) =>
      request<StorageUpload>(fetcher, `${base(serverId)}/uploads`, { method: 'POST', body }),
    getStorageUploadStatus: (serverId: string, jobId: string, signal?: AbortSignal) =>
      request<StorageUploadStatus>(
        fetcher,
        `${base(serverId)}/uploads/${encodeURIComponent(jobId)}`,
        signal ? { signal } : {},
      ),
    putStorageUploadChunk: (
      serverId: string,
      jobId: string,
      index: number,
      offset: number,
      chunk: Blob,
      signal?: AbortSignal,
    ) =>
      requestRawBody<StorageChunkResult>(
        fetcher,
        `${base(serverId)}/uploads/${encodeURIComponent(jobId)}/files/${index}${buildQueryString({ offset })}`,
        { method: 'PUT', body: chunk, ...(signal ? { signal } : {}) },
      ),
    requestHFListing: (serverId: string, body: HFListingRequest) =>
      request<HFListing>(fetcher, `${base(serverId)}/hf/listings`, { method: 'POST', body }),
    getHFListing: (serverId: string, requestId: string) =>
      request<HFListing>(fetcher, `${base(serverId)}/hf/listings/${encodeURIComponent(requestId)}`),
    createHFImport: (serverId: string, body: HFImportRequest) =>
      request<StorageJob>(fetcher, `${base(serverId)}/hf/imports`, { method: 'POST', body }),
    listStorageJobs: async (
      serverId: string,
      opts: { active?: boolean; limit?: number } = {},
    ): Promise<StorageJob[]> => {
      const res = await request<{ data: StorageJob[] }>(
        fetcher,
        `${base(serverId)}/jobs${buildQueryString({ active: opts.active ? '1' : undefined, limit: opts.limit })}`,
      );
      return res.data;
    },
    listServerStorageJobs: async (
      serverId: string,
      opts: { active?: boolean; limit?: number } = {},
    ): Promise<StorageJob[]> => {
      const res = await request<{ data: StorageJob[] }>(
        fetcher,
        `/api/portal/servers/${encodeURIComponent(serverId)}/storage-jobs${buildQueryString({ active: opts.active ? '1' : undefined, limit: opts.limit })}`,
      );
      return res.data;
    },
    listCopyTargets: async (serverId: string, packageId: string): Promise<CopyTarget[]> => {
      const res = await request<{ data: CopyTarget[] }>(
        fetcher,
        `${base(serverId)}/packages/${encodeURIComponent(packageId)}/copy-targets`,
      );
      return res.data;
    },
    createCopyJobs: async (
      serverId: string,
      packageId: string,
      targets: CopyTargetRef[],
    ): Promise<CopyJobResult[]> => {
      const res = await request<{ data: CopyJobResult[] }>(
        fetcher,
        `${base(serverId)}/packages/${encodeURIComponent(packageId)}/copies`,
        { method: 'POST', body: { targets } },
      );
      return res.data;
    },
    listInstalledPackages: (serverId: string) =>
      request<InstalledPackages>(
        fetcher,
        `/api/portal/servers/${encodeURIComponent(serverId)}/installed-packages`,
      ),
    deleteInstalledPackage: (serverId: string, installJobId: string) =>
      request<StorageJob>(
        fetcher,
        `/api/portal/servers/${encodeURIComponent(serverId)}/installed-packages/${encodeURIComponent(installJobId)}`,
        { method: 'DELETE' },
      ),
    cancelStorageJob: (jobId: string) =>
      requestNoContent(fetcher, `/api/portal/storage-jobs/${encodeURIComponent(jobId)}/cancel`, {
        method: 'POST',
      }),
  };
}
