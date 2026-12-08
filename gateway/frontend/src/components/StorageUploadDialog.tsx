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
import type { PortalApi, Translation } from './shared/types';
import { formatPortalError } from './shared/format';
import { formatBytes } from './shared/formatBytes';
import { STORAGE_CATEGORY_LABEL, packageNameFromArchive, safeSegment } from './storagePackageName';

const MAX_MODEL_FILES = 64;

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

type UploadKind = 'binary' | 'model';

// The files the upload sends: the one archive of a binary, the model's files.
function selectedFiles(kind: UploadKind, binaryFile: File | null, modelFiles: File[]): File[] {
  if (kind !== 'binary') return modelFiles;
  return binaryFile ? [binaryFile] : [];
}

// The problems the form shows (name, archive, version, file names and count).
function modelFileProblems(t: Translation, modelFiles: File[]): string[] {
  const problems: string[] = [];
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
  return problems;
}

function binaryFileProblems(
  t: Translation,
  binaryFile: File | null,
  archive: ReturnType<typeof packageNameFromArchive>,
  version: string,
): string[] {
  const problems: string[] = [];
  if (binaryFile && !archive) problems.push(t.storageUploadErrArchive);
  if (binaryFile?.size === 0) problems.push(t.storageUploadErrEmptyFile);
  if (!safeSegment(version)) problems.push(t.storageUploadErrVersion);
  return problems;
}

type FormState = {
  kind: UploadKind;
  name: string;
  version: string;
  category: StorageModelCategory;
  binaryFile: File | null;
  modelFiles: File[];
  sha: string[];
};

function uploadProblems(
  t: Translation,
  form: FormState,
  archive: ReturnType<typeof packageNameFromArchive>,
): string[] {
  const problems: string[] = [];
  if (!safeSegment(form.name)) problems.push(t.storageUploadErrName);
  if (form.kind === 'binary') {
    problems.push(...binaryFileProblems(t, form.binaryFile, archive, form.version));
  } else {
    problems.push(...modelFileProblems(t, form.modelFiles));
  }
  return problems;
}

function isReady(
  kind: UploadKind,
  files: File[],
  problems: string[],
  shaBad: boolean,
  archive: ReturnType<typeof packageNameFromArchive>,
): boolean {
  return files.length > 0 && problems.length === 0 && !shaBad && (kind === 'model' || !!archive);
}

function buildUploadRequest(
  form: FormState,
  list: File[],
  archive: ReturnType<typeof packageNameFromArchive>,
): StorageUploadRequest {
  const { kind } = form;
  return {
    kind,
    category: kind === 'model' ? form.category : '',
    name: form.name,
    // A model has no version; a binary's version is required.
    version: kind === 'binary' ? form.version : '',
    archive_format: kind === 'binary' && archive ? archive.format : '',
    files: list.map((f, i) => ({
      rel_path: f.name,
      size: f.size,
      expected_sha256: (form.sha[i] ?? '').trim().toLowerCase(),
    })),
  };
}

// The error line of a failed upload: the formatted error, its listener code
// and the note that the job was cancelled once it existed.
function uploadFailureMessage(err: unknown, t: Translation, jobStarted: boolean): string {
  let msg = formatPortalError(err, t);
  if (err instanceof PortalApiError && err.errorCode) msg += ` (${err.errorCode})`;
  if (jobStarted) msg += ` ${t.storageUploadCancelledNote}`;
  return msg;
}

// The upload's cancel plumbing: the abort controller of the running upload,
// the job it created and the once-only job cancel. Leaving the page aborts a
// running upload and cancels its job.
function useUploadCancel(api: Pick<PortalApi, 'cancelStorageJob'>) {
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
  useEffect(
    () => () => {
      if (abortRef.current) {
        abortRef.current.abort();
        cancelJobRef.current();
      }
    },
    [],
  );
  return { abortRef, jobRef, cancelledRef, cancelJob };
}

type UploadRun = {
  serverId: string;
  api: Pick<PortalApi, 'createStorageUpload'>;
  fetcher: typeof fetch;
  sleep: StorageUploadDialogProps['sleep'];
  t: Translation;
  req: StorageUploadRequest;
  list: File[];
  ctl: AbortController;
  jobRef: { current: string };
  cancelJob: () => void;
  onDone: () => void;
  setPhase: (p: Phase) => void;
  setError: (e: string) => void;
  setRate: (r: number) => void;
  setProgress: (fn: (prev: Progress[]) => Progress[]) => void;
};

// The progress callback of one upload: per-file sent bytes, the byte rate
// since the first report and the per-file progress bars.
function makeProgressHandler(run: UploadRun, startedAt: number) {
  let base = -1;
  const sentBy: number[] = run.list.map(() => 0);
  return (p: { fileIndex: number; sent: number; total: number }) => {
    sentBy[p.fileIndex] = p.sent;
    const sum = sentBy.reduce((a, b) => a + b, 0);
    if (base < 0) base = sum;
    const secs = (Date.now() - startedAt) / 1000;
    if (secs > 0.5) run.setRate(Math.max(0, (sum - base) / secs));
    run.setProgress((prev) =>
      prev.map((x, i) => (i === p.fileIndex ? { sent: p.sent, total: p.total } : x)),
    );
  };
}

// Creates the upload job and sends the files; every failure ends back in the
// form, with the job cancelled so it does not hold the package key.
async function performUpload(run: UploadRun, startedAt: number): Promise<void> {
  const { serverId, list, ctl, jobRef } = run;
  try {
    const upload = await run.api.createStorageUpload(serverId, run.req);
    jobRef.current = upload.job_id;
    await uploadStorageFiles(run.fetcher, serverId, upload, list, {
      signal: ctl.signal,
      ...(run.sleep ? { sleep: run.sleep } : {}),
      onProgress: makeProgressHandler(run, startedAt),
    });
    run.setPhase('done');
    run.onDone();
  } catch (err) {
    if (isUploadAbort(err)) {
      // Cancel before the job existed or after it was created: either way
      // the job must not stay behind holding the package key.
      run.cancelJob();
      run.setPhase('form');
      return;
    }
    run.setError(uploadFailureMessage(err, run.t, !!jobRef.current));
    run.setPhase('form');
    // The job is of no use any more; best effort, it may already be over.
    run.cancelJob();
  }
}

const UploadKindButton = ({
  kind,
  k,
  enabled,
  label,
  why,
  uploading,
  onSelect,
}: Readonly<{
  kind: UploadKind;
  k: UploadKind;
  enabled: boolean;
  label: string;
  why: string;
  uploading: boolean;
  onSelect: (k: UploadKind) => void;
}>) => (
  <Tooltip title={enabled ? '' : why}>
    <span>
      <Button
        variant={kind === k ? 'contained' : 'outlined'}
        aria-pressed={kind === k}
        disabled={!enabled || uploading}
        onClick={() => onSelect(k)}
      >
        {label}
      </Button>
    </span>
  </Tooltip>
);

const UploadFileRow = ({
  t,
  file,
  phase,
  sha,
  progress,
  onSha,
}: Readonly<{
  t: Translation;
  file: File;
  phase: Phase;
  sha: string | undefined;
  progress: Progress | undefined;
  onSha: (value: string) => void;
}>) => (
  <Box>
    <Typography variant="body2">
      {file.name} ({formatBytes(file.size)})
    </Typography>
    {phase === 'form' && (
      <TextField
        label={t.storageUploadSha256}
        value={sha ?? ''}
        onChange={(e) => onSha(e.target.value)}
        size="small"
        fullWidth
        error={shaInvalid(sha)}
        helperText={shaInvalid(sha) ? t.storageUploadErrSha256 : undefined}
        slotProps={{ htmlInput: { 'aria-label': `${t.storageUploadSha256} ${file.name}` } }}
      />
    )}
    {phase !== 'form' && progress && (
      <LinearProgress
        variant="determinate"
        value={progress.total > 0 ? (100 * progress.sent) / progress.total : 100}
        aria-label={file.name}
      />
    )}
  </Box>
);

const UploadFileChooser = ({
  t,
  kind,
  disabled,
  onBinary,
  onModels,
}: Readonly<{
  t: Translation;
  kind: UploadKind;
  disabled: boolean;
  onBinary: (file: File | null) => void;
  onModels: (files: File[]) => void;
}>) => (
  <Button component="label" variant="outlined" disabled={disabled}>
    {kind === 'binary' ? t.storageUploadChooseArchive : t.storageUploadChooseFiles}
    <input
      hidden
      type="file"
      data-testid="storage-upload-file-input"
      multiple={kind === 'model'}
      onChange={(e) => {
        const picked = Array.from(e.target.files ?? []);
        if (kind === 'binary') onBinary(picked[0] ?? null);
        else onModels(picked);
        e.target.value = '';
      }}
    />
  </Button>
);

const UploadAlerts = ({
  t,
  phase,
  problems,
  hasFiles,
  error,
}: Readonly<{
  t: Translation;
  phase: Phase;
  problems: string[];
  hasFiles: boolean;
  error: string;
}>) => (
  <>
    {phase === 'form' && problems.length > 0 && hasFiles && (
      <Alert severity="warning">{problems.join(' ')}</Alert>
    )}
    {error && <Alert severity="error">{error}</Alert>}
    {phase === 'done' && <Alert severity="success">{t.storageUploadDone}</Alert>}
  </>
);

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
  const [kind, setKind] = useState<UploadKind>(status.binaries_dir ? 'binary' : 'model');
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
  const { abortRef, jobRef, cancelledRef, cancelJob } = useUploadCancel(api);

  // Closing the dialog (only possible outside a running upload) forgets the
  // finished or failed attempt, so reopening it starts a fresh form instead of
  // the old "done" state without a file chooser.
  useEffect(() => {
    if (open) return;
    setBinaryFile(null);
    setModelFiles([]);
    setSha([]);
    setName('');
    setVersion('');
    setProgress([]);
    setRate(0);
    setError('');
    setPhase('form');
  }, [open]);

  const files = selectedFiles(kind, binaryFile, modelFiles);
  const archive = binaryFile ? packageNameFromArchive(binaryFile.name) : null;
  const form: FormState = { kind, name, version, category, binaryFile, modelFiles, sha };

  const problems = uploadProblems(t, form, archive);
  const shaBad = files.some((_, i) => shaInvalid(sha[i]));
  const ready = isReady(kind, files, problems, shaBad, archive);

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
    setProgress(files.map((f) => ({ sent: 0, total: f.size })));
    setRate(0);
    setPhase('uploading');
    const ctl = new AbortController();
    abortRef.current = ctl;
    try {
      await performUpload(
        {
          serverId,
          api,
          fetcher: fetcher ?? fetch,
          sleep,
          t,
          req: buildUploadRequest(form, files, archive),
          list: files,
          ctl,
          jobRef,
          cancelJob,
          onDone,
          setPhase,
          setError,
          setRate,
          setProgress,
        },
        startedAt,
      );
    } finally {
      abortRef.current = null;
    }
  };

  const cancel = () => {
    abortRef.current?.abort();
    cancelJob();
  };

  const uploading = phase === 'uploading';

  return (
    <Dialog open={open} onClose={uploading ? undefined : onClose} fullWidth maxWidth="sm">
      <DialogTitle>{t.storageUploadTitle}</DialogTitle>
      <DialogContent>
        <Stack spacing={2} sx={{ mt: 1 }}>
          <Stack direction="row" spacing={1} role="group" aria-label={t.storageUploadKind}>
            <UploadKindButton
              kind={kind}
              k="binary"
              enabled={status.binaries_dir}
              label={t.storageUploadKindBinary}
              why={t.storageUploadKindBinaryDisabled}
              uploading={uploading}
              onSelect={setKind}
            />
            <UploadKindButton
              kind={kind}
              k="model"
              enabled={status.models_dir}
              label={t.storageUploadKindModel}
              why={t.storageUploadKindModelDisabled}
              uploading={uploading}
              onSelect={setKind}
            />
          </Stack>
          {phase !== 'done' && (
            <UploadFileChooser
              t={t}
              kind={kind}
              disabled={uploading}
              onBinary={pickBinary}
              onModels={(picked) => {
                setModelFiles(picked);
                setSha([]);
              }}
            />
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
                  {t[STORAGE_CATEGORY_LABEL[c]]}
                </MenuItem>
              ))}
            </TextField>
          )}
          {files.map((f, i) => (
            <UploadFileRow
              key={`${f.name}-${i}`}
              t={t}
              file={f}
              phase={phase}
              sha={sha[i]}
              progress={progress[i]}
              onSha={(value) =>
                setSha((prev) => {
                  const next = [...prev];
                  next[i] = value;
                  return next;
                })
              }
            />
          ))}
          {uploading && rate > 0 && (
            <Typography variant="caption">{formatBytes(rate)}/s</Typography>
          )}
          <UploadAlerts
            t={t}
            phase={phase}
            problems={problems}
            hasFiles={files.length > 0}
            error={error}
          />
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
