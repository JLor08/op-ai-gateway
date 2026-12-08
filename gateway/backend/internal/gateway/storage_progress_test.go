// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"op-ai-gateway/internal/portal"
	"strings"
	"testing"
	"time"
)

func TestProgressRegistryClampsAndETA(t *testing.T) {
	var r storageProgressRegistry
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

	r.Set("srv", portal.AgentTransferJobReport{JobID: "j1", Phase: "transferring", BytesDone: 100, BytesTotal: 1000, RateBPS: 100, CurrentFile: "a.gguf"}, now)
	got, ok := r.Get("j1")
	if !ok || got.ETASeconds == nil || *got.ETASeconds != 9 || got.CurrentFile != "a.gguf" || !got.UpdatedAt.Equal(now) {
		t.Fatalf("progress = %+v ok=%v", got, ok)
	}
	// ETA rounds up.
	r.Set("srv", portal.AgentTransferJobReport{JobID: "j1", Phase: "transferring", BytesDone: 0, BytesTotal: 10, RateBPS: 3}, now)
	if got, _ = r.Get("j1"); got.ETASeconds == nil || *got.ETASeconds != 4 {
		t.Fatalf("eta = %v", got.ETASeconds)
	}
	// No rate: no ETA. Negative figures clamp to zero.
	r.Set("srv", portal.AgentTransferJobReport{JobID: "j2", Phase: "transferring", BytesDone: -5, BytesTotal: -9, RateBPS: -1}, now)
	got, _ = r.Get("j2")
	if got.BytesDone != 0 || got.BytesTotal != 0 || got.RateBPS != 0 || got.ETASeconds != nil {
		t.Fatalf("clamped = %+v", got)
	}
	// Done beyond total: ETA zero, not negative.
	r.Set("srv", portal.AgentTransferJobReport{JobID: "j3", Phase: "transferring", BytesDone: 20, BytesTotal: 10, RateBPS: 5}, now)
	if got, _ = r.Get("j3"); got.ETASeconds == nil || *got.ETASeconds != 0 {
		t.Fatalf("eta = %v", got.ETASeconds)
	}
	// The current file is bounded without splitting a rune.
	r.Set("srv", portal.AgentTransferJobReport{JobID: "j4", Phase: "transferring", CurrentFile: strings.Repeat("ä", 400)}, now)
	got, _ = r.Get("j4")
	if len(got.CurrentFile) > maxProgressCurrentFileBytes || !strings.HasPrefix(got.CurrentFile, "ä") || strings.ContainsRune(got.CurrentFile, '�') {
		t.Fatalf("current file = %d bytes", len(got.CurrentFile))
	}

	at, ok := r.LastReport("j1")
	if !ok || !at.Equal(now) {
		t.Fatalf("LastReport = %v %v", at, ok)
	}
	r.Forget("j1")
	if _, ok := r.Get("j1"); ok {
		t.Fatal("Forget kept the entry")
	}
	if _, ok := r.LastReport("j1"); ok {
		t.Fatal("Forget kept the report time")
	}
	r.prune(now.Add(2*time.Hour), time.Hour)
	if _, ok := r.Get("j2"); ok {
		t.Fatal("prune kept an old entry")
	}
	// An empty job id is ignored; a nil registry is inert.
	r.Set("srv", portal.AgentTransferJobReport{}, now)
	var nilReg *storageProgressRegistry
	nilReg.Set("s", portal.AgentTransferJobReport{JobID: "x"}, now)
	if _, ok := nilReg.Get("x"); ok {
		t.Fatal("nil registry returned an entry")
	}
}

func TestProgressRegistryDropsUnknownPhase(t *testing.T) {
	var r storageProgressRegistry
	r.Set("srv", portal.AgentTransferJobReport{JobID: "j", Phase: "pwned"}, time.Now())
	if _, ok := r.Get("j"); ok {
		t.Fatal("an unknown phase was stored")
	}
	r.Set("srv", portal.AgentTransferJobReport{JobID: "j", Phase: "verifying"}, time.Now())
	if _, ok := r.Get("j"); !ok {
		t.Fatal("a known phase was dropped")
	}
}
