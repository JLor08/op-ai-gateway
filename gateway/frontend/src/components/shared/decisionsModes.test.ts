// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it } from 'vitest';
import {
  decisionEmulationOffered,
  runtimeSpecEmulationKind,
  decisionsModeForKind,
  decisionsPassthroughOffered,
  systemOneModeForKind,
  systemOneTranslateOffered,
} from './decisionsModes';

describe('decisions mode predicates', () => {
  it.each(['llama_cpp', 'vllm_sr', 'strata'])(
    'refuses passthrough and translate for %s',
    (kind) => {
      expect(decisionsPassthroughOffered(kind)).toBe(false);
      expect(systemOneTranslateOffered(kind)).toBe(false);
      expect(decisionsModeForKind('passthrough', kind)).toBe('auto');
    },
  );

  it.each(['vllm', 'custom', 'server_agent', 'sglang', ''])('offers both for %s', (kind) => {
    expect(decisionsPassthroughOffered(kind)).toBe(true);
    expect(systemOneTranslateOffered(kind)).toBe(true);
    expect(decisionsModeForKind('passthrough', kind)).toBe('passthrough');
  });
});

describe('decision emulation predicate (#380)', () => {
  it.each(['vllm', 'llama_cpp', 'llama_swap', 'litellm', 'ollama', 'sglang', 'tgi', 'custom', ''])(
    'offers emulate for %s',
    (kind) => {
      expect(decisionEmulationOffered(kind)).toBe(true);
      expect(decisionsModeForKind('emulate', kind)).toBe('emulate');
      expect(systemOneModeForKind('emulate', kind)).toBe('emulate');
    },
  );

  it.each([
    'vllm_sr',
    'strata',
    'server_agent',
    'sglang_omni',
    'stable_diffusion_cpp',
    'audio_cpp',
  ])('does not offer emulate for %s and resets a stored one to auto', (kind) => {
    expect(decisionEmulationOffered(kind)).toBe(false);
    expect(decisionsModeForKind('emulate', kind)).toBe('auto');
    expect(systemOneModeForKind('emulate', kind)).toBe('auto');
  });
});

describe('runtimeSpecEmulationKind (#380)', () => {
  it('reads an Auto sglang binary with omni args as sglang_omni', () => {
    expect(runtimeSpecEmulationKind('', '/opt/sglang', ['--model-type', 'omni'])).toBe(
      'sglang_omni',
    );
    expect(runtimeSpecEmulationKind('', 'sglang', ['--model-type=omni'])).toBe('sglang_omni');
    expect(
      decisionEmulationOffered(runtimeSpecEmulationKind('', 'sglang', ['--model-type=omni'])),
    ).toBe(false);
  });
  it('keeps everything else as the type alone says', () => {
    expect(runtimeSpecEmulationKind('', 'sglang', ['--model-type', 'chat'])).toBe('');
    expect(runtimeSpecEmulationKind('', 'vllm', ['--model-type=omni'])).toBe('');
    expect(runtimeSpecEmulationKind('sglang', 'sglang', ['--model-type=omni'])).toBe('sglang');
    expect(runtimeSpecEmulationKind('', 'sglang-omni', [])).toBe('');
  });
});
