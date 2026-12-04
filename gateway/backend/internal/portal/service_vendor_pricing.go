// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"log/slog"
	"op-ai-gateway/internal/pricing"
)

// priceTable is the embedded LiteLLM price table with the admin overrides
// from the vendor_model_price_overrides system setting applied. A settings
// read or parse failure falls back to the embedded table (logged once), so
// pricing never blocks a read.
func (s *Service) priceTable(ctx context.Context) *pricing.Table {
	base := pricing.Embedded()
	if s.settings == nil {
		return base
	}
	values, err := s.settings.SystemSettings(ctx)
	if err != nil {
		s.warnPriceTable(err)
		return base
	}
	raw := values[vendorModelPriceOverridesKey]
	if raw == "" {
		return base
	}
	overrides, err := pricing.ParseOverrides(raw)
	if err != nil {
		s.warnPriceTable(err)
		return base
	}
	return base.WithOverrides(overrides)
}

func (s *Service) warnPriceTable(err error) {
	if s.priceTableWarned.CompareAndSwap(false, true) {
		slog.Warn("vendor price overrides unavailable; using the embedded price table", "err", err)
	}
}
