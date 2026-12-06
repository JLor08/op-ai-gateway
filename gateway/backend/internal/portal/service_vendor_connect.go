// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/vendorauth"
	"strings"
	"sync"
	"time"
)

// Subscription connect: how a user attaches a consumer subscription (Anthropic
// Claude Pro/Max, OpenAI ChatGPT/Codex) to a vendor account whose credential they
// may manage: their own, or a shared one only at `full` (see
// connectableVendorAccount). Two paths end in the same place -- a sealed
// vendorauth.TokenSet in the account's OAuthTokens, with the account active:
//
//   - ConnectVendorAccountImport: the user pastes tokens they already hold (for
//     example from a CLI's credential file).
//   - BeginVendorAccountConnect + CompleteVendorAccountConnect: the OAuth
//     code-paste flow. Begin returns the vendor authorize URL; the user signs in
//     there and pastes the code the vendor shows back.
//
// The whole vendor OAuth path is reverse-engineered and experimental -- see
// internal/vendorauth. Nothing here refreshes a token or serves a request.

const (
	// vendorConnectPendingTTL is how long a begun connect waits for its paste.
	vendorConnectPendingTTL = 10 * time.Minute
	// vendorConnectHTTPTimeout bounds one token-endpoint exchange.
	vendorConnectHTTPTimeout = 30 * time.Second
)

// pendingVendorConnect is one begun, not yet completed, code-paste connect.
// verifier is the PKCE secret: it never leaves the process.
type pendingVendorConnect struct {
	verifier  string
	state     string
	vendor    string
	createdAt time.Time
}

// vendorConnectState is the connect flow's configuration and its short-lived
// state. The pending entries are deliberately NOT persisted: they live only in
// this process for vendorConnectPendingTTL, and a gateway restart that loses
// one costs the user a retry, nothing more. It is held as a single non-pointer
// field (Service.vendorConnect): Service is always used via pointer, so mu is
// never copied.
type vendorConnectState struct {
	anthropic vendorauth.Endpoints
	openai    vendorauth.Endpoints
	client    *http.Client

	mu sync.Mutex
	// pending holds at most one entry per vendor account id; a new begin replaces
	// the account's previous one. Guarded by mu.
	pending map[string]pendingVendorConnect
}

// endpoints returns the OAuth endpoints for vendor.
func (c *vendorConnectState) endpoints(vendor string) (vendorauth.Endpoints, bool) {
	switch vendor {
	case routing.VendorAnthropic:
		return c.anthropic, true
	case routing.VendorOpenAI:
		return c.openai, true
	}
	return vendorauth.Endpoints{}, false
}

// put stores the entry for accountID (replacing any previous one) and drops
// every entry that has outlived the TTL, so abandoned connects cannot pile up.
func (c *vendorConnectState) put(accountID string, entry pendingVendorConnect, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, p := range c.pending {
		if vendorConnectExpired(p, now) {
			delete(c.pending, id)
		}
	}
	if c.pending == nil {
		c.pending = make(map[string]pendingVendorConnect)
	}
	c.pending[accountID] = entry
}

// get returns accountID's live entry; an expired one is dropped and reported
// missing.
func (c *vendorConnectState) get(accountID string, now time.Time) (pendingVendorConnect, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p, ok := c.pending[accountID]
	if !ok {
		return pendingVendorConnect{}, false
	}
	if vendorConnectExpired(p, now) {
		delete(c.pending, accountID)
		return pendingVendorConnect{}, false
	}
	return p, true
}

// clear removes accountID's entry, but only while it is still the one identified
// by state: a begin that replaced it while a slow exchange was in flight keeps
// its fresh entry.
func (c *vendorConnectState) clear(accountID, state string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p, ok := c.pending[accountID]; ok && p.state == state {
		delete(c.pending, accountID)
	}
}

func vendorConnectExpired(p pendingVendorConnect, now time.Time) bool {
	return now.Sub(p.createdAt) > vendorConnectPendingTTL
}

// connectableVendorAccount is the gate every connect method runs (token import,
// code-paste begin and complete, device begin and poll; a RE-connect of an already
// connected account is the same call): the master flag first, then the CREDENTIAL
// gate (authorizeVendorAccountCredential: the owner, or a CM of a `full` account;
// a CM of a `shared` account, like a member of a shared one, is
// ErrVendorAccountForbidden, and a stranger, system scope and an unknown id are all
// ErrVendorAccountNotFound, even for a body that is invalid anyway), then the subscription-only check, then the
// vendor_subscriptions_enabled switch (ErrVendorSubscriptionsDisabled while it is
// off). It returns the freshly loaded account. It is the ONLY authorization of
// the connect family, so a new connect method must come through it.
func (s *Service) connectableVendorAccount(ctx context.Context, principal auth.Token, id string) (routing.VendorAccount, error) {
	if err := s.requireVendorAccountsEnabled(ctx); err != nil {
		return routing.VendorAccount{}, err
	}
	acc, err := s.loadVendorAccount(ctx, id)
	if err != nil {
		return routing.VendorAccount{}, err
	}
	if err := s.authorizeVendorAccountCredential(ctx, principal, acc); err != nil {
		return routing.VendorAccount{}, err
	}
	if acc.AuthType != routing.VendorAuthSubscription {
		return routing.VendorAccount{}, ErrVendorAccountNotSubscription
	}
	// vendor_subscriptions_enabled: while off, no connect flow (token import,
	// code-paste, device) may run. Checked after the credential-gate and
	// subscription-only checks, so a stranger or an unknown id is still a not-found
	// and an api_key account still "not a subscription account" (the switch masks
	// neither).
	if !s.VendorSubscriptionsEnabled(ctx) {
		return routing.VendorAccount{}, ErrVendorSubscriptionsDisabled
	}
	return acc, nil
}

// vendorSealError maps the keyless-disk-store refusal of the seal to
// ErrVendorAccountConnectKeyRequired (keeping capture.ErrKeyRequired in the
// chain); any other error passes through.
func vendorSealError(err error) error {
	if errors.Is(err, capture.ErrKeyRequired) {
		return fmt.Errorf("%w: %w", ErrVendorAccountConnectKeyRequired, err)
	}
	return err
}

// requireVendorTokensSealable probes, with a throwaway value, that the store can
// seal a token set (a keyless disk store cannot). The OAuth authorization code
// is single-use, so the code-paste flow runs this before it sends the user to the
// vendor (begin) and again before it spends the code (complete): a storage
// problem must surface while the code is still unspent, not after the exchange.
func (s *Service) requireVendorTokensSealable() error {
	if _, err := capture.SealSecret(s.cipher, s.settingsVolatile, "x"); err != nil {
		return vendorSealError(err)
	}
	return nil
}

// persistVendorTokens seals ts into acc's OAuthTokens, marks the account an
// active subscription account and writes it. The token set is sealed BEFORE the
// store write, so a keyless disk store fails with ErrVendorAccountConnectKeyRequired
// and persists nothing (never plaintext).
func (s *Service) persistVendorTokens(ctx context.Context, principal auth.Token, acc routing.VendorAccount, ts vendorauth.TokenSet) (VendorAccountDTO, error) {
	sealed, err := vendorauth.SealTokenSet(s.cipher, s.settingsVolatile, ts)
	if err != nil {
		return VendorAccountDTO{}, vendorSealError(err)
	}
	acc.OAuthTokens = sealed
	acc.AuthType = routing.VendorAuthSubscription
	acc.Status = routing.VendorAccountStatusActive
	acc.UpdatedAt = s.clock().UTC()
	if err := s.routes.UpdateVendorAccount(ctx, acc); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return VendorAccountDTO{}, ErrVendorAccountNotFound
		}
		return VendorAccountDTO{}, err
	}
	return s.vendorAccountDTO(ctx, principal, acc)
}

// ConnectVendorAccountImportRequest carries the tokens of a token import. Both
// tokens are write-only secrets, so they travel in a struct with named fields
// rather than as adjacent string parameters (a swap would compile). ExpiresAt is
// an RFC 3339 time in JSON; the zero time means unknown.
type ConnectVendorAccountImportRequest struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// ConnectVendorAccountImport connects a subscription account from tokens the
// user already holds. Only the access token is required; the refresh token and
// the expiry (the zero time = unknown) are optional.
//
// Before anything is stored the access token is checked once against the vendor
// (the matching SUBSCRIPTION probe, see service_vendor_validation.go), fail-soft:
// only a definitive rejection blocks the import (ErrVendorAccountConnectInvalidCredentials,
// nothing persisted); an unreachable vendor or an unexpected answer proceeds, so
// the first real request remains the final judge. An access token that is already
// expired while a refresh token came with it is not probed at all (the vendor
// would reject it, yet the account heals on its first request by refreshing). A pasted token carries no
// expires_in, so a missing expiry is read from the access token's JWT exp claim
// when it has one (an OpenAI token does, an Anthropic one is opaque), which lets a
// stale token refresh instead of failing forever on its stored refresh token. For
// an OpenAI account the ChatGPT account id and plan are read from the access
// token's JWT claims and, when the token carries none, backfilled from the probe's
// Valid answer (after a printable-ASCII, length-capped check), because the
// dispatch needs the account id for the chatgpt-account-id header. Once the tokens
// are stored a best-effort model discovery runs (discoverAfterConnect), so the
// account serves the models the vendor reports instead of the static seed; it can
// never fail the import. The write needs the credential gate (see
// connectableVendorAccount) and the response is the
// credential-free DTO (SubscriptionConnected=true, never a token, with the
// discovered models when the discovery produced any). ErrVendorAccountsDisabled
// while the master flag is off and ErrVendorSubscriptionsDisabled while
// vendor_subscriptions_enabled is off.
func (s *Service) ConnectVendorAccountImport(ctx context.Context, principal auth.Token, accountID string, req ConnectVendorAccountImportRequest) (VendorAccountDTO, error) {
	acc, err := s.connectableVendorAccount(ctx, principal, accountID)
	if err != nil {
		return VendorAccountDTO{}, err
	}
	access := strings.TrimSpace(req.AccessToken)
	if access == "" {
		return VendorAccountDTO{}, ErrVendorAccountConnectTokenRequired
	}
	// A store that cannot seal the token set (a keyless disk store) is found
	// out before the pasted token is sent to the vendor in the probe.
	if err := s.requireVendorTokensSealable(); err != nil {
		return VendorAccountDTO{}, err
	}
	ts := importedTokenSet(acc.Vendor, access, req)
	check := s.checkSubscriptionTokenSet(ctx, acc.Vendor, ts)
	if check.Status == vendorauth.StatusInvalid {
		return VendorAccountDTO{}, fmt.Errorf("%w: %s", ErrVendorAccountConnectInvalidCredentials, scrubCredential(scrubCredential(check.Detail, access), ts.RefreshToken))
	}
	if acc.Vendor == routing.VendorOpenAI {
		backfillOpenAIIdentity(&ts, check)
	}
	// The probe is a network round trip; re-load the account so a rename or a
	// status change made meanwhile is not overwritten by the copy loaded above.
	acc, err = s.connectableVendorAccount(ctx, principal, accountID)
	if err != nil {
		return VendorAccountDTO{}, err
	}
	dto, err := s.persistVendorTokens(ctx, principal, acc, ts)
	if err != nil {
		return VendorAccountDTO{}, err
	}
	return s.discoverAfterConnect(ctx, principal, dto), nil
}

// importedTokenSet builds the token set of a token import from the trimmed access
// token and the request: the refresh token as pasted, the expiry as given or, when
// none was given, derived from the access token's JWT exp claim (left unknown
// when it has none), and, for an OpenAI account, the account id and plan read from
// the access token's claims (each kept only if it passes vendorIdentityValue).
func importedTokenSet(vendor, access string, req ConnectVendorAccountImportRequest) vendorauth.TokenSet {
	ts := vendorauth.TokenSet{AccessToken: access, RefreshToken: strings.TrimSpace(req.RefreshToken)}
	if !req.ExpiresAt.IsZero() {
		ts.ExpiresAt = req.ExpiresAt.UTC()
	} else if exp, ok := vendorauth.AccessTokenExpiry(access); ok {
		ts.ExpiresAt = exp
	}
	if vendor == routing.VendorOpenAI {
		// The claims are as unvalidated as a probe's answer (the token is pasted),
		// and the account id is sent back as a header: apply the same cap, dropping
		// a value that fails it.
		accountID, planType := vendorauth.OpenAIClaimsFromJWT(access)
		ts.AccountID, _ = vendorIdentityValue(accountID)
		ts.PlanType, _ = vendorIdentityValue(planType)
	}
	return ts
}

// BeginVendorAccountConnect starts the OAuth code-paste flow for a subscription
// account and returns the vendor authorize URL the portal opens. It generates a
// fresh PKCE verifier and state, keeps them in memory (see vendorConnectState)
// and puts only the challenge and the state on the URL. A second begin for the
// same account replaces the first. A store that cannot seal the eventual token
// set (a keyless disk store) fails here, before the user signs in, with
// ErrVendorAccountConnectKeyRequired. Credential gate (see
// connectableVendorAccount); ErrVendorAccountsDisabled while the master flag is off
// and ErrVendorSubscriptionsDisabled while vendor_subscriptions_enabled is off.
func (s *Service) BeginVendorAccountConnect(ctx context.Context, principal auth.Token, accountID string) (string, error) {
	acc, err := s.connectableVendorAccount(ctx, principal, accountID)
	if err != nil {
		return "", err
	}
	ep, ok := s.vendorConnect.endpoints(acc.Vendor)
	if !ok {
		return "", ErrVendorAccountVendorInvalid
	}
	if err := s.requireVendorTokensSealable(); err != nil {
		return "", err
	}
	verifier, _, err := vendorauth.GeneratePKCE()
	if err != nil {
		return "", err
	}
	state, err := vendorauth.RandomState()
	if err != nil {
		return "", err
	}
	var authorizeURL string
	switch acc.Vendor {
	case routing.VendorAnthropic:
		authorizeURL = vendorauth.BuildAnthropicAuthorizeURL(ep, verifier, state)
	case routing.VendorOpenAI:
		authorizeURL = vendorauth.BuildOpenAIAuthorizeURL(ep, verifier, state)
	}
	now := s.clock()
	s.vendorConnect.put(acc.ID, pendingVendorConnect{
		verifier:  verifier,
		state:     state,
		vendor:    acc.Vendor,
		createdAt: now,
	}, now)
	return authorizeURL, nil
}

// CompleteVendorAccountConnect finishes the code-paste flow: codeAndState is
// whatever the user pasted back -- a bare code, Anthropic's "code#state", or
// (OpenAI lands on a dead loopback URL) the whole callback URL. When a state is
// present it MUST equal the one begin issued; a bare code is exchanged with the
// pending entry's own state. The exchange uses the stored PKCE verifier; on
// success the sealed tokens are written, the account is set active and the
// pending entry is cleared.
//
// A vendor refusal is ErrVendorAccountConnectRejected, any other vendor failure
// ErrVendorAccountConnectUpstream; both leave the account untouched and keep the
// pending entry, so a mistyped paste can simply be tried again (until the TTL).
// A missing or expired entry, or a state mismatch, is ErrVendorAccountConnectState.
// The seal probe runs before the exchange, so an unstorable result
// (ErrVendorAccountConnectKeyRequired) never costs the user their one-time code.
// Once the tokens are stored a best-effort model discovery runs (see
// ConnectVendorAccountImport); it never fails the connect.
// Credential gate (see connectableVendorAccount), checked again after the exchange;
// ErrVendorAccountsDisabled while the master flag is off and
// ErrVendorSubscriptionsDisabled while vendor_subscriptions_enabled is off.
func (s *Service) CompleteVendorAccountConnect(ctx context.Context, principal auth.Token, accountID, codeAndState string) (VendorAccountDTO, error) {
	acc, err := s.connectableVendorAccount(ctx, principal, accountID)
	if err != nil {
		return VendorAccountDTO{}, err
	}
	code, state := splitPastedConnectCode(codeAndState)
	if code == "" {
		return VendorAccountDTO{}, ErrVendorAccountConnectCodeRequired
	}
	pending, ok := s.vendorConnect.get(acc.ID, s.clock())
	if !ok || pending.vendor != acc.Vendor {
		return VendorAccountDTO{}, ErrVendorAccountConnectState
	}
	if state == "" {
		state = pending.state
	} else if state != pending.state {
		return VendorAccountDTO{}, ErrVendorAccountConnectState
	}
	// The code is single-use: make sure the result can be stored before spending it.
	if err := s.requireVendorTokensSealable(); err != nil {
		return VendorAccountDTO{}, err
	}
	ts, err := s.exchangeVendorCode(ctx, acc.Vendor, code, pending.verifier, state)
	if err != nil {
		return VendorAccountDTO{}, err
	}
	// The exchange is a network round trip; re-load the account so a rename or a
	// status change made meanwhile is not overwritten by the copy loaded above.
	acc, err = s.connectableVendorAccount(ctx, principal, accountID)
	if err != nil {
		return VendorAccountDTO{}, err
	}
	dto, err := s.persistVendorTokens(ctx, principal, acc, ts)
	if err != nil {
		return VendorAccountDTO{}, err
	}
	s.vendorConnect.clear(acc.ID, pending.state)
	return s.discoverAfterConnect(ctx, principal, dto), nil
}

// exchangeVendorCode trades the authorization code for a token set at the
// vendor and classifies a failure: a refusal of the code is
// ErrVendorAccountConnectRejected, anything else (network, 5xx, malformed reply)
// ErrVendorAccountConnectUpstream. The wrapped cause is a vendorauth error that
// never carries the request body or the raw response body.
func (s *Service) exchangeVendorCode(ctx context.Context, vendor, code, verifier, state string) (vendorauth.TokenSet, error) {
	ep, ok := s.vendorConnect.endpoints(vendor)
	if !ok {
		return vendorauth.TokenSet{}, ErrVendorAccountVendorInvalid
	}
	var (
		ts  vendorauth.TokenSet
		err error
	)
	switch vendor {
	case routing.VendorAnthropic:
		ts, err = vendorauth.ExchangeAnthropicCode(ctx, s.vendorConnect.client, ep, code, verifier, state)
	case routing.VendorOpenAI:
		ts, err = vendorauth.ExchangeOpenAICode(ctx, s.vendorConnect.client, ep, code, verifier)
	}
	if err != nil {
		if errors.Is(err, vendorauth.ErrAuthRejected) {
			return vendorauth.TokenSet{}, fmt.Errorf("%w: %w", ErrVendorAccountConnectRejected, err)
		}
		return vendorauth.TokenSet{}, fmt.Errorf("%w: %w", ErrVendorAccountConnectUpstream, err)
	}
	return ts, nil
}

// splitPastedConnectCode extracts the authorization code and the state (empty
// when the paste carries none) from what the user pasted: an absolute callback
// URL (code and state taken from its query), Anthropic's "code#state", or a bare
// code. Surrounding whitespace is dropped.
func splitPastedConnectCode(raw string) (code, state string) {
	raw = strings.TrimSpace(raw)
	if u, err := url.Parse(raw); err == nil && u.Scheme != "" && u.Host != "" {
		q := u.Query()
		return strings.TrimSpace(q.Get("code")), strings.TrimSpace(q.Get("state"))
	}
	code, state, _ = strings.Cut(raw, "#")
	return strings.TrimSpace(code), strings.TrimSpace(state)
}
