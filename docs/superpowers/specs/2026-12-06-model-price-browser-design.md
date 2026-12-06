# System settings: browse the model price list and edit overrides in one place — design

Date: 2026-12-06. Status: approved in conversation (option A, "A, mach").

## 1. Intent

The admin can load, upload or reset the vendor price list (LiteLLM snapshot or a
loaded list) in System settings, but cannot see what is in it. Admin price
overrides live in a separate "Model prices" panel as free-typed rows and are
saved with the page's global Save button. The user wants to look at the current
models and their prices where the list is managed, and set overrides right
there, in a modal.

## 2. Goals, non-goals

**Goals**
- A button in the price-list panel opens a modal that lists every model of the
  active list with its prices, searchable.
- Each row shows the list price and, where set, the admin override; overridden
  rows stand out.
- In the modal the admin sets, edits and removes overrides, and adds an
  override for a model that is not in the list. The modal saves on its own.
- The modal becomes the only place to edit overrides (option A): the separate
  "Model prices" panel goes away; the price-list panel shows how many
  overrides are active.

**Non-goals**
- No long-context (above 200k) prices in overrides. The list's long-context
  prices are shown read-only.
- No editing of the list itself (that stays load / upload / reset).
- No change to how a stored override is written (`vendor_model_price_overrides`
  system setting, same JSON shape and validation).

## 3. Approaches

- **A (chosen by the user):** the modal is the single override editor and saves
  directly. One place, no two editors that can disagree.
- **B:** the modal is read-only and copies a row into the existing panel; saving
  stays on the page button. Rejected: two places to work in.

## 4. Design

### 4.1 Backend

- **Read endpoint:** `GET /api/system/price-list/models`, scope `system` (same
  gate as the other price-list routes).
  - It returns `{data: [{id, list?, override?}]}`, sorted by id. `list` is the
    active list's entry for that id, as `{input_per_mtok, output_per_mtok,
    cache_read_per_mtok, cache_write_per_mtok, input_above_200k_per_mtok,
    output_above_200k_per_mtok}`. `override` is the stored override as
    `{input_per_mtok, output_per_mtok, cache_read_per_mtok,
    cache_write_per_mtok}`.
  - Figures are USD per 1M tokens, rounded like `FormatOverrides`. A cache price
    is returned as stored (0 = none, so the input price applies).
  - Every list entry is returned, including the entries priced 0/0. The admin
    may want to price exactly those. An override name absent from the list
    comes back with `override` only.
  - The data comes from the same effective table as pricing
    (`Service.priceTable`), through a new public `pricing.Table` accessor that
    returns the list entries and the overrides separately.
- **Saving** reuses `PUT /api/system/settings` with
  `vendor_model_price_overrides` (the whole JSON object), unchanged. The modal
  sends the complete override set. Last write wins, as today.
- **Matching of overrides (*my call*).** Today `Table.Lookup` matches an
  override by the exact requested model name only, before trying the
  provider-prefixed and date-stripped snapshot candidates. The modal lists ids
  as the list stores them, including `gemini/…`. An override set on such a row
  would therefore never apply to a request for `gemini-…`.
  - Change: `Lookup` walks its existing candidate chain, and at each candidate
    checks the override before the snapshot entry.
  - An override set on any listed id then applies wherever that list entry
    would have applied.
  - The order stays "most specific first": a dated snapshot entry still beats
    an override on the undated name.
  - An override on the exact requested name still wins over everything.

### 4.2 Frontend

- **Price-list panel:** next to Load / Upload / Reset, a button "Modelle &
  Preise" / "Models & prices", and a line "N Overrides aktiv" / "N overrides
  active" (none when 0).
- **Modal** (MUI `Dialog`, wide, scrollable):
  - A search field filters by model id.
  - A toggle "Nur Overrides" / "Overrides only".
  - The table columns are: Model | Input | Output | Cache read | Cache write |
    above 200k (in/out) | state. Prices are USD per 1M tokens.
  - An overridden row shows the override figures, with the list figures as
    secondary text (strike-through or "List: …"), and a chip "Override".
  - A row priced 0/0 in the list shows "—" and a hint "kein Preis" /
    "no price".
- **Editing:**
  - A row's edit action turns it into inputs for the four override prices,
    prefilled from the override, else from the list.
  - Remove deletes the override.
  - "Modell hinzufügen" / "Add model" adds an override for a free model name.
  - Validation is that of today's panel: a unique non-empty name, input and
    output required, every price a finite number ≥ 0, cache prices optional.
- **Save and close:**
  - Save sends the full override set via `updateSystemSettings`, then reloads
    the list and the page's settings.
  - Cancel discards. Closing with unsaved changes asks to confirm.
  - Backend errors (`system.price_overrides_invalid`) show in the modal.
- **Rendering:** the embedded list has 257 entries. A loaded list passes the
  same vendor filter (`FilterLiteLLM`), so it is of similar size. The modal
  must stay responsive with search; pagination is the builder's call.
- **Removed:** the "Model prices" panel and its wiring in `SystemSettings`
  (pending rows, the global Save's override part). The row helpers
  (`parsePriceRows`, `priceRowsValid`, `serializePriceRows`) are reused or
  moved.
- **i18n:** de and en for every string.

### 4.3 Docs

- API surface and OpenAPI: the new route.
- The vendor-pricing docs (`external-vendor-accounts.md`, pricing section):
  - the modal as the place for overrides;
  - the new override matching along the candidate chain;
  - a short ADR note in the existing pricing ADR's style, as an amendment or a
    new ADR, whichever the ADR log does for behaviour changes.

## 5. Left to the builder

- The accessor's exact name and shape, and the DTO type names.
- Pagination in the modal.
- Whether `ModelPriceTable.tsx` is reshaped into the modal's editor or replaced.
