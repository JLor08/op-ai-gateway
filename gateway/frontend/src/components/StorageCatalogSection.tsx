// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useCallback, useEffect, useState } from 'react';
import {
  Alert,
  Box,
  Button,
  Chip,
  Stack,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableRow,
  Tooltip,
  Typography,
} from '@mui/material';
import {
  STORAGE_MODEL_CATEGORIES,
  type PortalServer,
  type StorageCatalog,
  type StoragePackage,
} from '../api';
import type { BadgeStatus, MessageKey, PortalApi, Translation } from './shared/types';
import { formatChatRunErrorCode, formatPortalError } from './shared/format';
import { formatBytes } from './shared/formatBytes';
import { abortableSleep, type AbortableSleep } from './shared/abortableSleep';
import { Panel } from './shared/Panel';
import { StatusChip } from './shared/StatusChip';
import { ConfirmDialog } from './shared/ConfirmDialog';
import { CopyPackageDialog } from './CopyPackageDialog';
import { HFImportDialog, type HFImportDialogProps } from './HFImportDialog';
import { StorageUploadDialog, type StorageUploadDialogProps } from './StorageUploadDialog';
import { STORAGE_CATEGORY_LABEL } from './storagePackageName';

const STATE_LABEL: Record<string, MessageKey> = {
  ingesting: 'storagePackageStateIngesting',
  ready: 'storagePackageStateReady',
  missing: 'storagePackageStateMissing',
  failed: 'storagePackageStateFailed',
  deleting: 'storagePackageStateDeleting',
};
const STATE_STATUS: Record<string, BadgeStatus> = {
  ingesting: 'standby',
  ready: 'active',
  missing: 'watch',
  failed: 'error',
  deleting: 'standby',
};

// While a package is ingesting or deleting the catalog reloads this often.
export const CATALOG_POLL_MS = 2000;

export type StorageCatalogSectionProps = Readonly<{
  t: Translation;
  api: Pick<
    PortalApi,
    | 'getStorageCatalog'
    | 'deleteStoragePackage'
    | 'createStorageUpload'
    | 'cancelStorageJob'
    | 'requestHFListing'
    | 'getHFListing'
    | 'createHFImport'
    | 'listCopyTargets'
    | 'createCopyJobs'
  >;
  server: PortalServer;
  // Passed through to the dialogs so tests can inject fakes.
  uploadFetcher?: NonNullable<StorageUploadDialogProps['fetcher']>;
  uploadSleep?: NonNullable<StorageUploadDialogProps['sleep']>;
  hfSleep?: NonNullable<HFImportDialogProps['sleep']>;
  // The wait between catalog reloads while a package is in flux.
  pollSleep?: AbortableSleep;
}>;

function sourceLabel(p: StoragePackage, t: Translation): string {
  if (p.source === 'upload') return t.storageSourceUpload;
  if (p.source === 'huggingface' || p.source === 'hf') {
    return `${t.storageSourceHF} ${p.hf_repo}@${p.hf_revision.slice(0, 12)}`;
  }
  return p.source;
}

function StateCell({ p, t }: Readonly<{ p: StoragePackage; t: Translation }>) {
  const k = STATE_LABEL[p.state];
  const text = k ? t[k] : p.state;
  const chip = <StatusChip status={STATE_STATUS[p.state] ?? 'standby'} label={text} />;
  if (p.state === 'missing') {
    return (
      <Tooltip title={t.storagePackageMissingHint}>
        <span>{chip}</span>
      </Tooltip>
    );
  }
  if (p.state === 'failed' && p.error) {
    return (
      <Stack spacing={0.5}>
        {chip}
        <Typography variant="caption" color="error">
          {formatChatRunErrorCode(p.error, t)}
        </Typography>
      </Stack>
    );
  }
  return chip;
}

export function StorageCatalogSection({
  t,
  api,
  server,
  uploadFetcher,
  uploadSleep,
  hfSleep,
  pollSleep,
}: StorageCatalogSectionProps) {
  const [catalog, setCatalog] = useState<StorageCatalog | null>(null);
  const [error, setError] = useState('');
  const [expanded, setExpanded] = useState<string[]>([]);
  const [uploadOpen, setUploadOpen] = useState(false);
  const [hfOpen, setHfOpen] = useState(false);
  const [deleting, setDeleting] = useState<StoragePackage | null>(null);
  const [copying, setCopying] = useState<StoragePackage | null>(null);

  const load = useCallback(async () => {
    try {
      setCatalog(await api.getStorageCatalog(server.id));
      setError('');
    } catch (err) {
      setError(formatPortalError(err, t));
    }
  }, [api, server.id, t]);

  useEffect(() => {
    void load();
  }, [load]);

  // Reload every 2 s while a package is ingesting or deleting; the effect (and
  // with it the loop) ends when none is, and on unmount.
  const inFlux = (catalog?.packages ?? []).some(
    (p) => p.state === 'ingesting' || p.state === 'deleting',
  );
  useEffect(() => {
    if (!inFlux) return;
    const ctl = new AbortController();
    const wait = pollSleep ?? abortableSleep;
    void (async () => {
      for (;;) {
        try {
          await wait(CATALOG_POLL_MS, ctl.signal);
        } catch {
          return;
        }
        if (ctl.signal.aborted) return;
        await load();
      }
    })();
    return () => ctl.abort();
  }, [inFlux, pollSleep, load]);

  const confirmDelete = async () => {
    const pkg = deleting;
    setDeleting(null);
    if (!pkg) return;
    try {
      await api.deleteStoragePackage(server.id, pkg.id);
      await load();
    } catch (err) {
      setError(formatPortalError(err, t));
    }
  };

  const toggle = (id: string) =>
    setExpanded((prev) => (prev.includes(id) ? prev.filter((x) => x !== id) : [...prev, id]));

  const status = catalog?.status;
  const canManage = catalog?.can_manage ?? false;
  const packages = catalog?.packages ?? [];
  const binaries = packages.filter((p) => p.kind === 'binary');
  const models = packages.filter((p) => p.kind === 'model');
  const categories = [
    ...STORAGE_MODEL_CATEGORIES.filter((c) => models.some((m) => m.category === c)),
    // A category a newer gateway adds still shows.
    ...Array.from(new Set(models.map((m) => m.category))).filter(
      (c) => !(STORAGE_MODEL_CATEGORIES as readonly string[]).includes(c),
    ),
  ];

  const missing: string[] = [];
  if (status && !status.effective) {
    if (!status.declared) missing.push(t.storageMissingDeclared);
    if (!status.binaries_dir) missing.push(t.storageMissingBinariesDir);
    if (!status.models_dir) missing.push(t.storageMissingModelsDir);
  }

  const row = (p: StoragePackage, withVersion: boolean) => {
    const open = expanded.includes(p.id);
    return [
      <TableRow key={p.id}>
        <TableCell>{p.name}</TableCell>
        {withVersion && <TableCell>{p.version}</TableCell>}
        {withVersion && <TableCell>{p.archive_format}</TableCell>}
        {withVersion && (
          <TableCell>
            <Stack direction="row" spacing={1} sx={{ alignItems: 'center' }}>
              <span>{p.platform || t.storagePlatformUnknown}</span>
              {p.install_script && <Chip size="small" label={t.storageScriptBadge} />}
              {p.network && (
                <Tooltip title={t.storageNetworkHint}>
                  <Chip size="small" variant="outlined" label={t.storageNetworkBadge} />
                </Tooltip>
              )}
            </Stack>
            {p.entrypoints.length > 0 && (
              <Typography variant="caption" component="div" sx={{ wordBreak: 'break-all' }}>
                {`${t.storageEntrypoints}: ${p.entrypoints.join(', ')}`}
              </Typography>
            )}
          </TableCell>
        )}
        <TableCell>{formatBytes(p.size_bytes)}</TableCell>
        <TableCell>{sourceLabel(p, t)}</TableCell>
        <TableCell>
          <StateCell p={p} t={t} />
        </TableCell>
        <TableCell>
          <Stack direction="row" spacing={1}>
            {p.files.length > 0 && (
              <Button
                size="small"
                aria-expanded={open}
                aria-label={`${open ? t.storageHideHashes : t.storageShowHashes} ${p.name}`}
                onClick={() => toggle(p.id)}
              >
                {open ? t.storageHideHashes : t.storageShowHashes}
              </Button>
            )}
            {p.state === 'ready' && (
              <Button
                size="small"
                aria-label={`${t.storageCopyAction} ${p.name}`}
                onClick={() => setCopying(p)}
              >
                {t.storageCopyAction}
              </Button>
            )}
            {canManage && (
              <Button
                size="small"
                color="error"
                aria-label={`${t.storageDeletePackage} ${p.name}`}
                onClick={() => setDeleting(p)}
              >
                {t.storageDeletePackage}
              </Button>
            )}
          </Stack>
        </TableCell>
      </TableRow>,
      open && (
        <TableRow key={`${p.id}-files`}>
          <TableCell colSpan={withVersion ? 8 : 5}>
            {p.files.map((f) => (
              <Typography key={f.rel_path} variant="caption" component="div">
                {f.rel_path} ({formatBytes(f.size_bytes)}) <code>{f.sha256 ?? ''}</code>
              </Typography>
            ))}
          </TableCell>
        </TableRow>
      ),
    ];
  };

  const head = (withVersion: boolean) => (
    <TableHead>
      <TableRow>
        <TableCell>{t.storageColName}</TableCell>
        {withVersion && <TableCell>{t.storageColVersion}</TableCell>}
        {withVersion && <TableCell>{t.storageColFormat}</TableCell>}
        {withVersion && <TableCell>{t.storageColPlatform}</TableCell>}
        <TableCell>{t.storageColSize}</TableCell>
        <TableCell>{t.storageColSource}</TableCell>
        <TableCell>{t.storageColState}</TableCell>
        <TableCell>{t.storageColActions}</TableCell>
      </TableRow>
    </TableHead>
  );

  return (
    <>
      <Panel
        titleId="storage-catalog-heading"
        title={`${t.storageCatalogTitle}: ${server.name}`}
        actions={
          <Stack direction="row" spacing={1} sx={{ alignItems: 'center' }}>
            {canManage && status && (
              <Chip
                size="small"
                label={status.hf_token_configured ? t.storageHFTokenYes : t.storageHFTokenNo}
              />
            )}
            <Button size="small" onClick={() => void load()}>
              {t.storageCatalogRefresh}
            </Button>
            {canManage && (
              <>
                <Button variant="contained" size="small" onClick={() => setUploadOpen(true)}>
                  {t.storageUploadAction}
                </Button>
                <Button variant="outlined" size="small" onClick={() => setHfOpen(true)}>
                  {t.storageImportHFAction}
                </Button>
              </>
            )}
          </Stack>
        }
      >
        {error && <Alert severity="error">{error}</Alert>}
        {status && !status.effective && (
          <Alert severity="warning" sx={{ mb: 2 }}>
            <strong>{t.storageCatalogNotConfigured}</strong>
            {missing.map((m) => (
              <Box key={m} component="div">
                {m}
              </Box>
            ))}
          </Alert>
        )}
        {catalog && packages.length === 0 && (
          <Typography variant="body2">{t.storageCatalogEmpty}</Typography>
        )}
        {binaries.length > 0 && (
          <Box sx={{ mb: 2 }}>
            <Typography component="h3" variant="subtitle1">
              {t.storageCatalogBinaries}
            </Typography>
            <Table size="small" aria-label={t.storageCatalogBinaries}>
              {head(true)}
              <TableBody>{binaries.map((p) => row(p, true))}</TableBody>
            </Table>
          </Box>
        )}
        {categories.map((c) => {
          const key = STORAGE_CATEGORY_LABEL[c as keyof typeof STORAGE_CATEGORY_LABEL];
          const title = key ? t[key] : c;
          return (
            <Box key={c} sx={{ mb: 2 }}>
              <Typography component="h3" variant="subtitle1">
                {`${t.storageCatalogModels}: ${title}`}
              </Typography>
              <Table size="small" aria-label={`${t.storageCatalogModels}: ${title}`}>
                {head(false)}
                <TableBody>
                  {models.filter((m) => m.category === c).map((p) => row(p, false))}
                </TableBody>
              </Table>
            </Box>
          );
        })}
      </Panel>
      {status && (
        <>
          <StorageUploadDialog
            serverId={server.id}
            status={status}
            open={uploadOpen}
            onClose={() => setUploadOpen(false)}
            onDone={() => void load()}
            t={t}
            api={api}
            fetcher={uploadFetcher}
            sleep={uploadSleep}
          />
          <HFImportDialog
            serverId={server.id}
            status={status}
            open={hfOpen}
            onClose={() => setHfOpen(false)}
            onDone={() => void load()}
            t={t}
            api={api}
            sleep={hfSleep}
          />
        </>
      )}
      {copying && (
        <CopyPackageDialog
          serverId={server.id}
          pkg={copying}
          open
          onClose={() => setCopying(null)}
          onDone={() => void load()}
          t={t}
          api={api}
        />
      )}
      <ConfirmDialog
        open={deleting !== null}
        title={t.storageDeleteConfirmTitle}
        body={`${deleting?.name ?? ''}: ${t.storageDeleteConfirmBody}`}
        confirmLabel={t.storageDeletePackage}
        cancelLabel={t.storageDeleteCancel}
        onConfirm={() => void confirmDelete()}
        onCancel={() => setDeleting(null)}
      />
    </>
  );
}
