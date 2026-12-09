// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useRef, useState } from 'react';
import {
  Alert,
  Box,
  Button,
  Checkbox,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  FormControlLabel,
  LinearProgress,
  Stack,
  Typography,
} from '@mui/material';
import {
  COPY_TARGET_NATIVE,
  type CopyJobResult,
  type CopyTarget,
  type CopyTargetRef,
  type StoragePackage,
} from '../api';
import type { PortalApi, Translation } from './shared/types';
import { formatChatRunErrorCode, formatPortalError } from './shared/format';
import { formatBytes } from './shared/formatBytes';

export type CopyPackageDialogProps = Readonly<{
  // The storage server the package lives on.
  serverId: string;
  pkg: StoragePackage;
  open: boolean;
  onClose: () => void;
  onDone: () => void;
  t: Translation;
  api: Pick<PortalApi, 'listCopyTargets' | 'createCopyJobs'>;
}>;

type Phase = 'loading' | 'choose' | 'sending' | 'done';

// A copy target's key: the server id for native (also when empty), else
// "<server id>-<target>". It keys the rows, the choice and the results.
function targetKey(serverId: string, target: string): string {
  return target === '' || target === COPY_TARGET_NATIVE ? serverId : `${serverId}-${target}`;
}

// A row's label: the server's name, and for a WSL target its distro.
function targetName(target: CopyTarget): string {
  const native = target.target === '' || target.target === COPY_TARGET_NATIVE;
  return native ? target.name : `${target.name} · WSL ${target.target_label}`;
}

function FitInfo({ target, t }: Readonly<{ target: CopyTarget; t: Translation }>) {
  if (target.fits === undefined) {
    // The space of the target is not known: only the requirement is shown.
    return target.required_bytes ? (
      <Typography variant="caption" component="div">
        {t.copyDialogRequired}: {formatBytes(target.required_bytes)}
      </Typography>
    ) : null;
  }
  return (
    <Typography
      variant="caption"
      component="div"
      color={target.fits ? 'success.main' : 'error'}
      data-testid={`copy-fit-${targetKey(target.server_id, target.target)}`}
    >
      {target.fits ? t.copyDialogFits : t.copyDialogDoesNotFit} · {t.copyDialogFree}:{' '}
      {formatBytes(target.free_bytes ?? 0)} · {t.copyDialogRequired}:{' '}
      {formatBytes(target.required_bytes ?? 0)}
    </Typography>
  );
}

export function CopyPackageDialog({
  serverId,
  pkg,
  open,
  onClose,
  onDone,
  t,
  api,
}: CopyPackageDialogProps) {
  const [phase, setPhase] = useState<Phase>('loading');
  const [targets, setTargets] = useState<CopyTarget[]>([]);
  const [chosen, setChosen] = useState<string[]>([]);
  const [results, setResults] = useState<CopyJobResult[]>([]);
  const [error, setError] = useState('');
  // Counts openings and closings: a submit that resolves after the dialog was
  // closed (or reopened) must not write into the newer state.
  const generation = useRef(0);

  useEffect(() => {
    generation.current += 1;
  }, [open]);

  // Every opening reads the targets afresh (free space and running copies
  // change); closing forgets the choice and the results.
  useEffect(() => {
    if (!open) {
      setPhase('loading');
      setTargets([]);
      setChosen([]);
      setResults([]);
      setError('');
      return;
    }
    let live = true;
    api
      .listCopyTargets(serverId, pkg.id)
      .then((list) => {
        if (!live) return;
        setTargets(list);
        setPhase('choose');
      })
      .catch((err: unknown) => {
        if (!live) return;
        setError(formatPortalError(err, t));
        setPhase('choose');
      });
    return () => {
      live = false;
    };
    // t only shapes the error text; a language change must not refetch.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, api, serverId, pkg.id]);

  const toggle = (key: string) =>
    setChosen((prev) => (prev.includes(key) ? prev.filter((x) => x !== key) : [...prev, key]));

  const start = async () => {
    setError('');
    setPhase('sending');
    const mine = generation.current;
    try {
      // The chosen keys in the order they were picked, as target references.
      const refs: CopyTargetRef[] = [];
      for (const key of chosen) {
        const row = targets.find((x) => targetKey(x.server_id, x.target) === key);
        if (row) refs.push({ server_id: row.server_id, target: row.target || COPY_TARGET_NATIVE });
      }
      const done = await api.createCopyJobs(serverId, pkg.id, refs);
      // The copies were queued whether or not the dialog is still open.
      onDone();
      if (mine !== generation.current) return;
      setResults(done);
      setPhase('done');
    } catch (err) {
      if (mine !== generation.current) return;
      setError(formatPortalError(err, t));
      setPhase('choose');
    }
  };

  const nameOf = (r: CopyJobResult) => {
    const key = targetKey(r.target_server_id, r.target);
    const row = targets.find((x) => targetKey(x.server_id, x.target) === key);
    return row ? targetName(row) : key;
  };

  return (
    <Dialog open={open} onClose={onClose} fullWidth maxWidth="sm">
      <DialogTitle>
        {t.copyDialogTitle}: {pkg.name}
      </DialogTitle>
      <DialogContent>
        {error && (
          <Alert severity="error" sx={{ mb: 2 }}>
            {error}
          </Alert>
        )}
        {phase === 'loading' && <LinearProgress aria-label={t.copyDialogLoading} />}
        {(phase === 'choose' || phase === 'sending') && (
          <>
            <Typography variant="body2" sx={{ mb: 1 }}>
              {t.copyDialogIntro}
            </Typography>
            {targets.length === 0 && !error && (
              <Typography variant="body2">{t.copyDialogNoTargets}</Typography>
            )}
            <Stack spacing={1}>
              {targets.map((target) => {
                const key = targetKey(target.server_id, target.target);
                return (
                  <Box key={key} data-testid={`copy-target-${key}`}>
                    <FormControlLabel
                      control={
                        <Checkbox
                          checked={chosen.includes(key)}
                          disabled={!target.eligible || phase === 'sending'}
                          onChange={() => toggle(key)}
                        />
                      }
                      label={targetName(target)}
                    />
                    <FitInfo target={target} t={t} />
                    {target.platform_warning && (
                      <Typography variant="caption" color="warning.main" component="div">
                        {t.copyDialogPlatformWarning}
                      </Typography>
                    )}
                    {target.eligible && target.distro_stopped && (
                      <Typography variant="caption" color="text.secondary" component="div">
                        {t.copyDialogDistroStopped}
                      </Typography>
                    )}
                    {!target.eligible && target.reason && (
                      <Typography variant="caption" color="text.secondary" component="div">
                        {formatChatRunErrorCode(target.reason, t)}
                      </Typography>
                    )}
                  </Box>
                );
              })}
            </Stack>
          </>
        )}
        {phase === 'done' && (
          <Stack spacing={1}>
            <Typography variant="subtitle2">{t.copyDialogResults}</Typography>
            {results.map((r) => (
              <Alert
                key={targetKey(r.target_server_id, r.target)}
                severity={r.job ? 'success' : 'error'}
                data-testid={`copy-result-${targetKey(r.target_server_id, r.target)}`}
              >
                {nameOf(r)}:{' '}
                {r.job ? t.copyDialogQueued : formatChatRunErrorCode(r.error_code ?? '', t)}
              </Alert>
            ))}
            <Typography variant="caption">{t.copyDialogProgressHint}</Typography>
          </Stack>
        )}
      </DialogContent>
      <DialogActions>
        {phase === 'done' ? (
          <Button onClick={onClose}>{t.copyDialogClose}</Button>
        ) : (
          <>
            <Button onClick={onClose}>{t.copyDialogCancel}</Button>
            <Button
              variant="contained"
              disabled={chosen.length === 0 || phase !== 'choose'}
              onClick={() => void start()}
            >
              {t.copyDialogStart}
            </Button>
          </>
        )}
      </DialogActions>
    </Dialog>
  );
}
