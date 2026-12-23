package providers

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"path"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// TestPropHealthPathStaysUnderBase: for any health path PathProblem
// accepts, the health check request that carries the key goes to the
// base URL's host, and its path, with dot segments resolved the way an
// upstream would (after one round of percent decoding), stays under the
// base URL's path. from_origin is accepted only without a base path (or
// for the peer manifest).
func TestPropHealthPathStaysUnderBase(t *testing.T) {
	segs := []string{"v1", "a", "..", ".", "%2e", "%2E%2e", ".%2e", "%2e%2e%2f", "%2f", "a..b", "", ".well-known", "%252e%252e", "@evil", "x%5c..", "%2F..%2F"}
	rapid.Check(t, func(t *rapid.T) {
		base := rapid.SampledFrom([]string{"https://gw.example.com", "https://gw.example.com/", "https://gw.example.com/tenant-a", "https://gw.example.com/tenant-a/v2/"}).Draw(t, "base")
		parts := rapid.SliceOfN(rapid.SampledFrom(segs), 1, 5).Draw(t, "segments")
		sep := rapid.SampledFrom([]string{"/", "/", `\`}).Draw(t, "sep")
		p := "/" + strings.Join(parts, sep)
		if rapid.Bool().Draw(t, "query") {
			p += rapid.SampledFrom([]string{"?x=../y", "#../z", "?a=1"}).Draw(t, "tail")
		}
		fromOrigin := rapid.IntRange(0, 3).Draw(t, "fromOrigin") == 0
		if fromOrigin && rapid.Bool().Draw(t, "manifest") {
			p = PeerManifestPath
		}
		h := Health{Method: "GET", Path: p, FromOrigin: fromOrigin}
		s := Spec{BaseURL: base, Auth: Auth{Type: "bearer"}, Health: &h}
		var sent *http.Request
		c := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			sent = r
			return nil, errors.New("not sent")
		})}
		problem := h.PathProblem(base)
		_, _ = s.Check(context.Background(), c, "", "sk-secret")
		if problem != "" {
			if sent != nil {
				t.Fatalf("path %q refused (%s) but the check still sent the key to %s", p, problem, sent.URL)
			}
			return
		}
		if sent == nil {
			return // refused later for another reason, nothing sent
		}
		bu, _ := url.Parse(base)
		if !strings.EqualFold(sent.URL.Host, bu.Host) || sent.URL.User != nil {
			t.Fatalf("path %q sent the key to %s", p, sent.URL)
		}
		basePath := strings.TrimRight(bu.Path, "/")
		if fromOrigin && basePath != "" && p != PeerManifestPath {
			t.Fatalf("from_origin path %q accepted under base path %q", p, basePath)
		}
		if fromOrigin {
			return
		}
		got := path.Clean("/" + strings.ReplaceAll(sent.URL.Path, `\`, "/"))
		if basePath != "" && got != basePath && !strings.HasPrefix(got, basePath+"/") {
			t.Fatalf("path %q on base %q: the request path %q resolves to %q, out of the base path", p, base, sent.URL.EscapedPath(), got)
		}
	})
}
