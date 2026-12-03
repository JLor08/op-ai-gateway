// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package claudecode

import (
	"context"
	"fmt"
	"op-ai-gateway-connect/internal/cliversion"
	"op-ai-gateway-connect/internal/target"
)

// minVersion is the first Claude Code that shows the modelPicker
// descriptions in /model (see the user guide's requirements).
var minVersion = cliversion.Version{Major: 2, Minor: 1, Patch: 242}

const msgOldVersion = "Claude Code %s ist älter als %s; die Modellbeschreibungen in /model erscheinen erst ab dieser Version."

// installedVersion reads `claude --version` of the claude found on env's
// PATH; false when none is found or its version is unreadable.
func installedVersion(ctx context.Context, env target.Env) (cliversion.Version, bool) {
	bin, ok := cliversion.Find(env, "claude")
	if !ok {
		return cliversion.Version{}, false
	}
	return cliversion.Read(ctx, bin, nil, "")
}

// versionWarning returns the warning for an outdated Claude Code. It never
// blocks: an unknown version gives no warning.
func versionWarning(ctx context.Context, env target.Env) []string {
	v, ok := installedVersion(ctx, env)
	if !ok || !v.Less(minVersion) {
		return nil
	}
	return []string{fmt.Sprintf(msgOldVersion, v, minVersion)}
}
