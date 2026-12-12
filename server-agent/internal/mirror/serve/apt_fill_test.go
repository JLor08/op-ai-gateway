// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package serve

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/apt"
	"op-ai-server-agent/internal/mirror/store"
	"op-ai-server-agent/internal/transfer"
	"strconv"
	"strings"
	"testing"
)

const (
	aptInRelease = "dists/noble/InRelease"
	aptDeb       = "pool/main/h/hello/hello_2.10-3_amd64.deb"
	aptDir       = "main/binary-amd64"
)

// aptArchive is a one-package archive: its Packages file, the InRelease
// listing it (with Acquire-By-Hash) and the package file.
type aptArchive struct {
	deb, packages, inRelease []byte
	indexKey                 string // the Packages file's by-hash key
}

func newAptArchive(deb string) aptArchive {
	a := aptArchive{deb: []byte(deb)}
	a.packages = fmt.Appendf(nil, "Package: hello\nFilename: %s\nSize: %d\nSHA256: %s\n", aptDeb, len(a.deb), hexSum(a.deb))
	a.indexKey = apt.ByHashKey("noble", aptDir, hexSum(a.packages))
	a.inRelease = fmt.Appendf(nil, "-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA512\n\n"+
		"Suite: noble\nAcquire-By-Hash: yes\nSHA256:\n %s %d %s/Packages\n"+
		"-----BEGIN PGP SIGNATURE-----\n\nfake\n-----END PGP SIGNATURE-----\n",
		hexSum(a.packages), len(a.packages), aptDir)
	return a
}

// newAptHolder is a peer mirror server serving the archive of the "ubuntu"
// source; any other path is a miss-offline 404.
func newAptHolder(t *testing.T, a aptArchive) *hfHolder {
	t.Helper()
	reply := func(b []byte) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { _, _ = w.Write(b) }
	}
	return newHFHolder(t, map[string]func(http.ResponseWriter){
		"/v1/mirror/ubuntu/" + aptInRelease: reply(a.inRelease),
		"/v1/mirror/ubuntu/" + a.indexKey:   reply(a.packages),
		"/v1/mirror/ubuntu/" + aptDeb:       reply(a.deb),
	})
}

// aptSection is an offline serving section for the "ubuntu" apt source
// with one fill of paths from holder.
func aptSection(t *testing.T, holder *httptest.Server, paths ...string) *transfer.MirrorServeSection {
	t.Helper()
	host, port, err := net.SplitHostPort(holder.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	p, _ := strconv.Atoi(port)
	return &transfer.MirrorServeSection{
		Retention: transfer.MirrorRetention{Mode: "keep"},
		Sources: []transfer.MirrorSourceSpec{{
			Name: "ubuntu", Type: "apt",
			Config: map[string]string{
				apt.BaseURLField: "https://archive.ubuntu.com/ubuntu/", apt.SuiteSuffixesField: "", apt.ComponentsField: "main",
			},
			RedirectHosts: []string{},
		}},
		Keys:    []transfer.MirrorKeyGrant{grant(aiKey, "ai", "ubuntu")},
		PeerKey: peerSecret,
		Fills: []transfer.MirrorFill{{
			RunID: "run-apt", Source: "ubuntu",
			Holder: transfer.MirrorEndpoint{ServerID: "holder-1", Host: host, Port: p, TLS: true, ServerName: "example.com"},
			Paths:  paths,
		}},
	}
}

func newAptSvc(t *testing.T, holder *httptest.Server) *svcEnv {
	t.Helper()
	return newSvc(t, func(o *Options) {
		o.Adapters = []mirror.Adapter{apt.New()}
		o.PeerTLS = peerTLS(holder)
	})
}

// TestFillAptFromHolder: a fill of an apt run's records -- the InRelease,
// the Packages file's by-hash key, the package file, in request order --
// takes all three from the holder; the index is verified against the
// release and the package file against the Packages SHA256.
func TestFillAptFromHolder(t *testing.T) {
	a := newAptArchive("hello-deb-v1")
	holder := newAptHolder(t, a)
	e := newAptSvc(t, holder.srv)
	e.s.Apply(docOf(aptSection(t, holder.srv, aptInRelease, a.indexKey, aptDeb)))
	r := waitReport(t, e.s, fillDone("run-apt"))
	if f := fillOf(r, "run-apt"); f.State != "done" || f.Done != 3 || f.Failed != 0 {
		t.Fatalf("fill result %+v (holder saw %q)", f, holder.requests())
	}
	if got := e.body(t, "ubuntu", aptInRelease); got != string(a.inRelease) {
		t.Fatalf("stored InRelease %q", got)
	}
	for key, body := range map[string][]byte{a.indexKey: a.packages, aptDeb: a.deb} {
		ent, ok := e.s.st.Lookup("ubuntu", key)
		if !ok || ent.Unverified || ent.SHA256 != hexSum(body) || ent.Origin != store.OriginPrefill {
			t.Fatalf("entry %s: %+v %v", key, ent, ok)
		}
	}
	want := []string{"/v1/mirror/ubuntu/" + aptInRelease, "/v1/mirror/ubuntu/" + a.indexKey, "/v1/mirror/ubuntu/" + aptDeb}
	if got := holder.requests(); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("holder requests %q, want %q", got, want)
	}
	if n := e.up.total(); n != 0 {
		t.Errorf("upstream requests = %d", n)
	}
}

// TestFillAptReplacesOlderInRelease: a server holding an older InRelease
// (listing another Packages file) re-takes the holder's, so the fill's
// index key is listed and the package file verified.
func TestFillAptReplacesOlderInRelease(t *testing.T) {
	a := newAptArchive("hello-deb-v2")
	holder := newAptHolder(t, a)
	e := newAptSvc(t, holder.srv)
	empty := aptSection(t, holder.srv)
	empty.Fills = nil
	e.s.Apply(docOf(empty))
	old := newAptArchive("hello-deb-v1")
	w, err := e.s.st.Begin("ubuntu", aptInRelease, store.KindMeta)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(old.inRelease); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Commit(nil, store.OriginOnDemand, ""); err != nil {
		t.Fatal(err)
	}
	e.s.Apply(docOf(aptSection(t, holder.srv, aptInRelease, a.indexKey, aptDeb)))
	r := waitReport(t, e.s, fillDone("run-apt"))
	if f := fillOf(r, "run-apt"); f.State != "done" || f.Done != 3 || f.Failed != 0 {
		t.Fatalf("fill result %+v (holder saw %q)", f, holder.requests())
	}
	if got := e.body(t, "ubuntu", aptInRelease); got != string(a.inRelease) {
		t.Fatalf("stored InRelease is not the holder's: %q", got)
	}
	if got := e.body(t, "ubuntu", aptDeb); got != string(a.deb) {
		t.Fatalf("stored package file %q", got)
	}
}

// TestFillAptRejectsTamperedPackage: a holder's package file that does not
// match the Packages SHA256 fails its path and is not stored.
func TestFillAptRejectsTamperedPackage(t *testing.T) {
	a := newAptArchive("hello-deb-v1")
	tampered := a
	tampered.deb = []byte("hello-deb-vX")
	holder := newAptHolder(t, tampered)
	e := newAptSvc(t, holder.srv)
	e.s.Apply(docOf(aptSection(t, holder.srv, aptInRelease, a.indexKey, aptDeb)))
	r := waitReport(t, e.s, fillDone("run-apt"))
	if f := fillOf(r, "run-apt"); f.State != "done" || f.Done != 2 || f.Failed != 1 {
		t.Fatalf("fill result %+v (holder saw %q)", f, holder.requests())
	}
	if _, ok := e.s.st.Lookup("ubuntu", aptDeb); ok {
		t.Fatal("tampered package file stored")
	}
}

// TestFillAptPoolNeedsItsIndexFirst pins the ordering contract the apt fill
// rests on: a package file is verified against a Packages file the server
// already holds, so a pool path placed before its release and index (not
// the request order a run records) fails offline instead of being stored
// unverified; the release and index that follow are still stored.
func TestFillAptPoolNeedsItsIndexFirst(t *testing.T) {
	a := newAptArchive("hello-deb-v1")
	holder := newAptHolder(t, a)
	e := newAptSvc(t, holder.srv)
	e.s.Apply(docOf(aptSection(t, holder.srv, aptDeb, aptInRelease, a.indexKey)))
	r := waitReport(t, e.s, fillDone("run-apt"))
	if f := fillOf(r, "run-apt"); f.State != "done" || f.Done != 2 || f.Failed != 1 {
		t.Fatalf("fill result %+v (holder saw %q)", f, holder.requests())
	}
	if _, ok := e.s.st.Lookup("ubuntu", aptDeb); ok {
		t.Fatal("a package file was stored without a Packages listing")
	}
	for _, got := range holder.requests() {
		if strings.HasSuffix(got, aptDeb) {
			t.Fatalf("the holder was asked for the package file before its listing: %q", holder.requests())
		}
	}
}
