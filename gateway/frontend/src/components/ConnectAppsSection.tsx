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

const TOKEN_PLACEHOLDER = '<API-TOKEN>';

// Terminal download commands (pure). The portal never holds a plaintext token,
// so the placeholder is always literal text.
function connectCommand(base: string, target: { os: string; arch: string }) {
  const key = targetKey(target);
  const root = `${base}/api/connect/v1/download`;
  if (target.os === 'windows') {
    return `$h=@{Authorization='Bearer ${TOKEN_PLACEHOLDER}'}; iwr -Headers $h ${root}/${key} -OutFile gateway-connect.exe; iwr -Headers $h ${root}/config -OutFile gateway-connect.json; .\\gateway-connect.exe`;
  }
  const auth = `-H "Authorization: Bearer ${TOKEN_PLACEHOLDER}"`;
  return `curl -fL ${auth} ${root}/${key} -o gateway-connect && curl -fL ${auth} ${root}/config -o gateway-connect.json && chmod +x gateway-connect && ./gateway-connect`;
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
      saveBlob(await api.downloadConnectBinary(targetKey(selected)), selected.filename);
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
        command={connectCommand(base, selected)}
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
        {manifestFetch.status === 'ok' && manifest && manifest.binaries.length === 0 && (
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
                  {t.macGatekeeperHint('gateway-connect')}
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
