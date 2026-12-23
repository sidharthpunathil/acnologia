package catalog

import (
	"context"
	"encoding/json"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/providers"
)

// TestPropPublicIPv4StaysOpen (a38d8d1): a public IPv4 address is not
// blocked, alone or mapped into IPv6, so SafeClient keeps working for the
// internet while it refuses every blocked range (TestPropNetguardBlocksEveryForm).
func TestPropPublicIPv4StaysOpen(t *testing.T) {
	special := append(slices.Clone(blockedPrefixes), netip.MustParsePrefix("169.254.0.0/16"))
	rapid.Check(t, func(t *rapid.T) {
		// Biased to the edges of the blocked ranges.
		var b [4]byte
		if rapid.Bool().Draw(t, "edge") {
			p := rapid.SampledFrom(blockedPrefixes[:14]).Draw(t, "near")
			a := p.Addr()
			if rapid.Bool().Draw(t, "below") {
				a = a.Prev()
			} else {
				// The first address past the prefix.
				x := a.As4()
				n := uint32(x[0])<<24 | uint32(x[1])<<16 | uint32(x[2])<<8 | uint32(x[3])
				n |= 1<<(32-p.Bits()) - 1
				a = netip.AddrFrom4([4]byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}).Next()
			}
			if !a.IsValid() {
				return
			}
			b = a.As4()
		} else {
			for i := range b {
				b[i] = rapid.Byte().Draw(t, "b")
			}
		}
		a := netip.AddrFrom4(b)
		for _, p := range special {
			if p.Contains(a) {
				return
			}
		}
		if BlockedIP(a) || BlockedIP(netip.AddrFrom16(a.As16())) {
			t.Fatalf("public %s is blocked", a)
		}
	})
}

// TestPropProviderLinksAreHTTP (a38d8d1): a provider's website and docs
// links pass Check only as absolute http or https URLs with a host, so a
// javascript: or data: link never reaches the dashboard.
func TestPropProviderLinksAreHTTP(t *testing.T) {
	spec, _ := json.Marshal(providers.Spec{BaseURL: "https://api.example.com", Auth: providers.Auth{Type: "bearer"}})
	link := rapid.Custom(func(t *rapid.T) string {
		scheme := rapid.SampledFrom([]string{"http://", "https://", "HTTPS://", "javascript:", "JaVaScRiPt:", "data:", "file://", "//", "http:/", "ftp://", "vbscript:", "", " https://", "java\tscript:", "https:"}).Draw(t, "scheme")
		rest := rapid.SampledFrom([]string{"example.com", "example.com/docs", "alert(1)", "text/html,<script>", "", "@evil", "/x", "u:p@example.com", "[::1]/x"}).Draw(t, "rest")
		pad := rapid.SampledFrom([]string{"", " ", "\t", "\n"}).Draw(t, "pad")
		return pad + scheme + rest + pad
	})
	rapid.Check(t, func(t *rapid.T) {
		web, docs := link.Draw(t, "website"), link.Draw(t, "docs")
		in := &Input{Slug: "prop-links", Name: "P", Website: web, DocsURL: docs, Spec: spec}
		_, errs, _ := Check(in)
		for _, c := range []struct {
			raw, msg string
		}{{web, "website must be an http(s) URL"}, {docs, "docs_url must be an http(s) URL"}} {
			s := strings.TrimSpace(c.raw)
			u, err := url.Parse(s)
			ok := s == "" || err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
			if ok == slices.Contains(errs, c.msg) {
				t.Fatalf("%q: errors %v", c.raw, errs)
			}
			if ok && s != "" && (strings.HasPrefix(strings.ToLower(s), "javascript") || strings.HasPrefix(s, "data:")) {
				t.Fatalf("%q passed", c.raw)
			}
		}
		if in.Website != strings.TrimSpace(web) || in.DocsURL != strings.TrimSpace(docs) {
			t.Fatalf("stored %q %q", in.Website, in.DocsURL)
		}
	})
}

// TestPropLiveCheckKeepsTheKeyOnBaseHost (14bf497): whatever a draft's
// base URL, health check and examples say, every request a live check
// sends goes to base_url's scheme and host with no user info, and a base
// URL that is not plain http(s) sends nothing.
func TestPropLiveCheckKeepsTheKeyOnBaseHost(t *testing.T) {
	bases := []string{"https://api.example.com", "https://api.example.com/v1", "http://api.example.com:8080/base", "https://API.example.com",
		"https://u:p@api.example.com", "https://api.example.com@evil.test", "ftp://api.example.com", "//api.example.com", "api.example.com", "https://"}
	paths := rapid.Custom(func(t *rapid.T) string {
		return rapid.SampledFrom([]string{"/", "@", ".", "//", `\`, "%2F", "?", "#", ":443", "/@", "/..", "/%2e%2e/"}).Draw(t, "head") +
			rapid.SampledFrom([]string{"", "evil.test", "evil.test/x", "me", "@evil.test", ".evil.test/c"}).Draw(t, "tail")
	})
	rapid.Check(t, func(t *rapid.T) {
		base := rapid.SampledFrom(bases).Draw(t, "base")
		spec := providers.Spec{BaseURL: base, Auth: rapid.SampledFrom([]providers.Auth{{Type: "bearer"}, {Type: "query", Name: "key"}}).Draw(t, "auth")}
		if rapid.Bool().Draw(t, "health") {
			spec.Health = &providers.Health{Method: rapid.SampledFrom([]string{"", "GET", "POST", "DELETE", "HEAD"}).Draw(t, "method"),
				Path: paths.Draw(t, "health path"), FromOrigin: rapid.Bool().Draw(t, "from origin")}
		}
		for i, n := 0, rapid.IntRange(0, 2).Draw(t, "examples"); i < n; i++ {
			spec.Examples = append(spec.Examples, providers.Example{Name: "x", Method: rapid.SampledFrom([]string{"", "GET", "POST"}).Draw(t, "ex method"),
				Path: paths.Draw(t, "ex path"), Safe: rapid.Bool().Draw(t, "safe")})
		}
		rec := &hostRecorder{}
		liveCheck(context.Background(), &http.Client{Transport: rec}, &spec, "sk-secret")
		b, err := url.Parse(base)
		if err != nil || (b.Scheme != "http" && b.Scheme != "https") || b.Host == "" || b.User != nil {
			if len(rec.urls) != 0 {
				t.Fatalf("base %q sent %v", base, rec.urls)
			}
			return
		}
		for _, raw := range rec.urls {
			u, err := url.Parse(raw)
			if err != nil || u.Scheme != b.Scheme || !strings.EqualFold(u.Host, b.Host) || u.User != nil {
				t.Fatalf("base %q sent the key to %s", base, raw)
			}
		}
	})
}
