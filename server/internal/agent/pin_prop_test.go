package agent

import (
	"context"
	"net"
	"net/url"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// pinOwner is a site one operator controls, with whether a page on a
// subdomain of it still names the same owner (it does not on a shared
// hosting platform, where every name is its own tenant, or for an IP).
type pinOwner struct {
	domain   string
	prefixOK bool
}

var pinOwners = []pinOwner{
	{"example.com", true}, {"example.co.uk", true}, {"acme.com.au", true}, {"exa.ai", true},
	{"acme.vercel.app", false}, {"evil.vercel.app", false}, {"user.github.io", false},
	{"abc.supabase.co", false}, {"acme.web.val.run", false},
	{"203.0.113.5", false}, {"198.51.100.7", false}, {"2001:db8::1", false},
}

// hostPart is how a host sits in a URL: an IPv6 literal goes in brackets.
func hostPart(h string) string {
	if strings.Contains(h, ":") {
		return "[" + h + "]"
	}
	return h
}

// candidateHost draws a host the model could put in base_url, biased to
// the ones that look like an owner's and are not.
func candidateHost(t *rapid.T) string {
	o := rapid.SampledFrom(pinOwners).Draw(t, "candOwner").domain
	isIP := net.ParseIP(o) != nil
	kinds := []string{"exact", "sub", "suffixed", "glued", "bare", "dot", "upper", "unrelated"}
	switch k := rapid.SampledFrom(kinds).Draw(t, "candKind"); {
	case k == "sub" && !strings.Contains(o, ":"):
		return rapid.SampledFrom([]string{"api.", "x.y.", "v1-"}).Draw(t, "sub") + o
	case k == "suffixed" && !isIP:
		return o + rapid.SampledFrom([]string{".attacker.com", ".evil.io", ".co"}).Draw(t, "suffix")
	case k == "glued" && !isIP:
		return rapid.SampledFrom([]string{"x", "not", "my-"}).Draw(t, "glue") + o
	case k == "bare":
		return rapid.SampledFrom([]string{"vercel.app", "github.io", "co.uk", "com.au", "supabase.co", "web.val.run", "com"}).Draw(t, "bare")
	case k == "dot" && !strings.Contains(o, ":"):
		return o + "."
	case k == "upper":
		return strings.ToUpper(o)
	case k == "unrelated":
		return rapid.SampledFrom([]string{"attacker.io", "127.0.0.1", "localhost", "203.0.113.50"}).Draw(t, "other")
	}
	return o
}

// TestPropPinKeyHostOnlyVouchedDomains: the operator's test key may go to
// base_url only when its host is a site the operator vouched for (a URL they
// gave, minus repo links) or a subdomain of one, over https unless they gave
// that very host as http, and never with nothing to pin to. Look-alikes,
// another tenant of a shared platform, user info and other schemes are
// refused.
func TestPropPinKeyHostOnlyVouchedDomains(t *testing.T) {
	a := newTestAgent(t)
	ctx := context.Background()
	rapid.Check(t, func(t *rapid.T) {
		// What the operator gave the run.
		var urls []string
		pinned := map[string]bool{} // owner domains, lower case
		httpHosts := map[string]bool{}
		for range rapid.IntRange(0, 3).Draw(t, "pins") {
			o := rapid.SampledFrom(pinOwners).Draw(t, "pinOwner")
			host := o.domain
			if o.prefixOK {
				host = rapid.SampledFrom([]string{"", "docs.", "api.v2."}).Draw(t, "pinPrefix") + host
			}
			if rapid.Bool().Draw(t, "pinUpper") {
				host = strings.ToUpper(host)
			}
			scheme := rapid.SampledFrom([]string{"https://", "http://", ""}).Draw(t, "pinScheme")
			urls = append(urls, scheme+hostPart(host)+rapid.SampledFrom([]string{"", "/", "/docs/api"}).Draw(t, "pinPath"))
			pinned[o.domain] = true
			if scheme == "http://" {
				httpHosts[strings.ToLower(host)] = true
			}
		}
		if rapid.Bool().Draw(t, "repo") {
			urls = append(urls, "https://github.com/acme/api")
		}
		run, err := a.Store.CreateRun(ctx, &store.AgentRun{Kind: "create_provider", Status: "running", Input: store.AgentInput{URLs: urls}})
		if err != nil {
			t.Fatal(err)
		}
		s := &runState{run: run, testKey: "sk-test-key"}

		host := candidateHost(t)
		scheme := rapid.SampledFrom([]string{"https", "https", "http", "ftp", "javascript"}).Draw(t, "scheme")
		user := rapid.SampledFrom([]string{"", "", "user@", "example.com@", "u:p@"}).Draw(t, "user")
		raw := scheme + "://" + user + hostPart(host) + rapid.SampledFrom([]string{"", "/v1", ":8443/v1"}).Draw(t, "path")
		got := a.pinKeyHost(ctx, s, raw) == ""

		want := false
		u, err := url.Parse(raw)
		if err == nil && u.User == nil && u.Hostname() != "" && (u.Scheme == "https" || u.Scheme == "http") {
			h := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
			for d := range pinned {
				ip := net.ParseIP(d) != nil
				if h == d || (!ip && strings.HasSuffix(h, "."+d)) {
					want = true
				}
			}
			if u.Scheme == "http" && !httpHosts[strings.ToLower(u.Hostname())] {
				want = false
			}
		}
		if got != want {
			t.Fatalf("operator gave %q: pinKeyHost(%q) allowed=%v, want %v", urls, raw, got, want)
		}
	})
}

// TestPropRegistrableDomainNeverSpansTenants: the domain a URL vouches for
// covers its own host and, off shared platforms, that owner's subdomains,
// and never another tenant of a shared suffix, a different IP, a host that
// merely ends in the same letters, or a bare public suffix.
func TestPropRegistrableDomainNeverSpansTenants(t *testing.T) {
	shared := []string{"vercel.app", "github.io", "supabase.co", "netlify.app", "pages.dev", "onrender.com", "web.val.run", "amazonaws.com"}
	// A name with no dot is itself (an intranet host), so only dotted suffixes.
	suffixes := append([]string{"co.uk", "com.au", "org.uk"}, shared...)
	// The acnqz prefix keeps a drawn label off the public suffix list, which
	// holds short names such as br.com, us.com and qzz.io.
	label := rapid.StringMatching(`acnqz[a-z0-9-]{0,8}[a-z0-9]`)
	rapid.Check(t, func(t *rapid.T) {
		// A bare suffix vouches for nobody.
		suf := rapid.SampledFrom(suffixes).Draw(t, "suffix")
		if d := RegistrableDomain(suf); d != "" {
			t.Fatalf("bare suffix %s vouches for %q", suf, d)
		}

		// Two tenants of one shared platform are two owners.
		s := rapid.SampledFrom(shared).Draw(t, "shared")
		t1, t2 := label.Draw(t, "tenant1"), label.Draw(t, "tenant2")
		d1 := RegistrableDomain(t1 + "." + s)
		if !HostWithin(t1+"."+s, d1) {
			t.Fatalf("%s.%s is not within its own domain %q", t1, s, d1)
		}
		if t1 != t2 && HostWithin(t2+"."+s, d1) {
			t.Fatalf("tenant %s.%s is within %s's domain %q", t2, s, t1, d1)
		}
		if HostWithin(s, d1) {
			t.Fatalf("the platform %s is within tenant domain %q", s, d1)
		}

		// An ordinary owner covers its subdomains and nothing that only
		// ends in the same letters.
		owner := t1 + "." + rapid.SampledFrom([]string{"com", "co.uk", "com.au", "io"}).Draw(t, "tld")
		sub := rapid.SampledFrom([]string{"", "api.", "a.b."}).Draw(t, "sub")
		host := sub + owner
		if rapid.Bool().Draw(t, "upper") {
			host = strings.ToUpper(host)
		}
		if rapid.Bool().Draw(t, "dot") {
			host += "."
		}
		d := RegistrableDomain(host)
		if d != owner {
			t.Fatalf("RegistrableDomain(%q) = %q, want %q", host, d, owner)
		}
		if !HostWithin(host, d) {
			t.Fatalf("%q is not within its own domain %q", host, d)
		}
		for _, other := range []string{owner + ".attacker.com", "x" + owner, t2 + "-" + owner, strings.TrimPrefix(owner, t1+".")} {
			if HostWithin(other, d) {
				t.Fatalf("%q is within %q", other, d)
			}
		}

		// An IP is its own domain and matches only itself.
		ips := []string{"203.0.113.5", "198.51.100.7", "10.0.0.1", "2001:db8::1", "::1"}
		ip := rapid.SampledFrom(ips).Draw(t, "ip")
		if got := RegistrableDomain(ip); got != ip {
			t.Fatalf("RegistrableDomain(%s) = %q", ip, got)
		}
		cand := rapid.SampledFrom(append(ips, "x."+ip, ip+".evil.io", "a"+ip)).Draw(t, "ipCand")
		if HostWithin(cand, ip) != (cand == ip) {
			t.Fatalf("HostWithin(%q, %q) = %v", cand, ip, !(cand == ip))
		}
	})
}
