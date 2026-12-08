// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useCallback, useEffect, useRef, useState } from 'react';
import {
  Alert,
  Box,
  Button,
  LinearProgress,
  Stack,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableRow,
  Typography,
} from '@mui/material';
import type { StorageJob } from '../api';
import type { MessageKey, PortalApi, Translation } from './shared/types';
import { formatChatRunErrorCode, formatDate, formatPortalError } from './shared/format';
import { formatBytes } from './shared/formatBytes';
import { Panel } from './shared/Panel';

// Active jobs are polled once a second, only while any is active.
export const JOBS_POLL_MS = 1000;
const PAGE = 50;

const KIND_LABEL: Record<string, MessageKey> = {
  upload: 'storageJobKindUpload',
  hf_import: 'storageJobKindHFImport',
  storage_delete: 'storageJobKindStorageDelete',
  copy: 'storageJobKindCopy',
  installed_delete: 'storageJobKindInstalledDelete',
};
const STATE_LABEL: Record<string, MessageKey> = {
  queued: 'storageJobStateQueued',
  running: 'storageJobStateRunning',
  done: 'storageJobStateDone',
  failed: 'storageJobStateFailed',
  cancelled: 'storageJobStateCancelled',
};
const PHASE_LABEL: Record<string, MessageKey> = {
  queued: 'storageJobPhaseQueued',
  transferring: 'storageJobPhaseTransferring',
  verifying: 'storageJobPhaseVerifying',
  extracting: 'storageJobPhaseExtracting',
  installing: 'storageJobPhaseInstalling',
};

export type StorageJobsSectionProps = Readonly<{
  t: Translation;
  api: Pick<PortalApi, 'listStorageJobs' | 'cancelStorageJob'>;
  serverId: string;
  // Phase 3 adds 'server' (the jobs of an AI server's installs).
  scope: 'storage';
  // Replaceable in tests (the poll wait); rejects when the signal aborts.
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

// The package a job works on, from its snapshot (opaque JSON on the wire).
function packageLabel(job: StorageJob): string {
  const p = job.package;
  if (p && typeof p === 'object') {
    const o = p as { name?: unknown; version?: unknown; category?: unknown };
    if (typeof o.name === 'string' && o.name !== '') {
      const extra = typeof o.version === 'string' && o.version !== '' ? ` ${o.version}` : '';
      const cat = typeof o.category === 'string' && o.category !== '' ? `${o.category}/` : '';
      return `${cat}${o.name}${extra}`;
    }
  }
  return job.package_id;
}

function label(map: Record<string, MessageKey>, key: string, t: Translation): string {
  const k = map[key];
  return k ? t[k] : key;
}

function formatEta(seconds: number): string {
  const s = Math.max(0, Math.round(seconds));
  const h = Math.floor(s / 3600);
  const m = Math.floor((s % 3600) / 60);
  const r = s % 60;
  if (h > 0) return `${h}:${String(m).padStart(2, '0')}:${String(r).padStart(2, '0')}`;
  return `${m}:${String(r).padStart(2, '0')}`;
}

export function StorageJobsSection({ t, api, serverId, sleep }: StorageJobsSectionProps) {
  const [active, setActive] = useState<StorageJob[]>([]);
  const [history, setHistory] = useState<StorageJob[]>([]);
  const [limit, setLimit] = useState(PAGE);
  // The last fetch filled its limit, so older jobs may exist.
  const [more, setMore] = useState(false);
  const [error, setError] = useState('');
  const [cancelError, setCancelError] = useState('');
  // Bumped to restart the poll loop (refresh, cancel).
  const [kick, setKick] = useState(0);
  const limitRef = useRef(limit);
  limitRef.current = limit;

  const loadHistory = useCallback(
    async (n: number) => {
      const rows = await api.listStorageJobs(serverId, { limit: n });
      setHistory(rows.filter((j) => j.state !== 'queued' && j.state !== 'running'));
      setMore(rows.length >= n);
    },
    [api, serverId],
  );

  // The poll loop: one fetch, then another second only while a job is active.
  useEffect(() => {
    const ctl = new AbortController();
    const wait = sleep ?? defaultSleep;
    void (async () => {
      let hadActive = false;
      try {
        await loadHistory(limitRef.current);
        for (;;) {
          const rows = await api.listStorageJobs(serverId, { active: true });
          if (ctl.signal.aborted) return;
          setActive(rows);
          setError('');
          if (rows.length === 0) {
            // A job that just finished moves into the history.
            if (hadActive) await loadHistory(limitRef.current);
            return;
          }
          hadActive = true;
          await wait(JOBS_POLL_MS, ctl.signal);
          if (ctl.signal.aborted) return;
        }
      } catch (err) {
        if (!ctl.signal.aborted) setError(formatPortalError(err, t));
      }
    })();
    return () => ctl.abort();
    // t is stable per language; a language switch re-renders the labels anyway.
  }, [api, serverId, sleep, kick, loadHistory]); // eslint-disable-line react-hooks/exhaustive-deps

  const loadMore = async () => {
    const next = limit + PAGE;
    setLimit(next);
    try {
      await loadHistory(next);
    } catch (err) {
      setError(formatPortalError(err, t));
    }
  };

  const cancel = async (id: string) => {
    setCancelError('');
    try {
      await api.cancelStorageJob(id);
    } catch (err) {
      setCancelError(formatPortalError(err, t));
    }
    setKick((k) => k + 1);
  };

  const jobError = (j: StorageJob) =>
    j.error_code ? formatChatRunErrorCode(j.error_code, t) : j.error_message;

  return (
    <>
      <Panel
        titleId="storage-jobs-active-heading"
        title={t.storageJobsActive}
        actions={
          <Button size="small" onClick={() => setKick((k) => k + 1)}>
            {t.storageCatalogRefresh}
          </Button>
        }
      >
        {error && <Alert severity="error">{error}</Alert>}
        {cancelError && <Alert severity="error">{cancelError}</Alert>}
        {active.length === 0 ? (
          <Typography variant="body2">{t.storageJobsNoneActive}</Typography>
        ) : (
          <Stack spacing={2}>
            {active.map((j) => {
              const pr = j.progress;
              const pct =
                pr && pr.bytes_total > 0
                  ? Math.min(100, (100 * pr.bytes_done) / pr.bytes_total)
                  : 0;
              return (
                <Box key={j.id} data-testid={`storage-active-job-${j.id}`}>
                  <Stack direction="row" spacing={1} sx={{ alignItems: 'center' }}>
                    <Typography variant="subtitle2" sx={{ flex: 1 }}>
                      {label(KIND_LABEL, j.kind, t)}: {packageLabel(j)}
                    </Typography>
                    <Typography variant="caption">{label(STATE_LABEL, j.state, t)}</Typography>
                    <Button size="small" color="warning" onClick={() => void cancel(j.id)}>
                      {t.storageJobsCancel}
                    </Button>
                  </Stack>
                  <LinearProgress
                    variant={pr && pr.bytes_total > 0 ? 'determinate' : 'indeterminate'}
                    value={pct}
                    aria-label={packageLabel(j)}
                  />
                  {pr && (
                    <Typography variant="caption" component="div">
                      {label(PHASE_LABEL, pr.phase, t)} · {formatBytes(pr.bytes_done)} /{' '}
                      {formatBytes(pr.bytes_total)}
                      {pr.rate_bps > 0 ? ` · ${formatBytes(pr.rate_bps)}/s` : ''}
                      {pr.eta_seconds != null
                        ? ` · ${t.storageJobEta} ${formatEta(pr.eta_seconds)}`
                        : ''}
                      {pr.current_file ? ` · ${pr.current_file}` : ''}
                    </Typography>
                  )}
                </Box>
              );
            })}
          </Stack>
        )}
      </Panel>
      <Panel titleId="storage-jobs-history-heading" title={t.storageJobsHistory}>
        {history.length === 0 ? (
          <Typography variant="body2">{t.storageJobsNoHistory}</Typography>
        ) : (
          <Table size="small">
            <TableHead>
              <TableRow>
                <TableCell>{t.storageJobColKind}</TableCell>
                <TableCell>{t.storageJobColPackage}</TableCell>
                <TableCell>{t.storageJobColUser}</TableCell>
                <TableCell>{t.storageJobColResult}</TableCell>
                <TableCell>{t.storageJobColError}</TableCell>
                <TableCell>{t.storageJobColStarted}</TableCell>
                <TableCell>{t.storageJobColFinished}</TableCell>
              </TableRow>
            </TableHead>
            <TableBody>
              {history.map((j) => (
                <TableRow key={j.id}>
                  <TableCell>{label(KIND_LABEL, j.kind, t)}</TableCell>
                  <TableCell>{packageLabel(j)}</TableCell>
                  <TableCell>{j.initiated_by_name || j.initiated_by}</TableCell>
                  <TableCell>{label(STATE_LABEL, j.state, t)}</TableCell>
                  <TableCell>{jobError(j)}</TableCell>
                  <TableCell>{formatDate(j.started_at ?? j.created_at, '')}</TableCell>
                  <TableCell>{formatDate(j.finished_at, '')}</TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
        {more && <Button onClick={() => void loadMore()}>{t.storageJobsLoadMore}</Button>}
      </Panel>
    </>
  );
}
