package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/keyscrub"
)

// ownHeader reports whether a header name is in Acnologia's own namespace.
func ownHeader(name string) bool {
	ck := http.CanonicalHeaderKey(name)
	return strings.HasPrefix(ck, headerPrefix) || strings.HasPrefix(ck, legacyHeaderPrefix)
}

// Every relayed answer goes through the same two steps: the upstream
// headers are sanitized, then copied. Whatever the upstream sends:
//   - no dropped header (cookies, CORS grants, security headers) passes,
//     and CSP, nosniff and DENY are the forced values;
//   - a non-peer upstream gets no X-Acnologia-* or X-Cogito-* header
//     through, so nothing downstream (MarkRemoteState, ReadQuota, the
//     cache) can read a made up X-Acnologia-Share;
//   - a share caller sees no Key-Id or Attempts header, new or legacy, and
//     any other caller sees this server's values, never a peer's;
//   - no header name or value holds the key.
func TestPropRelayedHeadersHardened(t *testing.T) {
	var dropped []string
	for h := range droppedResponseHeaders {
		dropped = append(dropped, h)
	}
	own := []string{"X-Acnologia-Key-Id", "x-acnologia-attempts", "X-ACNOLOGIA-SHARE", "X-Cogito-Key-Id", "x-cogito-attempts",
		"X-Acnologia-Cache", "X-Acnologia-Service", "X-Cogito-Share"}
	plain := []string{"Content-Type", "X-Ratelimit-Remaining", "Etag", "X-Request-Id", "Location"}
	rapid.Check(t, func(t *rapid.T) {
		secret := rapid.StringMatching(`sk-[A-Za-z0-9]{12,24}`).Draw(t, "secret")
		fromPeer := rapid.Bool().Draw(t, "from peer")
		hide := rapid.Bool().Draw(t, "share caller")
		keyID := rapid.IntRange(1, 9999).Draw(t, "key id")
		attempts := rapid.IntRange(1, 5).Draw(t, "attempts")
		h := http.Header{}
		for range rapid.IntRange(0, 12).Draw(t, "headers") {
			name := rapid.OneOf(rapid.SampledFrom(dropped), rapid.SampledFrom(own), rapid.SampledFrom(plain)).Draw(t, "name")
			val := rapid.SampledFrom([]string{"1", "revoked", "ALLOW", "*", "a=b; Path=/", "default-src *",
				"https://x.example/cb?key=" + secret, "Bearer " + secret, "77"}).Draw(t, "value")
			h.Add(name, val)
		}
		if rapid.Bool().Draw(t, "name holds key") {
			h.Add("X-Echo-"+secret, "1")
		}
		resp := &http.Response{StatusCode: 200, Header: h}
		sanitizeUpstreamHeaders(resp.Header, secret, fromPeer)
		if !fromPeer {
			for k := range resp.Header {
				if ownHeader(k) {
					t.Fatalf("a non-peer upstream's %s survived sanitizing", k)
				}
			}
			if resp.Header.Get("X-Acnologia-Share") != "" {
				t.Fatal("a non-peer upstream can still state a share state")
			}
		}
		w := httptest.NewRecorder()
		if rapid.Bool().Draw(t, "service header set") {
			setHeader(w.Header(), "Service", "mine")
		}
		copyResponseHeaders(w, resp, relayView{keyID: int64(keyID), attempts: attempts, hideKey: hide})
		out := w.Header()

		forced := map[string]string{"Content-Security-Policy": proxyCSP, "X-Content-Type-Options": "nosniff", "X-Frame-Options": "DENY"}
		for name := range droppedResponseHeaders {
			vs := out.Values(name)
			if want, ok := forced[name]; ok {
				if len(vs) != 1 || vs[0] != want {
					t.Fatalf("%s is %q, want only %q", name, vs, want)
				}
				continue
			}
			if len(vs) > 0 {
				t.Fatalf("dropped header %s passed: %q", name, vs)
			}
		}
		for _, n := range keyHeaders {
			for _, p := range []string{headerPrefix, legacyHeaderPrefix} {
				vs := out.Values(p + n)
				want := itoa(keyID)
				if n == "Attempts" {
					want = itoa(attempts)
				}
				switch {
				case hide && len(vs) > 0:
					t.Fatalf("share caller sees %s%s: %q", p, n, vs)
				case !hide && (len(vs) != 1 || vs[0] != want):
					t.Fatalf("%s%s is %q, want this server's %q", p, n, vs, want)
				}
			}
		}
		if v := out.Get("X-Acnologia-Service"); v != "" && v != "mine" && !fromPeer {
			t.Fatalf("an upstream set X-Acnologia-Service to %q", v)
		}
		forms := keyscrub.Forms(secret)
		for k, vs := range out {
			if nameHoldsKey(http.CanonicalHeaderKey(k), forms) {
				t.Fatalf("header name %s holds the key", k)
			}
			for _, v := range vs {
				if keyscrub.Contains([]byte(v), forms) {
					t.Fatalf("header %s holds the key: %q", k, v)
				}
			}
		}
	})
}
