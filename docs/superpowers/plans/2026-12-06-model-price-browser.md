# Model Price Browser Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** In System settings, a modal lists every model of the active price list with its list prices and admin overrides, and it is the only place where the admin sets, edits and removes overrides.

**Architecture:**
- A new admin read route returns the list entries and the stored overrides, kept separate.
- The modal saves through the existing settings PUT.
- `Table.Lookup` checks overrides along its existing candidate chain, so an override set on a listed id (for example `gemini/…`) applies wherever that entry would.
- The old "Model prices" panel is removed.

**Tech Stack:** Go (`gateway/backend`, module `op-ai-gateway`); React/TS/MUI (`gateway/frontend`), vitest.

**Spec:** `docs/superpowers/specs/2026-12-06-model-price-browser-design.md`

## Global Constraints

- **Route:** `GET /api/system/price-list/models`. It requires `requireMethod` GET and `requireWebScope(w, r, "system")`, and the service checks `isSystem(principal)`, returning `ErrPrincipalForbidden` otherwise.
- **Response:** `{data: [{id, list?, override?}]}`, sorted by id.
  - `list`: `{input_per_mtok, output_per_mtok, cache_read_per_mtok, cache_write_per_mtok, input_above_200k_per_mtok, output_above_200k_per_mtok}`.
  - `override`: `{input_per_mtok, output_per_mtok, cache_read_per_mtok, cache_write_per_mtok}`.
  - All figures are USD per 1M tokens, rounded with `roundPerMillion`.
  - Every list entry is returned, including 0/0 entries. An override name absent from the list carries `override` only.
- **Saving:** unchanged, `PUT /api/system/settings` with `vendor_model_price_overrides`, which is the whole JSON object `{"<model>": {input, output, cache_read?, cache_write?}}` in USD per 1M tokens.
  - Validation is the existing `pricing.ParseOverrides`. The 400 code is `system.price_overrides_invalid`.
- **Override matching:** `Lookup` builds the same candidate list as today: exact, `<provider>/exact`, prefix-stripped, then date-stripped variants.
  - At each candidate it checks `overrides[c]` before `models[c]` (snapshot entries still need `Priced()`).
  - The first hit wins.
- **Frontend:**
  - Every string in de and en.
  - Run `npm run format:check`.
  - The TS lib predates ES2023: no `findLast` or `toSorted`.
  - Never use `toBeInstanceOf(Blob)`.
- **Backend:**
  - Run `golangci-lint fmt --diff` and `golangci-lint run`, which cover gofumpt and gocritic.
  - Run `go test ./internal/archtest/ -count=1` after import changes.
  - Regenerate `api_tracing_gen.go` with gowrap or hand-write the method in the generated style; do not reformat unrelated parts.
- **Commits:** conventional, in English, with a substantive body. No Claude attribution or co-author trailer.

## Review Focus

1. **An override on a prefixed list id applies to a bare request.** An override on `gemini/gemini-x` prices a request for model `gemini-x` on vendor `google`. (Task 1 tests this.)
2. **An exact override still wins.** An override on the exact requested name beats a snapshot entry for that name. A dated snapshot entry still beats an override on the undated name. (Task 1 tests this.)
3. **Saving round-trips.** Editing one override in the modal does not drop or alter the other overrides. Cache prices left empty are stored as absent, which means the input price applies. (Task 2 tests this.)
4. **No other settings are written.** The modal's save writes only `vendor_model_price_overrides`. The page's global Save no longer sends overrides. (Task 2 tests this.)
5. **Unsaved changes are not silently lost.** Closing the modal with unsaved edits asks to confirm. (Task 2 tests this.)

---

### Task 1: Backend: list route and override matching

**Files:**
- Modify:
  - `internal/pricing/lookup.go`: `Lookup` override-per-candidate; new accessor.
  - `internal/portal/service_vendor_pricing.go`: service method and DTOs.
  - `internal/portal/api.go`, `api_tracing_gen.go`.
  - `internal/gateway/price_list_endpoints.go`: handler.
  - `internal/gateway/server.go`: route, next to `/api/system/price-list/upload`.
- Test:
  - `internal/pricing/models_test.go` (or `lookup_test.go`);
  - `internal/portal/service_price_list_test.go`;
  - `internal/gateway/price_list_endpoints_test.go`.

**Interfaces — produces:**
```go
// pricing
type Entries struct{ List, Overrides map[string]Price } // copies
func (t *Table) Entries() Entries
// portal
type PriceListModelPricesDTO struct {
    InputPerMTok float64 `json:"input_per_mtok"`; OutputPerMTok float64 `json:"output_per_mtok"`
    CacheReadPerMTok float64 `json:"cache_read_per_mtok"`; CacheWritePerMTok float64 `json:"cache_write_per_mtok"`
    InputAbove200kPerMTok float64 `json:"input_above_200k_per_mtok,omitempty"`; OutputAbove200kPerMTok float64 `json:"output_above_200k_per_mtok,omitempty"`
}
type PriceListModelDTO struct {
    ID string `json:"id"`
    List *PriceListModelPricesDTO `json:"list,omitempty"`
    Override *PriceListModelPricesDTO `json:"override,omitempty"` // above-200k fields always zero/absent
}
func (s *Service) PriceListModels(ctx context.Context, principal auth.Token) ([]PriceListModelDTO, error) // on the same API interface as PriceListStatus
```
The handler writes `{"data": [...]}`. Errors go through `writePriceListError`, so forbidden → 403.

- [ ] **Step 1: Failing tests.**
  - **`TestLookupOverrideOnPrefixedID`:** a table with snapshot `gemini/gemini-x` {in 1e-6, out 2e-6} and override `gemini/gemini-x` {in 5e-6, out 6e-6}. `Lookup("google","gemini-x","")` returns the override price.
  - **`TestLookupExactOverrideWins`:** an override on `m` beats snapshot `m`.
  - **`TestLookupDatedSnapshotBeatsUndatedOverride`:** snapshot `m-2025-01-01` {in 1e-6} and override `m` {in 9e-6}. `Lookup("", "m-2025-01-01", "")` returns the snapshot price. `Lookup("", "m-2025-02-02", "")` returns the override.
  - **`TestTableEntries`:**
    - `List` holds every snapshot entry, 0/0 ones included.
    - `Overrides` holds the overrides.
    - Mutating the returned maps does not change the table.
  - **`TestPriceListModels`:**
    - A non-system principal gets `ErrPrincipalForbidden`.
    - With override `gpt-x` (absent from the list) and override `<an id in the embedded list>`, the result is sorted. That list id carries both `list` and `override`, `gpt-x` carries `override` only, and the figures are per 1M (for example input 3 for 3e-6 per token).
    - A 0/0 list entry is present with zeros.
  - **HTTP tests:**
    - GET with a system token → 200 with `data`.
    - A non-system web token → 403.
    - No auth → 401.
    - POST → 405.
- [ ] **Step 2: Run** `go test ./internal/pricing/ ./internal/portal/ ./internal/gateway/ -run 'Lookup|Entries|PriceListModels|PriceList' -count=1`. Expect FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** the same, then `go test ./internal/pricing/ ./internal/portal/ ./internal/gateway/ ./internal/archtest/ -count=1`, `golangci-lint fmt --diff` and `golangci-lint run ./...`. Expect PASS.
- [ ] **Step 5: Commit** `feat(pricing): list the price table with its overrides and match overrides along the lookup chain`.

### Task 2: Frontend: price browser modal as the only override editor

**Files:**
- Modify:
  - `src/api/system.ts`: type `PriceListModel` and `getPriceListModels()`.
  - `src/components/PriceListPanel.tsx`: button, override count, and the modal.
  - `src/components/SystemSettings.tsx`: remove the "Model prices" panel, `pendingPriceRows` and the override part of the global save. Pass what the modal needs (`updateSystemSettings`, current `vendor_model_price_overrides`, and a callback to reload settings).
  - `src/i18n.ts`.
- Create: `src/components/PriceBrowserDialog.tsx` (+ `.test.tsx`).
- Reshape or remove `src/components/ModelPriceTable.tsx` and its test. Keep the validation and serialisation helpers if reused, with their tests.

**Interfaces:**
- Consumes Task 1's route.
- `PriceBrowserDialog` props: `{open: boolean; onClose: () => void; t: Translation; api: Pick<PortalApi,'getPriceListModels'|'updateSystemSettings'>; onSaved: () => void}`.

**Behaviour** (strings verbatim):
- **Panel:**
  - Button "Modelle & Preise" / "Models & prices".
  - Line "{n} Overrides aktiv" / "{n} overrides active", hidden when there are 0.
- **Dialog:**
  - Title "Modelle & Preise (USD pro 1 Mio. Token)" / "Models & prices (USD per 1M tokens)".
  - Search field "Modell suchen" / "Search models", which filters by id substring, case-insensitively.
  - Toggle "Nur Overrides" / "Overrides only".
  - Columns: Model | Input | Output | Cache read | Cache write | >200k in/out | state.
  - An overridden row shows the override figures, a chip "Override", and the list figures as secondary text "Liste: …" / "List: …".
  - A 0/0 list row without an override shows "—" and "kein Preis" / "no price".
  - Empty cache prices show the input price, marked as the fallback.
- **Edit:**
  - The row edit action opens inputs for input, output, cache read and cache write, prefilled from the override, else from the list.
  - "Übernehmen" / "Apply" stages the change; "Override entfernen" / "Remove override" stages removal.
  - "Modell hinzufügen" / "Add model" stages a new name.
  - Validation is as `priceRowsValid`. Invalid input disables Apply and shows the existing invalid text.
- **Footer:**
  - "Speichern" / "Save" is enabled only with staged changes. It sends `updateSystemSettings({vendor_model_price_overrides: <full serialised override set>})`, then reloads the list and calls `onSaved`.
  - "Abbrechen" / "Cancel".
  - Closing with staged changes asks "Ungespeicherte Änderungen verwerfen?" / "Discard unsaved changes?".
  - A backend error shows in the dialog via `formatPortalError`.
- **Pagination:** the filtered list is paged at 50 rows (builder may use the repo's existing table pagination).

- [ ] **Step 1: Failing tests** (`PriceBrowserDialog.test.tsx`, `SystemSettings.test.tsx`, a PriceListPanel test):
  - It lists the models from the API, sorted, and the search narrows them.
  - "Overrides only" filters.
  - An overridden row shows the chip and the list price.
  - Editing one row and saving sends all other overrides unchanged plus the edited one. Empty cache fields are omitted in the JSON.
  - Removing an override and saving drops only that one.
  - Adding a model not in the list and saving includes it.
  - Invalid input disables Apply.
  - Close with staged changes asks to confirm; Cancel in the confirm keeps the dialog open.
  - A 400 `system.price_overrides_invalid` shows the localised error.
  - SystemSettings no longer renders the "Model prices" panel, and its global Save never sends `vendor_model_price_overrides`.
  - The panel shows the override count.
  - The de and en strings exist.
- [ ] **Step 2: Run** `npx vitest run <new/changed test files>`. Expect FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `npm test -- --run`, `npm run build`, `npm run lint` and `npm run format:check`. Expect PASS.
- [ ] **Step 5: Commit** `feat(portal): browse the price list and edit overrides in one modal`.

### Task 3: Docs and gates

**Files:**
- `docs/architecture/reference/api-surface.md` and `docs/architecture/reference/openapi.yaml`: the new route.
- `docs/architecture/cross-cutting/external-vendor-accounts.md`, the pricing section around the `Lookup` and overrides bullets:
  - the new matching;
  - the modal as the override editor;
  - the removed panel.
- `docs/architecture/09-architecture-decisions.md`: record the matching change in the style the log uses for behaviour changes, as an amendment note on the pricing ADR or a new ADR (ADR-129 if new; grep for the highest).
- `docs/architecture/reference/config-env.md`: the `vendor_model_price_overrides` line if it says "exact model name".
- Any user-facing docs that describe the "Model prices" panel (grep "Modellpreise" / "Model prices").

- [ ] **Step 1:** Write the docs. Run `make lint-docs`; only check 6 (branch-local `docs/superpowers`) may fail.
- [ ] **Step 2:** Run the full gates:
  - `go test ./... -count=1` in `gateway/backend`;
  - `golangci-lint fmt --diff` and `run`;
  - frontend test, build, lint and format:check.
- [ ] **Step 3: Commit** `docs: price browser and override matching along the lookup chain`.
