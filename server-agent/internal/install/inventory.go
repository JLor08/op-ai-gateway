// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"crypto/sha256"
	"encoding/json"
	"log/slog"
	"op-ai-server-agent/internal/sample"
	"sync"
)

// installedInventory is the installed-package inventory as a telemetry delta,
// with the binaries inventory's contract: a sample carries the list (possibly
// empty) when it changed since the last delivery or a resend was asked for,
// and nothing (nil, "unchanged") otherwise. It is rebuilt from the ledger's
// committed records when the ledger signals a change; pending records are
// never listed. Its lock is a leaf (it calls only the ledger, whose lock is a
// leaf too).
type installedInventory struct {
	led PackageLedger   // nil: no ledger, nothing is ever reported
	sub <-chan struct{} // the ledger's change subscription
	mu  sync.Mutex      // guards everything below
	cur []sample.InstalledPackage
	// dirty: cur must be rebuilt before the next delivery decision.
	dirty    bool
	hash     [32]byte
	sentOnce bool
	sentHash [32]byte
}

func (v *installedInventory) init(l PackageLedger) {
	v.led, v.sub, v.dirty = l, l.Subscribe(), true
}

// installedPackages maps committed records to their wire form: Files is the
// number of installed files, Bytes their summed size, Path the absolute final
// directory, Digest the record's package digest.
func installedPackages(recs []Record) []sample.InstalledPackage {
	out := make([]sample.InstalledPackage, 0, len(recs))
	for _, r := range recs {
		var n int64
		for _, f := range r.Files {
			n += f.Size
		}
		out = append(out, sample.InstalledPackage{
			JobID: r.JobID, PackageID: r.PackageID, Kind: r.Kind, Category: r.Category,
			Name: r.Name, Version: r.Version, Digest: r.Digest, Path: r.Path,
			Files: len(r.Files), Bytes: n, InstalledAt: r.InstalledAt,
		})
	}
	return out
}

// PendingInstalledPackages returns the installed-package inventory to attach
// to the next sample, or nil when there is nothing new to say (no ledger, or
// the list equals the one last delivered). The returned func records the
// delivery; call it once the sample was accepted, so a failed push resends.
func (in *Installer) PendingInstalledPackages() (*[]sample.InstalledPackage, func()) {
	v := &in.inv
	noop := func() { /* nothing attached: nothing to mark delivered */ }
	if v.led == nil {
		return nil, noop
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	select {
	case <-v.sub:
		v.dirty = true
	default:
	}
	if v.dirty {
		v.dirty = false
		v.cur = installedPackages(v.led.Records())
		raw, _ := json.Marshal(v.cur)
		v.hash = sha256.Sum256(raw)
	}
	if v.sentOnce && v.sentHash == v.hash {
		return nil, noop
	}
	list, h := append([]sample.InstalledPackage{}, v.cur...), v.hash
	return &list, func() {
		v.mu.Lock()
		v.sentOnce, v.sentHash = true, h
		v.mu.Unlock()
		slog.Debug("installed packages reported", "packages", len(list))
	}
}

// ResendInstalledPackages makes the next sample carry the inventory again,
// though it did not change since it was last delivered (after a reconnect and
// on the system-report cadence, like the binaries inventory).
func (in *Installer) ResendInstalledPackages() {
	in.inv.mu.Lock()
	in.inv.sentOnce = false
	in.inv.mu.Unlock()
}
