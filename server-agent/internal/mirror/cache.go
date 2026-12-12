// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirror

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"op-ai-server-agent/internal/mirror/store"
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"
)

// ErrMissOffline: the item is not stored and effective internet is off.
// Adapters answer it with their native 404 plus X-OP-Mirror: miss-offline.
var ErrMissOffline = errors.New("mirror: not stored and internet access is off")

const (
	// idleTimeout ends an upstream body that sends nothing for this long, so
	// a stalled upstream cannot hold a flight forever.
	idleTimeout = 2 * time.Minute
	// maxMetaBytes bounds a metadata document read into memory.
	maxMetaBytes = 256 << 20
	copyBufSize  = 32 << 10

	// MetaContentType and metaETag are the metadata keys a stored entry keeps
	// of the upstream Content-Type and ETag headers; adapters read the
	// content type through the exported name.
	MetaContentType = "content-type"
	metaETag        = "etag"
	// MetaLink is the stored meta key of the upstream's (or a peer's) Link
	// header of a metadata document.
	MetaLink = "link"
)

// Stream is an artifact being served: a complete stored blob, or a download
// still in flight that the reader follows as it grows.
type Stream interface {
	io.ReadCloser
	// Size is the length in bytes, -1 when unknown.
	Size() int64
	ContentType() string
}

// Cache fetches, verifies and stores artifacts and metadata, one upstream
// fetch per artifact at a time.
//
// Locking: mu guards the flight maps and the flights' reference counts and
// is never held across I/O, a store call or another lock. A flight's own mu
// guards its download state and is never held across a store commit.
type Cache struct {
	st  *store.Store
	f   *Fetcher
	now func() time.Time
	// peer, when set, replaces the upstream: every key is taken from
	// another mirror server (NewPeerCache).
	peer PeerFunc
	// refetchMeta makes every metadata read fetch (peer caches only).
	refetchMeta bool
	// commitHook, when set (tests), runs just before an artifact commit.
	commitHook func(key string)

	mu          sync.Mutex
	flights     map[flightKey]*flight
	metaFlights map[flightKey]*metaFlight
}

type flightKey struct{ source, key string }

// flight is one running artifact download. refs and keep are guarded by
// Cache.mu; the rest by mu. changed is closed (and replaced) on every state
// change, so waiters select on it alongside their context.
type flight struct {
	key    flightKey
	cancel context.CancelFunc
	refs   int  // callers waiting for the start plus open streams
	keep   bool // finish the download even when no stream remains

	mu        sync.Mutex
	changed   chan struct{}
	w         *store.Writer // set once started
	size      int64         // Content-Length, -1 unknown
	ctype     string
	started   bool
	written   int64
	finishing bool        // the writer is being committed or aborted
	done      bool        // finished; the flight has left Cache.flights
	err       error       // set with done on failure
	entry     store.Entry // set with done on success

	// The rest is set by Artifact* before the flight starts and by lead
	// alone afterwards.
	lax        bool      // started by ArtifactUnverified: a checked call never joins it
	chk        Check     // what lead verifies against
	want       Check     // what the starting caller asked for; never changed
	gitHash    hash.Hash // git blob hasher, fed by copyBody; nil without GitBlobSHA1
	unverified bool      // commit the entry as unverified

	// prefill is set (under Cache.mu) when a prefill request joined: the
	// committed entry is marked prefill whatever origin started it, also
	// when that request left before the end (a prefill asked for it).
	prefill bool
}

// notify wakes every waiter. Called with fl.mu held.
func (fl *flight) notify() {
	close(fl.changed)
	fl.changed = make(chan struct{})
}

// NewCache returns a cache over st that fetches with f.
func NewCache(st *store.Store, f *Fetcher) *Cache {
	return &Cache{
		st: st, f: f, now: time.Now,
		flights:     map[flightKey]*flight{},
		metaFlights: map[flightKey]*metaFlight{},
	}
}

// PeerFunc fetches key (a path below /<source>/) of src from another mirror
// server's listener. It returns the server's answer as sent (any status);
// the caller owns the body. h carries the adapter's request headers.
type PeerFunc func(ctx context.Context, src Source, key string, h http.Header) (*http.Response, error)

// NewPeerCache returns a cache over st that takes every key from another
// mirror server through get instead of from src's upstream; it serves fills.
// The adapter runs unchanged on it, so artifacts are verified against the
// hash the adapter finds, as on any fetch; an artifact without a hash is
// refused (ErrIntegrityUnknown), so peer bytes are always verified.
// Metadata is stored as the peer served it -- already in its final,
// page-relative form -- so the adapter's transform is not run on it. With
// refetchMeta, every metadata read goes to the peer whatever the stored
// copy's age (the peer may list what a fresh local copy does not yet). A
// peer's miss offline (X-OP-Mirror: miss-offline) is a miss offline here.
// Effective internet does not apply: the peer is not the internet. A peer
// cache shares the store, not the flights, of the store's main cache; a race
// costs at most one duplicate fetch (the first artifact commit wins, a later
// meta commit replaces the page).
func NewPeerCache(st *store.Store, get PeerFunc, refetchMeta bool) *Cache {
	c := NewCache(st, NewFetcher(FetcherOptions{}))
	c.peer, c.refetchMeta = get, refetchMeta
	return c
}

// get requests key of src: from the peer when the cache has one (the
// upstream URL is unused), else from upstreamURL through the fetcher.
func (c *Cache) get(ctx context.Context, src Source, key, upstreamURL string, h http.Header) (*http.Response, error) {
	if c.peer == nil {
		return c.f.Get(ctx, src, upstreamURL, h)
	}
	resp, err := c.peer(ctx, src, key, h)
	if err != nil {
		if errors.Is(err, ErrUpstream) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %w", ErrUpstream, err)
	}
	if resp.StatusCode >= 500 {
		_ = resp.Body.Close()
		return nil, newStatusError(resp)
	}
	if resp.Header.Get(HeaderMirror) == MissOffline {
		// The peer's miss offline is ours too (not "not found").
		_ = resp.Body.Close()
		return nil, ErrOffline
	}
	return resp, nil
}

// ErrNoUpstream: Get on a peer cache, which has no upstream to ask.
var ErrNoUpstream = errors.New("mirror: cache has no upstream")

// Get requests rawURL of src from the upstream through the fetcher (no
// store, no flight); the caller owns the body. A peer cache has no upstream:
// it returns ErrNoUpstream and makes no request.
func (c *Cache) Get(ctx context.Context, src Source, rawURL string, h http.Header) (*http.Response, error) {
	if c.peer != nil {
		return nil, ErrNoUpstream
	}
	return c.f.Get(ctx, src, rawURL, h)
}

// putArtifact stores body as a KindArtifact entry after the SHA-256 check.
func (c *Cache) putArtifact(source, key string, body []byte, sha256Hex string, meta map[string]string, origin store.Origin) (store.Entry, error) {
	// An empty or malformed hash would skip the store's check: refuse it
	// before anything is written. The comparison is case-insensitive.
	if raw, err := hex.DecodeString(sha256Hex); err != nil || len(raw) != sha256.Size {
		return store.Entry{}, ErrIntegrityUnknown
	}
	sha256Hex = strings.ToLower(sha256Hex)
	w, err := c.st.Begin(source, key, store.KindArtifact)
	if err != nil {
		return store.Entry{}, err
	}
	if err := w.Expect(int64(len(body))); err != nil {
		w.Abort()
		return store.Entry{}, err
	}
	if _, err := w.Write(body); err != nil {
		w.Abort()
		return store.Entry{}, err
	}
	return w.Commit(meta, origin, sha256Hex)
}

// statusError is the StatusError of a non-200 answer to a request for src,
// marked OffBase when an upstream answer came from another host than the
// base host (a peer's answer is relayed as the peer gave it).
func (c *Cache) statusError(src Source, resp *http.Response) *StatusError {
	if c.peer == nil {
		return ResponseError(src, resp)
	}
	return newStatusError(resp)
}

// Artifact is ArtifactChecked with a SHA-256 check; an empty expectSHA256 is
// ErrIntegrityUnknown.
func (c *Cache) Artifact(ctx context.Context, src Source, key, upstreamURL, expectSHA256 string, origin store.Origin) (Stream, error) {
	return c.ArtifactChecked(ctx, src, key, upstreamURL, Check{SHA256: expectSHA256}, origin)
}

// ArtifactChecked returns the artifact stored under key, fetching it from
// upstreamURL on a miss and verifying it against chk (an empty Check is
// ErrIntegrityUnknown, on every cache). Concurrent misses share one fetch;
// every caller streams the bytes as they arrive. When the check fails, every
// open stream's final Read returns the error. The download runs under its
// own context and is cancelled only when no stream of it remains. ctx bounds
// the wait for the upstream answer and the reads of a stream that follows a
// download in flight. The caller must Close the stream.
//
// A hit of a verified entry is served without comparing. A hit of an
// unverified entry is compared with chk.SHA256 (or, with only GitBlobSHA1,
// with the blob's git id): equal marks it verified, different is
// ErrUnverifiedMismatch. A checked call never joins an unverified flight; it
// waits for it to end and looks again.
func (c *Cache) ArtifactChecked(ctx context.Context, src Source, key, upstreamURL string, chk Check, origin store.Origin) (Stream, error) {
	if !chk.valid() {
		return nil, ErrIntegrityUnknown
	}
	return c.artifact(ctx, src, key, upstreamURL, chk, false, origin)
}

// ArtifactUnverified is ArtifactChecked for content with no published hash:
// the source must allow it (Source.AllowUnverified, else ErrIntegrityUnknown
// and no request). Upstream bytes are stored as unverified entries. From a
// peer cache the answer must carry HeaderSHA256, which the body is verified
// against; the entry is unverified exactly when the answer carries
// HeaderUnverified "1". A stored entry is served as it is.
func (c *Cache) ArtifactUnverified(ctx context.Context, src Source, key, upstreamURL string, origin store.Origin) (Stream, error) {
	if !src.AllowUnverified {
		return nil, ErrIntegrityUnknown
	}
	return c.artifact(ctx, src, key, upstreamURL, Check{}, true, origin)
}

func (c *Cache) artifact(ctx context.Context, src Source, key, upstreamURL string, chk Check, lax bool, origin store.Origin) (Stream, error) {
	k := flightKey{src.Name, key}
	for attempt := 0; ; attempt++ {
		if s, ok, err := c.hit(ctx, src.Name, key, chk, lax, origin); err != nil || ok {
			return s, err
		}
		c.mu.Lock()
		fl := c.flights[k]
		if fl == nil && attempt == 0 {
			// A flight may have committed and left between the lookup and
			// here: look again (outside the lock) before fetching anew.
			c.mu.Unlock()
			continue
		}
		if fl != nil && !lax && (fl.lax || !sameCheck(fl.want, chk)) {
			c.mu.Unlock()
			if err := c.awaitFlight(ctx, fl); err != nil {
				return nil, err
			}
			continue
		}
		fl = c.takeFlight(fl, src, key, upstreamURL, chk, lax, origin)
		c.mu.Unlock()
		return c.join(ctx, fl)
	}
}

// takeFlight returns fl, or a flight it starts when fl is nil, with one
// more reference taken for a request of origin. A prefill request leaves
// the committed entry prefill, even when it cancels before the download
// ends: a prefill asked for it. The caller holds c.mu.
func (c *Cache) takeFlight(fl *flight, src Source, key, upstreamURL string, chk Check, lax bool, origin store.Origin) *flight {
	if fl == nil {
		k := flightKey{src.Name, key}
		lctx, cancel := context.WithCancel(context.Background())
		fl = &flight{key: k, cancel: cancel, changed: make(chan struct{}), size: -1, lax: lax, chk: chk, want: chk}
		c.flights[k] = fl
		go c.lead(lctx, fl, src, upstreamURL, origin)
	}
	fl.refs++
	fl.prefill = fl.prefill || origin == store.OriginPrefill
	return fl
}

// sameCheck reports whether two checks ask for the same content: a checked
// caller joins only a flight that verifies what it asked for.
func sameCheck(a, b Check) bool {
	return strings.EqualFold(a.SHA256, b.SHA256) && strings.EqualFold(a.GitBlobSHA1, b.GitBlobSHA1) && a.Size == b.Size && a.MaxSize == b.MaxSize
}

// awaitFlight waits until fl has ended, without taking a reference on it.
func (c *Cache) awaitFlight(ctx context.Context, fl *flight) error {
	for {
		fl.mu.Lock()
		done, ch := fl.done, fl.changed
		fl.mu.Unlock()
		if done {
			return nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// hit is openHit for a request of origin: a prefill request served from an
// on-demand entry marks it prefill (upgradeOrigin).
func (c *Cache) hit(ctx context.Context, source, key string, chk Check, lax bool, origin store.Origin) (Stream, bool, error) {
	s, ok, err := c.openHit(ctx, source, key, chk, lax)
	if e, isBlob := StreamEntry(s); ok && isBlob {
		c.upgradeOrigin(e, origin)
	}
	return s, ok, err
}

// openHit opens the stored blob of key, if there is one. A hit of an
// unverified entry on a checked call is compared with chk first (see
// ArtifactChecked); a mismatch is an error and nothing is opened.
func (c *Cache) openHit(ctx context.Context, source, key string, chk Check, lax bool) (Stream, bool, error) {
	e, ok := c.st.Lookup(source, key)
	if !ok {
		return nil, false, nil
	}
	b, err := c.st.OpenBlob(e)
	if err != nil {
		return nil, false, nil // evicted or replaced meanwhile: fetch
	}
	if e.Unverified && !lax {
		if err := c.verifyHeld(ctx, b, e, chk); err != nil {
			_ = b.Close()
			if errors.Is(err, store.ErrNotFound) {
				return nil, false, nil
			}
			return nil, false, err
		}
		e.Unverified = false
	}
	return newBlobStream(b, e), true, nil
}

// join waits until fl streams (or finished) and returns a stream of it. The
// caller holds one reference on fl, which join hands to the stream or
// releases. While the writer is being committed, join waits for the result
// and opens the blob.
func (c *Cache) join(ctx context.Context, fl *flight) (Stream, error) {
	fl.mu.Lock()
	for !fl.done && (!fl.started || fl.finishing) {
		ch := fl.changed
		fl.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			c.release(fl)
			return nil, ctx.Err()
		}
		fl.mu.Lock()
	}
	switch {
	case fl.done && fl.err != nil:
		err := fl.err
		fl.mu.Unlock()
		c.release(fl)
		return nil, err
	case fl.done:
		e := fl.entry
		fl.mu.Unlock()
		c.release(fl)
		b, err := c.st.OpenBlob(e)
		if err != nil {
			return nil, err
		}
		return newBlobStream(b, e), nil
	}
	// Started and not finishing: the writer is open, and stays open until
	// lead sets finishing, which needs fl.mu.
	f, err := fl.w.OpenReader()
	size, ctype := fl.size, fl.ctype
	fl.mu.Unlock()
	if err != nil {
		c.release(fl)
		return nil, err
	}
	return &tailStream{c: c, fl: fl, f: f, ctx: ctx, size: size, ctype: ctype}, nil
}

// release drops one reference on fl. The last one cancels a download still
// running (unless it is kept) and takes the flight out of the map, so a
// later request starts afresh instead of joining a cancelled fetch.
func (c *Cache) release(fl *flight) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if fl.refs--; fl.refs > 0 || fl.keep || c.flights[fl.key] != fl {
		return
	}
	fl.cancel()
	delete(c.flights, fl.key)
}

// keep makes fl finish its download even when no stream remains.
func (c *Cache) keep(fl *flight) {
	c.mu.Lock()
	fl.keep = true
	c.mu.Unlock()
}

// keepCommitting keeps fl in the map while it commits, even when its last
// stream closes meanwhile, so a request arriving during the commit waits for
// it instead of starting a second download. A flight that its last stream
// already took out of the map is put back, unless a new one replaced it.
func (c *Cache) keepCommitting(fl *flight) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fl.keep = true
	if c.flights[fl.key] == nil {
		c.flights[fl.key] = fl
	}
}

// lead runs the download of fl, then commits or aborts it outside fl.mu, so
// a slow commit (it fsyncs the whole file) blocks only this flight's
// waiters.
func (c *Cache) lead(ctx context.Context, fl *flight, src Source, upstreamURL string, origin store.Origin) {
	defer fl.cancel()
	if fl.chk.GitBlobSHA1 != "" {
		fl.gitHash = newGitBlobHash(fl.chk.Size)
	}
	w, err := c.download(ctx, fl, src, upstreamURL)
	if err == nil {
		c.keepCommitting(fl)
	}
	fl.mu.Lock()
	fl.finishing = true
	ctype, written := fl.ctype, fl.written
	fl.mu.Unlock()
	var entry store.Entry
	switch {
	case err != nil && w != nil:
		w.Abort()
	case err == nil:
		if c.commitHook != nil {
			c.commitHook(fl.key.key)
		}
		entry, err = c.commitFlight(fl, w, map[string]string{MetaContentType: ctype}, origin, written)
	}
	// Leave the map before reporting done: a caller that no longer finds
	// the flight finds the committed entry, or fetches again after a
	// failure.
	c.mu.Lock()
	if c.flights[fl.key] == fl {
		delete(c.flights, fl.key)
	}
	joinedPrefill := fl.prefill // no request joins once the flight left the map
	c.mu.Unlock()
	if err == nil && joinedPrefill {
		c.upgradeOrigin(entry, store.OriginPrefill)
	}
	fl.mu.Lock()
	fl.done, fl.err, fl.entry = true, err, entry
	fl.notify()
	fl.mu.Unlock()
}

// commitFlight verifies the git blob id (when asked for) and commits w, as an
// unverified entry when the flight is one.
func (c *Cache) commitFlight(fl *flight, w *store.Writer, meta map[string]string, origin store.Origin, written int64) (store.Entry, error) {
	if fl.gitHash != nil && (written != fl.chk.Size || !strings.EqualFold(hex.EncodeToString(fl.gitHash.Sum(nil)), fl.chk.GitBlobSHA1)) {
		w.Abort()
		return store.Entry{}, store.ErrIntegrity
	}
	if fl.unverified && fl.chk.SHA256 == "" {
		return w.CommitUnverified(meta, origin)
	}
	if fl.unverified {
		return w.CommitUnverifiedExpect(meta, origin, fl.chk.SHA256)
	}
	return w.Commit(meta, origin, fl.chk.SHA256)
}

// download fetches upstreamURL into a store writer, publishing progress on
// fl. It returns the writer (nil when none was begun) and the first error.
func (c *Cache) download(ctx context.Context, fl *flight, src Source, upstreamURL string) (*store.Writer, error) {
	resp, err := c.get(ctx, src, fl.key.key, upstreamURL, nil)
	if errors.Is(err, ErrOffline) {
		return nil, ErrMissOffline
	}
	if err != nil {
		return nil, err
	}
	body := newIdleBody(ctx, resp.Body)
	defer body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, c.statusError(src, resp)
	}
	if err := c.planCommit(fl, resp); err != nil {
		return nil, err
	}
	w, err := c.beginDownload(fl, resp)
	if err != nil {
		return w, err
	}
	return w, c.copyBody(fl, w, body)
}

// planCommit decides how fl's download is verified and committed. An
// unverified call upstream commits unverified; from a peer it takes the
// SHA-256 the answer states (HeaderSHA256, required) as the check and is
// unverified exactly when the peer says so.
func (c *Cache) planCommit(fl *flight, resp *http.Response) error {
	if !fl.lax {
		return nil
	}
	if c.peer == nil {
		fl.unverified = true
		return nil
	}
	sum := resp.Header.Get(HeaderSHA256)
	if len(sum) != sha256.Size*2 || !isLowerHex(sum) {
		return ErrIntegrityUnknown
	}
	fl.chk.SHA256 = sum
	fl.unverified = false
	if resp.Header.Get(HeaderUnverified) == "1" {
		fl.unverified = true
	}
	return nil
}

// beginDownload opens the store writer for fl, announces the expected size
// and publishes the response's headers to the followers. It returns the
// writer (nil when none was begun) and the first error.
func (c *Cache) beginDownload(fl *flight, resp *http.Response) (*store.Writer, error) {
	w, err := c.st.Begin(fl.key.source, fl.key.key, store.KindArtifact)
	if err != nil {
		return nil, err
	}
	if limit := fl.chk.MaxSize; limit > 0 && resp.ContentLength > limit {
		return w, fmt.Errorf("%w: body larger than %d bytes", ErrUpstream, limit)
	}
	if resp.ContentLength >= 0 {
		if err := w.Expect(resp.ContentLength); err != nil {
			return w, err
		}
	}
	fl.mu.Lock()
	fl.w, fl.size, fl.ctype, fl.started = w, resp.ContentLength, resp.Header.Get("Content-Type"), true
	fl.notify()
	fl.mu.Unlock()
	return w, nil
}

// copyBody copies body into w, publishing the written count on fl as it
// grows. It returns nil once body ended cleanly.
func (c *Cache) copyBody(fl *flight, w *store.Writer, body io.Reader) error {
	buf := make([]byte, copyBufSize)
	var copied int64
	for {
		n, rerr := body.Read(buf)
		copied += int64(n)
		if limit := fl.chk.MaxSize; limit > 0 && copied > limit {
			return fmt.Errorf("%w: body larger than %d bytes", ErrUpstream, limit)
		}
		if n > 0 {
			if werr := storeChunk(fl, w, buf[:n]); werr != nil {
				return werr
			}
		}
		if errors.Is(rerr, io.EOF) {
			return nil
		}
		if rerr != nil {
			return fmt.Errorf("%w: %w", ErrUpstream, rerr)
		}
	}
}

// storeChunk writes p to w, hashes it for a git blob check and publishes
// the grown written count on fl.
func storeChunk(fl *flight, w *store.Writer, p []byte) error {
	if _, err := w.Write(p); err != nil {
		return err
	}
	if fl.gitHash != nil {
		_, _ = fl.gitHash.Write(p)
	}
	fl.mu.Lock()
	fl.written += int64(len(p))
	fl.notify()
	fl.mu.Unlock()
	return nil
}

// Remove deletes exactly the entry key of src (no prefix match); a missing
// entry is not an error.
func (c *Cache) Remove(src Source, key string) error {
	_, _, err := c.st.Remove(src.Name, key)
	return err
}

// metaTransform turns a fetched metadata document into the body and the
// metadata that are stored.
type metaTransform = func(body []byte, resp *http.Response) ([]byte, map[string]string, error)

// metaRequest is one Meta call: what to fetch, how long a stored copy stays
// fresh, whether a stale copy may answer when the refresh fails, and the
// origin to record for a fetched document.
type metaRequest struct {
	src       Source
	key       string
	url       string
	h         http.Header
	ttl       time.Duration
	transform metaTransform
	staleOK   bool
	origin    store.Origin
}

// heldMeta is the stored copy of a metadata document, when there is one.
type heldMeta struct {
	entry store.Entry
	body  []byte
	ok    bool
}

// metaJob is what a metadata fetch needs: the request's source, key and
// URL, the headers to send, the copy held, the transform to apply and the
// origin of the request that started it.
type metaJob struct {
	src       Source
	key       string
	url       string
	hdr       http.Header
	held      heldMeta
	transform metaTransform
	origin    store.Origin
}

func (c *Cache) meta(ctx context.Context, r metaRequest) (store.Entry, []byte, error) {
	for attempt := 0; ; attempt++ {
		old, stale, haveOld := c.storedMeta(r.src.Name, r.key)
		if haveOld && c.Fresh(old, r.ttl) && !c.refetchMeta {
			c.upgradeOrigin(old, r.origin)
			return old, stale, nil
		}
		mf, again := c.joinMetaFlight(ctx, r, attempt, heldMeta{old, stale, haveOld})
		if again {
			continue
		}
		e, body, err := c.awaitMeta(ctx, mf)
		switch {
		case err == nil:
			c.upgradeOrigin(e, r.origin) // a fetch another request started
			return e, body, nil
		case r.staleOK && haveOld && ctx.Err() == nil:
			c.upgradeOrigin(old, r.origin)
			return old, stale, nil
		case errors.Is(err, ErrOffline):
			return store.Entry{}, nil, ErrMissOffline
		}
		return store.Entry{}, nil, err
	}
}

// joinMetaFlight returns the shared fetch of r's document with one more
// reference held by the caller, starting it when none runs. On the first
// attempt a shared refresh may have stored a fresh copy since the caller's
// read: joinMetaFlight then reports again (without a flight) so the caller
// reads the store once more.
func (c *Cache) joinMetaFlight(ctx context.Context, r metaRequest, attempt int, held heldMeta) (mf *metaFlight, again bool) {
	k := flightKey{r.src.Name, r.key}
	c.mu.Lock()
	mf = c.metaFlights[k]
	if mf == nil && attempt == 0 {
		// Look again (outside the lock) before fetching anew.
		c.mu.Unlock()
		if e, ok := c.st.Lookup(r.src.Name, r.key); ok && c.Fresh(e, r.ttl) && !c.refetchMeta {
			return nil, true
		}
		c.mu.Lock()
		mf = c.metaFlights[k]
	}
	if mf == nil {
		mf = c.startMetaFlight(ctx, k, r, held)
	}
	mf.refs++
	c.mu.Unlock()
	return mf, false
}

// startMetaFlight registers and launches the fetch of r's document. The
// caller holds c.mu.
func (c *Cache) startMetaFlight(ctx context.Context, k flightKey, r metaRequest, held heldMeta) *metaFlight {
	hdr := r.h.Clone()
	if hdr == nil {
		hdr = http.Header{}
	}
	if etag := held.entry.Meta[metaETag]; held.ok && etag != "" {
		hdr.Set("If-None-Match", etag)
	}
	fctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	mf := &metaFlight{key: k, cancel: cancel, done: make(chan struct{})}
	c.metaFlights[k] = mf
	go c.leadMeta(fctx, mf, metaJob{src: r.src, key: r.key, url: r.url, hdr: hdr, held: held, transform: r.transform, origin: r.origin})
	return mf
}

// awaitMeta waits for mf's result; when ctx ends first it drops the caller's
// reference and returns ctx's error.
func (c *Cache) awaitMeta(ctx context.Context, mf *metaFlight) (store.Entry, []byte, error) {
	select {
	case <-mf.done:
		return mf.entry, mf.body, mf.err
	case <-ctx.Done():
		c.releaseMeta(mf)
		return store.Entry{}, nil, ctx.Err()
	}
}

// metaFlight is one shared metadata fetch. refs is guarded by Cache.mu; the
// result fields are written before done is closed and read only after it.
type metaFlight struct {
	key    flightKey
	cancel context.CancelFunc
	done   chan struct{}
	refs   int

	entry store.Entry
	body  []byte
	err   error
}

// leadMeta runs the fetch of mf under its own context, which ends when the
// fetch does or when every caller left.
func (c *Cache) leadMeta(ctx context.Context, mf *metaFlight, job metaJob) {
	defer mf.cancel()
	mf.entry, mf.body, mf.err = c.refreshMeta(ctx, job)
	c.mu.Lock()
	if c.metaFlights[mf.key] == mf {
		delete(c.metaFlights, mf.key)
	}
	c.mu.Unlock()
	close(mf.done)
}

// releaseMeta drops a caller that stopped waiting. The last one cancels the
// fetch and takes it out of the map, so a later call starts afresh.
func (c *Cache) releaseMeta(mf *metaFlight) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if mf.refs--; mf.refs > 0 {
		return
	}
	select {
	case <-mf.done:
	default:
		mf.cancel()
		if c.metaFlights[mf.key] == mf {
			delete(c.metaFlights, mf.key)
		}
	}
}

// Fresh reports whether e is younger than ttl by the cache's clock, the test
// Meta applies. Adapters use it to tell a document Meta found fresh or just
// fetched from a stale copy served at any age.
func (c *Cache) Fresh(e store.Entry, ttl time.Duration) bool {
	return c.now().Sub(e.FetchedAt) < ttl
}

// held is Env.Held: the entry of key, its LastAccess touched by opening
// (not reading) its blob, an on-demand entry marked prefill for a prefill
// origin.
func (c *Cache) held(source, key string, origin store.Origin) (store.Entry, bool) {
	if c.refetchMeta {
		return store.Entry{}, false
	}
	e, ok := c.st.Lookup(source, key)
	if !ok {
		return store.Entry{}, false
	}
	b, err := c.st.OpenBlob(e)
	if err != nil {
		return store.Entry{}, false
	}
	_ = b.Close()
	c.upgradeOrigin(e, origin)
	return e, true
}

// storedMeta reads the stored document of key, if any.
func (c *Cache) storedMeta(source, key string) (store.Entry, []byte, bool) {
	e, ok := c.st.Lookup(source, key)
	if !ok {
		return store.Entry{}, nil, false
	}
	b, err := c.st.OpenBlob(e)
	if err != nil {
		return store.Entry{}, nil, false
	}
	defer b.Close()
	body, err := io.ReadAll(b)
	if err != nil {
		return store.Entry{}, nil, false
	}
	return e, body, true
}

// refreshMeta fetches the document and stores it; a 304 for a held copy
// re-stores that copy to renew its FetchedAt.
func (c *Cache) refreshMeta(ctx context.Context, job metaJob) (store.Entry, []byte, error) {
	src, key, transform := job.src, job.key, job.transform
	old, stale, haveOld := job.held.entry, job.held.body, job.held.ok
	resp, err := c.get(ctx, src, key, job.url, job.hdr)
	if err != nil {
		return store.Entry{}, nil, err
	}
	body := newIdleBody(ctx, resp.Body)
	defer body.Close()
	switch {
	case resp.StatusCode == http.StatusNotModified && haveOld:
		meta := old.Meta
		if etag := resp.Header.Get("ETag"); etag != "" {
			meta = cloneWith(meta, metaETag, etag)
		}
		e, err := c.putMeta(src.Name, key, stale, meta, job.metaOrigin())
		return e, stale, err
	case resp.StatusCode != http.StatusOK:
		return store.Entry{}, nil, c.statusError(src, resp)
	}
	raw, err := io.ReadAll(io.LimitReader(body, maxMetaBytes+1))
	if err != nil {
		return store.Entry{}, nil, fmt.Errorf("%w: %w", ErrUpstream, err)
	}
	if len(raw) > maxMetaBytes {
		return store.Entry{}, nil, fmt.Errorf("%w: metadata larger than %d bytes", ErrUpstream, maxMetaBytes)
	}
	meta := map[string]string{}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		meta[MetaContentType] = ct
	}
	if etag := resp.Header.Get("ETag"); etag != "" {
		meta[metaETag] = etag
	}
	if link := resp.Header.Get("Link"); link != "" {
		meta[MetaLink] = link
	}
	out := raw
	if transform != nil && c.peer == nil {
		var tm map[string]string
		if out, tm, err = c.runTransform(transform, raw, resp, src.Name, key); err != nil {
			return store.Entry{}, nil, err
		}
		for k, v := range tm {
			meta[k] = v
		}
	}
	e, err := c.putMeta(src.Name, key, out, meta, job.metaOrigin())
	return e, out, err
}

// metaOrigin is the origin a fetched (or 304-renewed) document is stored
// with: the request's when nothing is held or the held copy is on-demand,
// else the held copy's (a document a prefill fetched stays prefill).
func (job metaJob) metaOrigin() store.Origin {
	if job.held.ok && (job.origin == store.OriginOnDemand || job.held.entry.Origin != store.OriginOnDemand) {
		return job.held.entry.Origin
	}
	return job.origin
}

// upgradeOrigin marks e prefill (MarkPrefill) when a prefill request was
// served from it and it is on-demand: a copy stored on demand becomes part
// of the prefill that found it (a hit, a stale copy served, a fetch another
// request started).
func (c *Cache) upgradeOrigin(e store.Entry, origin store.Origin) {
	if origin == store.OriginPrefill && e.Origin == store.OriginOnDemand {
		c.MarkPrefill(e.Source, e.Key)
	}
}

// MarkPrefill is the one rule for making a stored entry part of a prefill:
// an on-demand entry becomes prefill, any other origin (prefill, sync) is
// kept (store.MarkPrefill). A key no longer stored is skipped; another
// failure is logged at debug.
func (c *Cache) MarkPrefill(source, key string) {
	if err := c.st.MarkPrefill(source, key); err != nil && !errors.Is(err, store.ErrNotFound) {
		c.f.log.Debug("mirror: marking an entry as prefill failed", "source", source, "error", err)
	}
}

// errTransformFailed: a metadata transform panicked. It has no mapping of
// its own, so WriteError answers it as an I/O failure (500).
var errTransformFailed = errors.New("mirror: metadata transform failed")

// runTransform calls transform, turning a panic into errTransformFailed so a
// malformed upstream document cannot crash the agent. The log carries the
// source, the key and a runtime error's text, never the upstream URL.
func (c *Cache) runTransform(transform func([]byte, *http.Response) ([]byte, map[string]string, error),
	raw []byte, resp *http.Response, source, key string,
) (out []byte, meta map[string]string, err error) {
	defer func() {
		p := recover()
		if p == nil {
			return
		}
		cause := fmt.Sprintf("%T", p)
		if re, ok := p.(runtime.Error); ok {
			cause = re.Error()
		}
		c.f.log.Error("mirror: metadata transform panicked", "source", source, "key", key, "panic", cause, "stack", string(debug.Stack()))
		out, meta, err = nil, nil, errTransformFailed
	}()
	return transform(raw, resp)
}

// putMeta stores body as the KindMeta entry of key.
func (c *Cache) putMeta(source, key string, body []byte, meta map[string]string, origin store.Origin) (store.Entry, error) {
	w, err := c.st.Begin(source, key, store.KindMeta)
	if err != nil {
		return store.Entry{}, err
	}
	if err := w.Expect(int64(len(body))); err != nil {
		w.Abort()
		return store.Entry{}, err
	}
	if _, err := w.Write(body); err != nil {
		w.Abort()
		return store.Entry{}, err
	}
	return w.Commit(meta, origin, "")
}

func cloneWith(m map[string]string, k, v string) map[string]string {
	out := make(map[string]string, len(m)+1)
	for mk, mv := range m {
		out[mk] = mv
	}
	out[k] = v
	return out
}

// blobStream is a complete stored artifact.
type blobStream struct {
	*store.Blob
	size  int64
	ctype string
	entry store.Entry
}

func newBlobStream(b *store.Blob, e store.Entry) *blobStream {
	return &blobStream{Blob: b, size: e.Size, ctype: e.Meta[MetaContentType], entry: e}
}

// StreamEntry returns the stored entry s serves: true for a complete stored
// blob, false while the download is still in flight.
func StreamEntry(s Stream) (store.Entry, bool) {
	if b, ok := s.(*blobStream); ok {
		return b.entry, true
	}
	return store.Entry{}, false
}

func (s *blobStream) Size() int64         { return s.size }
func (s *blobStream) ContentType() string { return s.ctype }

// tailStream follows a download in flight: it reads the temp file up to the
// bytes written so far and waits for more until the flight ends.
type tailStream struct {
	c    *Cache
	fl   *flight
	f    *os.File
	ctx  context.Context
	off  int64
	size int64

	ctype string
	once  sync.Once
}

func (s *tailStream) Size() int64         { return s.size }
func (s *tailStream) ContentType() string { return s.ctype }

// Read returns the next written bytes, io.EOF once the download committed,
// or the flight's error once it failed (even with bytes left unread).
func (s *tailStream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	var avail int64
	for {
		if err := s.ctx.Err(); err != nil {
			return 0, err
		}
		fl := s.fl
		fl.mu.Lock()
		avail = fl.written - s.off
		done, err, ch := fl.done, fl.err, fl.changed
		fl.mu.Unlock()
		switch {
		case done && err != nil:
			return 0, err
		case avail > 0:
		case done:
			return 0, io.EOF
		default:
			select {
			case <-ch:
			case <-s.ctx.Done():
			}
			continue
		}
		break
	}
	if int64(len(p)) > avail {
		p = p[:avail]
	}
	n, err := s.f.Read(p)
	s.off += int64(n)
	if n == 0 && err == nil {
		err = io.ErrUnexpectedEOF
	}
	if errors.Is(err, io.EOF) {
		if n > 0 {
			err = nil
		} else {
			err = io.ErrUnexpectedEOF // the file is shorter than written: never a clean end
		}
	}
	return n, err
}

// skipTo positions s at byte n of the download, waiting until n bytes have
// been written. It fails with the flight's error, or ctx's when it ends
// first.
func (s *tailStream) skipTo(n int64) error {
	for {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		fl := s.fl
		fl.mu.Lock()
		written, done, err, ch := fl.written, fl.done, fl.err, fl.changed
		fl.mu.Unlock()
		switch {
		case done && err != nil:
			return err
		case written >= n:
			if _, err := s.f.Seek(n, io.SeekStart); err != nil {
				return err
			}
			s.off = n
			return nil
		case done:
			return io.ErrUnexpectedEOF // shorter than n: never a clean answer
		}
		select {
		case <-ch:
		case <-s.ctx.Done():
		}
	}
}

// Close closes the reader and releases its reference on the flight. Only the
// first call does anything.
func (s *tailStream) Close() error {
	var err error
	s.once.Do(func() {
		err = s.f.Close()
		s.c.release(s.fl)
	})
	return err
}

// idleBody ends ctx's request when the body sends nothing for idleTimeout,
// and closes the body when ctx ends, so a cancelled download stops even with
// a transport that does not watch the context.
type idleBody struct {
	io.ReadCloser
	timer  *time.Timer
	stop   func() bool
	cancel context.CancelFunc
}

func newIdleBody(ctx context.Context, body io.ReadCloser) *idleBody {
	ictx, cancel := context.WithCancel(ctx)
	b := &idleBody{ReadCloser: body, cancel: cancel}
	b.timer = time.AfterFunc(idleTimeout, cancel)
	b.stop = context.AfterFunc(ictx, func() { _ = body.Close() })
	return b
}

func (b *idleBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.timer.Reset(idleTimeout)
	}
	return n, err
}

func (b *idleBody) Close() error {
	b.timer.Stop()
	b.stop()
	b.cancel()
	return b.ReadCloser.Close()
}
