// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package serve

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/huggingface"
	"op-ai-server-agent/internal/mirror/store"
	"op-ai-server-agent/internal/transfer"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const (
	hfSHA  = "4b2c8f0e1d3a5b6c7d8e9f0a1b2c3d4e5f607182"
	hfSHA2 = "9f8e7d6c5b4a39281706f5e4d3c2b1a098765432"
	// tokenizer is a file whose git blob id is tokenizerOID.
	tokenizer    = "{\"version\":\"1.0\"}\n"
	tokenizerOID = "3ea0a492fb0f6f7f1da8b5bf9000c427b901c81f"
)

// hfHolder is a peer mirror server serving the "hf" source.
type hfHolder struct {
	srv *httptest.Server
	mu  sync.Mutex
	got []string // escaped path?query of every request
}

func newHFHolder(t *testing.T, routes map[string]func(w http.ResponseWriter)) *hfHolder {
	t.Helper()
	h := &hfHolder{}
	h.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The escaped path: a query escaped into the path (%3F) must not
		// pass for a query.
		k := r.URL.EscapedPath()
		if r.URL.RawQuery != "" {
			k += "?" + r.URL.RawQuery
		}
		h.mu.Lock()
		h.got = append(h.got, k)
		h.mu.Unlock()
		if f := routes[k]; f != nil {
			f(w)
			return
		}
		w.Header().Set(mirror.HeaderMirror, mirror.MissOffline)
		http.NotFound(w, r)
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *hfHolder) requests() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.got...)
}

func jsonReply(body string, header ...string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		for i := 0; i+1 < len(header); i += 2 {
			w.Header().Set(header[i], header[i+1])
		}
		_, _ = io.WriteString(w, body)
	}
}

// hfSection is an offline serving section for the "hf" source with one
// fill of paths from holder.
func hfSection(t *testing.T, holder *httptest.Server, paths ...string) *transfer.MirrorServeSection {
	t.Helper()
	host, port, err := net.SplitHostPort(holder.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	p, _ := strconv.Atoi(port)
	return &transfer.MirrorServeSection{
		Retention: transfer.MirrorRetention{Mode: "keep"},
		Sources: []transfer.MirrorSourceSpec{{
			Name: "hf", Type: "huggingface",
			Config:        map[string]string{huggingface.BaseURLField: "https://huggingface.co"},
			RedirectHosts: []string{"*.hf.co"},
		}},
		Keys:    []transfer.MirrorKeyGrant{grant(aiKey, "ai", "hf")},
		PeerKey: peerSecret,
		Fills: []transfer.MirrorFill{{
			RunID: "run-hf", Source: "hf",
			Holder: transfer.MirrorEndpoint{ServerID: "holder-1", Host: host, Port: p, TLS: true, ServerName: "example.com"},
			Paths:  paths,
		}},
	}
}

func newHFSvc(t *testing.T, holder *httptest.Server) *svcEnv {
	t.Helper()
	return newSvc(t, func(o *Options) {
		o.Adapters = []mirror.Adapter{huggingface.New()}
		o.PeerTLS = peerTLS(holder)
	})
}

func (e *svcEnv) body(t *testing.T, source, key string) string {
	t.Helper()
	ent, ok := e.s.st.Lookup(source, key)
	if !ok {
		t.Fatalf("%s not stored", key)
	}
	b, err := e.s.st.OpenBlob(ent)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	out, err := io.ReadAll(b)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// TestFillPathWithQuery: a fill path with a query reaches the holder with
// that query and is stored under the whole path.
func TestFillPathWithQuery(t *testing.T) {
	treePath := "/v1/mirror/hf/api/models/org/m/tree/" + hfSHA
	holder := newHFHolder(t, map[string]func(http.ResponseWriter){
		treePath + "?expand=false&recursive=true": jsonReply(`[{"type":"file","oid":"` + tokenizerOID + `","size":18,"path":"tokenizer.json"}]`),
	})
	e := newHFSvc(t, holder.srv)
	key := huggingface.TreeKey("models", "org/m", hfSHA, "", huggingface.TreeQuery{Recursive: true})
	if key != "api/models/org/m/tree/"+hfSHA+"?expand=false&recursive=true" {
		t.Fatalf("key %q", key)
	}
	e.s.Apply(docOf(hfSection(t, holder.srv, key)))
	r := waitReport(t, e.s, fillDone("run-hf"))
	if f := fillOf(r, "run-hf"); f.State != "done" || f.Done != 1 || f.Failed != 0 {
		t.Fatalf("fill result %+v", f)
	}
	if got := e.body(t, "hf", key); !strings.Contains(got, "tokenizer.json") {
		t.Fatalf("stored page %q", got)
	}
	if got := holder.requests(); len(got) != 1 || got[0] != treePath+"?expand=false&recursive=true" {
		t.Fatalf("holder requests %q", got)
	}
}

// TestFillRefreshesMetaFromHolder: a stored revision document is replaced by
// the holder's copy instead of counting as done; without a holder it counts
// as done.
func TestFillRefreshesMetaFromHolder(t *testing.T) {
	revKey := huggingface.RevisionKey("models", "org/m", "main")
	holder := newHFHolder(t, map[string]func(http.ResponseWriter){
		"/v1/mirror/hf/" + revKey: jsonReply(`{"id":"org/m","sha":"` + hfSHA2 + `"}`),
	})
	e := newHFSvc(t, holder.srv)
	empty := hfSection(t, holder.srv)
	empty.Fills = nil
	e.s.Apply(docOf(empty))
	w, err := e.s.st.Begin("hf", revKey, store.KindMeta)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(w, `{"id":"org/m","sha":"`+hfSHA+`"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Commit(map[string]string{"content-type": "application/json"}, store.OriginOnDemand, ""); err != nil {
		t.Fatal(err)
	}
	e.s.Apply(docOf(hfSection(t, holder.srv, revKey)))
	r := waitReport(t, e.s, fillDone("run-hf"))
	if f := fillOf(r, "run-hf"); f.State != "done" || f.Done != 1 || f.Failed != 0 {
		t.Fatalf("fill result %+v", f)
	}
	if got := e.body(t, "hf", revKey); !strings.Contains(got, hfSHA2) {
		t.Fatalf("stored revision %q, want the holder's copy", got)
	}
	if got := holder.requests(); len(got) != 1 || got[0] != "/v1/mirror/hf/"+revKey {
		t.Fatalf("holder requests %q", got)
	}

	// Without a holder a stored meta entry counts as done.
	m := hfSection(t, holder.srv, revKey)
	m.Fills[0].RunID, m.Fills[0].Holder = "run-local", transfer.MirrorEndpoint{}
	e.s.Apply(docOf(m))
	r = waitReport(t, e.s, fillDone("run-local"))
	if f := fillOf(r, "run-local"); f.State != "done" || f.Done != 1 || f.Failed != 0 {
		t.Fatalf("holderless fill result %+v", f)
	}
}

// TestPeerFillStoresTreePagesWithCursor: a fill of a resolve path takes the
// parent directory's pages from the holder, following its relative Link to
// the second page, and stores the file verified by its git blob id.
func TestPeerFillStoresTreePagesWithCursor(t *testing.T) {
	tree := "/v1/mirror/hf/api/models/org/m/tree/" + hfSHA
	file := "/v1/mirror/hf/org/m/resolve/" + hfSHA + "/tokenizer.json"
	holder := newHFHolder(t, map[string]func(http.ResponseWriter){
		tree + "?expand=false&recursive=false": jsonReply(`[{"type":"file","oid":"dc309e4e66c6cc0820fc24d3542435e0b94e9eb1","size":22,"path":"config.json"}]`,
			"Link", `<?cursor=abc&expand=false&recursive=false>; rel="next"`),
		tree + "?cursor=abc&expand=false&recursive=false": jsonReply(`[{"type":"file","oid":"` + tokenizerOID + `","size":18,"path":"tokenizer.json"}]`),
		file: func(w http.ResponseWriter) { _, _ = io.WriteString(w, tokenizer) },
	})
	e := newHFSvc(t, holder.srv)
	key := huggingface.ResolveKey("models", "org/m", hfSHA, "tokenizer.json")
	e.s.Apply(docOf(hfSection(t, holder.srv, key)))
	r := waitReport(t, e.s, fillDone("run-hf"))
	if f := fillOf(r, "run-hf"); f.State != "done" || f.Done != 1 || f.Failed != 0 {
		t.Fatalf("fill result %+v (holder saw %q)", f, holder.requests())
	}
	ent, ok := e.s.st.Lookup("hf", key)
	if !ok || ent.Unverified || ent.Size != int64(len(tokenizer)) || ent.Origin != store.OriginPrefill {
		t.Fatalf("file entry %+v %v", ent, ok)
	}
	for _, q := range []huggingface.TreeQuery{{}, {Cursor: "abc"}} {
		if _, ok := e.s.st.Lookup("hf", huggingface.TreeKey("models", "org/m", hfSHA, "", q)); !ok {
			t.Errorf("tree page %+v not stored", q)
		}
	}
	if n := e.up.total(); n != 0 {
		t.Errorf("upstream requests = %d", n)
	}
}
