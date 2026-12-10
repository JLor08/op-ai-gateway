// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Browses a storage server's mirror cache: a source and a prefix filter, the
// entries page by page (the agent answers a listing asynchronously, so the
// listing is polled), and for storage managers the deletes: one entry exactly
// by its key, or everything below the filter prefix.

import { useCallback, useEffect, useRef, useState } from 'react';
import {
  Alert,
  Button,
  Chip,
  Stack,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableRow,
  Typography,
} from '@mui/material';
import DeleteIcon from '@mui/icons-material/Delete';
import { PortalApiError, type MirrorCacheEntry, type MirrorCacheListing } from '../../api';
import type { PortalApi, Translation } from '../shared/types';
import { formatDate, formatPortalError } from '../shared/format';
import { formatBytes } from '../shared/formatBytes';
import { Field } from '../shared/Field';
import { SelectField } from '../shared/SelectField';
import { ConfirmDialog } from '../shared/ConfirmDialog';
import { IconAction } from '../shared/IconAction';
import { mirrorCodeLabel } from './mirrorStates';

export type MirrorCacheApi = Pick<
  PortalApi,
  'requestMirrorCacheListing' | 'getMirrorCacheListing' | 'deleteStorageMirrorCache'
>;

const POLL_INTERVAL_MS = 1000;
const MAX_POLLS = 30;

type ListingQuery = { source: string; prefix: string; after: string };

type ListingView = {
  listing: MirrorCacheListing | null;
  error: string;
  timedOut: boolean;
  busy: boolean;
};

const EMPTY_VIEW: ListingView = { listing: null, error: '', timedOut: false, busy: false };

function sleep(ms: number) {
  return new Promise<void>((resolve) => {
    setTimeout(resolve, ms);
  });
}

function listingErrorText(err: unknown, t: Translation): string {
  if (err instanceof PortalApiError) {
    if (err.code === 'mirror.cache_list_unsupported') return t.mirrorCacheUnsupported;
    if (err.code === 'mirror.cache_list_limit') return t.mirrorCacheBusy;
  }
  return formatPortalError(err, t);
}

// useCacheListing requests a listing and polls it (every second, at most 30
// times) while it is pending. A newer request or an unmount drops the older
// one; a listing that expired or failed ends the polling with its error.
function useCacheListing(api: MirrorCacheApi, serverId: string, t: Translation) {
  const [view, setView] = useState<ListingView>(EMPTY_VIEW);
  const run = useRef(0);

  useEffect(
    () => () => {
      run.current += 1;
    },
    [],
  );

  const load = useCallback(
    async (query: ListingQuery) => {
      run.current += 1;
      const mine = run.current;
      setView({ ...EMPTY_VIEW, busy: true });
      const finish = (next: Partial<ListingView>) => {
        if (run.current === mine) setView({ ...EMPTY_VIEW, ...next });
      };
      try {
        let current = await api.requestMirrorCacheListing(serverId, query);
        for (let polls = 0; current.state === 'pending'; polls++) {
          if (polls >= MAX_POLLS) return finish({ timedOut: true });
          await sleep(POLL_INTERVAL_MS);
          if (run.current !== mine) return;
          current = await api.getMirrorCacheListing(serverId, current.id);
        }
        finish({ listing: current });
      } catch (err) {
        finish({ error: listingErrorText(err, t) });
      }
    },
    [api, serverId, t],
  );

  return { view, load };
}

function originLabel(origin: string, t: Translation): string {
  if (origin === 'on_demand') return t.mirrorOriginOnDemand;
  if (origin === 'prefill') return t.mirrorOriginPrefill;
  if (origin === 'sync') return t.mirrorOriginSync;
  return origin;
}

function EntryRow({
  t,
  entry,
  canManage,
  onDelete,
}: Readonly<{
  t: Translation;
  entry: MirrorCacheEntry;
  canManage: boolean;
  onDelete: (key: string) => void;
}>) {
  return (
    <TableRow>
      <TableCell sx={{ wordBreak: 'break-all' }}>
        {entry.key}
        {entry.unverified && (
          <Chip size="small" color="warning" label={t.mirrorCacheUnverified} sx={{ ml: 1 }} />
        )}
      </TableCell>
      <TableCell>{formatBytes(entry.size)}</TableCell>
      <TableCell>{originLabel(entry.origin, t)}</TableCell>
      <TableCell>{formatDate(entry.fetched_at, '-')}</TableCell>
      <TableCell>{formatDate(entry.last_access, '-')}</TableCell>
      {canManage && (
        <TableCell align="right">
          <IconAction
            label={t.mirrorCacheDeleteRow(entry.key)}
            icon={<DeleteIcon fontSize="small" />}
            onClick={() => onDelete(entry.key)}
          />
        </TableCell>
      )}
    </TableRow>
  );
}

function EntriesTable({
  t,
  entries,
  canManage,
  onDelete,
}: Readonly<{
  t: Translation;
  entries: MirrorCacheEntry[];
  canManage: boolean;
  onDelete: (key: string) => void;
}>) {
  if (entries.length === 0) {
    return <Typography color="text.secondary">{t.mirrorCacheEmpty}</Typography>;
  }
  return (
    <Table size="small" aria-label={t.mirrorCacheTitle}>
      <TableHead>
        <TableRow>
          <TableCell>{t.mirrorCacheColPath}</TableCell>
          <TableCell>{t.mirrorCacheColSize}</TableCell>
          <TableCell>{t.mirrorCacheColOrigin}</TableCell>
          <TableCell>{t.mirrorCacheColFetched}</TableCell>
          <TableCell>{t.mirrorCacheColAccess}</TableCell>
          {canManage && <TableCell align="right">{t.tableActions}</TableCell>}
        </TableRow>
      </TableHead>
      <TableBody>
        {entries.map((e) => (
          <EntryRow key={e.key} t={t} entry={e} canManage={canManage} onDelete={onDelete} />
        ))}
      </TableBody>
    </Table>
  );
}

function ListingStatus({ t, view }: Readonly<{ t: Translation; view: ListingView }>) {
  const failed = view.listing?.state === 'failed' ? view.listing.error_code : '';
  return (
    <>
      {view.error && <Alert severity="error">{view.error}</Alert>}
      {view.timedOut && <Alert severity="warning">{t.mirrorCacheTimeout}</Alert>}
      {failed && <Alert severity="error">{mirrorCodeLabel(failed, t)}</Alert>}
      {view.busy && <Typography color="text.secondary">{t.mirrorLoading}</Typography>}
    </>
  );
}

type DeleteTarget = { prefix: string; exact: boolean };

function deleteConfirmText(t: Translation, target: DeleteTarget | null): string {
  if (!target) return '';
  return target.exact
    ? t.mirrorCacheDeleteConfirmRow(target.prefix)
    : t.mirrorCacheDeleteConfirm(target.prefix);
}

export function MirrorCacheBrowser({
  t,
  api,
  serverId,
  sources,
  canManage,
}: Readonly<{
  t: Translation;
  api: MirrorCacheApi;
  serverId: string;
  sources: string[];
  canManage: boolean;
}>) {
  const [source, setSource] = useState(sources[0] ?? '');
  const [prefix, setPrefix] = useState('');
  // The query the shown listing belongs to, and the cursors of the pages
  // before the current one (Back pops one).
  const [applied, setApplied] = useState<{ source: string; prefix: string } | null>(null);
  const [cursors, setCursors] = useState<string[]>([]);
  const [target, setTarget] = useState<DeleteTarget | null>(null);
  const [deleteError, setDeleteError] = useState('');
  const { view, load } = useCacheListing(api, serverId, t);

  const currentSource = sources.includes(source) ? source : (sources[0] ?? '');
  const listing = view.listing?.state === 'ready' ? view.listing : null;

  const show = () => {
    const query = { source: currentSource, prefix: prefix.trim() };
    setApplied(query);
    setCursors([]);
    void load({ ...query, after: '' });
  };

  const page = (nextCursors: string[]) => {
    if (!applied) return;
    setCursors(nextCursors);
    void load({ ...applied, after: nextCursors[nextCursors.length - 1] ?? '' });
  };

  const confirmDelete = async () => {
    const chosen = target;
    setTarget(null);
    if (!chosen || !applied) return;
    try {
      await api.deleteStorageMirrorCache(serverId, applied.source, chosen.prefix, chosen.exact);
      setDeleteError('');
    } catch (err) {
      setDeleteError(formatPortalError(err, t));
    }
    page(cursors);
  };

  return (
    <Stack spacing={2} data-testid="mirror-cache-browser">
      <Typography variant="subtitle2">{t.mirrorCacheTitle}</Typography>
      <Stack direction="row" spacing={1} sx={{ alignItems: 'flex-end', flexWrap: 'wrap' }}>
        <SelectField
          id="mirror-cache-source"
          label={t.mirrorColName}
          value={currentSource}
          onChange={(e) => setSource(e.target.value)}
          sx={{ minWidth: 200 }}
        >
          {sources.map((s) => (
            <option key={s} value={s}>
              {s}
            </option>
          ))}
        </SelectField>
        <Field
          id="mirror-cache-prefix"
          label={t.mirrorCachePrefix}
          value={prefix}
          onChange={(e) => setPrefix(e.target.value)}
        />
        <Button variant="outlined" onClick={show} disabled={currentSource === '' || view.busy}>
          {t.mirrorCacheShow}
        </Button>
        {canManage && listing && (
          <Button
            color="error"
            onClick={() => setTarget({ prefix: applied?.prefix ?? '', exact: false })}
          >
            {t.mirrorCacheDeleteFilter}
          </Button>
        )}
      </Stack>
      {deleteError && <Alert severity="error">{deleteError}</Alert>}
      <ListingStatus t={t} view={view} />
      {listing && (
        <>
          <Typography variant="body2">{t.mirrorCacheMatched(listing.matched)}</Typography>
          <EntriesTable
            t={t}
            entries={listing.entries}
            canManage={canManage}
            onDelete={(key) => setTarget({ prefix: key, exact: true })}
          />
          <Stack direction="row" spacing={1}>
            <Button disabled={cursors.length === 0} onClick={() => page(cursors.slice(0, -1))}>
              {t.mirrorCacheBack}
            </Button>
            <Button disabled={listing.next === ''} onClick={() => page([...cursors, listing.next])}>
              {t.mirrorCacheNext}
            </Button>
          </Stack>
        </>
      )}
      <ConfirmDialog
        open={target !== null}
        title={t.mirrorCacheTitle}
        body={deleteConfirmText(t, target)}
        confirmLabel={t.mirrorDelete}
        cancelLabel={t.cancel}
        onConfirm={() => void confirmDelete()}
        onCancel={() => setTarget(null)}
      />
    </Stack>
  );
}
