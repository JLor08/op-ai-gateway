// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { Box, Tooltip } from '@mui/material';
import type { CompareModel } from '../api';
import type { CurrencyUnit } from '../currency';
import { compareCostTooltip, formatCompareCost } from '../vendorCost';
import type { Translation } from './shared/types';

// The "would have cost" cell of a row, a group or a member row: the compare cost
// in the chosen unit ("≈" when its cache split was simulated), with the model,
// its per-1M prices and the estimate note as tooltip. A missing value (no
// token-metered request) is a plain em dash without a tooltip.
export function CompareCostCell({
  t,
  usd,
  estimated,
  modelId,
  model,
  unit,
  factor,
}: Readonly<{
  t: Translation;
  usd: number | null | undefined;
  estimated: boolean | undefined;
  modelId: string;
  model: CompareModel | undefined;
  unit: CurrencyUnit;
  factor: number;
}>) {
  const text = formatCompareCost(usd, estimated, unit, factor);
  if (usd == null) return <>{text}</>;
  return (
    <Tooltip
      title={compareCostTooltip(t, modelId, model, estimated)}
      slotProps={{ tooltip: { sx: { whiteSpace: 'pre-line' } } }}
    >
      <Box component="span">{text}</Box>
    </Tooltip>
  );
}
