package agent

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/sidharthpunathil/acnologia/server/internal/providers"
)

// unpinnedMsg is what the model hears when nothing tells the harness where
// the API lives, so the test key goes nowhere.
const unpinnedMsg = "No docs URL from the operator or existing provider says where this API lives, so the operator's test key is not sent anywhere. " +
	"Submit without a live check and name the API host in your summary; the run waits for the operator to confirm it."

// pinKeyHost decides whether the operator's test key may be sent to baseURL.
// The model chooses base_url, and text on a fetched page could steer it to an
// attacker host, so the key only goes to the site the operator pointed at:
// the registrable domain of a URL they gave, or of the provider being updated.
// With nothing to pin to it refuses. It returns an empty string when sending
// is allowed, else a message for the model.
func (a *Agent) pinKeyHost(ctx context.Context, s *runState, baseURL string) string {
	u, err := url.Parse(baseURL)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil {
		return "base_url must be an absolute http(s) URL before a live check can run"
	}
	host := strings.ToLower(u.Hostname())
	allowed := a.pinnedDomains(ctx, s)
	if len(allowed) == 0 {
		if !s.pinNoted {
			s.pinNoted = true
			a.logf(ctx, s.run.ID, "info", "Test key not sent",
				"No docs URL or existing provider to compare "+host+" with, so the run waits for review.")
		}
		return unpinnedMsg
	}
	for _, d := range allowed {
		if HostWithin(host, d) {
			// The model picks the scheme too: the key only goes over plain
			// http to a host the operator gave as http themselves.
			if u.Scheme == "http" && !a.vouchedHTTP(ctx, s, host) {
				a.logf(ctx, s.run.ID, "error", "Live check blocked", "http://"+host+" would send the test key unencrypted")
				return "The operator's test key is only sent over https. Use https:// in base_url; if this API has no https endpoint, say so in your summary and submit without a live check."
			}
			return ""
		}
	}
	a.logf(ctx, s.run.ID, "error", "Live check blocked", fmt.Sprintf("%s is outside %s", host, strings.Join(allowed, ", ")))
	return fmt.Sprintf("The operator's test key may only be sent to %s, and base_url points at %s. "+
		"If this API really lives on another domain, say so in your summary and submit without a live check; the operator will confirm it.",
		strings.Join(allowed, " or "), host)
}

// pinnedDomains lists the registrable domains the operator vouched for.
func (a *Agent) pinnedDomains(ctx context.Context, s *runState) []string {
	seen := map[string]bool{}
	var out []string
	for _, raw := range a.vouchedURLs(ctx, s) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if !strings.Contains(raw, "://") {
			raw = "https://" + raw
		}
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" {
			continue
		}
		h := strings.ToLower(u.Hostname())
		if h == "github.com" || strings.HasSuffix(h, ".github.com") {
			continue // a repo link says nothing about where the API lives
		}
		if d := RegistrableDomain(h); d != "" && !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	return out
}

// vouchedHTTP reports whether the operator gave host itself with an http
// URL, in the run's URLs or the updated provider's own URLs.
func (a *Agent) vouchedHTTP(ctx context.Context, s *runState, host string) bool {
	for _, raw := range a.vouchedURLs(ctx, s) {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err == nil && u.Scheme == "http" && strings.EqualFold(u.Hostname(), host) {
			return true
		}
	}
	return false
}

// vouchedURLs are the URLs the operator gave the run, and the website, docs
// URL and base URL of the provider being updated.
func (a *Agent) vouchedURLs(ctx context.Context, s *runState) []string {
	out := append([]string{}, s.run.Input.URLs...)
	if s.fixedSlug != "" {
		if p, err := a.Store.GetProvider(ctx, s.fixedSlug); err == nil {
			out = append(out, p.Website, p.DocsURL)
			if spec, err := providers.DecodeSpec(p.Spec); err == nil {
				out = append(out, spec.BaseURL)
			}
		}
	}
	return out
}
