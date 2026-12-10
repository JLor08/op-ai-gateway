// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package agent

import (
	"context"
	"encoding/json"
	"op-ai-server-agent/internal/config"
	"op-ai-server-agent/internal/sample"
	"sync/atomic"
	"testing"
	"time"
)

type fakeStorage struct {
	pendingCalls, resends int
	have                  bool
}

func (f *fakeStorage) Caps() *sample.StorageCaps { return &sample.StorageCaps{ListenPort: 8700} }
func (f *fakeStorage) PendingInventory() (*[]sample.StoragePackageInventory, func()) {
	f.pendingCalls++
	if !f.have {
		return nil, func() {}
	}
	l := []sample.StoragePackageInventory{{PackageID: "p"}}
	return &l, func() { f.have = false }
}
func (f *fakeStorage) ResendInventory() { f.resends++; f.have = true }

func TestSampleCarriesStorageCapsAndInventoryDelta(t *testing.T) {
	poster := &flakyPoster{}
	fs := &fakeStorage{have: true}
	a := NewFromDeps(config.Config{Interval: time.Hour}, Deps{Poster: poster, Storage: fs})
	poster.fail.Store(true)
	a.collectOnce(context.Background())
	poster.fail.Store(false)
	a.collectOnce(context.Background())
	a.collectOnce(context.Background())
	if len(poster.samples) != 3 {
		t.Fatalf("samples = %d", len(poster.samples))
	}
	for i, s := range poster.samples {
		if s.Storage == nil || s.Storage.ListenPort != 8700 {
			t.Fatalf("sample %d lacks storage caps", i)
		}
	}
	if poster.samples[0].StorageInventory == nil || poster.samples[1].StorageInventory == nil {
		t.Fatal("inventory not resent after a failed post")
	}
	if poster.samples[2].StorageInventory != nil {
		t.Fatal("inventory resent after a successful post")
	}
	a.resendStorageInventory()
	if fs.resends != 1 {
		t.Fatal("resend not forwarded")
	}
}

func TestSampleWithoutStorageRoleOmitsFields(t *testing.T) {
	poster := &flakyPoster{}
	a := NewFromDeps(config.Config{Interval: time.Hour}, Deps{Poster: poster})
	a.collectOnce(context.Background())
	if s := poster.samples[0]; s.Storage != nil || s.StorageInventory != nil {
		t.Fatal("storage fields set without the role")
	}
	a.resendStorageInventory() // no-op, must not panic
}

// resendStorage is a storage role whose inventory is delivered once and then
// only again after ResendInventory.
type resendStorage struct {
	sent    atomic.Bool
	resends atomic.Int32
}

func (r *resendStorage) Caps() *sample.StorageCaps { return &sample.StorageCaps{} }
func (r *resendStorage) PendingInventory() (*[]sample.StoragePackageInventory, func()) {
	if r.sent.Load() {
		return nil, func() {}
	}
	l := []sample.StoragePackageInventory{{PackageID: "p"}}
	return &l, func() { r.sent.Store(true) }
}
func (r *resendStorage) ResendInventory() { r.resends.Add(1); r.sent.Store(false) }

// TestStorageInventoryResentOnReconnectAndPeriodically: Run resends the
// unchanged storage inventory on a transport reconnect (nil runtime wake) and
// on the system-report cadence.
func TestStorageInventoryResentOnReconnectAndPeriodically(t *testing.T) {
	for _, tc := range []struct {
		name   string
		report time.Duration
		wake   bool
	}{
		{"reconnect", time.Hour, true},
		{"periodic", 30 * time.Millisecond, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			poster := &runtimeWakePoster{wake: make(chan json.RawMessage, 1)}
			rs := &resendStorage{}
			cfg := config.Config{Interval: 5 * time.Millisecond, SystemReportInterval: tc.report}
			a := NewFromDeps(cfg, Deps{Poster: poster, Storage: rs})
			withInventory := func() int {
				poster.mu.Lock()
				defer poster.mu.Unlock()
				n := 0
				for _, s := range poster.samples {
					if s.StorageInventory != nil {
						n++
					}
				}
				return n
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = a.Run(ctx)
			}()
			defer func() { cancel(); <-done }()

			waitUntil(t, 2*time.Second, func() bool { return withInventory() == 1 })
			if tc.wake {
				time.Sleep(50 * time.Millisecond)
				if n := withInventory(); n != 1 {
					t.Fatalf("inventory attached %d times without a reconnect, want 1", n)
				}
				poster.wake <- nil
			}
			waitUntil(t, 2*time.Second, func() bool { return withInventory() >= 2 })
			if rs.resends.Load() == 0 {
				t.Fatal("ResendInventory never called")
			}
		})
	}
}

type fakeInstall struct{}

func (fakeInstall) Caps() *sample.InstallCaps {
	return &sample.InstallCaps{ModelsDir: true, MaxConcurrentTransfers: 3}
}

func (fakeInstall) PendingInstalledPackages() (*[]sample.InstalledPackage, func()) {
	return nil, func() {}
}
func (fakeInstall) ResendInstalledPackages() {}

func TestSampleCarriesInstallCapsFromTheInstaller(t *testing.T) {
	cfg := config.Config{Interval: time.Hour, InstallModelsDir: "/srv/models"}
	poster := &flakyPoster{}
	a := NewFromDeps(cfg, Deps{Poster: poster, Install: fakeInstall{}})
	a.collectOnce(context.Background())
	if s := poster.samples[0]; s.Install == nil || !s.Install.ModelsDir || s.Install.MaxConcurrentTransfers != 3 {
		t.Fatalf("install caps = %+v", s.Install)
	}
	// Configured but the installer did not start: no copies are offered.
	poster = &flakyPoster{}
	a = NewFromDeps(cfg, Deps{Poster: poster})
	a.collectOnce(context.Background())
	if poster.samples[0].Install != nil {
		t.Fatal("install caps without a running installer")
	}
}

type fakeMirror struct {
	caps   *sample.MirrorCaps
	client *sample.MirrorClientCaps
}

func (f *fakeMirror) MirrorCaps() *sample.MirrorCaps             { return f.caps }
func (f *fakeMirror) MirrorClientCaps() *sample.MirrorClientCaps { return f.client }

// TestSampleCarriesMirrorCaps pins the mirror blocks of a sample: each comes
// from the hook only while its role is configured, and a nil hook or nil caps
// leave them absent.
func TestSampleCarriesMirrorCaps(t *testing.T) {
	both := config.Config{Interval: time.Hour, StorageModelsDir: "/srv/m", MirrorDir: "/srv/mirror", MirrorClient: true}
	full := &fakeMirror{caps: &sample.MirrorCaps{MaxBytes: 7}, client: &sample.MirrorClientCaps{Port: 7480}}
	for name, tc := range map[string]struct {
		cfg              config.Config
		hook             mirrorHook
		wantServe, wantC bool
	}{
		"both configured":    {both, full, true, true},
		"no hook":            {both, nil, false, false},
		"nil caps":           {both, &fakeMirror{}, false, false},
		"serve only":         {config.Config{Interval: time.Hour, StorageModelsDir: "/srv/m", MirrorDir: "/srv/mirror"}, full, true, false},
		"client only":        {config.Config{Interval: time.Hour, MirrorClient: true}, full, false, true},
		"neither configured": {config.Config{Interval: time.Hour}, full, false, false},
	} {
		poster := &flakyPoster{}
		a := NewFromDeps(tc.cfg, Deps{Poster: poster, Mirror: tc.hook})
		a.collectOnce(context.Background())
		s := poster.samples[0]
		if got := s.Mirror != nil && s.Mirror.MaxBytes == 7; got != tc.wantServe || (!tc.wantServe && s.Mirror != nil) {
			t.Errorf("%s: Mirror = %+v, want present %v", name, s.Mirror, tc.wantServe)
		}
		if got := s.MirrorClient != nil && s.MirrorClient.Port == 7480; got != tc.wantC || (!tc.wantC && s.MirrorClient != nil) {
			t.Errorf("%s: MirrorClient = %+v, want present %v", name, s.MirrorClient, tc.wantC)
		}
	}
}
