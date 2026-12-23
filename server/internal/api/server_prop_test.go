package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// A mutating call reaches the handler only with a JSON content type, or
// with no body and an X-Requested-With header: both force a CORS preflight,
// so no cross site form or simple request passes, with a body or without.
func TestPropJSONOnlyGuardsMutations(t *testing.T) {
	reached := false
	h := jsonOnly(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	rapid.Check(t, func(t *rapid.T) {
		method := rapid.SampledFrom([]string{"POST", "PUT", "PATCH", "DELETE", "GET", "HEAD", "OPTIONS"}).Draw(t, "method")
		ctype := rapid.SampledFrom([]string{"", "text/plain", "text/plain; charset=utf-8", "multipart/form-data; boundary=x",
			"application/x-www-form-urlencoded", "application/json", "application/json; charset=utf-8", "Application/JSON", "text/json"}).Draw(t, "content type")
		body := rapid.SampledFrom([]string{"", "{}", `{"a":1}`, "a=b"}).Draw(t, "body")
		chunked := body != "" && rapid.Bool().Draw(t, "unknown length")
		xrw := rapid.SampledFrom([]string{"", "XMLHttpRequest", "test"}).Draw(t, "x-requested-with")

		r := httptest.NewRequest(method, "/api/admin/things", strings.NewReader(body))
		if chunked {
			r.ContentLength = -1
		}
		if ctype != "" {
			r.Header.Set("Content-Type", ctype)
		}
		if xrw != "" {
			r.Header.Set("X-Requested-With", xrw)
		}
		reached = false
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)

		safe := method == "GET" || method == "HEAD" || method == "OPTIONS"
		json := strings.HasPrefix(ctype, "application/json")
		want := safe || json || (body == "" && xrw != "")
		if reached != want {
			t.Fatalf("%s ctype=%q body=%q chunked=%v xrw=%q: reached=%v want %v (status %d)", method, ctype, body, chunked, xrw, reached, want, w.Code)
		}
		// What a cross site page can send without a preflight never passes.
		simpleCT := ctype == "" || strings.HasPrefix(ctype, "text/plain") || strings.HasPrefix(ctype, "multipart/form-data") ||
			ctype == "application/x-www-form-urlencoded"
		if !safe && simpleCT && xrw == "" && reached {
			t.Fatalf("a simple cross site %s with %q reached the handler", method, ctype)
		}
	})
}

// While the access gate is locked, every answer to a GET or HEAD of the
// web app (shell, SPA routes, assets in any encoding, ranges,
// revalidations) is no-store, so no shared cache keeps a locked answer.
// Unlocked, hashed assets keep their year long immutable policy.
func TestPropLockedStaticIsNoStore(t *testing.T) {
	locked := staticEnv(t, true)
	open := staticEnv(t, false)
	lockedH, openH := locked.api.Router(), open.api.Router()
	paths := []string{"/", "/index.html", "/keys", "/claim/abc", "/assets/index-abc123.js", "/assets/index-abc123.css",
		"/assets/missing.js", "/mark.png", "/video/acnologia.mp4", "/site.webmanifest", "/assets/index-abc123.js.br"}
	rapid.Check(t, func(t *rapid.T) {
		method := rapid.SampledFrom([]string{"GET", "HEAD"}).Draw(t, "method")
		path := rapid.SampledFrom(paths).Draw(t, "path")
		hdr := map[string]string{}
		if v := rapid.SampledFrom([]string{"", "br", "gzip", "br, gzip", "*", "br;q=0, gzip", "gzip;q=0, br;q=0", "identity"}).Draw(t, "accept-encoding"); v != "" {
			hdr["Accept-Encoding"] = v
		}
		if v := rapid.SampledFrom([]string{"", "bytes=0-3", "bytes=2-", "bytes=-1"}).Draw(t, "range"); v != "" {
			hdr["Range"] = v
		}
		if v := rapid.SampledFrom([]string{"", "*", `"x"`, "W/\"y\""}).Draw(t, "if-none-match"); v != "" {
			hdr["If-None-Match"] = v
		}
		serve := func(h http.Handler) *httptest.ResponseRecorder {
			r := httptest.NewRequest(method, path, nil)
			for k, v := range hdr {
				r.Header.Set(k, v)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			return w
		}
		w := serve(lockedH)
		if cc := w.Header().Values("Cache-Control"); len(cc) != 1 || cc[0] != "no-store" {
			t.Fatalf("locked %s %s %v: %d Cache-Control %q", method, path, hdr, w.Code, cc)
		}
		if strings.HasPrefix(path, "/assets/index-abc123.") && !strings.HasSuffix(path, ".br") {
			w = serve(openH)
			if cc := w.Header().Get("Cache-Control"); w.Code < 400 && cc != "public, max-age=31536000, immutable" {
				t.Fatalf("open %s %s %v: %d Cache-Control %q", method, path, hdr, w.Code, cc)
			}
		}
	})
}
