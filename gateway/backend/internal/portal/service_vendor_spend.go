// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"fmt"
	"log"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/usage"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// Vendor cost limits: what a principal has spent on vendor accounts in the
// current UTC calendar period against each limit that applies to a request on
// one account. The spend is the vendor cost exactly as the cost column prices
// it (priceBuckets): api-key cost, a subscription's or credit plan's share;
// rows without a cost (method none) count 0 and the API-equivalent never
// counts. This is an internal read for enforcement and the limit displays,
// not a viewer read: the scope is set on the query directly, applyUsageScope
// is not involved.

// VendorLimitKind names which vendor cost limit a reading is of.
type VendorLimitKind string

const (
	// VendorLimitBudget is the admin vendor budget of the principal (kind 2),
	// over every vendor account.
	VendorLimitBudget VendorLimitKind = "budget"
	// VendorLimitPerUser is the account owner's cap on each user's (or
	// service's) share of the account (kind 1); the owner is exempt.
	VendorLimitPerUser VendorLimitKind = "per_user"
	// VendorLimitTotal is the account owner's cap on the account's total
	// (kind 3), every principal's requests together.
	VendorLimitTotal VendorLimitKind = "total"
)

// VendorLimitStatus is where a reading's spend stands against its limit.
type VendorLimitStatus string

const (
	VendorLimitOK      VendorLimitStatus = "ok"
	VendorLimitWarning VendorLimitStatus = "warning"
	VendorLimitBlocked VendorLimitStatus = "blocked"
)

// VendorLimitReading is one applicable limit with the spend of the current
// period. Spend, Amount and Currency are in the limit's currency; Reset is
// the start of the next period (UTC). ConversionMissing marks a spend that
// left out cost in the other currency because currency_usd_per_eur is unset.
// Failed marks a spend that could not be read: Spend is 0 and Status ok (fail
// open).
type VendorLimitReading struct {
	Kind              VendorLimitKind
	AccountID         string // "" for the budget
	Spend             float64
	Amount            float64
	Currency          string
	Period            string
	Reset             time.Time
	TolerancePct      float64
	Status            VendorLimitStatus
	ConversionMissing bool
	Failed            bool
}

const (
	// vendorLimitTTL is how long a spend figure or a limit configuration is
	// served from the cache.
	vendorLimitTTL = 30 * time.Second
	// vendorLimitFailedTTL is how long a failed read is served: short, so a
	// store that recovers is read again soon, but long enough that a failing
	// store is not asked again by every request.
	vendorLimitFailedTTL = 3 * time.Second
	// vendorLimitLoadTimeout bounds one shared load; it runs detached from the
	// callers' contexts, since others may be waiting on it.
	vendorLimitLoadTimeout = 10 * time.Second
	// vendorLimitCacheMax caps each cache's entries (spend keys grow with
	// principals x accounts); expired ones are dropped first.
	vendorLimitCacheMax = 65536
)

// vendorLimitStatus is the status of spend against a limit of amount with a
// tolerance band of tolPct percent above it: ok below the amount, warning
// inside the band, blocked from its upper edge on. The band edge is compared
// as spend*100 < amount*(100+tolPct), so whole-number figures land exactly on
// it. A limit without a positive finite amount, or a non-finite spend, is ok.
func vendorLimitStatus(spend, amount, tolPct float64) VendorLimitStatus {
	if !finite(amount) || amount <= 0 || !finite(spend) {
		return VendorLimitOK
	}
	switch {
	case spend < amount:
		return VendorLimitOK
	case spend*100 < amount*(100+tolPct):
		return VendorLimitWarning
	default:
		return VendorLimitBlocked
	}
}

// vendorLimit is one applicable limit before its spend is read.
type vendorLimit struct {
	kind         VendorLimitKind
	accountID    string
	amount       float64
	currency     string
	period       string
	tolerancePct float64
}

// vendorSpend is one cached spend figure in a limit's currency.
type vendorSpend struct {
	amount            float64
	conversionMissing bool
	failed            bool
}

// The cached reads of a limit configuration; err is a failed read (served
// for vendorLimitFailedTTL).
type (
	principalLimitsRead struct {
		cfg routing.LimitConfig
		err error
	}
	accountLimitsRead struct {
		rows []routing.VendorAccountCostLimit
		err  error
	}
	// accountOwnerRead's owner is "" for a deleted account.
	accountOwnerRead struct {
		owner string
		err   error
	}
)

// vendorLimitCaches are the Service's caches behind VendorLimitsFor: the
// spend figures and the three configuration reads, all 30 s and
// single-flight per key.
type vendorLimitCaches struct {
	spend     sharedTTLCache[vendorSpend]
	principal sharedTTLCache[principalLimitsRead]
	account   sharedTTLCache[accountLimitsRead]
	owner     sharedTTLCache[accountOwnerRead]
	// logf reports a failed spend read; nil is log.Printf (tests capture it).
	logf func(format string, args ...any)
}

func (c *vendorLimitCaches) logFailure(format string, args ...any) {
	if c.logf != nil {
		c.logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// invalidateVendorLimitConfig drops the cached limit configuration a write
// changed: accountID's limits and owner, and the principal's limits (either
// may be empty to leave it). A read already in flight does not publish over
// it. Spend figures are left: their keys carry period and currency.
func (s *Service) invalidateVendorLimitConfig(accountID, principalType, principalID string) {
	if accountID != "" {
		s.vendorLimits.account.invalidate(accountID)
		s.vendorLimits.owner.invalidate(accountID)
	}
	if principalType != "" {
		s.vendorLimits.principal.invalidate(principalType + "|" + principalID)
	}
}

// vendorLimitPrincipal is whom a token's vendor spend counts for: a service
// token's service (as the gateway's principalFor), else its user; ("", "")
// for neither. A service token without a service id is no principal: an
// empty service filter would match every user's rows.
func vendorLimitPrincipal(t auth.Token) (principalType, id string) {
	switch {
	case t.IsService():
		if t.ServiceID == "" {
			return "", ""
		}
		return routing.PrincipalTypeService, t.ServiceID
	case t.UserID != "":
		return routing.PrincipalTypeUser, t.UserID
	default:
		return "", ""
	}
}

// VendorLimitsFor returns every limit that applies to principal on account
// (budget of the principal, per_user of the account unless principal is its
// owner, total of the account), in the order budget, per_user, total, each
// with the spend of its current UTC period. Configuration and spend are
// cached for 30 s, single-flight per key.
//
// Errors: an error means a limit configuration could not be read (or ctx
// ended while waiting for it); the caller fails open on it (the gateway lets
// the request through). A spend that could not be read is not an error but a
// Failed reading with status ok.
func (s *Service) VendorLimitsFor(ctx context.Context, principal auth.Token, accountID string) ([]VendorLimitReading, error) {
	if s.routes == nil {
		return nil, nil
	}
	principalType, principalID := vendorLimitPrincipal(principal)
	limits, err := s.applicableVendorLimits(ctx, principalType, principalID, accountID)
	if err != nil {
		return nil, err
	}
	now := s.costNow()
	out := make([]VendorLimitReading, 0, len(limits))
	for _, l := range limits {
		out = append(out, s.vendorLimitReading(ctx, l, principalType, principalID, now))
	}
	return out, nil
}

// applicableVendorLimits reads the limits that apply to the principal on
// accountID, in the order budget, per_user, total. A request without a
// principal is subject to the account's total only.
func (s *Service) applicableVendorLimits(ctx context.Context, principalType, principalID, accountID string) ([]vendorLimit, error) {
	var out []vendorLimit
	if principalType != "" {
		cfg, err := s.cachedPrincipalLimits(ctx, principalType, principalID)
		if err != nil {
			return nil, fmt.Errorf("vendor limits: principal limits: %w", err)
		}
		if cfg.VendorCostBudget > 0 {
			out = append(out, vendorLimit{
				kind: VendorLimitBudget, amount: cfg.VendorCostBudget, currency: cfg.VendorCostBudgetCurrency,
				period: cfg.VendorCostBudgetPeriod, tolerancePct: cfg.VendorCostTolerancePct,
			})
		}
	}
	if accountID == "" {
		return out, nil
	}
	rows, err := s.cachedAccountCostLimits(ctx, accountID)
	if err != nil {
		return nil, fmt.Errorf("vendor limits: account limits: %w", err)
	}
	perUser, total := splitAccountCostLimits(rows, principalType, accountID)
	if len(perUser) > 0 {
		owner, err := s.ownsVendorAccount(ctx, principalType, principalID, accountID)
		if err != nil {
			return nil, err
		}
		if !owner {
			out = append(out, perUser...)
		}
	}
	return append(out, total...), nil
}

// splitAccountCostLimits sorts an account's configured limit rows into the
// per-user limits (only for a request with a principal) and the totals.
func splitAccountCostLimits(rows []routing.VendorAccountCostLimit, principalType, accountID string) (perUser, total []vendorLimit) {
	for _, r := range rows {
		l := vendorLimit{accountID: accountID, amount: r.Amount, currency: r.Currency, period: r.Period, tolerancePct: r.TolerancePct}
		switch r.Scope {
		case routing.VendorCostLimitPerUser:
			if principalType != "" {
				l.kind = VendorLimitPerUser
				perUser = append(perUser, l)
			}
		case routing.VendorCostLimitTotal:
			l.kind = VendorLimitTotal
			total = append(total, l)
		}
	}
	return perUser, total
}

// readTTL is the cache lifetime of a configuration read that ended in err.
func readTTL(err error) time.Duration {
	if err != nil {
		return vendorLimitFailedTTL
	}
	return vendorLimitTTL
}

// cachedPrincipalLimits is principalLimits through the cache.
func (s *Service) cachedPrincipalLimits(ctx context.Context, principalType, principalID string) (routing.LimitConfig, error) {
	r, err := s.vendorLimits.principal.get(ctx, principalType+"|"+principalID, s.costNow,
		func(ctx context.Context) (principalLimitsRead, time.Duration) {
			cfg, err := principalLimits(ctx, s.routes, principalType, principalID)
			return principalLimitsRead{cfg: cfg, err: err}, readTTL(err)
		})
	if err != nil {
		return routing.LimitConfig{}, err
	}
	return r.cfg, r.err
}

// cachedAccountCostLimits is VendorAccountCostLimits through the cache.
func (s *Service) cachedAccountCostLimits(ctx context.Context, accountID string) ([]routing.VendorAccountCostLimit, error) {
	r, err := s.vendorLimits.account.get(ctx, accountID, s.costNow,
		func(ctx context.Context) (accountLimitsRead, time.Duration) {
			rows, err := s.routes.VendorAccountCostLimits(ctx, accountID)
			return accountLimitsRead{rows: rows, err: err}, readTTL(err)
		})
	if err != nil {
		return nil, err
	}
	return r.rows, r.err
}

// ownsVendorAccount reports whether the principal is a user who owns
// accountID; a deleted account has no owner. The owner is cached.
func (s *Service) ownsVendorAccount(ctx context.Context, principalType, principalID, accountID string) (bool, error) {
	if principalType != routing.PrincipalTypeUser {
		return false, nil
	}
	r, err := s.vendorLimits.owner.get(ctx, accountID, s.costNow, func(ctx context.Context) (accountOwnerRead, time.Duration) {
		acc, err := s.routes.VendorAccountByID(ctx, accountID)
		switch {
		case errors.Is(err, store.ErrNotFound):
			return accountOwnerRead{}, vendorLimitTTL
		case err != nil:
			return accountOwnerRead{err: err}, vendorLimitFailedTTL
		}
		return accountOwnerRead{owner: acc.OwnerUserID}, vendorLimitTTL
	})
	if err == nil {
		err = r.err
	}
	if err != nil {
		return false, fmt.Errorf("vendor limits: account owner: %w", err)
	}
	return r.owner != "" && r.owner == principalID, nil
}

// vendorLimitReading reads l's spend over its current period and rates it. A
// period PeriodStart does not know is read as month. A spend read that
// failed, or that ctx ended before, is a Failed reading.
func (s *Service) vendorLimitReading(ctx context.Context, l vendorLimit, principalType, principalID string, now time.Time) VendorLimitReading {
	period := l.period
	if routing.PeriodStart(period, now).IsZero() {
		period = routing.LimitPeriodMonth
	}
	start := routing.PeriodStart(period, now)
	r := VendorLimitReading{
		Kind: l.kind, AccountID: l.accountID, Amount: l.amount, Currency: l.currency, Period: period,
		Reset: routing.PeriodEnd(period, now), TolerancePct: l.tolerancePct,
	}
	q := vendorSpendQuery(l, principalType, principalID, start, now)
	if l.kind == VendorLimitTotal {
		// The total is every principal's: one cache entry serves them all.
		principalType, principalID = "", ""
	}
	key := strings.Join([]string{
		string(l.kind), l.accountID, principalType, principalID, strconv.FormatInt(start.UnixNano(), 10), l.currency,
	}, "|")
	spend, err := s.vendorLimits.spend.get(ctx, key, s.costNow, func(ctx context.Context) (vendorSpend, time.Duration) {
		return s.loadVendorSpend(ctx, q, l.currency)
	})
	if err != nil {
		spend = vendorSpend{failed: true}
	}
	r.Spend, r.ConversionMissing, r.Failed = spend.amount, spend.conversionMissing, spend.failed
	r.Status = VendorLimitOK
	if !r.Failed {
		r.Status = vendorLimitStatus(r.Spend, r.Amount, r.TolerancePct)
	}
	return r
}

// vendorSpendQuery selects the rows l counts, created in [from, to]: the
// account's rows for per_user and total, the principal's (its service for a
// service, else its user) for budget and per_user.
func vendorSpendQuery(l vendorLimit, principalType, principalID string, from, to time.Time) usage.Query {
	q := usage.Query{TimeFrom: from, TimeTo: to}
	if l.kind != VendorLimitBudget {
		q.AccountID = l.accountID
	}
	switch {
	case l.kind == VendorLimitTotal:
		q.ScopeAll = true
	case principalType == routing.PrincipalTypeService:
		q.ScopeAll, q.HasServiceFilter, q.ServiceID = true, true, principalID
	default:
		q.UserID = principalID
	}
	return q
}

// loadVendorSpend prices q's vendor rows into currency. A failed read is
// logged and comes back failed for vendorLimitFailedTTL.
func (s *Service) loadVendorSpend(ctx context.Context, q usage.Query, currency string) (vendorSpend, time.Duration) {
	if s.usage == nil {
		return vendorSpend{}, vendorLimitTTL
	}
	buckets, err := s.usage.VendorTokenSums(ctx, q, "")
	if err != nil {
		s.vendorLimits.logFailure("portal: vendor spend read failed (account %q): %v", q.AccountID, err)
		return vendorSpend{failed: true}, vendorLimitFailedTTL
	}
	vp := s.newVendorPricer(ctx)
	sums := vp.priceBuckets(q, "", buckets)[""]
	amount, missing := spendIn(sums, currency, vp.usdPerEUR())
	return vendorSpend{amount: amount, conversionMissing: missing}, vendorLimitTTL
}

// spendIn is the cost of sums in currency (USD, else EUR), converted with
// usdPerEUR. Without a factor the cost in the other currency counts 0 and
// missing is set.
func spendIn(sums vendorCostSums, currency string, usdPerEUR float64) (amount float64, missing bool) {
	eur, usd := finiteOrZero(sums.CostEUR), finiteOrZero(sums.CostUSD)
	own, other, convert := eur, usd, func(v float64) float64 { return v / usdPerEUR }
	if currency == vendorCostUnitUSD {
		own, other, convert = usd, eur, func(v float64) float64 { return v * usdPerEUR }
	}
	switch {
	case other == 0:
		return own, false
	case usdPerEUR > 0:
		return finiteOrZero(own + convert(other)), false
	default:
		return own, true
	}
}

// sharedTTLCache memoizes one value per key for the TTL its load picks (zero
// or less: not kept). The zero value is ready to use.
//
// Concurrent misses of a key share one load (singleflight), whatever it
// returns, so a slow or failing store is asked once, not once per waiter in
// turn. A caller whose ctx ends stops waiting and gets ctx.Err(); the load
// runs on, detached from every caller's cancellation and bounded by
// vendorLimitLoadTimeout, and still caches its result for the next caller.
// Only finished values are stored, so evicting at vendorLimitCacheMax never
// drops a running load. invalidate drops a key and keeps a load already in
// flight from publishing over it.
type sharedTTLCache[T any] struct {
	mu      sync.Mutex
	entries map[string]sharedTTLEntry[T]
	// gen is bumped by invalidate; a load started under an older gen does not
	// publish.
	gen     uint64
	flights singleflight.Group
	// joined, when set (tests only), is called once a caller waits on its
	// key's load.
	joined func(key string)
}

type sharedTTLEntry[T any] struct {
	val T
	exp time.Time
}

func (c *sharedTTLCache[T]) get(ctx context.Context, key string, now func() time.Time, load func(context.Context) (T, time.Duration)) (T, error) {
	c.mu.Lock()
	if e, ok := c.entries[key]; ok && now().Before(e.exp) {
		c.mu.Unlock()
		return e.val, nil
	}
	gen := c.gen
	c.mu.Unlock()
	ch := c.flights.DoChan(key, func() (any, error) {
		lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), vendorLimitLoadTimeout)
		defer cancel()
		v, ttl := load(lctx)
		c.store(key, gen, v, ttl, now)
		return v, nil
	})
	if c.joined != nil {
		c.joined(key)
	}
	select {
	case r := <-ch:
		v, _ := r.Val.(T)
		return v, nil
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

// store keeps v for ttl unless an invalidate ran since its load started.
func (c *sharedTTLCache[T]) store(key string, gen uint64, v T, ttl time.Duration, now func() time.Time) {
	if ttl <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != gen {
		return
	}
	t := now()
	if c.entries == nil {
		c.entries = map[string]sharedTTLEntry[T]{}
	}
	if _, ok := c.entries[key]; !ok && len(c.entries) >= vendorLimitCacheMax {
		for k, e := range c.entries {
			if !t.Before(e.exp) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= vendorLimitCacheMax {
			clear(c.entries)
		}
	}
	c.entries[key] = sharedTTLEntry[T]{val: v, exp: t.Add(ttl)}
}

// invalidate drops key's value; a load in flight is forgotten (the next
// caller starts a fresh one) and does not publish.
func (c *sharedTTLCache[T]) invalidate(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, key)
	c.gen++
	c.flights.Forget(key)
}
