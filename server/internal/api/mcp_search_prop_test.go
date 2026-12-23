package api

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/providers"
)

// TestPropSearchToolsIgnoresBoilerplate (f090b03): every generated tool's
// description ends with the same sentence ("adds a pooled key and rotates
// on rate limits"). A one word search finds exactly the service's tools
// whose own name, description or parameters hold the word; a word of that
// sentence alone matches nothing.
func TestPropSearchToolsIgnoresBoilerplate(t *testing.T) {
	e := newEnv(t)
	svc := catalogService(t, e, "zz")
	svc.Provider, svc.Description, svc.Category = "prop-search", "", "Other"
	if err := e.st.UpdateService(context.Background(), svc); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { providers.Remove("prop-search") })
	_, tok := e.app(map[string]any{"name": "agent", "allowed_services": []string{"zz"}})
	m := &mcpClient{e: e, tok: tok}
	// The shared sentence's words, and others no prefix, typo or synonym
	// links to them.
	boiler := []string{"rate", "key", "pooled", "rotates", "limits", "adds"}
	filler := []string{"alpha", "bravo", "charlie", "delta", "echo", "foxtrot"}
	word := rapid.SampledFrom(append(append([]string{}, boiler...), filler...))
	rapid.Check(t, propBudget(25, func(t *rapid.T) {
		spec := *providers.Get("serpapi")
		spec.Examples, spec.Hosts = nil, nil
		spec.Guide = &providers.Guide{Summary: "test"}
		own := map[string][]string{} // tool name -> its own words
		for i, n := 0, rapid.IntRange(1, 5).Draw(t, "endpoints"); i < n; i++ {
			title := rapid.SliceOfN(word, 0, 2).Draw(t, "title")
			desc := rapid.SliceOfN(word, 0, 3).Draw(t, "description")
			params := rapid.SliceOfNDistinct(word, 0, 2, func(s string) string { return s }).Draw(t, "params")
			ep := providers.GuideEndpoint{Name: strings.TrimSpace(fmt.Sprintf("Op%d %s", i, strings.Join(title, " "))), Method: "GET",
				Path: fmt.Sprintf("/e%d", i), Description: strings.Join(desc, " ")}
			for _, p := range params {
				ep.Params = append(ep.Params, providers.GuideParam{Name: p, In: "query"})
			}
			spec.Guide.Endpoints = append(spec.Guide.Endpoints, ep)
			name := "zz_" + strings.ReplaceAll(strings.ToLower(ep.Name), " ", "_")
			own[name] = append(append(append([]string{}, title...), desc...), params...)
		}
		providers.Set("prop-search", &spec)
		e.api.catalogChanged() // as a saved provider change does
		q := word.Draw(t, "query")
		var want []string
		for name, ws := range own {
			if slices.Contains(ws, q) {
				want = append(want, name)
			}
		}
		out, isErr := m.tool("search_tools", map[string]any{"query": q, "service": "zz", "limit": 25})
		if isErr {
			t.Fatalf("search_tools: %v", out)
		}
		got := toolNamesOf(out)
		for _, n := range got {
			if _, ok := own[n]; !ok {
				t.Fatalf("search for %q found %q, not one of %v", q, n, own)
			}
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("search for %q found %v, want %v (tools %v)", q, got, want, own)
		}
	}))
}
