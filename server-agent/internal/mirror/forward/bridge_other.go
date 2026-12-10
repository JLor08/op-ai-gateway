// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build !linux

package forward

import "net/netip"

// DockerBridge reports no Docker bridge: container access is a Linux
// (docker0) feature.
func DockerBridge() (netip.Prefix, bool) { return netip.Prefix{}, false }

// LocalBridgePrefixes reports no bridge networks.
func LocalBridgePrefixes() []netip.Prefix { return nil }
