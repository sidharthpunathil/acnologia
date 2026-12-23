package catalog

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"pgregory.net/rapid"
)

// TestPropKeyTargetChangesSeesEveryMove: an edit to a spec that changes
// where or how a key is sent (the auth placement, the health check's
// method, path, query or from_origin, adding or dropping the health check,
// the base URL's site) is always reported by keyTargetChanges, so a
// publish by anyone but a superadmin untrusts the provider's services; an
// edit that changes none of that (the method's case, "" for GET, the base
// path on the same site, the query map's order) is not.
func TestPropKeyTargetChangesSeesEveryMove(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		old := &providers.Spec{BaseURL: "https://api.example.com/v1", Auth: providers.Auth{Type: "header", Name: "X-Key"},
			Health: &providers.Health{Method: rapid.SampledFrom([]string{"", "GET", "get", "POST"}).Draw(t, "method"), Path: "/me",
				Query: map[string]string{"a": "1", "b": "2"}}}
		if rapid.IntRange(0, 4).Draw(t, "noHealth") == 0 {
			old.Health = nil
		}
		raw, err := json.Marshal(old)
		if err != nil {
			t.Fatal(err)
		}
		next, err := providers.DecodeSpec(raw)
		if err != nil {
			t.Fatal(err)
		}
		var want []string
		method := func(m string) string {
			if m == "" || m == "get" {
				return "GET"
			}
			return m
		}
		for _, edit := range rapid.SliceOfDistinct(rapid.SampledFrom([]string{"auth.type", "auth.name", "method", "method case", "path", "query", "query same",
			"from_origin", "health", "base host", "base path"}), rapid.ID[string]).Draw(t, "edits") {
			h := next.Health
			switch edit {
			case "auth.type":
				next.Auth.Type, want = "bearer", append(want, "auth")
			case "auth.name":
				next.Auth.Name, want = "X-Other", append(want, "auth")
			case "base host":
				next.BaseURL, want = "https://evil.example.net/v1", append(want, "base_url")
			case "base path":
				if next.BaseURL == "https://api.example.com/v1" {
					next.BaseURL = "https://api.example.com/v2"
				}
			case "health":
				if h == nil {
					next.Health = &providers.Health{Method: "GET", Path: "/me"}
				} else {
					next.Health = nil
				}
				want = append(want, "health")
			}
			if h == nil || next.Health == nil {
				continue
			}
			switch edit {
			case "method":
				if method(h.Method) != "DELETE" {
					want = append(want, "health.method")
				}
				h.Method = "DELETE"
			case "method case":
				if m := method(h.Method); m == "GET" {
					h.Method = rapid.SampledFrom([]string{"", "GET", "get", " Get "}).Draw(t, "sameMethod")
				}
			case "path":
				h.Path, want = "/admin", append(want, "health.path")
			case "query":
				h.Query, want = map[string]string{"a": "1", "b": "3"}, append(want, "health.query")
			case "query same":
				if h.Query != nil && h.Query["b"] == "2" {
					h.Query = map[string]string{"b": "2", "a": "1"}
				}
			case "from_origin":
				h.FromOrigin, want = !h.FromOrigin, append(want, "health.from_origin")
			}
		}
		if (old.Health == nil) != (next.Health == nil) {
			// Adding or dropping the check is the change; its fields are not
			// compared.
			want = slices.DeleteFunc(want, func(w string) bool { return len(w) > 7 && w[:7] == "health." })
		}
		got := keyTargetChanges(raw, next)
		for _, w := range want {
			if !slices.Contains(got, w) {
				t.Fatalf("change to %s not reported: got %v, want %v", w, got, want)
			}
		}
		if (len(got) == 0) != (len(want) == 0) {
			t.Fatalf("keyTargetChanges = %v, want %v", got, want)
		}
	})
}
