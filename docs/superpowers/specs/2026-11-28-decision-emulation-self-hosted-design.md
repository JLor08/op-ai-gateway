# Decision emulation on self-hosted chat models (issue #380, part 2) — design

Branch-local. Extends the shipped subscription emulation (ADR-123, `docs/architecture`
Compatibility §3.9/§3.10 "emulated route", External Vendor Accounts §4.2) to self-hosted
applications and `server_agent` runtime specs. The user asked for it ("ja dann erweiter das
noch") after agreeing that chat completions with `response_format` is the default upstream
call. Everything else below is the controller's call.

## 1. What changes

- `emulate` becomes a **stored** value of `decisions_mode` and `systemone_mode` on applications
  and `server_agent` runtime specs (plain text columns, no migration). Each endpoint opts in on
  its own. `auto` never picks emulate.
- The **token opt-in** `decisions_emulation` stays mandatory: a mapping whose mode for the
  endpoint is `emulate` is a candidate (and is listed) only for a token with the opt-in. For
  every other token the mapping behaves as if that endpoint had no route.
- No verdict is needed on the emulate route: an unprobed chat model is a candidate.
- The upstream call is the provider's ordinary buffered chat completion: the shared
  OpenAI-compatible client renders `inference.Request.OutputSchema` as
  `response_format: {"type":"json_schema","json_schema":{"name","schema","strict"}}`; the Ollama
  client renders it as Ollama's `format` (the JSON schema object). Every other client still
  ignores it.
- `reasoning_effort`: the emulator's `low` is sent only to the OpenAI subscription target; for
  every self-hosted target the gateway clears it (many chat templates and servers reject or
  misread it).
- Marking, usage, capture, errors: exactly as on the subscription route (header
  `X-OP-Decision-Emulated: chat`, `decision_emulated = true`). `provider_path` is the chat path
  the client posts to (the OpenAI-compatible `/v1/chat/completions` under the application's
  prefix, Ollama `/api/chat`).

## 2. Which kinds may emulate

`routing.DecisionEmulationCapableKind(kind string) bool`, judged on the effective kind (spec type
for a `server_agent` mapping with a spec, else the application type):
- yes: application types `vllm`, `llama_cpp`, `llama_swap`, `litellm`, `ollama`; runtime spec
  types `vllm`, `llama_cpp`, `sglang`, `ollama`, `custom`, `tgi` (and any other spec type that is
  a chat engine — the implementer checks `runtime_spec_type.go`).
- no: `vllm_sr`, `strata`, `stable_diffusion_cpp`, `audio_cpp`, image/audio-only spec types,
  `mock`, every vendor type (vendors keep the account switch of part 1).
- A `server_agent` mapping without a spec: no.

Save guards mirror the `translate` guards: `400 application.decision_emulation_unsupported`
(request sets an `emulate` mode for an incapable type, on create or on an update that sends
`type`), `409 application.decision_emulation_conflict` (the stored type is incapable),
`400 runtime_spec.decision_emulation_unsupported`. Retyping an application to an incapable type
resets a stored `emulate` to `auto`.

## 3. Routing

- `EffectiveDecisionsRoute` / `EffectiveSystemOneRoute` with mode `emulate` return
  `(emulate, DecisionEmulationCapableKind(kind))`, verdicts ignored. They stay token-free; every
  caller that admits or lists a mapping additionally requires `token.DecisionsEmulation` when
  the route is `emulate`.
- Candidacy (`filterCapable` / `candidateCapable` / `decisionRouteServes`, session-pin read,
  server-override filter, group member pool): an ordinary application with the endpoint's mode
  `emulate` passes the `any_decision` gate without a verdict iff the token opted in and the kind
  is capable. A `server_agent` mapping whose **effective spec mode** is `emulate` likewise; the
  implementer reads the spec at candidacy if the resolver can (preferred), otherwise documents the
  fallback, which must not admit an unprobed non-emulate `server_agent` mapping. The token is
  threaded to every path that filters candidates (including the server override).
- `applicationServesEndpoint` keeps removing only `disabled`.
- After the resolve, `decisionsRoute` / `systemOneRoute`: a target whose effective mode for the
  endpoint is `emulate` takes the emulate route (sets `DecisionEmulated` on its copy) when the
  token opted in, else `404 routing.model_not_capable` (recorded like the other post-resolve
  refusals). The vendor branch of part 1 is unchanged.
- No account-like preference: a native-capable sibling and an emulating sibling of one name
  compete by the ordinary scoring.

## 4. Listings and the probe

- Every listing that judges a decision route (`MappingServesDecisionEndpoint`,
  `DecisionRouteExists`, the portal folds behind `ModelDTO.Decision` and the decisions flavor,
  `GET /v1/systemone/models`, the unknown-model redirect hint, `ModelOffering.Capable`) treats an
  `emulate` route as served only for an opted-in token; the folds take the token.
- The portal mapping DTO's `decisions_route` / `systemone_route` report `"emulate"`.
- The verdict probe skips a mapping whose effective `decisions_mode` and `systemone_mode` are each
  `emulate` or `disabled` (no point asking a chat model the probe); a mapping with one native
  endpoint is still probed as today.
- The decisions-only rule is unchanged (flavors only). An operator who wants a chat model to keep
  serving chat leaves its text flavors on.

## 5. Portal UI

Both mode dropdowns (application form and runtime spec form) offer `emulate` for a capable kind
only (hand-copy `DecisionEmulationCapableKind` next to the existing kind helpers), label
"Emulate (chat model)" / "Emulieren (Chat-Modell)", with a short note (estimated, uncalibrated
probabilities; tokens must opt in; answers marked). The mapping route label shows "Emulated".
The new error codes map to i18n texts.

## 6. Not verified live

`response_format` json_schema on each engine, and Ollama `format` with a schema.
