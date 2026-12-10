// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package forward

import (
	"net"
	"net/netip"
	"strings"
)

// dockerBridge is the Docker default bridge interface containers reach the
// host on; user-defined (compose) networks are br-<id> interfaces.
// maxBridgePrefixes bounds the list a bridge peer is checked against.
const (
	dockerBridge      = "docker0"
	userBridgePrefix  = "br-"
	maxBridgePrefixes = 64
)

// DockerBridge is docker0's first IPv4 address with its network (the
// forwarder binds the address); ok is false while the interface does not
// exist or has none (Docker not installed or stopped).
func DockerBridge() (netip.Prefix, bool) {
	ifi, err := net.InterfaceByName(dockerBridge)
	if err != nil {
		return netip.Prefix{}, false
	}
	for _, p := range interfacePrefixes(ifi) {
		if p.Addr().Is4() {
			return p, true
		}
	}
	return netip.Prefix{}, false
}

// LocalBridgePrefixes are the IPv4 networks of docker0 and of every br-*
// interface (Docker's user-defined networks, compose's among them): the
// peers the forwarder's bridge listener accepts. The listener binds
// docker0's IPv4 address, so IPv6 (link-local) networks are left out.
// Errors yield none.
func LocalBridgePrefixes() []netip.Prefix {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil
	}
	named := make([]namedPrefixes, 0, len(ifs))
	for i := range ifs {
		if isBridgeInterface(ifs[i].Name) {
			named = append(named, namedPrefixes{name: ifs[i].Name, prefixes: interfacePrefixes(&ifs[i])})
		}
	}
	return bridgePrefixes(named)
}

// namedPrefixes is one interface's name and networks.
type namedPrefixes struct {
	name     string
	prefixes []netip.Prefix
}

func isBridgeInterface(name string) bool {
	return name == dockerBridge || strings.HasPrefix(name, userBridgePrefix)
}

// bridgePrefixes are the IPv4 networks of the bridge interfaces among ifs,
// at most maxBridgePrefixes.
func bridgePrefixes(ifs []namedPrefixes) []netip.Prefix {
	var out []netip.Prefix
	for _, ifi := range ifs {
		if !isBridgeInterface(ifi.name) {
			continue
		}
		for _, p := range ifi.prefixes {
			if !p.Addr().Is4() {
				continue
			}
			out = append(out, p)
			if len(out) >= maxBridgePrefixes {
				return out
			}
		}
	}
	return out
}

// interfacePrefixes are ifi's addresses with their networks.
func interfacePrefixes(ifi *net.Interface) []netip.Prefix {
	addrs, err := ifi.Addrs()
	if err != nil {
		return nil
	}
	var out []netip.Prefix
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		addr, ok := netip.AddrFromSlice(ipn.IP)
		if !ok {
			continue
		}
		ones, bits := ipn.Mask.Size()
		if addr.Is4In6() && bits == 128 {
			ones -= 96
		}
		addr = addr.Unmap()
		if bits == 0 || ones < 0 || ones > addr.BitLen() {
			continue
		}
		out = append(out, netip.PrefixFrom(addr, ones))
	}
	return out
}
