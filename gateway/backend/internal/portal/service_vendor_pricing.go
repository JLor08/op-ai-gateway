// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/pricing"
	"op-ai-gateway/internal/store"
	"path"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// defaultPricingSourceURL is where "Load now" fetches the LiteLLM price
	// list from when the admin has stored no other URL.
	defaultPricingSourceURL = "https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json"

	priceListMaxBytes     = 20 << 20
	priceListFetchTimeout = 30 * time.Second
	priceListMaxRedirects = 10
	priceListMaxRefLen    = 255

	priceListSourceBuiltin = "builtin"
	priceListSourceURL     = "url"
	priceListSourceUpload  = "upload"
)

var (
	// ErrPricingSourceURLInvalid rejects a pricing_source_url that is not an
	// absolute http(s) URL.
	ErrPricingSourceURLInvalid = errors.New("system.pricing_source_url_invalid")
	// ErrPriceListInvalid: the loaded document has no usable models.
	ErrPriceListInvalid = errors.New("price_list.invalid")
	// ErrPriceListTooLarge: the document exceeds priceListMaxBytes.
	ErrPriceListTooLarge = errors.New("price_list.too_large")
	// ErrPriceListFetchFailed: the URL could not be fetched.
	ErrPriceListFetchFailed = errors.New("price_list.fetch_failed")
	// ErrPriceListUnavailable: this deployment cannot store a price list.
	ErrPriceListUnavailable = errors.New("price_list.unavailable")
	// ErrPriceListOverridesUnreadable: the stored vendor_model_price_overrides
	// value no longer parses, so the override editor cannot show or rewrite it.
	ErrPriceListOverridesUnreadable = errors.New("price_list.overrides_unreadable")
)

// PriceListStore persists the single admin-loaded price list. The system
// settings stores (SQL and memory) implement it; Service finds it as an
// optional capability of SystemSettingsStore.
type PriceListStore interface {
	ActivePriceList(ctx context.Context) (store.PriceList, bool, error)
	SetActivePriceList(ctx context.Context, pl store.PriceList) error
	ClearActivePriceList(ctx context.Context) error
}

func priceListStoreOf(s SystemSettingsStore) PriceListStore {
	pl, _ := s.(PriceListStore)
	return pl
}

// PriceListStatusDTO describes the active price list.
type PriceListStatusDTO struct {
	Source     string `json:"source"`     // "builtin" | "url" | "upload"
	SourceRef  string `json:"source_ref"` // URL, file name, or the snapshot commit for builtin
	LoadedAt   string `json:"loaded_at"`  // RFC 3339; snapshot fetched_at for builtin
	ModelCount int    `json:"model_count"`
	SourceURL  string `json:"source_url"` // the stored pricing_source_url (default applied)
}

// PriceListModelPricesDTO is one set of prices in USD per 1M tokens.
type PriceListModelPricesDTO struct {
	InputPerMTok           float64 `json:"input_per_mtok"`
	OutputPerMTok          float64 `json:"output_per_mtok"`
	CacheReadPerMTok       float64 `json:"cache_read_per_mtok"`
	CacheWritePerMTok      float64 `json:"cache_write_per_mtok"`
	InputAbove200kPerMTok  float64 `json:"input_above_200k_per_mtok,omitempty"`
	OutputAbove200kPerMTok float64 `json:"output_above_200k_per_mtok,omitempty"`
}

// PriceListModelDTO is one model of the active price list with its admin
// override. An override whose id is not in the list carries Override only.
type PriceListModelDTO struct {
	ID       string                   `json:"id"`
	List     *PriceListModelPricesDTO `json:"list,omitempty"`
	Override *PriceListModelPricesDTO `json:"override,omitempty"` // above-200k fields are always zero
}

func priceListModelPrices(p pricing.Price) *PriceListModelPricesDTO {
	return &PriceListModelPricesDTO{
		InputPerMTok:           pricing.PerMillion(p.InputPerToken),
		OutputPerMTok:          pricing.PerMillion(p.OutputPerToken),
		CacheReadPerMTok:       pricing.PerMillion(p.CacheReadPerToken),
		CacheWritePerMTok:      pricing.PerMillion(p.CacheWritePerToken),
		InputAbove200kPerMTok:  pricing.PerMillion(p.InputPerTokenAbove200k),
		OutputAbove200kPerMTok: pricing.PerMillion(p.OutputPerTokenAbove200k),
	}
}

// priceTableCache memoises the built table under the inputs that determine
// it, so the parse and build run again only when they change.
type priceTableCache struct {
	mu    sync.Mutex
	key   string
	table *pricing.Table
}

// errPriceListAddressRefused is the dial error for a target address a price
// list is never fetched from.
var errPriceListAddressRefused = errors.New("price list host address refused")

// refusePriceListAddress is the dialer Control hook of the price-list client:
// it runs on the resolved address of every connection (so a redirect or a DNS
// name cannot get around it) and refuses link-local targets, which include
// the cloud instance-metadata address 169.254.169.254, plus unspecified and
// multicast ones. Private and loopback addresses stay allowed: an internal
// mirror of the list is a legitimate source on premises.
func refusePriceListAddress(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("%w: %s", errPriceListAddressRefused, address)
	}
	ip := ap.Addr().Unmap()
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() {
		return fmt.Errorf("%w: %s", errPriceListAddressRefused, ip)
	}
	return nil
}

// priceListHTTPClient fetches price lists: a dedicated client (not the vendor
// clients) that refuses redirects to anything but http(s) and connections to
// the addresses refusePriceListAddress names.
func priceListHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	dialer := &net.Dialer{Timeout: priceListFetchTimeout, KeepAlive: 30 * time.Second, Control: refusePriceListAddress}
	transport.DialContext = dialer.DialContext
	return &http.Client{
		Transport: transport,
		Timeout:   priceListFetchTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("redirect to %q refused", req.URL.Scheme)
			}
			if len(via) >= priceListMaxRedirects {
				return errors.New("too many redirects")
			}
			return nil
		},
	}
}

func validatePricingSourceURL(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("price list URL must be an absolute http or https URL")
	}
	return nil
}

// activePriceList reads the stored admin price list; a read failure counts as
// "none" (logged once) so pricing never blocks a read.
func (s *Service) activePriceList(ctx context.Context) (store.PriceList, bool) {
	if s.priceLists == nil {
		return store.PriceList{}, false
	}
	pl, ok, err := s.priceLists.ActivePriceList(ctx)
	if err != nil {
		s.warnPriceTable(err)
		return store.PriceList{}, false
	}
	return pl, ok
}

// priceTable is the price table in force: the admin-loaded list (else the
// embedded LiteLLM snapshot) with the admin overrides from the
// vendor_model_price_overrides system setting applied. A read or parse
// failure falls back to the embedded table or to no overrides (logged once),
// so pricing never blocks a read. The built table is memoised on (overrides,
// active list identity); only the two cheap reads happen per call.
func (s *Service) priceTable(ctx context.Context) *pricing.Table {
	var rawOverrides string
	if s.settings != nil {
		if values, err := s.settings.SystemSettings(ctx); err != nil {
			s.warnPriceTable(err)
		} else {
			rawOverrides = values[vendorModelPriceOverridesKey]
		}
	}
	list, hasList := s.activePriceList(ctx)
	key := rawOverrides
	if hasList {
		key += "\x00" + priceListSource(list)
	}

	s.priceCache.mu.Lock()
	defer s.priceCache.mu.Unlock()
	if s.priceCache.table != nil && s.priceCache.key == key {
		return s.priceCache.table
	}
	table := s.buildPriceTable(rawOverrides, list, hasList)
	s.priceCache.key, s.priceCache.table = key, table
	return table
}

// priceListSource identifies one load of a list (source plus load time).
func priceListSource(pl store.PriceList) string {
	return pl.Source + ":" + pl.LoadedAt.UTC().Format(time.RFC3339Nano)
}

func (s *Service) buildPriceTable(rawOverrides string, list store.PriceList, hasList bool) *pricing.Table {
	base := pricing.Embedded()
	if hasList {
		t, err := pricing.FromJSON([]byte(list.Body), priceListSource(list))
		if err != nil {
			s.warnPriceTable(err)
		} else {
			base = t
		}
	}
	if rawOverrides == "" {
		return base
	}
	overrides, err := pricing.ParseOverrides(rawOverrides)
	if err != nil {
		s.warnPriceTable(err)
		return base
	}
	return base.WithOverrides(overrides)
}

func (s *Service) warnPriceTable(err error) {
	if s.priceTableWarned.CompareAndSwap(false, true) {
		slog.Warn("vendor price data unavailable; falling back to the embedded price table or no overrides", "err", err)
	}
}

// pricingSourceURL is the stored source URL with the default applied.
func (s *Service) pricingSourceURL(ctx context.Context) string {
	if s.settings != nil {
		if values, err := s.settings.SystemSettings(ctx); err == nil {
			if v := strings.TrimSpace(values[pricingSourceURLKey]); v != "" {
				return v
			}
		}
	}
	return defaultPricingSourceURL
}

func (s *Service) priceListStatus(ctx context.Context) PriceListStatusDTO {
	dto := PriceListStatusDTO{SourceURL: s.pricingSourceURL(ctx)}
	if pl, ok := s.activePriceList(ctx); ok {
		dto.Source, dto.SourceRef = pl.Source, pl.SourceRef
		dto.LoadedAt, dto.ModelCount = pl.LoadedAt.UTC().Format(time.RFC3339), pl.ModelCount
		return dto
	}
	emb := pricing.Embedded()
	dto.Source = priceListSourceBuiltin
	dto.SourceRef, dto.LoadedAt = emb.SnapshotInfo()
	dto.ModelCount = emb.ModelCount()
	return dto
}

// PriceListStatus reports the active price list. Admin only.
func (s *Service) PriceListStatus(ctx context.Context, principal auth.Token) (PriceListStatusDTO, error) {
	if !isSystem(principal) {
		return PriceListStatusDTO{}, ErrPrincipalForbidden
	}
	return s.priceListStatus(ctx), nil
}

// PriceListModels lists every model of the active price list (including those
// priced at zero) with its admin override, plus the overrides whose id is not
// in the list, sorted by id. Admin only.
//
// Unlike priceTable, this is strict: the admin editor writes back the whole
// override set it sees here, so a failed settings read or unparseable stored
// overrides are errors, never "no overrides" (one save would then wipe them),
// and a failed read of the active list is an error too, never the built-in
// list (an Edit would prefill list prices from the wrong list). Unparseable
// stored overrides are ErrPriceListOverridesUnreadable.
func (s *Service) PriceListModels(ctx context.Context, principal auth.Token) ([]PriceListModelDTO, error) {
	if !isSystem(principal) {
		return nil, ErrPrincipalForbidden
	}
	out, err := s.priceListModels(ctx)
	if err != nil {
		// The response carries only a code; the cause is logged here, once.
		slog.Warn("price list models unavailable", "err", err)
	}
	return out, err
}

func (s *Service) priceListModels(ctx context.Context) ([]PriceListModelDTO, error) {
	overrides, err := s.storedOverridesStrict(ctx)
	if err != nil {
		return nil, err
	}
	base, err := s.activeTableStrict(ctx)
	if err != nil {
		return nil, err
	}
	return priceListModelDTOs(base.WithOverrides(overrides).Entries()), nil
}

// storedOverridesStrict reads and parses the stored overrides; a failed read
// or an unparseable value is an error (ErrPriceListOverridesUnreadable for the
// latter), never "no overrides".
func (s *Service) storedOverridesStrict(ctx context.Context) (map[string]pricing.Price, error) {
	var rawOverrides string
	if s.settings != nil {
		values, err := s.settings.SystemSettings(ctx)
		if err != nil {
			return nil, fmt.Errorf("read vendor model price overrides: %w", err)
		}
		rawOverrides = values[vendorModelPriceOverridesKey]
	}
	overrides, err := pricing.ParseOverrides(rawOverrides)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPriceListOverridesUnreadable, err)
	}
	return overrides, nil
}

// activeTableStrict is the active price list (else the embedded snapshot); a
// failed read or an unparseable stored body is an error, never the embedded
// list.
func (s *Service) activeTableStrict(ctx context.Context) (*pricing.Table, error) {
	if s.priceLists == nil {
		return pricing.Embedded(), nil
	}
	pl, ok, err := s.priceLists.ActivePriceList(ctx)
	if err != nil {
		return nil, fmt.Errorf("read active price list: %w", err)
	}
	if !ok {
		return pricing.Embedded(), nil
	}
	base, err := pricing.FromJSON([]byte(pl.Body), priceListSource(pl))
	if err != nil {
		return nil, fmt.Errorf("parse active price list: %w", err)
	}
	return base, nil
}

// priceListModelDTOs merges the list entries and the overrides by id, sorted
// by id. An override has no long-context tier.
func priceListModelDTOs(e pricing.Entries) []PriceListModelDTO {
	byID := make(map[string]*PriceListModelDTO, len(e.List)+len(e.Overrides))
	for id, p := range e.List {
		byID[id] = &PriceListModelDTO{ID: id, List: priceListModelPrices(p)}
	}
	for id, p := range e.Overrides {
		m, ok := byID[id]
		if !ok {
			m = &PriceListModelDTO{ID: id}
			byID[id] = m
		}
		o := priceListModelPrices(p)
		o.InputAbove200kPerMTok, o.OutputAbove200kPerMTok = 0, 0
		m.Override = o
	}
	out := make([]PriceListModelDTO, 0, len(byID))
	for _, m := range byID {
		out = append(out, *m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// LoadPriceListFromURL fetches the list from the stored pricing_source_url
// (default: LiteLLM main) and makes it the active list. It runs only when an
// admin asks; a failure leaves the stored list untouched.
func (s *Service) LoadPriceListFromURL(ctx context.Context, principal auth.Token) (PriceListStatusDTO, error) {
	if !isSystem(principal) {
		return PriceListStatusDTO{}, ErrPrincipalForbidden
	}
	if s.priceLists == nil {
		return PriceListStatusDTO{}, ErrPriceListUnavailable
	}
	src := s.pricingSourceURL(ctx)
	if err := validatePricingSourceURL(src); err != nil {
		return PriceListStatusDTO{}, fmt.Errorf("%w: %v", ErrPricingSourceURLInvalid, err)
	}
	raw, err := fetchPriceList(ctx, src)
	if err != nil {
		return PriceListStatusDTO{}, err
	}
	return s.storePriceList(ctx, priceListSourceURL, src, raw)
}

// UploadPriceList makes the uploaded LiteLLM-format file the active list.
func (s *Service) UploadPriceList(ctx context.Context, principal auth.Token, filename string, body io.Reader) (PriceListStatusDTO, error) {
	if !isSystem(principal) {
		return PriceListStatusDTO{}, ErrPrincipalForbidden
	}
	if s.priceLists == nil {
		return PriceListStatusDTO{}, ErrPriceListUnavailable
	}
	raw, err := readPriceListBody(body)
	if err != nil {
		return PriceListStatusDTO{}, err
	}
	ref := path.Base(strings.ReplaceAll(strings.TrimSpace(filename), `\`, "/"))
	if ref == "." || ref == "/" {
		ref = ""
	}
	if len(ref) > priceListMaxRefLen {
		ref = ref[:priceListMaxRefLen]
	}
	return s.storePriceList(ctx, priceListSourceUpload, ref, raw)
}

// ResetPriceList removes the admin list so the embedded snapshot applies.
func (s *Service) ResetPriceList(ctx context.Context, principal auth.Token) (PriceListStatusDTO, error) {
	if !isSystem(principal) {
		return PriceListStatusDTO{}, ErrPrincipalForbidden
	}
	if s.priceLists != nil {
		if err := s.priceLists.ClearActivePriceList(ctx); err != nil {
			return PriceListStatusDTO{}, err
		}
	}
	return s.priceListStatus(ctx), nil
}

func (s *Service) storePriceList(ctx context.Context, source, ref string, raw []byte) (PriceListStatusDTO, error) {
	filtered, count, err := pricing.FilterLiteLLM(raw)
	if err != nil {
		return PriceListStatusDTO{}, fmt.Errorf("%w: %v", ErrPriceListInvalid, err)
	}
	pl := store.PriceList{
		Source: source, SourceRef: ref, LoadedAt: s.clock().UTC(),
		ModelCount: count, Body: string(filtered),
	}
	if _, err := pricing.FromJSON(filtered, priceListSource(pl)); err != nil {
		return PriceListStatusDTO{}, fmt.Errorf("%w: %v", ErrPriceListInvalid, err)
	}
	if err := s.priceLists.SetActivePriceList(ctx, pl); err != nil {
		return PriceListStatusDTO{}, err
	}
	return s.priceListStatus(ctx), nil
}

// readPriceListBody reads at most priceListMaxBytes; one more byte is an error.
func readPriceListBody(r io.Reader) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, priceListMaxBytes+1))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, ErrPriceListTooLarge
		}
		return nil, fmt.Errorf("%w: read failed: %v", ErrPriceListInvalid, err)
	}
	if len(raw) > priceListMaxBytes {
		return nil, ErrPriceListTooLarge
	}
	return raw, nil
}

func fetchPriceList(ctx context.Context, src string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPriceListFetchFailed, err)
	}
	resp, err := priceListHTTPClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPriceListFetchFailed, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("%w: HTTP %d", ErrPriceListFetchFailed, resp.StatusCode)
	}
	raw, err := readPriceListBody(resp.Body)
	if errors.Is(err, ErrPriceListInvalid) {
		return nil, fmt.Errorf("%w: %v", ErrPriceListFetchFailed, err)
	}
	return raw, err
}
