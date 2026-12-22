package agent

import (
	"net"
	"net/url"
	"strings"

	"github.com/sidharthpunathil/acnologia/server/internal/providers"
)

// RegistrableDomain is the part of host one owner controls, from the public
// suffix list plus a list of shared hosting platforms (see
// providers.RegistrableDomain). A tenant of a shared platform, or an IP
// address, is its own domain, and a bare suffix such as vercel.app returns
// "" because it vouches for nobody.
func RegistrableDomain(host string) string { return providers.RegistrableDomain(host) }

// HostWithin reports whether host is domain or a subdomain of it. An IP
// address only matches itself.
func HostWithin(host, domain string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	domain = strings.ToLower(domain)
	if host == "" || domain == "" {
		return false
	}
	if host == domain {
		return true
	}
	if net.ParseIP(strings.Trim(domain, "[]")) != nil {
		return false
	}
	return strings.HasSuffix(host, "."+domain)
}

// ProviderDomains are the registrable domains of a provider's website, docs
// URL and base URL: the sites that speak for it.
func ProviderDomains(website, docsURL, baseURL string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, raw := range []string{website, docsURL, baseURL} {
		raw = strings.TrimSpace(raw)
		if raw != "" && !strings.Contains(raw, "://") {
			raw = "https://" + raw
		}
		h := URLHost(raw)
		if h == "github.com" || strings.HasSuffix(h, ".github.com") {
			continue // a repo host is not the provider's site
		}
		if d := RegistrableDomain(h); d != "" && !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	return out
}

// OnDomains reports whether raw is an http(s) URL on one of domains.
func OnDomains(raw string, domains []string) bool {
	h := URLHost(raw)
	for _, d := range domains {
		if HostWithin(h, d) {
			return true
		}
	}
	return false
}

// URLHost is the lower case host of an absolute http(s) URL with no user
// info, or "" when raw is anything else.
func URLHost(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}
