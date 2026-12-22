package providers

import (
	"errors"
	"strings"
	"testing"
)

func hostSpec(hosts ...Host) *Spec {
	return &Spec{
		BaseURL: "https://google-maps-scraper.omkar.cloud",
		Auth:    Auth{Type: "header", Name: "API-Key"},
		Hosts:   hosts,
	}
}

func TestHostSite(t *testing.T) {
	for base, want := range map[string]string{
		"https://google-maps-scraper.omkar.cloud": "omkar.cloud",
		"https://api.example.co.uk/v1":            "example.co.uk",
		"https://example.com":                     "example.com",
		"https://a.b.example.com":                 "b.example.com",
		"http://localhost:8080":                   "localhost",
		// Dropping the first label must not reach a suffix other tenants
		// share: each of these is its own site.
		"https://a.onrender.com":                      "a.onrender.com",
		"https://x.up.railway.app":                    "x.up.railway.app",
		"https://example.co.uk":                       "example.co.uk",
		"https://acme.web.val.run":                    "acme.web.val.run",
		"https://x.lambda-url.us-east-1.on.aws/":      "x.lambda-url.us-east-1.on.aws",
		"https://api.acme.vercel.app":                 "api.acme.vercel.app",
		"https://tiktok-scraper.omkar.cloud/v1/x?y=1": "omkar.cloud",
	} {
		if got := HostSite(base); got != want {
			t.Errorf("HostSite(%q) = %q, want %q", base, got, want)
		}
	}
}

func TestValidateHosts(t *testing.T) {
	ok := hostSpec(
		Host{Name: "tiktok-scraper", URL: "https://tiktok-scraper.omkar.cloud", Title: "TikTok Scraper", Group: "Social & Video"},
		Host{Name: "amazon", URL: "https://amazon-scraper.omkar.cloud/"},
	)
	var errs []string
	ok.validateHosts(func(f string, a ...any) { errs = append(errs, f) })
	if len(errs) > 0 {
		t.Fatalf("valid hosts rejected: %v", errs)
	}

	cases := map[string]Host{
		"other site":  {Name: "evil", URL: "https://evil.example.com"},
		"look alike":  {Name: "evil", URL: "https://evilomkar.cloud"},
		"ip address":  {Name: "ip", URL: "https://10.0.0.1"},
		"bad name":    {Name: "Tik Tok", URL: "https://tiktok-scraper.omkar.cloud"},
		"credentials": {Name: "u", URL: "https://user:pw@x.omkar.cloud"},
		"query":       {Name: "q", URL: "https://x.omkar.cloud/?a=1"},
		"scheme":      {Name: "f", URL: "ftp://x.omkar.cloud"},
	}
	for name, h := range cases {
		var errs []string
		hostSpec(h).validateHosts(func(f string, a ...any) { errs = append(errs, f) })
		if len(errs) == 0 {
			t.Errorf("%s: %+v accepted", name, h)
		}
	}

	var dup []string
	hostSpec(Host{Name: "a", URL: "https://a.omkar.cloud"}, Host{Name: "a", URL: "https://b.omkar.cloud"}).
		validateHosts(func(f string, a ...any) { dup = append(dup, f) })
	if len(dup) == 0 {
		t.Error("duplicate host names accepted")
	}
}

func TestHostsRaiseGuideAndOfferCaps(t *testing.T) {
	s := hostSpec()
	if maxGuideEndpoints(s) != 40 || maxOffers(s) != 50 {
		t.Fatal("caps changed for a spec without hosts")
	}
	s.Hosts = []Host{{Name: "a", URL: "https://a.omkar.cloud"}}
	if maxGuideEndpoints(s) <= 40 || maxOffers(s) <= 50 {
		t.Fatal("a spec with hosts keeps the small caps")
	}
}

func TestResolveHost(t *testing.T) {
	s := hostSpec(Host{Name: "tiktok-scraper", URL: "https://tiktok-scraper.omkar.cloud"})
	h, rest, ok, err := s.ResolveHost("~tiktok-scraper/videos/details")
	if err != nil || !ok || h.Name != "tiktok-scraper" || rest != "videos/details" {
		t.Fatalf("got %v %q %v %v", h, rest, ok, err)
	}
	_, rest, ok, err = s.ResolveHost("/~tiktok-scraper/videos/details")
	if err != nil || !ok || rest != "/videos/details" {
		t.Fatalf("leading slash: %q %v %v", rest, ok, err)
	}
	_, rest, ok, err = s.ResolveHost("~tiktok-scraper")
	if err != nil || !ok || rest != "" {
		t.Fatalf("bare host: %q %v %v", rest, ok, err)
	}
	if _, rest, ok, err = s.ResolveHost("search"); err != nil || ok || rest != "search" {
		t.Fatalf("plain path changed: %q %v %v", rest, ok, err)
	}
	if _, _, _, err = s.ResolveHost("~nope/x"); !errors.Is(err, ErrUnknownHost) {
		t.Fatalf("unknown host: %v", err)
	}
	// A spec without hosts leaves "~" paths alone, as before hosts existed.
	if _, rest, ok, err = hostSpec().ResolveHost("~user/x"); err != nil || ok || rest != "~user/x" {
		t.Fatalf("no hosts: %q %v %v", rest, ok, err)
	}
}

func TestHostSetChanged(t *testing.T) {
	a := hostSpec(Host{Name: "a", URL: "https://a.omkar.cloud", Title: "A"})
	b := hostSpec(Host{Name: "a", URL: "https://a.omkar.cloud", Title: "Renamed"})
	if HostSetChanged(a, b) {
		t.Error("a title change counted as a target change")
	}
	c := hostSpec(Host{Name: "a", URL: "https://other.omkar.cloud"})
	if !HostSetChanged(a, c) {
		t.Error("a URL change was missed")
	}
	if !HostSetChanged(a, hostSpec()) {
		t.Error("removing hosts was missed")
	}
}

func TestGuideRendersHostsAndGroups(t *testing.T) {
	s := hostSpec(
		Host{Name: "tiktok-scraper", URL: "https://tiktok-scraper.omkar.cloud", Title: "TikTok Scraper", Group: "Social & Video", Description: "Videos and users"},
		Host{Name: "amazon-scraper", URL: "https://amazon-scraper.omkar.cloud", Title: "Amazon Scraper", Group: "E-commerce"},
	)
	s.Guide = &Guide{Summary: "Scrapers.", Endpoints: []GuideEndpoint{
		{Group: "TikTok Scraper", Name: "Video details", Method: "GET", Path: "/~tiktok-scraper/videos/details"},
		{Group: "Amazon Scraper", Name: "Search", Method: "GET", Path: "/~amazon-scraper/search"},
		{Group: "TikTok Scraper", Name: "User profile", Method: "GET", Path: "/~tiktok-scraper/users/profile"},
	}}
	md := RenderGuide(GuideInput{Meta: GuideMeta{Slug: "omkar", Name: "Omkar Cloud"}, Spec: s, Ctx: GuideContext{Service: "omkar", PublicURL: "https://k.example"}})
	for _, want := range []string{"## APIs", "### Social & Video", "`/~tiktok-scraper`", "### E-commerce", "### TikTok Scraper", "#### User profile"} {
		if !strings.Contains(md, want) {
			t.Errorf("guide lacks %q", want)
		}
	}
	// Endpoints of one group stay together.
	if strings.Index(md, "#### User profile") > strings.Index(md, "### Amazon Scraper") {
		t.Error("grouped endpoints were not kept together")
	}
	doc := BuildGuide(GuideInput{Meta: GuideMeta{Slug: "omkar"}, Spec: s})
	if len(doc.Hosts) != 2 || doc.Hosts[0].Prefix != "/~tiktok-scraper" {
		t.Errorf("guide doc hosts: %+v", doc.Hosts)
	}
}

// A self-hosted server serves its products under paths of its own base URL,
// which may be an IP address: entries with a path url need no named domain.
func TestRelativeHosts(t *testing.T) {
	s := &Spec{BaseURL: "http://10.0.0.5:8000", Auth: Auth{Type: "header", Name: "X-Key"},
		Hosts: []Host{{Name: "amazon-scraper", URL: "/api/scrapers/amazon-scraper/call"}}}
	var errs []string
	s.validateHosts(func(f string, a ...any) { errs = append(errs, f) })
	if len(errs) > 0 {
		t.Fatalf("path entry rejected: %v", errs)
	}
	h := s.Hosts[0]
	if !h.Relative() || h.Resolve("https://box.example.com/") != "https://box.example.com/api/scrapers/amazon-scraper/call" {
		t.Fatalf("resolve: %s", h.Resolve("https://box.example.com/"))
	}
	if abs := (Host{URL: "https://a.omkar.cloud"}); abs.Relative() || abs.Resolve("https://x.y") != "https://a.omkar.cloud" {
		t.Fatal("an absolute entry keeps its own url")
	}
	for _, bad := range []string{"/a/../b", "/a?x=1", "/a#f", "//evil.example.com/x", "/a/./b"} {
		var errs []string
		(&Spec{BaseURL: "https://box.example.com", Hosts: []Host{{Name: "x", URL: bad}}}).validateHosts(func(f string, a ...any) { errs = append(errs, f) })
		if len(errs) == 0 {
			t.Errorf("path %q accepted", bad)
		}
	}
	// An absolute entry beside them still needs a named domain.
	s.Hosts = append(s.Hosts, Host{Name: "own", URL: "https://own.example.com"})
	errs = nil
	s.validateHosts(func(f string, a ...any) { errs = append(errs, f) })
	if len(errs) == 0 {
		t.Fatal("an absolute entry on an IP base_url accepted")
	}
}

func TestRegistrableDomain(t *testing.T) {
	for in, want := range map[string]string{
		"api.example.com": "example.com", "example.com": "example.com", "a.b.example.co.uk": "example.co.uk",
		"api.ibm.de": "ibm.de", "localhost": "localhost", "203.0.113.5": "203.0.113.5",
		// Shared hosting: a tenant is its own domain, the platform is nobody's.
		"acme.vercel.app": "acme.vercel.app", "vercel.app": "", "co.uk": "",
		// Platforms only the public suffix list knows.
		"a.web.val.run": "a.web.val.run", "x.bitbucket.io": "x.bitbucket.io", "x.azurestaticapps.net": "x.azurestaticapps.net",
		"x.streamlit.app": "x.streamlit.app", "x.lambda-url.us-east-1.on.aws": "x.lambda-url.us-east-1.on.aws",
		"x.koyeb.app": "x.koyeb.app", "x.gradio.live": "x.gradio.live",
		// One company's own API suffix still groups its hosts.
		"sheets.googleapis.com": "googleapis.com",
	} {
		if got := RegistrableDomain(in); got != want {
			t.Errorf("RegistrableDomain(%s) = %q, want %q", in, got, want)
		}
	}
}

// mcp.url must stay on base_url's site, and a public suffix is no site.
func TestMCPURLStaysOnSite(t *testing.T) {
	for base, cases := range map[string]map[string]bool{
		"https://example.co.uk":      {"https://example.co.uk/mcp": true, "https://mcp.example.co.uk/mcp": true, "https://evil.co.uk/mcp": false},
		"https://acme.onrender.com":  {"https://acme.onrender.com/mcp": true, "https://evil.onrender.com/mcp": false},
		"https://api.example.com/v1": {"https://mcp.example.com/mcp": true, "https://example.org/mcp": false},
	} {
		for mcp, ok := range cases {
			s := &Spec{BaseURL: base, MCP: &MCPConfig{URL: mcp}}
			var errs []string
			s.validateMCP(func(f string, a ...any) { errs = append(errs, f) })
			if got := len(errs) == 0; got != ok {
				t.Errorf("base %s, mcp.url %s: accepted=%v, want %v (%v)", base, mcp, got, ok, errs)
			}
		}
	}
}
