// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package agent

import (
	"context"
	"op-ai-server-agent/internal/config"
	"op-ai-server-agent/internal/sample"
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
