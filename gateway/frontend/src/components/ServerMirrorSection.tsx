// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// An AI server's mirror: its profile and container access (admins assign
// them), whether the agent holds its read key (admins rotate it), the
// forwarder's state per source, the generated client config per target, the
// system setup per target with an out-of-date one highlighted, the setup
// command per target exactly as the gateway renders it (already
// shell-quoted, never rebuilt here), and the index URL containers pass while
// container access is on.

import { useCallback, useEffect, useState } from 'react';
import {
  Alert,
  Box,
  Button,
  Checkbox,
  FormControlLabel,
  Stack,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableRow,
  Typography,
} from '@mui/material';
import AutorenewIcon from '@mui/icons-material/Autorenew';
import type { MirrorProfile, PortalServer, ServerMirror } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { formatDate, formatPortalError } from './shared/format';
import { Panel } from './shared/Panel';
import { SelectField } from './shared/SelectField';
import { ConfirmDialog } from './shared/ConfirmDialog';
import { CurlRow } from './shared/CurlRow';
import { StatusChip } from './shared/StatusChip';
import { mirrorCodeLabel, mirrorStateLabel, mirrorStateStatus } from './mirror/mirrorStates';

export type ServerMirrorApi = Pick<
  PortalApi,
  'getServerMirror' | 'putServerMirror' | 'rotateServerMirrorKey' | 'listMirrorProfiles'
>;

// The environment a container on the Docker bridge passes, one NAME=value
// per line (an env file): the agent derives it from the same source as the
// host's environment, with the bridge address. Empty when the forwarder is
// not reachable from containers.
export function containerEnv(m: ServerMirror): string[] {
  if (!m.container_access) return [];
  return m.client?.container_env ?? [];
}

// keyHeldLabel is the key-held chip text: unknown until the agent reported.
function keyHeldLabel(client: ServerMirror['client'], t: Translation): string {
  if (!client) return t.mirrorStateUnknown;
  return client.key_held ? t.mirrorYes : t.mirrorNo;
}

export function ServerMirrorSection({
  t,
  api,
  server,
  isSystemAdmin,
}: Readonly<{
  t: Translation;
  api: ServerMirrorApi;
  server: Pick<PortalServer, 'id' | 'name'>;
  isSystemAdmin: boolean;
}>) {
  const [mirror, setMirror] = useState<ServerMirror | null>(null);
  const [error, setError] = useState('');
  const [profiles, setProfiles] = useState<MirrorProfile[]>([]);
  const [listError, setListError] = useState('');
  const [profileId, setProfileId] = useState('');
  const [containers, setContainers] = useState(false);
  const [busy, setBusy] = useState(false);
  const [rotating, setRotating] = useState(false);
  const [notice, setNotice] = useState('');

  const apply = useCallback((m: ServerMirror) => {
    setMirror(m);
    setProfileId(m.profile_id ?? '');
    setContainers(m.container_access);
  }, []);

  const load = useCallback(async () => {
    try {
      apply(await api.getServerMirror(server.id));
      setError('');
    } catch (err) {
      setError(formatPortalError(err, t));
    }
  }, [api, server.id, t, apply]);

  useEffect(() => {
    void load();
  }, [load]);

  useEffect(() => {
    if (!isSystemAdmin) return;
    let live = true;
    api
      .listMirrorProfiles()
      .then((list) => live && setProfiles(list))
      .catch((err) => {
        if (!live) return;
        setProfiles([]);
        setListError(t.mirrorListLoadFailed(formatPortalError(err, t)));
      });
    return () => {
      live = false;
    };
  }, [api, isSystemAdmin, t]);

  const save = async () => {
    setBusy(true);
    try {
      apply(
        await api.putServerMirror(server.id, {
          profile_id: profileId === '' ? null : profileId,
          container_access: profileId !== '' && containers,
        }),
      );
      setError('');
      setNotice(t.mirrorServerSaved);
    } catch (err) {
      setError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  };

  const rotate = async () => {
    setRotating(false);
    try {
      await api.rotateServerMirrorKey(server.id);
      setNotice(t.mirrorServerKeyRotated);
      await load();
    } catch (err) {
      setError(formatPortalError(err, t));
    }
  };

  if (!mirror) {
    return (
      <Panel titleId="server-mirror-heading" title={t.mirrorServerTitle(server.name)}>
        {error ? (
          <Alert severity="error">{error}</Alert>
        ) : (
          <Typography>{t.mirrorLoading}</Typography>
        )}
      </Panel>
    );
  }

  const client = mirror.client;
  const envLines = containerEnv(mirror);
  const sources = client?.sources ?? [];
  const config = client?.config ?? [];
  const setup = client?.setup ?? [];

  return (
    <Panel titleId="server-mirror-heading" title={t.mirrorServerTitle(server.name)}>
      <Stack spacing={2}>
        {error && <Alert severity="error">{error}</Alert>}
        {listError && <Alert severity="error">{listError}</Alert>}
        {notice && (
          <Alert severity="success" onClose={() => setNotice('')}>
            {notice}
          </Alert>
        )}
        {!mirror.declared && <Alert severity="info">{t.mirrorServerNotDeclared}</Alert>}

        {isSystemAdmin ? (
          <Stack direction="row" spacing={2} sx={{ alignItems: 'center', flexWrap: 'wrap' }}>
            <SelectField
              id="server-mirror-profile"
              label={t.mirrorServerProfile}
              value={profileId}
              onChange={(e) => setProfileId(e.target.value)}
              sx={{ minWidth: 240 }}
            >
              <option value="">{t.mirrorServerNoProfile}</option>
              {profiles.map((p) => (
                <option key={p.id} value={p.id}>
                  {p.name}
                </option>
              ))}
              {mirror.profile_id && !profiles.some((p) => p.id === mirror.profile_id) && (
                <option value={mirror.profile_id}>{mirror.profile_name}</option>
              )}
            </SelectField>
            <FormControlLabel
              control={
                <Checkbox
                  checked={profileId !== '' && containers}
                  disabled={profileId === ''}
                  onChange={(e) => setContainers(e.target.checked)}
                />
              }
              label={t.mirrorServerContainerAccess}
            />
            <Button variant="contained" onClick={() => void save()} disabled={busy}>
              {t.mirrorSave}
            </Button>
          </Stack>
        ) : (
          <Typography variant="body2" data-testid="server-mirror-assignment">
            {t.mirrorServerProfile}: {mirror.profile_name || t.mirrorServerNoProfile}
            {' · '}
            {t.mirrorServerContainerAccess}: {mirror.container_access ? t.mirrorYes : t.mirrorNo}
          </Typography>
        )}
        {isSystemAdmin && <Typography variant="caption">{t.mirrorServerContainerHelp}</Typography>}

        {mirror.no_network_path.map((name) => (
          <Alert key={name} severity="warning">
            {`${name}: ${mirrorCodeLabel('mirror.no_network_path', t)}`}
          </Alert>
        ))}

        <Stack direction="row" spacing={1} sx={{ alignItems: 'center', flexWrap: 'wrap' }}>
          <Typography variant="body2">{t.mirrorServerKeyHeld}:</Typography>
          <StatusChip
            status={client?.key_held ? 'active' : 'standby'}
            label={keyHeldLabel(client, t)}
          />
          {mirror.key_created_at && (
            <Typography variant="body2" color="text.secondary">
              {t.mirrorServerKeyIssued(formatDate(mirror.key_created_at, '-'))}
            </Typography>
          )}
          {isSystemAdmin && mirror.key_created_at && (
            <Button size="small" startIcon={<AutorenewIcon />} onClick={() => setRotating(true)}>
              {t.mirrorServerRotateKey}
            </Button>
          )}
        </Stack>
        {client && (
          <Typography variant="body2">
            {t.mirrorServerForwarder(client.port)}{' '}
            {client.listening ? t.mirrorServerListening : t.mirrorServerNotListening}
          </Typography>
        )}

        {sources.length > 0 && (
          <Table size="small" aria-label={t.mirrorServerSources}>
            <TableHead>
              <TableRow>
                <TableCell>{t.mirrorColName}</TableCell>
                <TableCell>{t.mirrorColState}</TableCell>
                <TableCell>{t.mirrorServerActiveServer}</TableCell>
              </TableRow>
            </TableHead>
            <TableBody>
              {sources.map((s) => (
                <TableRow key={s.name}>
                  <TableCell>{s.name}</TableCell>
                  <TableCell>
                    <StatusChip
                      status={mirrorStateStatus(s.state)}
                      label={mirrorStateLabel(s.state, t)}
                    />
                  </TableCell>
                  <TableCell>{s.active_server_id || '-'}</TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}

        {config.length > 0 && (
          <Table size="small" aria-label={t.mirrorServerConfig}>
            <TableHead>
              <TableRow>
                <TableCell>{t.mirrorColTarget}</TableCell>
                <TableCell>{t.mirrorColState}</TableCell>
                <TableCell>{t.mirrorServerFiles}</TableCell>
              </TableRow>
            </TableHead>
            <TableBody>
              {config.map((c) => (
                <TableRow key={c.target}>
                  <TableCell>{c.target}</TableCell>
                  <TableCell>
                    <StatusChip
                      status={mirrorStateStatus(c.state)}
                      label={mirrorStateLabel(c.state, t)}
                    />
                  </TableCell>
                  <TableCell>
                    {(c.files ?? [])
                      .map((f) => `${f.name}: ${mirrorStateLabel(f.state, t)}`)
                      .join(', ') || '-'}
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}

        {setup.length > 0 && (
          <Table size="small" aria-label={t.mirrorServerSetup}>
            <TableHead>
              <TableRow>
                <TableCell>{t.mirrorColTarget}</TableCell>
                <TableCell>{t.mirrorColState}</TableCell>
                <TableCell>{t.mirrorServerSetupOptions}</TableCell>
              </TableRow>
            </TableHead>
            <TableBody>
              {setup.map((s) => {
                const outdated = s.state === 'outdated';
                return (
                  <TableRow
                    key={s.target}
                    data-testid={`server-mirror-setup-${s.target}`}
                    data-outdated={outdated ? 'true' : undefined}
                    sx={outdated ? { bgcolor: 'var(--watch-bg)' } : undefined}
                  >
                    <TableCell>{s.target}</TableCell>
                    <TableCell>
                      <StatusChip
                        status={mirrorStateStatus(s.state)}
                        label={mirrorStateLabel(s.state, t)}
                      />
                      {outdated && (
                        <Typography variant="caption" sx={{ display: 'block' }}>
                          {t.mirrorServerSetupOutdated}
                        </Typography>
                      )}
                    </TableCell>
                    <TableCell>
                      {s.state === 'absent'
                        ? '-'
                        : t.mirrorServerSetupRecorded(
                            s.port,
                            [
                              s.system_tools ? t.mirrorServerSetupSystemTools : '',
                              s.containers ? t.mirrorServerSetupContainers : '',
                            ]
                              .filter((x) => x !== '')
                              .join(', '),
                          )}
                    </TableCell>
                  </TableRow>
                );
              })}
            </TableBody>
          </Table>
        )}

        {mirror.setup_commands.length > 0 && (
          <Box>
            <Typography variant="subtitle2">{t.mirrorServerSetupCommands}</Typography>
            <Typography variant="body2" color="text.secondary" sx={{ mb: 1 }}>
              {t.mirrorServerSetupCommandsHelp}
            </Typography>
            <Stack spacing={1}>
              {mirror.setup_commands.map((c) => (
                <Box key={c.target}>
                  <Typography variant="caption">{c.target}</Typography>
                  <CurlRow
                    command={c.command}
                    copyLabel={t.mirrorCopyCommand(c.target)}
                    testId={`server-mirror-command-${c.target}`}
                  />
                </Box>
              ))}
            </Stack>
          </Box>
        )}
        {mirror.profile_id && mirror.declared && client && mirror.setup_commands.length === 0 && (
          <Typography variant="body2" color="text.secondary">
            {t.mirrorServerNoSetupCommands}
          </Typography>
        )}

        {envLines.length > 0 && (
          <Box>
            <Typography variant="subtitle2">{t.mirrorServerContainerEnv}</Typography>
            <CurlRow
              command={envLines.join('\n')}
              copyLabel={t.mirrorCopyContainerEnv}
              testId="server-mirror-container-env"
            />
          </Box>
        )}
      </Stack>

      <ConfirmDialog
        open={rotating}
        title={t.mirrorServerRotateKey}
        body={t.mirrorServerRotateKeyBody}
        confirmLabel={t.mirrorServerRotateKey}
        cancelLabel={t.cancel}
        onConfirm={() => void rotate()}
        onCancel={() => setRotating(false)}
      />
    </Panel>
  );
}
