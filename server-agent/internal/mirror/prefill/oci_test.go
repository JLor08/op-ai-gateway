// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package prefill

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/oci"
	"op-ai-server-agent/internal/mirror/store"
	"op-ai-server-agent/internal/transfer"
	"slices"
	"strings"
	"testing"
)

func sha(b string) string {
	s := sha256.Sum256([]byte(b))
	return "sha256:" + hex.EncodeToString(s[:])
}

const (
	ociIndexType = "application/vnd.oci.image.index.v1+json"
	ociImageType = "application/vnd.oci.image.manifest.v1+json"
)

// ociImage is the fixture image: an index of an attestation, an arm64 v8 and
// an amd64 manifest.
type ociImage struct {
	index, amd64, arm64    string // bodies
	indexD, amd64D, arm64D string // digests
	cfg, l1, l2            string // blob digests of the amd64 image
	armCfg, armLayer       string
	attestD                string
}

func newOCIImage() ociImage {
	im := ociImage{cfg: sha("cfg-amd64"), l1: sha("layer-1"), l2: sha("layer-2"), armCfg: sha("cfg-arm"), armLayer: sha("layer-arm")}
	manifest := func(cfg string, layers ...string) string {
		ls := make([]string, len(layers))
		for i, l := range layers {
			ls[i] = fmt.Sprintf(`{"mediaType":"x","digest":%q,"size":1}`, l)
		}
		return fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"digest":%q,"size":1},"layers":[%s]}`, ociImageType, cfg, strings.Join(ls, ","))
	}
	im.amd64, im.arm64 = manifest(im.cfg, im.l1, im.l2), manifest(im.armCfg, im.armLayer)
	im.amd64D, im.arm64D, im.attestD = sha(im.amd64), sha(im.arm64), sha("attestation")
	im.index = fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"manifests":[`+
		`{"digest":%q,"platform":{"os":"unknown","architecture":"unknown"},"annotations":{"vnd.docker.reference.type":"attestation-manifest"}},`+
		`{"digest":%q,"platform":{"os":"linux","architecture":"arm64","variant":"v8"}},`+
		`{"digest":%q,"platform":{"os":"linux","architecture":"amd64"}}]}`, ociIndexType, im.attestD, im.arm64D, im.amd64D)
	im.indexD = sha(im.index)
	return im
}

// serve registers the image on source src under name for tag.
func (im ociImage) serve(e *routed, src, name, tag string) {
	mk := func(ref string) string { return src + "/" + oci.ManifestKey(name, ref) }
	e.set(mk(tag), answer{header: map[string]string{"Content-Type": ociIndexType}, body: im.index})
	e.set(mk(im.indexD), answer{header: map[string]string{"Content-Type": ociIndexType}, body: im.index})
	e.set(mk(im.amd64D), answer{holder: "srv-b", header: map[string]string{"Content-Type": ociImageType}, body: im.amd64})
	e.set(mk(im.arm64D), answer{header: map[string]string{"Content-Type": ociImageType}, body: im.arm64})
	e.set(mk(im.attestD), answer{header: map[string]string{"Content-Type": ociImageType}, body: "{}"})
	for _, d := range []string{im.cfg, im.l1, im.l2, im.armCfg, im.armLayer} {
		e.set(src+"/"+oci.BlobKey(name, d), answer{body: "blob"})
	}
}

func ociSources() []transfer.MirrorRouteSource {
	return []transfer.MirrorRouteSource{
		{Name: "dockerhub", Type: "oci", Config: map[string]string{oci.BaseURLField: "https://registry-1.docker.io", oci.LibraryPrefixField: "true"}},
		{Name: "ghcr", Type: "oci", Config: map[string]string{oci.BaseURLField: "https://ghcr.io"}},
	}
}

func ociRun(target string, specs ...string) transfer.MirrorPrefillRun {
	pr := transfer.MirrorPrefillRun{RunID: "run-1", Target: map[string]string{}, Sources: ociSources()}
	if target != "" {
		pr.Target[oci.TargetPlatform] = target
	}
	for i, s := range specs {
		pr.Entries = append(pr.Entries, transfer.MirrorPrefillEntry{Index: i, Type: "oci", Spec: s})
	}
	return pr
}

func TestOCIEntryFetchesPlatformImage(t *testing.T) {
	im, e := newOCIImage(), newRouted(t)
	im.serve(e, "dockerhub", "library/ubuntu", "24.04")
	res, progress := run(t, newHTTPRunner(), ociRun("linux/amd64", "ubuntu:24.04"), e.base())
	if res.State != "done" || entryOf(t, res, 0).State != "ok" {
		t.Fatalf("result %+v", res)
	}
	m := func(ref string) string { return "dockerhub/" + oci.ManifestKey("library/ubuntu", ref) }
	b := func(d string) string { return "dockerhub/" + oci.BlobKey("library/ubuntu", d) }
	if got, want := e.requests(), []string{m("24.04"), m(im.amd64D), b(im.cfg), b(im.l1), b(im.l2)}; !slices.Equal(got, want) {
		t.Fatalf("requests %q, want %q", got, want)
	}
	k := func(ref string) string { return oci.ManifestKey("library/ubuntu", ref) }
	assertArtifacts(t, res.Artifacts, []transfer.MirrorArtifacts{
		// Grouped by holder, each group in report order.
		{Source: "dockerhub", Paths: []string{k("24.04"), k(im.indexD), oci.BlobKey("library/ubuntu", im.cfg), oci.BlobKey("library/ubuntu", im.l1), oci.BlobKey("library/ubuntu", im.l2)}},
		{Source: "dockerhub", HolderServerID: "srv-b", Paths: []string{k(im.amd64D)}},
	})
	// A report after each of the 3 blobs, then the entry's.
	if len(progress) != 4 {
		t.Fatalf("progress reports = %d, want 4", len(progress))
	}
	accept := e.header(t, m("24.04")).Get("Accept")
	if accept != strings.Join(oci.ManifestMediaTypes, ", ") {
		t.Fatalf("Accept = %q", accept)
	}
}

func TestOCIEntryArmVariant(t *testing.T) {
	for target, want := range map[string]string{"linux/arm64": "", "linux/arm64/v8": "", "linux/arm64/v7": codeNoPlatform, "linux/s390x": codeNoPlatform} {
		im, e := newOCIImage(), newRouted(t)
		im.serve(e, "dockerhub", "library/ubuntu", "24.04")
		res, _ := run(t, newHTTPRunner(), ociRun(target, "ubuntu:24.04"), e.base())
		if want != "" {
			wantCode(t, res, 0, want)
			continue
		}
		if entryOf(t, res, 0).State != "ok" || len(e.requestsWith("dockerhub/v2/library/ubuntu/manifests/"+im.arm64D)) != 1 {
			t.Fatalf("%s: result %+v requests %q", target, res, e.requests())
		}
	}
}

func TestOCIEntryDefaultsToAmd64(t *testing.T) {
	im, e := newOCIImage(), newRouted(t)
	im.serve(e, "dockerhub", "library/ubuntu", "24.04")
	run(t, newHTTPRunner(), ociRun("", "ubuntu:24.04"), e.base())
	if len(e.requestsWith("dockerhub/v2/library/ubuntu/manifests/"+im.amd64D)) != 1 {
		t.Fatalf("requests %q", e.requests())
	}
}

func TestOCIEntrySkipsAttestation(t *testing.T) {
	im, e := newOCIImage(), newRouted(t)
	im.serve(e, "dockerhub", "library/ubuntu", "24.04")
	// An attestation that claims linux/amd64 is still skipped.
	im.index = strings.Replace(im.index, `"os":"unknown","architecture":"unknown"`, `"os":"linux","architecture":"amd64"`, 1)
	e.set("dockerhub/v2/library/ubuntu/manifests/24.04", answer{header: map[string]string{"Content-Type": ociIndexType}, body: im.index})
	res, _ := run(t, newHTTPRunner(), ociRun("linux/amd64", "ubuntu:24.04"), e.base())
	if entryOf(t, res, 0).State != "ok" || len(e.requestsWith("dockerhub/v2/library/ubuntu/manifests/"+im.attestD)) != 0 ||
		len(e.requestsWith("dockerhub/v2/library/ubuntu/manifests/"+im.amd64D)) != 1 {
		t.Fatalf("result %+v requests %q", res, e.requests())
	}
}

func TestOCIEntrySourceByDomain(t *testing.T) {
	im, e := newOCIImage(), newRouted(t)
	im.serve(e, "ghcr", "org/img", "1")
	res, _ := run(t, newHTTPRunner(), ociRun("", "ghcr.io/org/img:1", "quay.io/x:1", "nvcr.io/nvidia/cuda:12"), e.base())
	if entryOf(t, res, 0).State != "ok" {
		t.Fatalf("ghcr entry %+v", entryOf(t, res, 0))
	}
	wantCode(t, res, 1, codeNoSource)
	wantCode(t, res, 2, codeNoSource)
	for _, r := range e.requests() {
		if !strings.HasPrefix(r, "ghcr/") {
			t.Fatalf("request %q outside ghcr", r)
		}
	}
	// Docker Hub's domains find the library_prefix source; none → no source.
	hub := ociRun("", "docker.io/library/ubuntu:24.04")
	hub.Sources = ociSources()[1:]
	res, _ = run(t, newHTTPRunner(), hub, e.base())
	wantCode(t, res, 0, codeNoSource)
}

func TestOCIEntryByDigest(t *testing.T) {
	im, e := newOCIImage(), newRouted(t)
	im.serve(e, "dockerhub", "library/ubuntu", "24.04")
	res, _ := run(t, newHTTPRunner(), ociRun("", "ubuntu@"+im.amd64D), e.base())
	if entryOf(t, res, 0).State != "ok" {
		t.Fatalf("result %+v", res)
	}
	m := func(ref string) string { return "dockerhub/" + oci.ManifestKey("library/ubuntu", ref) }
	if got := e.requestsWith("dockerhub/v2/library/ubuntu/manifests/"); !slices.Equal(got, []string{m(im.amd64D)}) {
		t.Fatalf("manifest requests %q", got)
	}
	k := oci.ManifestKey("library/ubuntu", im.amd64D)
	if g := res.Artifacts[0]; g.Paths[0] != k || len(g.Paths) != 1 {
		t.Fatalf("artifacts %+v", res.Artifacts)
	}
}

// realOCIError returns the body and status the real oci handler answers for
// a manifest whose upstream answers status (and, for 200, lies about its
// digest when liar).
func realOCIError(t *testing.T, status int, liar bool) (int, string) {
	t.Helper()
	st, err := store.Open(t.TempDir(), store.Options{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	rt := roundTrip(func(r *http.Request) *http.Response {
		h := http.Header{"Content-Type": {ociIndexType}}
		if liar {
			h.Set("Docker-Content-Digest", sha("other"))
		}
		return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(bytes.NewReader([]byte(`{"schemaVersion":2,"manifests":[]}`))), Request: r}
	})
	f := mirror.NewFetcher(mirror.FetcherOptions{Internet: func() bool { return true }, Transport: rt, Logger: slog.New(slog.DiscardHandler)})
	src := mirror.Source{Name: "hub", Type: "oci", BaseURLField: oci.BaseURLField, Config: map[string]string{oci.BaseURLField: "https://registry.example"}}
	h := oci.New().Handler(mirror.Env{Source: src, Cache: mirror.NewCache(st, f), Origin: store.OriginOnDemand})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/ubuntu/manifests/tag", http.NoBody))
	return rec.Code, rec.Body.String()
}

type roundTrip func(*http.Request) *http.Response

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r), nil }

func TestOCIEntryCodes(t *testing.T) {
	im := newOCIImage()
	for _, c := range []struct {
		name         string
		status       int
		upstream     int
		liar         bool
		code         string
		wantRequests int
	}{
		{"not found", 404, 404, false, codeNotFound, 1},
		{"unauthorized", 401, 401, false, codeAccessDenied, 1},
		{"denied", 403, 403, false, codeAccessDenied, 1},
		{"integrity", 502, 200, true, codeIntegrityFailed, 1},
	} {
		e := newRouted(t)
		im.serve(e, "dockerhub", "library/ubuntu", "24.04")
		status, body := realOCIError(t, c.upstream, c.liar)
		if status != c.status {
			t.Fatalf("%s: real handler answered %d: %s", c.name, status, body)
		}
		e.set("dockerhub/v2/library/ubuntu/manifests/24.04", answer{status: status, header: map[string]string{"Content-Type": "application/json"}, body: body})
		res, _ := run(t, newHTTPRunner(), ociRun("", "ubuntu:24.04"), e.base())
		wantCode(t, res, 0, c.code)
		if n := len(e.requests()); n != c.wantRequests {
			t.Fatalf("%s: %d requests %q", c.name, n, e.requests())
		}
	}
}

func TestOCIEntryMissOfflineIsUpstreamFailed(t *testing.T) {
	im, e := newOCIImage(), newRouted(t)
	im.serve(e, "dockerhub", "library/ubuntu", "24.04")
	e.set("dockerhub/v2/library/ubuntu/manifests/24.04", answer{status: 404, header: map[string]string{mirror.HeaderMirror: mirror.MissOffline}})
	res, _ := run(t, newHTTPRunner(), ociRun("", "ubuntu:24.04"), e.base())
	wantCode(t, res, 0, codeUpstreamFailed)
}

func TestOCIEntryBlobFailureTriesTheRest(t *testing.T) {
	im, e := newOCIImage(), newRouted(t)
	im.serve(e, "dockerhub", "library/ubuntu", "24.04")
	_, body := realOCIError(t, 200, true)
	e.set("dockerhub/"+oci.BlobKey("library/ubuntu", im.cfg), answer{status: 502, header: map[string]string{"Content-Type": "application/json"}, body: body})
	res, _ := run(t, newHTTPRunner(), ociRun("", "ubuntu:24.04"), e.base())
	wantCode(t, res, 0, codeIntegrityFailed)
	if len(e.requestsWith("dockerhub/v2/library/ubuntu/blobs/")) != 3 {
		t.Fatalf("requests %q", e.requests())
	}
	local := res.Artifacts[0].Paths // tag, index, two blobs
	if slices.Contains(local, oci.BlobKey("library/ubuntu", im.cfg)) || len(local) != 4 {
		t.Fatalf("artifacts %+v", res.Artifacts)
	}
}

func TestOCIEntrySpecInvalidAndBadManifests(t *testing.T) {
	im, e := newOCIImage(), newRouted(t)
	im.serve(e, "dockerhub", "library/ubuntu", "24.04")
	res, _ := run(t, newHTTPRunner(), ociRun("", "UPPER:1"), e.base())
	wantCode(t, res, 0, codeSpecInvalid)
	res, _ = run(t, newHTTPRunner(), ociRun("linux", "ubuntu:24.04"), e.base())
	wantCode(t, res, 0, codeResolveFailed)
	for name, body := range map[string]string{
		"unparsable": "<html>",
		"too large":  `{"schemaVersion":2,"pad":"` + strings.Repeat("x", 4<<20) + `"}`,
		"bad digest": `{"schemaVersion":2,"mediaType":"` + ociImageType + `","config":{"digest":"md5:1"},"layers":[]}`,
	} {
		e.set("dockerhub/v2/library/ubuntu/manifests/24.04", answer{body: body})
		res, _ = run(t, newHTTPRunner(), ociRun("", "ubuntu:24.04"), e.base())
		if got := entryOf(t, res, 0); got.Code != codeUpstreamFailed {
			t.Fatalf("%s: %+v", name, got)
		}
	}
}

func TestPrefillErrorCodeReadsOCIDetail(t *testing.T) {
	if got := errorCode(strings.NewReader(`{"errors":[{"code":"UNKNOWN","detail":{"mirror_code":"mirror.integrity_failed"}}]}`)); got != codeIntegrityFailed {
		t.Fatalf("code %q", got)
	}
	if got := errorCode(strings.NewReader(`{"errors":[]}`)); got != "" {
		t.Fatalf("code %q", got)
	}
}

func TestOCIEntryPlatformManifestTooLarge(t *testing.T) {
	im, e := newOCIImage(), newRouted(t)
	im.serve(e, "dockerhub", "library/ubuntu", "24.04")
	big := `{"schemaVersion":2,"pad":"` + strings.Repeat("x", 4<<20) + `"}`
	e.set("dockerhub/"+oci.ManifestKey("library/ubuntu", im.amd64D), answer{header: map[string]string{"Content-Type": ociImageType}, body: big})
	res, _ := run(t, newHTTPRunner(), ociRun("", "ubuntu:24.04"), e.base())
	wantCode(t, res, 0, codeUpstreamFailed)
	if len(e.requestsWith("dockerhub/v2/library/ubuntu/blobs/")) != 0 {
		t.Fatalf("blobs fetched: %q", e.requests())
	}
}

func TestOCIEntryCancelledDuringBlobsIsTheRunsCancel(t *testing.T) {
	im, e := newOCIImage(), newRouted(t)
	im.serve(e, "dockerhub", "library/ubuntu", "24.04")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	res := newHTTPRunner().Run(ctx, ociRun("", "ubuntu:24.04", "ubuntu:24.04"), e.base(), nil, func(transfer.MirrorPrefillResult) { cancel() })
	if res.State != "failed" || res.Code != "" || len(res.Entries) != 0 {
		t.Fatalf("cancelled run %+v", res)
	}
	if n := len(e.requestsWith("dockerhub/v2/library/ubuntu/blobs/")); n != 1 {
		t.Fatalf("%d blob requests after the cancel", n)
	}
}
