// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import { Box, Button, Typography } from '@mui/material';
import { PortalApiError } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { formatDate, formatPortalError } from './shared/format';
import { Panel } from './shared/Panel';
import { SelectField } from './shared/SelectField';
import { CurlRow } from './shared/CurlRow';
import { detectClientTarget, pickTarget, targetKey, targetLabel } from './shared/downloadTargets';
import { useToast } from './shared/ToastProvider';
import { useLatestFetch } from './shared/useLatestFetch';

// Terminal download commands (pure). The portal never holds a plaintext token,
// so the commands read it hidden at run time: it stays out of the shell
// history and out of every process's argv. POSIX: `stty -echo` + `read -r`
// work in bash and zsh alike (zsh's `read` has no `-p`); `printf` is a
// builtin in both and curl reads the header from stdin (`-H @-`). The
// subshell scopes T, so the interactive shell never holds the token, and
// `&&` runs the program only after every download succeeded.
// PowerShell: Read-Host -AsSecureString, header only in $h. The script block
// `& { … }` is the subshell's counterpart: it scopes $s, $h and both
// preferences, so the session keeps none of them, and its
// $ErrorActionPreference='Stop' makes a failed iwr (401, 404, network) end the
// block before .\gateway-connect.exe runs (a `;` alone would run it anyway,
// possibly an older copy from an earlier download). Works in Windows
// PowerShell 5.1 and PowerShell 7.
// Without a gateway URL there is no config to download.
function connectCommand(base: string, target: { os: string; arch: string }, withConfig: boolean) {
  const key = targetKey(target);
  const root = `${base}/api/connect/v1/download`;
  if (target.os === 'windows') {
    const iwr = (path: string, out: string) =>
      `iwr -UseBasicParsing -Headers $h ${root}/${path} -OutFile ${out}; `;
    return (
      "& { $ErrorActionPreference='Stop'; $ProgressPreference='SilentlyContinue'; " +
      "$s=Read-Host 'API-Token' -AsSecureString; " +
      "$h=@{Authorization='Bearer '+[Net.NetworkCredential]::new('',$s).Password}; " +
      iwr(key, 'gateway-connect.exe') +
      (withConfig ? iwr('config', 'gateway-connect.json') : '') +
      String.raw`.\gateway-connect.exe }`
    );
  }
  const curl = (path: string, out: string) =>
    String.raw`printf 'Authorization: Bearer %s\n' "$T" | curl -fL -H @- ${root}/${path} -o ${out} && `;
  return (
    "(printf 'API-Token: '; stty -echo; read -r T; stty echo; echo; " +
    curl(key, 'gateway-connect') +
    (withConfig ? curl('config', 'gateway-connect.json') : '') +
    'chmod +x gateway-connect) && ./gateway-connect'
  );
}

// The name a browser download of the program is saved as: the hints and the
// user guide refer to it, whatever the manifest's per-target filename.
function programFilename(target: { os: string }) {
  return target.os === 'windows' ? 'gateway-connect.exe' : 'gateway-connect';
}

function saveBlob(blob: Blob, filename: string) {
  const url = URL.createObjectURL(blob);
  const a = document.createElement('a');
  a.href = url;
  a.download = filename;
  a.click();
  setTimeout(() => URL.revokeObjectURL(url), 0);
}

export function ConnectAppsSection({
  t,
  api,
}: Readonly<{
  t: Translation;
  api: Pick<PortalApi, 'connectBinaries' | 'downloadConnectBinary' | 'downloadConnectConfig'>;
}>) {
  const { showError } = useToast();
  const manifestFetch = useLatestFetch(() => api.connectBinaries(), [api]);
  const manifest = manifestFetch.data;
  const [selectedTarget, setSelectedTarget] = useState('');
  useEffect(() => {
    const list = manifest?.binaries ?? [];
    if (list.length === 0) return;
    setSelectedTarget(pickTarget(detectClientTarget(navigator), list));
  }, [manifest]);

  const selected = manifest?.binaries.find((b) => targetKey(b) === selectedTarget);
  const base = manifest?.gateway_url || window.location.origin;

  async function downloadProgram() {
    if (!selected) return;
    try {
      saveBlob(await api.downloadConnectBinary(targetKey(selected)), programFilename(selected));
    } catch (err) {
      showError(formatPortalError(err, t));
    }
  }
  async function downloadConfig() {
    try {
      saveBlob(await api.downloadConnectConfig(), 'gateway-connect.json');
    } catch (err) {
      showError(formatPortalError(err, t));
    }
  }

  const forbidden =
    manifestFetch.error instanceof PortalApiError && manifestFetch.error.status === 403;
  const isMac = selected?.os === 'darwin';
  const commandBlock = selected && (
    <Box sx={{ display: 'grid', gap: 1, minWidth: 0 }}>
      <Typography variant="caption" color="text.secondary">
        {t.connectTerminalLabel}
      </Typography>
      <CurlRow
        command={connectCommand(base, selected, Boolean(manifest?.gateway_url))}
        copyLabel={t.agentDownloadCopyCurl}
        testId="connect-curl"
      />
    </Box>
  );
  const browserBlock = selected && manifest && (
    <Box sx={{ display: 'flex', gap: 1, flexWrap: 'wrap', alignItems: 'center' }}>
      <Button
        size="small"
        variant={isMac ? 'outlined' : 'contained'}
        onClick={() => void downloadProgram()}
      >
        {t.connectDownloadProgram}
      </Button>
      {manifest.gateway_url && (
        <Button size="small" variant="outlined" onClick={() => void downloadConfig()}>
          {t.connectDownloadConfig}
        </Button>
      )}
      <Typography variant="caption" color="text.secondary" title={selected.sha256}>
        {t.agentDownloadChecksum}: {selected.sha256.slice(0, 12)}… ·{' '}
        {Math.round(selected.size / 1048576)} MB
      </Typography>
    </Box>
  );

  if (forbidden) return null;

  return (
    <Box sx={{ mt: 3 }}>
      <Panel titleId="connect-apps-title" title={t.connectHeading} subtitle={t.connectIntro}>
        {manifestFetch.status === 'error' && (
          <Typography variant="body2" color="error">
            {formatPortalError(manifestFetch.error, t)}
          </Typography>
        )}
        {(manifestFetch.status === 'idle' || manifestFetch.status === 'loading') && (
          <Typography variant="body2" color="text.secondary">
            {t.loading}
          </Typography>
        )}
        {manifestFetch.status === 'ok' && manifest?.binaries.length === 0 && (
          <Typography variant="body2" color="text.secondary">
            {t.connectEmpty}
          </Typography>
        )}
        {manifest && manifest.binaries.length > 0 && (
          <Box sx={{ display: 'grid', gap: 1.5, gridTemplateColumns: 'minmax(0, 1fr)' }}>
            <Typography variant="caption" color="text.secondary">
              {t.agentDownloadVersion}: {manifest.version} · {formatDate(manifest.built_at, '')}
            </Typography>
            <SelectField
              id="connect-system"
              label={t.agentDownloadSelectSystem}
              value={selectedTarget}
              onChange={(e) => setSelectedTarget(e.target.value)}
            >
              {manifest.binaries.map((b) => (
                <option key={targetKey(b)} value={targetKey(b)}>
                  {targetLabel(b)}
                </option>
              ))}
            </SelectField>
            {isMac ? (
              <>
                {commandBlock}
                <Typography variant="caption" color="text.secondary">
                  {t.macGatekeeperHint(programFilename(selected))}
                </Typography>
                {browserBlock}
              </>
            ) : (
              <>
                {browserBlock}
                {commandBlock}
              </>
            )}
            {!manifest.gateway_url && (
              <Typography variant="caption" color="text.secondary">
                {t.connectNoGatewayUrl}
              </Typography>
            )}
            {selected?.os === 'windows' && (
              <Typography variant="caption" color="text.secondary">
                {t.connectWindowsHint}
              </Typography>
            )}
            <Typography variant="caption" color="text.secondary">
              {t.connectQuitHint}
            </Typography>
          </Box>
        )}
      </Panel>
    </Box>
  );
}
