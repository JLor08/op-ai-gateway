// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package claudecat

import (
	"context"
	"op-ai-gateway-connect/internal/gatewayapi"
)

// Fetch reads the Anthropic model list (authoritative; any failure aborts,
// gatewayapi.ErrUnauthorized is returned unchanged) and the OpenAI-style
// list (optional enrichment; failure becomes a warning). root is the
// normalised Claude root from gwurl.ClaudeRoot.
func Fetch(ctx context.Context, c *gatewayapi.Client, root string) (anthropic, openai []gatewayapi.Row, warnings []string, err error) {
	cl := *c
	cl.Flavor = gatewayapi.FlavorAnthropic
	anthropic, err = cl.Rows(ctx, root+"/anthropic/v1/models")
	if err == nil {
		_, err = IndexRows(anthropic)
	}
	if err != nil {
		return nil, nil, nil, err
	}
	openai, err = cl.Rows(ctx, root+"/v1/models")
	if err == nil {
		_, err = IndexRows(openai)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, nil, ctx.Err()
		}
		return anthropic, nil, []string{"Optionale Kontext-/Capability-Daten fehlen: " + err.Error()}, nil
	}
	return anthropic, openai, nil, nil
}
