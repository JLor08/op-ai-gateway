// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"cmp"
	"context"
	"errors"
	"net/url"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Mirror read keys (issue and rotation) and the one-time setup commands an
// AI server's admin runs (service_mirror.go holds sources and profiles,
// service_mirror_storage.go settings and assignments).

const (
	// mirrorKeyBytes is the random length of a read key (64 hex chars).
	mirrorKeyBytes = 32
	// The forwarder's port range (mirror_client_port).
	minMirrorClientPort = 1024
	maxMirrorClientPort = 65535
)

var mirrorShellSafeRE = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// newMirrorKey returns a fresh read key, sealed. A disk store without a
// cipher is ErrMirrorSecretKeyRequired.
func (s *Service) newMirrorKey() (string, error) {
	plain, err := compactRandomHexWithError(mirrorKeyBytes)
	if err != nil {
		return "", err
	}
	sealed, err := s.sealSecret(plain)
	if errors.Is(err, ErrSMTPKeyRequired) {
		return "", ErrMirrorSecretKeyRequired
	}
	return sealed, err
}

// RotateServerMirrorKey replaces every mirror key the server holds, its ai
// read key and its storage peer key alike (system scope only). A server
// holding none is ErrMirrorNotFound.
func (s *Service) RotateServerMirrorKey(ctx context.Context, p auth.Token, serverID string) error {
	if !isSystem(p) {
		return ErrPrincipalForbidden
	}
	return s.mirrorWrite(ctx, func(st mirrorState) ([]string, error) {
		srv, err := s.mirrorServer(ctx, serverID)
		if err != nil {
			return nil, err
		}
		rotated, err := s.rotatedMirrorIdentities(st, srv.ID)
		if err != nil {
			return nil, err
		}
		if len(rotated) == 0 {
			return nil, ErrMirrorNotFound
		}
		return s.putRotatedMirrorIdentities(ctx, srv.ID, rotated)
	})
}

// putRotatedMirrorIdentities stores the rotated identities and returns the
// server to publish. A failure after the first store is a partial write.
func (s *Service) putRotatedMirrorIdentities(ctx context.Context, serverID string, rotated []routing.MirrorIdentity) ([]string, error) {
	for i, id := range rotated {
		if err := s.routes.PutMirrorIdentity(ctx, id); err != nil {
			err = mirrorStoreErr(err)
			if i > 0 {
				// An earlier key is already rotated.
				return []string{serverID}, partialMirrorWrite(err)
			}
			return nil, err
		}
	}
	return []string{serverID}, nil
}

// rotatedMirrorIdentities returns the identities of server serverID, each
// with a fresh sealed key.
func (s *Service) rotatedMirrorIdentities(st mirrorState, serverID string) ([]routing.MirrorIdentity, error) {
	var rotated []routing.MirrorIdentity
	now := s.clock().UTC()
	for _, id := range st.identities {
		if id.ServerID != serverID {
			continue
		}
		sealed, err := s.newMirrorKey()
		if err != nil {
			return nil, err
		}
		id.KeySealed, id.KeyCreatedAt, id.UpdatedAt = sealed, now, now
		rotated = append(rotated, id)
	}
	return rotated, nil
}

// Optional mirror-setup flags a target's binary reports (MirrorSetupStatus
// Flags): --hf, --no-pypi for a profile without a pypi source (a binary
// without it applies its --pypi default), and --apt, --oci and --docker.
const (
	mirrorSetupFlagHF     = "hf"
	mirrorSetupFlagNoPypi = "no-pypi"
	mirrorSetupFlagApt    = "apt"
	mirrorSetupFlagOCI    = "oci"
	mirrorSetupFlagDocker = "docker"
	// maxMirrorSetupListSources is mirror-setup's limit on the sources of
	// --apt and of --oci (a profile write refuses more,
	// mirrorProfileRules).
	maxMirrorSetupListSources = 16
)

// mirrorSetupCommands builds the one-time system setup command of each
// target the client reports a setup binary for: native or wsl:<distro>, in
// the agent's order; a target without a binary, or whose binary is not an
// absolute path (a leading dash would read as a sudo option), is skipped.
// The binary is single-quoted against every shell metacharacter
// (shellQuote). The flags come from the profile (in, newMirrorSetupInput;
// the oci ports by mirrorOCIPorts, which needs an agent declaring
// mirror_oci_ports: ociPorts) and what the target's binary supports
// (mirrorSetupProfile.args); a target that cannot express the profile, a
// client that never reported, or a port outside the forwarder's range
// yields none.
func mirrorSetupCommands(in mirrorSetupInput, client *MirrorClientCaps, containers, ociPorts bool) []MirrorSetupCommandDTO {
	out := []MirrorSetupCommandDTO{}
	if client == nil || client.Port < minMirrorClientPort || client.Port > maxMirrorClientPort {
		return out
	}
	p := newMirrorSetupProfile(in, client, containers, ociPorts)
	seen := map[string]bool{}
	for _, set := range client.Setup {
		native := set.Target == routing.StorageInstallTargetNative
		wsl := strings.HasPrefix(set.Target, "wsl:") && len(set.Target) > len("wsl:")
		if !strings.HasPrefix(set.Binary, "/") || (!native && !wsl) || seen[set.Target] {
			continue
		}
		seen[set.Target] = true
		if args, ok := p.args(set.Flags); ok {
			out = append(out, MirrorSetupCommandDTO{
				Target: set.Target, Command: "sudo " + shellQuote(set.Binary) + " " + args.text,
				AptToggles: args.apt, DockerRestart: args.docker,
			})
		}
	}
	return out
}

// mirrorSetupProfile is what a setup command expresses of a profile.
type mirrorSetupProfile struct {
	port       int
	pypi       string   // the primary pypi source, "" for none
	extras     []string // the other pypi sources, in profile order
	hf         string   // the primary huggingface source, "" for none
	apt        []mirrorSetupApt
	oci        []mirrorSetupOCIPort // the usable oci ports, profile order
	docker     string               // the Docker Hub source of oci, "" for none
	containers bool
}

// mirrorSetupInput is what the setup commands and the oci routes read of a
// profile, collected once per server (newMirrorSetupInput).
type mirrorSetupInput struct {
	pypi   string
	extras []string
	hf     string
	apt    []mirrorSetupApt
	oci    []mirrorSetupOCI
}

// newMirrorSetupInput collects prof's pypi and huggingface sources
// (mirrorPrimarySources) and its apt and oci sources (mirrorSetupSources)
// from the decoded configs the client document is built from.
func newMirrorSetupInput(prof routing.MirrorProfile, sources map[string]routing.MirrorSource, configs map[string]map[string]string) mirrorSetupInput {
	in := mirrorSetupInput{}
	in.pypi, in.extras, in.hf = mirrorPrimarySources(prof, sources)
	in.apt, in.oci = mirrorSetupSources(prof, sources, configs)
	return in
}

// newMirrorSetupProfile collects what the setup commands of client express
// of in: at most maxMirrorSetupListSources apt sources and oci ports
// (mirror-setup refuses more), and the first oci source with a usable port
// that is Docker Hub's (the agent's choice for --docker).
func newMirrorSetupProfile(in mirrorSetupInput, client *MirrorClientCaps, containers, ociPorts bool) mirrorSetupProfile {
	p := mirrorSetupProfile{port: client.Port, containers: containers, pypi: in.pypi, extras: in.extras, hf: in.hf}
	p.apt = in.apt[:min(len(in.apt), maxMirrorSetupListSources)]
	for i, port := range mirrorOCIPorts(in.oci, client, ociPorts) {
		if port == 0 || len(p.oci) == maxMirrorSetupListSources {
			continue
		}
		p.oci = append(p.oci, mirrorSetupOCIPort{name: in.oci[i].name, port: port})
		if in.oci[i].dockerHub && p.docker == "" {
			p.docker = in.oci[i].name
		}
	}
	return p
}

// mirrorSetupArgs are the mirror-setup arguments of one target, with
// whether they carry --apt and --docker.
type mirrorSetupArgs struct {
	text        string
	apt, docker bool
}

// args are the mirror-setup arguments for a binary supporting flags, in
// this order: --port; the system tools (systemToolsArgs); --apt (aptArgs);
// --oci and --docker (ociArgs); --containers. ok is false when none of the
// system tools, apt and oci parts can be set up.
func (p mirrorSetupProfile) args(flags []string) (mirrorSetupArgs, bool) {
	tools := p.systemToolsArgs(flags)
	apt := p.aptArgs(flags)
	oci, docker := p.ociArgs(flags)
	if tools == "" && apt == "" && oci == "" {
		return mirrorSetupArgs{}, false
	}
	text := "mirror-setup --port " + strconv.Itoa(p.port) + tools + apt + oci + docker
	if p.containers {
		text += " --containers"
	}
	return mirrorSetupArgs{text: text, apt: apt != "", docker: docker != ""}, true
}

// systemToolsArgs is the system-tools part: --system-tools with --pypi and
// the extras when the profile has pypi, else --no-pypi (none when the binary
// lacks it); --hf when the profile has a huggingface source and the binary
// supports it. "" when the profile has neither pypi nor a huggingface source
// the binary can set up.
func (p mirrorSetupProfile) systemToolsArgs(flags []string) string {
	hf := p.hf != "" && slices.Contains(flags, mirrorSetupFlagHF)
	if p.pypi == "" && !hf {
		return ""
	}
	args := " --system-tools"
	switch {
	case p.pypi != "":
		args += " --pypi " + p.pypi
		if len(p.extras) > 0 {
			args += " --pypi-extra " + strings.Join(p.extras, ",")
		}
	case slices.Contains(flags, mirrorSetupFlagNoPypi):
		args += " --no-pypi"
	default:
		// The binary would apply its --pypi default.
		return ""
	}
	if hf {
		args += " --hf " + p.hf
	}
	return args
}

// aptArgs is the apt part, --apt NAME=URL,... in profile order with the
// whole value quoted (shellQuote), for a binary supporting the apt flag; ""
// without apt sources.
func (p mirrorSetupProfile) aptArgs(flags []string) string {
	if len(p.apt) == 0 || !slices.Contains(flags, mirrorSetupFlagApt) {
		return ""
	}
	pairs := make([]string, 0, len(p.apt))
	for _, a := range p.apt {
		pairs = append(pairs, a.name+"="+a.url)
	}
	return " --apt " + shellQuote(strings.Join(pairs, ","))
}

// ociArgs are the oci part, --oci NAME=PORT,... in profile order (the order
// the agent's setup status compares), for a binary supporting the oci flag,
// and --docker with the Docker Hub source for one supporting the docker
// flag; "" for each part that does not apply.
func (p mirrorSetupProfile) ociArgs(flags []string) (oci, docker string) {
	if len(p.oci) == 0 || !slices.Contains(flags, mirrorSetupFlagOCI) {
		return "", ""
	}
	pairs := make([]string, 0, len(p.oci))
	for _, o := range p.oci {
		pairs = append(pairs, o.name+"="+strconv.Itoa(o.port))
	}
	// Source names ([a-z0-9-]), digits, '=' and ',' are all shell-safe, so
	// shellQuote never changes this value today; it stays as a defense
	// should the name rule ever widen.
	oci = " --oci " + shellQuote(strings.Join(pairs, ","))
	if p.docker != "" && slices.Contains(flags, mirrorSetupFlagDocker) {
		docker = " --docker " + p.docker
	}
	return oci, docker
}

// mirrorSetupApt is one apt source of a setup command: its name and the
// upstream base URL the host's apt entries name (the client route's
// base_url, which the agent's setup status compares as is).
type mirrorSetupApt struct {
	name, url string
}

// mirrorSetupOCI is one oci source with a port offset: its name and offset,
// the upstream registry (the base_url host) and whether it is Docker Hub's
// (library_prefix "true").
type mirrorSetupOCI struct {
	name      string
	offset    int
	registry  string
	dockerHub bool
}

// mirrorSetupOCIPort is one --oci NAME=PORT.
type mirrorSetupOCIPort struct {
	name string
	port int
}

// mirrorSetupSources are prof's apt and oci sources as the client document
// routes them to the agent (newMirrorClientRoute with the same decoded
// configs, by source id; a source whose stored config cannot be read is
// missing from configs, like in the document), each in profile order:
//   - an apt source with the base_url its route carries, when mirror-setup
//     accepts it (non-empty, no comma: --apt splits on it). An apt source
//     with an unreadable config routes without base_url; the agent then
//     wants an empty URL, which no command can express, so it is left out;
//   - an oci source whose route carries a port offset, Docker Hub's when its
//     route carries library_prefix "true" (an unreadable config carries
//     none, so it is kept as a non-Docker Hub source, with registry "").
func mirrorSetupSources(prof routing.MirrorProfile, sources map[string]routing.MirrorSource, configs map[string]map[string]string) (apt []mirrorSetupApt, oci []mirrorSetupOCI) {
	for _, ps := range prof.Sources {
		src, ok := sources[ps.SourceID]
		if !ok || (src.Type != mirrorAptType && src.Type != mirrorOCIType) {
			continue
		}
		cfg := configs[src.ID]
		route := newMirrorClientRoute(src, ps, cfg, true)
		switch {
		case src.Type == mirrorAptType:
			if u := route.Config[mirrorBaseURLField]; u != "" && !strings.Contains(u, ",") {
				apt = append(apt, mirrorSetupApt{name: src.Name, url: u})
			}
		case route.PortOffset != nil:
			oci = append(oci, mirrorSetupOCI{
				name: src.Name, offset: *route.PortOffset, registry: mirrorURLHost(cfg[mirrorBaseURLField]),
				dockerHub: route.Config[mirrorOCILibraryPrefixField] == "true",
			})
		}
	}
	return apt, oci
}

// mirrorURLHost is the host (with its port, if any) of a URL, "" when it
// has none.
func mirrorURLHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Host
}

// mirrorOCIPorts are the forwarder ports of oci on client's server, by the
// agent's static rule (forward.ociWanted): the base port plus the offset,
// usable when within the forwarder's port range, not the client port and
// not an earlier source's; 0 for an unusable one. All are 0 without an
// agent declaring mirror_oci_ports (ociPorts: it binds none) or without a
// base port in range.
func mirrorOCIPorts(oci []mirrorSetupOCI, client *MirrorClientCaps, ociPorts bool) []int {
	out := make([]int, len(oci))
	if !ociPorts || client == nil || client.OCIBasePort < minMirrorClientPort || client.OCIBasePort > maxMirrorClientPort {
		return out
	}
	taken := map[int]bool{}
	for i, o := range oci {
		if o.offset > maxMirrorClientPort {
			continue
		}
		port := client.OCIBasePort + o.offset
		if port > maxMirrorClientPort || port == client.Port || taken[port] {
			continue
		}
		taken[port] = true
		out[i] = port
	}
	return out
}

// mirrorOCIRoutes are the oci sources with a port offset (in.oci, profile
// order), with their port on client's server (mirrorOCIPorts, 0 when
// unusable), registry and Docker Hub flag; empty without.
func mirrorOCIRoutes(in mirrorSetupInput, client *MirrorClientCaps, ociPorts bool) []MirrorOCIRouteDTO {
	oci := in.oci
	ports := mirrorOCIPorts(oci, client, ociPorts)
	out := make([]MirrorOCIRouteDTO, 0, len(oci))
	for i, o := range oci {
		out = append(out, MirrorOCIRouteDTO{Source: o.name, Port: ports[i], Registry: o.registry, DockerHub: o.dockerHub})
	}
	return out
}

// mirrorPrimarySources are the names of prof's sources a setup command
// points at: its pypi primary ("" for none) with the other pypi sources in
// profile order, and its huggingface primary, else its first huggingface
// source ("" for none; the forwarder's choice, so a recorded setup and the
// routes agree).
func mirrorPrimarySources(prof routing.MirrorProfile, sources map[string]routing.MirrorSource) (pypi string, extras []string, hf string) {
	var firstHF string
	for _, ps := range prof.Sources {
		src, ok := sources[ps.SourceID]
		switch {
		case !ok:
		case src.Type == mirrorPrefillUVType && ps.Primary:
			pypi = src.Name
		case src.Type == mirrorPrefillUVType:
			extras = append(extras, src.Name)
		case src.Type == mirrorHFType && ps.Primary:
			hf = src.Name
		case src.Type == mirrorHFType && firstHF == "":
			firstHF = src.Name
		}
	}
	return pypi, extras, cmp.Or(hf, firstHF)
}

// shellQuote quotes s for a POSIX shell unless it is plainly safe: in single
// quotes, which nothing but a quote ends, with each embedded quote closed,
// escaped and reopened:
//
//	'\''
func shellQuote(s string) string {
	if mirrorShellSafeRE.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
