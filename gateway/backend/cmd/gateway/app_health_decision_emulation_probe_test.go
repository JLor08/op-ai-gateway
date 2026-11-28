// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package main

import (
	"net/http"
	"op-ai-gateway/internal/routing"
	"testing"
)

// The verdict probe skips a mapping whose effective decisions_mode and
// systemone_mode are each emulate or disabled (#380): it answers by emulation
// on its chat model, which there is no point asking the probe. A mapping with
// one native endpoint is still probed as before.
func TestDecisionPassSkipsAnEmulatingMapping(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		decisions, systemOne      routing.EndpointMode
		wantSystemOne, wantOpenAI int
	}{
		{"both emulate", routing.EndpointModeEmulate, routing.EndpointModeEmulate, 0, 0},
		{"emulate and disabled", routing.EndpointModeEmulate, routing.EndpointModeDisabled, 0, 0},
		{"disabled and emulate", routing.EndpointModeDisabled, routing.EndpointModeEmulate, 0, 0},
		{"decisions emulate, systemone native", routing.EndpointModeEmulate, routing.EndpointModePassthrough, 1, 1},
		{"decisions native, systemone emulate", routing.EndpointModeAuto, routing.EndpointModeEmulate, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := newSystemOneUpstream(t)
			up.answerPath(systemOnePathValue, http.StatusOK, systemOneYesBody)
			up.answerPath(decisionsPathValue, http.StatusOK, decisionsYesBody)
			_, port := up.hostPort(t)
			app := systemOneApp(routing.ProviderVLLM, port, routing.APIFlavorDecisions)
			app.DecisionsMode, app.SystemOneMode = tc.decisions, tc.systemOne
			runner, _, _ := systemOneRunner(t, up, app, systemOneMapping("m1", "decider"))
			runCapabilityCycle(runner)
			if countPath(up, systemOnePathValue) != tc.wantSystemOne || countPath(up, decisionsPathValue) != tc.wantOpenAI {
				t.Fatalf("upstream saw %v, want %d System One and %d OpenAI probes", pathsSeen(up), tc.wantSystemOne, tc.wantOpenAI)
			}
		})
	}
}

// Review Focus 4: a server_agent mapping whose spec says emulate is never
// asked, even while its agent reports it loaded; the spec's modes win over the
// application's.
func TestDecisionPassSkipsAnEmulatingAgentSpec(t *testing.T) {
	up := newSystemOneUpstream(t)
	up.answerPath(systemOnePathValue, http.StatusOK, systemOneYesBody)
	up.answerPath(decisionsPathValue, http.StatusOK, decisionsYesBody)
	runner, st, loaded := agentSystemOneRunner(t, up)
	st.runtimeSpecs[0].Type = string(routing.RuntimeSpecTypeVLLM)
	st.runtimeSpecs[0].DecisionsMode = routing.EndpointModeEmulate
	st.runtimeSpecs[0].SystemOneMode = routing.EndpointModeEmulate
	loaded.SetGatewayProbe("a1", []string{"decider"})
	runCapabilityCycle(runner)
	if got := pathsSeen(up); len(got) != 0 {
		t.Fatalf("an emulating agent spec was probed: %v", got)
	}
}
