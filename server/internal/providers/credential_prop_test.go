package providers

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// Every credential value Apply puts on the wire, once its prefix is taken
// off, is one of SecretVariants (when it is long enough to be scrubbed), so
// the redactor and the proxy's key scrub catch an upstream that echoes it.
// Secrets are stored the way NormalizeSecret stores them, with parts that
// hold URLs ("://"), JSON characters and colons.
func TestPropSecretVariantsCoverWire(t *testing.T) {
	plain := rapid.StringMatching(`[A-Za-z0-9:/{}"_.+=-]{1,24}`)
	// Values that hold a URL scheme or look like JSON.
	part := rapid.OneOf(plain, rapid.Custom(func(t *rapid.T) string {
		return plain.Draw(t, "head") + "://" + plain.Draw(t, "tail")
	}))
	login := rapid.OneOf(rapid.StringMatching(`[A-Za-z0-9/{}"_.+=-]{1,12}`), rapid.Just(`{"user"`))
	prefix := rapid.SampledFrom([]string{"", "Token ", "Bearer ", "key="})
	rapid.Check(t, func(t *rapid.T) {
		typ := rapid.SampledFrom([]string{"query", "header", "bearer", "basic", "fields", AuthOAuth2}).Draw(t, "type")
		a := Auth{Type: typ, Name: "X-Key", Prefix: prefix.Draw(t, "prefix")}
		var secret string
		switch typ {
		case "basic":
			secret = login.Draw(t, "login") + ":" + part.Draw(t, "password")
		case "fields", AuthOAuth2:
			n := rapid.IntRange(1, 4).Draw(t, "fields")
			parts := map[string]string{}
			for i := 0; i < n; i++ {
				k := string(rune('a'+i)) + "_key"
				in := rapid.SampledFrom([]string{"header", "query"}).Draw(t, "in")
				a.Fields = append(a.Fields, AuthField{Key: k, In: in, Name: "P-" + k, Prefix: prefix.Draw(t, "fprefix")})
				parts[k] = part.Draw(t, "part")
			}
			if typ == "fields" {
				var err error
				if secret, err = a.NormalizeSecret("", parts); err != nil {
					t.Fatalf("normalize: %v", err)
				}
			} else {
				parts["access_token"] = part.Draw(t, "access")
				secret = jsonObject(parts)
			}
		default:
			secret = part.Draw(t, "secret")
		}
		req, _ := http.NewRequest("GET", "https://api.example.com/x", nil)
		q := url.Values{}
		a.Apply(req, q, secret)
		var wire []string
		for name, vs := range req.Header {
			for _, v := range vs {
				wire = append(wire, strip(v, a, name))
			}
		}
		for name, vs := range q {
			for _, v := range vs {
				wire = append(wire, strip(v, a, name))
			}
		}
		variants := SecretVariants(secret)
		for _, w := range wire {
			if len(w) >= 8 && !slices.Contains(variants, w) {
				t.Fatalf("%s secret %q sends %q, not in %q", typ, secret, w, variants)
			}
		}
	})
}

// strip takes the auth's own prefix off a value Apply wrote under name.
func strip(v string, a Auth, name string) string {
	for _, f := range a.Fields {
		if http.CanonicalHeaderKey(f.Name) == http.CanonicalHeaderKey(name) || f.Name == name {
			return strings.TrimPrefix(v, f.Prefix)
		}
	}
	switch a.Type {
	case "basic":
		return strings.TrimPrefix(v, "Basic ")
	case "bearer", AuthOAuth2:
		if a.Prefix == "" {
			return strings.TrimPrefix(v, "Bearer ")
		}
	}
	return strings.TrimPrefix(v, a.Prefix)
}

func jsonObject(m map[string]string) string {
	var b strings.Builder
	b.WriteByte('{')
	first := true
	for k, v := range m {
		if !first {
			b.WriteByte(',')
		}
		first = false
		b.WriteString(quote(k) + ":" + quote(v))
	}
	b.WriteByte('}')
	return b.String()
}

func quote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}
