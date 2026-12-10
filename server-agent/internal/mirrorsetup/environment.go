// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirrorsetup

import (
	"errors"
	"io"
	"op-ai-server-agent/internal/mirror/clientcfg"
	"os"
	"path"
	"strings"
)

// The block --hf appends to /etc/environment.
const (
	envBlockBegin = "# BEGIN op-ai-server-agent mirror"
	envBlockEnd   = "# END op-ai-server-agent mirror"
	// environmentMode is the mode of an /etc/environment mirror-setup
	// creates; an existing file keeps its own.
	environmentMode = 0o644
)

// environmentNames are the variables of the block; an operator's own line
// setting one of them keeps the file out of mirror-setup's hands.
var environmentNames = []string{"HF_ENDPOINT", "HF_HUB_DISABLE_XET"}

// environmentBlock is the block for hf on the forwarder's port: the lines of
// clientcfg.Env that belong to the Hugging Face source, between the markers.
func environmentBlock(port int, hf string) string {
	var b strings.Builder
	b.WriteString(envBlockBegin + "\n")
	for _, kv := range clientcfg.Env(clientcfg.Profile{Host: "127.0.0.1", Port: port, HF: hf}) {
		if name, _, _ := strings.Cut(kv, "="); name == environmentNames[0] || name == environmentNames[1] {
			b.WriteString(kv + "\n")
		}
	}
	b.WriteString(envBlockEnd + "\n")
	return b.String()
}

// stripBlock removes the lines from the begin marker to the end marker
// (both included) and keeps every other line byte for byte. Without a
// complete block it returns content unchanged.
func stripBlock(content string) (string, bool) {
	lines := strings.SplitAfter(content, "\n")
	begin := -1
	for i, l := range lines {
		switch strings.TrimRight(l, "\r\n") {
		case envBlockBegin:
			if begin < 0 {
				begin = i
			}
		case envBlockEnd:
			if begin >= 0 {
				return strings.Join(lines[:begin], "") + strings.Join(lines[i+1:], ""), true
			}
		}
	}
	return content, false
}

// operatorSetting returns the name of a variable of the block that a line
// of content sets.
func operatorSetting(content string) (string, bool) {
	for l := range strings.SplitSeq(content, "\n") {
		l = strings.TrimSpace(l)
		l = strings.TrimSpace(strings.TrimPrefix(l, "export "))
		for _, name := range environmentNames {
			if rest, ok := strings.CutPrefix(l, name); ok && strings.HasPrefix(strings.TrimSpace(rest), "=") {
				return name, true
			}
		}
	}
	return "", false
}

// writeEnvironment appends the Hugging Face block to /etc/environment. It
// leaves the file alone (with a warning) when it is a link or the operator
// sets the variables themselves. Order: back up the file, journal the entry
// in the state, then replace the file.
func (s *setup) writeEnvironment(st *state, f flags) error {
	dst := s.abs(environmentPath)
	fi, err := os.Lstat(dst)
	var old []byte
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	case fi.Mode()&os.ModeSymlink != 0:
		s.say("warning: %s is a symlink; not changed", environmentPath)
		return nil
	case !fi.Mode().IsRegular():
		s.say("warning: %s is not a regular file; not changed", environmentPath)
		return nil
	default:
		if old, err = os.ReadFile(dst); err != nil {
			return err
		}
	}
	rest, _ := stripBlock(string(old))
	if name, ok := operatorSetting(rest); ok {
		s.say("warning: %s is already set in %s; not changed", name, environmentPath)
		return nil
	}
	if rest != "" && !strings.HasSuffix(rest, "\n") {
		rest += "\n"
	}
	entry := &envEntry{}
	if fi != nil {
		if entry.Backup, err = s.backupName(environmentPath); err != nil {
			return err
		}
		if err := copyFile(dst, s.abs(entry.Backup)); err != nil {
			return err
		}
	}
	st.Environment = entry
	if err := s.writeState(st, false); err != nil {
		st.Environment = nil
		if entry.Backup != "" {
			_ = os.Remove(s.abs(entry.Backup))
		}
		return err
	}
	if err := s.replaceEnvironment(rest+environmentBlock(f.port, f.hf), fi); err != nil {
		return err
	}
	s.say("wrote %s", environmentPath)
	return nil
}

// copyFile copies src to a new root-only file dst.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// replaceEnvironment atomically replaces /etc/environment with content (a
// temp file in /etc, fsynced, renamed), keeping the mode, uid and gid of the
// file it replaces (fi, nil for none: 0644, root).
func (s *setup) replaceEnvironment(content string, fi os.FileInfo) error {
	dir := path.Dir(environmentPath)
	if _, err := s.ensureDir(dir, systemDirMode, false); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.abs(dir), ".environment.tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	_, werr := tmp.WriteString(content)
	serr := tmp.Sync()
	if err := errors.Join(werr, serr, tmp.Close()); err != nil {
		return err
	}
	mode := os.FileMode(environmentMode)
	if fi != nil {
		mode = fi.Mode().Perm()
		if err := chownAs(name, fi); err != nil {
			return err
		}
	}
	if err := os.Chmod(name, mode); err != nil {
		return err
	}
	return os.Rename(name, s.abs(environmentPath))
}

// restoreEnvironment deletes the block from /etc/environment (every other
// line stays byte for byte) and then the backup. Without a block the file is
// not touched. An entry may describe a change that never happened, so a
// missing file or backup is fine.
func (s *setup) restoreEnvironment(e envEntry) error {
	dst := s.abs(environmentPath)
	fi, err := os.Lstat(dst)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	case fi.Mode().IsRegular():
		raw, err := os.ReadFile(dst)
		if err != nil {
			return err
		}
		if rest, found := stripBlock(string(raw)); found {
			if err := s.replaceEnvironment(rest, fi); err != nil {
				return err
			}
			s.say("removed the mirror block from %s", environmentPath)
		}
	}
	if e.Backup != "" {
		if err := os.Remove(s.abs(e.Backup)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
