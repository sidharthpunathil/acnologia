package providers

import (
	"net"
	"strings"

	"golang.org/x/net/publicsuffix"
)

// sharedSuffixes are hosting platforms where every customer gets a name
// under the platform's domain. Two tenants there share a parent domain but
// not an owner, so a host under one of these only vouches for itself. The
// public suffix list covers most of them; this list keeps the ones it
// misses (railway.app, amazonaws.com, modal.run and others).
var sharedSuffixes = []string{
	"vercel.app", "now.sh", "netlify.app", "pages.dev", "workers.dev", "trycloudflare.com",
	"github.io", "gitlab.io", "githubusercontent.com", "herokuapp.com", "onrender.com",
	"railway.app", "fly.dev", "supabase.co", "supabase.in", "firebaseapp.com", "web.app",
	"appspot.com", "run.app", "cloudfunctions.net", "amazonaws.com", "cloudfront.net",
	"azurewebsites.net", "azure-api.net", "azureedge.net", "cloudapp.net", "windows.net",
	"ondigitalocean.app", "readthedocs.io", "gitbook.io", "notion.site", "deno.dev",
	"glitch.me", "repl.co", "replit.app", "replit.dev", "ngrok.io", "ngrok.app",
	"ngrok-free.app", "hf.space", "modal.run", "surge.sh", "webflow.io", "framer.app",
	"framer.website", "blogspot.com", "wixsite.com", "pythonanywhere.com", "bubbleapps.io",
	"on.aws", "koyeb.app", "gradio.live",
}

// ownedSuffixes are private public suffixes one company runs for its own
// APIs (Google serves sheets.googleapis.com and youtube.googleapis.com from
// googleapis.com), so their hosts group under the suffix as one site.
var ownedSuffixes = []string{"googleapis.com"}

// RegistrableDomain is the part of host one owner controls: its public
// suffix plus one label, from the public suffix list (ICANN and private
// entries, so co.uk, onrender.com and web.val.run all count as suffixes).
// A host on a shared hosting platform, or an IP address, is its own domain,
// a name with no dot is itself, and a bare suffix such as vercel.app or
// co.uk returns "" because it vouches for nobody.
func RegistrableDomain(host string) string {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if host == "" || net.ParseIP(strings.Trim(host, "[]")) != nil {
		return host
	}
	for _, s := range sharedSuffixes {
		if host == s {
			return ""
		}
		if strings.HasSuffix(host, "."+s) {
			return host
		}
	}
	for _, s := range ownedSuffixes {
		if host == s || strings.HasSuffix(host, "."+s) {
			return s
		}
	}
	if !strings.Contains(host, ".") {
		return host
	}
	d, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil {
		return "" // host is itself a public suffix, or malformed
	}
	return d
}
