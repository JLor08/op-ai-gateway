// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { Box, IconButton } from '@mui/material';
import ContentCopyIcon from '@mui/icons-material/ContentCopy';

export function CurlRow({
  command,
  copyLabel,
  testId,
}: Readonly<{
  command: string;
  copyLabel: string;
  testId?: string;
}>) {
  return (
    <Box sx={{ display: 'flex', alignItems: 'center', gap: 1, minWidth: 0 }}>
      <Box
        data-testid={testId}
        component="pre"
        sx={{
          flexGrow: 1,
          minWidth: 0,
          m: 0,
          overflowX: 'auto',
          p: 1,
          bgcolor: 'action.hover',
          borderRadius: 1,
        }}
      >
        <code>{command}</code>
      </Box>
      <IconButton
        size="small"
        aria-label={copyLabel}
        onClick={() => navigator.clipboard?.writeText(command)}
      >
        <ContentCopyIcon fontSize="small" />
      </IconButton>
    </Box>
  );
}
