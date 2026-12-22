package catalog

import (
	"testing"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// Keys are shared only within one owner's site: two tenants of a hosting
// platform, or two companies under co.uk, never share.
func TestCanShareKeysStaysWithOneOwner(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"https://api.example.com", "https://v2.example.com", true},
		{"https://maps.omkar.cloud", "https://tiktok.omkar.cloud", true},
		{"https://a.onrender.com", "https://b.onrender.com", false},
		{"https://x.up.railway.app", "https://y.up.railway.app", false},
		{"https://example.co.uk", "https://other.co.uk", false},
		{"https://acme.web.val.run", "https://evil.web.val.run", false},
		{"https://a.railway.app", "https://b.railway.app", false},
	} {
		svc := &store.Service{ID: 1, Slug: "a", Provider: "generic", BaseURL: c.a, AuthType: "header", AuthName: "X-Api-Key"}
		src := &store.Service{ID: 2, Slug: "b", Provider: "other", BaseURL: c.b, AuthType: "header", AuthName: "X-Api-Key"}
		if got := CanShareKeys(svc, src); got != c.want {
			t.Errorf("CanShareKeys(%s, %s) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}
