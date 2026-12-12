// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The Mirror area's profiles: a table of every profile (its sources in order
// with the primary index marked, its target, prefill list and the servers it
// is assigned to), add / edit / delete dialogs, and a prefill panel per
// profile. The form orders the sources with up/down buttons, picks the
// primary index per primary-capable type (single-select), renders the target
// fields from the descriptors of the source types it holds and edits the
// prefill list.

import { useState } from 'react';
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
  Stack,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableRow,
  Typography,
} from '@mui/material';
import AddIcon from '@mui/icons-material/Add';
import EditIcon from '@mui/icons-material/Edit';
import DeleteIcon from '@mui/icons-material/Delete';
import ArrowUpwardIcon from '@mui/icons-material/ArrowUpward';
import ArrowDownwardIcon from '@mui/icons-material/ArrowDownward';
import CloseIcon from '@mui/icons-material/Close';
import type {
  MirrorPrefillEntry,
  MirrorProfile,
  MirrorProfileRequest,
  MirrorSource,
  MirrorType,
} from '../api';
import type { PortalApi, Translation } from './shared/types';
import { formatPortalError } from './shared/format';
import { Panel } from './shared/Panel';
import { Field } from './shared/Field';
import { SelectField } from './shared/SelectField';
import { ConfirmDialog } from './shared/ConfirmDialog';
import { IconAction } from './shared/IconAction';
import {
  DescriptorForm,
  descriptorDefaults,
  descriptorValues,
  mergeDescriptorFields,
} from './mirror/DescriptorForm';
import { PrefillSpecFields, primaryTypes } from './mirror/PrefillSpecFields';
import { MirrorPrefillPanel, type MirrorPrefillApi } from './MirrorPrefillPanel';

export type MirrorProfilesApi = Pick<
  PortalApi,
  'createMirrorProfile' | 'updateMirrorProfile' | 'deleteMirrorProfile'
> &
  MirrorPrefillApi;

type DraftSource = {
  sourceId: string;
  name: string;
  type: string;
  primary: boolean;
  portOffset?: number;
};
// A prefill row as the draft holds it: the entry plus a client-side row id,
// so a row keeps its identity (and its input state) when one before it is
// removed. The id never leaves the draft (submit sends type and spec only).
type DraftPrefill = MirrorPrefillEntry & { rowId: number };
let nextPrefillRowId = 0;
const newPrefillRow = (e: MirrorPrefillEntry): DraftPrefill => ({
  ...e,
  rowId: nextPrefillRowId++,
});

type Draft = {
  id: string; // '' for a new profile
  name: string;
  sources: DraftSource[];
  target: Record<string, string>;
  prefill: DraftPrefill[];
};

function targetSummary(target: Record<string, string>): string {
  const parts: string[] = [];
  for (const [k, v] of Object.entries(target)) parts.push(`${k}=${v}`);
  return parts.join(', ');
}

export function MirrorProfilesSection({
  t,
  api,
  types,
  sources,
  profiles,
  onChanged,
}: Readonly<{
  t: Translation;
  api: MirrorProfilesApi;
  types: readonly MirrorType[];
  sources: readonly MirrorSource[];
  profiles: readonly MirrorProfile[];
  onChanged: () => void | Promise<void>;
}>) {
  const [draft, setDraft] = useState<Draft | null>(null);
  const [dialogError, setDialogError] = useState('');
  const [busy, setBusy] = useState(false);
  const [deleting, setDeleting] = useState<MirrorProfile | null>(null);
  const [error, setError] = useState('');

  // The target fields of the types the draft's sources have.
  const targetFieldsOf = (list: readonly DraftSource[]) => {
    const seen: string[] = [];
    for (const s of list) if (!seen.includes(s.type)) seen.push(s.type);
    return mergeDescriptorFields(
      seen.map((ty) => types.find((d) => d.type === ty)?.target_fields ?? []),
    );
  };
  const targetFields = draft ? targetFieldsOf(draft.sources) : [];
  // The types whose profile sources carry a primary flag (from the
  // descriptors): a profile with sources of such a type names exactly one.
  const primaryOf = primaryTypes(types);

  const open = (d: Draft) => {
    setDialogError('');
    setDraft(d);
  };
  const openNew = () => open({ id: '', name: '', sources: [], target: {}, prefill: [] });
  const openEdit = (p: MirrorProfile) => {
    const list = p.sources.map((s) => ({
      sourceId: s.source_id,
      name: s.name,
      type: s.type,
      primary: s.primary,
      portOffset: s.port_offset,
    }));
    open({
      id: p.id,
      name: p.name,
      sources: list,
      target: descriptorDefaults(targetFieldsOf(list), p.target),
      prefill: p.prefill.map(newPrefillRow),
    });
  };

  const setSources = (d: Draft, list: DraftSource[]) => {
    // Fields new to the draft start at their defaults; values already set stay.
    setDraft({ ...d, sources: list, target: descriptorDefaults(targetFieldsOf(list), d.target) });
  };
  const addSource = (d: Draft, id: string) => {
    const src = sources.find((s) => s.id === id);
    if (!src) return;
    // The first source of a primary type becomes the primary.
    const primary =
      primaryOf.includes(src.type) && !d.sources.some((s) => s.type === src.type && s.primary);
    setSources(d, [...d.sources, { sourceId: src.id, name: src.name, type: src.type, primary }]);
  };
  const move = (d: Draft, i: number, delta: number) => {
    const j = i + delta;
    if (j < 0 || j >= d.sources.length) return;
    const list = [...d.sources];
    [list[i], list[j]] = [list[j], list[i]];
    setDraft({ ...d, sources: list });
  };
  const remove = (d: Draft, i: number) =>
    setSources(
      d,
      d.sources.filter((_, k) => k !== i),
    );
  const setPrimary = (d: Draft, i: number) => {
    const type = d.sources[i].type;
    setDraft({
      ...d,
      sources: d.sources.map((s, k) => (s.type === type ? { ...s, primary: k === i } : s)),
    });
  };
  const setEntry = (d: Draft, i: number, e: DraftPrefill) =>
    setDraft({ ...d, prefill: d.prefill.map((x, k) => (k === i ? e : x)) });

  const submit = async () => {
    if (!draft) return;
    const body: MirrorProfileRequest = {
      name: draft.name.trim(),
      target: descriptorValues(targetFields, draft.target),
      sources: draft.sources.map((s) => ({
        source_id: s.sourceId,
        primary: primaryOf.includes(s.type) && s.primary,
      })),
      prefill: draft.prefill
        .map((e) => ({ type: e.type, spec: e.spec.trim() }))
        .filter((e) => e.spec !== ''),
    };
    setBusy(true);
    try {
      if (draft.id) await api.updateMirrorProfile(draft.id, body);
      else await api.createMirrorProfile(body);
      setDraft(null);
      await onChanged();
    } catch (err) {
      setDialogError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  };

  const confirmDelete = async () => {
    const p = deleting;
    setDeleting(null);
    if (!p) return;
    try {
      await api.deleteMirrorProfile(p.id);
      setError('');
      await onChanged();
    } catch (err) {
      setError(formatPortalError(err, t));
    }
  };

  const draftTypes: string[] = [];
  if (draft)
    for (const s of draft.sources) if (!draftTypes.includes(s.type)) draftTypes.push(s.type);
  const unused = draft
    ? sources.filter((s) => !draft.sources.some((d) => d.sourceId === s.id))
    : [];

  return (
    <Panel
      titleId="mirror-profiles-heading"
      title={t.mirrorProfilesTitle}
      subtitle={t.mirrorProfilesIntro}
      actions={
        <Button
          variant="contained"
          startIcon={<AddIcon />}
          onClick={openNew}
          disabled={sources.length === 0}
        >
          {t.mirrorProfileAdd}
        </Button>
      }
    >
      {error && (
        <Alert severity="error" sx={{ mb: 2 }}>
          {error}
        </Alert>
      )}
      {profiles.length === 0 ? (
        <Box sx={{ color: 'text.secondary', py: 1 }}>{t.mirrorProfilesEmpty}</Box>
      ) : (
        <Table size="small">
          <TableHead>
            <TableRow>
              <TableCell>{t.mirrorColName}</TableCell>
              <TableCell>{t.mirrorColSources}</TableCell>
              <TableCell>{t.mirrorColTarget}</TableCell>
              <TableCell>{t.mirrorColPrefill}</TableCell>
              <TableCell>{t.mirrorColAssigned}</TableCell>
              <TableCell align="right">{t.tableActions}</TableCell>
            </TableRow>
          </TableHead>
          <TableBody>
            {profiles.map((p) => (
              <TableRow key={p.id}>
                <TableCell>{p.name}</TableCell>
                <TableCell>
                  {p.sources
                    .map((s) => (s.primary ? `${s.name} (${t.mirrorPrimary})` : s.name))
                    .join(' → ')}
                </TableCell>
                <TableCell>{targetSummary(p.target) || '-'}</TableCell>
                <TableCell>{p.prefill.length}</TableCell>
                <TableCell>
                  {p.assigned_servers.length === 0
                    ? '-'
                    : p.assigned_servers.map((s) => s.name).join(', ')}
                </TableCell>
                <TableCell align="right">
                  <IconAction
                    label={t.mirrorEdit}
                    icon={<EditIcon fontSize="small" />}
                    onClick={() => openEdit(p)}
                  />
                  <IconAction
                    label={t.mirrorDelete}
                    icon={<DeleteIcon fontSize="small" />}
                    onClick={() => setDeleting(p)}
                  />
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      )}
      {profiles.map((p) => (
        <MirrorPrefillPanel
          key={`prefill-${p.id}`}
          t={t}
          api={api}
          profileId={p.id}
          profileName={p.name}
          entries={p.prefill}
          revision={p.updated_at}
        />
      ))}

      <Dialog open={draft !== null} onClose={() => setDraft(null)} fullWidth maxWidth="md">
        <DialogTitle>{draft?.id ? t.mirrorProfileEditTitle : t.mirrorProfileAddTitle}</DialogTitle>
        {draft && (
          <DialogContent>
            <Stack spacing={2} sx={{ pt: 1 }}>
              {dialogError && <Alert severity="error">{dialogError}</Alert>}
              <Field
                id="mirror-profile-name"
                label={t.mirrorColName}
                required
                value={draft.name}
                onChange={(e) => setDraft({ ...draft, name: e.target.value })}
              />
              <Typography variant="subtitle2">{t.mirrorColSources}</Typography>
              <Box component="ol" aria-label={t.mirrorColSources} sx={{ m: 0, pl: 3 }}>
                {draft.sources.map((s, i) => (
                  <Box
                    component="li"
                    key={s.sourceId}
                    data-testid={`mirror-profile-source-${s.name}`}
                    sx={{ display: 'flex', alignItems: 'center', gap: 1 }}
                  >
                    <Typography sx={{ flexGrow: 1 }}>
                      {s.name} ({s.type})
                      {s.portOffset !== undefined && ` ${t.mirrorProfilePortOffset(s.portOffset)}`}
                    </Typography>
                    {primaryOf.includes(s.type) && (
                      <FormControlLabel
                        control={
                          <Checkbox
                            checked={s.primary}
                            onChange={() => setPrimary(draft, i)}
                            slotProps={{
                              input: { 'aria-label': t.mirrorPrimaryFor(s.name) },
                            }}
                          />
                        }
                        label={t.mirrorPrimary}
                      />
                    )}
                    <IconAction
                      label={t.mirrorMoveUp(s.name)}
                      icon={<ArrowUpwardIcon fontSize="small" />}
                      onClick={() => move(draft, i, -1)}
                      disabled={i === 0}
                    />
                    <IconAction
                      label={t.mirrorMoveDown(s.name)}
                      icon={<ArrowDownwardIcon fontSize="small" />}
                      onClick={() => move(draft, i, 1)}
                      disabled={i === draft.sources.length - 1}
                    />
                    <IconAction
                      label={t.mirrorRemove(s.name)}
                      icon={<CloseIcon fontSize="small" />}
                      onClick={() => remove(draft, i)}
                    />
                  </Box>
                ))}
              </Box>
              {unused.length > 0 && (
                <SelectField
                  id="mirror-profile-add-source"
                  label={t.mirrorProfileAddSource}
                  value=""
                  onChange={(e) => addSource(draft, e.target.value)}
                >
                  {unused.map((s) => (
                    <option key={s.id} value={s.id}>
                      {`${s.name} (${s.type})`}
                    </option>
                  ))}
                </SelectField>
              )}
              {targetFields.length > 0 && (
                <>
                  <Typography variant="subtitle2">{t.mirrorColTarget}</Typography>
                  <DescriptorForm
                    idPrefix="mirror-profile-target"
                    fields={targetFields}
                    values={draft.target}
                    onChange={(target) => setDraft({ ...draft, target })}
                    t={t}
                  />
                </>
              )}
              <Typography variant="subtitle2">{t.mirrorColPrefill}</Typography>
              {draft.prefill.map((e, i) => (
                <Stack key={e.rowId} direction="row" spacing={1} sx={{ alignItems: 'center' }}>
                  <SelectField
                    id={`mirror-profile-prefill-type-${i}`}
                    label={t.mirrorColType}
                    value={e.type}
                    onChange={(ev) => setEntry(draft, i, { ...e, type: ev.target.value, spec: '' })}
                    sx={{ minWidth: 140 }}
                  >
                    {(draftTypes.includes(e.type) || e.type === ''
                      ? draftTypes
                      : [...draftTypes, e.type]
                    ).map((ty) => (
                      <option key={ty} value={ty}>
                        {ty}
                      </option>
                    ))}
                  </SelectField>
                  <PrefillSpecFields
                    key={e.type}
                    idPrefix={`mirror-profile-prefill-${i}`}
                    type={e.type}
                    spec={e.spec}
                    target={draft.target}
                    onChange={(spec) => setEntry(draft, i, { ...e, spec })}
                    t={t}
                  />
                  <IconAction
                    label={t.mirrorPrefillRemoveEntry(i + 1)}
                    icon={<CloseIcon fontSize="small" />}
                    onClick={() =>
                      setDraft({ ...draft, prefill: draft.prefill.filter((_, k) => k !== i) })
                    }
                  />
                </Stack>
              ))}
              <Box>
                <Button
                  size="small"
                  startIcon={<AddIcon />}
                  disabled={draftTypes.length === 0}
                  onClick={() =>
                    setDraft({
                      ...draft,
                      prefill: [
                        ...draft.prefill,
                        newPrefillRow({ type: draftTypes[0] ?? '', spec: '' }),
                      ],
                    })
                  }
                >
                  {t.mirrorPrefillAddEntry}
                </Button>
              </Box>
            </Stack>
          </DialogContent>
        )}
        <DialogActions>
          <Button onClick={() => setDraft(null)} color="secondary">
            {t.cancel}
          </Button>
          <Button variant="contained" onClick={() => void submit()} disabled={busy}>
            {t.mirrorSave}
          </Button>
        </DialogActions>
      </Dialog>

      <ConfirmDialog
        open={deleting !== null}
        title={t.mirrorProfileDeleteTitle}
        body={deleting ? t.mirrorProfileDeleteBody(deleting.name) : ''}
        confirmLabel={t.mirrorDelete}
        cancelLabel={t.cancel}
        onConfirm={() => void confirmDelete()}
        onCancel={() => setDeleting(null)}
      />
    </Panel>
  );
}
