// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirrorsetup

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"op-ai-server-agent/internal/mirror/clientcfg"
	"os"
	"slices"
	"strconv"
	"strings"
)

const (
	// daemonJSONPath is the Docker daemon's config file.
	daemonJSONPath = "/etc/docker/daemon.json"
	dockerDir      = "/etc/docker"
	// snapDockerPath is where the Docker snap package is mounted; that
	// Docker reads /var/snap/docker/current/config/daemon.json instead.
	snapDockerPath = "/snap/docker"
	// The daemon.json keys mirror-setup adds entries to.
	keyMirrors  = "registry-mirrors"
	keyInsecure = "insecure-registries"
	// daemonJSONMode is the mode of a daemon.json mirror-setup creates; an
	// existing one keeps its own.
	daemonJSONMode = 0o644
	// maxDaemonJSONBytes bounds the daemon.json read; a larger file is
	// left alone.
	maxDaemonJSONBytes = 1 << 20
	// maxOCISources bounds the --oci sources of one run.
	maxOCISources = 16

	msgDockerRestart        = msgPrefix + "docker: restart the Docker daemon to use the mirror (for example systemctl restart docker)"
	msgDockerRestartRemoved = msgPrefix + "docker: restart the Docker daemon to stop using the mirror (for example systemctl restart docker)"
	msgDaemonNotPlain       = msgPrefix + daemonJSONPath + " is not a plain JSON object file; not changed"

	// loopbackMirror is the start of the registry-mirrors entry --docker
	// adds; the port follows.
	loopbackMirror   = "http://127.0.0.1:"
	writeDaemonWhat  = "write " + daemonJSONPath
	backUpDaemonWhat = "back up " + daemonJSONPath
)

// dockerKeys are the keys mirror-setup adds entries to, the only ones a
// state's created_keys may name.
var dockerKeys = []string{keyMirrors, keyInsecure}

// ociPort is one --oci NAME=PORT: the profile's oci source and its
// forwarder port.
type ociPort struct {
	Name string `json:"name"`
	Port int    `json:"port"`
}

// dockerState is the daemon.json record of the state: the backup made
// before the change ("" when mirror-setup created the file, Created), the
// strings it added to each key and the keys it created.
type dockerState struct {
	Backup        string   `json:"backup,omitempty"`
	Created       bool     `json:"created,omitempty"`
	AddedMirrors  []string `json:"added_mirrors,omitempty"`
	AddedInsecure []string `json:"added_insecure,omitempty"`
	CreatedKeys   []string `json:"created_keys,omitempty"`
}

// validateOCI fills f.oci from the raw --oci values and checks --docker:
// it needs --oci and names one of its sources.
func (f *flags) validateOCI(raw listValues) error {
	if len(raw) > 0 {
		var err error
		if f.oci, err = parseOCIPorts(raw, f.port); err != nil {
			return err
		}
	}
	switch {
	case f.docker == "":
		return nil
	case len(f.oci) == 0:
		return usageErr("--docker needs --oci")
	case !slices.ContainsFunc(f.oci, func(p ociPort) bool { return p.Name == f.docker }):
		return usageErr("--docker %q is not one of the --oci sources", f.docker)
	}
	return nil
}

// parseOCIPorts parses NAME=PORT[,NAME=PORT] values: at most maxOCISources,
// names valid and unique, ports distinct and different from mainPort.
func parseOCIPorts(raw listValues, mainPort int) ([]ociPort, error) {
	var out []ociPort
	for _, v := range raw {
		for item := range strings.SplitSeq(v, ",") {
			p, err := parseOCIPort(item, mainPort)
			switch {
			case err != nil:
				return nil, err
			case slices.ContainsFunc(out, func(o ociPort) bool { return o.Name == p.Name }):
				return nil, usageErr("--oci names %q twice", p.Name)
			case slices.ContainsFunc(out, func(o ociPort) bool { return o.Port == p.Port }):
				return nil, usageErr("--oci gives port %d twice", p.Port)
			}
			if out = append(out, p); len(out) > maxOCISources {
				return nil, usageErr("--oci takes at most %d sources", maxOCISources)
			}
		}
	}
	return out, nil
}

// parseOCIPort parses one NAME=PORT.
func parseOCIPort(item string, mainPort int) (ociPort, error) {
	name, num, ok := strings.Cut(item, "=")
	port, err := strconv.Atoi(num)
	switch {
	case !ok:
		return ociPort{}, usageErr("--oci takes NAME=PORT")
	case !clientcfg.ValidSourceName(name):
		return ociPort{}, usageErr("--oci %q is not a valid source name", name)
	case err != nil || port < minPort || port > maxPort:
		return ociPort{}, usageErr("--oci %s: the port must be between %d and %d", name, minPort, maxPort)
	case port == mainPort:
		return ociPort{}, usageErr("--oci %s: port %d is the --port", name, port)
	}
	return ociPort{Name: name, Port: port}, nil
}

// dockerEntries are the daemon.json strings the flags ask for: the
// --docker source's loopback mirror for registry-mirrors and, with
// --containers, every --oci port on docker0's address for
// insecure-registries.
func (s *setup) dockerEntries(f flags) (mirrors, insecure []string) {
	for _, p := range f.oci {
		if p.Name == f.docker {
			mirrors = append(mirrors, loopbackMirror+strconv.Itoa(p.Port))
		}
		if f.containers {
			insecure = append(insecure, netip.AddrPortFrom(s.bridge, uint16(p.Port)).String())
		}
	}
	return mirrors, insecure
}

// daemonFile is daemon.json as read: fi nil when there is none.
type daemonFile struct {
	fi  os.FileInfo
	raw []byte
	obj map[string]json.RawMessage
}

// applyDocker adds the entries of dockerEntries to daemon.json: the mirror
// prepended to registry-mirrors, the bridge addresses appended to
// insecure-registries, an entry already there not again. A missing
// /etc/docker is created when Docker runs (dockerDirReady). When Docker is
// not installed or is the snap package, or daemon.json is not a plain JSON
// object file (readDaemon), nothing changes (with a warning), and the state
// records neither the --docker source nor the container access the entries
// were for (dockerNotConfigured), so the setup status reads outdated rather
// than current until a run can configure Docker. Only the strings actually
// added and the keys created are recorded. Errors come back as ExitErrors
// naming what failed (the state, the backup or daemon.json).
func (s *setup) applyDocker(st *state, f flags) error {
	if s.keptDocker != nil {
		s.say("kept the mirror entries in %s", daemonJSONPath)
		return nil
	}
	mirrors, insecure := s.dockerEntries(f)
	if len(mirrors)+len(insecure) == 0 {
		return nil
	}
	if ok, err := s.dockerDirReady(st); err != nil || !ok {
		return err
	}
	df, ok := s.readDaemon()
	if !ok {
		s.say(msgDaemonNotPlain)
		st.dockerNotConfigured()
		return nil
	}
	d := &dockerState{Created: df.fi == nil}
	var created bool
	if d.AddedMirrors, created = addEntries(df.obj, keyMirrors, mirrors, true); created {
		d.CreatedKeys = append(d.CreatedKeys, keyMirrors)
	}
	if d.AddedInsecure, created = addEntries(df.obj, keyInsecure, insecure, false); created {
		d.CreatedKeys = append(d.CreatedKeys, keyInsecure)
	}
	if len(d.AddedMirrors)+len(d.AddedInsecure) == 0 {
		return nil
	}
	content, err := encodeDaemon(df.obj)
	if err != nil {
		return opErr(writeDaemonWhat, err)
	}
	return s.writeDaemon(st, d, df, content)
}

// dockerDirReady reports whether /etc/docker is there for daemon.json,
// creating it (0755, recorded in the state's created_dirs, so restore
// removes it again when empty) when it is missing while docker0 shows that
// Docker is installed: dockerd does not need the directory, and without it
// the setup could never converge. It is not created when Docker is the snap
// package (snapDockerPath), which reads its own daemon.json, so a file here
// would make the setup read current while Docker ignores it; nor without
// docker0 (Docker not installed). Either way, and when /etc/docker is not a
// directory or cannot be looked at (the error is reported as it is), the
// state records no Docker setup (dockerNotConfigured).
func (s *setup) dockerDirReady(st *state) (bool, error) {
	fi, err := os.Stat(s.abs(dockerDir))
	switch {
	case err == nil && fi.IsDir():
		return true, nil
	case err == nil:
		s.say(msgPrefix + dockerDir + " is not a directory; daemon.json not changed")
	case !errors.Is(err, os.ErrNotExist):
		// The cause itself (permission denied, a link loop), without the
		// path below Root the PathError carries.
		var pe *os.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		s.say(msgPrefix+"%s: %v; daemon.json not changed", dockerDir, err)
	case s.exists(snapDockerPath):
		s.say(msgPrefix + "Docker is the snap package, which reads /var/snap/docker/current/config/daemon.json; not changed")
	case !s.o.Interface("docker0"):
		s.say(msgPrefix + "Docker not installed (no /etc/docker); daemon.json not changed")
	default:
		created, err := s.ensureDir(dockerDir, systemDirMode, false)
		st.trackCreated(created)
		if err != nil {
			return false, opErr("create "+dockerDir, err)
		}
		s.say("created %s", dockerDir)
		return true, nil
	}
	st.dockerNotConfigured()
	return false, nil
}

// readDaemon reads daemon.json: an empty object when there is none. ok is
// false when it must be left alone: a link, not a regular file, unreadable,
// larger than maxDaemonJSONBytes, not a JSON object, or a key of
// dockerKeys that is not an array of strings.
func (s *setup) readDaemon() (daemonFile, bool) {
	p := s.abs(daemonJSONPath)
	fi, err := os.Lstat(p)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return daemonFile{obj: map[string]json.RawMessage{}}, true
	case err != nil || !fi.Mode().IsRegular():
		return daemonFile{}, false
	}
	raw, err := readBounded(p, maxDaemonJSONBytes)
	if err != nil {
		return daemonFile{}, false
	}
	obj, ok := parseDaemonObject(raw)
	for _, k := range dockerKeys {
		if v, has := obj[k]; ok && has {
			ok = stringArray(v)
		}
	}
	return daemonFile{fi: fi, raw: raw, obj: obj}, ok
}

// errTooLarge: readBounded's file exceeds its limit.
var errTooLarge = errors.New("too large")

// readBounded reads the file at p, failing with errTooLarge when it exceeds
// limit bytes.
func readBounded(p string, limit int64) ([]byte, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(raw)) > limit {
		err = errTooLarge
	}
	return raw, err
}

// parseDaemonObject parses raw as a JSON object of raw values.
func parseDaemonObject(raw []byte) (map[string]json.RawMessage, bool) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return nil, false
	}
	return obj, true
}

// stringArray reports whether raw is a JSON array of strings.
func stringArray(raw json.RawMessage) bool {
	var a []string
	return json.Unmarshal(raw, &a) == nil && a != nil
}

// addEntries adds the values that obj[key] (an array of strings, or
// absent) does not hold yet -- prepended or appended -- and returns them and
// whether the key was created.
func addEntries(obj map[string]json.RawMessage, key string, values []string, prepend bool) (added []string, created bool) {
	var cur []string
	raw, exists := obj[key]
	if exists && json.Unmarshal(raw, &cur) != nil {
		return nil, false
	}
	for _, v := range values {
		if !slices.Contains(cur, v) && !slices.Contains(added, v) {
			added = append(added, v)
		}
	}
	if len(added) == 0 {
		return nil, false
	}
	if prepend {
		cur = append(slices.Clone(added), cur...)
	} else {
		cur = append(cur, added...)
	}
	obj[key] = marshalStrings(cur)
	return added, !exists
}

// removeEntries removes one occurrence of each of values from obj[key]
// and reports whether any was there; a key of createdKey left empty goes.
// A key that is no longer an array of strings is left as it is.
func removeEntries(obj map[string]json.RawMessage, key string, values []string, createdKey bool) bool {
	var cur []string
	raw, ok := obj[key]
	if !ok || json.Unmarshal(raw, &cur) != nil || cur == nil {
		return false
	}
	found := false
	for _, v := range values {
		if i := slices.Index(cur, v); i >= 0 {
			cur, found = slices.Delete(cur, i, i+1), true
		}
	}
	switch {
	case !found:
	case createdKey && len(cur) == 0:
		delete(obj, key)
	default:
		obj[key] = marshalStrings(cur)
	}
	return found
}

// marshalStrings is the JSON array of a (never null), without HTML
// escaping.
func marshalStrings(a []string) json.RawMessage {
	if a == nil {
		a = []string{}
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(a) // a []string always encodes
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

// encodeDaemon is daemon.json's content for obj: keys sorted, two-space
// indent, a final newline, no HTML escaping.
func encodeDaemon(obj map[string]json.RawMessage) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(obj); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// writeDaemon writes the changed daemon.json. The order is the
// /etc/environment one: journal the record (with the backup it is about to
// make) in the state, copy the file to the backup, replace it atomically
// keeping mode and owner. Backup and edit are both made from the bytes read
// (df.raw); a file that no longer has them is left alone (abandonDocker). A
// missing file is created 0644 (createFile).
func (s *setup) writeDaemon(st *state, d *dockerState, df daemonFile, content []byte) error {
	if df.fi != nil {
		bk, err := s.backupName(daemonJSONPath)
		if err != nil {
			return opErr(backUpDaemonWhat, err)
		}
		d.Backup = bk
	}
	st.DockerFile = d
	if err := s.writeState(st, false); err != nil {
		st.DockerFile = nil
		return opErr(writeStateWhat, err)
	}
	if df.fi == nil {
		return s.createDaemon(st, content)
	}
	if err := writeNewFile(s.abs(d.Backup), df.raw); err != nil {
		return opErr(backUpDaemonWhat, err)
	}
	cur, err := os.ReadFile(s.abs(daemonJSONPath))
	if err != nil {
		return opErr(writeDaemonWhat, err)
	}
	if !bytes.Equal(cur, df.raw) {
		return s.abandonDocker(st)
	}
	if err := s.replaceExisting(daemonJSONPath, string(content), df.fi); err != nil {
		return opErr(writeDaemonWhat, err)
	}
	s.daemonWritten = true
	s.say("wrote %s (the earlier file is at %s)", daemonJSONPath, d.Backup)
	return nil
}

// createDaemon creates daemon.json (0644); one that appeared meanwhile is
// left alone (abandonDocker).
func (s *setup) createDaemon(st *state, content []byte) error {
	err := s.createFile(daemonJSONPath, string(content), daemonJSONMode)
	if errors.Is(err, os.ErrExist) {
		return s.abandonDocker(st)
	}
	if err != nil {
		return opErr(writeDaemonWhat, err)
	}
	s.daemonWritten = true
	s.say("wrote %s", daemonJSONPath)
	return nil
}

// dockerNotConfigured records that daemon.json was not changed although
// the flags asked for entries in it (its only callers come after
// dockerEntries returned some, so --oci is always set): no --docker source
// and no container access, whose only host change with --oci is the
// insecure-registries entries. The setup status compares both with the
// document, so it reads outdated rather than current.
func (st *state) dockerNotConfigured() {
	st.Docker = ""
	st.Containers = false
}

// abandonDocker leaves a daemon.json that changed after it was read (or
// appeared before it was created) as it is: the record goes from the state
// first (with the --docker source and the container access it was for,
// dockerNotConfigured), then the backup (see abandonEdit).
func (s *setup) abandonDocker(st *state) error {
	s.say(msgPrefix + daemonJSONPath + " changed while mirror-setup was editing it; not changed")
	bk := st.DockerFile.Backup
	st.DockerFile = nil
	st.dockerNotConfigured()
	var serr error
	if err := s.writeState(st, false); err != nil {
		serr = opErr(writeStateWhat, err)
	}
	if bk == "" {
		return serr
	}
	if err := removeBackup(s.abs(bk)); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.say("warning: the unused backup %s could not be removed: %v", bk, err)
	}
	return serr
}

// createFile creates the file at hostPath with content and mode (owned by
// the running user, root), never replacing a file that appeared there
// meanwhile (os.ErrExist): a temp file in the directory, hard-linked to the
// path; where hard links are not supported, renamed after a last check.
func (s *setup) createFile(hostPath, content string, mode os.FileMode) error {
	name, err := s.writeTemp(hostPath, content, nil, mode)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(name) }()
	dst := s.abs(hostPath)
	err = linkFile(name, dst)
	if err == nil || errors.Is(err, os.ErrExist) {
		return err
	}
	if _, lerr := os.Lstat(dst); !errors.Is(lerr, os.ErrNotExist) {
		return os.ErrExist
	}
	return os.Rename(name, dst)
}

// errDaemonNotPlain: daemon.json is no longer a plain JSON object file
// when a restore wants to take the mirror's entries out of it.
var errDaemonNotPlain = errors.New(daemonJSONPath + " is not a plain JSON object file")

// errDaemonTooLarge: daemon.json exceeds maxDaemonJSONBytes (1 MiB) when a
// restore wants to take the mirror's entries out of it.
var errDaemonTooLarge = errors.New(daemonJSONPath + " is larger than 1 MiB")

// restoreDocker undoes st.DockerFile and clears it: the added strings go
// from their keys (stripDocker), then the backup (dropBackup: kept when no
// added string was found and the file differs from it). A missing file is
// fine (the record is journaled before the change); a link or other
// non-regular file there now is the operator's and is not touched.
func (s *setup) restoreDocker(st *state) error {
	d := st.DockerFile
	if d == nil || d == s.keptDocker {
		return nil
	}
	fi, obj, err := s.daemonToStrip()
	if err != nil {
		// Only reached when daemon.json broke after checkRestore: other
		// files may be restored already.
		return fmt.Errorf("%w; the mirror entries in it stay recorded until it is repaired", err)
	}
	found := false
	if fi != nil {
		if found, err = s.stripDocker(*d, fi, obj); err != nil {
			return err
		}
	}
	if err := s.dropBackup(daemonJSONPath, d.Backup, found, "mirror entry"); err != nil {
		return err
	}
	st.DockerFile = nil
	return nil
}

// daemonToStrip reads daemon.json for restoreDocker: its info and JSON
// object, nil info when there is nothing to strip (no file, or a link or
// other non-regular file, which is the operator's). A regular file that is
// unreadable, larger than maxDaemonJSONBytes or no longer a plain JSON
// object (errDaemonTooLarge, errDaemonNotPlain) is an error: nothing is
// changed and the record stays, since our entries may still be in it, so a
// run after the operator repaired the file removes them. restore calls it
// before any change too (checkRestore), so such a file fails the run before
// the other files are restored.
func (s *setup) daemonToStrip() (os.FileInfo, map[string]json.RawMessage, error) {
	p := s.abs(daemonJSONPath)
	fi, err := os.Lstat(p)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, nil, nil
	case err != nil:
		return nil, nil, err
	case !fi.Mode().IsRegular():
		return nil, nil, nil
	}
	raw, err := readBounded(p, maxDaemonJSONBytes)
	switch {
	case errors.Is(err, errTooLarge):
		return nil, nil, errDaemonTooLarge
	case err != nil:
		return nil, nil, err
	}
	obj, ok := parseDaemonObject(raw)
	if !ok {
		return nil, nil, errDaemonNotPlain
	}
	return fi, obj, nil
}

// stripDocker removes the added strings from daemon.json (fi, its JSON
// object obj: daemonToStrip), keeping every other key's raw value, and
// reports whether there was any. A file mirror-setup created goes when
// nothing else is left in it, also when the operator already took the
// entries out.
func (s *setup) stripDocker(d dockerState, fi os.FileInfo, obj map[string]json.RawMessage) (bool, error) {
	m := removeEntries(obj, keyMirrors, d.AddedMirrors, slices.Contains(d.CreatedKeys, keyMirrors))
	i := removeEntries(obj, keyInsecure, d.AddedInsecure, slices.Contains(d.CreatedKeys, keyInsecure))
	if d.Created && len(obj) == 0 {
		if err := os.Remove(s.abs(daemonJSONPath)); err != nil {
			return false, err
		}
		s.daemonWritten = true
		s.say("removed %s", daemonJSONPath)
		return true, nil
	}
	if !m && !i {
		return false, nil
	}
	content, err := s.restoredDaemon(obj, d.Backup)
	if err != nil {
		return false, err
	}
	if err := s.replaceExisting(daemonJSONPath, string(content), fi); err != nil {
		return false, err
	}
	s.daemonWritten = true
	s.say("removed the mirror entries from %s", daemonJSONPath)
	return true, nil
}

// restoredDaemon is the content of the restored obj: the backup's bytes
// when the backup holds the same object (the operator's formatting comes
// back with it), else obj encoded.
func (s *setup) restoredDaemon(obj map[string]json.RawMessage, backup string) ([]byte, error) {
	content, err := encodeDaemon(obj)
	if err != nil || backup == "" {
		return content, err
	}
	bk, err := readBounded(s.abs(backup), maxDaemonJSONBytes)
	if err != nil {
		return content, nil
	}
	if bobj, ok := parseDaemonObject(bk); ok {
		if enc, err := encodeDaemon(bobj); err == nil && bytes.Equal(enc, content) {
			return bk, nil
		}
	}
	return content, nil
}

// daemonSnap is daemon.json as one run found it: whether something is
// there, whether it is a regular file mirror-setup could read, and then its
// content -- the canonical encoding (encodeDaemon) of a JSON object, so the
// same object in another formatting compares equal, else the raw bytes.
type daemonSnap struct {
	exists, read, object bool
	content              string
}

// daemonSnapshot is daemon.json's current daemonSnap.
func (s *setup) daemonSnapshot() daemonSnap {
	p := s.abs(daemonJSONPath)
	fi, err := os.Lstat(p)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return daemonSnap{}
	case err != nil || !fi.Mode().IsRegular():
		return daemonSnap{exists: true}
	}
	raw, err := readBounded(p, maxDaemonJSONBytes)
	if err != nil {
		return daemonSnap{exists: true}
	}
	if obj, ok := parseDaemonObject(raw); ok {
		if enc, err := encodeDaemon(obj); err == nil {
			return daemonSnap{exists: true, read: true, object: true, content: string(enc)}
		}
	}
	return daemonSnap{exists: true, read: true, content: string(raw)}
}

// keptDockerRecord is prev's daemon.json record when this run (f, not a
// removal) wants exactly what it recorded and daemon.json still has it:
// every recorded string is still wanted and every wanted string is in its
// key. Such a record is carried over (restoreDocker and applyDocker leave
// the file alone), so a re-run neither rewrites the operator's file nor
// asks for a Docker restart. nil otherwise.
func (s *setup) keptDockerRecord(prev *state, f flags) *dockerState {
	if prev == nil || prev.DockerFile == nil || f.remove {
		return nil
	}
	d := prev.DockerFile
	mirrors, insecure := s.dockerEntries(f)
	df, ok := s.readDaemon()
	if !ok || df.fi == nil || !keyKeeps(df.obj, keyMirrors, d.AddedMirrors, mirrors) || !keyKeeps(df.obj, keyInsecure, d.AddedInsecure, insecure) {
		return nil
	}
	return d
}

// keyKeeps reports whether every recorded added string is in wanted and
// every wanted string is in obj[key] (an array of strings, readDaemon).
func keyKeeps(obj map[string]json.RawMessage, key string, added, wanted []string) bool {
	var cur []string
	if raw, ok := obj[key]; ok && json.Unmarshal(raw, &cur) != nil {
		return false
	}
	return allOf(added, func(v string) bool { return slices.Contains(wanted, v) }) &&
		allOf(wanted, func(v string) bool { return slices.Contains(cur, v) })
}

// sayDockerRestart asks for a Docker restart when the run wrote daemon.json
// and its JSON object is no longer the one the run found before its
// restore (daemonSnap; a change made by someone else asks for nothing): to
// use the
// mirror when the run's final state records a daemon.json change (using),
// else to stop using it.
func (s *setup) sayDockerRestart(using bool) {
	if !s.daemonWritten || s.daemonSnapshot() == s.daemonBefore {
		return
	}
	if using {
		s.say(msgDockerRestart)
		return
	}
	s.say(msgDockerRestartRemoved)
}

// validDockerState accepts a daemon.json record mirror-setup could have
// written: a backup directly below the backup directory (none for a file it
// created), created keys of dockerKeys, and added strings of the shapes
// dockerEntries makes.
func validDockerState(d *dockerState) bool {
	switch {
	case d == nil:
		return true
	case d.Created && d.Backup != "",
		len(d.AddedMirrors) > maxOCISources, len(d.AddedInsecure) > maxOCISources:
		return false
	}
	for _, k := range d.CreatedKeys {
		if !slices.Contains(dockerKeys, k) {
			return false
		}
	}
	return validBackup(d.Backup) && allOf(d.AddedMirrors, validMirrorEntry) && allOf(d.AddedInsecure, validInsecureEntry)
}

// allOf reports whether valid holds for every element of list.
func allOf(list []string, valid func(string) bool) bool {
	return !slices.ContainsFunc(list, func(v string) bool { return !valid(v) })
}

// validMirrorEntry accepts http://127.0.0.1:<port> with a port of
// 1024..65535 written as dockerEntries writes it.
func validMirrorEntry(v string) bool {
	num, ok := strings.CutPrefix(v, loopbackMirror)
	port, err := strconv.Atoi(num)
	return ok && err == nil && port >= minPort && port <= maxPort && strconv.Itoa(port) == num
}

// validInsecureEntry accepts <IPv4>:<port> with a port of 1024..65535
// written as dockerEntries writes it.
func validInsecureEntry(v string) bool {
	ap, err := netip.ParseAddrPort(v)
	return err == nil && ap.Addr().Is4() && ap.Port() >= minPort && ap.String() == v
}
