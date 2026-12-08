# Usable vendor options implementation plan

> **For agentic workers:** Execute inline with executing-plans, task by task. Use requesting-code-review for an independent final review.

**Goal:** Offer only accounts the selected user or service may use in provider-group, API-token and chat-session policy editors.

**Architecture:** Add `ListUsableVendorAccounts(ctx, caller, serviceID)` and a GET-only `/api/portal/vendor-accounts/usable` route. Authorize a supplied service through `authorizeServiceTokens`, enumerate the selected identity through `VendorAccountsForRouting`, filter through `vendorGroupNotUsableReason`, and return minimal credential-free DTOs with ownership relative to that identity.

**Tech Stack:** Go, React/TypeScript, Vitest, existing memory/SQL stores and generated OTel decorators.

### Task 1: Backend selection and regression tests

- [x] Create `gateway/backend/internal/portal/service_vendor_options_test.go` using `newServiceTokenEnv` and `newVendorListingEnv`. Assert exact account IDs, ownership and absence of management data; test unreachable managers, direct/group provisioning, services independently of callers, forbidden services, status and feature flags.
- [x] Run `go test ./internal/portal -run TestUsableVendor -count=1`; observe missing-method failure before implementation.
- [x] Create `service_vendor_options.go`: gate module, resolve optional service after authorization, call grant, use `vendorGroupNotUsableReason(acc, subscriptionsOn) == ""`, render minimal DTO, set `dto.IsOwner = routing.TokenOwnsVendorAccount(principal, acc)` and clear `SharedBy` for owners.
- [x] Add method signature to `internal/portal/api.go`, regenerate tracing through `go generate ./internal/tracing/...` with gowrap available on PATH.
- [x] Create HTTP tests in `internal/gateway/portal_vendor_options_test.go` against the real memory service. Observe endpoint failures before registering the route and implementing its handler. Test GET, authentication, method refusal, module-off, service authorization, no credentials.
- [x] Register static route beside `/vendor-accounts/enabled`, parse optional `service_id`, and map service-not-found through existing portal service error mapping before vendor error mapping.
- [x] Run focused portal and gateway tests, record results in handoff file.

### Task 2: Frontend selections

- [x] Add API client tests for `usableVendorAccounts()` and `usableVendorAccounts(serviceID)` with encoded query; run to see missing-method failure.
- [x] Add `usableVendorAccounts(serviceId?: string)` to `src/api/vendorAccounts.ts`, requesting `/api/portal/vendor-accounts/usable` plus encoded `?service_id=...` when provided.
- [x] Update tests for TokenList, ServiceTokensSection (in its existing containing test suites) and VendorAccountGroupsSection to supply different management and usable lists. Assert the management-only account never appears and requests use the right identity. Run focused Vitest suites before changing consumers.
- [x] Change only usage-oriented calls in `TokenList.tsx`, `ServiceTokensSection.tsx` and `VendorAccountGroupsSection.tsx`; leave management consumers on `vendorAccounts()`. Service requests include `service.id` and refresh when it changes.
- [x] Update obsolete best-effort selection comments and translations explaining options so they match the server-filtered list. Keep resource-group management choices unchanged.
- [x] Run affected frontend tests and TypeScript build; update handoff state.

### Task 3: Canonical documentation, review and verification

- [ ] Update `external-vendor-accounts.md`, `api-surface.md` and `openapi.yaml` with selection endpoint and its authorization/minimal response. Update architecture package descriptions only where their behavior descriptions change.
- [ ] Run `make test`, frontend build/lint/format, `make lint`, and relevant e2e if available. Fix failures attributable to this branch.
- [ ] Run available local Sonar gate and branch findings. Record missing tools or environmental failures explicitly.
- [ ] Request independent review using requesting-code-review. Resolve substantive findings and rerun affected checks.
- [ ] Fold durable notes into canonical docs, remove branch-local specs/plans/handoff, and verify those paths are absent from PR diff.
- [ ] Commit, push `fix/usable-vendor-options`, create draft PR, attach it, and report verification plus remaining limitations. Never merge.
