package redact

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// A known secret is removed in every form a message can carry it: raw,
// query escaped, path escaped, and as it sits inside a JSON string (with
// or without < > & escaped), so an upstream that echoes the request body
// cannot get a key with a quote, a backslash or an HTML character past the
// scrub.
func TestPropKnownSecretRemovedInEveryForm(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		secret := "Sk" + rapid.StringOfN(rapid.SampledFrom([]rune("abcXYZ0189+/=:@?&%# ._~-\"\\<>\u00e9\u2028")), 6, 20, -1).Draw(t, "secret") + "Z9"
		r := New(func(context.Context) ([]string, error) { return []string{secret}, nil })
		jsonForm := func(html bool) string {
			var b strings.Builder
			enc := json.NewEncoder(&b)
			enc.SetEscapeHTML(html)
			_ = enc.Encode(secret)
			s := strings.TrimSuffix(b.String(), "\n")
			return s[1 : len(s)-1]
		}
		forms := []string{secret, url.QueryEscape(secret), url.PathEscape(secret), jsonForm(true), jsonForm(false)}
		form := rapid.SampledFrom(forms).Draw(t, "form")
		pre := rapid.SampledFrom([]string{"", "x", "\u00e9", `{"echo":"`, "key="}).Draw(t, "pre")
		post := rapid.SampledFrom([]string{"", "x", `"}`, "&a=1"}).Draw(t, "post")
		got := r.String(context.Background(), pre+form+post)
		for _, f := range forms {
			if strings.Contains(got, f) {
				t.Fatalf("%q scrubbed to %q, which still holds %q", pre+form+post, got, f)
			}
		}
	})
}
