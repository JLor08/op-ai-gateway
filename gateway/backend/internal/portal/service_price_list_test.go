// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/pricing"
	"op-ai-gateway/internal/store"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const onlyHereList = `{"only-here-model":{"mode":"chat","litellm_provider":"anthropic","input_cost_per_token":1e-6,"output_cost_per_token":2e-6}}`

func priceListService(t *testing.T) (*Service, *atomic.Int64) {
	t.Helper()
	var tick atomic.Int64
	clock := func() time.Time {
		return time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC).Add(time.Duration(tick.Add(1)) * time.Minute)
	}
	return NewService(ServiceDeps{SystemSettings: NewMemorySystemSettings(), Clock: clock}), &tick
}

func setPricingSourceURL(t *testing.T, svc *Service, u string) {
	t.Helper()
	if _, err := svc.UpdateSystemSettings(context.Background(), systemToken(), UpdateSystemSettingsRequest{PricingSourceURL: &u}); err != nil {
		t.Fatalf("set pricing_source_url %q: %v", u, err)
	}
}

func TestPriceListLoadFromURLReplacesBuiltinSnapshot(t *testing.T) {
	svc, _ := priceListService(t)
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(onlyHereList))
	}))
	defer srv.Close()

	status, err := svc.PriceListStatus(ctx, systemToken())
	if err != nil || status.Source != "builtin" || status.ModelCount == 0 || status.LoadedAt == "" || status.SourceRef == "" {
		t.Fatalf("builtin status = %+v, %v", status, err)
	}
	if status.SourceURL != defaultPricingSourceURL {
		t.Fatalf("default source url = %q", status.SourceURL)
	}
	before := svc.priceTable(ctx)
	if _, ok := before.Lookup("anthropic", "only-here-model", ""); ok {
		t.Fatal("model present before load")
	}

	setPricingSourceURL(t, svc, srv.URL)
	got, err := svc.LoadPriceListFromURL(ctx, systemToken())
	if err != nil {
		t.Fatal(err)
	}
	if got.Source != "url" || got.SourceRef != srv.URL || got.ModelCount != 1 || got.SourceURL != srv.URL || got.LoadedAt == "" {
		t.Fatalf("status after load = %+v", got)
	}
	after := svc.priceTable(ctx)
	if p, ok := after.Lookup("anthropic", "only-here-model", ""); !ok || p.InputPerToken != 1e-6 {
		t.Fatalf("Lookup = %+v, %v", p, ok)
	}
	if _, ok := after.Lookup("anthropic", "claude-sonnet-4-5", ""); ok {
		t.Fatal("builtin model still found: the loaded list must replace the snapshot")
	}
	if after.Version() == before.Version() {
		t.Fatalf("version unchanged after load: %q", after.Version())
	}
	// A second load is a new identity even with identical content.
	if _, err := svc.LoadPriceListFromURL(ctx, systemToken()); err != nil {
		t.Fatal(err)
	}
	if again := svc.priceTable(ctx); again.Version() == after.Version() {
		t.Fatalf("version equal across two loads: %q", again.Version())
	}
}

func TestPriceListLoadFailureKeepsStoredList(t *testing.T) {
	svc, _ := priceListService(t)
	ctx := context.Background()
	var code atomic.Int64
	code.Store(200)
	var tooBig atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if c := int(code.Load()); c != 200 {
			http.Error(w, "nope", c)
			return
		}
		if tooBig.Load() {
			_, _ = w.Write([]byte(strings.Repeat(" ", priceListMaxBytes+1)))
			return
		}
		_, _ = w.Write([]byte(onlyHereList))
	}))
	defer srv.Close()
	setPricingSourceURL(t, svc, srv.URL)
	if _, err := svc.LoadPriceListFromURL(ctx, systemToken()); err != nil {
		t.Fatal(err)
	}
	loaded := svc.priceTable(ctx).Version()

	code.Store(404)
	if _, err := svc.LoadPriceListFromURL(ctx, systemToken()); !errors.Is(err, ErrPriceListFetchFailed) {
		t.Fatalf("404 err = %v, want ErrPriceListFetchFailed", err)
	}
	code.Store(200)
	tooBig.Store(true)
	if _, err := svc.LoadPriceListFromURL(ctx, systemToken()); !errors.Is(err, ErrPriceListTooLarge) {
		t.Fatalf("oversized err = %v, want ErrPriceListTooLarge", err)
	}
	if svc.priceTable(ctx).Version() != loaded {
		t.Fatal("a failed load changed the stored list")
	}
}

func TestPriceListLoadRejectsBadURLsAndRedirects(t *testing.T) {
	svc, _ := priceListService(t)
	ctx := context.Background()
	bad := "ftp://example.test/prices.json"
	if _, err := svc.UpdateSystemSettings(ctx, systemToken(), UpdateSystemSettingsRequest{PricingSourceURL: &bad}); !errors.Is(err, ErrPricingSourceURLInvalid) {
		t.Fatalf("save ftp url err = %v", err)
	}
	// A value that bypassed validation (stored directly) is refused at load.
	settings := svc.settings.(*MemorySystemSettings)
	if err := settings.SetSystemSetting(ctx, pricingSourceURLKey, bad, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.LoadPriceListFromURL(ctx, systemToken()); !errors.Is(err, ErrPricingSourceURLInvalid) {
		t.Fatalf("load ftp url err = %v", err)
	}

	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "ftp://example.test/p.json", http.StatusFound)
	}))
	defer redirect.Close()
	setPricingSourceURL(t, svc, redirect.URL)
	if _, err := svc.LoadPriceListFromURL(ctx, systemToken()); !errors.Is(err, ErrPriceListFetchFailed) {
		t.Fatalf("ftp redirect err = %v, want ErrPriceListFetchFailed", err)
	}

	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) }))
	defer empty.Close()
	setPricingSourceURL(t, svc, empty.URL)
	if _, err := svc.LoadPriceListFromURL(ctx, systemToken()); !errors.Is(err, ErrPriceListInvalid) {
		t.Fatalf("empty list err = %v, want ErrPriceListInvalid", err)
	}
	if st, _ := svc.PriceListStatus(ctx, systemToken()); st.Source != "builtin" {
		t.Fatalf("failed loads stored something: %+v", st)
	}
}

func TestPriceListUploadAndReset(t *testing.T) {
	svc, _ := priceListService(t)
	ctx := context.Background()

	if _, err := svc.UploadPriceList(ctx, systemToken(), "x.json", strings.NewReader(`{"a":{"mode":"embedding","litellm_provider":"openai"}}`)); !errors.Is(err, ErrPriceListInvalid) {
		t.Fatalf("no-models upload err = %v", err)
	}
	if _, err := svc.UploadPriceList(ctx, systemToken(), "x.json", strings.NewReader(strings.Repeat(" ", priceListMaxBytes+1))); !errors.Is(err, ErrPriceListTooLarge) {
		t.Fatalf("oversized upload err = %v", err)
	}
	if st, _ := svc.PriceListStatus(ctx, systemToken()); st.Source != "builtin" {
		t.Fatalf("rejected uploads stored something: %+v", st)
	}

	got, err := svc.UploadPriceList(ctx, systemToken(), `C:\tmp\dir/prices.json`, strings.NewReader(onlyHereList))
	if err != nil {
		t.Fatal(err)
	}
	if got.Source != "upload" || got.SourceRef != "prices.json" || got.ModelCount != 1 {
		t.Fatalf("upload status = %+v", got)
	}
	if _, ok := svc.priceTable(ctx).Lookup("anthropic", "only-here-model", ""); !ok {
		t.Fatal("uploaded model not found")
	}

	reset, err := svc.ResetPriceList(ctx, systemToken())
	if err != nil || reset.Source != "builtin" {
		t.Fatalf("reset = %+v, %v", reset, err)
	}
	if _, ok := svc.priceTable(ctx).Lookup("anthropic", "only-here-model", ""); ok {
		t.Fatal("uploaded model survived reset")
	}
}

func TestPriceListOperationsAreAdminOnly(t *testing.T) {
	svc, _ := priceListService(t)
	ctx := context.Background()
	for _, tok := range []struct {
		name string
		call func() error
	}{
		{"status owner", func() error { _, err := svc.PriceListStatus(ctx, ownerToken()); return err }},
		{"status admin", func() error { _, err := svc.PriceListStatus(ctx, adminToken()); return err }},
		{"load", func() error { _, err := svc.LoadPriceListFromURL(ctx, adminToken()); return err }},
		{"upload", func() error {
			_, err := svc.UploadPriceList(ctx, adminToken(), "p.json", strings.NewReader(onlyHereList))
			return err
		}},
		{"reset", func() error { _, err := svc.ResetPriceList(ctx, adminToken()); return err }},
	} {
		if err := tok.call(); !errors.Is(err, ErrPrincipalForbidden) {
			t.Fatalf("%s err = %v, want ErrPrincipalForbidden", tok.name, err)
		}
	}
}

func TestPriceTableIsMemoised(t *testing.T) {
	svc, _ := priceListService(t)
	ctx := context.Background()
	first := svc.priceTable(ctx)
	if svc.priceTable(ctx) != first {
		t.Fatal("table rebuilt although nothing changed")
	}
	ov := `{"x-model":{"input":3,"output":15}}`
	if _, err := svc.UpdateSystemSettings(ctx, systemToken(), UpdateSystemSettingsRequest{VendorModelPriceOverrides: &ov}); err != nil {
		t.Fatal(err)
	}
	withOverride := svc.priceTable(ctx)
	if withOverride == first || svc.priceTable(ctx) != withOverride {
		t.Fatal("overrides change must rebuild once, then be cached")
	}
	if _, err := svc.UploadPriceList(ctx, systemToken(), "p.json", strings.NewReader(onlyHereList)); err != nil {
		t.Fatal(err)
	}
	withList := svc.priceTable(ctx)
	if withList == withOverride || svc.priceTable(ctx) != withList {
		t.Fatal("list change must rebuild once, then be cached")
	}
	if _, ok := withList.Lookup("anthropic", "x-model", ""); !ok {
		t.Fatal("override lost after list change")
	}
}

// The editor writes back the override set it reads here, so a failed settings
// read or unparseable stored overrides must be errors, not "no overrides".
func TestPriceListModelsFailsOnSettingsReadError(t *testing.T) {
	svc, _ := priceListService(t)
	svc.settings = &failingSettings{SystemSettingsStore: svc.settings, fail: true}
	if _, err := svc.PriceListModels(context.Background(), systemToken()); err == nil {
		t.Fatal("PriceListModels = nil error on a failed settings read, want an error")
	}
}

func TestPriceListModelsFailsOnUnparseableStoredOverrides(t *testing.T) {
	svc, _ := priceListService(t)
	if err := svc.settings.SetSystemSetting(context.Background(), vendorModelPriceOverridesKey, "{not json", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PriceListModels(context.Background(), systemToken()); !errors.Is(err, ErrPriceListOverridesUnreadable) {
		t.Fatalf("PriceListModels err = %v, want ErrPriceListOverridesUnreadable", err)
	}
	// Pricing reads stay fail-soft.
	if svc.priceTable(context.Background()) == nil {
		t.Fatal("priceTable must still fall back")
	}
}

// failingPriceLists is a price list store whose active-list read fails.
type failingPriceLists struct{ PriceListStore }

func (failingPriceLists) ActivePriceList(context.Context) (store.PriceList, bool, error) {
	return store.PriceList{}, false, errors.New("price list read failed")
}

// The browser feeds an editor that prefills list prices, so a failed read of
// the active list (or a stored body that no longer parses) is an error, never
// the built-in list; priceTable keeps its fail-soft fallback.
func TestPriceListModelsFailsOnActiveListError(t *testing.T) {
	ctx := context.Background()
	svc, _ := priceListService(t)
	svc.priceLists = failingPriceLists{svc.priceLists}
	if _, err := svc.PriceListModels(ctx, systemToken()); err == nil {
		t.Fatal("PriceListModels = nil error on a failed active-list read, want an error")
	}
	if svc.priceTable(ctx) == nil {
		t.Fatal("priceTable must still fall back")
	}

	svc, _ = priceListService(t)
	bad := store.PriceList{Source: "upload", SourceRef: "x.json", Body: "not json", LoadedAt: time.Now()}
	if err := svc.priceLists.SetActivePriceList(ctx, bad); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PriceListModels(ctx, systemToken()); err == nil {
		t.Fatal("PriceListModels = nil error on an unparseable active list, want an error")
	}
	if svc.priceTable(ctx) == nil {
		t.Fatal("priceTable must still fall back")
	}
}

func TestPriceListModels(t *testing.T) {
	svc, _ := priceListService(t)
	ctx := context.Background()
	if _, err := svc.PriceListModels(ctx, ownerToken()); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("non-system = %v, want ErrPrincipalForbidden", err)
	}

	// The first sorted qualifying ids, so the pick does not vary with map order.
	embedded := pricing.Embedded().Entries().List
	ids := make([]string, 0, len(embedded))
	for id := range embedded {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	listID, zeroID := "", ""
	for _, id := range ids {
		p := embedded[id]
		if listID == "" && p.Priced() && !strings.Contains(id, "/") {
			listID = id
		}
		if zeroID == "" && !p.Priced() {
			zeroID = id
		}
	}
	if listID == "" {
		t.Fatal("no priced embedded list id")
	}
	raw := `{"gpt-x":{"input":3,"output":4},"` + listID + `":{"input":1,"output":2,"cache_read":0.5}}`
	if _, err := svc.UpdateSystemSettings(ctx, systemToken(), UpdateSystemSettingsRequest{VendorModelPriceOverrides: &raw}); err != nil {
		t.Fatal(err)
	}
	got, err := svc.PriceListModels(ctx, systemToken())
	if err != nil {
		t.Fatal(err)
	}
	if !sort.SliceIsSorted(got, func(i, j int) bool { return got[i].ID < got[j].ID }) {
		t.Fatal("result not sorted")
	}
	by := map[string]PriceListModelDTO{}
	for _, m := range got {
		by[m.ID] = m
	}
	x := by["gpt-x"]
	if x.List != nil || x.Override == nil || x.Override.InputPerMTok != 3 || x.Override.OutputPerMTok != 4 {
		t.Fatalf("gpt-x = %+v", x)
	}
	l := by[listID]
	if l.List == nil || l.Override == nil || l.Override.InputPerMTok != 1 || l.Override.CacheReadPerMTok != 0.5 {
		t.Fatalf("%s = %+v", listID, l)
	}
	if zeroID == "" {
		t.Fatal("embedded list has no 0/0 entry to check")
	}
	z, ok := by[zeroID]
	if !ok || z.List == nil || z.List.InputPerMTok != 0 || z.List.OutputPerMTok != 0 || z.Override != nil {
		t.Fatalf("0/0 entry %s = %+v, %v", zeroID, z, ok)
	}
}

// "Load now" fetches an admin-set URL from the gateway host. Link-local
// (including the cloud metadata address 169.254.169.254), unspecified and
// multicast targets are never a price-list source: they are refused at dial
// time, so a redirect or a DNS name pointing there is refused too.
func TestPriceListFetchRefusesLinkLocalAndMetadataTargets(t *testing.T) {
	svc, _ := priceListService(t)
	ctx := context.Background()
	for _, u := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://[fe80::1]/p.json",
		"http://0.0.0.0/p.json",
		"http://[ff02::1]/p.json",
	} {
		setPricingSourceURL(t, svc, u)
		_, err := svc.LoadPriceListFromURL(ctx, systemToken())
		if !errors.Is(err, ErrPriceListFetchFailed) || !strings.Contains(err.Error(), errPriceListAddressRefused.Error()) {
			t.Fatalf("%s: err = %v, want a refused fetch", u, err)
		}
	}

	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	}))
	defer redirect.Close()
	setPricingSourceURL(t, svc, redirect.URL)
	if _, err := svc.LoadPriceListFromURL(ctx, systemToken()); !errors.Is(err, ErrPriceListFetchFailed) || !strings.Contains(err.Error(), errPriceListAddressRefused.Error()) {
		t.Fatalf("redirect to metadata: err = %v, want a refused fetch", err)
	}
}
