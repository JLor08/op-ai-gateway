// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package forward

import (
	"net"
	"net/netip"
	"slices"
	"strconv"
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
		if !p.IsValid() || !p.Addr().Is4() {
			t.Errorf("bridge prefix %v is not a valid IPv4 network", p)
		}
	}
}

func TestBridgePrefixesIPv4OnlyAndCapped(t *testing.T) {
	v4 := netip.MustParsePrefix("172.17.0.1/16")
	v6 := netip.MustParsePrefix("fe80::42:1/64")
	compose := netip.MustParsePrefix("172.18.0.1/16")
	got := bridgePrefixes([]namedPrefixes{
		{name: "docker0", prefixes: []netip.Prefix{v6, v4}},
		{name: "eth0", prefixes: []netip.Prefix{netip.MustParsePrefix("198.51.100.2/24")}},
		{name: "br-0123abcd", prefixes: []netip.Prefix{compose, netip.MustParsePrefix("fe80::1/64")}},
	})
	if want := []netip.Prefix{v4, compose}; !slices.Equal(got, want) {
		t.Fatalf("bridgePrefixes = %v, want %v", got, want)
	}
	// The cap counts IPv4 networks only: link-local IPv6 ones never crowd
	// a bridge network out.
	var many []namedPrefixes
	for i := range maxBridgePrefixes + 10 {
		many = append(many, namedPrefixes{name: "br-" + strconv.Itoa(i), prefixes: []netip.Prefix{
			netip.MustParsePrefix("fe80::" + strconv.FormatInt(int64(i+1), 16) + "/64"),
			netip.PrefixFrom(netip.AddrFrom4([4]byte{172, 20, byte(i), 1}), 24),
		}})
	}
	got = bridgePrefixes(many)
	if len(got) != maxBridgePrefixes || !got[len(got)-1].Addr().Is4() {
		t.Fatalf("bridgePrefixes kept %d networks, want %d IPv4 ones", len(got), maxBridgePrefixes)
	}
}
