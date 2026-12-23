package api

import (
	"errors"
	"fmt"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/keyparse"
	"github.com/sidharthpunathil/acnologia/server/internal/mcpbridge"
	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// A health event says what the key is after the check: an error is
// logged as the error, an invalid key never as valid, a key out of quota
// (exhausted, or no quota left) as out of quota, and "valid" only for a
// key that is neither.
func TestPropHealthDetailAgreesWithKey(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		var err error
		if rapid.IntRange(0, 3).Draw(t, "errs") == 0 {
			err = errors.New(rapid.SampledFrom([]string{"health check failed: dial tcp: refused", "banned", "timeout"}).Draw(t, "error"))
		}
		var k *store.Key
		if rapid.IntRange(0, 9).Draw(t, "has key") > 0 {
			k = &store.Key{
				Status:    rapid.SampledFrom([]string{store.StatusActive, store.StatusInvalid, store.StatusExhausted, store.StatusCooling, store.StatusDisabled}).Draw(t, "status"),
				LastError: rapid.SampledFrom([]string{"", "invalid key: ", "invalid key: revoked by owner", "quota exhausted", "health check failed: x"}).Draw(t, "last error"),
			}
			if rapid.Bool().Draw(t, "quota known") {
				q := rapid.Int64Range(-2, 5).Draw(t, "quota")
				k.QuotaRemaining = &q
			}
		}
		got := healthDetail(err, k)
		switch {
		case err != nil:
			if got != err.Error() {
				t.Fatalf("an error was logged as %q", got)
			}
		case k == nil:
		case k.Status == store.StatusInvalid:
			if !strings.HasPrefix(got, "invalid") {
				t.Fatalf("an invalid key was logged as %q", got)
			}
			if why := strings.TrimPrefix(k.LastError, "invalid key: "); why != "" && !strings.Contains(got, why) {
				t.Fatalf("the reason %q is missing from %q", why, got)
			}
		case k.Status == store.StatusExhausted || (k.QuotaRemaining != nil && *k.QuotaRemaining <= 0):
			if got != "out of quota" {
				t.Fatalf("a key out of quota (%s, %v) was logged as %q", k.Status, *k, got)
			}
		default:
			if got != "valid" {
				t.Fatalf("a working key was logged as %q", got)
			}
		}
		if got == "valid" && (err != nil || k == nil || k.Status == store.StatusInvalid || k.Status == store.StatusExhausted ||
			(k.QuotaRemaining != nil && *k.QuotaRemaining <= 0)) {
			t.Fatalf("logged valid for %v %+v", err, k)
		}
	})
}

// The linear proseOnly cuts the same text as the one regexp per key
// reference, for labeled and bare keys, quotes, separators, keys inside
// other keys, CRLF and blank runs.
func TestPropProseOnlyMatchesReference(t *testing.T) {
	word := rapid.SampledFrom([]string{"please", "add", "these", "to", "serpapi", "and", "key", "thanks", "label", "secret", "the", "app"})
	sep := rapid.SampledFrom([]string{" ", ": ", " = ", ",", ";", " | ", "\t", "  "})
	quote := rapid.SampledFrom([]string{"", "", `"`, "'", "`"})
	rapid.Check(t, func(t *rapid.T) {
		var keys []keyparse.Key
		for i := range rapid.IntRange(0, 4).Draw(t, "keys") {
			secret := rapid.StringMatching(`(sk_live_|tok_|AIza)[A-Za-z0-9]{6,14}`).Draw(t, "secret")
			if i > 0 && rapid.IntRange(0, 3).Draw(t, "nested") == 0 {
				// A key that holds another, or is held by one.
				other := keys[rapid.IntRange(0, len(keys)-1).Draw(t, "of")].Secret
				if rapid.Bool().Draw(t, "longer") {
					secret = other + rapid.StringMatching(`[a-z0-9]{1,4}`).Draw(t, "tail")
				} else if len(other) > 9 {
					secret = other[:len(other)-rapid.IntRange(1, 3).Draw(t, "cut")]
				}
			}
			label := ""
			if rapid.Bool().Draw(t, "labeled") {
				label = rapid.SampledFrom([]string{"acct-1", "acct-2", "main key", "backup", "prod"}).Draw(t, "label")
			}
			keys = append(keys, keyparse.Key{Label: label, Secret: secret})
		}
		var lines []string
		for range rapid.IntRange(1, 8).Draw(t, "lines") {
			var parts []string
			for range rapid.IntRange(0, 6).Draw(t, "parts") {
				if len(keys) > 0 && rapid.IntRange(0, 2).Draw(t, "key here") == 0 {
					k := keys[rapid.IntRange(0, len(keys)-1).Draw(t, "which")]
					q := quote.Draw(t, "quote")
					p := q + k.Secret + q
					if k.Label != "" && rapid.Bool().Draw(t, "with label") {
						p = k.Label + sep.Draw(t, "sep") + p
					}
					parts = append(parts, p)
					continue
				}
				parts = append(parts, word.Draw(t, "word"))
			}
			lines = append(lines, strings.Join(parts, sep.Draw(t, "join")))
		}
		eol := rapid.SampledFrom([]string{"\n", "\r\n", "\n\n\n"}).Draw(t, "eol")
		text := strings.Join(lines, eol)
		if strings.HasPrefix(strings.TrimSpace(text), "[") {
			return
		}
		got, want := proseOnly(text, keys), proseOnlyByRegexp(text, keys)
		if got != want {
			t.Fatalf("keys %+v\ntext %q\n got %q\nwant %q", keys, text, got, want)
		}
		if strings.ContainsAny(got, keyMarkOpen+keyMarkClose) {
			t.Fatalf("a key mark is left in %q", got)
		}
	})
}

// Service tool names are pairwise distinct, never a built in tool's name,
// at most 64 characters, the same whatever order the services come in,
// and a local service's names do not change when peer services appear.
func TestPropServiceToolNamesUnique(t *testing.T) {
	builtin := map[string]bool{}
	for _, set := range [][]mcpTool{coreTools, insightTools, manageTools, discoveryTools} {
		for _, tl := range set {
			builtin[tl.Name], builtin[toolPrefix+tl.Name] = true, true
		}
	}
	var builtinNames []string
	for n := range builtin {
		builtinNames = append(builtinNames, n)
	}
	sort.Strings(builtinNames)
	exNames := append([]string{"Maps geocode", "geocode", "key", "search", "Search!", "get key", strings.Repeat("long name ", 8)}, builtinNames[:min(6, len(builtinNames))]...)
	slugs := []string{"google", "google-maps", "get", "acnologia", "maps", strings.Repeat("s", 40), ""}
	for i := range 6 {
		var exs []providers.Example
		for j, n := range exNames {
			if (i+j)%2 == 0 || i == 5 {
				exs = append(exs, providers.Example{Name: n, Path: fmt.Sprintf("/p%d", j)})
			}
		}
		providers.Set(fmt.Sprintf("prop-tools-%d", i), &providers.Spec{Examples: exs})
	}
	t.Cleanup(func() {
		for i := range 6 {
			providers.Remove(fmt.Sprintf("prop-tools-%d", i))
		}
	})
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(1, 7).Draw(t, "services")
		ids := rapid.Permutation([]int64{1, 2, 3, 4, 5, 6, 7, 8, 9}).Draw(t, "ids")
		var svcs []*store.Service
		link := int64(1)
		for i := range n {
			sv := &store.Service{ID: ids[i], Slug: rapid.SampledFrom(slugs).Draw(t, "slug"), Provider: fmt.Sprintf("prop-tools-%d", rapid.IntRange(0, 5).Draw(t, "provider"))}
			if rapid.Bool().Draw(t, "peer") {
				sv.PeerLinkID = &link
			}
			svcs = append(svcs, sv)
		}
		names := serviceToolNames(svcs, &store.App{})
		seen := map[string]toolKey{}
		for k, name := range names {
			if other, dup := seen[name]; dup {
				t.Fatalf("%s named twice: %v and %v", name, other, k)
			}
			seen[name] = k
			if builtin[name] {
				t.Fatalf("service tool %v took the built in name %s", k, name)
			}
			if len(name) > 64 || name == "" {
				t.Fatalf("bad tool name %q", name)
			}
		}
		shuffled := rapid.Permutation(svcs).Draw(t, "order")
		again := serviceToolNames(shuffled, &store.App{})
		if fmt.Sprint(again) != fmt.Sprint(names) {
			t.Fatalf("names depend on order:\n%v\n%v", names, again)
		}
		var local []*store.Service
		for _, sv := range svcs {
			if sv.PeerLinkID == nil {
				local = append(local, sv)
			}
		}
		alone := serviceToolNames(local, &store.App{})
		for k, name := range alone {
			if names[k] != name {
				t.Fatalf("local tool %v is %q alone but %q next to peer services", k, name, names[k])
			}
		}
	})
}

// The acn CLI takes every group the control MCP serves, in any case, with
// spaces and repeats, and the server reads the same set from what the CLI
// sends. A name the server does not know is refused by the CLI.
func TestPropBridgeGroupsParseLikeServer(t *testing.T) {
	var ids []string
	for _, g := range ctlGroups {
		ids = append(ids, g.ID)
	}
	rapid.Check(t, func(t *rapid.T) {
		picked := rapid.SliceOfN(rapid.SampledFrom(append(ids, "all")), 1, 6).Draw(t, "groups")
		var parts []string
		want := map[string]bool{}
		for _, g := range picked {
			want[g] = true
			switch rapid.IntRange(0, 2).Draw(t, "case") {
			case 1:
				g = strings.ToUpper(g)
			case 2:
				g = strings.ToUpper(g[:1]) + g[1:]
			}
			parts = append(parts, rapid.SampledFrom([]string{"", " ", "  "}).Draw(t, "pad")+g)
		}
		f := mcpbridge.Filters{Groups: strings.Join(parts, rapid.SampledFrom([]string{",", ", ", " ,"}).Draw(t, "sep"))}
		if err := f.Normalize(); err != nil {
			t.Fatalf("the CLI refused groups the server serves (%q): %v", strings.Join(parts, ","), err)
		}
		r := httptest.NewRequest("GET", "/mcp/control?"+f.Query(), nil)
		for k, vs := range f.Header() {
			r.Header[k] = vs
		}
		o := ctlOptions(r)
		for _, id := range ids {
			if got, w := o.groupOn(id), want["all"] || want[id]; got != w {
				t.Fatalf("group %s on=%v, want %v (sent %q)", id, got, w, f.Groups)
			}
		}
		bad := mcpbridge.Filters{Groups: f.Groups + "," + rapid.SampledFrom([]string{"keyz", "everything", "admins", "power-tools"}).Draw(t, "unknown")}
		if bad.Normalize() == nil {
			t.Fatalf("the CLI took an unknown group: %q", bad.Groups)
		}
	})
}
