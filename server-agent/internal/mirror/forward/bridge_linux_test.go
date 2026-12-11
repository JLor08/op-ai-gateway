// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package forward

import (
	"net"
	"net/http"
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

// TestBridgeListenerForOCIPort: with container access an OCI source's port
// also listens on the bridge address (127.0.0.2 stands in for docker0 on
// Linux) and refuses a peer outside the bridge networks.
func TestBridgeListenerForOCIPort(t *testing.T) {
	st := newStorage(t, ok("{}"))
	for name, tc := range map[string]struct {
		bridge  string
		allowed bool
	}{
		"peer inside the bridge network":  {"127.0.0.2/8", true},
		"peer outside the bridge network": {"127.0.0.2/32", false},
	} {
		t.Run(name, func(t *testing.T) {
			base := freePortPair(t) // ociSection uses offsets 0 and 1
			bridge := netip.MustParsePrefix(tc.bridge)
			c := newTestClient(t, Options{
				Port: freePort(t), OCIBasePort: base,
				Bridge: func() (netip.Prefix, bool) { return bridge, true },
			})
			sec := ociSection(st.endpoint(t, "s1"))
			sec.Sources = sec.Sources[:1]
			sec.ContainerAccess = true
			c.Apply(docWith(sec))
			startClient(t, c)
			if !reachable("127.0.0.1:" + strconv.Itoa(base)) {
				t.Fatal("loopback OCI port not listening")
			}
			url := "http://" + net.JoinHostPort("127.0.0.2", strconv.Itoa(base)) + "/v2/"
			resp, err := http.Get(url)
			if tc.allowed {
				if err != nil {
					t.Fatalf("via the bridge: %v", err)
				}
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("via the bridge: status %d", resp.StatusCode)
				}
				return
			}
			if err == nil {
				_ = resp.Body.Close()
				t.Fatal("a peer outside the bridge networks was served")
			}
		})
	}
}

// TestOCIBridgeBindFailureShowsOnTheRow: with container access, an OCI port
// that binds on loopback but not on the bridge address marks the source down
// with mirror.port_unavailable (containers could not reach it); once the
// bridge port is free a bind tick brings the row back.
func TestOCIBridgeBindFailureShowsOnTheRow(t *testing.T) {
	st := newStorage(t, ok("{}"))
	base := freePortPair(t)
	blocker, err := net.Listen("tcp", net.JoinHostPort("127.0.0.2", strconv.Itoa(base)))
	if err != nil {
		t.Skip("127.0.0.2 not bindable:", err)
	}
	t.Cleanup(func() { _ = blocker.Close() })
	bridge := netip.MustParsePrefix("127.0.0.2/8")
	c := newTestClient(t, Options{
		Port: freePort(t), OCIBasePort: base,
		Bridge: func() (netip.Prefix, bool) { return bridge, true },
	})
	sec := ociSection(st.endpoint(t, "s1"))
	sec.Sources = sec.Sources[:1]
	sec.ContainerAccess = true
	c.Apply(docWith(sec))
	startClient(t, c)
	if !reachable("127.0.0.1:" + strconv.Itoa(base)) {
		t.Fatal("loopback OCI port not listening")
	}
	if row := ociRow(c.Caps(), "dockerhub"); row.State != stateDown || row.Code != codePortUnavailable || row.Port != 0 {
		t.Fatalf("bridge bind failed: row = %+v", row)
	}
	_ = blocker.Close()
	c.retryBinds()
	if row := ociRow(c.Caps(), "dockerhub"); row.State != stateOK || row.Code != "" || row.Port != base {
		t.Fatalf("recovered row = %+v", row)
	}
}
