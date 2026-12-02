// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import type { DecisionsMode, SystemOneMode } from '../../api';

/** The create defaults of the two modes; also what a spec starts from. */
export const defaultDecisionsMode: DecisionsMode = 'auto';
export const defaultSystemOneMode: SystemOneMode = 'auto';

/**
 * Reads a stored mode, treating an absent or empty one (a fixture, an older
 * backend, or the `configured: false` spec document, which carries "") as the
 * default rather than as a choice.
 */
export function decisionsModeOrDefault(mode: DecisionsMode | '' | undefined): DecisionsMode {
  return mode || defaultDecisionsMode;
}

export function systemOneModeOrDefault(mode: SystemOneMode | '' | undefined): SystemOneMode {
  return mode || defaultSystemOneMode;
}

/**
 * Whether decisions_mode "passthrough" can be chosen for a server kind. A
 * HAND-COPY of the backend's refusal (application.decisions_passthrough_
 * unsupported / runtime_spec.decisions_passthrough_unsupported): llama.cpp
 * never answers OpenAI Decisions natively, so passthrough is refused for the
 * llama_cpp type; vllm_sr answers only /v1/systemone, so it is refused there
 * too, and strata has no /v1/decisions, so it is refused as well. Every other kind, "" (auto-detect) included, may pass
 * through: under Auto the form cannot know the detected kind, and the backend
 * decides.
 */
export function decisionsPassthroughOffered(kind: string): boolean {
  return kind !== 'llama_cpp' && kind !== 'vllm_sr' && kind !== 'strata';
}

/**
 * Whether the stored "emulate" mode (#380) can be chosen for a server kind. A
 * HAND-COPY of routing.DecisionEmulationCapableKind: vllm, llama_cpp,
 * llama_swap, litellm, ollama and the sglang/tgi/custom runtime types answer
 * decisions by emulation on their chat model. vllm_sr, strata, sglang_omni and
 * the audio/image types are not capable, and neither is the server_agent
 * APPLICATION type: there the mode is set on the runtime spec, judged by the
 * spec type. "" (auto-detect) is offered, as for passthrough: the form cannot
 * know the detected kind and the backend decides.
 */
export function decisionEmulationOffered(kind: string): boolean {
  switch (kind) {
    case '':
    case 'vllm':
    case 'llama_cpp':
    case 'llama_swap':
    case 'litellm':
    case 'ollama':
    case 'sglang':
    case 'tgi':
    case 'custom':
      return true;
    default:
      return false;
  }
}

/**
 * The kind the emulate guard judges a runtime spec form by. A HAND-COPY of the
 * backend's routing.EffectiveRuntimeSpecType for the one case the type alone
 * misses: under Auto (an empty type) a binary detected as sglang whose args
 * hold `--model-type omni` or `--model-type=omni` is sglang_omni, which cannot
 * emulate. An explicit type is taken as it is, as the backend does; an Auto
 * binary that is no sglang binary keeps "" (the backend decides).
 */
export function runtimeSpecEmulationKind(type: string, binary: string, args: string[]): string {
  if (type !== '') return type;
  const name = lastPathSegment(binary.trim()).toLowerCase();
  if (
    !name.includes('sglang') ||
    ['sgl-omni', 'sgl_omni', 'sglang-omni', 'sglang_omni'].some((tag) => name.includes(tag))
  )
    return type;
  const omni = args.some(
    (arg, i) => arg === '--model-type=omni' || (arg === '--model-type' && args[i + 1] === 'omni'),
  );
  return omni ? 'sglang_omni' : type;
}

/** The last non-empty `/`-separated segment of path (trailing slashes ignored), or "". */
function lastPathSegment(path: string): string {
  const parts = path.split('/');
  for (let i = parts.length - 1; i >= 0; i--) {
    if (parts[i] !== '') return parts[i];
  }
  return '';
}

/**
 * The mode to keep after the type changed: a selected passthrough becomes
 * "auto" for a kind that cannot serve it, anything else stays. Mirrors the
 * backend, which resets a stored passthrough on a type change to llama_cpp or
 * vllm_sr.
 */
export function decisionsModeForKind(mode: DecisionsMode, kind: string): DecisionsMode {
  if (mode === 'passthrough' && !decisionsPassthroughOffered(kind)) return 'auto';
  if (mode === 'emulate' && !decisionEmulationOffered(kind)) return 'auto';
  return mode;
}

/**
 * Whether systemone_mode "translate" can be chosen for a server kind. A
 * HAND-COPY of the backend's refusal (application.systemone_translate_
 * unsupported / runtime_spec.systemone_translate_unsupported): llama.cpp
 * and strata answer neither endpoint natively and vllm_sr is System One
 * itself, so translation to OpenAI Decisions is refused for all three. Every other kind, ""
 * (auto-detect) included, may translate; the backend decides.
 */
export function systemOneTranslateOffered(kind: string): boolean {
  return kind !== 'llama_cpp' && kind !== 'vllm_sr' && kind !== 'strata';
}

/**
 * The System One mode to keep after the type changed: a selected translate
 * becomes "auto" for a kind that cannot serve it. Mirrors the backend reset.
 */
export function systemOneModeForKind(mode: SystemOneMode, kind: string): SystemOneMode {
  if (mode === 'translate' && !systemOneTranslateOffered(kind)) return 'auto';
  if (mode === 'emulate' && !decisionEmulationOffered(kind)) return 'auto';
  return mode;
}
