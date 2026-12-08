// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"op-ai-server-agent/internal/transfer"
	"os"
	"strconv"
	"strings"
	"time"
)

// CopyGrantTTL is how long the gateway lets a copy grant live from release.
const CopyGrantTTL = 24 * time.Hour

// Error codes of the copy API.
const (
	errCopyGrantUnknown = "copy.grant_unknown"
	errCopyGrantExpired = "copy.grant_expired"
	errCopyUnauthorized = "copy.unauthorized"
	errCopySourceRefuse = "copy.source_refused"
	errCopyFileUnknown  = "copy.file_unknown"
	errCopySourceChange = "copy.source_changed"
	errCopyRangeInvalid = "copy.range_invalid"
	errCopyIOFailed     = "copy.io_failed"
)

var errNotRegular = errors.New("storage: not a regular file")

// grantView is the immutable parsed form of one document grant.
type grantView struct {
	spec      transfer.CopyGrant
	secret    [sha256.Size]byte
	secretOK  bool // false refuses every bearer
	requester []netip.Addr
}

// copyGrant is a grant of the document with the context that aborts the
// responses served on it once the grant leaves the document.
type copyGrant struct {
	view   *grantView
	ctx    context.Context
	cancel context.CancelFunc
}

func newGrantView(spec transfer.CopyGrant) *grantView {
	v := &grantView{spec: spec}
	if raw, err := hex.DecodeString(spec.SecretSHA256); err == nil && len(raw) == sha256.Size {
		copy(v.secret[:], raw)
		v.secretOK = true
	}
	for _, a := range spec.RequesterAddrs {
		if ip, err := netip.ParseAddr(a); err == nil {
			v.requester = append(v.requester, ip.Unmap().WithZone(""))
		}
	}
	return v
}

func (v *grantView) authorized(header string) bool {
	if !v.secretOK {
		return false
	}
	scheme, token, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return false
	}
	sum := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(sum[:], v.secret[:]) == 1
}

func (v *grantView) allows(ip netip.Addr) bool {
	for _, a := range v.requester {
		if a == ip {
			return true
		}
	}
	return false
}

// applyGrantsLocked adopts the document's grants: new ones are served, changed
// ones are replaced in place (their responses continue), and the ones that
// left have their in-flight responses cancelled. Called with s.mu held.
func (s *Server) applyGrantsLocked(grants []transfer.CopyGrant) {
	want := map[string]struct{}{}
	for _, g := range grants {
		if g.JobID == "" {
			continue
		}
		if _, dup := want[g.JobID]; dup {
			continue
		}
		want[g.JobID] = struct{}{}
		if held := s.grants[g.JobID]; held != nil {
			held.view = newGrantView(g)
			continue
		}
		ctx, cancel := context.WithCancel(s.ctx)
		s.grants[g.JobID] = &copyGrant{view: newGrantView(g), ctx: ctx, cancel: cancel}
	}
	for id, g := range s.grants {
		if _, ok := want[id]; !ok {
			g.cancel()
			delete(s.grants, id)
		}
	}
}

// grantFor returns the grant's current view and context.
func (s *Server) grantFor(job string) (*grantView, context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.grants[job]
	if g == nil {
		return nil, nil
	}
	return g.view, g.ctx
}

func remoteIP(r *http.Request) (netip.Addr, bool) {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}, false
	}
	return ap.Addr().Unmap().WithZone(""), true
}

// handleCopy serves GET and HEAD /v1/copies/{job}/files/{index}. The checks
// run in the documented order and no byte is written before all of them pass.
func (s *Server) handleCopy(w http.ResponseWriter, r *http.Request) {
	v, gctx := s.grantFor(r.PathValue("job"))
	if v == nil {
		writeJSON(w, http.StatusNotFound, apiError{Code: errCopyGrantUnknown})
		return
	}
	if !s.opts.Now().Before(v.spec.ExpiresAt) {
		writeJSON(w, http.StatusGone, apiError{Code: errCopyGrantExpired})
		return
	}
	if !v.authorized(r.Header.Get("Authorization")) {
		writeJSON(w, http.StatusUnauthorized, apiError{Code: errCopyUnauthorized})
		return
	}
	if ip, ok := remoteIP(r); !ok || !v.allows(ip) {
		writeJSON(w, http.StatusForbidden, apiError{Code: errCopySourceRefuse})
		return
	}
	idx, err := strconv.Atoi(r.PathValue("index"))
	if err != nil || idx < 0 || idx >= len(v.spec.Files) {
		writeJSON(w, http.StatusNotFound, apiError{Code: errCopyFileUnknown})
		return
	}
	entry, ok := s.lookupPackage(v.spec.PackageID)
	if !ok {
		writeJSON(w, http.StatusConflict, apiError{Code: errCopySourceChange})
		return
	}
	f, fi, err := s.openMatching(gctx, entry, v.spec.Files[idx])
	switch {
	case errors.Is(err, errSourceChanged):
		writeJSON(w, http.StatusConflict, apiError{Code: errCopySourceChange})
		return
	case err != nil:
		if gctx.Err() == nil {
			writeJSON(w, http.StatusInternalServerError, apiError{Code: errCopyIOFailed})
		}
		return
	}
	defer f.Close()
	size := fi.Size()

	start, end, partial, valid := parseRange(r.Header.Get("Range"), size)
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Accept-Ranges", "bytes")
	h.Set("Cache-Control", "no-store")
	if !valid {
		h.Set("Content-Range", "bytes */"+strconv.FormatInt(size, 10))
		writeJSON(w, http.StatusRequestedRangeNotSatisfiable, apiError{Code: errCopyRangeInvalid})
		return
	}
	length := end - start + 1
	if size == 0 {
		length = 0
	}
	h.Set("Content-Length", strconv.FormatInt(length, 10))
	status := http.StatusOK
	if partial {
		h.Set("Content-Range", "bytes "+strconv.FormatInt(start, 10)+"-"+strconv.FormatInt(end, 10)+"/"+strconv.FormatInt(size, 10))
		status = http.StatusPartialContent
	}
	w.WriteHeader(status)
	if r.Method == http.MethodHead || length == 0 {
		return
	}
	s.streamBody(gctx, w, io.NewSectionReader(f, start, length))
}

// streamBody copies src to w through the shared limiter. A removed grant or a
// closing server aborts the response (the connection is cut, the client sees
// a short body); a client that stops reading is cut after bodyIdleTimeout.
func (s *Server) streamBody(gctx context.Context, w http.ResponseWriter, src io.Reader) {
	rc := http.NewResponseController(w)
	out := s.limiter.wrap(w)
	buf := make([]byte, limiterChunk)
	for {
		if gctx.Err() != nil || s.ctx.Err() != nil {
			panic(http.ErrAbortHandler)
		}
		n, rerr := src.Read(buf)
		if n > 0 {
			_ = rc.SetWriteDeadline(time.Now().Add(bodyIdleTimeout))
			if _, werr := out.Write(buf[:n]); werr != nil {
				panic(http.ErrAbortHandler)
			}
		}
		if rerr != nil {
			if !errors.Is(rerr, io.EOF) {
				panic(http.ErrAbortHandler)
			}
			return
		}
	}
}

// parseRange understands exactly one "bytes=N-" or "bytes=N-M" range. Anything
// else (suffix, several ranges, garbage) is ignored and the whole file is
// served; a start past the end is not satisfiable (valid=false).
func parseRange(h string, size int64) (start, end int64, partial, valid bool) {
	whole := func() (int64, int64, bool, bool) { return 0, size - 1, false, true }
	spec, ok := strings.CutPrefix(h, "bytes=")
	if !ok || strings.Contains(spec, ",") {
		return whole()
	}
	a, b, ok := strings.Cut(spec, "-")
	if !ok || a == "" {
		return whole()
	}
	start, err := strconv.ParseInt(a, 10, 64)
	if err != nil || start < 0 {
		return whole()
	}
	end = size - 1
	if b != "" {
		e, err := strconv.ParseInt(b, 10, 64)
		if err != nil || e < start {
			return whole()
		}
		end = min(e, size-1)
	}
	if start >= size {
		return 0, 0, false, false
	}
	return start, end, true, true
}

// lookupPackage finds the package's local manifest in either storage root.
func (s *Server) lookupPackage(id string) (catalogEntry, bool) {
	for _, name := range []string{rootBinaries, rootModels} {
		root := s.rootByName(name)
		if root == nil {
			continue
		}
		if e, ok, err := readCatalogEntry(root, id); err == nil && ok {
			return e, true
		}
	}
	return catalogEntry{}, false
}

var errSourceChanged = errors.New("storage: source file changed")

type hashKey struct {
	root, rel   string
	size, mtime int64
}

// openRegular opens rel below root read-only, refusing symlinks and anything
// but a regular file, and checks that the opened descriptor is the file the
// Lstat saw.
func openRegular(root *os.Root, rel string) (*os.File, os.FileInfo, error) {
	li, err := root.Lstat(rel)
	if err != nil {
		return nil, nil, err
	}
	if !li.Mode().IsRegular() {
		return nil, nil, errNotRegular
	}
	f, err := root.OpenFile(rel, serveOpenFlags, 0)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || !os.SameFile(li, fi) {
		_ = f.Close()
		if err == nil {
			err = errNotRegular
		}
		return nil, nil, err
	}
	return f, fi, nil
}

// openMatching opens the package file the grant names and verifies it still is
// what the grant says. It returns errSourceChanged when the file is gone, not
// a regular file, or differs from the grant.
func (s *Server) openMatching(ctx context.Context, e catalogEntry, spec transfer.FileSpec) (*os.File, os.FileInfo, error) {
	rootName, _, err := packageDir(e.Kind, e.Category, e.Name, e.Version)
	if err != nil {
		return nil, nil, errSourceChanged
	}
	root := s.rootByName(rootName)
	_, rels, ok := e.fileRels()
	if root == nil || !ok {
		return nil, nil, errSourceChanged
	}
	var cf *catalogFile
	var rel string
	for i := range e.Files {
		if e.Files[i].RelPath == spec.RelPath {
			cf, rel = &e.Files[i], rels[i]
			break
		}
	}
	if cf == nil || cf.Size != spec.Size || spec.SHA256 == "" {
		return nil, nil, errSourceChanged
	}
	f, fi, err := openRegular(root, rel)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, errNotRegular) {
		return nil, nil, errSourceChanged
	}
	if err != nil {
		return nil, nil, err
	}
	if fi.Size() != spec.Size {
		_ = f.Close()
		return nil, nil, errSourceChanged
	}
	mtime := fi.ModTime().UnixNano()
	var sum string
	if cf.MTimeNS == mtime && cf.SHA256 != "" {
		sum = cf.SHA256 // unchanged since the manifest was written: trusted
	} else {
		key := hashKey{root: root.Name(), rel: rel, size: fi.Size(), mtime: mtime}
		if v, hit := s.hashMemo.Load(key); hit {
			sum = v.(string)
		} else {
			if s.opts.hooks.onRehash != nil {
				s.opts.hooks.onRehash(rel)
			}
			if sum, err = hashReader(ctx, io.NewSectionReader(f, 0, fi.Size())); err != nil {
				_ = f.Close()
				return nil, nil, err
			}
			s.hashMemo.Store(key, sum)
		}
	}
	if !strings.EqualFold(sum, spec.SHA256) {
		_ = f.Close()
		return nil, nil, errSourceChanged
	}
	return f, fi, nil
}

// fileMatches reports whether the local file for f still has the grant's size
// and SHA-256. When the file's size and mtime equal the local manifest's the
// manifest hash is compared; otherwise a fresh SHA-256, memoized by
// (path, size, mtime), is.
func (s *Server) fileMatches(entry catalogEntry, f transfer.FileSpec) (ok bool, err error) {
	file, _, err := s.openMatching(s.ctx, entry, f)
	if errors.Is(err, errSourceChanged) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_ = file.Close()
	return true, nil
}

func hashReader(ctx context.Context, r io.Reader) (string, error) {
	h := sha256.New()
	buf := make([]byte, hashBufSize)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, err := r.Read(buf)
		h.Write(buf[:n])
		if errors.Is(err, io.EOF) {
			return hex.EncodeToString(h.Sum(nil)), nil
		}
		if err != nil {
			return "", err
		}
	}
}
