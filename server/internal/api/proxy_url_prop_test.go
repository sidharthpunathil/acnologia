package api

import (
	"errors"
	"net/url"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// Whatever the proxied path holds (a literal or encoded ? or #, dot
// segments, escapes), the upstream URL either is refused or carries the
// injected key exactly once under its own name, keeps the base host and
// path, keeps the base's own query unless the request sets the name, and
// has no fragment.
func TestPropUpstreamURLKeepsInjectedQuery(t *testing.T) {
	bases := []string{
		"https://api.example.com",
		"https://api.example.com/",
		"https://api.example.com/v1/",
		"https://api.example.com/v1?api-version=1",
		"https://api.example.com/openai/deployments/x?api-version=2024-01-01&fixed=a%26b",
	}
	piece := rapid.SampledFrom([]string{"a", "b", "/", ".", "..", "?", "#", "%", "%3F", "%3f", "%23", "%2F", "%2E%2E", "%2e", "&", "=", "key=evil", "%26key%3Devil", " "})
	rapid.Check(t, func(t *rapid.T) {
		base := rapid.SampledFrom(bases).Draw(t, "base")
		raw := strings.Join(rapid.SliceOfN(piece, 0, 10).Draw(t, "path"), "")
		secret := rapid.StringMatching(`[A-Za-z0-9&=?#%/+ ]{1,24}`).Draw(t, "secret")
		q := url.Values{}
		for _, n := range rapid.SliceOfN(rapid.SampledFrom([]string{"q", "page", "api-version", "fixed"}), 0, 3).Draw(t, "params") {
			q.Add(n, rapid.StringMatching(`[a-z0-9&=#?]{0,6}`).Draw(t, "value"))
		}
		q.Set("key", secret)

		got, err := upstreamURL(base, raw, q)
		if err != nil {
			if !errors.Is(err, errBadProxyPath) {
				t.Fatalf("unexpected error for %q: %v", raw, err)
			}
			if !strings.ContainsAny(raw, "?#.%") {
				t.Fatalf("a plain path was refused: %q", raw)
			}
			return
		}
		u, err := url.Parse(got)
		if err != nil {
			t.Fatalf("unparsable upstream URL %q: %v", got, err)
		}
		b, _ := url.Parse(base)
		if u.Host != b.Host || u.Scheme != b.Scheme {
			t.Fatalf("host moved: %s from base %s path %q", got, base, raw)
		}
		if u.Fragment != "" || strings.Contains(got, "#") {
			t.Fatalf("fragment in %s (path %q)", got, raw)
		}
		basePath := strings.TrimRight(b.Path, "/") + "/"
		if !strings.HasPrefix(u.Path, basePath) {
			t.Fatalf("path %q left the base path %q (raw %q)", u.Path, basePath, raw)
		}
		uq := u.Query()
		if vs := uq["key"]; len(vs) != 1 || vs[0] != secret {
			t.Fatalf("key param is %q, want exactly %q (path %q, url %s)", vs, secret, raw, got)
		}
		for n, vs := range q {
			if strings.Join(uq[n], "\x00") != strings.Join(vs, "\x00") {
				t.Fatalf("param %s is %q, want %q (url %s)", n, uq[n], vs, got)
			}
		}
		for n, vs := range b.Query() {
			if _, set := q[n]; set {
				continue
			}
			if strings.Join(uq[n], "\x00") != strings.Join(vs, "\x00") {
				t.Fatalf("base param %s lost: %q, want %q (url %s)", n, uq[n], vs, got)
			}
		}
		for n := range uq {
			if _, inQ := q[n]; !inQ && !b.Query().Has(n) {
				t.Fatalf("param %s came from nowhere (path %q, url %s)", n, raw, got)
			}
		}
	})
}
