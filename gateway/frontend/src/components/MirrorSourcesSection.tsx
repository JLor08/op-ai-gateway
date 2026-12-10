// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The Mirror area's sources: a table of every source (name, type, upstream,
// the storage servers serving it, the sync flag read-only), add / edit /
// delete dialogs whose config form comes from the type descriptors the
// storage agents report, and "Add from preset" that fills the form from a
// type's preset.

import { useState } from 'react';
import {
  Alert,
  Box,
  Button,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  Stack,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableRow,
} from '@mui/material';
import AddIcon from '@mui/icons-material/Add';
import EditIcon from '@mui/icons-material/Edit';
import DeleteIcon from '@mui/icons-material/Delete';
import type { MirrorSource, MirrorSourceRequest, MirrorType } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { formatPortalError } from './shared/format';
import { Panel } from './shared/Panel';
import { Field } from './shared/Field';
import { SelectField } from './shared/SelectField';
import { ConfirmDialog } from './shared/ConfirmDialog';
import { IconAction } from './shared/IconAction';
import { DescriptorForm, descriptorDefaults, descriptorValues } from './mirror/DescriptorForm';

export type MirrorSourcesApi = Pick<
  PortalApi,
  'createMirrorSource' | 'updateMirrorSource' | 'deleteMirrorSource'
>;

type Draft = {
  id: string; // '' for a new source
  name: string;
  type: string;
  config: Record<string, string>;
  redirectHosts: string;
  variantGroup: string;
  sync: boolean;
};

// A source's upstream: the value of its type's first url field, else its
// config values joined.
export function sourceUpstream(src: MirrorSource, types: readonly MirrorType[]): string {
  const desc = types.find((ty) => ty.type === src.type);
  const urlField = desc?.config_fields.find((f) => f.kind === 'url');
  if (urlField && src.config[urlField.name]) return src.config[urlField.name];
  return Object.values(src.config).join(', ');
}

function splitHosts(raw: string): string[] {
  return raw
    .split(',')
    .map((h) => h.trim())
    .filter((h) => h !== '');
}

export function MirrorSourcesSection({
  t,
  api,
  types,
  sources,
  onChanged,
}: Readonly<{
  t: Translation;
  api: MirrorSourcesApi;
  types: readonly MirrorType[];
  sources: readonly MirrorSource[];
  onChanged: () => void | Promise<void>;
}>) {
  const [draft, setDraft] = useState<Draft | null>(null);
  const [dialogError, setDialogError] = useState('');
  const [busy, setBusy] = useState(false);
  const [deleting, setDeleting] = useState<MirrorSource | null>(null);
  const [error, setError] = useState('');
  const [preset, setPreset] = useState('');

  const typeOf = (name: string) => types.find((ty) => ty.type === name);
  const configFields = draft ? (typeOf(draft.type)?.config_fields ?? []) : [];

  const open = (d: Draft) => {
    setDialogError('');
    setDraft(d);
  };
  const openNew = () => {
    const first = types[0];
    open({
      id: '',
      name: '',
      type: first?.type ?? '',
      config: descriptorDefaults(first?.config_fields ?? []),
      redirectHosts: '',
      variantGroup: '',
      sync: false,
    });
  };
  const openPreset = (key: string) => {
    setPreset('');
    const [typeName, presetName] = key.split('/');
    const ty = typeOf(typeName);
    const p = ty?.presets.find((x) => x.name === presetName);
    if (!ty || !p) return;
    open({
      id: '',
      name: p.name,
      type: ty.type,
      config: descriptorDefaults(ty.config_fields, p.config),
      redirectHosts: p.redirect_hosts.join(', '),
      variantGroup: p.variant_group ?? '',
      sync: false,
    });
  };
  const openEdit = (src: MirrorSource) =>
    open({
      id: src.id,
      name: src.name,
      type: src.type,
      config: descriptorDefaults(typeOf(src.type)?.config_fields ?? [], src.config),
      redirectHosts: src.redirect_hosts.join(', '),
      variantGroup: src.variant_group,
      sync: src.sync,
    });

  const submit = async () => {
    if (!draft) return;
    const body: MirrorSourceRequest = {
      name: draft.name.trim(),
      type: draft.type,
      config: descriptorValues(configFields, draft.config),
      redirect_hosts: splitHosts(draft.redirectHosts),
      variant_group: draft.variantGroup.trim(),
      sync: draft.sync,
    };
    setBusy(true);
    try {
      if (draft.id) await api.updateMirrorSource(draft.id, body);
      else await api.createMirrorSource(body);
      setDraft(null);
      await onChanged();
    } catch (err) {
      setDialogError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  };

  const confirmDelete = async () => {
    const src = deleting;
    setDeleting(null);
    if (!src) return;
    try {
      await api.deleteMirrorSource(src.id);
      setError('');
      await onChanged();
    } catch (err) {
      setError(formatPortalError(err, t));
    }
  };

  const presetOptions: { key: string; label: string }[] = [];
  for (const ty of types) {
    for (const p of ty.presets) {
      presetOptions.push({ key: `${ty.type}/${p.name}`, label: `${p.name} (${ty.type})` });
    }
  }

  return (
    <Panel
      titleId="mirror-sources-heading"
      title={t.mirrorSourcesTitle}
      subtitle={t.mirrorSourcesIntro}
      actions={
        <Stack direction="row" spacing={1} sx={{ alignItems: 'center' }}>
          {presetOptions.length > 0 && (
            <SelectField
              id="mirror-source-preset"
              label={t.mirrorSourceAddFromPreset}
              value={preset}
              onChange={(e) => openPreset(e.target.value)}
              sx={{ minWidth: 220 }}
            >
              {presetOptions.map((o) => (
                <option key={o.key} value={o.key}>
                  {o.label}
                </option>
              ))}
            </SelectField>
          )}
          <Button
            variant="contained"
            startIcon={<AddIcon />}
            onClick={openNew}
            disabled={types.length === 0}
          >
            {t.mirrorSourceAdd}
          </Button>
        </Stack>
      }
    >
      {types.length === 0 && <Alert severity="info">{t.mirrorNoTypes}</Alert>}
      {error && (
        <Alert severity="error" sx={{ mb: 2 }}>
          {error}
        </Alert>
      )}
      {sources.length === 0 ? (
        <Box sx={{ color: 'text.secondary', py: 1 }}>{t.mirrorSourcesEmpty}</Box>
      ) : (
        <Table size="small">
          <TableHead>
            <TableRow>
              <TableCell>{t.mirrorColName}</TableCell>
              <TableCell>{t.mirrorColType}</TableCell>
              <TableCell>{t.mirrorColUpstream}</TableCell>
              <TableCell>{t.mirrorColServedBy}</TableCell>
              <TableCell>{t.mirrorColSync}</TableCell>
              <TableCell align="right">{t.tableActions}</TableCell>
            </TableRow>
          </TableHead>
          <TableBody>
            {sources.map((src) => (
              <TableRow key={src.id}>
                <TableCell>{src.name}</TableCell>
                <TableCell>{src.type}</TableCell>
                <TableCell sx={{ wordBreak: 'break-all' }}>{sourceUpstream(src, types)}</TableCell>
                <TableCell>
                  {src.served_by.length === 0
                    ? '-'
                    : src.served_by.map((s) => `${s.name} (${s.priority})`).join(', ')}
                </TableCell>
                <TableCell>{src.sync ? t.mirrorYes : t.mirrorNo}</TableCell>
                <TableCell align="right">
                  <IconAction
                    label={t.mirrorEdit}
                    icon={<EditIcon fontSize="small" />}
                    onClick={() => openEdit(src)}
                  />
                  <IconAction
                    label={t.mirrorDelete}
                    icon={<DeleteIcon fontSize="small" />}
                    onClick={() => setDeleting(src)}
                  />
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      )}

      <Dialog open={draft !== null} onClose={() => setDraft(null)} fullWidth maxWidth="sm">
        <DialogTitle>{draft?.id ? t.mirrorSourceEditTitle : t.mirrorSourceAddTitle}</DialogTitle>
        {draft && (
          <DialogContent>
            <Stack spacing={2} sx={{ pt: 1 }}>
              {dialogError && <Alert severity="error">{dialogError}</Alert>}
              <Field
                id="mirror-source-name"
                label={t.mirrorColName}
                required
                value={draft.name}
                onChange={(e) => setDraft({ ...draft, name: e.target.value })}
                helperText={t.mirrorNameHelp}
              />
              <SelectField
                id="mirror-source-type"
                label={t.mirrorColType}
                value={draft.type}
                onChange={(e) =>
                  setDraft({
                    ...draft,
                    type: e.target.value,
                    config: descriptorDefaults(typeOf(e.target.value)?.config_fields ?? []),
                  })
                }
              >
                {types.map((ty) => (
                  <option key={ty.type} value={ty.type}>
                    {ty.type}
                  </option>
                ))}
              </SelectField>
              {typeOf(draft.type)?.unverified && (
                <Alert severity="info" role="status">
                  {t.mirrorUnverifiedTypeNote}
                </Alert>
              )}
              <DescriptorForm
                idPrefix="mirror-source-config"
                fields={configFields}
                values={draft.config}
                onChange={(config) => setDraft({ ...draft, config })}
                t={t}
              />
              <Field
                id="mirror-source-redirect-hosts"
                label={t.mirrorSourceRedirectHosts}
                value={draft.redirectHosts}
                onChange={(e) => setDraft({ ...draft, redirectHosts: e.target.value })}
                helperText={t.mirrorFieldHostListHelp}
              />
              <Field
                id="mirror-source-variant-group"
                label={t.mirrorSourceVariantGroup}
                value={draft.variantGroup}
                onChange={(e) => setDraft({ ...draft, variantGroup: e.target.value })}
                helperText={t.mirrorSourceVariantGroupHelp}
              />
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
        title={t.mirrorSourceDeleteTitle}
        body={deleting ? t.mirrorSourceDeleteBody(deleting.name) : ''}
        confirmLabel={t.mirrorDelete}
        cancelLabel={t.cancel}
        onConfirm={() => void confirmDelete()}
        onCancel={() => setDeleting(null)}
      />
    </Panel>
  );
}
