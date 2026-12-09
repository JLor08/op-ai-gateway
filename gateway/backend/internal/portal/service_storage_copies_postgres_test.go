// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"op-ai-gateway/internal/routing"
	"strings"
	"testing"
	"time"
)

// TestCopyOutcomeTextOnPostgres records a failed copy whose script log and
// error message carry NUL bytes over the PostgreSQL driver, which rejects 0x00
// in a text column: the outcome is stored (without the NUL bytes) instead of
// failing the write and leaving the job to the silence sweeper. It uses a
// database of its own (openOwnPostgresStore).
func TestCopyOutcomeTextOnPostgres(t *testing.T) {
	st := openOwnPostgresStore(t, "op_portal_copy_outcome_")
	ctx := context.Background()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	job := routing.StorageJob{
		ID: "sjb_pg", Kind: routing.StorageJobCopy, State: routing.StorageJobRunning, SourceServerID: "srv_s", TargetServerID: "srv_t",
		PackageID: "spk_x", PackageSnapshot: `{}`, InstallTarget: "wsl:Ubuntu-24.04", CreatedAt: now, StartedAt: &now,
	}
	if err := st.CreateStorageJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	svc := NewService(ServiceDeps{Routes: st})
	rep := AgentTransferReport{Jobs: []AgentTransferJobReport{{
		JobID: job.ID, Phase: "failed", ErrorCode: "install.script\x00_failed", ErrorMessage: "the\x00 script failed",
		ScriptLog: "line one\x00\nline two\n",
	}}}
	if _, err := svc.RecordTransferReport(ctx, "srv_t", rep); err != nil {
		t.Fatalf("record: %v", err)
	}
	got, err := st.StorageJob(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != routing.StorageJobFailed || got.ScriptLog != "line one\nline two\n" || got.ErrorCode != "install.script_failed" || got.ErrorMessage != "the script failed" {
		t.Fatalf("stored = %+v", got)
	}
	if strings.ContainsRune(got.ScriptLog+got.ErrorMessage+got.ErrorCode, 0) {
		t.Fatal("a NUL byte was stored")
	}
}
