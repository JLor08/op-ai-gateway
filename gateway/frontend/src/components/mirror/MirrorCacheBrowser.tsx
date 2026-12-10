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
import { type MirrorCacheDelete, type MirrorCacheEntry, type MirrorCacheListing } from '../../api';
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
// The agent runs a delete in the background while it answers a listing at
// once, so the page is listed again once after this delay.
const RELIST_DELAY_MS = 3000;

type ListingQuery = { source: string; prefix: string; after: string };

type ListingView = {
  listing: MirrorCacheListing | null;
  error: string;
  timedOut: boolean;
  busy: boolean;
};

const EMPTY_VIEW: ListingView = { listing: null, error: '', timedOut: false, busy: false };

// sleep waits ms; an abort clears the timer and rejects.
function sleep(ms: number, signal: AbortSignal) {
  return new Promise<void>((resolve, reject) => {
    if (signal.aborted) {
      reject(new DOMException('aborted', 'AbortError'));
      return;
    }
    const onAbort = () => {
      clearTimeout(timer);
      reject(new DOMException('aborted', 'AbortError'));
    };
    const timer = setTimeout(() => {
      signal.removeEventListener('abort', onAbort);
      resolve();
    }, ms);
    signal.addEventListener('abort', onAbort, { once: true });
  });
}

// useCacheListing requests a listing and polls it (every second, at most 30
// times) while it is pending. A newer request or an unmount aborts the older
// one (and its timer); a listing that expired or failed ends the polling with
// its error.
function useCacheListing(api: MirrorCacheApi, serverId: string, t: Translation) {
  const [view, setView] = useState<ListingView>(EMPTY_VIEW);
  const controller = useRef<AbortController | null>(null);

  useEffect(() => () => controller.current?.abort(), []);

  const load = useCallback(
    async (query: ListingQuery) => {
      controller.current?.abort();
      const mine = new AbortController();
      controller.current = mine;
      const { signal } = mine;
      setView({ ...EMPTY_VIEW, busy: true });
      const finish = (next: Partial<ListingView>) => {
        if (!signal.aborted) setView({ ...EMPTY_VIEW, ...next });
      };
      try {
        let current = await api.requestMirrorCacheListing(serverId, query);
        for (let polls = 0; polls < MAX_POLLS && current.state === 'pending'; polls++) {
          // No request starts after an abort (a superseded or unmounted run).
          if (signal.aborted) return;
          await sleep(POLL_INTERVAL_MS, signal);
          if (signal.aborted) return;
          current = await api.getMirrorCacheListing(serverId, current.id);
        }
        if (signal.aborted) return;
        if (current.state === 'pending') return finish({ timedOut: true });
        finish({ listing: current });
      } catch (err) {
        finish({ error: formatPortalError(err, t) });
      }
    },
    [api, serverId, t],
  );

  return { view, load };
}

// useCachePages keeps the query the shown listing belongs to and the cursors
// of the pages before the current one (Back pops one).
function useCachePages(load: (query: ListingQuery) => Promise<void>) {
  const [applied, setApplied] = useState<{ source: string; prefix: string } | null>(null);
  const [cursors, setCursors] = useState<string[]>([]);

  const show = (query: { source: string; prefix: string }) => {
    setApplied(query);
    setCursors([]);
    void load({ ...query, after: '' });
  };

  const page = (nextCursors: string[]) => {
    if (!applied) return;
    setCursors(nextCursors);
    void load({ ...applied, after: nextCursors.at(-1) ?? '' });
  };

  return { applied, cursors, show, page };
}

type DeleteTarget = { prefix: string; exact: boolean };

// useCacheDelete runs the confirmed delete of the current source, reports the
// queued delete, and lists the page again once after RELIST_DELAY_MS (the
// delete's end state is not observable here). A delete that resolves after
// an unmount reports nothing and arms no re-list.
function useCacheDelete(
  api: MirrorCacheApi,
  serverId: string,
  source: string | undefined,
  t: Translation,
  onDeleted: ((d: MirrorCacheDelete) => void) | undefined,
  relist: () => void,
) {
  const [target, setTarget] = useState<DeleteTarget | null>(null);
  const [error, setError] = useState('');
  const timer = useRef<ReturnType<typeof setTimeout> | null>(null);
  const mounted = useRef(true);
  const relistRef = useRef(relist);
  relistRef.current = relist;

  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      if (timer.current) clearTimeout(timer.current);
    };
  }, []);

  const confirm = async () => {
    const chosen = target;
    setTarget(null);
    if (!chosen || source === undefined) return;
    try {
      const d = await api.deleteStorageMirrorCache(serverId, source, chosen.prefix, chosen.exact);
      if (!mounted.current) return;
      setError('');
      onDeleted?.(d);
      if (timer.current) clearTimeout(timer.current);
      timer.current = setTimeout(() => relistRef.current(), RELIST_DELAY_MS);
    } catch (err) {
      if (mounted.current) setError(formatPortalError(err, t));
    }
  };

  return { target, setTarget, error, confirm };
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
      {view.busy && (
        <Typography color="text.secondary" role="status">
          {t.mirrorLoading}
        </Typography>
      )}
    </>
  );
}

function deleteConfirmTitle(t: Translation, target: DeleteTarget | null): string {
  if (!target) return '';
  return target.exact ? t.mirrorCacheDeleteRow(target.prefix) : t.mirrorCacheDeleteFilter;
}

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
  onDeleted,
}: Readonly<{
  t: Translation;
  api: MirrorCacheApi;
  serverId: string;
  sources: string[];
  canManage: boolean;
  // Called with the queued delete (state queued) once it was accepted.
  onDeleted?: (d: MirrorCacheDelete) => void;
}>) {
  const [source, setSource] = useState(sources[0] ?? '');
  const [prefix, setPrefix] = useState('');
  const { view, load } = useCacheListing(api, serverId, t);
  const { applied, cursors, show, page } = useCachePages(load);
  const del = useCacheDelete(api, serverId, applied?.source, t, onDeleted, () => page(cursors));

  const currentSource = sources.includes(source) ? source : (sources[0] ?? '');
  const listing = view.listing?.state === 'ready' ? view.listing : null;
  const target = del.target;

  return (
    <Stack spacing={2} data-testid="mirror-cache-browser">
      <Typography variant="subtitle2">{t.mirrorCacheTitle}</Typography>
      <Stack direction="row" spacing={1} sx={{ alignItems: 'flex-end', flexWrap: 'wrap' }}>
        <SelectField
          id="mirror-cache-source"
          label={t.mirrorCacheSource}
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
        <Button
          variant="outlined"
          onClick={() => show({ source: currentSource, prefix: prefix.trim() })}
          disabled={currentSource === '' || view.busy}
        >
          {t.mirrorCacheShow}
        </Button>
        {canManage && listing && (
          <Button
            color="error"
            onClick={() => del.setTarget({ prefix: applied?.prefix ?? '', exact: false })}
          >
            {t.mirrorCacheDeleteFilter}
          </Button>
        )}
      </Stack>
      {del.error && <Alert severity="error">{del.error}</Alert>}
      <ListingStatus t={t} view={view} />
      {listing && (
        <>
          <Typography variant="body2">{t.mirrorCacheMatched(listing.matched)}</Typography>
          <EntriesTable
            t={t}
            entries={listing.entries}
            canManage={canManage}
            onDelete={(key) => del.setTarget({ prefix: key, exact: true })}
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
        title={deleteConfirmTitle(t, target)}
        body={deleteConfirmText(t, target)}
        confirmLabel={t.mirrorDelete}
        cancelLabel={t.cancel}
        onConfirm={() => void del.confirm()}
        onCancel={() => del.setTarget(null)}
      />
    </Stack>
  );
}
