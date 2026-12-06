// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useRef, useState } from 'react';
import { Box, Button, FormHelperText, Stack } from '@mui/material';
import type { PriceListStatus } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { Field } from './shared/Field';
import { formatPortalError } from './shared/format';
import { Panel } from './shared/Panel';
import { PriceBrowserDialog } from './PriceBrowserDialog';
import { parsePriceRows } from './priceRows';

type PriceListApi = Pick<
  PortalApi,
  | 'getPriceList'
  | 'loadPriceList'
  | 'uploadPriceList'
  | 'resetPriceList'
  | 'updateSystemSettings'
  | 'getPriceListModels'
>;

function describeSource(t: Translation, s: PriceListStatus): string {
  const date = s.loaded_at.slice(0, 10);
  let source: string;
  switch (s.source) {
    case 'url':
      source = t.settingsPriceListSourceUrl(s.source_ref, date);
      break;
    case 'upload':
      source = t.settingsPriceListSourceUpload(s.source_ref, date);
      break;
    default:
      source = t.settingsPriceListSourceBuiltin(s.source_ref, date);
  }
  return `${source}, ${t.settingsPriceListModelCount(s.model_count)}`;
}

// The admin-managed vendor price list: shows what is active, loads a list from
// the stored source URL (only on click), takes an uploaded file, and resets to
// the built-in snapshot. Backend errors are shown as they come.
export function PriceListPanel({
  t,
  api,
  overrides,
  onOverridesSaved,
}: Readonly<{
  t: Translation;
  api: PriceListApi;
  // The stored vendor_model_price_overrides JSON; only counted here.
  overrides: string;
  // Called after the price browser saved, so the page can reload its settings.
  onOverridesSaved: () => void;
}>) {
  const [browserOpen, setBrowserOpen] = useState(false);
  const [status, setStatus] = useState<PriceListStatus | null>(null);
  const [urlDraft, setUrlDraft] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const fileInput = useRef<HTMLInputElement>(null);

  useEffect(() => {
    let live = true;
    api
      .getPriceList()
      .then((s) => {
        if (live) setStatus(s);
      })
      .catch((e: unknown) => {
        if (live) setError(formatPortalError(e, t));
      });
    return () => {
      live = false;
    };
    // The status is read once on mount; later changes come from the actions.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  async function run(action: () => Promise<PriceListStatus>) {
    setBusy(true);
    setError('');
    try {
      setStatus(await action());
      setUrlDraft(null);
    } catch (e) {
      setError(formatPortalError(e, t));
    } finally {
      setBusy(false);
    }
  }

  const overrideCount = parsePriceRows(overrides).length;
  const sourceUrl = urlDraft ?? status?.source_url ?? '';

  return (
    <Panel
      titleId="system-price-list-heading"
      title={t.settingsPriceListTitle}
      subtitle={t.settingsPriceListIntro}
    >
      <Stack spacing={2}>
        {status ? (
          <FormHelperText sx={{ ml: 0 }}>{describeSource(t, status)}</FormHelperText>
        ) : null}
        <Field
          id="system-price-list-url"
          label={t.settingsPriceListSourceUrlLabel}
          value={sourceUrl}
          onChange={(event) => setUrlDraft(event.target.value)}
          helperText={t.settingsPriceListSourceUrlHelp}
        />
        <Box sx={{ display: 'flex', gap: 1, flexWrap: 'wrap' }}>
          <Button
            variant="outlined"
            disabled={busy}
            onClick={() =>
              run(async () => {
                // "Load now" uses the stored URL: store an edited one first.
                if (urlDraft !== null && urlDraft.trim() !== (status?.source_url ?? '')) {
                  await api.updateSystemSettings({ pricing_source_url: urlDraft.trim() });
                }
                return api.loadPriceList();
              })
            }
          >
            {t.settingsPriceListLoad}
          </Button>
          <Button variant="outlined" disabled={busy} onClick={() => fileInput.current?.click()}>
            {t.settingsPriceListUpload}
          </Button>
          <Button
            variant="outlined"
            disabled={busy || status?.source === 'builtin'}
            onClick={() => run(() => api.resetPriceList())}
          >
            {t.settingsPriceListReset}
          </Button>
          <Button variant="outlined" disabled={busy} onClick={() => setBrowserOpen(true)}>
            {t.settingsPriceBrowserOpen}
          </Button>
          <input
            ref={fileInput}
            type="file"
            accept=".json,application/json"
            hidden
            data-testid="price-list-file"
            onChange={(event) => {
              const file = event.target.files?.[0];
              event.target.value = '';
              if (file) void run(() => api.uploadPriceList(file));
            }}
          />
        </Box>
        {overrideCount > 0 ? (
          <FormHelperText sx={{ ml: 0 }}>
            {t.settingsPriceBrowserOverrideCount(overrideCount)}
          </FormHelperText>
        ) : null}
        {error ? (
          <FormHelperText error role="alert" sx={{ ml: 0 }}>
            {error}
          </FormHelperText>
        ) : null}
      </Stack>
      <PriceBrowserDialog
        open={browserOpen}
        onClose={() => setBrowserOpen(false)}
        t={t}
        api={api}
        onSaved={onOverridesSaved}
      />
    </Panel>
  );
}
