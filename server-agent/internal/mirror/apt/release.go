// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package apt

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/store"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// maxLine bounds one line of a release or Packages file.
const maxLine = 1 << 20

const (
	nameInRelease = "InRelease"
	nameRelease   = "Release"
	nameGPG       = "Release.gpg"

	pgpSignedBegin = "-----BEGIN PGP SIGNED MESSAGE-----"
	pgpSigBegin    = "-----BEGIN PGP SIGNATURE-----"
)

// errNoSignature: a cleartext-signed message ends without its signature.
var errNoSignature = errors.New("apt: signed release without a signature block")

// release is what a suite's release lists: its Acquire-By-Hash flag and the
// SHA256 section (path below dists/<suite>/ → lower-hex SHA-256), with the
// Packages groups and a (directory, hash) index derived from it.
type release struct {
	AcquireByHash bool
	SHA256        map[string]string

	byDirHash map[dirHash]string
	groups    []pkgGroup
}

type dirHash struct{ dir, hex string }

// pkgGroup is one directory's Packages files, in the order the pool lookup
// prefers them (packagesVariants).
type pkgGroup struct {
	dir      string
	variants []listedFile
}

type listedFile struct{ name, hex string }

// packagesVariants are the Packages file names in the order the pool
// lookup takes the first held one.
var packagesVariants = []string{"Packages.xz", "Packages.gz", "Packages", "Packages.bz2"}

// listedIn returns the path listed in directory dir with SHA-256 hex.
func (r *release) listedIn(dir, hex string) (string, bool) {
	p, ok := r.byDirHash[dirHash{dir, hex}]
	return p, ok
}

// newLineScanner scans lines of up to maxLine bytes.
func newLineScanner(r io.Reader) *bufio.Scanner {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), maxLine+1) // a line and its newline
	return sc
}

// parseRelease parses a Release or InRelease file. A cleartext signature is
// stripped, never verified (apt-get does that on the client). Lines of the
// SHA256 section that are not "<64 hex> <size> <path>" are skipped.
func parseRelease(body []byte) (*release, error) {
	text, err := stripClearsign(body)
	if err != nil {
		return nil, err
	}
	rel := &release{SHA256: map[string]string{}}
	inSHA := false
	sc := newLineScanner(bytes.NewReader(text))
	for sc.Scan() {
		line := strings.TrimSuffix(sc.Text(), "\r")
		if line != "" && (line[0] == ' ' || line[0] == '\t') {
			if inSHA {
				rel.addFile(line)
			}
			continue
		}
		inSHA = false
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "acquire-by-hash":
			rel.AcquireByHash = strings.EqualFold(strings.TrimSpace(value), "yes")
		case "sha256":
			inSHA = true
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	rel.index()
	return rel, nil
}

// addFile records a SHA256 section line "<hex> <size> <path>".
func (r *release) addFile(line string) {
	f := strings.Fields(line)
	if len(f) != 3 {
		return
	}
	hex, path := strings.ToLower(f[0]), f[2]
	if !validHex(hex) || !validPath(path) {
		return
	}
	if n, err := strconv.ParseInt(f[1], 10, 64); err != nil || n < 0 {
		return
	}
	if _, dup := r.SHA256[path]; !dup {
		r.SHA256[path] = hex
	}
}

// index derives the (directory, hash) index and the Packages groups.
func (r *release) index() {
	r.byDirHash = make(map[dirHash]string, len(r.SHA256))
	groups := map[string]*pkgGroup{}
	for _, p := range slices.Sorted(maps.Keys(r.SHA256)) {
		hex := r.SHA256[p]
		dir, name := splitDir(p)
		if _, dup := r.byDirHash[dirHash{dir, hex}]; !dup {
			r.byDirHash[dirHash{dir, hex}] = p
		}
		if !isPackagesFile(dir, name) {
			continue
		}
		g := groups[dir]
		if g == nil {
			g = &pkgGroup{dir: dir}
			groups[dir] = g
		}
		g.variants = append(g.variants, listedFile{name: name, hex: hex})
	}
	for _, dir := range slices.Sorted(maps.Keys(groups)) {
		g := groups[dir]
		slices.SortFunc(g.variants, func(a, b listedFile) int {
			return slices.Index(packagesVariants, a.name) - slices.Index(packagesVariants, b.name)
		})
		r.groups = append(r.groups, *g)
	}
}

// splitDir splits a path into its directory ("" for none) and base name.
func splitDir(p string) (dir, name string) {
	i := strings.LastIndexByte(p, '/')
	if i < 0 {
		return "", p
	}
	return p[:i], p[i+1:]
}

// isPackagesFile reports whether dir/name is a binary Packages file:
// <comp>/binary-<arch>/Packages* or
// <comp>/debian-installer/binary-<arch>/Packages*, in one of the
// compressions the pool lookup reads.
func isPackagesFile(dir, name string) bool {
	if !slices.Contains(packagesVariants, name) {
		return false
	}
	_, last := splitDir(dir)
	return strings.HasPrefix(last, "binary-") && len(last) > len("binary-") && last != dir
}

// stripClearsign returns the signed text of a cleartext-signed message (the
// armor header block, the signature and the "- " dash escapes removed), or
// body as it is when it is not one.
func stripClearsign(body []byte) ([]byte, error) {
	if !bytes.HasPrefix(body, []byte(pgpSignedBegin)) {
		return body, nil
	}
	var out bytes.Buffer
	sc := newLineScanner(bytes.NewReader(body))
	sc.Scan() // the BEGIN line
	skipArmorHeaders(sc)
	for sc.Scan() {
		line := strings.TrimSuffix(sc.Text(), "\r")
		if line == pgpSigBegin {
			return out.Bytes(), nil
		}
		out.WriteString(strings.TrimPrefix(line, "- "))
		out.WriteByte('\n')
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return nil, errNoSignature
}

// skipArmorHeaders reads the armor headers (Hash: ...) up to and including
// the first blank line.
func skipArmorHeaders(sc *bufio.Scanner) {
	for sc.Scan() {
		if strings.TrimSuffix(sc.Text(), "\r") == "" {
			return
		}
	}
}

// releaseKeyName returns the store key of a suite's release file.
func releaseKeyName(suite, name string) string { return distsPrefix + suite + "/" + name }

// suiteOfRelease returns the suite of a release key dists/<suite>/(In)Release.
func suiteOfRelease(key string) (string, bool) {
	rest, ok := strings.CutPrefix(key, distsPrefix)
	if !ok {
		return "", false
	}
	suite, name, ok := strings.Cut(rest, "/")
	if !ok || (name != nameInRelease && name != nameRelease) || !suiteRe.MatchString(suite) {
		return "", false
	}
	return suite, true
}

// releaseLists keeps per source the suites it holds a release of
// (InRelease or Release), so a pool lookup does not search the store each
// time. A list is renewed after releaseListTTL, and at once when the
// adapter stores a release of a suite the list does not have.
//
// gen counts per source the stores of a release of an unlisted suite: a
// list computed while gen changed is returned but not kept, so a lookup
// that searched the store before such a store never puts back a list
// without that suite.
type releaseLists struct {
	now func() time.Time
	// find searches the store (findSuites; a seam for tests).
	find func(env mirror.Env) []string
	mu   sync.Mutex
	by   map[string]heldList
	gen  map[string]uint64
}

type heldList struct {
	suites []string
	at     time.Time
}

func newReleaseLists(now func() time.Time) *releaseLists {
	return &releaseLists{now: now, find: findSuites, by: map[string]heldList{}, gen: map[string]uint64{}}
}

// get returns the suites env's source holds a release of, sorted.
func (l *releaseLists) get(env mirror.Env) []string {
	name := env.Source.Name
	l.mu.Lock()
	hl, ok := l.by[name]
	gen := l.gen[name]
	l.mu.Unlock()
	if ok && l.now().Sub(hl.at) < releaseListTTL {
		return hl.suites
	}
	suites := l.find(env)
	l.mu.Lock()
	if l.gen[name] == gen {
		l.by[name] = heldList{suites: suites, at: l.now()}
	}
	l.mu.Unlock()
	return suites
}

// noteStored renews source's list when key (a release just served or
// fetched) is of a suite the list does not have, or no list is kept (one
// may be being computed).
func (l *releaseLists) noteStored(source, key string) {
	suite, ok := suiteOfRelease(key)
	if !ok {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if hl, ok := l.by[source]; ok && slices.Contains(hl.suites, suite) {
		return
	}
	delete(l.by, source)
	l.gen[source]++
}

// findSuites searches the store for the suites of env's source that have a
// stored InRelease or Release, at most maxFoundReleases of each.
func findSuites(env mirror.Env) []string {
	seen := map[string]bool{}
	for _, name := range []string{nameInRelease, nameRelease} {
		for _, e := range env.Find(distsPrefix, "/"+name, maxFoundReleases) {
			if suite, ok := suiteOfRelease(e.Key); ok {
				seen[suite] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// freshestRelease returns the key and entry of the suite's release as
// lookup finds it: of a stored InRelease and Release the one fetched last
// (InRelease on a tie), so a Release refreshed after a stale InRelease is
// the one indexes are checked against.
func freshestRelease(suite string, lookup func(key string) (store.Entry, bool)) (string, store.Entry, bool) {
	var (
		bestKey string
		best    store.Entry
	)
	for _, name := range []string{nameInRelease, nameRelease} {
		key := releaseKeyName(suite, name)
		if e, ok := lookup(key); ok && (bestKey == "" || e.FetchedAt.After(best.FetchedAt)) {
			bestKey, best = key, e
		}
	}
	return bestKey, best, bestKey != ""
}

// suiteRelease returns the suite's release: the fresher held one of
// InRelease and Release, else the InRelease (then the Release) fetched now.
func (h *handler) suiteRelease(ctx context.Context, suite string) (*release, error) {
	if key, e, ok := freshestRelease(suite, h.env.Held); ok {
		return h.parsedRelease(ctx, key, e)
	}
	rel, err := h.loadRelease(ctx, releaseKeyName(suite, nameInRelease))
	if err != nil && isNotFound(err) {
		return h.loadRelease(ctx, releaseKeyName(suite, nameRelease))
	}
	return rel, err
}

// localRelease returns the suite's parsed release as the local store holds
// it (localEntry), nil when none is stored or it cannot be read.
func (h *handler) localRelease(ctx context.Context, suite string) *release {
	key, e, ok := freshestRelease(suite, func(key string) (store.Entry, bool) { return localEntry(h.env, key) })
	if !ok {
		return nil
	}
	rel, err := h.parsedRelease(ctx, key, e)
	if err != nil {
		return nil
	}
	return rel
}

// localEntry is the local entry of key: Env.Held (which touches it for
// retention), else Env.Stored. On the main cache both agree; on a fill's
// peer cache that refetches metadata Held is always false, and Stored lets
// the pool lookup still read what the fill already wrote.
func localEntry(env mirror.Env, key string) (store.Entry, bool) {
	if e, ok := env.Held(key); ok {
		return e, true
	}
	return env.Stored(key)
}

// parsedRelease returns the release of key, held as e: the cached parse of
// e's content, else the stored copy read and parsed.
func (h *handler) parsedRelease(ctx context.Context, key string, e store.Entry) (*release, error) {
	if rel, ok := h.st.releases.get(h.env.Source.Name, key, e.SHA256); ok {
		return rel, nil
	}
	return h.loadRelease(ctx, key)
}

// loadRelease reads the release of key -- the stored copy whatever its age,
// fetched only when none is stored -- and parses it. A release that does
// not parse is kept (and logged) as one listing nothing.
func (h *handler) loadRelease(ctx context.Context, key string) (*release, error) {
	e, body, err := h.meta(ctx, key, heldTTL)
	if err != nil {
		return nil, err
	}
	if rel, ok := h.st.releases.get(h.env.Source.Name, key, e.SHA256); ok {
		return rel, nil
	}
	rel, perr := parseRelease(body)
	if perr != nil {
		h.st.log.Warn("mirror: apt release not parsed; it lists nothing", "source", h.env.Source.Name, "key", key, "error", perr)
		rel = &release{SHA256: map[string]string{}}
	}
	h.st.releases.put(h.env.Source.Name, key, e.SHA256, rel)
	return rel, nil
}

// meta is Env.Meta for a release file of key below the base URL, without a
// transform; a release it returns renews the source's held release list
// when the list does not have it.
func (h *handler) meta(ctx context.Context, key string, ttl time.Duration) (store.Entry, []byte, error) {
	e, body, err := h.env.Meta(ctx, key, h.base+key, nil, ttl, nil)
	if err == nil {
		if _, ok := suiteOfRelease(key); ok {
			h.st.lists.noteStored(h.env.Source.Name, key)
		}
	}
	return e, body, err
}
