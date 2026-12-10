// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package forward

import (
	"net"
	"net/netip"
	"slices"
	"testing"
)

// TestInterfacePrefixesKeepTheNetwork reads the loopback interface the way
// DockerBridge and LocalBridgePrefixes read docker0 and br-*: the address
// with its network, IPv4 unmapped.
func TestInterfacePrefixesKeepTheNetwork(t *testing.T) {
	lo, err := net.InterfaceByName("lo")
	if err != nil {
		t.Skip("no lo interface:", err)
	}
	got := interfacePrefixes(lo)
	if !slices.Contains(got, netip.MustParsePrefix("127.0.0.1/8")) {
		t.Fatalf("lo prefixes = %v, want 127.0.0.1/8 among them", got)
	}
	for _, p := range LocalBridgePrefixes() {
		if !p.IsValid() {
			t.Errorf("invalid bridge prefix %v", p)
		}
	}
}
