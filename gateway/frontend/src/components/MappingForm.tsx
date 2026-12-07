// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useRef, useState, type SubmitEvent } from 'react';
import {
  Box,
  Button,
  Checkbox,
  CircularProgress,
  FormControlLabel,
  Typography,
} from '@mui/material';
import type {
  ApplicationStatus,
  CapabilityVerdictInput,
  MappingReasoningInput,
  PortalModelMapping,
} from '../api';
import type { Translation, PortalApi } from './shared/types';
import { formatPortalError, parseMetricInput } from './shared/format';
import { applicationStatusOptions, applicationStatusLabelByKey } from './shared/application';
import { Field } from './shared/Field';
import { SelectField } from './shared/SelectField';
import { useToast } from './shared/ToastProvider';
import { BenchmarkPollTimeoutError, pollBenchmarkStatus } from './shared/benchmark';
import {
  audioMetricsBody,
  audioMetricsForm,
  AUDIO_COUNT_MAX,
  audioPairIncomplete,
  type AudioConcurrencyLimit,
  type AudioMetricsForm,
} from './shared/audioMetrics';
import { kindTakesReasoningLevels } from './shared/reasoningLevels';
import {
  MappingReasoningField,
  reasoningChanged,
  reasoningFormSeed,
  reasoningIncomplete,
  reasoningInputFor,
  type ReasoningFormState,
} from './MappingReasoningField';

/**
 * Everything the mask edits, named exactly like the mapping API's fields so a
 * caller can spread it into a Create/Update body.
 *
 * The form always emits the COMPLETE object. Which of these keys a caller is
 * entitled to SEND is a call-site fact -- see `appNameReadOnly` below -- so it
 * is decided at the call site, not smuggled in here.
 */
export type MappingFormValues = {
  gateway_model_name: string;
  app_model_name: string;
  status: ApplicationStatus;
  // The eight metric fields are emitted ONLY when the operator changed them
  // from the value the form opened with -- like capability_verdicts below, and
  // for the same reason: these columns are machine-owned (probes, benchmarks,
  // the EWMA writers), so re-stating a value this form merely READ would revert
  // a metric a background probe wrote while the form was open (issue #65). An
  // unchanged metric contributes no key, and the backend leaves that column
  // exactly as stored. A changed one is an authoritative manual entry.
  gen_tokens_per_second?: number;
  prompt_tokens_per_second?: number;
  load_time_ms?: number;
  context_size?: number;
  energy_wh_per_token?: number;
  /**
   * The capability verdicts the operator actually STATED: one entry per
   * control they moved, carrying the value they moved it to ('yes', 'no', or
   * '' for unknown, which DELETES the row).
   *
   * An untouched control contributes no entry at all. A capability row whose
   * source is `manual` outranks every probe and the vision benchmark for as
   * long as it stands, so restating a value this form merely READ would
   * launder an untouched control into an operator verdict.
   *
   * The legacy `is_mtp`/`vision_capable` booleans are deliberately NOT part of
   * this type: they cannot express a negative verdict or unknown (the backend
   * compares them against a two-state fold, where a stored 'no' and a missing
   * row are the same `false`), and sending one beside an entry here for the
   * same capability is a 400. The backend keeps its own
   * differs-from-what-is-stored guard behind this; both halves stay, because
   * the form's seed and the store's row can disagree -- a probe can write
   * while the form is open.
   */
  capability_verdicts?: Record<string, CapabilityVerdictInput>;
  metrics_locked: boolean;
  max_concurrency?: number;
  recommended_concurrency?: number;
  gen_tokens_per_second_at_capacity?: number;
  // The audio metrics (#340), emitted by the same changed-only rule as the
  // eight above and on the edit form only; the real-time concurrency and its
  // limit as one pair (audioMetricsBody).
  audio_rate_x?: number;
  audio_ttfa_ms?: number;
  audio_realtime_concurrency?: number;
  audio_concurrency_limit?: string;
  /**
   * The "Reasoning-Stufen" field, emitted only when the operator changed it
   * from the seed (MappingReasoningField's reasoningChanged), like
   * capability_verdicts: re-stating a probed set would pin it as a manual
   * row no probe overwrites. Never emitted for a kind without levels.
   */
  reasoning?: MappingReasoningInput;
};

const text = (n: number | undefined) => (n ? String(n) : '');

/**
 * The three states of a capability control. '' is UNKNOWN and it is a real,
 * selectable value, not a placeholder: in the store, unknown is the ABSENCE of
 * a row, so there is no third verdict to write -- moving a control here
 * DELETES the row instead.
 *
 * An alias of the wire type rather than a second declaration, so the control's
 * states and the values `capability_verdicts` accepts cannot drift.
 */
type CapabilityChoice = CapabilityVerdictInput;

/**
 * What a capability control is seeded with: the matching capability ROW's
 * verdict, or '' when the mapping has no row for it.
 *
 * Deliberately NOT the folded `is_mtp`/`vision_capable` boolean, which is true
 * only for a "yes" row and so reads a determined "no" and a missing row as the
 * same `false`. Seeding from that boolean could never show unknown, which is
 * the whole state this control exists to expose.
 */
function capabilitySeed(row: PortalModelMapping | null, capability: string): CapabilityChoice {
  const verdict = row?.capabilities?.find((c) => c.capability === capability)?.verdict;
  return verdict === 'yes' || verdict === 'no' ? verdict : '';
}

// The translated label of a mapping's decisions_route or systemone_route, or
// '' when there is nothing to show.
function decisionsRouteText(route: string | undefined, t: Translation): string {
  switch (route) {
    case 'translate':
      return t.mappingDecisionsRouteTranslate;
    case 'passthrough':
      return t.mappingDecisionsRoutePassthrough;
    case 'emulate':
      return t.mappingDecisionsRouteEmulate;
    case 'disabled':
      return t.mappingDecisionsRouteDisabled;
    default:
      return '';
  }
}

/** A capability select's props for its hint: shown only while the choice is unknown. */
function unknownHint(choice: CapabilityChoice, hint: string): { helperText?: string } {
  return choice === '' ? { helperText: hint } : {};
}

/**
 * The toast for a context probe that did not reach a result. The poll cap
 * means the probe is still going, so the toast says it is pending; it is still
 * an error toast, because that one stays until it is closed. A 409
 * (already_running / server_in_use) and any other poll or network failure get
 * the shared formatted message.
 */
function probeFailureMessage(err: unknown, t: Translation): string {
  if (err instanceof BenchmarkPollTimeoutError) return t.mappingContextProbePending;
  return formatPortalError(err, t);
}

const probeRefusalHintId = 'mapping-probe-context-hint';

/**
 * The context-size probe's button, on the edit form only (the create form has
 * no mapping to probe yet). Disabled while a probe runs, while the server is
 * busy, without a `context_probe_path` unless the gateway derives the probe
 * (`contextProbeDerived`), and for an images-only, audio-only or
 * decisions-only mapping: the probe loads the model with a chat prompt, which
 * the gateway refuses for it (`benchmark.images_only`, `benchmark.audio_only`,
 * `benchmark.decisions_only`). That last reason shows nowhere else on the
 * form, so the button is described by a hint that names it. A mapping that is
 * several (its flavors name more than one non-text flavor and no text flavor)
 * gets one hint, the first of images, audio, decisions: one sentence, and it
 * names a flavor that holds.
 */
function ContextProbeButton({
  t,
  row,
  probing,
  serverBusy,
  contextProbePath,
  contextProbeDerived = false,
  onProbe,
}: Readonly<{
  t: Translation;
  row: PortalModelMapping | null;
  probing: boolean;
  serverBusy: boolean;
  contextProbePath: string;
  /**
   * true when the gateway derives the context probe itself (a server_agent
   * application); the probe button is then enabled even when
   * `contextProbePath` is empty.
   */
  contextProbeDerived?: boolean;
  onProbe: (target: PortalModelMapping) => void;
}>) {
  if (!row) return null;
  const imagesOnly = row.images_only === true;
  const decisionsOnly = row.decisions_only === true;
  const refused = imagesOnly || row.audio_only === true || decisionsOnly;
  let refusalHint = t.mappingProbeContextAudioOnly;
  if (imagesOnly) refusalHint = t.mappingProbeContextImagesOnly;
  else if (row.audio_only !== true && decisionsOnly)
    refusalHint = t.mappingProbeContextDecisionsOnly;
  return (
    <Box>
      <Button
        type="button"
        variant="outlined"
        size="small"
        disabled={
          probing ||
          serverBusy ||
          (!contextProbeDerived && contextProbePath.trim() === '') ||
          refused
        }
        aria-describedby={refused ? probeRefusalHintId : undefined}
        startIcon={probing ? <CircularProgress size={16} color="inherit" /> : undefined}
        onClick={() => onProbe(row)}
      >
        {probing ? t.mappingProbeContextRunning : t.mappingProbeContext}
      </Button>
      {refused && (
        <Typography
          id={probeRefusalHintId}
          variant="caption"
          color="text.secondary"
          component="p"
          sx={{ mt: 0.5 }}
        >
          {refusalHint}
        </Typography>
      )}
    </Box>
  );
}

/**
 * The model-mapping create/edit mask, defined ONCE for the two screens that
 * offer it: `MappingSection` (an ordinary application) and
 * `RuntimeAdminSection`'s "model mapping" tab (a `server_agent` application).
 * The requirement is literally "the same edit form", and this is the half that
 * drifts SILENTLY when it is copied -- fourteen pieces of field state, their
 * hydration and a fourteen-key body; a fifteenth metric added to one copy is
 * invisible, unlike a missing column.
 *
 * Two flags tell the two screens apart. `appNameReadOnly` is an OWNERSHIP
 * boundary rather than a convenience -- read its comment before touching it.
 * `contextProbeDerived` offers the context probe without an application
 * `context_probe_path`, because the gateway derives a `server_agent`
 * application's probe itself.
 *
 * INITIALISATION is lazy from `row` and never re-synced from props: the caller
 * forces a fresh mask with `key={row?.id ?? 'create'}`. A `useEffect` sync is
 * where staleness bugs live (an in-flight edit silently reset by a background
 * list refresh), so there is deliberately none.
 */
export function MappingForm({
  t,
  api,
  serverId,
  contextProbePath,
  contextProbeDerived = false,
  row,
  appNameReadOnly = false,
  reasoningKind,
  busy,
  onSubmit,
  onCancel,
  pollIntervalMs,
}: Readonly<{
  t: Translation;
  api: Pick<PortalApi, 'activeBenchmarks' | 'benchmarkStatus' | 'probeMappingContext'>;
  /** Scope of the "is this server busy" poll that gates the probe button. */
  serverId: string;
  /**
   * The owning application's `context_probe_path`; '' disables the probe
   * button unless `contextProbeDerived` is set.
   */
  contextProbePath: string;
  /**
   * true when the gateway derives the context probe itself (a server_agent
   * application); the probe button is then enabled even when
   * `contextProbePath` is empty.
   */
  contextProbeDerived?: boolean;
  /** The mapping being edited, or null for the create form (no probe button). */
  row: PortalModelMapping | null;
  /**
   * READ-ONLY, NOT DISABLED, and it marks an ownership boundary.
   *
   * The RUNTIME SPEC owns the application model name: it is the spec's
   * `upstream_model`, the one thing `${MODEL}` expands to when the agent builds
   * the process's argv (gateway service_runtime.go folds it in; the agent's
   * ExpandPlaceholders substitutes it, and an empty one is a terminal
   * `not_permitted` at launch). Changing it while a process is running re-keys
   * the agent's upstream route to a name the live process does not serve. That
   * decision belongs behind the form that shows the args, not on a mapping tab
   * an operator visits casually -- so on that tab the field is shown (the
   * portal never warns about `${MODEL}` with an empty upstream name) but not
   * edited, and the caller OMITS it from the PATCH.
   *
   * Do not "helpfully" re-enable it. Be precise about what that buys, though:
   * the split removes the routine CLOBBER, not the race. `Service.UpdateMapping`
   * loads the row, applies the pointer fields and writes the WHOLE struct back
   * with no compare-and-set, so two PATCHes in flight at once still lose an
   * update -- the later writer reverts the earlier writer's field even though it
   * never sent that key. Omission means this form stops overwriting the spec
   * form's field on EVERY save; the residual lost update is a backend contract
   * gap, recorded in `docs/architecture/11-risks-and-technical-debt.md` §11.1.
   * Nothing server-side enforces the boundary either -- no mapping endpoint
   * special-cases `server_agent`.
   */
  appNameReadOnly?: boolean;
  /**
   * The mapping's effective upstream kind: the application `type`, or for a
   * server_agent mapping its runtime spec's `effective_type`. The
   * "Reasoning-Stufen" field is shown only for a kind that carries levels
   * (llama_cpp, vllm, llama_swap, strata -- shared/reasoningLevels.ts), which is the
   * rule the backend refuses `reasoning` by (400
   * mapping.reasoning_unsupported_kind). Absent hides the field.
   */
  reasoningKind?: string;
  busy: boolean;
  onSubmit: (values: MappingFormValues) => void;
  onCancel: () => void;
  // Benchmark status-poll cadence (ms); injectable so tests drive the loop
  // without a real 2s wait. Defaults to the shared helper's cadence.
  pollIntervalMs?: number;
}>) {
  const { showError } = useToast();
  const editing = row !== null;

  const [gatewayName, setGatewayName] = useState(() => row?.gateway_model_name ?? '');
  const [appName, setAppName] = useState(() => row?.app_model_name ?? '');
  const [status, setStatus] = useState<ApplicationStatus>(() => row?.status ?? 'active');
  const [contextSize, setContextSize] = useState(() => text(row?.context_size));
  const [energyWhPerToken, setEnergyWhPerToken] = useState(() => text(row?.energy_wh_per_token));
  const [genTps, setGenTps] = useState(() => text(row?.gen_tokens_per_second));
  const [promptTps, setPromptTps] = useState(() => text(row?.prompt_tokens_per_second));
  const [loadTimeMs, setLoadTimeMs] = useState(() => text(row?.load_time_ms));
  // Each capability control carries its VALUE and the value the form OPENED
  // with. The seed is what submit() diffs against, so "did the operator change
  // this?" stays a question about what was loaded -- mirroring
  // ApplicationSection's proxy_excluded seed, and for the same reason: a
  // background list refresh must not be able to turn an untouched control into
  // a write. Both are lazy from `row` and never re-synced (see the component's
  // own note on initialisation).
  //
  // The seed state is declared FIRST and the value state is initialised from
  // it, so `capabilitySeed` runs once per control rather than twice. Sharing
  // the computed value is safe precisely because a CapabilityChoice is an
  // immutable string -- do not extend this pattern to a control whose state is
  // an object or an array, where the two would then alias one another.
  const [isMtpSeed] = useState<CapabilityChoice>(() => capabilitySeed(row, 'mtp'));
  const [isMtp, setIsMtp] = useState<CapabilityChoice>(isMtpSeed);
  const [visionCapableSeed] = useState<CapabilityChoice>(() => capabilitySeed(row, 'vision'));
  const [visionCapable, setVisionCapable] = useState<CapabilityChoice>(visionCapableSeed);
  const [imageCapableSeed] = useState<CapabilityChoice>(() => capabilitySeed(row, 'image'));
  const [imageCapable, setImageCapable] = useState<CapabilityChoice>(imageCapableSeed);
  const [imageEditSeed] = useState<CapabilityChoice>(() => capabilitySeed(row, 'image_edit'));
  const [imageEdit, setImageEdit] = useState<CapabilityChoice>(imageEditSeed);
  const [speechCapableSeed] = useState<CapabilityChoice>(() => capabilitySeed(row, 'speech'));
  const [speechCapable, setSpeechCapable] = useState<CapabilityChoice>(speechCapableSeed);
  const [transcriptionCapableSeed] = useState<CapabilityChoice>(() =>
    capabilitySeed(row, 'transcription'),
  );
  const [transcriptionCapable, setTranscriptionCapable] =
    useState<CapabilityChoice>(transcriptionCapableSeed);
  const [speechStreamingSeed] = useState<CapabilityChoice>(() =>
    capabilitySeed(row, 'speech_streaming'),
  );
  const [speechStreaming, setSpeechStreaming] = useState<CapabilityChoice>(speechStreamingSeed);
  const [speechCloneSeed] = useState<CapabilityChoice>(() => capabilitySeed(row, 'speech_clone'));
  const [speechClone, setSpeechClone] = useState<CapabilityChoice>(speechCloneSeed);
  const [speechVoiceDesignSeed] = useState<CapabilityChoice>(() =>
    capabilitySeed(row, 'speech_voice_design'),
  );
  const [speechVoiceDesign, setSpeechVoiceDesign] =
    useState<CapabilityChoice>(speechVoiceDesignSeed);
  const [transcriptionStreamingSeed] = useState<CapabilityChoice>(() =>
    capabilitySeed(row, 'transcription_streaming'),
  );
  const [transcriptionStreaming, setTranscriptionStreaming] = useState<CapabilityChoice>(
    transcriptionStreamingSeed,
  );
  const [realtimeCapableSeed] = useState<CapabilityChoice>(() => capabilitySeed(row, 'realtime'));
  const [realtimeCapable, setRealtimeCapable] = useState<CapabilityChoice>(realtimeCapableSeed);
  const [decisionCapableSeed] = useState<CapabilityChoice>(() => capabilitySeed(row, 'decision'));
  const [decisionCapable, setDecisionCapable] = useState<CapabilityChoice>(decisionCapableSeed);
  const decisionsRouteLabel = decisionsRouteText(row?.decisions_route, t);
  const systemOneRouteLabel = decisionsRouteText(row?.systemone_route, t);
  const [decisionOpenaiCapableSeed] = useState<CapabilityChoice>(() =>
    capabilitySeed(row, 'decision_openai'),
  );
  const [decisionOpenaiCapable, setDecisionOpenaiCapable] =
    useState<CapabilityChoice>(decisionOpenaiCapableSeed);
  const [embeddingCapableSeed] = useState<CapabilityChoice>(() => capabilitySeed(row, 'embedding'));
  const [embeddingCapable, setEmbeddingCapable] = useState<CapabilityChoice>(embeddingCapableSeed);
  const [rerankCapableSeed] = useState<CapabilityChoice>(() => capabilitySeed(row, 'rerank'));
  const [rerankCapable, setRerankCapable] = useState<CapabilityChoice>(rerankCapableSeed);
  const [metricsLocked, setMetricsLocked] = useState(() => row?.metrics_locked ?? false);
  const [maxConcurrency, setMaxConcurrency] = useState(() => text(row?.max_concurrency));
  const [recommendedConcurrency, setRecommendedConcurrency] = useState(() =>
    text(row?.recommended_concurrency),
  );
  const [genTpsAtCapacity, setGenTpsAtCapacity] = useState(() =>
    text(row?.gen_tokens_per_second_at_capacity),
  );
  // The eight metric fields are diffed against the value the form opened with,
  // exactly like the capability controls above and for the same reason: these
  // columns are machine-owned, so an unchanged metric must be OMITTED from the
  // submit rather than re-stated, or a full-row save would revert a value a
  // probe wrote while the form was open (issue #65). Lazy from `row`, never
  // re-synced. The seed strings mirror each metric state's own initializer.
  const [metricSeeds] = useState(() => ({
    context_size: text(row?.context_size),
    energy_wh_per_token: text(row?.energy_wh_per_token),
    gen_tokens_per_second: text(row?.gen_tokens_per_second),
    prompt_tokens_per_second: text(row?.prompt_tokens_per_second),
    load_time_ms: text(row?.load_time_ms),
    max_concurrency: text(row?.max_concurrency),
    recommended_concurrency: text(row?.recommended_concurrency),
    gen_tokens_per_second_at_capacity: text(row?.gen_tokens_per_second_at_capacity),
  }));
  // The audio metrics (#340): the same seed diff as the text metrics above, a
  // second lazy initializer for the seed rather than a shared object, so the
  // two can never alias.
  const [audioSeed] = useState<AudioMetricsForm>(() => audioMetricsForm(row));
  const [audio, setAudio] = useState<AudioMetricsForm>(() => audioMetricsForm(row));
  const audioCountRef = useRef<HTMLInputElement>(null);
  // The reasoning field: seed and value, lazy from `row` like the controls
  // above. Two initializers, so the two objects never alias.
  const showReasoning = kindTakesReasoningLevels(reasoningKind);
  const [reasoningSeed] = useState<ReasoningFormState>(() => reasoningFormSeed(row, reasoningKind));
  const [reasoning, setReasoning] = useState<ReasoningFormState>(() =>
    reasoningFormSeed(row, reasoningKind),
  );

  // Manual context-size probe: running state + whether this server is busy with
  // a benchmark/probe run (polled while editing so the button disables).
  const [probing, setProbing] = useState(false);
  const [serverBusy, setServerBusy] = useState(false);
  // Guards the async probe against a setState after the component unmounts mid-run.
  const mountedRef = useRef(true);
  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  // While the edit form is open, poll the running benchmarks so the probe button
  // disables whenever THIS server is busy (a benchmark OR our own probe run appears
  // here → the button stays disabled until it finishes). Mirrors the ServerList chip
  // cadence (~3s). The create form has no probe → no poll.
  const editingId = row?.id ?? '';
  useEffect(() => {
    if (!editingId) {
      setServerBusy(false);
      return;
    }
    let cancelled = false;
    const tick = () => {
      api
        .activeBenchmarks()
        .then((runs) => {
          if (!cancelled) setServerBusy(runs.some((r) => r.server_id === serverId));
        })
        .catch(() => {
          /* non-blocking — the button just falls back to its other gates */
        });
    };
    tick();
    const id = setInterval(tick, 3000);
    return () => {
      cancelled = true;
      clearInterval(id);
    };
  }, [api, serverId, editingId]);

  // Manual context-size probe: warm-load the model + read its context via the app's
  // context_probe_path (or the probe the gateway derives for a server_agent
  // application), then fill the field (no auto-save). POST → poll the benchmark
  // status to completion → read this mapping's reported context_size. Errors / 0 →
  // toast, field unchanged.
  async function probeContext(target: PortalModelMapping) {
    setProbing(true);
    try {
      await api.probeMappingContext(target.id);
      const pollStatus = await pollBenchmarkStatus(api, serverId, { intervalMs: pollIntervalMs });
      if (!mountedRef.current) return;
      const result = (pollStatus.results ?? []).find((r) => r.mapping_id === target.id);
      const ctxSize = result?.context_size ?? 0;
      if (ctxSize > 0) {
        setContextSize(String(ctxSize)); // fill only — the user saves via Save
      } else {
        showError(
          result?.error
            ? `${t.mappingProbeContextFailed}: ${result.error}`
            : t.mappingProbeContextFailed,
        );
      }
    } catch (err) {
      if (mountedRef.current) showError(probeFailureMessage(err, t));
    } finally {
      if (mountedRef.current) setProbing(false);
    }
  }

  function submit(event: SubmitEvent<HTMLFormElement>) {
    event.preventDefault();
    // The capability half of the body, and the ONLY part of this form that is
    // conditional. Two outcomes per control, from the seed diff:
    //
    //   unchanged -> no entry at all. This is what keeps a save made for an
    //                unrelated reason (a context-size fix) from minting a
    //                permanent `manual` row out of a value the form only ever
    //                read.
    //   moved     -> one entry holding the value it was moved TO. 'yes'/'no'
    //                is an operator verdict; '' DELETES the row, because there
    //                is no third verdict to write.
    //
    // The legacy `is_mtp`/`vision_capable` booleans are never sent for these
    // two capabilities: they cannot express a negative or unknown, and sending
    // one beside an entry for the same capability is a 400.
    //
    // On the create form every seed is '' and nothing is on file, so the ''
    // value is unreachable there by construction -- an operator who opens the
    // control and puts it back has changed nothing.
    const verdicts: Record<string, CapabilityVerdictInput> = {};
    for (const control of [
      { capability: 'mtp', value: isMtp, seed: isMtpSeed },
      { capability: 'vision', value: visionCapable, seed: visionCapableSeed },
      { capability: 'image', value: imageCapable, seed: imageCapableSeed },
      { capability: 'image_edit', value: imageEdit, seed: imageEditSeed },
      { capability: 'speech', value: speechCapable, seed: speechCapableSeed },
      { capability: 'speech_streaming', value: speechStreaming, seed: speechStreamingSeed },
      { capability: 'speech_clone', value: speechClone, seed: speechCloneSeed },
      {
        capability: 'speech_voice_design',
        value: speechVoiceDesign,
        seed: speechVoiceDesignSeed,
      },
      { capability: 'transcription', value: transcriptionCapable, seed: transcriptionCapableSeed },
      {
        capability: 'transcription_streaming',
        value: transcriptionStreaming,
        seed: transcriptionStreamingSeed,
      },
      { capability: 'realtime', value: realtimeCapable, seed: realtimeCapableSeed },
      { capability: 'decision', value: decisionCapable, seed: decisionCapableSeed },
      {
        capability: 'decision_openai',
        value: decisionOpenaiCapable,
        seed: decisionOpenaiCapableSeed,
      },
      { capability: 'embedding', value: embeddingCapable, seed: embeddingCapableSeed },
      { capability: 'rerank', value: rerankCapable, seed: rerankCapableSeed },
    ] as const) {
      if (control.value === control.seed) continue;
      verdicts[control.capability] = control.value;
    }
    const capabilities: Pick<MappingFormValues, 'capability_verdicts'> =
      Object.keys(verdicts).length > 0 ? { capability_verdicts: verdicts } : {};
    // Emit a metric key only when the operator changed it from the seed, so an
    // untouched (machine-owned) metric is left to its probe writer (issue #65).
    const metrics: Partial<MappingFormValues> = {};
    for (const m of [
      { key: 'context_size', value: contextSize },
      { key: 'energy_wh_per_token', value: energyWhPerToken },
      { key: 'gen_tokens_per_second', value: genTps },
      { key: 'prompt_tokens_per_second', value: promptTps },
      { key: 'load_time_ms', value: loadTimeMs },
      { key: 'max_concurrency', value: maxConcurrency },
      { key: 'recommended_concurrency', value: recommendedConcurrency },
      { key: 'gen_tokens_per_second_at_capacity', value: genTpsAtCapacity },
    ] as const) {
      if (m.value.trim() === metricSeeds[m.key].trim()) continue;
      metrics[m.key] = parseMetricInput(m.value);
    }
    // A limit without its count is half a result, and a blank read as 0
    // would store "not real-time": the count field already names what is
    // missing, so the save stops there and takes the operator to it. (The
    // field's own required/min/step stop this in a browser first; this is
    // the check for one that skips them.)
    if (audioPairIncomplete(audio)) {
      audioCountRef.current?.focus();
      return;
    }
    // "Stufen festlegen" with nothing ticked names what is missing under the
    // checkboxes; the save stops there rather than sending a 400.
    if (showReasoning && reasoningIncomplete(reasoning)) return;
    const reasoningBody: Pick<MappingFormValues, 'reasoning'> =
      showReasoning && reasoningChanged(reasoning, reasoningSeed)
        ? { reasoning: reasoningInputFor(reasoning) }
        : {};
    onSubmit({
      gateway_model_name: gatewayName,
      app_model_name: appName,
      status,
      ...metrics,
      ...audioMetricsBody(audio, audioSeed),
      ...capabilities,
      ...reasoningBody,
      metrics_locked: metricsLocked,
    });
  }

  return (
    <Box
      component="form"
      onSubmit={submit}
      sx={{ display: 'grid', gridTemplateColumns: 'minmax(260px, 480px)', gap: 2.25 }}
    >
      <Field
        id="mapping-gateway-name"
        label={t.mappingGatewayName}
        value={gatewayName}
        onChange={(e) => setGatewayName(e.target.value)}
        required
      />
      <Field
        id="mapping-app-name"
        label={t.mappingAppName}
        value={appName}
        // The no-op is load-bearing, not decoration: jsdom's fireEvent.change
        // fires on a readOnly input, so a live handler would still drive state
        // and give a test a false green on a write no real user can perform.
        onChange={appNameReadOnly ? () => {} : (e) => setAppName(e.target.value)}
        required
        // readOnly, never `disabled`: this field's whole job here is to be READ
        // (a spec's args are written against this name), and a readonly input is
        // barred from HTML constraint validation, so `required` cannot block
        // submit either.
        {...(appNameReadOnly ? { readOnly: true, helperText: t.mappingAppNameReadOnly } : {})}
      />
      <SelectField
        id="mapping-status"
        label={t.tableStatus}
        value={status}
        onChange={(e) => setStatus(e.target.value as ApplicationStatus)}
      >
        {applicationStatusOptions.map((s) => (
          <option value={s} key={s}>
            {t[applicationStatusLabelByKey[s]]}
          </option>
        ))}
      </SelectField>
      <Box sx={{ display: 'grid', gap: 1.25 }}>
        <Typography variant="subtitle2" component="h3" sx={{ mt: 0.5 }}>
          {t.mappingMetricsSection}
        </Typography>
        <Typography variant="caption" color="text.secondary">
          {t.mappingMetricsHint}
        </Typography>
        <Field
          id="mapping-context-size"
          type="number"
          label={t.mappingContextSize}
          value={contextSize}
          onChange={(e) => setContextSize(e.target.value)}
          inputProps={{ min: 0, step: 1 }}
        />
        <ContextProbeButton
          t={t}
          row={row}
          probing={probing}
          serverBusy={serverBusy}
          contextProbePath={contextProbePath}
          contextProbeDerived={contextProbeDerived}
          onProbe={(target) => void probeContext(target)}
        />
        <Field
          id="mapping-energy-wh-per-token"
          type="number"
          label={t.mappingEnergyWhPerToken}
          value={energyWhPerToken}
          onChange={(e) => setEnergyWhPerToken(e.target.value)}
          inputProps={{ min: 0, step: 'any' }}
        />
        <Field
          id="mapping-gen-tps"
          type="number"
          label={t.mappingGenTokensPerSecond}
          value={genTps}
          onChange={(e) => setGenTps(e.target.value)}
          inputProps={{ min: 0, step: 'any' }}
        />
        <Field
          id="mapping-prompt-tps"
          type="number"
          label={t.mappingPromptTokensPerSecond}
          value={promptTps}
          onChange={(e) => setPromptTps(e.target.value)}
          inputProps={{ min: 0, step: 'any' }}
        />
        <Field
          id="mapping-load-ms"
          type="number"
          label={t.mappingLoadTimeMs}
          value={loadTimeMs}
          onChange={(e) => setLoadTimeMs(e.target.value)}
          inputProps={{ min: 0, step: 1 }}
        />
        <Field
          id="mapping-max-concurrency"
          type="number"
          label={t.mappingMaxConcurrency}
          value={maxConcurrency}
          onChange={(e) => setMaxConcurrency(e.target.value)}
          inputProps={{ min: 0, step: 1 }}
        />
        <Field
          id="mapping-recommended-concurrency"
          type="number"
          label={t.mappingRecommendedConcurrency}
          value={recommendedConcurrency}
          onChange={(e) => setRecommendedConcurrency(e.target.value)}
          inputProps={{ min: 0, step: 1 }}
        />
        <Field
          id="mapping-gen-tps-at-capacity"
          type="number"
          label={t.mappingGenTpsAtCapacity}
          value={genTpsAtCapacity}
          onChange={(e) => setGenTpsAtCapacity(e.target.value)}
          inputProps={{ min: 0, step: 'any' }}
        />
        {/* The audio metrics (#340), on the edit form only: the create request
            carries none, so a value typed there would be dropped without a
            word. The count is entered only beside a limit, because the two are
            one result -- choosing "unknown" empties and locks the field and
            clears both on save, while the count it held comes back with a
            limit chosen again, so a detour through "unknown" loses nothing.
            Beside a limit the count is required (audioPairIncomplete): there
            a 0 is a result, so a blank cannot stand for "unknown". */}
        {editing && (
          <>
            <Typography variant="subtitle2" component="h4" sx={{ mt: 0.5 }}>
              {t.mappingAudioMetricsSection}
            </Typography>
            <Typography variant="caption" color="text.secondary">
              {t.mappingAudioMetricsHint}
            </Typography>
            <Field
              id="mapping-audio-rate-x"
              type="number"
              label={t.mappingAudioRateX}
              value={audio.rateText}
              onChange={(e) => setAudio({ ...audio, rateText: e.target.value })}
              inputProps={{ min: 0, step: 'any' }}
            />
            <Field
              id="mapping-audio-ttfa-ms"
              type="number"
              label={t.mappingAudioTtfaMs}
              value={audio.ttfaText}
              onChange={(e) => setAudio({ ...audio, ttfaText: e.target.value })}
              inputProps={{ min: 0, step: 1 }}
            />
            <SelectField
              id="mapping-audio-concurrency-limit"
              label={t.mappingAudioConcurrencyLimit}
              value={audio.limit}
              onChange={(e) =>
                setAudio({ ...audio, limit: e.target.value as AudioConcurrencyLimit | '' })
              }
            >
              <option value="">{t.mappingAudioConcurrencyLimitUnknown}</option>
              <option value="performance">{t.mappingAudioConcurrencyLimitPerformance}</option>
              <option value="resources">{t.mappingAudioConcurrencyLimitResources}</option>
              <option value="cap">{t.mappingAudioConcurrencyLimitCap}</option>
            </SelectField>
            <Field
              id="mapping-audio-realtime-concurrency"
              type="number"
              label={t.mappingAudioRealtimeConcurrency}
              value={audio.limit === '' ? '' : audio.countText}
              onChange={(e) => setAudio({ ...audio, countText: e.target.value })}
              disabled={audio.limit === ''}
              required={audio.limit !== ''}
              inputRef={audioCountRef}
              inputProps={{ min: 0, max: AUDIO_COUNT_MAX, step: 1 }}
              {...(audioPairIncomplete(audio)
                ? {
                    error: true,
                    helperText: t.mappingAudioRealtimeConcurrencyRequired(audio.limit),
                  }
                : {})}
            />
          </>
        )}
        {/* THREE states, not a checkbox, and `unknown` is the empty option --
            the shared SelectField renders it as a real, selectable value with
            a permanently shrunk label, exactly as three other screens already
            do for their "follow global"/"auto" empty state. A tri-state
            checkbox exists nowhere in this portal; do not build one.

            The helper line appears only while UNKNOWN is selected, and it says
            something DIFFERENT per capability because the honest answer is
            different: vision comes back on its own from a real llama.cpp
            /props upstream, MTP never comes back at all. One uniform "let
            detection decide again" would be a promise the gateway does not
            keep. */}
        <SelectField
          id="mapping-is-mtp"
          label={t.mappingIsMtp}
          value={isMtp}
          onChange={(e) => setIsMtp(e.target.value as CapabilityChoice)}
          {...unknownHint(isMtp, t.mappingIsMtpUnknownHint)}
        >
          <option value="">{t.mappingCapabilityUnknown}</option>
          <option value="yes">{t.mappingCapabilityYes}</option>
          <option value="no">{t.mappingCapabilityNo}</option>
        </SelectField>
        <SelectField
          id="mapping-vision-capable"
          label={t.mappingVisionCapable}
          value={visionCapable}
          onChange={(e) => setVisionCapable(e.target.value as CapabilityChoice)}
          {...unknownHint(visionCapable, t.mappingVisionCapableUnknownHint)}
        >
          <option value="">{t.mappingCapabilityUnknown}</option>
          <option value="yes">{t.mappingCapabilityYes}</option>
          <option value="no">{t.mappingCapabilityNo}</option>
        </SelectField>
        {/* image offers NO "no" choice, unlike its two neighbours above:
            reservedManualVerdicts refuses (image, no) because a manual no
            outranks every automated source forever and would permanently
            mask the sd-server capability probe (sdcpp_capabilities), the
            one writer entitled to state it. When that probe HAS stated it,
            the option is rendered disabled so the control shows the stored
            verdict -- a value without an option renders blank, which reads
            as unknown -- while it still cannot be picked. The unknown hint
            names where the probe reaches, and says the operator decides
            everywhere else. */}
        <SelectField
          id="mapping-image-capable"
          label={t.mappingImageCapable}
          value={imageCapable}
          onChange={(e) => setImageCapable(e.target.value as CapabilityChoice)}
          {...unknownHint(imageCapable, t.mappingImageCapableUnknownHint)}
        >
          <option value="">{t.mappingCapabilityUnknown}</option>
          <option value="yes">{t.mappingCapabilityYes}</option>
          {imageCapableSeed === 'no' && (
            <option value="no" disabled>
              {t.mappingCapabilityNo}
            </option>
          )}
        </SelectField>
        {/* image_edit is the MIRROR of image above: it offers NO "yes", because
            the gateway DERIVES the capability (image: yes and no image_edit: no
            row), so unknown already means "edit is on" and a yes would be inert.
            What the control exists for is the opt-out -- "no" -- which the
            backend allows precisely because (image, no) is reserved: a
            separate image_edit row is how an operator removes edit from a model
            that still generates images. Unknown DELETES the row, taking the
            opt-out back. A stored inert yes (the vocabulary is open, so one can
            exist) is rendered disabled so the control shows it instead of a
            blank that reads as unknown. */}
        <SelectField
          id="mapping-image-edit"
          label={t.mappingImageEdit}
          value={imageEdit}
          onChange={(e) => setImageEdit(e.target.value as CapabilityChoice)}
          {...unknownHint(imageEdit, t.mappingImageEditUnknownHint)}
        >
          <option value="">{t.mappingCapabilityUnknown}</option>
          {imageEditSeed === 'yes' && (
            <option value="yes" disabled>
              {t.mappingCapabilityYes}
            </option>
          )}
          <option value="no">{t.mappingCapabilityNo}</option>
        </SelectField>
        {/* speech and transcription follow the image control above exactly:
            unknown and yes are the picks, and there is NO "no" choice because
            reservedManualVerdicts refuses (speech, no) and (transcription, no)
            -- a manual no outranks every automated source forever and would
            permanently mask the audio.cpp /v1/models probe (audiocpp_models),
            the one writer entitled to state it. When that probe HAS stated it,
            the option is rendered disabled so the control shows the stored
            verdict instead of a blank that reads as unknown. "yes" is the
            operator's override of that probe and the fallback where it has
            stated nothing (a model the listing does not name, or a model an
            agent older than 0.9.1 launches): the server agent reports the
            probe's verdict for a model it launches since 0.9.1, and the
            unknown hint says when to set it by hand. */}
        <SelectField
          id="mapping-speech-capable"
          label={t.mappingSpeechCapable}
          value={speechCapable}
          onChange={(e) => setSpeechCapable(e.target.value as CapabilityChoice)}
          {...unknownHint(speechCapable, t.mappingSpeechCapableUnknownHint)}
        >
          <option value="">{t.mappingCapabilityUnknown}</option>
          <option value="yes">{t.mappingCapabilityYes}</option>
          {speechCapableSeed === 'no' && (
            <option value="no" disabled>
              {t.mappingCapabilityNo}
            </option>
          )}
        </SelectField>
        {/* speech_streaming and speech_clone refine speech, and follow it exactly:
            unknown and yes are the picks, (speech_streaming, no) and
            (speech_clone, no) are reserved for the audio.cpp /v1/models probe
            (its per-model mode and task), and a stored no is shown disabled.
            The seed diff in submit() sends a control only when it MOVED, and no
            "no" option is ever pickable, so the reserved no is unreachable: the
            disabled option can only be the value the control opened with.
            Their manual yes is the ONLY enablement on an engine audio.cpp's
            probe does not reach -- sglang_omni has no capability probe at all
            (ADR-103). speech_streaming lets the speech handler relay
            stream=true as a stream. speech_clone does NOT enable cloning: it
            marks a model that NEEDS a reference voice, and the portal chat's
            speech picker hides such a model (#252), so its hint is shown in
            every state, not only while unknown. */}
        <SelectField
          id="mapping-speech-streaming"
          label={t.mappingSpeechStreaming}
          value={speechStreaming}
          onChange={(e) => setSpeechStreaming(e.target.value as CapabilityChoice)}
          {...unknownHint(speechStreaming, t.mappingSpeechStreamingUnknownHint)}
        >
          <option value="">{t.mappingCapabilityUnknown}</option>
          <option value="yes">{t.mappingCapabilityYes}</option>
          {speechStreamingSeed === 'no' && (
            <option value="no" disabled>
              {t.mappingCapabilityNo}
            </option>
          )}
        </SelectField>
        <SelectField
          id="mapping-speech-clone"
          label={t.mappingSpeechClone}
          value={speechClone}
          onChange={(e) => setSpeechClone(e.target.value as CapabilityChoice)}
          helperText={t.mappingSpeechCloneHint}
        >
          <option value="">{t.mappingCapabilityUnknown}</option>
          <option value="yes">{t.mappingCapabilityYes}</option>
          {speechCloneSeed === 'no' && (
            <option value="no" disabled>
              {t.mappingCapabilityNo}
            </option>
          )}
        </SelectField>
        {/* speech_voice_design marks a model that accepts a natural-language
            voice description (voice design): the portal chat's speech composer
            then offers a description field and sends it upstream as the
            OpenAI-style `instructions`. No probe states it -- sglang_omni has no
            capability probe (ADR-103), and that is where a voice-design model
            such as Ming-3.0-tts-0.5B runs -- so the operator's manual yes is the
            only enablement. Like its siblings it offers unknown and yes only,
            sends only when moved from the seed, and renders a stored no (none is
            expected) disabled instead of blank. Its hint is shown in every
            state, because it says what the yes turns on. */}
        <SelectField
          id="mapping-speech-voice-design"
          label={t.mappingSpeechVoiceDesign}
          value={speechVoiceDesign}
          onChange={(e) => setSpeechVoiceDesign(e.target.value as CapabilityChoice)}
          helperText={t.mappingSpeechVoiceDesignHint}
        >
          <option value="">{t.mappingCapabilityUnknown}</option>
          <option value="yes">{t.mappingCapabilityYes}</option>
          {speechVoiceDesignSeed === 'no' && (
            <option value="no" disabled>
              {t.mappingCapabilityNo}
            </option>
          )}
        </SelectField>
        <SelectField
          id="mapping-transcription-capable"
          label={t.mappingTranscriptionCapable}
          value={transcriptionCapable}
          onChange={(e) => setTranscriptionCapable(e.target.value as CapabilityChoice)}
          {...unknownHint(transcriptionCapable, t.mappingTranscriptionCapableUnknownHint)}
        >
          <option value="">{t.mappingCapabilityUnknown}</option>
          <option value="yes">{t.mappingCapabilityYes}</option>
          {transcriptionCapableSeed === 'no' && (
            <option value="no" disabled>
              {t.mappingCapabilityNo}
            </option>
          )}
        </SelectField>
        {/* transcription_streaming is speech_streaming's transcriber twin: same
            rules, (transcription_streaming, no) reserved for the probe. */}
        <SelectField
          id="mapping-transcription-streaming"
          label={t.mappingTranscriptionStreaming}
          value={transcriptionStreaming}
          onChange={(e) => setTranscriptionStreaming(e.target.value as CapabilityChoice)}
          {...unknownHint(transcriptionStreaming, t.mappingTranscriptionStreamingUnknownHint)}
        >
          <option value="">{t.mappingCapabilityUnknown}</option>
          <option value="yes">{t.mappingCapabilityYes}</option>
          {transcriptionStreamingSeed === 'no' && (
            <option value="no" disabled>
              {t.mappingCapabilityNo}
            </option>
          )}
        </SelectField>
        {/* realtime gates GET /v1/realtime. It is operator-stated only (no probe writes
            it, see routing.CapabilityRealtime), so, like embedding and rerank below, all
            three states are offered. */}
        <SelectField
          id="mapping-realtime-capable"
          label={t.mappingRealtimeCapable}
          value={realtimeCapable}
          onChange={(e) => setRealtimeCapable(e.target.value as CapabilityChoice)}
          {...unknownHint(realtimeCapable, t.mappingRealtimeCapableUnknownHint)}
        >
          <option value="">{t.mappingCapabilityUnknown}</option>
          <option value="yes">{t.mappingCapabilityYes}</option>
          <option value="no">{t.mappingCapabilityNo}</option>
        </SelectField>
        {/* decision follows speech: yes is the operator's override of the
            decision-model probe, and (decision, no) is reserved for that
            probe, so no is only ever shown, disabled, when it is stored. */}
        <SelectField
          id="mapping-decision-capable"
          label={t.mappingDecisionCapable}
          value={decisionCapable}
          onChange={(e) => setDecisionCapable(e.target.value as CapabilityChoice)}
          {...unknownHint(decisionCapable, t.mappingDecisionCapableUnknownHint)}
        >
          <option value="">{t.mappingCapabilityUnknown}</option>
          <option value="yes">{t.mappingCapabilityYes}</option>
          {decisionCapableSeed === 'no' && (
            <option value="no" disabled>
              {t.mappingCapabilityNo}
            </option>
          )}
        </SelectField>
        {/* decision_openai is decision's twin for a model that answers POST
            /v1/decisions natively: the same rule, yes as the operator's
            override of the probe and no reserved for it. */}
        <SelectField
          id="mapping-decision-openai-capable"
          label={t.mappingDecisionOpenaiCapable}
          value={decisionOpenaiCapable}
          onChange={(e) => setDecisionOpenaiCapable(e.target.value as CapabilityChoice)}
          {...unknownHint(decisionOpenaiCapable, t.mappingDecisionOpenaiCapableUnknownHint)}
        >
          <option value="">{t.mappingCapabilityUnknown}</option>
          <option value="yes">{t.mappingCapabilityYes}</option>
          {decisionOpenaiCapableSeed === 'no' && (
            <option value="no" disabled>
              {t.mappingCapabilityNo}
            </option>
          )}
        </SelectField>
        {/* The route POST /v1/decisions takes for this mapping (advisory, from
            the saved row): next to the verdict selects it follows from. Empty
            means the mapping does not serve /v1/decisions, so nothing shows. */}
        {decisionsRouteLabel && (
          <Typography variant="caption" color="text.secondary">
            {t.mappingDecisionsRoute(decisionsRouteLabel)}
          </Typography>
        )}
        {systemOneRouteLabel && (
          <Typography variant="caption" color="text.secondary">
            {t.mappingSystemOneRoute(systemOneRouteLabel)}
          </Typography>
        )}
        {/* embedding and rerank are the OPERATOR-stated role capabilities and
            offer all three states, exactly like vision: nothing probes either
            one (an Ollama-declared "embedding" is the only incidental source)
            and neither (embedding, no) nor (rerank, no) is reserved, so no
            automated writer exists for a manual verdict to mask. They name the
            model's ROLE -- a vector encoder / a reranker rather than a text
            generator -- which the backend derives (routing.DeriveRole). */}
        <SelectField
          id="mapping-embedding-capable"
          label={t.mappingEmbeddingCapable}
          value={embeddingCapable}
          onChange={(e) => setEmbeddingCapable(e.target.value as CapabilityChoice)}
          {...unknownHint(embeddingCapable, t.mappingEmbeddingCapableUnknownHint)}
        >
          <option value="">{t.mappingCapabilityUnknown}</option>
          <option value="yes">{t.mappingCapabilityYes}</option>
          <option value="no">{t.mappingCapabilityNo}</option>
        </SelectField>
        <SelectField
          id="mapping-rerank-capable"
          label={t.mappingRerankCapable}
          value={rerankCapable}
          onChange={(e) => setRerankCapable(e.target.value as CapabilityChoice)}
          {...unknownHint(rerankCapable, t.mappingRerankCapableUnknownHint)}
        >
          <option value="">{t.mappingCapabilityUnknown}</option>
          <option value="yes">{t.mappingCapabilityYes}</option>
          <option value="no">{t.mappingCapabilityNo}</option>
        </SelectField>
        {/* Reasoning levels: only for a covered kind (llama.cpp, vLLM,
            llama-swap, Strata); elsewhere the gateway never sends a level,
            so the field would claim an effect that does not exist. */}
        {showReasoning && (
          <MappingReasoningField
            t={t}
            row={row}
            kind={reasoningKind}
            value={reasoning}
            onChange={setReasoning}
          />
        )}
        {/* metrics_locked stays a CHECKBOX: it is a policy flag over the
            numeric metrics, not a capability, and ADR-039 is explicit that it
            does not guard the capability table at all any more. */}
        <FormControlLabel
          control={
            <Checkbox
              checked={metricsLocked}
              onChange={(e) => setMetricsLocked(e.target.checked)}
            />
          }
          label={t.mappingMetricsLocked}
        />
      </Box>
      <Box sx={{ display: 'flex', gap: 1.5 }}>
        <Button type="submit" variant="contained" disabled={busy}>
          {editing ? t.mappingSave : t.mappingCreate}
        </Button>
        <Button type="button" variant="text" color="secondary" onClick={onCancel}>
          {t.cancel}
        </Button>
      </Box>
    </Box>
  );
}
