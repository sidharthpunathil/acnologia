package providers

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// TestPropAuthValueIsWhatApplySends: for query, header and bearer auth with
// any prefix and name, Apply puts exactly Value(secret) at the auth's one
// place, and Value carries the prefix (a38d8d1: the proxy dropped "Token ").
func TestPropAuthValueIsWhatApplySends(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		typ := rapid.SampledFrom([]string{"query", "header", "bearer"}).Draw(t, "type")
		prefix := rapid.SampledFrom([]string{"", "Token ", "Bearer ", "Key=", "ApiKey ", "x"}).Draw(t, "prefix")
		name := rapid.SampledFrom([]string{"", "X-Api-Key", "Authorization", "key", "api_key"}).Draw(t, "name")
		if typ != "bearer" && name == "" {
			name = "X-Api-Key"
		}
		secret := rapid.StringMatching(`[A-Za-z0-9 +/=&"._:-]{1,32}`).Draw(t, "secret")
		a := Auth{Type: typ, Name: name, Prefix: prefix}
		v := a.Value(secret)
		if !strings.HasSuffix(v, secret) {
			t.Fatalf("Value %q does not end with the secret", v)
		}
		switch {
		case prefix != "" && !strings.HasPrefix(v, prefix):
			t.Fatalf("Value %q lost prefix %q", v, prefix)
		case prefix == "" && typ == "bearer" && v != "Bearer "+secret:
			t.Fatalf("bearer Value %q", v)
		case prefix == "" && typ != "bearer" && v != secret:
			t.Fatalf("Value %q added a prefix", v)
		}
		req, _ := http.NewRequest("GET", "https://api.example.com/x", nil)
		q := url.Values{}
		a.Apply(req, q, secret)
		var got []string
		for _, vs := range req.Header {
			got = append(got, vs...)
		}
		for _, vs := range q {
			got = append(got, vs...)
		}
		if len(got) != 1 || got[0] != v {
			t.Fatalf("Apply sent %q, Value is %q", got, v)
		}
		place := name
		if place == "" {
			place = "Authorization"
		}
		if typ == "query" && q.Get(place) != v || typ != "query" && req.Header.Get(place) != v {
			t.Fatalf("Value %q not under %s", v, place)
		}
	})
}

// partValue draws a credential part: printable text with colons, quotes,
// spaces, unicode and control characters, padded with blanks.
var partValue = rapid.OneOf(
	rapid.StringMatching(`[A-Za-z0-9:{}"' _.+=/\\-]{0,16}`),
	rapid.StringMatching(`[ \t]{0,2}[a-z0-9:é]{1,8}[ \t]{0,2}`),
	rapid.SampledFrom([]string{"", " ", "a\nb", "a\rb", "x\x00y", "\x7f", "Basic x", "Basic", "{}", `{"a":"b"}`, "a:b", "日本"}),
)

// TestPropNormalizeSecretCanonical (CR3): a multi part secret is stored in
// one canonical form. NormalizeSecret either refuses the parts or returns s
// with SecretParts(s) equal to the trimmed parts, NormalizeSecret(s) == s,
// fields JSON keys in spec order, no CR or LF, no colon in a Basic login,
// and the same trimmed parts give the same bytes however they were given.
func TestPropNormalizeSecretCanonical(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		var a Auth
		if rapid.Bool().Draw(t, "basic") {
			a = Auth{Type: "basic"}
		} else {
			a = Auth{Type: "fields"}
			n := rapid.IntRange(1, 4).Draw(t, "fields")
			perm := rapid.Permutation([]string{"app_id", "app_key", "zeta", "alpha"}).Draw(t, "keys")
			for i := 0; i < n; i++ {
				a.Fields = append(a.Fields, AuthField{Key: perm[i], In: "header", Name: "X-" + perm[i]})
			}
		}
		want := a.Parts()
		parts := map[string]string{}
		for _, p := range want {
			parts[p.Key] = partValue.Draw(t, p.Key)
		}
		trimmed := map[string]string{}
		for k, v := range parts {
			trimmed[k] = strings.TrimSpace(v)
		}
		s, err := a.NormalizeSecret("", parts)
		if err != nil {
			return
		}
		if strings.ContainsAny(s, "\r\n") {
			t.Fatalf("stored secret %q spans lines", s)
		}
		got := a.SecretParts(s)
		for _, p := range want {
			if got[p.Key] != trimmed[p.Key] || got[p.Key] == "" {
				t.Fatalf("SecretParts(%q)[%s] = %q, want %q", s, p.Key, got[p.Key], trimmed[p.Key])
			}
		}
		if len(got) != len(want) {
			t.Fatalf("SecretParts(%q) has %d parts, spec has %d", s, len(got), len(want))
		}
		if a.Type == "basic" && strings.Contains(trimmed["login"], ":") {
			t.Fatalf("login %q with a colon was stored", trimmed["login"])
		}
		if a.Type == "fields" {
			dec := json.NewDecoder(strings.NewReader(s))
			_, _ = dec.Token()
			for i := 0; dec.More(); i++ {
				k, _ := dec.Token()
				if k != want[i].Key {
					t.Fatalf("key %d of %q is %v, spec order wants %s", i, s, k, want[i].Key)
				}
				_, _ = dec.Token()
			}
		}
		again, err := a.NormalizeSecret(s, nil)
		if err != nil || again != s {
			t.Fatalf("NormalizeSecret(%q) = %q, %v: not idempotent", s, again, err)
		}
		// The same parts typed with other padding, or pasted as one
		// value, store as the same bytes.
		padded := map[string]string{}
		for k, v := range trimmed {
			padded[k] = rapid.SampledFrom([]string{"", " ", "\t"}).Draw(t, "pad") + v + rapid.SampledFrom([]string{"", " "}).Draw(t, "pad")
		}
		if s2, err := a.NormalizeSecret("", padded); err != nil || s2 != s {
			t.Fatalf("padded parts store as %q (%v), not %q", s2, err, s)
		}
		if a.Type == "basic" {
			b64 := base64.StdEncoding.EncodeToString([]byte(s))
			for _, raw := range []string{b64, "Basic " + b64} {
				if s2, err := a.NormalizeSecret(raw, nil); err == nil && s2 != s {
					t.Fatalf("pasted %q stores as %q, not %q", raw, s2, s)
				}
			}
		}
	})
}

// TestPropOAuthWireSecretHoldsNoConnection (OA1): what a lease of an OAuth
// key hands out is the access token, or JSON of it and the key's extra
// fields; never the connection id kept in the stored secret.
func TestPropOAuthWireSecretHoldsNoConnection(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		a := Auth{Type: AuthOAuth2}
		n := rapid.IntRange(0, 4).Draw(t, "fields")
		keys := rapid.Permutation([]string{"developer_token", "refresh_token", "client_secret", "account_id", "tenant"}).Draw(t, "keys")
		fields := map[string]string{}
		for i := 0; i < n; i++ {
			a.Fields = append(a.Fields, AuthField{Key: keys[i], In: "header", Name: "X-" + keys[i], Optional: true})
			fields[keys[i]] = rapid.StringMatching(`[ ]?[a-z0-9"\\]{0,12}[ ]?`).Draw(t, "value")
		}
		// Junk keys the stored secret must not take.
		fields[OAuthConnectionField] = "zz-junk-conn"
		fields["access_token"] = "zz-junk-access"
		conn := "conn-" + rapid.StringMatching(`[A-Z]{12}`).Draw(t, "conn")
		access := rapid.StringMatching(`[a-z0-9._-]{1,24}`).Draw(t, "access")
		stored := a.OAuthStoredSecret(conn, fields)
		var m map[string]string
		if err := json.Unmarshal([]byte(stored), &m); err != nil || m[OAuthConnectionField] != conn {
			t.Fatalf("stored secret %q: %v", stored, err)
		}
		for k := range m {
			if k == "access_token" {
				t.Fatalf("stored secret %q holds an access token", stored)
			}
		}
		wire := OAuthWireSecret(access, OAuthFields(stored))
		if strings.Contains(wire, conn) || strings.Contains(wire, OAuthConnectionField) {
			t.Fatalf("wire secret %q holds the connection", wire)
		}
		parts := OAuthWireParts(wire)
		if parts["access_token"] != access {
			t.Fatalf("wire %q reads back access token %q, want %q", wire, parts["access_token"], access)
		}
		for _, f := range a.Fields {
			if v := strings.TrimSpace(fields[f.Key]); parts[f.Key] != v {
				t.Fatalf("field %s reads back %q, want %q", f.Key, parts[f.Key], v)
			}
		}
		if a.Value(wire) != "Bearer "+access {
			t.Fatalf("Value(%q) = %q", wire, a.Value(wire))
		}
	})
}

// TestPropForTenantStaysInPlace (OA1): whatever tenant a caller names, the
// tenant URLs keep their scheme, the tenant adds none of / @ : ? #, and a
// tenant that is not valid falls back to the block's default.
func TestPropForTenantStaysInPlace(t *testing.T) {
	templates := []string{
		"https://login.example.com/{tenant}/oauth2/v2.0/authorize",
		"https://{tenant}.auth.example.com/token",
		"https://api.example.com/t/{tenant}/userinfo?x=1",
	}
	tenant := rapid.OneOf(
		rapid.StringMatching(`[A-Za-z0-9][A-Za-z0-9.-]{0,20}`),
		rapid.String(),
		rapid.SampledFrom([]string{"", "a/b", "evil.com@x", "x:80", "a?b", "a#b", "..", "a..b", "-x", ".x", "a%2Fb", "common", strings.Repeat("a", 101)}),
	)
	rapid.Check(t, func(t *rapid.T) {
		c := &OAuthConfig{AuthorizeURL: templates[0], TokenURL: templates[1], UserinfoURL: templates[2], Tenant: "common"}
		tn := tenant.Draw(t, "tenant")
		got := c.ForTenant(tn)
		used := tn
		if !ValidTenant(tn) {
			used = "common"
		}
		for i, u := range []string{got.AuthorizeURL, got.TokenURL, got.UserinfoURL} {
			if want := strings.ReplaceAll(templates[i], TenantPlaceholder, used); u != want {
				t.Fatalf("tenant %q gives %q, want %q", tn, u, want)
			}
			p, err := url.Parse(u)
			if err != nil || p.Scheme != "https" || p.User != nil || p.Fragment != "" {
				t.Fatalf("tenant %q gives %q (%v)", tn, u, err)
			}
			tp, _ := url.Parse(templates[i])
			if i == 1 {
				if p.Host != used+".auth.example.com" {
					t.Fatalf("tenant %q moved the host to %q", tn, p.Host)
				}
			} else if p.Host != tp.Host || p.RawQuery != tp.RawQuery {
				t.Fatalf("tenant %q changed %q to %q", tn, templates[i], u)
			}
		}
		if strings.ContainsAny(used, "/@:?#") {
			t.Fatalf("tenant %q used", used)
		}
		if c.AuthorizeURL != templates[0] {
			t.Fatal("ForTenant wrote through to the block")
		}
	})
}
