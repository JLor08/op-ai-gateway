// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { Fragment, useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from 'react';
import {
  Box,
  Button,
  CircularProgress,
  Collapse,
  IconButton,
  Table,
  TableBody,
  TableCell,
  TableContainer,
  TableHead,
  TableRow,
  Tooltip,
  Typography,
} from '@mui/material';
import KeyboardArrowDown from '@mui/icons-material/KeyboardArrowDown';
import KeyboardArrowRight from '@mui/icons-material/KeyboardArrowRight';
import {
  PortalApiError,
  type ActivityQuery,
  type CompareModel,
  type UsageEvent,
  type UsageGroupRow,
} from '../api';
import type { MessageKey, PortalApi, Translation } from './shared/types';
import { formatCost, formatUsd, type CurrencyUnit } from '../currency';
import { aggregateCostTooltip, combinedCostEur, joinCostParts, markEstimate } from '../vendorCost';
import { formatEnergyWh } from './StatTiles';
import { isTokenMetered } from './billingUnit';
import { TokenAggregateValue } from './TokenAggregateValue';
import { CompareCostCell } from './CompareCostCell';
import { COMPARE_MODEL_UNKNOWN } from './useActivityData';
import { SettingsMenu } from './SettingsMenu';
import { useColumnSettings } from './shared/useColumnSettings';
import { ServerLabelText } from './shared/ServerLabelText';
import { dimLabel } from './GroupByChainBuilder';

// Members shown per page inside an expanded group.
const MEMBER_LIMIT = 25;

// Configurable metric columns of the aggregate group table (the leading expand
// chevron + the group-label cell are structural and always shown). Mirrors the
// tile/table catalogues: a fixed id list + i18n label key + right/left align +
// default visibility; declaration order IS the default order. Cache-Write is the
// only column hidden by default — Cached is shown (per the feature request).
type GroupColId =
  | 'count'
  | 'error_count'
  | 'non_token_requests'
  | 'input_tokens'
  | 'output_tokens'
  | 'total_tokens'
  | 'cached_tokens'
  | 'cache_write_tokens'
  | 'energy_wh'
  | 'cost_eur'
  | 'compare_cost'
  | 'span';

type GroupColDef = {
  id: GroupColId;
  // MessageKey, not string: a plain `string` here let the non_token_requests
  // column ship with a labelKey that named the BILLING-UNIT label, so a count of
  // requests was headed "Abrechnungseinheit" and neither the compiler nor a test
  // could see it. Typing it like ColumnDef.labelKey in activityColumns.ts makes
  // a wrong-but-existing key at least a key the reader can check, and a
  // misspelled one a build error.
  labelKey: MessageKey;
  align: 'left' | 'right';
  defaultVisible: boolean;
};

const GROUP_COLUMNS: GroupColDef[] = [
  { id: 'count', labelKey: 'activityGroupCount', align: 'right', defaultVisible: true },
  { id: 'error_count', labelKey: 'activityErrorCount', align: 'right', defaultVisible: true },
  // How many of the group's requests are NOT token-metered (#70). Hidden by
  // default -- it is the denominator behind the token cells' three states, not a
  // metric operators asked for; switching it on is how they see the excluded
  // count as a column instead of only in a tooltip.
  {
    id: 'non_token_requests',
    labelKey: 'activityColNonTokenRequests',
    align: 'right',
    defaultVisible: false,
  },
  // Token block order (per request): Tokens, Prompt, Cached, Cache-Write (hidden), Generiert.
  { id: 'total_tokens', labelKey: 'tableTokens', align: 'right', defaultVisible: true },
  { id: 'input_tokens', labelKey: 'activityColInput', align: 'right', defaultVisible: true },
  { id: 'cached_tokens', labelKey: 'activityColCached', align: 'right', defaultVisible: true },
  {
    id: 'cache_write_tokens',
    labelKey: 'activityColCacheWrite',
    align: 'right',
    defaultVisible: false,
  },
  { id: 'output_tokens', labelKey: 'activityColOutput', align: 'right', defaultVisible: true },
  { id: 'energy_wh', labelKey: 'activityEnergyTile', align: 'right', defaultVisible: true },
  { id: 'cost_eur', labelKey: 'activityColCostEur', align: 'right', defaultVisible: true },
  // Gated like the table's compare_cost column: shown only while a compare model is set.
  { id: 'compare_cost', labelKey: 'activityColCompareCost', align: 'right', defaultVisible: true },
  { id: 'span', labelKey: 'activityGroupSpan', align: 'left', defaultVisible: true },
];

// Stable module-level defaults for useColumnSettings (an inline literal would
// churn identity every render). Mirrors DEFAULT_TILE_ORDER/DEFAULT_HIDDEN_TILES.
const DEFAULT_GROUP_ORDER: GroupColId[] = GROUP_COLUMNS.map((c) => c.id);
const DEFAULT_GROUP_HIDDEN: GroupColId[] = GROUP_COLUMNS.filter((c) => !c.defaultVisible).map(
  (c) => c.id,
);

// Maps a group-by dimension to the exact-filter param(s) the list endpoint needs
// to fetch that group's member requests. The list endpoint accepts the *_exact
// filters + the existing user_id/token_id/scope params; the extra keys ride the
// ActivityQuery open index signature (they aren't named fields).
function exactFilter(groupBy: string, key: string): ActivityQuery {
  // An empty key is the "(no value)" bucket (e.g. token-less rows, session-less
  // requests). buildQueryString drops params whose value is "", so the empty key
  // is encoded with a sentinel the backend maps back to an empty-value match:
  // token reuses the existing __none__ sentinel; session/server/model use __empty__.
  switch (groupBy) {
    case 'session':
      return { session_id_exact: key === '' ? '__empty__' : key };
    case 'server':
      return { server_exact: key === '' ? '__empty__' : key };
    case 'user':
      // Grouping by user is admin-only; the list must span all users for the pick.
      // KNOWN LIMIT: an empty user_id group can't be expanded exactly (rare/never in practice).
      return { user_id: key, scope: 'all' };
    case 'token':
      return { token_id: key === '' ? '__none__' : key };
    case 'model':
      return { model_exact: key === '' ? '__empty__' : key };
    case 'service':
      // No sentinel: the backend's service filter (HasServiceFilter) already
      // treats an empty value as "rows with no service attribution" — but
      // buildQueryString drops a "" param, so expanding the EMPTY-key group
      // (usage not attributed to any service) sends no filter at all and
      // shows every in-scope row instead. Mirrors the "user" dimension's
      // accepted known limit (an empty group can't be expanded exactly).
      return { service_id: key };
    case 'project':
      // Mirrors "session"/"server"/"model": the backend's ProjectIDExact takes
      // the __empty__ sentinel to mean "no project attribution" (spec:
      // 2026-08-08-projects-design.md §7 — UsageQuery.ProjectIDExact +
      // HasProjectIDExact, parseUsageQuery's __empty__ handling).
      return { project_id_exact: key === '' ? '__empty__' : key };
    default:
      return {};
  }
}

export type ActivityGroupsProps = {
  t: Translation;
  api: Pick<PortalApi, 'activity' | 'usageGroups'>;
  // The current ActivityQuery memo (scope + range + time + all column filters).
  // group_by is added by this component when fetching the aggregate rows.
  query: ActivityQuery;
  // Ordered dimension chain; chain[level] is grouped at this level. A level below
  // the last renders a nested ActivityGroups; the last expands to member requests.
  chain: string[];
  level?: number;
  showSettings?: boolean;
  costUnit: CurrencyUnit;
  currencyFactor: number;
  timeDisplay: 'absolute' | 'relative';
  // The compare model ('' = off) behind the compare_cost column, its price-table entry
  // (for the tooltip), and the callback for a model the backend calls unknown.
  compareModel?: string;
  compareModelInfo?: CompareModel;
  onCompareModelUnknown?: () => void;
};

export function ActivityGroups({
  t,
  api,
  query,
  chain,
  level = 0,
  showSettings = true,
  costUnit,
  currencyFactor,
  timeDisplay,
  compareModel = '',
  compareModelInfo,
  onCompareModelUnknown,
}: Readonly<ActivityGroupsProps>) {
  const groupBy = chain[level] ?? '';
  const isLastLevel = level >= chain.length - 1;

  // Stabilize the query object's IDENTITY by deep-value (not just by reference).
  // An ancestor re-render (e.g. Activity.tsx's 1s relative-time ticker) recreates
  // a fresh `{ ...query, ...exactFilter(...) }` object for every open nested
  // child on every tick; without this, the fetch effects below (which depend on
  // `query` by identity) would refire every tick — flickering + collapsing any
  // deeper expansion. A deep-equal query from an ancestor re-render keeps the
  // SAME `stableQuery` identity, so the effects don't refire.
  const queryKey = JSON.stringify(query);
  // eslint-disable-next-line react-hooks/exhaustive-deps
  const stableQuery = useMemo(() => query, [queryKey]);

  const [rows, setRows] = useState<UsageGroupRow[] | null>(null);
  const [openKey, setOpenKey] = useState<string | null>(null);

  // Per-user column visibility + order for the aggregate table, persisted at the
  // profile exactly like the usage-table columns / stat tiles. Stored raw and
  // reconciled at read time (guards against localStorage corruption + stale ids).
  const {
    order: colOrder,
    hidden: hiddenCols,
    visibleIds: visibleColIds,
    toggle: toggleCol,
    reorder: reorderCol,
    reset: resetCols,
  } = useColumnSettings<GroupColId>('activity.groups', DEFAULT_GROUP_ORDER, DEFAULT_GROUP_HIDDEN);
  const visibleCols = useMemo(() => {
    const byId = new Map(GROUP_COLUMNS.map((c) => [c.id, c]));
    return visibleColIds
      .filter((id) => id !== 'compare_cost' || compareModel !== '')
      .map((id) => byId.get(id) as GroupColDef);
  }, [visibleColIds, compareModel]);
  // The columns the settings menu offers: compare_cost only while a model is set.
  const settingsCols = useMemo(
    () => GROUP_COLUMNS.filter((c) => c.id !== 'compare_cost' || compareModel !== ''),
    [compareModel],
  );

  // Header text of a metric column: the compare-cost column names its model.
  function colLabel(c: GroupColDef): string {
    return c.id === 'compare_cost' ? t.activityColCompareCostModel(compareModel) : t[c.labelKey];
  }

  // The compare-cost cell of a group or member row.
  function compareCell(usd: number | null | undefined, estimated: boolean | undefined): ReactNode {
    return (
      <CompareCostCell
        t={t}
        usd={usd}
        estimated={estimated}
        modelId={compareModel}
        model={compareModelInfo}
        unit={costUnit}
        factor={currencyFactor}
      />
    );
  }

  // Member (expanded group) state; a single set since only one group is open.
  const [memberRows, setMemberRows] = useState<UsageEvent[]>([]);
  const [memberTotal, setMemberTotal] = useState(0);
  const [memberPages, setMemberPages] = useState(1);
  const [memberPage, setMemberPage] = useState(1);
  const [memberLoading, setMemberLoading] = useState(false);

  // Latest-wins guards (mirror Activity.tsx): only the newest fetch commits, so a
  // slow response can't clobber a newer one.
  const onCompareModelUnknownRef = useRef(onCompareModelUnknown);
  onCompareModelUnknownRef.current = onCompareModelUnknown;
  const reqIdRef = useRef(0);
  const memberReqIdRef = useRef(0);

  function timeCell(iso: string): string {
    if (!iso) return '-';
    if (timeDisplay === 'relative')
      return t.activityRelativeTime((Date.now() - new Date(iso).getTime()) / 1000);
    return new Date(iso).toLocaleString();
  }

  function groupLabel(row: UsageGroupRow): string {
    if (groupBy === 'token' && row.key === '') return t.activityGroupTokenNone;
    // An empty service key means the usage was NOT attributed to any Service
    // Account (ordinary user-token/session usage) — the backend echoes an empty
    // key_label for this case (portal.usageGroupLabel), so label it explicitly.
    if (groupBy === 'service' && row.key === '') return t.activityGroupServiceNone;
    // Mirrors the service case: an empty project key means the usage was NOT
    // attributed to any project (backend's usageGroupLabel returns "" as-is
    // for an empty key, same as service/token).
    if (groupBy === 'project' && row.key === '') return t.activityGroupProjectNone;
    return row.key_label || row.key;
  }

  // '' already means "token-metered" on the wire, so a GROUP needs a third state
  // the unit field cannot carry. non_token_requests supplies it as a count:
  // none, all, or some -- and in the "some" case the sum is genuinely correct
  // for the token-metered subset, so it is shown WITH a marker rather than
  // suppressed. TokenAggregateValue is the one carrier of that rule and of the
  // tooltips that explain it, shared with the stat tiles, the Dashboard tile and
  // the project rollups.
  function groupTokenCell(row: UsageGroupRow, value: number): ReactNode {
    return (
      <TokenAggregateValue
        value={value}
        nonTokenRequests={row.non_token_requests}
        totalRequests={row.count}
        t={t}
      />
    );
  }

  // Rendered content of a configurable metric cell for a group row.
  function groupCostCell(row: UsageGroupRow): ReactNode {
    const text = markEstimate(
      joinCostParts(
        formatCost(combinedCostEur(row.cost_eur, row.vendor_cost_eur), costUnit, currencyFactor),
        formatUsd(row.vendor_cost_usd),
      ),
      row.vendor_cost_estimated,
    );
    const tip = aggregateCostTooltip(
      t,
      {
        energyEur: row.cost_eur,
        vendorEur: row.vendor_cost_eur,
        vendorUsd: row.vendor_cost_usd,
        unpriced: row.vendor_unpriced_requests,
        estimated: row.vendor_cost_estimated,
      },
      costUnit,
      currencyFactor,
    );
    if (!tip) return text;
    return (
      <Tooltip title={<span style={{ whiteSpace: 'pre-line' }}>{tip}</span>}>
        <span aria-label={tip}>{text}</span>
      </Tooltip>
    );
  }

  function cellValue(id: GroupColId, row: UsageGroupRow): ReactNode {
    switch (id) {
      case 'count':
        return row.count;
      case 'error_count':
        return row.error_count;
      case 'non_token_requests':
        return row.non_token_requests;
      case 'input_tokens':
        return groupTokenCell(row, row.input_tokens);
      case 'output_tokens':
        return groupTokenCell(row, row.output_tokens);
      case 'total_tokens':
        return groupTokenCell(row, row.total_tokens);
      case 'cached_tokens':
        return groupTokenCell(row, row.cached_tokens);
      case 'cache_write_tokens':
        return groupTokenCell(row, row.cache_write_tokens);
      case 'energy_wh':
        return formatEnergyWh(row.energy_wh);
      case 'cost_eur':
        return groupCostCell(row);
      case 'compare_cost':
        return compareCell(row.compare_cost_usd, row.compare_cost_estimated);
      case 'span':
        return `${timeCell(row.first_at)} – ${timeCell(row.last_at)}`;
    }
  }

  // Column-settings menu, shown above the table in every state (loading/empty/data)
  // so the picker is always reachable. Reuses the generic SettingsMenu (the same
  // checkbox + drag-reorder + reset control the tiles use).
  const settingsBar = (
    <Box sx={{ display: 'flex', justifyContent: 'flex-end', mb: 1 }}>
      <SettingsMenu
        items={settingsCols.map((c) => ({ id: c.id, label: t[c.labelKey] }))}
        hidden={hiddenCols}
        order={colOrder}
        onToggle={toggleCol}
        onReorder={reorderCol}
        onReset={resetCols}
        buttonLabel={t.listColumns}
        title={t.listColumns}
        resetLabel={t.listColumnsReset}
        moveLeftLabel={t.listColumnMoveLeft}
        moveRightLabel={t.listColumnMoveRight}
      />
    </Box>
  );

  // Fetch the aggregate rows on query/groupBy change. Best-effort: an error just
  // clears the list (empty state), never throws to the page.
  useEffect(() => {
    const myId = ++reqIdRef.current;
    setRows(null);
    setOpenKey(null);
    void (async () => {
      try {
        const resp = await api.usageGroups({ ...stableQuery, group_by: groupBy });
        if (reqIdRef.current !== myId) return;
        setRows(resp.data);
      } catch (err) {
        if (reqIdRef.current !== myId) return;
        if (err instanceof PortalApiError && err.code === COMPARE_MODEL_UNKNOWN) {
          onCompareModelUnknownRef.current?.();
        }
        setRows([]);
      }
    })();
  }, [api, stableQuery, groupBy]);

  // Fetch the open group's member requests for the current inner page. Only on
  // the last level of the chain — an intermediate level renders a nested
  // ActivityGroups instead (see the Collapse branch below).
  useEffect(() => {
    if (openKey === null || !isLastLevel) return;
    const myId = ++memberReqIdRef.current;
    setMemberLoading(true);
    void (async () => {
      try {
        const resp = await api.activity({
          ...stableQuery,
          ...exactFilter(groupBy, openKey),
          page: memberPage,
          limit: MEMBER_LIMIT,
        });
        if (memberReqIdRef.current !== myId) return;
        setMemberRows(resp.data);
        setMemberTotal(resp.total);
        setMemberPages(resp.total_pages);
      } catch {
        if (memberReqIdRef.current !== myId) return;
        setMemberRows([]);
        setMemberTotal(0);
        setMemberPages(1);
      } finally {
        if (memberReqIdRef.current === myId) setMemberLoading(false);
      }
    })();
  }, [api, stableQuery, groupBy, openKey, memberPage, isLastLevel]);

  const toggle = useCallback((key: string) => {
    setOpenKey((cur) => (cur === key ? null : key));
    // Reset the inner pagination whenever a group is toggled (open or switch).
    setMemberRows([]);
    setMemberTotal(0);
    setMemberPages(1);
    setMemberPage(1);
  }, []);

  if (rows === null) {
    return (
      <>
        {showSettings && settingsBar}
        <Box sx={{ display: 'flex', justifyContent: 'center', py: 4 }}>
          <CircularProgress size={28} />
        </Box>
      </>
    );
  }

  if (rows.length === 0) {
    return (
      <>
        {showSettings && settingsBar}
        <Typography variant="body2" color="text.secondary" sx={{ py: 3, textAlign: 'center' }}>
          {t.activityEmpty}
        </Typography>
      </>
    );
  }

  // The last-level expanded row's member-request detail: a loading spinner,
  // an empty hint, or the member table + its own pager. Only ever rendered
  // for the single currently-open row (isLastLevel + openKey gate the caller).
  function memberDetailContent(): ReactNode {
    if (memberLoading && memberRows.length === 0) {
      return (
        <Box sx={{ display: 'flex', justifyContent: 'center', py: 2 }}>
          <CircularProgress size={20} />
        </Box>
      );
    }
    if (memberRows.length === 0) {
      return (
        <Typography variant="body2" color="text.secondary" sx={{ py: 1 }}>
          {t.activityEmpty}
        </Typography>
      );
    }
    return (
      <>
        <Table size="small">
          <TableHead>
            <TableRow>
              <TableCell>{t.tableModel}</TableCell>
              <TableCell>{t.tableHost}</TableCell>
              <TableCell align="right">{t.tableTokens}</TableCell>
              <TableCell align="right">{t.tableStatus}</TableCell>
              {compareModel !== '' && (
                <TableCell align="right">{t.activityColCompareCostModel(compareModel)}</TableCell>
              )}
              <TableCell>{t.activityColTime}</TableCell>
            </TableRow>
          </TableHead>
          <TableBody>
            {memberRows.map((m) => (
              <TableRow key={m.id}>
                <TableCell>{m.model}</TableCell>
                <TableCell>
                  <ServerLabelText row={m} t={t} fallback="-" />
                </TableCell>
                <TableCell align="right">
                  {isTokenMetered(m) ? (
                    m.total_tokens
                  ) : (
                    <Tooltip title={t.activityNotTokenMetered}>
                      <span>—</span>
                    </Tooltip>
                  )}
                </TableCell>
                <TableCell align="right">
                  {m.http_status || (m.status === 'error' ? t.no : t.yes)}
                </TableCell>
                {compareModel !== '' && (
                  <TableCell align="right">
                    {compareCell(m.compare_cost_usd, m.compare_cost_estimated)}
                  </TableCell>
                )}
                <TableCell>{timeCell(m.created_at)}</TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
        {memberPages > 1 && (
          <Box
            sx={{
              display: 'flex',
              alignItems: 'center',
              justifyContent: 'flex-end',
              gap: 1,
              mt: 1,
            }}
          >
            <Typography variant="caption" color="text.secondary">
              {memberPage} {t.listRangeOf} {memberPages} · {memberTotal} {t.listRowsSuffix}
            </Typography>
            <Button
              size="small"
              disabled={memberPage <= 1 || memberLoading}
              onClick={() => setMemberPage((p) => Math.max(1, p - 1))}
            >
              {t.activityPrevPage}
            </Button>
            <Button
              size="small"
              disabled={memberPage >= memberPages || memberLoading}
              onClick={() => setMemberPage((p) => p + 1)}
            >
              {t.activityNextPage}
            </Button>
          </Box>
        )}
      </>
    );
  }

  return (
    <>
      {showSettings && settingsBar}
      <TableContainer>
        <Table size="small" sx={{ minWidth: 720 }}>
          <TableHead>
            <TableRow>
              <TableCell sx={{ width: 40 }} />
              <TableCell>{dimLabel(t, groupBy)}</TableCell>
              {visibleCols.map((c) => (
                <TableCell key={c.id} align={c.align === 'right' ? 'right' : 'left'}>
                  {colLabel(c)}
                </TableCell>
              ))}
            </TableRow>
          </TableHead>
          <TableBody>
            {rows.map((row) => {
              const open = openKey === row.key;
              return (
                <Fragment key={row.key}>
                  <TableRow hover sx={{ cursor: 'pointer' }} onClick={() => toggle(row.key)}>
                    <TableCell sx={{ width: 40 }}>
                      <IconButton
                        size="small"
                        aria-label={groupLabel(row)}
                        onClick={(e) => {
                          e.stopPropagation();
                          toggle(row.key);
                        }}
                      >
                        {open ? (
                          <KeyboardArrowDown fontSize="small" />
                        ) : (
                          <KeyboardArrowRight fontSize="small" />
                        )}
                      </IconButton>
                    </TableCell>
                    <TableCell>{groupLabel(row)}</TableCell>
                    {visibleCols.map((c) => (
                      <TableCell key={c.id} align={c.align === 'right' ? 'right' : 'left'}>
                        {cellValue(c.id, row)}
                      </TableCell>
                    ))}
                  </TableRow>
                  <TableRow>
                    <TableCell
                      colSpan={visibleCols.length + 2}
                      sx={{ py: 0, borderBottom: open ? undefined : 'none' }}
                    >
                      <Collapse in={open} timeout="auto" unmountOnExit>
                        <Box sx={{ my: 1 }}>
                          {isLastLevel ? (
                            memberDetailContent()
                          ) : (
                            <ActivityGroups
                              t={t}
                              api={api}
                              query={{ ...stableQuery, ...exactFilter(groupBy, row.key) }}
                              chain={chain}
                              level={level + 1}
                              showSettings={false}
                              costUnit={costUnit}
                              currencyFactor={currencyFactor}
                              timeDisplay={timeDisplay}
                              compareModel={compareModel}
                              compareModelInfo={compareModelInfo}
                              onCompareModelUnknown={onCompareModelUnknown}
                            />
                          )}
                        </Box>
                      </Collapse>
                    </TableCell>
                  </TableRow>
                </Fragment>
              );
            })}
          </TableBody>
        </Table>
      </TableContainer>
    </>
  );
}
