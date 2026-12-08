// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useRef, useState } from 'react';
import {
  Alert,
  Box,
  Button,
  Checkbox,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  FormControlLabel,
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
  type HFListing,
  type StorageAgentStatus,
  type StorageModelCategory,
} from '../api';
import type { PortalApi, Translation } from './shared/types';
import { formatChatRunErrorCode, formatPortalError } from './shared/format';
import { formatBytes } from './shared/formatBytes';
import { STORAGE_CATEGORY_LABEL, safeSegment } from './storagePackageName';

// The listing is polled once a second for at most a minute.
export const HF_POLL_MS = 1000;
export const HF_POLL_MAX = 60;

type Phase = 'form' | 'listing' | 'ready' | 'failed' | 'timeout' | 'importing' | 'done';

export type HFImportDialogProps = Readonly<{
  serverId: string;
  status: StorageAgentStatus;
  open: boolean;
  onClose: () => void;
  onDone: () => void;
  t: Translation;
  api: Pick<PortalApi, 'requestHFListing' | 'getHFListing' | 'createHFImport'>;
  // Replaceable in tests (the 1 s poll wait); rejects when the signal aborts.
  sleep?: (ms: number, signal: AbortSignal) => Promise<void>;
}>;

function defaultSleep(ms: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal.aborted) {
      reject(new Error('aborted'));
      return;
    }
    const onAbort = () => {
      clearTimeout(timer);
      reject(new Error('aborted'));
    };
    const timer = setTimeout(() => {
      signal.removeEventListener('abort', onAbort);
      resolve();
    }, ms);
    signal.addEventListener('abort', onAbort, { once: true });
  });
}

// The repo's last path segment is the suggested package name.
function nameFromRepo(repo: string): string {
  const parts = repo.trim().split('/');
  return parts[parts.length - 1] ?? '';
}

export function HFImportDialog({
  serverId,
  status,
  open,
  onClose,
  onDone,
  t,
  api,
  sleep,
}: HFImportDialogProps) {
  const [repo, setRepo] = useState('');
  const [revision, setRevision] = useState('main');
  const [phase, setPhase] = useState<Phase>('form');
  const [listing, setListing] = useState<HFListing | null>(null);
  const [chosen, setChosen] = useState<string[]>([]);
  const [category, setCategory] = useState<StorageModelCategory>('chat');
  const [name, setName] = useState('');
  const [error, setError] = useState('');
  // The poll loop's controller: aborted on unmount, on close and on a new request.
  const pollRef = useRef<AbortController | null>(null);

  const stopPolling = () => {
    pollRef.current?.abort();
    pollRef.current = null;
  };
  useEffect(() => stopPolling, []);
  // Closing the dialog ends the poll and forgets the request.
  useEffect(() => {
    if (open) return;
    stopPolling();
    setPhase('form');
    setListing(null);
    setChosen([]);
    setError('');
  }, [open]);

  const requestListing = async () => {
    stopPolling();
    const ctl = new AbortController();
    pollRef.current = ctl;
    setError('');
    setListing(null);
    setChosen([]);
    setPhase('listing');
    const wait = sleep ?? defaultSleep;
    try {
      let current = await api.requestHFListing(serverId, {
        repo: repo.trim(),
        revision: revision.trim() || 'main',
      });
      for (let polls = 0; current.state === 'pending'; polls++) {
        if (polls >= HF_POLL_MAX) {
          setPhase('timeout');
          return;
        }
        await wait(HF_POLL_MS, ctl.signal);
        if (ctl.signal.aborted) return;
        current = await api.getHFListing(serverId, current.request_id);
      }
      if (ctl.signal.aborted) return;
      setListing(current);
      if (current.state === 'ready') {
        setName(nameFromRepo(current.repo || repo));
        setPhase('ready');
      } else {
        setPhase('failed');
      }
    } catch (err) {
      if (ctl.signal.aborted) return;
      setError(formatPortalError(err, t));
      setPhase('form');
    }
  };

  const startImport = async () => {
    if (!listing) return;
    setError('');
    setPhase('importing');
    try {
      await api.createHFImport(serverId, {
        request_id: listing.request_id,
        category,
        name,
        // Never a path the storage layout cannot hold, whatever was ticked.
        paths: chosen.filter((p) => listing.files.some((f) => f.path === p && f.importable)),
      });
      setPhase('done');
      onDone();
    } catch (err) {
      let msg = formatPortalError(err, t);
      // A message that names the field helps; the code is already in the label.
      if (
        err instanceof PortalApiError &&
        err.code === 'storage.hf_import_invalid' &&
        err.message
      ) {
        msg += ` (${err.message})`;
      }
      setError(msg);
      setPhase('ready');
    }
  };

  const toggle = (path: string, on: boolean) =>
    setChosen((prev) => (on ? [...prev, path] : prev.filter((p) => p !== path)));

  const nameOk = safeSegment(name);
  const busy = phase === 'listing' || phase === 'importing';
  const modelsDir = status.models_dir;

  return (
    <Dialog open={open} onClose={busy ? undefined : onClose} fullWidth maxWidth="sm">
      <DialogTitle>{t.hfImportTitle}</DialogTitle>
      <DialogContent>
        <Stack spacing={2} sx={{ mt: 1 }}>
          {(phase === 'form' || phase === 'listing') && (
            <>
              <TextField
                label={t.hfRepo}
                value={repo}
                onChange={(e) => setRepo(e.target.value)}
                disabled={busy}
                size="small"
              />
              <TextField
                label={t.hfRevision}
                value={revision}
                onChange={(e) => setRevision(e.target.value)}
                disabled={busy}
                size="small"
              />
              {!modelsDir && <Alert severity="warning">{t.storageUploadKindModelDisabled}</Alert>}
            </>
          )}
          {phase === 'listing' && (
            <Box>
              <Typography variant="body2">{t.hfListing}</Typography>
              <LinearProgress />
            </Box>
          )}
          {phase === 'timeout' && <Alert severity="warning">{t.hfListingTimeout}</Alert>}
          {phase === 'failed' && listing && (
            <Alert severity="error">{formatChatRunErrorCode(listing.error_code, t)}</Alert>
          )}
          {phase === 'ready' || phase === 'importing' || phase === 'done' ? (
            <>
              <Typography variant="subtitle2">
                {listing?.repo}@{(listing?.commit ?? '').slice(0, 12)}
              </Typography>
              {listing?.truncated && <Alert severity="warning">{t.hfTruncated}</Alert>}
              <Box role="group" aria-label={t.hfFilesHeading}>
                {(listing?.files ?? []).map((f) => (
                  <Tooltip key={f.path} title={f.importable ? '' : t.hfNotImportable}>
                    <Box component="span" sx={{ display: 'block' }}>
                      <FormControlLabel
                        disabled={!f.importable || phase !== 'ready'}
                        control={
                          <Checkbox
                            size="small"
                            checked={chosen.includes(f.path)}
                            onChange={(e) => toggle(f.path, e.target.checked)}
                          />
                        }
                        label={`${f.path} (${formatBytes(f.size)})`}
                      />
                    </Box>
                  </Tooltip>
                ))}
              </Box>
              <TextField
                label={t.hfName}
                value={name}
                onChange={(e) => setName(e.target.value)}
                disabled={phase !== 'ready'}
                size="small"
                error={name !== '' && !nameOk}
                helperText={name !== '' && !nameOk ? t.storageUploadErrName : undefined}
              />
              <TextField
                select
                label={t.storageUploadCategory}
                value={category}
                onChange={(e) => setCategory(e.target.value as StorageModelCategory)}
                disabled={phase !== 'ready'}
                size="small"
              >
                {STORAGE_MODEL_CATEGORIES.map((c) => (
                  <MenuItem key={c} value={c}>
                    {t[STORAGE_CATEGORY_LABEL[c]]}
                  </MenuItem>
                ))}
              </TextField>
              {phase === 'ready' && chosen.length === 0 && (
                <Typography variant="caption">{t.hfNoFileChosen}</Typography>
              )}
            </>
          ) : null}
          {error && <Alert severity="error">{error}</Alert>}
          {phase === 'done' && <Alert severity="success">{t.hfImportDone}</Alert>}
        </Stack>
      </DialogContent>
      <DialogActions>
        {phase === 'listing' && (
          <Button
            color="warning"
            onClick={() => {
              stopPolling();
              setPhase('form');
            }}
          >
            {t.storageUploadCancel}
          </Button>
        )}
        {(phase === 'ready' || phase === 'failed' || phase === 'timeout') && (
          <Button onClick={() => (phase === 'ready' ? setPhase('form') : void requestListing())}>
            {phase === 'ready' ? t.hfBack : t.hfRetry}
          </Button>
        )}
        {phase !== 'listing' && (
          <Button onClick={onClose} disabled={phase === 'importing'}>
            {t.hfClose}
          </Button>
        )}
        {phase === 'form' && (
          <Button
            variant="contained"
            disabled={repo.trim() === '' || !modelsDir}
            onClick={() => void requestListing()}
          >
            {t.hfListFiles}
          </Button>
        )}
        {(phase === 'ready' || phase === 'importing') && (
          <Button
            variant="contained"
            disabled={phase === 'importing' || chosen.length === 0 || !nameOk}
            onClick={() => void startImport()}
          >
            {t.hfImportStart}
          </Button>
        )}
      </DialogActions>
    </Dialog>
  );
}
