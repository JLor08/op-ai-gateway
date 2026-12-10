// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The prefill runs of one profile: per run its state, resolver, failure code,
// the count of failed entries and each entry's outcome, and the fills that
// spread the artifacts to the other servers serving a source, with their
// progress. "Run prefill" starts a run (also while one is active: the gateway
// refuses a live one with mirror.prefill_running but lets a stalled one be
// superseded). While a run is active the list reloads.
// Used by the Mirror area (admins) and by a storage server's mirror view
// (storage managers, latest run only).

import { useCallback, useEffect, useState } from 'react';
import {
  Alert,
  Box,
  Button,
  Stack,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableRow,
  Typography,
} from '@mui/material';
import PlayArrowIcon from '@mui/icons-material/PlayArrow';
import type { MirrorPrefillEntry, MirrorPrefillResult, MirrorPrefillRun } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { formatDate, formatPortalError } from './shared/format';
import { abortableSleep, type AbortableSleep } from './shared/abortableSleep';
import { StatusChip } from './shared/StatusChip';
import {
  ACTIVE_RUN_STATES,
  mirrorCodeLabel,
  mirrorStateLabel,
  mirrorStateStatus,
} from './mirror/mirrorStates';

export type MirrorPrefillApi = Pick<PortalApi, 'listMirrorPrefillRuns' | 'startMirrorPrefill'>;

// While a run is active the runs reload this often.
export const PREFILL_POLL_MS = 3000;

// A result names its entry by the type and spec stored with it (the run's
// list), never by a lookup into the profile's current list, which may have
// changed since the run started.
function resultEntry(r: MirrorPrefillResult): string {
  return r.spec ? `${r.type}: ${r.spec}` : `#${r.position + 1}`;
}

function triggerLabel(kind: string, t: Translation): string {
  switch (kind) {
    case 'list_changed':
      return t.mirrorPrefillTriggerListChanged;
    case 'target_changed':
      return t.mirrorPrefillTriggerTargetChanged;
    case 'sources_changed':
      return t.mirrorPrefillTriggerSourcesChanged;
    default:
      return t.mirrorPrefillTriggerManual;
  }
}

function RunView({ run, t }: Readonly<{ run: MirrorPrefillRun; t: Translation }>) {
  const trigger = triggerLabel(run.trigger_kind, t);
  return (
    <Box data-testid={`mirror-prefill-run-${run.id}`} sx={{ mb: 2 }}>
      <Stack direction="row" spacing={1} sx={{ alignItems: 'center', flexWrap: 'wrap' }}>
        <StatusChip status={mirrorStateStatus(run.state)} label={mirrorStateLabel(run.state, t)} />
        <Typography variant="body2">
          {formatDate(run.created_at, '-')} · {trigger}
          {run.resolver_name ? ` · ${t.mirrorPrefillResolver(run.resolver_name)}` : ''}
        </Typography>
        {run.code && (
          <Typography variant="body2" color="error">
            {mirrorCodeLabel(run.code, t)}
          </Typography>
        )}
      </Stack>
      {run.failed_entries > 0 && (
        <Typography variant="body2" color="error" sx={{ mt: 0.5 }}>
          {t.mirrorPrefillFailedEntries(run.failed_entries)}
        </Typography>
      )}
      {run.results.length > 0 && (
        <Table size="small" aria-label={t.mirrorPrefillEntries}>
          <TableHead>
            <TableRow>
              <TableCell>{t.mirrorPrefillEntry}</TableCell>
              <TableCell>{t.mirrorColState}</TableCell>
              <TableCell>{t.mirrorColDetail}</TableCell>
            </TableRow>
          </TableHead>
          <TableBody>
            {run.results.map((r) => {
              return (
                <TableRow key={r.position}>
                  <TableCell>{resultEntry(r)}</TableCell>
                  <TableCell>
                    <StatusChip
                      status={mirrorStateStatus(r.state)}
                      label={mirrorStateLabel(r.state, t)}
                    />
                  </TableCell>
                  <TableCell>
                    {[mirrorCodeLabel(r.code, t), r.message].filter((x) => x !== '').join(' — ')}
                  </TableCell>
                </TableRow>
              );
            })}
          </TableBody>
        </Table>
      )}
      {run.fills.length > 0 && (
        <Table size="small" aria-label={t.mirrorPrefillFills}>
          <TableHead>
            <TableRow>
              <TableCell>{t.mirrorPrefillFillServer}</TableCell>
              <TableCell>{t.mirrorPrefillFillSource}</TableCell>
              <TableCell>{t.mirrorPrefillFillProgress}</TableCell>
              <TableCell>{t.mirrorColState}</TableCell>
            </TableRow>
          </TableHead>
          <TableBody>
            {run.fills.map((f, i) => (
              // A server the caller may not see comes with a blank id, so
              // the position keeps the keys apart.
              <TableRow key={`${i}|${f.server_id}|${f.source}`}>
                <TableCell>{f.name || f.server_id || t.mirrorServerHidden}</TableCell>
                <TableCell>{f.source}</TableCell>
                <TableCell>{t.mirrorPrefillFillCounts(f.done, f.paths, f.failed)}</TableCell>
                <TableCell>
                  <StatusChip
                    status={mirrorStateStatus(f.state)}
                    label={mirrorStateLabel(f.state, t)}
                  />
                  {f.code && (
                    <Typography variant="caption" color="error" sx={{ display: 'block' }}>
                      {mirrorCodeLabel(f.code, t)}
                    </Typography>
                  )}
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      )}
    </Box>
  );
}

export function MirrorPrefillPanel({
  t,
  api,
  profileId,
  profileName,
  entries,
  limit = 3,
  revision,
  pollSleep,
}: Readonly<{
  t: Translation;
  api: MirrorPrefillApi;
  profileId: string;
  profileName: string;
  // The profile's current list: it only decides whether a run can start;
  // past runs name their entries from their own results.
  entries: readonly MirrorPrefillEntry[];
  // How many of the newest runs show.
  limit?: number;
  // The profile's updated_at: an edit can supersede the active run and start
  // a new one, so a new revision reloads the runs.
  revision?: string;
  pollSleep?: AbortableSleep;
}>) {
  const [runs, setRuns] = useState<MirrorPrefillRun[] | null>(null);
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);

  const load = useCallback(async () => {
    try {
      setRuns(await api.listMirrorPrefillRuns(profileId));
      setError('');
    } catch (err) {
      setError(formatPortalError(err, t));
    }
  }, [api, profileId, t]);

  useEffect(() => {
    void load();
  }, [load, revision]);

  // Newest first, whatever order the gateway lists them in.
  const sorted = [...(runs ?? [])].sort(
    (a, b) => Date.parse(b.created_at) - Date.parse(a.created_at),
  );
  const active = sorted.some((r) => ACTIVE_RUN_STATES.includes(r.state));
  useEffect(() => {
    if (!active) return;
    const ctl = new AbortController();
    const wait = pollSleep ?? abortableSleep;
    void (async () => {
      for (;;) {
        try {
          await wait(PREFILL_POLL_MS, ctl.signal);
        } catch {
          return;
        }
        if (ctl.signal.aborted) return;
        await load();
      }
    })();
    return () => ctl.abort();
  }, [active, pollSleep, load]);

  const start = async () => {
    setBusy(true);
    try {
      await api.startMirrorPrefill(profileId);
      setError('');
      await load();
    } catch (err) {
      setError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Box
      component="section"
      aria-label={t.mirrorPrefillPanelTitle(profileName)}
      sx={{ mt: 2, p: 2, border: 1, borderColor: 'divider', borderRadius: 1 }}
    >
      <Stack
        direction="row"
        spacing={1}
        sx={{ alignItems: 'center', justifyContent: 'space-between', mb: 1 }}
      >
        <Typography variant="subtitle1">{t.mirrorPrefillPanelTitle(profileName)}</Typography>
        <Button
          size="small"
          variant="outlined"
          startIcon={<PlayArrowIcon />}
          onClick={() => void start()}
          disabled={busy || entries.length === 0}
        >
          {t.mirrorPrefillRun}
        </Button>
      </Stack>
      {entries.length === 0 && (
        <Typography variant="body2" color="text.secondary">
          {t.mirrorPrefillNoEntries}
        </Typography>
      )}
      {error && (
        <Alert severity="error" sx={{ mb: 1 }}>
          {error}
        </Alert>
      )}
      {runs !== null && sorted.length === 0 && entries.length > 0 && (
        <Typography variant="body2" color="text.secondary">
          {t.mirrorPrefillNoRuns}
        </Typography>
      )}
      {sorted.slice(0, limit).map((run) => (
        <RunView key={run.id} run={run} t={t} />
      ))}
    </Box>
  );
}
