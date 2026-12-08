// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useRef, useState } from 'react';
import {
  Alert,
  Box,
  Button,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  LinearProgress,
  MenuItem,
  Stack,
  TextField,
  Tooltip,
  Typography,
} from '@mui/material';
import {
  PortalApiError,
  STORAGE_MODEL_CATEGORIES,
  isUploadAbort,
  uploadStorageFiles,
  type StorageAgentStatus,
  type StorageModelCategory,
  type StorageUploadRequest,
} from '../api';
import type { MessageKey, PortalApi, Translation } from './shared/types';
import { formatPortalError } from './shared/format';
import { packageNameFromArchive } from './storagePackageName';

const MAX_MODEL_FILES = 64;

const CATEGORY_LABEL: Record<StorageModelCategory, MessageKey> = {
  chat: 'storageCategoryChat',
  embedding: 'storageCategoryEmbedding',
  reranker: 'storageCategoryReranker',
  image: 'storageCategoryImage',
  asr: 'storageCategoryAsr',
  tts: 'storageCategoryTts',
  other: 'storageCategoryOther',
};

// The safe-segment rule the gateway and agent enforce (name, version, rel_path
// segments): 1..128 of [A-Za-z0-9._-], no leading or trailing dot. Reserved
// Windows device names are left to the server's answer.
const SAFE_SEGMENT = /^[A-Za-z0-9_-][A-Za-z0-9._-]{0,127}$/;
// Windows reserved device names, with or without an extension, any case
// (mirrors routing.ValidStorageSegment).
const RESERVED_DEVICE = /^(?:CON|PRN|AUX|NUL|COM[1-9]|LPT[1-9])$/i;
function safeSegment(v: string): boolean {
  if (!SAFE_SEGMENT.test(v) || v.endsWith('.')) return false;
  return !RESERVED_DEVICE.test(v.split('.')[0]);
}
const SHA256 = /^[0-9a-f]{64}$/;
function shaInvalid(v: string | undefined): boolean {
  const x = (v ?? '').trim().toLowerCase();
  return x !== '' && !SHA256.test(x);
}

type Phase = 'form' | 'uploading' | 'done';
type Progress = { sent: number; total: number };

export type StorageUploadDialogProps = Readonly<{
  serverId: string;
  status: StorageAgentStatus;
  open: boolean;
  onClose: () => void;
  onDone: () => void;
  t: Translation;
  api: Pick<PortalApi, 'createStorageUpload' | 'cancelStorageJob'>;
  // The fetcher the chunks go through; the page's fetch by default.
  fetcher?: typeof fetch;
  // Replaceable in tests (backoff waits).
  sleep?: (ms: number, signal?: AbortSignal) => Promise<void>;
}>;

function formatBytes(n: number): string {
  if (n < 1024) return `${n} B`;
  const units = ['KiB', 'MiB', 'GiB', 'TiB'];
  let v = n / 1024;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return `${v.toFixed(v < 10 ? 2 : 1)} ${units[i]}`;
}

export function StorageUploadDialog({
  serverId,
  status,
  open,
  onClose,
  onDone,
  t,
  api,
  fetcher,
  sleep,
}: StorageUploadDialogProps) {
  const [kind, setKind] = useState<'binary' | 'model'>(status.binaries_dir ? 'binary' : 'model');
  const [binaryFile, setBinaryFile] = useState<File | null>(null);
  const [name, setName] = useState('');
  const [version, setVersion] = useState('');
  const [category, setCategory] = useState<StorageModelCategory>('chat');
  const [modelFiles, setModelFiles] = useState<File[]>([]);
  const [sha, setSha] = useState<string[]>([]);
  const [phase, setPhase] = useState<Phase>('form');
  const [progress, setProgress] = useState<Progress[]>([]);
  const [rate, setRate] = useState(0);
  const [error, setError] = useState('');
  const abortRef = useRef<AbortController | null>(null);
  const jobRef = useRef('');
  // The job id whose cancel was already sent, so it is cancelled once.
  const cancelledRef = useRef('');

  // Cancels the running upload's job once; best effort, it may already be over.
  const cancelJob = () => {
    const id = jobRef.current;
    if (!id || cancelledRef.current === id) return;
    cancelledRef.current = id;
    api.cancelStorageJob(id).catch(() => undefined);
  };
  const cancelJobRef = useRef(cancelJob);
  cancelJobRef.current = cancelJob;
  // Leaving the page aborts a running upload and cancels its job.
  useEffect(
    () => () => {
      if (abortRef.current) {
        abortRef.current.abort();
        cancelJobRef.current();
      }
    },
    [],
  );

  const files: File[] = kind === 'binary' ? (binaryFile ? [binaryFile] : []) : modelFiles;
  const archive = binaryFile ? packageNameFromArchive(binaryFile.name) : null;

  const problems: string[] = [];
  if (!safeSegment(name)) problems.push(t.storageUploadErrName);
  if (kind === 'binary') {
    if (binaryFile && !archive) problems.push(t.storageUploadErrArchive);
    if (binaryFile?.size === 0) problems.push(t.storageUploadErrEmptyFile);
    if (!safeSegment(version)) problems.push(t.storageUploadErrVersion);
  } else {
    if (modelFiles.length < 1 || modelFiles.length > MAX_MODEL_FILES) {
      problems.push(t.storageUploadErrFileCount);
    }
    const seen = new Set<string>();
    let dup = false;
    if (modelFiles.some((f) => f.size === 0)) problems.push(t.storageUploadErrEmptyFile);
    for (const f of modelFiles) {
      if (!safeSegment(f.name)) problems.push(`${t.storageUploadErrFileName}: ${f.name}`);
      const low = f.name.toLowerCase();
      if (seen.has(low)) dup = true;
      seen.add(low);
    }
    if (dup) problems.push(t.storageUploadErrDuplicate);
  }
  const shaBad = files.some((_, i) => shaInvalid(sha[i]));
  const ready =
    files.length > 0 && problems.length === 0 && !shaBad && (kind === 'model' || !!archive);

  const pickBinary = (file: File | null) => {
    setBinaryFile(file);
    setSha([]);
    if (!file) return;
    const parsed = packageNameFromArchive(file.name);
    if (parsed) {
      setName(parsed.name);
      setVersion(parsed.version);
    }
  };

  const start = async () => {
    setError('');
    jobRef.current = '';
    cancelledRef.current = '';
    const startedAt = Date.now();
    const list = files;
    const req: StorageUploadRequest = {
      kind,
      category: kind === 'model' ? category : '',
      name,
      // R25: a model has no version; R10: a binary's version is required.
      version: kind === 'binary' ? version : '',
      archive_format: kind === 'binary' && archive ? archive.format : '',
      files: list.map((f, i) => ({
        rel_path: f.name,
        size: f.size,
        expected_sha256: (sha[i] ?? '').trim().toLowerCase(),
      })),
    };
    setProgress(list.map((f) => ({ sent: 0, total: f.size })));
    setRate(0);
    setPhase('uploading');
    const ctl = new AbortController();
    abortRef.current = ctl;
    try {
      const upload = await api.createStorageUpload(serverId, req);
      jobRef.current = upload.job_id;
      let base = -1;
      const sentBy: number[] = list.map(() => 0);
      await uploadStorageFiles(fetcher ?? fetch, serverId, upload, list, {
        signal: ctl.signal,
        ...(sleep ? { sleep } : {}),
        onProgress: (p) => {
          sentBy[p.fileIndex] = p.sent;
          const sum = sentBy.reduce((a, b) => a + b, 0);
          if (base < 0) base = sum;
          const secs = (Date.now() - startedAt) / 1000;
          if (secs > 0.5) setRate(Math.max(0, (sum - base) / secs));
          setProgress((prev) =>
            prev.map((x, i) => (i === p.fileIndex ? { sent: p.sent, total: p.total } : x)),
          );
        },
      });
      setPhase('done');
      onDone();
    } catch (err) {
      if (isUploadAbort(err)) {
        // Cancel before the job existed or after it was created: either way
        // the job must not stay behind holding the package key.
        cancelJob();
        setPhase('form');
        return;
      }
      let msg = formatPortalError(err, t);
      if (err instanceof PortalApiError && err.errorCode) msg += ` (${err.errorCode})`;
      if (jobRef.current) msg += ` ${t.storageUploadCancelledNote}`;
      setError(msg);
      setPhase('form');
      // The job is of no use any more; best effort, it may already be over.
      cancelJob();
    } finally {
      abortRef.current = null;
    }
  };

  const cancel = () => {
    abortRef.current?.abort();
    cancelJob();
  };

  const uploading = phase === 'uploading';
  const kindButton = (k: 'binary' | 'model', enabled: boolean, label: string, why: string) => (
    <Tooltip title={enabled ? '' : why}>
      <span>
        <Button
          variant={kind === k ? 'contained' : 'outlined'}
          aria-pressed={kind === k}
          disabled={!enabled || uploading}
          onClick={() => setKind(k)}
        >
          {label}
        </Button>
      </span>
    </Tooltip>
  );

  return (
    <Dialog open={open} onClose={uploading ? undefined : onClose} fullWidth maxWidth="sm">
      <DialogTitle>{t.storageUploadTitle}</DialogTitle>
      <DialogContent>
        <Stack spacing={2} sx={{ mt: 1 }}>
          <Stack direction="row" spacing={1} role="group" aria-label={t.storageUploadKind}>
            {kindButton(
              'binary',
              status.binaries_dir,
              t.storageUploadKindBinary,
              t.storageUploadKindBinaryDisabled,
            )}
            {kindButton(
              'model',
              status.models_dir,
              t.storageUploadKindModel,
              t.storageUploadKindModelDisabled,
            )}
          </Stack>
          {phase !== 'done' && (
            <Button component="label" variant="outlined" disabled={uploading}>
              {kind === 'binary' ? t.storageUploadChooseArchive : t.storageUploadChooseFiles}
              <input
                hidden
                type="file"
                data-testid="storage-upload-file-input"
                multiple={kind === 'model'}
                onChange={(e) => {
                  const picked = Array.from(e.target.files ?? []);
                  if (kind === 'binary') pickBinary(picked[0] ?? null);
                  else {
                    setModelFiles(picked);
                    setSha([]);
                  }
                  e.target.value = '';
                }}
              />
            </Button>
          )}
          <TextField
            label={t.storageUploadName}
            value={name}
            onChange={(e) => setName(e.target.value)}
            disabled={uploading}
            size="small"
          />
          {kind === 'binary' ? (
            <TextField
              label={t.storageUploadVersion}
              value={version}
              onChange={(e) => setVersion(e.target.value)}
              disabled={uploading}
              size="small"
              required
              error={version !== '' && !safeSegment(version)}
            />
          ) : (
            <TextField
              select
              label={t.storageUploadCategory}
              value={category}
              onChange={(e) => setCategory(e.target.value as StorageModelCategory)}
              disabled={uploading}
              size="small"
            >
              {STORAGE_MODEL_CATEGORIES.map((c) => (
                <MenuItem key={c} value={c}>
                  {t[CATEGORY_LABEL[c]]}
                </MenuItem>
              ))}
            </TextField>
          )}
          {files.map((f, i) => (
            <Box key={`${f.name}-${i}`}>
              <Typography variant="body2">
                {f.name} ({formatBytes(f.size)})
              </Typography>
              {phase === 'form' && (
                <TextField
                  label={t.storageUploadSha256}
                  value={sha[i] ?? ''}
                  onChange={(e) =>
                    setSha((prev) => {
                      const next = [...prev];
                      next[i] = e.target.value;
                      return next;
                    })
                  }
                  size="small"
                  fullWidth
                  error={shaInvalid(sha[i])}
                  helperText={shaInvalid(sha[i]) ? t.storageUploadErrSha256 : undefined}
                  slotProps={{ htmlInput: { 'aria-label': `${t.storageUploadSha256} ${f.name}` } }}
                />
              )}
              {phase !== 'form' && progress[i] && (
                <LinearProgress
                  variant="determinate"
                  value={progress[i].total > 0 ? (100 * progress[i].sent) / progress[i].total : 100}
                  aria-label={f.name}
                />
              )}
            </Box>
          ))}
          {uploading && rate > 0 && (
            <Typography variant="caption">{formatBytes(rate)}/s</Typography>
          )}
          {phase === 'form' && problems.length > 0 && files.length > 0 && (
            <Alert severity="warning">{problems.join(' ')}</Alert>
          )}
          {error && <Alert severity="error">{error}</Alert>}
          {phase === 'done' && <Alert severity="success">{t.storageUploadDone}</Alert>}
        </Stack>
      </DialogContent>
      <DialogActions>
        {uploading ? (
          <Button color="warning" onClick={cancel}>
            {t.storageUploadCancel}
          </Button>
        ) : (
          <Button onClick={onClose}>{t.storageUploadClose}</Button>
        )}
        {phase !== 'done' && (
          <Button variant="contained" disabled={!ready || uploading} onClick={() => void start()}>
            {t.storageUploadStart}
          </Button>
        )}
      </DialogActions>
    </Dialog>
  );
}
