# Per-model reasoning levels — design

Status: draft for review · Branch: `feat/model-reasoning-levels`

## Intent and why

Qwen 4 is out, and there is no way to choose its reasoning effort. Today the gateway knows nothing about the effort a model supports:

- No model or mapping carries a reasoning setting, and `/v1/models` says nothing about it.
- The effort reaches llama.cpp/vLLM only for Anthropic-format requests from tokens with `claude_effort_compatibility` on, and it is forwarded verbatim.
- OpenAI chat `reasoning_effort` is not read at all on the translate path.
- The portal chat cannot send an effort.
- gateway-connect hard-codes Qwen 3.8's levels by model name.

Models disagree on their levels: Qwen 3.8 has `low`, `medium` and `xhigh`; Qwen 4 has `off`, `low`, `high` and `xhigh` with default `high`, and no `medium`. A value the model does not know makes the backend fail.

The user wants:

- the reasoning ability to be a property of the model in the gateway;
- the gateway to publish it in `/v1/models`;
- the portal chat to offer the choice;
- gateway-connect to read it instead of hard-coding it.

User decisions:

- The gateway detects the levels automatically where the backend reports them (llama.cpp `/props`), and an operator can override them by hand.
- Stored per mapping, next to the capabilities (approach A).
- A requested level the model does not have is mapped to the nearest available level.
- The per-token `claude_effort_compatibility` switch becomes unnecessary.

## Goals

- Each mapping has a reasoning setting:
  - an ordered list of levels;
  - a default level;
  - a source (`manual` or `llama_cpp_props`) and a checked-at time, like capability verdicts.
- Automatic detection from llama.cpp `GET /props` → `chat_template_caps.reasoning_effort_levels` (ordered low→high, llama.cpp PR #31271). It runs as part of the existing `/props` capability probe.
  - An older build without the field leaves the setting unknown and changes nothing.
  - A manual setting always wins over a probe, with the same rank rule as `capabilitySourceRank`.
- The mapping form offers three states, plus a default selector when levels are set:
  - **automatisch**: no manual row; the probe's value or unknown applies;
  - **Stufen festlegen**: a manual ordered list;
  - **kein Reasoning**: a manual explicit "none" that a probe cannot overwrite.
- `/v1/models` adds `"reasoning": {"levels": [...], "default": "..."}` to a model row when the model has levels; the key is absent otherwise. The LM Studio listing gets the same field.
  - A model offered by several mappings shows the intersection of their levels, in canonical order. An empty intersection means no `reasoning` key.
  - Fail-closed, like Vision/Image (*builder-check call*): a covered mapping with no row (unknown) or an explicit "none" makes the intersection empty. Operators fix an older backend build by setting its levels manually. Mappings of uncovered kinds (vendor, …) do not take part. A model group gets the intersection of its members under the same rule.
  - The default is the common default if all mappings agree. Otherwise it is the intersection level nearest to the default of the lowest-ID mapping, using the mapping rule below.
- Requests to llama.cpp/vLLM targets:
  - The effort is read from every format: OpenAI chat `reasoning_effort`, Responses `reasoning.effort`, and Anthropic `output_config.effort`, plus `thinking: {"type":"disabled"}` read as `off`.
  - It is always read, with no token switch.
  - It is mapped to the target mapping's levels and sent in the form the backend accepts (see "Sending").
- Requests to a llama.cpp/vLLM mapping without levels: any requested effort is dropped (not forwarded), so an unsupported value can no longer make the backend fail.
- Portal chat: a "Reasoning" selector in the chat settings for models whose `/api/portal/models` entry has levels.
  - It is preselected with "Standard des Modells", which sends nothing.
  - It is stored in the chat's run settings and sent on every run of that chat.
  - It is hidden for models without levels, like the image settings.
- gateway-connect: the Codex catalog takes `supported_reasoning_levels` and the default from `/v1/models` `reasoning`, and the Qwen 3.8 name rule is removed.
  - If `reasoning` is absent, an entry keeps its existing catalog levels. This is the same "preserve local settings" rule as today.
  - Claude Code descriptions add a "Reasoning" label when levels exist.

## Non-goals

- No reasoning control for vendor providers. OpenAI Responses, the Anthropic Messages vendor, Gemini and the subscription accounts keep today's behaviour: the effort is passed or mapped as now and is not subject to the per-mapping levels.
- No Ollama or sd.cpp support (out of scope today, as in compatibility-and-inference §9.2).
- No reasoning *budget* (token counts); levels only.
- No change to how reasoning output is displayed in the chat.
- No graphical effort control for Claude Desktop, which offers none for gateway aliases.

## Anti-goals

- A request that worked before now fails because of the effort. For example, a Codex `medium` on Qwen 4 must not become a 400 or 500.
- Sending `enable_thinking: false` together with a non-`off` effort. llama.cpp rejects it, and some backends then ignore the off switch.
- A probe overwriting an operator's manual setting.

## Approaches considered

- **A — per-mapping reasoning table next to the capabilities (chosen).** Levels originate on the server that serves the model, which is where the probe runs. Manual override works with the existing source/rank logic. Different backend builds behind one model are representable.
- **B — a setting on the model (next to visibility and groups).** It is simpler to maintain by hand, but the probe runs per server and has no clean place to write. Rejected because it fits automatic detection badly.
- **Rejected — levels as yes/no capability rows** (`reasoning_low: yes`, …). It would reuse the verdict table, but the default and the order do not fit, and every new level would need a new capability.

## Design

### Canonical levels and mapping rule

- Canonical order: `off < minimal < low < medium < high < xhigh < max`.
- Aliases accepted on input: `none` → `off`, `disabled` → `off`.
- Any other unknown string is treated as "no request", so the model default applies.

Mapping a requested level `r` onto a mapping's ordered levels `L`:

- If `r` is in `L`, use it.
- If `r` is `off` and `L` has no `off`, use the lowest level of `L`.
- Otherwise use the level of `L` with the smallest rank distance to `r`, excluding `off`. On a tie, use the higher level (`medium` on Qwen 4 → `high`). `max` above `L` → the highest level of `L`; `minimal` below `L` → the lowest non-`off` level.
- If the mapped level differs from the requested one, write one structured debug log line with the requested level, the applied level, the mapping and the model.

### Storage (backend `gateway/backend`)

- New migration: table `model_mapping_reasoning` with columns:
  - `mapping_id` (primary key, foreign key to mappings, cascade delete);
  - `levels` (text, a JSON array of canonical names in canonical order; an empty array means explicit "no reasoning");
  - `default_level` (text, empty when `levels` is empty);
  - `source` (`manual` | `llama_cpp_props`);
  - `checked_at`.
  - Must work on SQLite and Postgres; run the Postgres subtests with the DSN, as CI does.
- Write rules:
  - A probe write is skipped when a `manual` row exists.
  - Clearing manual ("automatisch") deletes the row, so the next probe may write.
- Validation:
  - levels must be canonical names, unique and in canonical order;
  - the default must be one of the levels;
  - `off` must not be the only level.
- The `/props` probe parser (`provider/model_info.go`, which already reads `chat_template_caps`) also extracts `reasoning_effort_levels` and the template's default effort, if `/props` reports one.
  - If no default is reported, the default is the highest level `≤ high`, else the lowest level.
  - Stored names are always canonical (*builder-check call*): llama.cpp only probes `minimal…max`, which are all canonical, and manual entries are chosen from the canonical list. A probed name outside the list is dropped and logged; the rest of the list is kept. `off` is always sent as `enable_thinking: false`, never as a `reasoning_effort` value. llama.cpp itself maps `none` that way (llama.cpp #32753), so this works for templates that only know `none`.
  - `off` is added to probed levels only if `/props` signals a thinking on/off toggle. The builder checks the current llama.cpp `/props` fields for this; otherwise `off` comes only from a manual setting.

### API and admin UI

- The mapping create/update API gets `reasoning: {"mode": "auto"|"levels"|"none", "levels": [...], "default": "..."}`. The read DTO includes the effective setting and its source.
- `MappingForm.tsx` gets a "Reasoning-Stufen" field:
  - a mode select;
  - for `levels`, a checkbox per canonical level plus a default select;
  - a hint "automatisch erkannt (llama.cpp) · geprüft am …" or "manuell".
  - i18n in German and English.
- The portal model DTO (`ModelDTO`, `/api/portal/models`) carries the aggregated `reasoning`, for the chat and for `/v1/models`.

### Request path

The rules apply to the translate path (`compat/*` → `inference` → `provider/openai_compatible.go`) and to native passthrough (`native_effort_injection.go`, `native_passthrough.go`).

**Covered target kinds (*builder-check call*).** The rule covers the chat-template set (`targetUsesChatTemplateKwargs`): llama.cpp and vLLM, including agent-managed runtimes. **llama_swap joins the set**, because it fronts llama-server (or vLLM), forwards `chat_template_kwargs`, and is already probed via the `{model}` `/props` path.
- Reasoning rows exist only for mappings of a covered kind. The probe writes only for them, and the mapping form shows the field only for them. A row left on a mapping whose kind later changes is ignored at read time.
- For every other target, today's behaviour stays exactly as it is. The newly parsed sources are cleared on those targets, as `applyChatTemplateEffortPolicy` already does for the Anthropic flavor. The newly parsed sources are OpenAI chat `reasoning_effort`, Anthropic `output_config.effort` and `thinking`. Responses `reasoning.effort` keeps flowing to vendor and subscription targets as today.

- **Parsing:** `ParseOpenAIChatCompletions` reads `reasoning_effort`. Anthropic parsing reads `output_config.effort` and `thinking.type == "disabled"` unconditionally.
  - Precedence: `output_config.effort` over `thinking`.
  - The existing 400 for a malformed `output_config` stays.
- **Gating:** `claude_effort_compatibility` is no longer consulted anywhere (see "Token switch").
- **Resolution** happens after routing picks the mapping:
  - mapping has levels → map the requested level;
  - no level requested → send nothing (the backend uses its own default);
  - mapping has no levels or unknown → drop any requested effort.
- **Sending:**
  - Non-`off` level → `chat_template_kwargs.reasoning_effort = level`, plus top-level `reasoning_effort` as today. Never `enable_thinking`.
  - `off` → `chat_template_kwargs.enable_thinking = false` only. No `reasoning_effort`, neither top-level nor in the kwargs.
- **Native passthrough (*builder-check call*):** the gateway rewrites the forwarded body, so the rules above hold on this path too.
  - It reads the requested level from the client's own fields: Responses `reasoning.effort`, Anthropic `output_config.effort` / `thinking`, top-level `reasoning_effort`, or a client `chat_template_kwargs.reasoning_effort`.
  - It removes all of them from the body, and writes only the mapped result: `chat_template_kwargs.reasoning_effort` for a level, `chat_template_kwargs.enable_thinking: false` for `off`, nothing when the mapping has no levels.
  - The existing 400 conflict check stays and compares the client's fields against each other before mapping, so `medium` in both fields is consistent and is then mapped to `high`.
  - A client-supplied `chat_template_kwargs.enable_thinking` is left as the client sent it, and the gateway adds no effort in that case.
- **Other providers are untouched:**
  - the OpenAI Responses provider keeps its effort and default;
  - Gemini keeps its mapping;
  - the Anthropic vendor still drops the effort;
  - decision emulation's constant `low` passes through the same mapping when its target is llama.cpp/vLLM.

### Token switch `claude_effort_compatibility`

- No longer consulted.
- The column stays; no destructive migration.
- The portal toggles in `TokenList.tsx` and `ServiceTokensSection.tsx` are removed.
- The token API keeps accepting and returning the field as a deprecated no-op, marked deprecated in openapi, so existing clients do not break.
- Docs: compatibility-and-inference §9.2 and ADR-059 are rewritten as superseded by this design; a new ADR records it. The glossary term is updated.

### Portal chat

- `ChatRunSettings` gains `reasoning_effort` (string; empty means model default).
- The chat body builder (`gateway/chat_runs.go`) sends it as `reasoning_effort` on the chat-completions request when non-empty.
- `PrepareChatRun` clears a stored effort that the chat's current model does not offer, so it self-heals like the server override.
- The chat settings UI shows a select with "Standard des Modells (<default>)" plus the model's levels, with German labels for `off` and the others: Aus, Minimal, Niedrig, Mittel, Hoch, Sehr hoch, Maximal.

### gateway-connect

- Codex catalog (`internal/target/codex/catalog.go`):
  - from `/v1/models` `reasoning`, set `supported_reasoning_levels`, one entry per level with a generic German description; set `default_reasoning_level` and `supports_reasoning_effort_updates: true`;
  - map `off` → `none`, which is Codex's name;
  - remove `qwenLevels`, `qwenReasoningLevels` and `setQwenDefaults`;
  - if `reasoning` is absent, keep the entry's existing levels.
- `codex/gateway.go` still validates `model_reasoning_effort` against `supported_reasoning_levels`.
- Claude Code (`claudecode/settings.go`, `descriptions.go`): add the label "Reasoning" to a model's description when `reasoning` exists, in the same capability-label style.
- `gatewayapi` needs no change: rows are maps.
- The `version.Version` of gateway-connect is bumped once (minor).
- User guide: the Qwen 3.8 reasoning table is replaced with a description of the data-driven levels.

### Docs

- `docs/architecture`: compatibility-and-inference §9.2 rewritten, a new ADR, building-block and persistence (migration), openapi for `/v1/models` and the mapping API, risks.
- Risks to record: backends without `/props` levels need manual entry, and a stale probe after a backend upgrade until the next probe.
- README and the user guide where reasoning is mentioned.

## Constraints

- Both DB drivers, with migrations registered in the existing numbered migration list.
- golangci-lint per module; frontend `format:check`, no ES2023 lib.
- Sonar: 0 findings attributed to the branch.
- English repo text, German UI text; no local host names.
- Squash-merge commit bodies must be substantive.

## Testing

- **Backend unit tests:**
  - the mapping rule table (every canonical level × Qwen 3.8 / Qwen 4 / single-level / with and without `off`);
  - the probe parser with `/props` fixtures (with levels, without the field, with a thinking toggle);
  - aggregation (intersection, defaults agree / disagree);
  - the store write rules (manual wins, auto clears) on SQLite and Postgres.
- **Request path tests** for each format × llama.cpp/vLLM:
  - level in the list;
  - level mapped;
  - `off`, checking the exact `enable_thinking`-only body;
  - no level;
  - mapping without levels, effort dropped;
  - vendor provider untouched;
  - token switch ignored (on and off behave the same).
  - Native passthrough conflicts.
- **Frontend:** mapping form modes and validation; chat select visibility, value persistence and self-heal; token toggles gone.
- **gateway-connect:** catalog from `reasoning`, the `off` → `none` mapping, the absent-`reasoning` keep rule, and no Qwen rule left.
- **Manual:** a real llama.cpp build with a Qwen 4 GGUF, if available, for probe and request checks; otherwise a recorded `/props` fixture.

## Left to the builder

- Exact migration number, table/column naming within repo conventions, and the DTO field placement.
- Which existing probe trigger and cadence are reused.
- Test file layout.
- The exact German level descriptions in the Codex catalog.
- How the template default and the thinking toggle are read from `/props`, within the rules above.
