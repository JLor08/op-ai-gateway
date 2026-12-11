// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/portal"
	"strings"
	"testing"
)

// fakePortalMirror records the mirror call a route reaches and answers with
// err; every other portal.API method hits the embedded nil interface.
type fakePortalMirror struct {
	portal.API
	calls []string
	err   error
}

func (f *fakePortalMirror) rec(format string, args ...any) error {
	f.calls = append(f.calls, fmt.Sprintf(format, args...))
	return f.err
}

func (f *fakePortalMirror) MirrorTypes(context.Context, auth.Token) ([]portal.MirrorTypeDTO, error) {
	return nil, f.rec("types")
}

func (f *fakePortalMirror) MirrorSources(context.Context, auth.Token) ([]portal.MirrorSourceDTO, error) {
	return []portal.MirrorSourceDTO{{ID: "msr_1"}}, f.rec("sources")
}

func (f *fakePortalMirror) CreateMirrorSource(_ context.Context, _ auth.Token, req portal.MirrorSourceRequest) (portal.MirrorSourceDTO, error) {
	return portal.MirrorSourceDTO{}, f.rec("create-source %s", req.Name)
}

func (f *fakePortalMirror) UpdateMirrorSource(_ context.Context, _ auth.Token, id string, req portal.MirrorSourceRequest) (portal.MirrorSourceDTO, error) {
	return portal.MirrorSourceDTO{}, f.rec("update-source %s %s", id, req.Name)
}

func (f *fakePortalMirror) DeleteMirrorSource(_ context.Context, _ auth.Token, id string) error {
	return f.rec("delete-source %s", id)
}

func (f *fakePortalMirror) MirrorProfiles(context.Context, auth.Token) ([]portal.MirrorProfileDTO, error) {
	return nil, f.rec("profiles")
}

func (f *fakePortalMirror) CreateMirrorProfile(_ context.Context, _ auth.Token, req portal.MirrorProfileRequest) (portal.MirrorProfileDTO, error) {
	return portal.MirrorProfileDTO{}, f.rec("create-profile %s", req.Name)
}

func (f *fakePortalMirror) UpdateMirrorProfile(_ context.Context, _ auth.Token, id string, req portal.MirrorProfileRequest) (portal.MirrorProfileDTO, error) {
	return portal.MirrorProfileDTO{}, f.rec("update-profile %s %s", id, req.Name)
}

func (f *fakePortalMirror) DeleteMirrorProfile(_ context.Context, _ auth.Token, id string) error {
	return f.rec("delete-profile %s", id)
}

func (f *fakePortalMirror) StartMirrorPrefill(_ context.Context, _ auth.Token, id string) (portal.MirrorPrefillRunDTO, error) {
	return portal.MirrorPrefillRunDTO{}, f.rec("start-prefill %s", id)
}

func (f *fakePortalMirror) MirrorPrefillRuns(_ context.Context, _ auth.Token, id string) ([]portal.MirrorPrefillRunDTO, error) {
	return nil, f.rec("prefill-runs %s", id)
}

func (f *fakePortalMirror) StorageMirror(_ context.Context, _ auth.Token, id string) (portal.StorageMirrorDTO, error) {
	return portal.StorageMirrorDTO{}, f.rec("storage-mirror %s", id)
}

func (f *fakePortalMirror) PutStorageMirror(_ context.Context, _ auth.Token, id string, req portal.StorageMirrorRequest) (portal.StorageMirrorDTO, error) {
	return portal.StorageMirrorDTO{}, f.rec("put-storage-mirror %s %s", id, req.Retention)
}

func (f *fakePortalMirror) DeleteMirrorCache(_ context.Context, _ auth.Token, id, source, prefix string, exact bool) (portal.MirrorCacheDeleteDTO, error) {
	return portal.MirrorCacheDeleteDTO{}, f.rec("cache-delete %s %s %q %t", id, source, prefix, exact)
}

func (f *fakePortalMirror) RequestMirrorCacheListing(_ context.Context, _ auth.Token, id string, req portal.MirrorCacheListRequest) (portal.MirrorCacheListingDTO, error) {
	return portal.MirrorCacheListingDTO{}, f.rec("cache-list %s %s %q %q %d", id, req.Source, req.Prefix, req.After, req.Limit)
}

func (f *fakePortalMirror) MirrorCacheListing(_ context.Context, _ auth.Token, id, listing string) (portal.MirrorCacheListingDTO, error) {
	return portal.MirrorCacheListingDTO{}, f.rec("cache-listing %s %s", id, listing)
}

func (f *fakePortalMirror) ServerMirror(_ context.Context, _ auth.Token, id string) (portal.ServerMirrorDTO, error) {
	return portal.ServerMirrorDTO{}, f.rec("server-mirror %s", id)
}

func (f *fakePortalMirror) PutServerMirror(_ context.Context, _ auth.Token, id string, req portal.ServerMirrorRequest) (portal.ServerMirrorDTO, error) {
	return portal.ServerMirrorDTO{}, f.rec("put-server-mirror %s %t", id, req.ContainerAccess)
}

func (f *fakePortalMirror) RotateServerMirrorKey(_ context.Context, _ auth.Token, id string) error {
	return f.rec("rotate-key %s", id)
}

func mirrorTestServer(fake *fakePortalMirror) *Server {
	srv := NewTestServer()
	srv.Portal = fake
	return srv
}

func TestPortalMirrorRoutes(t *testing.T) {
	cases := []struct {
		method, path, body string
		status             int
		call               string
	}{
		{http.MethodGet, "/api/portal/mirror/types", "", 200, "types"},
		{http.MethodGet, "/api/portal/mirror/sources", "", 200, "sources"},
		{http.MethodPost, "/api/portal/mirror/sources", `{"name":"pypi"}`, 201, "create-source pypi"},
		{http.MethodPut, "/api/portal/mirror/sources/msr_1", `{"name":"x"}`, 200, "update-source msr_1 x"},
		{http.MethodDelete, "/api/portal/mirror/sources/msr_1", "", 204, "delete-source msr_1"},
		{http.MethodGet, "/api/portal/mirror/profiles", "", 200, "profiles"},
		{http.MethodPost, "/api/portal/mirror/profiles", `{"name":"p"}`, 201, "create-profile p"},
		{http.MethodPut, "/api/portal/mirror/profiles/mpf_1", `{"name":"p"}`, 200, "update-profile mpf_1 p"},
		{http.MethodDelete, "/api/portal/mirror/profiles/mpf_1", "", 204, "delete-profile mpf_1"},
		{http.MethodGet, "/api/portal/mirror/profiles/mpf_1/prefill-runs", "", 200, "prefill-runs mpf_1"},
		{http.MethodPost, "/api/portal/mirror/profiles/mpf_1/prefill-runs", "", 202, "start-prefill mpf_1"},
		{http.MethodGet, "/api/portal/storage-servers/srv_1/mirror", "", 200, "storage-mirror srv_1"},
		{http.MethodPut, "/api/portal/storage-servers/srv_1/mirror", `{"retention":"keep"}`, 200, "put-storage-mirror srv_1 keep"},
		{http.MethodPost, "/api/portal/storage-servers/srv_1/mirror/cache-deletes", `{"source":"pypi","prefix":"a/"}`, 202, `cache-delete srv_1 pypi "a/" false`},
		{http.MethodPost, "/api/portal/storage-servers/srv_1/mirror/cache-deletes", `{"source":"pypi","prefix":"a/b.whl","exact":true}`, 202, `cache-delete srv_1 pypi "a/b.whl" true`},
		{http.MethodGet, "/api/portal/servers/srv_1/mirror", "", 200, "server-mirror srv_1"},
		{http.MethodPut, "/api/portal/servers/srv_1/mirror", `{"container_access":true}`, 200, "put-server-mirror srv_1 true"},
		{http.MethodPost, "/api/portal/servers/srv_1/mirror/rotate-key", "", 204, "rotate-key srv_1"},
	}
	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			fake := &fakePortalMirror{}
			rec := httptest.NewRecorder()
			mirrorTestServer(fake).ServeHTTP(rec, newJSONRequest(tc.method, tc.path, tc.body))
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, tc.status, rec.Body.String())
			}
			if len(fake.calls) != 1 || fake.calls[0] != tc.call {
				t.Fatalf("calls = %v, want [%s]", fake.calls, tc.call)
			}
		})
	}
}

func TestPortalMirrorListsAreWrappedInData(t *testing.T) {
	rec := httptest.NewRecorder()
	mirrorTestServer(&fakePortalMirror{}).ServeHTTP(rec, newJSONRequest(http.MethodGet, "/api/portal/mirror/sources", ""))
	if got := strings.TrimSpace(rec.Body.String()); !strings.HasPrefix(got, `{"data":[`) {
		t.Fatalf("body = %s, want a {\"data\":[...]} list", got)
	}
}

func TestPortalMirrorErrorRows(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{portal.ErrPrincipalForbidden, 403, portal.CodePrincipalForbidden},
		{portal.ErrServerNotFound, 404, portal.CodeServerNotFound},
		{portal.ErrStorageManageForbidden, 403, "storage.manage_forbidden"},
		{portal.ErrMirrorNotFound, 404, "mirror.not_found"},
		{portal.ErrMirrorNameTaken, 409, "mirror.name_taken"},
		{portal.ErrMirrorNameInvalid, 400, "mirror.name_invalid"},
		{portal.ErrMirrorTypeUnknown, 400, "mirror.type_unknown"},
		{portal.ErrMirrorConfigInvalid, 400, "mirror.config_invalid"},
		{portal.ErrMirrorProfileConflict, 400, "mirror.profile_conflict"},
		{portal.ErrMirrorProfilePrimary, 400, "mirror.profile_primary"},
		{portal.ErrMirrorProfileTargetInvalid, 400, "mirror.profile_target_invalid"},
		{portal.ErrMirrorSourceInUse, 409, "mirror.source_in_use"},
		{portal.ErrMirrorProfileInUse, 409, "mirror.profile_in_use"},
		{portal.ErrMirrorPrefillRunning, 409, "mirror.prefill_running"},
		{portal.ErrMirrorNoResolver, 409, "mirror.no_resolver"},
		{portal.ErrMirrorSecretKeyRequired, 409, "mirror.secret_key_required"},
		{portal.ErrMirrorNotAIServer, 409, "mirror.not_ai_server"},
		{portal.ErrMirrorNotStorageServer, 409, "mirror.not_storage_server"},
		{fmt.Errorf("wrapped: %w", portal.ErrMirrorNotFound), 404, "mirror.not_found"},
		{errors.New("boom"), 500, codeMirrorFailed},
	}
	for _, tc := range cases {
		t.Run(tc.code+" "+tc.err.Error(), func(t *testing.T) {
			rec := httptest.NewRecorder()
			mirrorTestServer(&fakePortalMirror{err: tc.err}).ServeHTTP(rec, newJSONRequest(http.MethodGet, "/api/portal/mirror/sources", ""))
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d", rec.Code, tc.status)
			}
			if got := errorBodyOf(t, rec); got != tc.code {
				t.Fatalf("code = %q, want %q", got, tc.code)
			}
		})
	}
}

func TestPortalMirrorMethodNotAllowed(t *testing.T) {
	cases := []struct{ method, path, allow string }{
		{http.MethodPost, "/api/portal/mirror/types", "GET"},
		{http.MethodDelete, "/api/portal/mirror/sources", "GET, POST"},
		{http.MethodGet, "/api/portal/mirror/sources/msr_1", "PUT, DELETE"},
		{http.MethodPatch, "/api/portal/mirror/profiles", "GET, POST"},
		{http.MethodGet, "/api/portal/mirror/profiles/mpf_1", "PUT, DELETE"},
		{http.MethodDelete, "/api/portal/mirror/profiles/mpf_1/prefill-runs", "GET, POST"},
		{http.MethodPost, "/api/portal/storage-servers/srv_1/mirror", "GET, PUT"},
		{http.MethodGet, "/api/portal/storage-servers/srv_1/mirror/cache-deletes", "POST"},
		{http.MethodPost, "/api/portal/servers/srv_1/mirror", "GET, PUT"},
		{http.MethodGet, "/api/portal/servers/srv_1/mirror/rotate-key", "POST"},
	}
	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			fake := &fakePortalMirror{}
			rec := httptest.NewRecorder()
			mirrorTestServer(fake).ServeHTTP(rec, newJSONRequest(tc.method, tc.path, ""))
			if rec.Code != http.StatusMethodNotAllowed {
				t.Fatalf("status = %d, want 405", rec.Code)
			}
			if got := rec.Header().Get("Allow"); got != tc.allow {
				t.Fatalf("Allow = %q, want %q", got, tc.allow)
			}
			if len(fake.calls) != 0 {
				t.Fatalf("service called: %v", fake.calls)
			}
		})
	}
}

func TestPortalMirrorBadRequests(t *testing.T) {
	srv := mirrorTestServer(&fakePortalMirror{})
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, newJSONRequest(http.MethodPost, "/api/portal/mirror/sources", `[]`))
	if rec.Code != http.StatusBadRequest || errorBodyOf(t, rec) != codeRequestInvalidJSON {
		t.Fatalf("bad body: status %d code %q", rec.Code, errorBodyOf(t, rec))
	}
	for _, path := range []string{"/api/portal/mirror/", "/api/portal/mirror/nope", "/api/portal/mirror/sources/a/b"} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, newJSONRequest(http.MethodGet, path, ""))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s: status = %d, want 404", path, rec.Code)
		}
	}
}

// TestPortalMirrorValidationDetailReachesTheBody: a 400 mirror refusal answers
// with the service's detail (the field, the entry index, the reference), not
// the row's generic text; a bare sentinel keeps the generic text.
func TestPortalMirrorValidationDetailReachesTheBody(t *testing.T) {
	cases := []struct {
		err  error
		code string
		want string
	}{
		{fmt.Errorf("%w: prefill entry 3 spec refused: direct reference", portal.ErrMirrorConfigInvalid), "mirror.config_invalid", "prefill entry 3 spec refused: direct reference"},
		{fmt.Errorf("%w: %w", portal.ErrMirrorProfileTargetInvalid, errors.New(`field "python_version": does not match the pattern`)), "mirror.profile_target_invalid", `field "python_version": does not match the pattern`},
		{fmt.Errorf("%w: %q", portal.ErrMirrorNameInvalid, "v1"), "mirror.name_invalid", `"v1"`},
		{fmt.Errorf("%w: %q", portal.ErrMirrorTypeUnknown, "apt"), "mirror.type_unknown", `"apt"`},
		{fmt.Errorf("%w: two sources of variant group %q", portal.ErrMirrorProfileConflict, "pytorch"), "mirror.profile_conflict", `two sources of variant group "pytorch"`},
		{fmt.Errorf("%w: 2 primary sources, want exactly one", portal.ErrMirrorProfilePrimary), "mirror.profile_primary", "2 primary sources, want exactly one"},
		{portal.ErrMirrorConfigInvalid, "mirror.config_invalid", "the mirror configuration is invalid"},
	}
	for _, tc := range cases {
		t.Run(tc.err.Error(), func(t *testing.T) {
			rec := httptest.NewRecorder()
			mirrorTestServer(&fakePortalMirror{err: tc.err}).ServeHTTP(rec, newJSONRequest(http.MethodPut, "/api/portal/mirror/profiles/mpf_1", `{"name":"p"}`))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", rec.Code)
			}
			var body struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("unmarshal: %v (%s)", err, rec.Body.String())
			}
			if body.Error.Code != tc.code || body.Error.Message != tc.want {
				t.Fatalf("error = %+v, want code %q message %q", body.Error, tc.code, tc.want)
			}
		})
	}
}

// TestPortalMirrorSourceRecheckNamesTheProfile: a source edit that breaks a
// profile holding the source is refused with the service's wrapped error
// (`profile "<name>": <sentinel>: <detail>`, as recheckSourceProfiles builds
// it); the HTTP answer keeps the profile's name with the detail and drops
// only the sentinel's text, which the code carries.
func TestPortalMirrorSourceRecheckNamesTheProfile(t *testing.T) {
	detail := fmt.Errorf("%w: more than 16 apt sources in one profile", portal.ErrMirrorProfileConflict)
	fake := &fakePortalMirror{err: fmt.Errorf("profile %q: %w", "gpu-hosts", detail)}
	rec := httptest.NewRecorder()
	mirrorTestServer(fake).ServeHTTP(rec, newJSONRequest(http.MethodPut, "/api/portal/mirror/sources/msr_1",
		`{"name":"debian","type":"apt","config":{"base_url":"https://deb.debian.org/debian"}}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v (%s)", err, rec.Body.String())
	}
	want := `profile "gpu-hosts": more than 16 apt sources in one profile`
	if body.Error.Code != "mirror.profile_conflict" || body.Error.Message != want {
		t.Fatalf("error = %+v, want code mirror.profile_conflict message %q", body.Error, want)
	}
}

// The cache listing routes: 202 for the request, 200 for the poll, 405 for
// any other method, and the three sentinels with their codes.
func TestPortalMirrorCacheListingEndpoints(t *testing.T) {
	const base = "/api/portal/storage-servers/srv_1/mirror/cache-listings"
	ok := []struct {
		method, path, body string
		status             int
		call               string
	}{
		{http.MethodPost, base, `{"source":"pypi","prefix":"a/","after":"a/b","limit":50}`, 202, `cache-list srv_1 pypi "a/" "a/b" 50`},
		{http.MethodGet, base + "/mcl_1", "", 200, "cache-listing srv_1 mcl_1"},
	}
	for _, tc := range ok {
		t.Run(tc.method, func(t *testing.T) {
			fake := &fakePortalMirror{}
			rec := httptest.NewRecorder()
			mirrorTestServer(fake).ServeHTTP(rec, newJSONRequest(tc.method, tc.path, tc.body))
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, tc.status, rec.Body.String())
			}
			if len(fake.calls) != 1 || fake.calls[0] != tc.call {
				t.Fatalf("calls = %v, want [%s]", fake.calls, tc.call)
			}
		})
	}
	notAllowed := []struct{ method, path, allow string }{
		{http.MethodGet, base, "POST"},
		{http.MethodDelete, base, "POST"},
		{http.MethodPost, base + "/mcl_1", "GET"},
		{http.MethodPut, base + "/mcl_1", "GET"},
	}
	for _, tc := range notAllowed {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			fake := &fakePortalMirror{}
			rec := httptest.NewRecorder()
			mirrorTestServer(fake).ServeHTTP(rec, newJSONRequest(tc.method, tc.path, ""))
			if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != tc.allow || len(fake.calls) != 0 {
				t.Fatalf("status = %d, Allow = %q, calls = %v", rec.Code, rec.Header().Get("Allow"), fake.calls)
			}
		})
	}
	errs := []struct {
		err    error
		status int
		code   string
	}{
		{portal.ErrMirrorCacheListUnsupported, 409, "mirror.cache_list_unsupported"},
		{portal.ErrMirrorCacheListLimit, 429, "mirror.cache_list_limit"},
		{portal.ErrMirrorCacheListExpired, 404, "mirror.cache_list_expired"},
		{fmt.Errorf("wrapped: %w", portal.ErrMirrorCacheListLimit), 429, "mirror.cache_list_limit"},
		{portal.ErrMirrorConfigInvalid, 400, "mirror.config_invalid"},
		{portal.ErrServerNotFound, 404, portal.CodeServerNotFound},
	}
	for _, tc := range errs {
		for _, req := range []struct{ method, path, body string }{{http.MethodPost, base, `{"source":"pypi"}`}, {http.MethodGet, base + "/mcl_1", ""}} {
			t.Run(tc.code+" "+req.method, func(t *testing.T) {
				rec := httptest.NewRecorder()
				mirrorTestServer(&fakePortalMirror{err: tc.err}).ServeHTTP(rec, newJSONRequest(req.method, req.path, req.body))
				if rec.Code != tc.status || errorBodyOf(t, rec) != tc.code {
					t.Fatalf("status = %d, code = %q; want %d %s", rec.Code, errorBodyOf(t, rec), tc.status, tc.code)
				}
			})
		}
	}
}
