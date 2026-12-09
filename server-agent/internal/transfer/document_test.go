// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package transfer

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestScriptedJobReportWire pins the wire names a scripted install adds: the
// scripting phase, the script log and the snapshot digest, all omitted when
// empty.
func TestScriptedJobReportWire(t *testing.T) {
	if PhaseScripting != "scripting" {
		t.Fatalf("PhaseScripting = %q", PhaseScripting)
	}
	raw, err := json.Marshal(JobReport{JobID: "j", Phase: PhaseScripting, ScriptLog: "log", Result: &JobResult{SnapshotDigest: "d"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"phase":"scripting"`, `"script_log":"log"`, `"snapshot_digest":"d"`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("%s lacks %s", raw, want)
		}
	}
	raw, _ = json.Marshal(JobReport{JobID: "j", Phase: PhaseDone, Result: &JobResult{Path: "/p"}})
	if strings.Contains(string(raw), "script_log") || strings.Contains(string(raw), "snapshot_digest") {
		t.Fatalf("empty script fields travel: %s", raw)
	}
}
