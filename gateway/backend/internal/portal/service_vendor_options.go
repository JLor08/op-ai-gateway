// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
)

// ListUsableVendorAccounts supplies usage editors with the selected identity's
// active accounts. Management permissions never widen this list. A service's
// token manager may inspect that service's options without borrowing its reach.
func (s *Service) ListUsableVendorAccounts(ctx context.Context, caller auth.Token, serviceID string) (VendorAccountListResponse, error) {
	out := VendorAccountListResponse{Data: []VendorAccountDTO{}}
	if err := s.requireVendorAccountsEnabled(ctx); err != nil {
		return out, err
	}
	principal := userTokenPrincipal(caller)
	if serviceID != "" {
		service, err := s.authorizeServiceTokens(ctx, caller, serviceID)
		if err != nil {
			return out, err
		}
		principal = serviceTokenPrincipal(service.ID)
	}
	accounts, err := s.VendorAccountsForRouting(ctx, principal)
	if err != nil {
		return out, err
	}
	subscriptionsOn := s.VendorSubscriptionsEnabled(ctx)
	for _, acc := range accounts {
		if vendorGroupNotUsableReason(acc, subscriptionsOn) != "" {
			out.UnavailableAccountIDs = append(out.UnavailableAccountIDs, acc.ID)
			continue
		}
		dto, err := s.memberVendorAccountDTO(ctx, acc)
		if err != nil {
			return VendorAccountListResponse{}, err
		}
		dto.IsOwner = routing.TokenOwnsVendorAccount(principal, acc)
		if dto.IsOwner {
			dto.SharedBy = ""
		}
		out.Data = append(out.Data, dto)
	}
	return out, nil
}
