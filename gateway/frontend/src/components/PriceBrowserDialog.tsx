// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useMemo, useRef, useState } from 'react';
import {
  Box,
  Button,
  Chip,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  FormControlLabel,
  FormHelperText,
  Stack,
  Switch,
  Table,
  TableBody,
  TableCell,
  TableContainer,
  TableHead,
  TablePagination,
  TableRow,
  TextField,
  Typography,
} from '@mui/material';
import { PortalApiError, type PriceListModel, type PriceListModelPrices } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { ConfirmDialog } from './shared/ConfirmDialog';
import { formatPortalError } from './shared/format';
import { priceRowsValid, serializePriceRows, type ModelPriceRow } from './priceRows';

const PAGE_SIZE = 50;

// The backend's code for stored overrides that no longer parse.
const OVERRIDES_UNREADABLE_CODE = 'price_list.overrides_unreadable';

// The same trailing model date the backend strips (-YYYY-MM-DD or -YYYYMMDD).
const DATE_SUFFIX = /-(\d{4}-\d{2}-\d{2}|\d{8})$/;

// How many dated ids the undated row's hint names before it counts the rest.
const DATED_HINT_IDS = 3;

type PriceBrowserApi = Pick<PortalApi, 'getPriceListModels' | 'updateSystemSettings'>;

// A model as the table shows it: the list entry plus the effective override
// (the stored one with the staged changes applied).
type BrowserRow = {
  id: string;
  list?: NonNullable<PriceListModel['list']>;
  override?: PriceListModelPrices;
};

// The inputs of the row being edited. id is null for a model that is being
// added; the strings are what the admin typed.
type Draft = {
  id: string | null;
  model: string;
  input: string;
  output: string;
  cacheRead: string;
  cacheWrite: string;
};

type DraftKey = 'model' | 'input' | 'output' | 'cacheRead' | 'cacheWrite';

const EDITOR_ROW_ID = 'editor';

function unpriced(list: BrowserRow['list']): boolean {
  return !list || (list.input_per_mtok === 0 && list.output_per_mtok === 0);
}

// Whether a request for the row's own id is priced by the row: Lookup skips a
// list entry priced 0/0 but always takes an override.
function reachable(row: BrowserRow): boolean {
  return row.override !== undefined || !unpriced(row.list);
}

function compareIds(a: BrowserRow, b: BrowserRow): number {
  if (a.id < b.id) return -1;
  return a.id > b.id ? 1 : 0;
}

function draftFor(row: BrowserRow): Draft {
  // An unpriced 0/0 list row starts empty, so a price has to be typed: one
  // Apply must never store a 0/0 override (it would make requests free).
  const p = !row.override && unpriced(row.list) ? undefined : (row.override ?? row.list);
  return {
    id: row.id,
    model: row.id,
    input: p ? String(p.input_per_mtok) : '',
    output: p ? String(p.output_per_mtok) : '',
    cacheRead: p?.cache_read_per_mtok ? String(p.cache_read_per_mtok) : '',
    cacheWrite: p?.cache_write_per_mtok ? String(p.cache_write_per_mtok) : '',
  };
}

// The id a draft is stored under: a stored model keeps its name verbatim, only
// a name the admin typed for a new model is trimmed.
function draftModel(d: Draft): string {
  return d.id ?? d.model.trim();
}

function draftRow(d: Draft): ModelPriceRow {
  return {
    id: EDITOR_ROW_ID,
    model: draftModel(d),
    input: d.input,
    output: d.output,
    cacheRead: d.cacheRead,
    cacheWrite: d.cacheWrite,
  };
}

function pricesOf(d: Draft): PriceListModelPrices {
  return {
    input_per_mtok: Number(d.input),
    output_per_mtok: Number(d.output),
    cache_read_per_mtok: d.cacheRead.trim() === '' ? 0 : Number(d.cacheRead),
    cache_write_per_mtok: d.cacheWrite.trim() === '' ? 0 : Number(d.cacheWrite),
  };
}

function overrideRow(id: string, p: PriceListModelPrices): ModelPriceRow {
  return {
    id,
    model: id,
    input: String(p.input_per_mtok),
    output: String(p.output_per_mtok),
    cacheRead: p.cache_read_per_mtok ? String(p.cache_read_per_mtok) : '',
    cacheWrite: p.cache_write_per_mtok ? String(p.cache_write_per_mtok) : '',
  };
}

// Where a bare request lands: for "<provider>/<name>" rows whose "<name>" is
// itself a priced row, a request without the prefix uses the bare row, so an
// override on the prefixed row is not what such a request sees.
function bareTwin(id: string, reachableIds: ReadonlySet<string>): string | null {
  const slash = id.indexOf('/');
  if (slash < 0) return null;
  const bare = id.slice(slash + 1);
  return reachableIds.has(bare) ? bare : null;
}

// The priced dated rows of each undated id ("m-2025-01-01" under "m"): a
// request for such a dated id uses its own row, so an override on the undated
// row does not reach it. Ids come out sorted because rows are.
function datedVariants(rows: readonly BrowserRow[]): ReadonlyMap<string, readonly string[]> {
  const byBase = new Map<string, string[]>();
  for (const row of rows) {
    if (!reachable(row)) continue;
    const base = row.id.replace(DATE_SUFFIX, '');
    if (base === row.id) continue;
    byBase.set(base, [...(byBase.get(base) ?? []), row.id]);
  }
  return byBase;
}

function describeIds(ids: readonly string[]): string {
  if (ids.length <= DATED_HINT_IDS) return ids.join(', ');
  return `${ids.slice(0, DATED_HINT_IDS).join(', ')} +${ids.length - DATED_HINT_IDS}`;
}

function CacheCell({
  t,
  price,
  input,
}: Readonly<{ t: Translation; price: number; input: number }>) {
  if (price !== 0) return <>{String(price)}</>;
  return (
    <Box component="span" sx={{ color: 'text.secondary' }}>
      {String(input)}
      <Typography component="span" variant="caption" sx={{ ml: 0.5 }}>
        ({t.settingsPriceBrowserCacheFallback})
      </Typography>
    </Box>
  );
}

function PriceCells({ t, row }: Readonly<{ t: Translation; row: BrowserRow }>) {
  const p = row.override ?? row.list;
  if (!p || (!row.override && unpriced(row.list))) {
    return (
      <>
        <TableCell align="right">—</TableCell>
        <TableCell align="right">—</TableCell>
        <TableCell align="right">—</TableCell>
        <TableCell align="right">—</TableCell>
      </>
    );
  }
  const listText = row.list
    ? `${String(row.list.input_per_mtok)} / ${String(row.list.output_per_mtok)}`
    : '';
  return (
    <>
      <TableCell align="right">
        {String(p.input_per_mtok)}
        {row.override && row.list ? (
          <Typography variant="caption" color="text.secondary" sx={{ display: 'block' }}>
            {t.settingsPriceBrowserList(listText)}
          </Typography>
        ) : null}
      </TableCell>
      <TableCell align="right">{String(p.output_per_mtok)}</TableCell>
      <TableCell align="right">
        <CacheCell t={t} price={p.cache_read_per_mtok} input={p.input_per_mtok} />
      </TableCell>
      <TableCell align="right">
        <CacheCell t={t} price={p.cache_write_per_mtok} input={p.input_per_mtok} />
      </TableCell>
    </>
  );
}

function Above200kCell({ t, row }: Readonly<{ t: Translation; row: BrowserRow }>) {
  const input = row.list?.input_above_200k_per_mtok;
  const output = row.list?.output_above_200k_per_mtok;
  const hasTier = (input ?? 0) > 0 || (output ?? 0) > 0;
  const listTier = hasTier ? `${String(input ?? 0)} / ${String(output ?? 0)}` : '';
  if (row.override) {
    // An override replaces the whole price: long requests bill at its input
    // and output, so the list's tier is shown only as the list figure.
    return (
      <TableCell align="right">
        —
        <Typography variant="caption" color="text.secondary" sx={{ display: 'block' }}>
          {listTier ? t.settingsPriceBrowserList(listTier) : null}
          {listTier ? ' · ' : ''}
          {t.settingsPriceBrowserNoLongTier}
        </Typography>
      </TableCell>
    );
  }
  if (!listTier) return <TableCell align="right">—</TableCell>;
  return <TableCell align="right">{listTier}</TableCell>;
}

function StateCell({ t, row }: Readonly<{ t: Translation; row: BrowserRow }>) {
  if (row.override) {
    return (
      <TableCell>
        <Chip size="small" color="primary" label={t.settingsPriceBrowserOverrideChip} />
      </TableCell>
    );
  }
  if (unpriced(row.list)) {
    return (
      <TableCell>
        <Typography variant="caption" color="text.secondary">
          {t.settingsPriceBrowserNoPrice}
        </Typography>
      </TableCell>
    );
  }
  return <TableCell />;
}

function Hint({ children }: Readonly<{ children: string }>) {
  return (
    <Typography variant="caption" color="text.secondary" sx={{ display: 'block' }}>
      {children}
    </Typography>
  );
}

type StagedMap = ReadonlyMap<string, PriceListModelPrices | null>;

// The table's rows: the list entries plus the effective overrides (stored,
// with the staged changes applied), sorted by id.
function buildRows(models: readonly PriceListModel[], staged: StagedMap): BrowserRow[] {
  const byId = new Map<string, BrowserRow>();
  for (const m of models) byId.set(m.id, { id: m.id, list: m.list, override: m.override });
  for (const [id, prices] of staged) {
    byId.set(id, { id, list: byId.get(id)?.list, override: prices ?? undefined });
  }
  return [...byId.values()]
    .filter((r) => r.list !== undefined || r.override !== undefined)
    .sort(compareIds);
}

function filterRows(
  rows: readonly BrowserRow[],
  search: string,
  overridesOnly: boolean,
): BrowserRow[] {
  const q = search.trim().toLowerCase();
  return rows.filter(
    (r) => (!overridesOnly || r.override) && (q === '' || r.id.toLowerCase().includes(q)),
  );
}

// What Save would do, for the summary beside it: a staged price is a change
// when the id has a stored override and an addition otherwise; null removes.
function summarizeStaged(models: readonly PriceListModel[], staged: StagedMap) {
  const stored = new Set(models.filter((m) => m.override).map((m) => m.id));
  let changed = 0;
  let removed = 0;
  let added = 0;
  for (const [id, prices] of staged) {
    if (prices === null) removed++;
    else if (stored.has(id)) changed++;
    else added++;
  }
  return { changed, removed, added };
}

// The staged map after one change. Removing an override that is not stored
// leaves nothing to save, so the entry is dropped instead of kept as null.
function applyStaged(
  prev: StagedMap,
  id: string,
  prices: PriceListModelPrices | null,
  storedOverride: boolean,
): StagedMap {
  const next = new Map(prev);
  if (prices === null && !storedOverride) next.delete(id);
  else next.set(id, prices);
  return next;
}

function draftComplete(d: Draft | null): boolean {
  return d !== null && d.model.trim() !== '' && d.input.trim() !== '' && d.output.trim() !== '';
}

function isOverridesUnreadable(e: unknown): boolean {
  return e instanceof PortalApiError && e.code === OVERRIDES_UNREADABLE_CODE;
}

// Where focus goes once the row editor closes. A row that is not shown
// (another page, filtered out) has no button: Add model stays visible and
// enabled, so it is the fallback.
function focusTarget(
  rowId: string | null,
  editButtons: ReadonlyMap<string, HTMLButtonElement>,
  addButton: HTMLButtonElement | null,
): HTMLButtonElement | null {
  const rowButton = rowId === null ? undefined : editButtons.get(rowId);
  return rowButton ?? addButton;
}

// The load or save error, with the action to clear stored overrides that
// cannot be read.
function ErrorLine({
  t,
  error,
  unreadable,
  busy,
  onClear,
}: Readonly<{
  t: Translation;
  error: string;
  unreadable: boolean;
  busy: boolean;
  onClear: () => void;
}>) {
  if (!error) return null;
  return (
    <Stack direction="row" spacing={2} sx={{ alignItems: 'center', flexWrap: 'wrap' }}>
      <FormHelperText error role="alert" sx={{ ml: 0 }}>
        {error}
      </FormHelperText>
      {unreadable ? (
        <Button type="button" size="small" color="error" disabled={busy} onClick={onClear}>
          {t.settingsPriceBrowserClearOverrides}
        </Button>
      ) : null}
    </Stack>
  );
}

// The pager; while a row is edited it is disabled so the editor stays in view.
function Pager({
  t,
  count,
  page,
  editing,
  onPage,
}: Readonly<{
  t: Translation;
  count: number;
  page: number;
  editing: boolean;
  onPage: (page: number) => void;
}>) {
  return (
    <TablePagination
      component="div"
      count={count}
      page={page}
      rowsPerPage={PAGE_SIZE}
      rowsPerPageOptions={[]}
      onPageChange={(_, p) => onPage(p)}
      slotProps={{
        actions: editing
          ? { previousButton: { disabled: true }, nextButton: { disabled: true } }
          : undefined,
      }}
      getItemAriaLabel={(type) => {
        if (type === 'next') return t.activityNextPage;
        if (type === 'previous') return t.activityPrevPage;
        return type;
      }}
      labelDisplayedRows={({ from, to, count: total }) => `${from}–${to} ${t.listRangeOf} ${total}`}
    />
  );
}

// A row's id with the hints on which request lands elsewhere.
function IdCell({
  t,
  id,
  twin,
  dated,
}: Readonly<{ t: Translation; id: string; twin: string | null; dated?: readonly string[] }>) {
  return (
    <TableCell sx={{ wordBreak: 'break-all' }}>
      {id}
      {twin ? <Hint>{t.settingsPriceBrowserBareHint(twin)}</Hint> : null}
      {dated ? <Hint>{t.settingsPriceBrowserDatedHint(describeIds(dated))}</Hint> : null}
    </TableCell>
  );
}

// A row's Edit and Remove override buttons; all are disabled while a row is
// edited. The Edit button registers itself so focus can return to it.
function RowActions({
  t,
  row,
  disabled,
  register,
  onEdit,
  onRemove,
}: Readonly<{
  t: Translation;
  row: BrowserRow;
  disabled: boolean;
  register: (id: string, el: HTMLButtonElement | null) => void;
  onEdit: () => void;
  onRemove: () => void;
}>) {
  return (
    <>
      <Button
        type="button"
        size="small"
        disabled={disabled}
        ref={(el: HTMLButtonElement | null) => register(row.id, el)}
        onClick={onEdit}
        aria-label={`${t.settingsPriceBrowserEdit} ${row.id}`}
      >
        {t.settingsPriceBrowserEdit}
      </Button>
      {row.override ? (
        <Button
          type="button"
          size="small"
          disabled={disabled}
          onClick={onRemove}
          aria-label={`${t.settingsPriceBrowserRemoveOverride} ${row.id}`}
        >
          {t.settingsPriceBrowserRemoveOverride}
        </Button>
      ) : null}
    </>
  );
}

// The vendor price list as the admin sees it: every model with its list prices
// and override. It is the only place where overrides are edited. Changes are
// staged and written together as the full override set on Save; list rows
// that were not touched are never stored as overrides.
export function PriceBrowserDialog({
  open,
  onClose,
  t,
  api,
  onSaved,
}: Readonly<{
  open: boolean;
  onClose: () => void;
  t: Translation;
  api: PriceBrowserApi;
  onSaved: () => void;
}>) {
  const [models, setModels] = useState<PriceListModel[] | null>(null);
  // Staged changes by model id: prices set an override, null removes it.
  const [staged, setStaged] = useState<StagedMap>(new Map());
  const [search, setSearch] = useState('');
  const [overridesOnly, setOverridesOnly] = useState(false);
  const [page, setPage] = useState(0);
  const [draft, setDraft] = useState<Draft | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  // The stored overrides cannot be parsed: the only way on is clearing them.
  const [unreadable, setUnreadable] = useState(false);
  // The success note beside the table (saved or cleared); empty for none.
  const [note, setNote] = useState('');
  const [confirmDiscard, setConfirmDiscard] = useState(false);
  const [confirmClear, setConfirmClear] = useState(false);
  // Where keyboard focus goes once the row editor closes: the edit button of
  // that row id, or the Add model button for a model that was being added.
  const editButtons = useRef(new Map<string, HTMLButtonElement>());
  const addButton = useRef<HTMLButtonElement | null>(null);
  const focusAfterEdit = useRef<{ rowId: string | null } | null>(null);

  function fail(e: unknown) {
    setError(formatPortalError(e, t));
    setUnreadable(isOverridesUnreadable(e));
  }

  useEffect(() => {
    if (!open) return;
    let live = true;
    setModels(null);
    setStaged(new Map());
    setDraft(null);
    setSearch('');
    setOverridesOnly(false);
    setPage(0);
    setError('');
    setUnreadable(false);
    setNote('');
    api
      .getPriceListModels()
      .then((m) => {
        if (live) setModels(m);
      })
      .catch((e: unknown) => {
        if (live) fail(e);
      });
    return () => {
      live = false;
    };
    // Loaded once per opening; Save reloads explicitly.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open]);

  useEffect(() => {
    if (draft !== null || focusAfterEdit.current === null) return;
    const { rowId } = focusAfterEdit.current;
    focusAfterEdit.current = null;
    focusTarget(rowId, editButtons.current, addButton.current)?.focus();
  }, [draft]);

  const rows = useMemo(() => buildRows(models ?? [], staged), [models, staged]);

  const reachableIds = useMemo(() => new Set(rows.filter(reachable).map((r) => r.id)), [rows]);
  const datedByBase = useMemo(() => datedVariants(rows), [rows]);

  const visible = useMemo(
    () => filterRows(rows, search, overridesOnly),
    [rows, search, overridesOnly],
  );

  const lastPage = Math.max(0, Math.ceil(visible.length / PAGE_SIZE) - 1);
  const shown = visible.slice(Math.min(page, lastPage) * PAGE_SIZE).slice(0, PAGE_SIZE);

  const dirty = staged.size > 0;
  // Typed but unapplied input is unsaved work too.
  const unsaved = dirty || draft !== null;
  // While a row is edited, the view stays put so the editor is never hidden.
  const editing = draft !== null;

  // What Save would do, for the summary beside it: staged rows can sit on
  // another page or behind the filter.
  const summary = useMemo(() => summarizeStaged(models ?? [], staged), [models, staged]);

  function registerEditButton(id: string, el: HTMLButtonElement | null) {
    if (el) editButtons.current.set(id, el);
    else editButtons.current.delete(id);
  }

  function hasStoredOverride(id: string): boolean {
    return (models ?? []).some((m) => m.id === id && m.override !== undefined);
  }

  function stage(id: string, prices: PriceListModelPrices | null) {
    setNote('');
    const stored = hasStoredOverride(id);
    setStaged((prev) => applyStaged(prev, id, prices, stored));
  }

  const draftOthers = rows
    .filter((r) => r.override && r.id !== draft?.id)
    .map((r) => overrideRow(r.id, r.override as PriceListModelPrices));
  const draftValid = draft ? priceRowsValid([...draftOthers, draftRow(draft)]) : true;

  function applyDraft() {
    if (!draft) return;
    const id = draftModel(draft);
    stage(id, pricesOf(draft));
    focusAfterEdit.current = { rowId: id };
    setDraft(null);
  }

  function discardDraft() {
    focusAfterEdit.current = { rowId: draft?.id ?? null };
    setDraft(null);
  }

  function requestClose() {
    if (busy) return;
    if (unsaved) setConfirmDiscard(true);
    else onClose();
  }

  // Re-reads the list after a write; without a trustworthy list nothing may
  // be edited or saved.
  async function reload() {
    try {
      setModels(await api.getPriceListModels());
    } catch (e) {
      setModels(null);
      fail(e);
    }
  }

  // Writes the override setting, then tells the page and re-reads the list.
  // A failed write keeps the editor as it was; failure is shown as an error.
  async function writeOverrides(value: string, doneNote: string, afterFail: () => void) {
    setBusy(true);
    setError('');
    try {
      await api.updateSystemSettings({ vendor_model_price_overrides: value });
    } catch (e) {
      afterFail();
      setError(formatPortalError(e, t));
      setBusy(false);
      return;
    }
    // Written: the page learns of it even when the reload below fails.
    setStaged(new Map());
    setDraft(null);
    setNote(doneNote);
    onSaved();
    await reload();
    setBusy(false);
  }

  function save() {
    const overrides = rows
      .filter((r) => r.override)
      .map((r) => overrideRow(r.id, r.override as PriceListModelPrices));
    return writeOverrides(serializePriceRows(overrides), t.settingsPriceBrowserSaved, () =>
      setUnreadable(false),
    );
  }

  function clearStoredOverrides() {
    setConfirmClear(false);
    setUnreadable(false);
    // A failed clear leaves the overrides unreadable, so the action stays.
    return writeOverrides('', t.settingsPriceBrowserCleared, () => setUnreadable(true));
  }

  function field(key: DraftKey, label: string, autoFocus = false) {
    // A stored model's inputs name the model, so a screen reader hears which
    // row is being edited.
    const editedId = draft?.id;
    const name =
      typeof editedId === 'string' ? t.settingsPriceBrowserFieldFor(label, editedId) : label;
    return (
      <TextField
        size="small"
        type={key === 'model' ? 'text' : 'number'}
        value={draft?.[key] ?? ''}
        autoFocus={autoFocus}
        onChange={(event) => setDraft((d) => (d ? { ...d, [key]: event.target.value } : d))}
        slotProps={{
          htmlInput: {
            'aria-label': name,
            ...(key === 'model' ? {} : { min: 0, step: 'any' }),
          },
        }}
        sx={{ minWidth: key === 'model' ? 220 : 96 }}
      />
    );
  }

  function editorCells(isNew: boolean) {
    return (
      <>
        <TableCell>
          {isNew ? field('model', t.settingsModelPricesModel, true) : (draft?.model ?? '')}
        </TableCell>
        <TableCell align="right">{field('input', t.settingsModelPricesInput, !isNew)}</TableCell>
        <TableCell align="right">{field('output', t.settingsModelPricesOutput)}</TableCell>
        <TableCell align="right">{field('cacheRead', t.settingsModelPricesCacheRead)}</TableCell>
        <TableCell align="right">{field('cacheWrite', t.settingsModelPricesCacheWrite)}</TableCell>
      </>
    );
  }

  const editorActions = (
    <Stack direction="row" spacing={0.5} sx={{ justifyContent: 'flex-end' }}>
      <Button
        type="button"
        size="small"
        variant="contained"
        disabled={!draftValid || !draftComplete(draft)}
        onClick={applyDraft}
      >
        {t.settingsPriceBrowserApply}
      </Button>
      <Button type="button" size="small" onClick={discardDraft}>
        {t.settingsPriceBrowserEditCancel}
      </Button>
    </Stack>
  );

  const summaryText = t.settingsPriceBrowserStagedSummary(
    summary.changed,
    summary.removed,
    summary.added,
  );

  return (
    <>
      <Dialog open={open} onClose={requestClose} maxWidth="xl" fullWidth scroll="paper">
        <DialogTitle>{t.settingsPriceBrowserTitle}</DialogTitle>
        <DialogContent dividers>
          <Stack spacing={2}>
            <Stack direction="row" spacing={2} sx={{ alignItems: 'center', flexWrap: 'wrap' }}>
              <TextField
                size="small"
                label={t.settingsPriceBrowserSearch}
                value={search}
                disabled={editing}
                onChange={(event) => {
                  setSearch(event.target.value);
                  setPage(0);
                }}
                sx={{ minWidth: 280 }}
              />
              <FormControlLabel
                control={
                  <Switch
                    checked={overridesOnly}
                    disabled={editing}
                    onChange={(event) => {
                      setOverridesOnly(event.target.checked);
                      setPage(0);
                    }}
                  />
                }
                label={t.settingsPriceBrowserOverridesOnly}
              />
              <Button
                type="button"
                size="small"
                ref={addButton}
                disabled={editing || models === null}
                onClick={() =>
                  setDraft({
                    id: null,
                    model: '',
                    input: '',
                    output: '',
                    cacheRead: '',
                    cacheWrite: '',
                  })
                }
              >
                {t.settingsPriceBrowserAddModel}
              </Button>
            </Stack>
            {draft && !draftValid ? (
              <FormHelperText error role="alert" sx={{ ml: 0 }}>
                {t.settingsPriceBrowserInvalid}
              </FormHelperText>
            ) : null}
            <ErrorLine
              t={t}
              error={error}
              unreadable={unreadable}
              busy={busy}
              onClear={() => setConfirmClear(true)}
            />
            {note ? (
              <FormHelperText role="status" sx={{ ml: 0 }}>
                {note}
              </FormHelperText>
            ) : null}
            {models === null && !error ? (
              <Typography color="text.secondary">{t.loading}</Typography>
            ) : null}
            {models !== null ? (
              <TableContainer>
                <Table size="small" stickyHeader>
                  <TableHead>
                    <TableRow>
                      <TableCell>{t.settingsModelPricesModel}</TableCell>
                      <TableCell align="right">{t.settingsModelPricesInput}</TableCell>
                      <TableCell align="right">{t.settingsModelPricesOutput}</TableCell>
                      <TableCell align="right">{t.settingsModelPricesCacheRead}</TableCell>
                      <TableCell align="right">{t.settingsModelPricesCacheWrite}</TableCell>
                      <TableCell align="right">{t.settingsPriceBrowserAbove200k}</TableCell>
                      <TableCell>{t.settingsPriceBrowserState}</TableCell>
                      <TableCell align="right">
                        <Box
                          component="span"
                          sx={{
                            position: 'absolute',
                            width: 1,
                            height: 1,
                            overflow: 'hidden',
                            clip: 'rect(0 0 0 0)',
                            whiteSpace: 'nowrap',
                          }}
                        >
                          {t.settingsPriceBrowserActions}
                        </Box>
                      </TableCell>
                    </TableRow>
                  </TableHead>
                  <TableBody>
                    {draft?.id === null ? (
                      <TableRow>
                        {editorCells(true)}
                        <TableCell align="right">—</TableCell>
                        <TableCell />
                        <TableCell>{editorActions}</TableCell>
                      </TableRow>
                    ) : null}
                    {shown.map((row) => {
                      const isEditing = draft?.id === row.id;
                      const twin = bareTwin(row.id, reachableIds);
                      const dated = datedByBase.get(row.id);
                      return (
                        <TableRow key={row.id} hover>
                          {isEditing ? (
                            editorCells(false)
                          ) : (
                            <>
                              <IdCell t={t} id={row.id} twin={twin} dated={dated} />
                              <PriceCells t={t} row={row} />
                            </>
                          )}
                          <Above200kCell t={t} row={row} />
                          <StateCell t={t} row={row} />
                          <TableCell align="right" sx={{ whiteSpace: 'nowrap' }}>
                            {isEditing ? (
                              editorActions
                            ) : (
                              <RowActions
                                t={t}
                                row={row}
                                disabled={editing}
                                register={registerEditButton}
                                onEdit={() => setDraft(draftFor(row))}
                                onRemove={() => stage(row.id, null)}
                              />
                            )}
                          </TableCell>
                        </TableRow>
                      );
                    })}
                    {shown.length === 0 && draft?.id !== null ? (
                      <TableRow>
                        <TableCell colSpan={8} align="center">
                          {t.settingsPriceBrowserEmpty}
                        </TableCell>
                      </TableRow>
                    ) : null}
                  </TableBody>
                </Table>
              </TableContainer>
            ) : null}
            <Pager
              t={t}
              count={visible.length}
              page={Math.min(page, lastPage)}
              editing={editing}
              onPage={setPage}
            />
          </Stack>
        </DialogContent>
        <DialogActions>
          {summaryText ? (
            <Typography variant="body2" aria-live="polite" sx={{ mr: 'auto', ml: 1 }}>
              {summaryText}
            </Typography>
          ) : null}
          <Button type="button" color="secondary" disabled={busy} onClick={requestClose}>
            {unsaved ? t.cancel : t.settingsPriceBrowserClose}
          </Button>
          <Button
            type="button"
            variant="contained"
            disabled={!dirty || busy || editing || models === null}
            onClick={() => void save()}
          >
            {t.save}
          </Button>
        </DialogActions>
      </Dialog>
      <ConfirmDialog
        open={confirmDiscard}
        title={t.settingsPriceBrowserDiscardTitle}
        confirmLabel={t.settingsPriceBrowserDiscard}
        cancelLabel={t.cancel}
        onCancel={() => setConfirmDiscard(false)}
        onConfirm={() => {
          setConfirmDiscard(false);
          onClose();
        }}
      />
      <ConfirmDialog
        open={confirmClear}
        title={t.settingsPriceBrowserClearOverridesTitle}
        body={t.settingsPriceBrowserClearOverridesBody}
        confirmLabel={t.settingsPriceBrowserClearOverrides}
        cancelLabel={t.cancel}
        onCancel={() => setConfirmClear(false)}
        onConfirm={() => void clearStoredOverrides()}
      />
    </>
  );
}
