// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The setup command per target exactly as the gateway renders it (already
// shell-quoted, never rebuilt here). A command with apt sources gets two
// toggles that only append flags; they are not persisted.

import { useState } from 'react';
import { Alert, Box, Checkbox, FormControlLabel, Stack, Typography } from '@mui/material';
import type { MirrorSetupCommand } from '../../api';
import type { Translation } from '../shared/types';
import { CurlRow } from '../shared/CurlRow';

// withAptToggles appends the apt toggles to a gateway-rendered command.
export function withAptToggles(
  command: string,
  exclusive: boolean,
  ignoreValidUntil: boolean,
): string {
  let out = command;
  if (exclusive) out += ' --exclusive';
  if (ignoreValidUntil) out += ' --apt-ignore-valid-until';
  return out;
}

function SetupCommandRow({
  t,
  command,
}: Readonly<{ t: Translation; command: MirrorSetupCommand }>) {
  const [exclusive, setExclusive] = useState(false);
  const [ignoreValidUntil, setIgnoreValidUntil] = useState(false);
  const helpId = `mirror-exclusive-help-${command.target}`;
  const toggles = command.apt_toggles === true;
  const shown = toggles
    ? withAptToggles(command.command, exclusive, ignoreValidUntil)
    : command.command;
  return (
    <Box>
      <Typography variant="caption">{command.target}</Typography>
      <CurlRow
        command={shown}
        copyLabel={t.mirrorCopyCommand(command.target)}
        testId={`server-mirror-command-${command.target}`}
      />
      {toggles && (
        <Stack>
          <FormControlLabel
            control={
              <Checkbox
                checked={exclusive}
                onChange={(e) => setExclusive(e.target.checked)}
                slotProps={{ input: { 'aria-describedby': helpId } }}
              />
            }
            label={t.mirrorSetupExclusive}
          />
          <Typography id={helpId} variant="caption" color="text.secondary">
            {t.mirrorSetupExclusiveHelp}
          </Typography>
          <FormControlLabel
            control={
              <Checkbox
                checked={ignoreValidUntil}
                onChange={(e) => setIgnoreValidUntil(e.target.checked)}
              />
            }
            label={t.mirrorSetupIgnoreValidUntil}
          />
          <Alert severity={ignoreValidUntil ? 'warning' : 'info'}>
            {t.mirrorSetupIgnoreValidUntilWarning}
          </Alert>
        </Stack>
      )}
      {command.docker_restart === true && (
        <Typography variant="body2" color="text.secondary">
          {t.mirrorSetupDockerRestart}
        </Typography>
      )}
    </Box>
  );
}

export function MirrorSetupCommands({
  t,
  commands,
}: Readonly<{ t: Translation; commands: MirrorSetupCommand[] }>) {
  if (commands.length === 0) return null;
  return (
    <Box>
      <Typography variant="subtitle2">{t.mirrorServerSetupCommands}</Typography>
      <Typography variant="body2" color="text.secondary" sx={{ mb: 1 }}>
        {t.mirrorServerSetupCommandsHelp}
      </Typography>
      <Stack spacing={1}>
        {commands.map((c) => (
          <SetupCommandRow key={c.target} t={t} command={c} />
        ))}
      </Stack>
    </Box>
  );
}
