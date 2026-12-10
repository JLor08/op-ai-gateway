// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package forward

import (
	"net"
	"net/netip"
)

// dockerBridge is the Docker default bridge interface containers reach the
// host on.
const dockerBridge = "docker0"

// DockerBridgeAddr is docker0's first IPv4 address; ok is false while the
// interface does not exist or has none (Docker not installed or stopped).
func DockerBridgeAddr() (netip.Addr, bool) {
	ifi, err := net.InterfaceByName(dockerBridge)
	if err != nil {
		return netip.Addr{}, false
	}
	addrs, err := ifi.Addrs()
	if err != nil {
		return netip.Addr{}, false
	}
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		if ip4 := ipn.IP.To4(); ip4 != nil {
			addr, ok := netip.AddrFromSlice(ip4)
			return addr, ok
		}
	}
	return netip.Addr{}, false
}
