// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build !linux

package forward

import "net/netip"

// DockerBridgeAddr reports no Docker bridge: container access is a Linux
// (docker0) feature.
func DockerBridgeAddr() (netip.Addr, bool) { return netip.Addr{}, false }
