// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { MirrorSetupCommands, withAptToggles } from './MirrorSetupCommands';
import { messages } from '../../i18n';

const t = messages.de;
const base = 'sudo x mirror-setup --apt a=u';

const writeText = vi.fn(async () => undefined);
beforeEach(() => {
  writeText.mockClear();
  Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true });
});
afterEach(cleanup);

describe('withAptToggles', () => {
  it('appends the flags in a fixed order', () => {
    expect(withAptToggles(base, true, true)).toBe(`${base} --exclusive --apt-ignore-valid-until`);
    expect(withAptToggles(base, false, true)).toBe(`${base} --apt-ignore-valid-until`);
    expect(withAptToggles(base, false, false)).toBe(base);
  });
});

describe('MirrorSetupCommands', () => {
  it('shows no toggles for a command without apt_toggles and keeps it verbatim', () => {
    render(<MirrorSetupCommands t={t} commands={[{ target: 'native', command: 'sudo y' }]} />);
    expect(screen.queryByRole('checkbox')).toBeNull();
    expect(screen.getByTestId('server-mirror-command-native').textContent).toBe('sudo y');
  });

  it('adds the toggled flags to the shown and copied command, and warns', () => {
    render(
      <MirrorSetupCommands
        t={t}
        commands={[{ target: 'native', command: base, apt_toggles: true }]}
      />,
    );
    expect(
      screen.getByRole('checkbox', { name: t.mirrorSetupExclusive }),
    ).toHaveAccessibleDescription(t.mirrorSetupExclusiveHelp);
    const warning = screen.getByText(t.mirrorSetupIgnoreValidUntilWarning);
    expect(warning.closest('.MuiAlert-colorWarning')).toBeNull();
    fireEvent.click(screen.getByRole('checkbox', { name: t.mirrorSetupExclusive }));
    fireEvent.click(screen.getByRole('checkbox', { name: t.mirrorSetupIgnoreValidUntil }));
    expect(warning.closest('.MuiAlert-colorWarning')).not.toBeNull();
    const want = `${base} --exclusive --apt-ignore-valid-until`;
    expect(screen.getByTestId('server-mirror-command-native').textContent).toBe(want);
    fireEvent.click(screen.getByRole('button', { name: t.mirrorCopyCommand('native') }));
    expect(writeText).toHaveBeenCalledWith(want);
  });

  it('shows the restart note from docker_restart, not from the command text', () => {
    render(
      <MirrorSetupCommands
        t={t}
        commands={[
          { target: 'a', command: 'sudo x --docker dockerhub', docker_restart: true },
          { target: 'b', command: 'sudo x --docker dockerhub' },
        ]}
      />,
    );
    expect(screen.getAllByText(t.mirrorSetupDockerRestart)).toHaveLength(1);
  });
});
