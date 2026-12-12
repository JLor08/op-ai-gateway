// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirrorsetup

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"op-ai-server-agent/internal/mirror/clientcfg"
	"os"
	"path"
	"slices"
	"strings"
)

const (
	// disabledMarker is prefixed to a one-line entry --exclusive disables.
	disabledMarker = "# op-ai-server-agent mirror disabled: "
	// stanzaMarker and enabledNo are appended as the last two lines of a
	// deb822 stanza --exclusive disables.
	stanzaMarker = "# op-ai-server-agent mirror: disabled by mirror-setup --exclusive"
	enabledNo    = "Enabled: no"
	// maxAptSources bounds the --apt sources of one run.
	maxAptSources = 16
)

// aptSource is one --apt NAME=URL: the profile's apt source and the
// upstream URL its host entries name.
type aptSource struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

// aptState is the apt record of the state.
type aptState struct {
	// Requested is the --apt list as given (what the client status
	// compares), a source without a matching entry included.
	Requested []aptSource `json:"requested"`
	// Disabled are the originals --exclusive changed.
	Disabled []editedFile `json:"disabled,omitempty"`
}

// editedFile is a file of the operator's mirror-setup edited in place, and
// the copy of it made first.
type editedFile struct {
	Path   string `json:"path"`
	Backup string `json:"backup"`
}

// listValues collects the raw values of a repeatable flag (--apt, --oci);
// they are validated after parsing, so a URL (which may carry a credential)
// never shows in a flag package error.
type listValues []string

func (a *listValues) String() string { return strings.Join(*a, ",") }

func (a *listValues) Set(v string) error {
	*a = append(*a, v)
	return nil
}

// validateApt fills f.apt from the raw --apt values; --exclusive and
// --apt-ignore-valid-until need at least one.
func (f *flags) validateApt(raw listValues) error {
	if len(raw) == 0 {
		switch {
		case f.exclusive:
			return usageErr("--exclusive needs --apt")
		case f.aptIgnoreValidUntil:
			return usageErr("--apt-ignore-valid-until needs --apt")
		}
		return nil
	}
	var err error
	f.apt, err = parseAptSources(raw)
	return err
}

// parseAptSources parses NAME=URL[,NAME=URL] values: at most maxAptSources,
// names valid and unique, each URL http or https with a host and without
// credentials. The messages never show a URL.
func parseAptSources(raw listValues) ([]aptSource, error) {
	var out []aptSource
	for _, v := range raw {
		for item := range strings.SplitSeq(v, ",") {
			name, u, ok := strings.Cut(item, "=")
			switch {
			case !ok:
				return nil, usageErr("--apt takes NAME=URL")
			case !clientcfg.ValidSourceName(name):
				return nil, usageErr("--apt %q is not a valid source name", name)
			case slices.ContainsFunc(out, func(s aptSource) bool { return s.Name == name }):
				return nil, usageErr("--apt names %q twice", name)
			case !validAptURL(u):
				return nil, usageErr("--apt %s: the URL must be http or https with a host and no credentials", name)
			}
			if out = append(out, aptSource{Name: name, URL: u}); len(out) > maxAptSources {
				return nil, usageErr("--apt takes at most %d sources", maxAptSources)
			}
		}
	}
	return out, nil
}

func validAptURL(u string) bool {
	p, err := url.Parse(u)
	return err == nil && httpURI(u) && p.User == nil
}

// aptStanza is the mirror stanza for src of the host entry e.
func aptStanza(src aptSource, e aptEntry, port int, ignoreValidUntil bool) string {
	var b strings.Builder
	b.WriteString("Types: deb\n")
	fmt.Fprintf(&b, "URIs: http://127.0.0.1:%d/%s/\n", port, src.Name)
	b.WriteString("Suites: " + strings.Join(e.Suites, " ") + "\n")
	if len(e.Components) > 0 {
		b.WriteString("Components: " + strings.Join(e.Components, " ") + "\n")
	}
	switch {
	case strings.HasPrefix(e.SignedBy, "\n"):
		b.WriteString("Signed-By:" + e.SignedBy + "\n")
	case e.SignedBy != "":
		b.WriteString("Signed-By: " + e.SignedBy + "\n")
	}
	if e.Archs != "" {
		b.WriteString("Architectures: " + e.Archs + "\n")
	}
	if e.Trusted != "" {
		b.WriteString("Trusted: " + e.Trusted + "\n")
	}
	if ignoreValidUntil {
		b.WriteString("Check-Valid-Until: no\n")
	}
	return b.String()
}

// aptPlan is what --apt writes: the stanzas (identical ones once) and the
// host entries they came from (each once, in match order).
type aptPlan struct {
	stanzas []string
	matched []aptEntry
	// twins are the planned stanzas' keys, for the conflict check.
	twins []aptTwin
}

// aptTwin is what apt compares between two entries of one URI and suite:
// two that differ in Signed-By or Trusted make apt refuse its whole
// configuration ("Conflicting values set for option ..."). origin is the
// original's URI as apt tells sources apart (scheme and port included).
type aptTwin struct {
	name, origin      string
	suites            []string
	signedBy, trusted string
}

// conflicts reports whether t and o share a twin URI (one source name) and
// a suite while their Signed-By or Trusted differs, coming from originals
// apt sees as two sources (an http and an https URL, a default port spelled
// out). Originals of one URI that already differ conflict on the host as
// they are; their twins add nothing new and are not judged here.
func (t aptTwin) conflicts(o aptTwin) bool {
	if t.name != o.name || t.origin == o.origin || (t.signedBy == o.signedBy && t.trusted == o.trusted) {
		return false
	}
	return slices.ContainsFunc(t.suites, func(su string) bool { return slices.Contains(o.suites, su) })
}

// aptOrigin is the URI of e that matches u as apt tells sources apart: the
// scheme and host lower case, the port as written, the path's trailing "/"
// trimmed.
func aptOrigin(e aptEntry, u string) string {
	for _, x := range e.URIs {
		if !sameAptURL(x, u) {
			continue
		}
		if p, err := url.Parse(x); err == nil {
			return strings.ToLower(p.Scheme) + "://" + strings.ToLower(p.Host) + strings.TrimRight(p.Path, "/")
		}
	}
	return ""
}

// planApt matches each --apt source, in order, against the host entries, in
// file order. A source without a match is reported and skipped.
func (s *setup) planApt(files []aptFile, f flags) aptPlan {
	var entries []aptEntry
	for _, af := range files {
		entries = append(entries, parseSources(af.Path, af.Content)...)
	}
	var plan aptPlan
	for _, src := range f.apt {
		found, skipped := plan.add(src, entries, f)
		if !found {
			s.say(msgPrefix+"apt source %s: no matching entry in the host's apt sources; skipped", src.Name)
		}
		for _, e := range skipped {
			s.say(msgPrefix+"apt source %s: an entry in %s differs in Signed-By or Trusted from one already mirrored for the same suite (an http and an https original?); skipped and not disabled", src.Name, e.File)
		}
	}
	return plan
}

// add adds the stanzas of src's matching entries, reporting whether there
// was one. Originals that apt sees as two sources (an http and an https
// URL, or a default port spelled out) share one twin URI; an entry whose
// twin would conflict with a planned one for a common suite is skipped
// and returned (never disabled), so apt keeps a valid configuration.
func (p *aptPlan) add(src aptSource, entries []aptEntry, f flags) (found bool, skipped []aptEntry) {
	for _, e := range entries {
		if !e.matches(src.URL) {
			continue
		}
		found = true
		twin := aptTwin{name: src.Name, origin: aptOrigin(e, src.URL), suites: e.Suites, signedBy: e.SignedBy, trusted: e.Trusted}
		if slices.ContainsFunc(p.twins, twin.conflicts) {
			skipped = append(skipped, e)
			continue
		}
		if st := aptStanza(src, e, f.port, f.aptIgnoreValidUntil); !slices.Contains(p.stanzas, st) {
			p.stanzas = append(p.stanzas, st)
			p.twins = append(p.twins, twin)
		}
		if !slices.ContainsFunc(p.matched, e.same) {
			p.matched = append(p.matched, e)
		}
	}
	return found, skipped
}

// same reports whether o is the entry e (the same file and line).
func (e aptEntry) same(o aptEntry) bool { return e.File == o.File && e.Index == o.Index }

// applyApt writes op-ai-mirror.sources (when a source matched) and, with
// --exclusive, disables the matched originals.
func (s *setup) applyApt(st *state, f flags) error {
	files := s.readAptSources()
	plan := s.planApt(files, f)
	if len(plan.stanzas) == 0 {
		return nil
	}
	content := clientcfg.Marker + "\n\n" + strings.Join(plan.stanzas, "\n")
	if err := s.writeManaged(st, aptSourcesPath, []byte(content)); err != nil {
		return opErr("write "+aptSourcesPath, err)
	}
	if f.exclusive {
		for _, af := range files {
			if err := s.disableFile(st, af, entriesOf(plan.matched, af.Path), f.apt); err != nil {
				return opErr("disable the entries in "+af.Path, err)
			}
		}
	}
	s.say(msgPrefix + "apt: run apt-get update")
	return nil
}

// entriesOf are the entries in the file at hostPath.
func entriesOf(entries []aptEntry, hostPath string) []aptEntry {
	var out []aptEntry
	for _, e := range entries {
		if e.File == hostPath {
			out = append(out, e)
		}
	}
	return out
}

// disableFile disables the matched entries of one file in place (see
// disableEntries); a link or a file whose name a state could not record is
// not edited. The order is the /etc/environment one: journal the file and
// its backup in the state, write the backup, replace the file atomically
// keeping mode and owner. Backup and edit are both made from the bytes read
// for matching (af.Content); a file that no longer has them when it is
// replaced is left alone (abandonEdit).
func (s *setup) disableFile(st *state, af aptFile, entries []aptEntry, srcs []aptSource) error {
	switch {
	case len(entries) == 0:
		return nil
	case af.Info.Mode()&os.ModeSymlink != 0:
		s.say(msgPrefix+"%s: a symlink; its matched entries are not disabled", af.Path)
		return nil
	case !validDisabledPath(af.Path):
		s.say(msgPrefix+"%s: a file name mirror-setup does not edit; its matched entries are not disabled", af.Path)
		return nil
	}
	content, changed := s.disableEntries(af, entries, srcs)
	if !changed {
		return nil
	}
	bk, err := s.backupName(af.Path)
	if err != nil {
		return err
	}
	st.Apt.Disabled = append(st.Apt.Disabled, editedFile{Path: af.Path, Backup: bk})
	if err := s.writeState(st, false); err != nil {
		st.Apt.Disabled = st.Apt.Disabled[:len(st.Apt.Disabled)-1]
		return err
	}
	if err := writeNewFile(s.abs(bk), af.Content); err != nil {
		return err
	}
	cur, err := os.ReadFile(s.abs(af.Path))
	if err != nil {
		return err
	}
	if !bytes.Equal(cur, af.Content) {
		return s.abandonEdit(st, af.Path, bk)
	}
	if err := s.replaceExisting(af.Path, content, af.Info); err != nil {
		return err
	}
	s.say("disabled the matched entries in %s (the earlier file is at %s)", af.Path, bk)
	return nil
}

// removeBackup is os.Remove; a test replaces it to make the removal of an
// unused backup fail.
var removeBackup = os.Remove

// abandonEdit leaves a file that changed after it was read as it is: its
// journal entry (the last one) goes first, then its backup, so a backup
// that cannot be removed is never taken for "the earlier file" by a later
// restore; it is reported as unused instead.
func (s *setup) abandonEdit(st *state, hostPath, backup string) error {
	s.say(msgPrefix+"%s: changed while mirror-setup was editing it; its matched entries are not disabled", hostPath)
	st.Apt.Disabled = st.Apt.Disabled[:len(st.Apt.Disabled)-1]
	serr := s.writeState(st, false)
	if err := removeBackup(s.abs(backup)); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.say("warning: the unused backup %s could not be removed: %v", backup, err)
	}
	return serr
}

// disableEntries returns the file's content with the entries disabled and
// whether any was. A stanza is left as it is (with a warning) when it has
// its own Enabled field, when its Types also names deb-src (the twin
// carries deb only, so disabling it would drop the source packages), or
// when one of its URIs is not mirrored by any of srcs: setting it aside
// would drop that repository too. A one-line entry has one URI, which
// matched, and one type, deb.
func (s *setup) disableEntries(af aptFile, entries []aptEntry, srcs []aptSource) (string, bool) {
	lines := splitLines(af.Content)
	changed := false
	for _, e := range entries {
		switch {
		case !e.Deb822:
			lines[e.Index] = disabledMarker + lines[e.Index]
		case e.HasEnabled:
			s.say(msgPrefix+"%s: a matched entry has its own Enabled field; not disabled", af.Path)
			continue
		case e.HasDebSrc:
			s.say(msgPrefix+"%s: a matched entry also names deb-src, which the mirror does not serve; not disabled", af.Path)
			continue
		case !e.coveredBy(srcs):
			s.say(msgPrefix+"%s: a matched entry also names URIs no --apt source mirrors; not disabled", af.Path)
			continue
		default:
			lines[e.Index] = disableStanza(lines[e.Index])
		}
		changed = true
	}
	return strings.Join(lines, ""), changed
}

// coveredBy reports whether every URI of e is the upstream of one of srcs.
func (e aptEntry) coveredBy(srcs []aptSource) bool {
	for _, u := range e.URIs {
		if !slices.ContainsFunc(srcs, func(src aptSource) bool { return sameAptURL(u, src.URL) }) {
			return false
		}
	}
	return true
}

// disableStanza appends the two marker lines to a stanza's last line l, in
// l's line ending. A last line without one (the end of the file) gets "\n"
// and the pair goes without a final newline, so restore can take both away.
func disableStanza(l string) string {
	switch {
	case strings.HasSuffix(l, "\r\n"):
		return l + stanzaMarker + "\r\n" + enabledNo + "\r\n"
	case strings.HasSuffix(l, "\n"):
		return l + stanzaMarker + "\n" + enabledNo + "\n"
	}
	return l + "\n" + stanzaMarker + "\n" + enabledNo
}

// enableEntries removes exactly the disabledMarker prefixes and the
// stanzaMarker + "Enabled: no" line pairs, keeping every other line byte for
// byte, and reports whether there was any.
func enableEntries(lines []string) (string, bool) {
	out := make([]string, 0, len(lines))
	found := false
	for i := 0; i < len(lines); i++ {
		l := lines[i]
		if rest, ok := strings.CutPrefix(l, disabledMarker); ok {
			out, found = append(out, rest), true
			continue
		}
		if lineText(l) != stanzaMarker || i+1 == len(lines) || lineText(lines[i+1]) != enabledNo {
			out = append(out, l)
			continue
		}
		// A pair without a final newline came with the "\n" disableStanza
		// added to the line before.
		if !strings.HasSuffix(lines[i+1], "\n") && len(out) > 0 {
			out[len(out)-1] = strings.TrimSuffix(out[len(out)-1], "\n")
		}
		found = true
		i++
	}
	return strings.Join(out, ""), found
}

// restoreApt restores the files --exclusive edited; the ones that fail stay
// in the state.
func (s *setup) restoreApt(a *aptState) []error {
	var left []editedFile
	var errs []error
	for _, e := range a.Disabled {
		if err := s.restoreEdited(e); err != nil {
			left = append(left, e)
			errs = append(errs, err)
		}
	}
	a.Disabled = left
	return errs
}

// restoreEdited takes the markers out of one edited file and deletes its
// backup; without a marker the file is not touched and the backup is kept
// when the file differs from it. A missing file or backup is fine (the
// entry is journaled before the change).
func (s *setup) restoreEdited(e editedFile) error {
	dst := s.abs(e.Path)
	fi, err := os.Lstat(dst)
	found := false
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	case fi.Mode().IsRegular():
		if found, err = s.enableFile(e.Path, fi); err != nil {
			return err
		}
	}
	return s.dropBackup(e.Path, e.Backup, found, "mirror marker")
}

// enableFile removes the markers from the file at hostPath (fi), reporting
// whether there were any.
func (s *setup) enableFile(hostPath string, fi os.FileInfo) (bool, error) {
	raw, err := os.ReadFile(s.abs(hostPath))
	if err != nil {
		return false, err
	}
	content, found := enableEntries(splitLines(raw))
	if !found {
		return false, nil
	}
	if err := s.replaceExisting(hostPath, content, fi); err != nil {
		return false, err
	}
	s.say("restored the entries in %s", hostPath)
	return true, nil
}

// validDisabledPath accepts the files --exclusive may edit:
// /etc/apt/sources.list and /etc/apt/sources.list.d/<name>.list or
// <name>.sources (no "/" or ".." in the name, not mirror-setup's own file,
// a name apt reads: aptReadsName).
func validDisabledPath(p string) bool {
	if p == aptSourcesListPath {
		return true
	}
	name, ok := strings.CutPrefix(p, aptSourcesDir+"/")
	if !ok || name == path.Base(aptSourcesPath) || strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return false
	}
	stem, ok := strings.CutSuffix(name, listSuffix)
	if !ok {
		stem, ok = strings.CutSuffix(name, sourcesSuffix)
	}
	return ok && stem != "" && aptReadsName(name)
}

// validAptState accepts an apt record whose edited files are all files
// --exclusive may edit, with backups directly below the backup directory.
func validAptState(a *aptState) bool {
	if a == nil {
		return true
	}
	for _, e := range a.Disabled {
		if !validDisabledPath(e.Path) || !validBackup(e.Backup) {
			return false
		}
	}
	return true
}
