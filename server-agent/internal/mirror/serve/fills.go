// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package serve

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/store"
	"op-ai-server-agent/internal/transfer"
	"runtime/debug"
	"strings"
)

// applyFillsLocked starts the fills not yet held. A fill is identified by
// its run and source. Called with s.mu held.
func (s *Service) applyFillsLocked(fills []transfer.MirrorFill) {
	ids := make([]string, len(fills))
	byID := map[string]transfer.MirrorFill{}
	for i, f := range fills {
		id := f.RunID + "\x00" + f.Source
		ids[i] = id
		if _, ok := byID[id]; !ok {
			byID[id] = f
		}
	}
	for _, id := range s.fills.sync(ids) {
		f := byID[id]
		ctx, cancel := context.WithCancel(s.ctx)
		j := &job[transfer.MirrorFillResult]{cancel: cancel, result: transfer.MirrorFillResult{RunID: f.RunID, Source: f.Source, State: stateRunning}}
		s.fills.byID[id] = j
		sv := s.cfg.Load().sources[f.Source]
		s.goLocked(func() {
			defer cancel()
			s.runFill(ctx, id, j, f, sv)
		})
	}
}

// holderSteps are the source's adapter over the holder: plain reads a
// stored project page locally when it is fresh; refetch always re-takes the
// page from the holder, for a path the local page does not list (the holder
// may list files newer than a fresh local page).
type holderSteps struct {
	plain, refetch http.Handler
}

// runFill takes each path of f: already stored → done; else from the holder
// through the source's adapter (so its hash checks apply); else from the
// upstream when internet is on; else failed. Progress goes to the report.
func (s *Service) runFill(ctx context.Context, id string, j *job[transfer.MirrorFillResult], f transfer.MirrorFill, sv *served) {
	res := j.result
	update := func() {
		s.mu.Lock()
		s.fills.set(id, j, res)
		s.mu.Unlock()
	}
	if sv == nil {
		res.State, res.Code, res.Failed = stateFailed, codeSourceUnknown, len(f.Paths)
		update()
		return
	}
	var holder *holderSteps
	if f.Holder.Host != "" && f.Holder.Port > 0 {
		// The peer key is read per request: a document may rotate it while
		// the fill runs. A key may carry a query (a Hugging Face tree page):
		// it is split off at the first "?" and sent as the query.
		get := func(ctx context.Context, src mirror.Source, key string, h http.Header) (*http.Response, error) {
			p, rawQuery, _ := strings.Cut(key, "?")
			return s.peers.do(ctx, f.Holder, http.MethodGet, mirrorPath(src.Name, p), rawQuery, h, s.cfg.Load().peerKey)
		}
		env := func(refetch bool) mirror.Env {
			return mirror.Env{Source: sv.src, Cache: mirror.NewPeerCache(s.st, get, refetch), Origin: store.OriginPrefill}
		}
		holder = &holderSteps{plain: sv.adapter.Handler(env(false)), refetch: sv.adapter.Handler(env(true))}
	}
	for _, p := range f.Paths {
		if ctx.Err() != nil {
			return // the fill left the document or the service closes
		}
		if s.fillPath(ctx, sv, holder, p) {
			res.Done++
		} else {
			res.Failed++
		}
		update()
	}
	res.State = stateDone
	update()
}

// fillPath stores one path of sv and reports whether it is stored. The
// holder is skipped while the document carries no peer key. A stored
// metadata document (a Hugging Face revision or tree page) is re-taken from
// the holder, so the fill replicates the holder's copy; without a holder, or
// when the holder fails, the local copy counts.
func (s *Service) fillPath(ctx context.Context, sv *served, holder *holderSteps, p string) bool {
	name := sv.src.Name
	useHolder := holder != nil && s.cfg.Load().peerKey != ""
	if e, ok := s.st.Lookup(name, p); ok {
		if e.Kind == store.KindMeta && useHolder {
			if st, _ := s.fetchThrough(ctx, holder.refetch, p); st != http.StatusOK {
				s.log.Debug("mirror: refreshing a stored document from the holder failed; keeping the local copy", "source", name, "status", st)
			}
		}
		return s.stored(name, p)
	}
	if useHolder {
		status, missOffline := s.fetchThrough(ctx, holder.plain, p)
		if status == http.StatusOK && s.stored(name, p) {
			return true
		}
		// A plain 404 is "not listed": retry once with the holder's page.
		if status == http.StatusNotFound && !missOffline {
			if st, _ := s.fetchThrough(ctx, holder.refetch, p); st == http.StatusOK && s.stored(name, p) {
				return true
			}
		}
	}
	if !s.effectiveInternet() {
		return false
	}
	status, _ := s.fetchThrough(ctx, sv.prefill, p)
	return status == http.StatusOK && s.stored(name, p)
}

// stored reports whether key is in the store, marking it prefill (a fill is
// part of a prefill run).
func (s *Service) stored(source, key string) bool {
	if _, ok := s.st.Lookup(source, key); !ok {
		return false
	}
	s.markPrefill(source, key)
	return true
}

// markPrefill marks key as prefill: a path a prefill run reported or a fill
// took is part of a prefill, whether it was fetched for it or already
// stored on demand. A key no longer stored is skipped.
func (s *Service) markPrefill(source, key string) {
	if err := s.st.MarkOrigin(source, key, store.OriginPrefill); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.log.Debug("mirror: marking an entry as prefill failed", "source", source, "error", err)
	}
}

// fetchThrough runs a GET of path on an adapter handler, discarding the
// body, and returns the answer's status (0 when the handler aborted -- a
// hash mismatch after the first byte -- or panicked) and whether it was a
// miss offline. A path may carry a query, split off at the first "?".
func (s *Service) fetchThrough(ctx context.Context, h http.Handler, path string) (status int, missOffline bool) {
	p, rawQuery, _ := strings.Cut(path, "?")
	target := (&url.URL{Path: "/" + p}).EscapedPath()
	if rawQuery != "" {
		target += "?" + rawQuery
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, http.NoBody)
	if err != nil {
		return 0, false
	}
	w := &discardWriter{header: http.Header{}}
	defer func() {
		if p := recover(); p != nil {
			if p != http.ErrAbortHandler {
				s.log.Error("mirror: adapter panicked during a fill", "panic", panicText(p), "stack", string(debug.Stack()))
			}
			status, missOffline = 0, false
		}
	}()
	h.ServeHTTP(w, req)
	return w.status, w.header.Get(mirror.HeaderMirror) == mirror.MissOffline
}

func panicText(p any) string {
	if e, ok := p.(error); ok {
		return e.Error()
	}
	return "non-error panic"
}

// discardWriter is the ResponseWriter of a fill: it keeps the status and
// drops the body.
type discardWriter struct {
	header http.Header
	status int
}

func (d *discardWriter) Header() http.Header { return d.header }

func (d *discardWriter) WriteHeader(code int) {
	if d.status == 0 {
		d.status = code
	}
}

func (d *discardWriter) Write(b []byte) (int, error) {
	if d.status == 0 {
		d.status = http.StatusOK
	}
	return len(b), nil
}
