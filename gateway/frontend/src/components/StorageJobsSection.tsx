// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { Fragment, useCallback, useEffect, useRef, useState } from 'react';
import {
  Alert,
  Box,
  Button,
  Collapse,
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
import { abortableSleep, type AbortableSleep } from './shared/abortableSleep';
import { Panel } from './shared/Panel';

// Active jobs are polled once a second, only while any is active.
export const JOBS_POLL_MS = 1000;
// After a failed fetch the wait doubles (1 s, 2 s, 4 s ...) up to this.
export const JOBS_POLL_MAX_MS = 5000;
const PAGE = 50;

const KIND_LABEL: Record<string, MessageKey> = {
  upload: 'storageJobKindUpload',
  hf_import: 'storageJobKindHFImport',
  storage_delete: 'storageJobKindStorageDelete',
  copy: 'storageJobKindCopy',
  delete_installed: 'storageJobKindInstalledDelete',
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
  scripting: 'storageJobPhaseScripting',
};

export type StorageJobsSectionProps = Readonly<{
  t: Translation;
  // 'storage' needs listStorageJobs, 'server' needs listServerStorageJobs.
  api: Pick<PortalApi, 'cancelStorageJob'> &
    Partial<Pick<PortalApi, 'listStorageJobs' | 'listServerStorageJobs' | 'getStorageCatalog'>>;
  serverId: string;
  // 'storage': the jobs of a storage server (manage gate). 'server': the
  // copy jobs onto an AI server, cancellable by everyone who can see them.
  scope: 'storage' | 'server';
  // Replaceable in tests (the poll wait); rejects when the signal aborts.
  sleep?: AbortableSleep;
  // Whether the caller may cancel jobs. Undefined: read can_manage from the
  // server's catalog (cancel stays hidden until known).
  canManage?: boolean;
}>;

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

// A copy into a WSL distro names it after the package; native adds nothing.
function targetSuffix(job: StorageJob): string {
  const distro = job.install_target?.startsWith('wsl:') ? job.install_target.slice(4) : '';
  return distro ? ` · WSL ${distro}` : '';
}

// Terminal escape sequences (CSI, OSC, and the two-byte ESC sequences) in a
// script's output; built from a string so no control character sits in a
// regex literal.
const ESC = '\u001b';
const ANSI_ESCAPES = new RegExp(
  `${ESC}(?:\\[[0-?]*[ -/]*[@-~]|\\][^\u0007${ESC}]*(?:\u0007|${ESC}\\\\)|[0-~])`,
  'g',
);

// The script log as display text: escape sequences removed. It stays plain
// text (rendered as a React text node, never as HTML).
function scriptLogText(log: string): string {
  return log.replace(ANSI_ESCAPES, '');
}

// A job's install-script log, collapsed until opened, in a monospace block.
function ScriptLog({ job, t }: Readonly<{ job: StorageJob; t: Translation }>) {
  const [open, setOpen] = useState(false);
  if (!job.script_log) return null;
  return (
    <Box>
      <Button size="small" aria-expanded={open} onClick={() => setOpen((o) => !o)}>
        {open ? t.storageJobHideScriptLog : t.storageJobShowScriptLog}
      </Button>
      <Collapse in={open} unmountOnExit>
        <Box
          component="pre"
          data-testid={`script-log-${job.id}`}
          sx={{
            fontFamily: 'monospace',
            fontSize: '0.75rem',
            whiteSpace: 'pre-wrap',
            wordBreak: 'break-all',
            maxHeight: 320,
            overflow: 'auto',
            m: 0,
            p: 1,
            bgcolor: 'action.hover',
            borderRadius: 1,
          }}
        >
          {scriptLogText(job.script_log)}
        </Box>
      </Collapse>
    </Box>
  );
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

type PollDeps = {
  listJobs: (id: string, opts: { active?: boolean; limit?: number }) => Promise<StorageJob[]>;
  loadHistory: (n: number) => Promise<void>;
  serverId: string;
  signal: AbortSignal;
  wait: AbortableSleep;
  limitRef: { current: number };
  setActive: (rows: StorageJob[]) => void;
  setError: (msg: string) => void;
  getT: () => Translation;
};
type PollState = { hadActive: boolean; historyLoaded: boolean; failures: number };
type PollStep = { stop: boolean; delay: number };

// One fetch of the poll loop: stop (nothing active any more, or aborted), or
// the wait before the next fetch (a failed fetch shows its error and backs off).
async function pollStep(d: PollDeps, st: PollState): Promise<PollStep> {
  try {
    if (!st.historyLoaded) {
      await d.loadHistory(d.limitRef.current);
      st.historyLoaded = true;
    }
    const rows = await d.listJobs(d.serverId, { active: true });
    if (d.signal.aborted) return { stop: true, delay: 0 };
    d.setActive(rows);
    d.setError('');
    st.failures = 0;
    if (rows.length === 0) {
      // A job that just finished moves into the history.
      if (st.hadActive) await d.loadHistory(d.limitRef.current);
      return { stop: true, delay: 0 };
    }
    st.hadActive = true;
    return { stop: false, delay: JOBS_POLL_MS };
  } catch (err) {
    if (d.signal.aborted) return { stop: true, delay: 0 };
    d.setError(formatPortalError(err, d.getT()));
    st.failures++;
    return {
      stop: false,
      delay: Math.min(JOBS_POLL_MAX_MS, JOBS_POLL_MS * 2 ** (st.failures - 1)),
    };
  }
}

// Waits out the delay; false when the wait was aborted.
async function waitUnlessAborted(d: PollDeps, delay: number): Promise<boolean> {
  try {
    await d.wait(delay, d.signal);
  } catch {
    return false;
  }
  return !d.signal.aborted;
}

async function pollStorageJobs(d: PollDeps): Promise<void> {
  const st: PollState = { hadActive: false, historyLoaded: false, failures: 0 };
  for (;;) {
    const step = await pollStep(d, st);
    if (step.stop || !(await waitUnlessAborted(d, step.delay))) return;
  }
}

export function StorageJobsSection({
  t,
  api,
  serverId,
  scope,
  sleep,
  canManage: canManageProp,
}: StorageJobsSectionProps) {
  const [active, setActive] = useState<StorageJob[]>([]);
  const [history, setHistory] = useState<StorageJob[]>([]);
  const [limit, setLimit] = useState(PAGE);
  // The last fetch filled its limit, so older jobs may exist.
  const [more, setMore] = useState(false);
  const [error, setError] = useState('');
  const [cancelError, setCancelError] = useState('');
  const [cancelling, setCancelling] = useState<string[]>([]);
  // The ref guards a double click within one render; the state disables the button.
  const cancellingRef = useRef(new Set<string>());
  const [fetchedCanManage, setFetchedCanManage] = useState(false);
  // Bumped to restart the poll loop (refresh, cancel).
  const [kick, setKick] = useState(0);
  const limitRef = useRef(limit);
  limitRef.current = limit;
  // The loop reads the current messages without restarting on a language change.
  const tRef = useRef(t);
  tRef.current = t;
  // In the server scope whoever sees the list may cancel (the backend gate
  // is the same); in the storage scope the catalog's can_manage decides.
  const canManage = canManageProp ?? (scope === 'server' ? true : fetchedCanManage);

  const listJobs = useCallback(
    (id: string, opts: { active?: boolean; limit?: number }) => {
      const list = scope === 'server' ? api.listServerStorageJobs : api.listStorageJobs;
      if (!list) return Promise.reject(new Error(`no job list for scope ${scope}`));
      return list(id, opts);
    },
    [api, scope],
  );

  const getCatalog = api.getStorageCatalog;
  useEffect(() => {
    if (canManageProp !== undefined || scope === 'server' || !getCatalog) return;
    let live = true;
    getCatalog(serverId)
      .then((c) => live && setFetchedCanManage(c.can_manage))
      .catch(() => undefined);
    return () => {
      live = false;
    };
  }, [canManageProp, scope, getCatalog, serverId]);

  const loadHistory = useCallback(
    async (n: number) => {
      const rows = await listJobs(serverId, { limit: n });
      setHistory(rows.filter((j) => j.state !== 'queued' && j.state !== 'running'));
      setMore(rows.length >= n);
    },
    [listJobs, serverId],
  );

  // The poll loop: one fetch, then another second only while a job is active.
  // A failed fetch shows its error inline and is retried with a growing wait.
  useEffect(() => {
    const ctl = new AbortController();
    const wait = sleep ?? abortableSleep;
    void pollStorageJobs({
      listJobs,
      loadHistory,
      serverId,
      signal: ctl.signal,
      wait,
      limitRef,
      setActive,
      setError,
      getT: () => tRef.current,
    });
    return () => ctl.abort();
  }, [listJobs, serverId, sleep, kick, loadHistory]);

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
    // One cancel per job at a time: a double click sends one request.
    if (cancellingRef.current.has(id)) return;
    cancellingRef.current.add(id);
    setCancelling((prev) => [...prev, id]);
    setCancelError('');
    try {
      await api.cancelStorageJob(id);
    } catch (err) {
      setCancelError(formatPortalError(err, t));
    } finally {
      cancellingRef.current.delete(id);
      setCancelling((prev) => prev.filter((x) => x !== id));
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
                      {targetSuffix(j)}
                    </Typography>
                    <Typography variant="caption">{label(STATE_LABEL, j.state, t)}</Typography>
                    {canManage && (
                      <Button
                        size="small"
                        color="warning"
                        disabled={cancelling.includes(j.id)}
                        onClick={() => void cancel(j.id)}
                      >
                        {t.storageJobsCancel}
                      </Button>
                    )}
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
                  {canManage && <ScriptLog job={j} t={t} />}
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
                <Fragment key={j.id}>
                  <TableRow>
                    <TableCell>{label(KIND_LABEL, j.kind, t)}</TableCell>
                    <TableCell>
                      {packageLabel(j)}
                      {targetSuffix(j)}
                    </TableCell>
                    <TableCell>{j.initiated_by_name || j.initiated_by}</TableCell>
                    <TableCell>{label(STATE_LABEL, j.state, t)}</TableCell>
                    <TableCell>{jobError(j)}</TableCell>
                    <TableCell>{formatDate(j.started_at ?? j.created_at, '')}</TableCell>
                    <TableCell>{formatDate(j.finished_at, '')}</TableCell>
                  </TableRow>
                  {canManage && j.script_log && (
                    <TableRow>
                      <TableCell colSpan={7}>
                        <ScriptLog job={j} t={t} />
                      </TableCell>
                    </TableRow>
                  )}
                </Fragment>
              ))}
            </TableBody>
          </Table>
        )}
        {more && <Button onClick={() => void loadMore()}>{t.storageJobsLoadMore}</Button>}
      </Panel>
    </>
  );
}
