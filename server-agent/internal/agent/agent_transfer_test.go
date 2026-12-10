// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package agent

import (
	"context"
	"encoding/json"
	"op-ai-server-agent/internal/config"
	"sync"
	"testing"
	"time"
)

// fakeTransferDriver records every Sync payload and serves a settable report.
type fakeTransferDriver struct {
	mu     sync.Mutex
	pushes []string
	report json.RawMessage
}

func (f *fakeTransferDriver) Sync(_ context.Context, pushed json.RawMessage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pushes = append(f.pushes, string(pushed))
}

func (f *fakeTransferDriver) Report() (json.RawMessage, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.report, len(f.report) > 0
}

func (f *fakeTransferDriver) setReport(r string) {
	f.mu.Lock()
	f.report = json.RawMessage(r)
	f.mu.Unlock()
}

func (f *fakeTransferDriver) syncs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.pushes...)
}

// transferPoster is a poster that wakes and reports like *client.WSSender.
type transferPoster struct {
	capturePoster
	wake chan json.RawMessage

	rmu     sync.Mutex
	reports []string
}

func (p *transferPoster) TransferUpdates() <-chan json.RawMessage { return p.wake }

func (p *transferPoster) PostTransferReport(_ context.Context, raw json.RawMessage) error {
	p.rmu.Lock()
	defer p.rmu.Unlock()
	p.reports = append(p.reports, string(raw))
	return nil
}

func (p *transferPoster) reportCount() int {
	p.rmu.Lock()
	defer p.rmu.Unlock()
	return len(p.reports)
}

func TestRunTriggersTransferSyncOnWakeAndPostsReport(t *testing.T) {
	old := transferReportInterval
	transferReportInterval = 5 * time.Millisecond
	defer func() { transferReportInterval = old }()

	poster := &transferPoster{wake: make(chan json.RawMessage, 1)}
	drv := &fakeTransferDriver{}
	cfg := config.Config{Interval: time.Hour, SystemReportInterval: time.Hour}
	a := NewFromDeps(cfg, Deps{Poster: poster, Transfers: drv})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := a.Run(ctx); err != nil {
			t.Errorf("Run: %v", err)
		}
	}()
	defer func() { cancel(); <-done }()

	// The startup sync is a nil ("resync over HTTP") one.
	waitUntil(t, time.Second, func() bool { return len(drv.syncs()) >= 1 })
	if got := drv.syncs()[0]; got != "" {
		t.Fatalf("startup sync payload = %q, want nil", got)
	}

	payload := `{"etag":"t1","storage":{}}`
	poster.wake <- json.RawMessage(payload)
	waitUntil(t, time.Second, func() bool { return len(drv.syncs()) >= 2 })
	if got := drv.syncs()[1]; got != payload {
		t.Fatalf("wake sync payload = %q, want %q", got, payload)
	}

	// An empty report posts nothing; a non-empty one is posted, whole, each tick.
	time.Sleep(30 * time.Millisecond)
	if n := poster.reportCount(); n != 0 {
		t.Fatalf("empty report was posted %d times", n)
	}
	drv.setReport(`{"jobs":[{"job_id":"j1","phase":"done"}]}`)
	waitUntil(t, time.Second, func() bool { return poster.reportCount() >= 2 })
	poster.rmu.Lock()
	first := poster.reports[0]
	poster.rmu.Unlock()
	if first != `{"jobs":[{"job_id":"j1","phase":"done"}]}` {
		t.Fatalf("report = %s", first)
	}
}

// With no transfer driver Run neither syncs nor reports, even through a poster
// that could.
func TestRunWithoutTransfersIsUnchanged(t *testing.T) {
	old := transferReportInterval
	transferReportInterval = time.Millisecond
	defer func() { transferReportInterval = old }()

	poster := &transferPoster{wake: make(chan json.RawMessage, 1)}
	cfg := config.Config{Interval: time.Hour, SystemReportInterval: time.Hour}
	a := NewFromDeps(cfg, Deps{Poster: poster})
	if tk, c := a.newTransferTicker(time.Millisecond); tk != nil || c != nil {
		t.Fatal("transfer poll ticker exists without a driver")
	}
	if tk, c := a.newTransferReportTicker(); tk != nil || c != nil {
		t.Fatal("transfer report ticker exists without a driver")
	}
	a.triggerTransferSync(context.Background(), nil) // must not panic
	a.postTransferReport(context.Background())

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = a.Run(ctx) }()
	poster.wake <- json.RawMessage(`{"etag":"x"}`)
	time.Sleep(30 * time.Millisecond)
	cancel()
	<-done
	if poster.reportCount() != 0 {
		t.Fatal("a report was posted without a driver")
	}
}

func TestTransferGateFollowsGatewayDeclaration(t *testing.T) {
	feats := &fakeGatewayFeatures{}
	a := NewFromDeps(config.Config{}, Deps{Poster: &capturePoster{}, GatewayFeatures: feats})
	gate := a.TransferGate()
	if gate(context.Background()) {
		t.Fatal("gate open while the gateway declares nothing")
	}
	feats.set([]string{"storage_transfers"}, nil)
	now := time.Now().Add(gatewayFeatureRecheckInterval + time.Second)
	a.now = func() time.Time { return now }
	if !gate(context.Background()) {
		t.Fatal("gate closed after the gateway declared storage_transfers")
	}
}

// Two goroutines asking at once must be race-free (run with -race).
func TestTransferGateConcurrentWithCollectCycle(t *testing.T) {
	feats := &fakeGatewayFeatures{names: []string{"storage_transfers"}}
	a := NewFromDeps(config.Config{}, Deps{Poster: &capturePoster{}, GatewayFeatures: feats})
	gate := a.TransferGate()
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				_ = gate(context.Background())
				_ = a.gatewayDeclares(context.Background(), "x")
			}
		}()
	}
	wg.Wait()
}

// blockingTransferDriver's Sync blocks until release is closed.
type blockingTransferDriver struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingTransferDriver) Sync(context.Context, json.RawMessage) {
	b.once.Do(func() { close(b.entered) })
	<-b.release
}

func (b *blockingTransferDriver) Report() (json.RawMessage, bool) { return nil, false }

// TestRunWaitsForTheTransferSyncInFlight: Run returns only after a Sync in
// flight (a consumer's Apply) has finished, so main's Close of the consumers
// never races it; the wait is bounded.
func TestRunWaitsForTheTransferSyncInFlight(t *testing.T) {
	drv := &blockingTransferDriver{entered: make(chan struct{}), release: make(chan struct{})}
	cfg := config.Config{Interval: time.Hour, SystemReportInterval: time.Hour}
	a := NewFromDeps(cfg, Deps{Poster: &capturePoster{}, Transfers: drv})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = a.Run(ctx)
	}()
	<-drv.entered
	cancel()
	select {
	case <-done:
		t.Fatal("Run returned while a transfer sync was in flight")
	case <-time.After(100 * time.Millisecond):
	}
	close(drv.release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after the sync finished")
	}
}

// TestRunTransferShutdownWaitIsBounded: a Sync that never returns holds Run
// at most transferShutdownWait.
func TestRunTransferShutdownWaitIsBounded(t *testing.T) {
	old := transferShutdownWait
	transferShutdownWait = 50 * time.Millisecond
	defer func() { transferShutdownWait = old }()
	drv := &blockingTransferDriver{entered: make(chan struct{}), release: make(chan struct{})}
	defer close(drv.release)
	cfg := config.Config{Interval: time.Hour, SystemReportInterval: time.Hour}
	a := NewFromDeps(cfg, Deps{Poster: &capturePoster{}, Transfers: drv})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = a.Run(ctx)
	}()
	<-drv.entered
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run waited past transferShutdownWait")
	}
}
