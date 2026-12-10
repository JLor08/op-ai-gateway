// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// A storage server's mirror: the sources it serves (priority, credential env
// name), the internet switch (effective = portal AND the agent's local
// switch), retention and its limit, and the store's use per source. Viewers
// see this read-only; storage managers also delete a source's cache (or a
// prefix of it) and start the prefill runs of the profiles that include a
// source this server serves; admins (system scope) edit the settings and the
// served sources.

import { useCallback, useEffect, useState } from 'react';
import {
  Alert,
  Box,
  Button,
  Checkbox,
  FormControlLabel,
  Stack,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableRow,
  Typography,
} from '@mui/material';
import EditIcon from '@mui/icons-material/Edit';
import DeleteSweepIcon from '@mui/icons-material/DeleteSweep';
import CloseIcon from '@mui/icons-material/Close';
import type {
  MirrorCacheDelete,
  MirrorProfile,
  MirrorSource,
  PortalServer,
  StorageMirror,
  StorageMirrorRequest,
} from '../api';
import type { PortalApi, Translation } from './shared/types';
import { formatPortalError } from './shared/format';
import { formatBytes } from './shared/formatBytes';
import { Panel } from './shared/Panel';
import { Field } from './shared/Field';
import { SelectField } from './shared/SelectField';
import { ConfirmDialog } from './shared/ConfirmDialog';
import { IconAction } from './shared/IconAction';
import { StatusChip } from './shared/StatusChip';
import { MirrorPrefillPanel, type MirrorPrefillApi } from './MirrorPrefillPanel';
import { mirrorStateLabel } from './mirror/mirrorStates';
import { MirrorCacheBrowser, type MirrorCacheApi } from './mirror/MirrorCacheBrowser';

export type StorageMirrorApi = Pick<
  PortalApi,
  | 'getStorageMirror'
  | 'putStorageMirror'
  | 'deleteStorageMirrorCache'
  | 'listMirrorSources'
  | 'listMirrorProfiles'
> &
  MirrorCacheApi &
  MirrorPrefillApi;

const GIB = 1024 ** 3;

type EditSource = { sourceId: string; name: string; priority: string; credentialEnv: string };
type Edit = {
  internet: boolean;
  retention: string;
  maxGiB: string;
  // The stored byte limit, sent back as is unless the GiB field was edited
  // (the GiB text rounds to 3 decimals).
  maxBytes: number;
  maxEdited: boolean;
  sources: EditSource[];
};

type UsageRow = {
  source: string;
  served?: { type: string; priority: number; credential_env: string };
  entries: number;
  bytes: number;
  prefillBytes: number;
};

// The served sources with their usage, then the usage of sources the server
// no longer serves (their caches stay deletable).
function usageRows(m: StorageMirror): UsageRow[] {
  const usage = m.agent.usage ?? [];
  const rows: UsageRow[] = m.sources.map((s) => {
    const u = usage.find((x) => x.source === s.name);
    return {
      source: s.name,
      served: { type: s.type, priority: s.priority, credential_env: s.credential_env },
      entries: u?.entries ?? 0,
      bytes: u?.bytes ?? 0,
      prefillBytes: u?.prefill_bytes ?? 0,
    };
  });
  for (const u of usage) {
    if (!m.sources.some((s) => s.name === u.source)) {
      rows.push({
        source: u.source,
        entries: u.entries,
        bytes: u.bytes,
        prefillBytes: u.prefill_bytes,
      });
    }
  }
  return rows;
}

// The effective store cap: the smaller of the portal's and the local cap,
// ignoring zeros (0 = none), the agent's own rule.
export function effectiveCap(m: StorageMirror): number {
  const caps = [m.max_bytes, m.agent.local_max_bytes].filter((c) => c > 0);
  return caps.length === 0 ? 0 : Math.min(...caps);
}

// Whether a keep store is full: the agent refused a file for lack of space,
// or its total (each blob once, agent.used_bytes) reached the cap. Under lru
// the agent evicts instead.
export function keepStoreFull(m: StorageMirror): boolean {
  if (m.retention === 'lru') return false;
  const cap = effectiveCap(m);
  return m.agent.space_exhausted || (cap > 0 && m.agent.used_bytes >= cap);
}

function editOf(m: StorageMirror): Edit {
  return {
    internet: m.internet,
    retention: m.retention || 'keep',
    maxGiB: m.max_bytes > 0 ? String(Number((m.max_bytes / GIB).toFixed(3))) : '0',
    maxBytes: m.max_bytes,
    maxEdited: false,
    sources: m.sources.map((s) => ({
      sourceId: s.source_id,
      name: s.name,
      priority: String(s.priority),
      credentialEnv: s.credential_env,
    })),
  };
}

// requestOf is the PUT body of an edit: the cap is the edited GiB figure, or
// the stored bytes while it was not touched.
function requestOf(edit: Edit): StorageMirrorRequest {
  return {
    internet: edit.internet,
    retention: edit.retention,
    max_bytes: edit.maxEdited
      ? Math.max(0, Math.round((Number(edit.maxGiB) || 0) * GIB))
      : edit.maxBytes,
    sources: edit.sources.map((s) => ({
      source_id: s.sourceId,
      priority: Number.parseInt(s.priority, 10) || 0,
      credential_env: s.credentialEnv.trim(),
    })),
  };
}

// useMirrorList loads a list while enabled; a failure empties it and shows
// the load error.
function useMirrorList<T>(
  enabled: boolean,
  fetchList: () => Promise<T[]>,
  setList: (list: T[]) => void,
  setListError: (message: string) => void,
  t: Translation,
) {
  useEffect(() => {
    if (!enabled) return;
    let live = true;
    fetchList()
      .then((list) => live && setList(list))
      .catch((err) => {
        if (!live) return;
        setList([]);
        setListError(t.mirrorListLoadFailed(formatPortalError(err, t)));
      });
    return () => {
      live = false;
    };
  }, [enabled, fetchList, setList, setListError, t]);
}

type Setter<T> = (value: T) => void;

function MirrorStatusAlerts({
  t,
  mirror,
  error,
  listError,
}: Readonly<{ t: Translation; mirror: StorageMirror; error: string; listError: string }>) {
  const agent = mirror.agent;
  return (
    <>
      {error && <Alert severity="error">{error}</Alert>}
      {listError && <Alert severity="error">{listError}</Alert>}
      {!agent.declared && <Alert severity="info">{t.mirrorStorageNotDeclared}</Alert>}
      {agent.declared && !agent.listening && (
        <Alert severity="warning">{t.mirrorStorageNotListening}</Alert>
      )}
      {agent.reported && keepStoreFull(mirror) && (
        <Alert severity="warning" data-testid="storage-mirror-full">
          {t.mirrorStorageFull}
        </Alert>
      )}
    </>
  );
}

function MirrorEditor({
  t,
  edit,
  setEdit,
  editError,
  allSources,
  busy,
  onSave,
}: Readonly<{
  t: Translation;
  edit: Edit;
  setEdit: Setter<Edit | null>;
  editError: string;
  allSources: MirrorSource[];
  busy: boolean;
  onSave: () => void;
}>) {
  const editRow = (i: number, patch: Partial<EditSource>) => {
    setEdit({ ...edit, sources: edit.sources.map((s, k) => (k === i ? { ...s, ...patch } : s)) });
  };
  const unserved = allSources.filter((s) => !edit.sources.some((e) => e.sourceId === s.id));
  return (
    <Stack spacing={2} data-testid="storage-mirror-editor">
      {editError && <Alert severity="error">{editError}</Alert>}
      <FormControlLabel
        control={
          <Checkbox
            checked={edit.internet}
            onChange={(e) => setEdit({ ...edit, internet: e.target.checked })}
          />
        }
        label={t.mirrorStorageInternet}
      />
      <Stack direction="row" spacing={2}>
        <SelectField
          id="storage-mirror-retention"
          label={t.mirrorStorageRetention}
          value={edit.retention}
          onChange={(e) => setEdit({ ...edit, retention: e.target.value })}
          sx={{ minWidth: 200 }}
        >
          <option value="keep">{t.mirrorRetentionKeep}</option>
          <option value="lru">{t.mirrorRetentionLru}</option>
        </SelectField>
        <Field
          id="storage-mirror-max"
          label={t.mirrorStorageLimitGiB}
          type="number"
          value={edit.maxGiB}
          onChange={(e) => setEdit({ ...edit, maxGiB: e.target.value, maxEdited: true })}
        />
      </Stack>
      <Typography variant="subtitle2">{t.mirrorStorageServedSources}</Typography>
      {edit.sources.map((s, i) => (
        <Stack key={s.sourceId} direction="row" spacing={1} sx={{ alignItems: 'center' }}>
          <Typography sx={{ minWidth: 160 }}>{s.name}</Typography>
          <Field
            id={`storage-mirror-priority-${s.sourceId}`}
            label={t.mirrorColPriority}
            type="number"
            value={s.priority}
            onChange={(e) => editRow(i, { priority: e.target.value })}
          />
          <Field
            id={`storage-mirror-credential-${s.sourceId}`}
            label={t.mirrorColCredentialEnv}
            placeholder="OP_MIRROR_CRED_…"
            value={s.credentialEnv}
            onChange={(e) => editRow(i, { credentialEnv: e.target.value })}
          />
          <IconAction
            label={t.mirrorRemove(s.name)}
            icon={<CloseIcon fontSize="small" />}
            onClick={() => setEdit({ ...edit, sources: edit.sources.filter((_, k) => k !== i) })}
          />
        </Stack>
      ))}
      {unserved.length > 0 && (
        <SelectField
          id="storage-mirror-add-source"
          label={t.mirrorStorageAddSource}
          value=""
          onChange={(e) => {
            const src = allSources.find((x) => x.id === e.target.value);
            if (src) {
              setEdit({
                ...edit,
                sources: [
                  ...edit.sources,
                  { sourceId: src.id, name: src.name, priority: '0', credentialEnv: '' },
                ],
              });
            }
          }}
        >
          {unserved.map((s) => (
            <option key={s.id} value={s.id}>
              {`${s.name} (${s.type})`}
            </option>
          ))}
        </SelectField>
      )}
      <Stack direction="row" spacing={1}>
        <Button variant="contained" onClick={() => onSave()} disabled={busy}>
          {t.mirrorSave}
        </Button>
        <Button color="secondary" onClick={() => setEdit(null)}>
          {t.cancel}
        </Button>
      </Stack>
    </Stack>
  );
}

function MirrorSettings({ t, mirror }: Readonly<{ t: Translation; mirror: StorageMirror }>) {
  const agent = mirror.agent;
  const localOff = agent.reported && !agent.local_internet;
  const used = agent.used_bytes;
  const cap = effectiveCap(mirror);
  return (
    <Stack spacing={1} data-testid="storage-mirror-settings">
      <Stack direction="row" spacing={1} sx={{ alignItems: 'center', flexWrap: 'wrap' }}>
        <Typography variant="body2">{t.mirrorStorageInternet}:</Typography>
        <StatusChip
          status={mirror.effective_internet ? 'active' : 'standby'}
          label={mirror.effective_internet ? t.mirrorOn : t.mirrorOff}
        />
        {mirror.internet && !mirror.effective_internet && !localOff && (
          <Typography variant="body2" color="text.secondary">
            {t.mirrorStoragePortalOn}
          </Typography>
        )}
        {localOff && <StatusChip status="watch" label={t.mirrorStorageLocalSwitchOff} />}
      </Stack>
      <Typography variant="body2">
        {t.mirrorStorageRetention}:{' '}
        {mirror.retention === 'lru' ? t.mirrorRetentionLru : t.mirrorRetentionKeep}
        {' · '}
        {mirror.max_bytes > 0 ? formatBytes(mirror.max_bytes) : t.mirrorNoLimit}
        {agent.local_max_bytes > 0 &&
          ` · ${t.mirrorStorageLocalLimit(formatBytes(agent.local_max_bytes))}`}
      </Typography>
      {agent.reported && (
        <Typography variant="body2" data-testid="storage-mirror-used">
          {cap > 0
            ? t.mirrorStorageUsedOf(formatBytes(used), formatBytes(cap))
            : t.mirrorStorageUsed(formatBytes(used))}
        </Typography>
      )}
    </Stack>
  );
}

function MirrorSourcesTable({
  t,
  rows,
  canManage,
  onDelete,
}: Readonly<{
  t: Translation;
  rows: UsageRow[];
  canManage: boolean;
  onDelete: (source: string) => void;
}>) {
  if (rows.length === 0) {
    return <Typography color="text.secondary">{t.mirrorStorageNoSources}</Typography>;
  }
  return (
    <Table size="small" aria-label={t.mirrorStorageServedSources}>
      <TableHead>
        <TableRow>
          <TableCell>{t.mirrorColName}</TableCell>
          <TableCell>{t.mirrorColType}</TableCell>
          <TableCell>{t.mirrorColPriority}</TableCell>
          <TableCell>{t.mirrorColCredentialEnv}</TableCell>
          <TableCell>{t.mirrorColEntries}</TableCell>
          <TableCell>{t.mirrorColBytes}</TableCell>
          <TableCell>{t.mirrorColPrefillBytes}</TableCell>
          {canManage && <TableCell align="right">{t.tableActions}</TableCell>}
        </TableRow>
      </TableHead>
      <TableBody>
        {rows.map((r) => (
          <TableRow key={r.source}>
            <TableCell>
              {r.source}
              {!r.served && (
                <Typography variant="caption" color="text.secondary" sx={{ display: 'block' }}>
                  {t.mirrorStorageNotServed}
                </Typography>
              )}
            </TableCell>
            <TableCell>{r.served?.type ?? '-'}</TableCell>
            <TableCell>{r.served ? r.served.priority : '-'}</TableCell>
            <TableCell>{r.served?.credential_env || '-'}</TableCell>
            <TableCell>{r.entries}</TableCell>
            <TableCell>{formatBytes(r.bytes)}</TableCell>
            <TableCell>{formatBytes(r.prefillBytes)}</TableCell>
            {canManage && (
              <TableCell align="right">
                <IconAction
                  label={t.mirrorCacheDelete(r.source)}
                  icon={<DeleteSweepIcon fontSize="small" />}
                  onClick={() => onDelete(r.source)}
                />
              </TableCell>
            )}
          </TableRow>
        ))}
      </TableBody>
    </Table>
  );
}

function MirrorPendingPanel({
  t,
  title,
  error,
}: Readonly<{ t: Translation; title: string; error: string }>) {
  return (
    <Panel titleId="storage-mirror-heading" title={title}>
      {error ? <Alert severity="error">{error}</Alert> : <Typography>{t.mirrorLoading}</Typography>}
    </Panel>
  );
}

function MirrorLastDelete({
  t,
  lastDelete,
}: Readonly<{ t: Translation; lastDelete: MirrorCacheDelete | null }>) {
  if (!lastDelete) return null;
  const state = mirrorStateLabel(lastDelete.state, t);
  return (
    <Alert severity="info" data-testid="storage-mirror-last-delete">
      {lastDelete.exact
        ? t.mirrorCacheDeleteEntryStatus(lastDelete.prefix, lastDelete.source, state)
        : t.mirrorCacheDeleteStatus(lastDelete.source, lastDelete.prefix, state)}
    </Alert>
  );
}

function MirrorPrefillPanels({
  t,
  api,
  profiles,
}: Readonly<{ t: Translation; api: StorageMirrorApi; profiles: MirrorProfile[] }>) {
  return (
    <>
      {profiles.map((p) => (
        <MirrorPrefillPanel
          key={`prefill-${p.id}`}
          t={t}
          api={api}
          profileId={p.id}
          profileName={p.name}
          entries={p.prefill}
          revision={p.updated_at}
          limit={1}
        />
      ))}
    </>
  );
}

export function StorageMirrorSection({
  t,
  api,
  server,
  isSystemAdmin,
}: Readonly<{
  t: Translation;
  api: StorageMirrorApi;
  server: Pick<PortalServer, 'id' | 'name'>;
  isSystemAdmin: boolean;
}>) {
  const [mirror, setMirror] = useState<StorageMirror | null>(null);
  const [error, setError] = useState('');
  const [edit, setEdit] = useState<Edit | null>(null);
  const [editError, setEditError] = useState('');
  const [busy, setBusy] = useState(false);
  const [allSources, setAllSources] = useState<MirrorSource[]>([]);
  const [profiles, setProfiles] = useState<MirrorProfile[]>([]);
  const [listError, setListError] = useState('');
  const [deleting, setDeleting] = useState<string | null>(null);
  const [prefix, setPrefix] = useState('');
  const [lastDelete, setLastDelete] = useState<MirrorCacheDelete | null>(null);

  const load = useCallback(async () => {
    try {
      setMirror(await api.getStorageMirror(server.id));
      setError('');
    } catch (err) {
      setError(formatPortalError(err, t));
    }
  }, [api, server.id, t]);

  useEffect(() => {
    void load();
  }, [load]);

  const canManage = mirror?.can_manage ?? false;
  const fetchProfiles = useCallback(() => api.listMirrorProfiles(), [api]);
  const fetchSources = useCallback(() => api.listMirrorSources(), [api]);
  // Storage managers read the profiles (to start their prefill runs); the
  // admin's editor also needs every source.
  useMirrorList(canManage, fetchProfiles, setProfiles, setListError, t);
  useMirrorList(isSystemAdmin, fetchSources, setAllSources, setListError, t);

  const save = async () => {
    if (!edit) return;
    const body = requestOf(edit);
    setBusy(true);
    try {
      setMirror(await api.putStorageMirror(server.id, body));
      setEdit(null);
    } catch (err) {
      setEditError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  };

  const confirmDelete = async () => {
    const source = deleting;
    setDeleting(null);
    if (source === null) return;
    try {
      setLastDelete(await api.deleteStorageMirrorCache(server.id, source, prefix.trim()));
      setError('');
    } catch (err) {
      setError(formatPortalError(err, t));
    }
    setPrefix('');
  };

  if (!mirror) {
    return <MirrorPendingPanel t={t} title={t.mirrorStorageTitle(server.name)} error={error} />;
  }

  const servedIds = new Set(mirror.sources.map((s) => s.source_id));
  const prefillProfiles = profiles.filter((p) => p.sources.some((s) => servedIds.has(s.source_id)));
  const rows = usageRows(mirror);

  return (
    <Panel
      titleId="storage-mirror-heading"
      title={t.mirrorStorageTitle(server.name)}
      actions={
        isSystemAdmin && !edit ? (
          <Button
            variant="outlined"
            startIcon={<EditIcon />}
            onClick={() => {
              setEditError('');
              setEdit(editOf(mirror));
            }}
          >
            {t.mirrorStorageEdit}
          </Button>
        ) : undefined
      }
    >
      <Stack spacing={2}>
        <MirrorStatusAlerts t={t} mirror={mirror} error={error} listError={listError} />
        {edit ? (
          <MirrorEditor
            t={t}
            edit={edit}
            setEdit={setEdit}
            editError={editError}
            allSources={allSources}
            busy={busy}
            onSave={() => void save()}
          />
        ) : (
          <MirrorSettings t={t} mirror={mirror} />
        )}

        <MirrorLastDelete t={t} lastDelete={lastDelete} />
        <MirrorSourcesTable
          t={t}
          rows={rows}
          canManage={canManage}
          onDelete={(source) => {
            setPrefix('');
            setDeleting(source);
          }}
        />
        <MirrorCacheBrowser
          t={t}
          api={api}
          serverId={server.id}
          sources={rows.map((r) => r.source)}
          canManage={canManage}
          onDeleted={setLastDelete}
        />
        {canManage && <MirrorPrefillPanels t={t} api={api} profiles={prefillProfiles} />}
      </Stack>

      <ConfirmDialog
        open={deleting !== null}
        title={deleting ? t.mirrorCacheDelete(deleting) : ''}
        body={t.mirrorCacheDeleteBody}
        extra={
          <Box sx={{ pt: 2 }}>
            <Field
              id="storage-mirror-delete-prefix"
              label={t.mirrorCacheDeletePrefix}
              value={prefix}
              onChange={(e) => setPrefix(e.target.value)}
              helperText={t.mirrorCacheDeletePrefixHelp}
              fullWidth
            />
          </Box>
        }
        confirmLabel={t.mirrorDelete}
        cancelLabel={t.cancel}
        onConfirm={() => void confirmDelete()}
        onCancel={() => setDeleting(null)}
      />
    </Panel>
  );
}
