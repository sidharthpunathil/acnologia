package ctl

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"pgregory.net/rapid"
)

// propURL is a generated http(s) URL and the origin it stands for.
type propURL struct {
	raw    string
	origin string // "" when it is not an http(s) URL with a host
}

// genServerURL draws URLs for a handful of servers, written in the ways a
// person or a config file might: scheme and host in any case, the default
// port spelled out or not, user info, a path, a trailing slash, an IPv6
// host, a trailing dot.
func genServerURL(t *rapid.T, label string) propURL {
	scheme := rapid.SampledFrom([]string{"http", "https", "HTTPS", "Http", "ftp", ""}).Draw(t, label+"_scheme")
	host := rapid.SampledFrom([]string{"key.example.com", "KEY.Example.COM", "other.example.com", "key.example.com.", "127.0.0.1", "[::1]", "[::1%25en0]", "localhost"}).Draw(t, label+"_host")
	port := rapid.SampledFrom([]string{"", "default", "8443", "8080"}).Draw(t, label+"_port")
	user := rapid.SampledFrom([]string{"", "u@", "u:p@"}).Draw(t, label+"_user")
	path := rapid.SampledFrom([]string{"", "/", "/api/admin/me", "/x?y=1#z"}).Draw(t, label+"_path")

	ls := strings.ToLower(scheme)
	p := port
	if port == "default" {
		p = map[string]string{"http": "80", "https": "443"}[ls]
		if p == "" {
			p = "80"
		}
	}
	raw := host
	if p != "" {
		raw += ":" + p
	}
	raw = user + raw + path
	if scheme != "" {
		raw = scheme + "://" + raw
	}
	if ls != "http" && ls != "https" {
		return propURL{raw: raw}
	}
	// The origin by hand: lower case scheme and host, no default port.
	h := strings.ToLower(host)
	if strings.HasPrefix(h, "[") {
		h = strings.Replace(h, "%25", "%", 1)
	}
	if (ls == "http" && p == "80") || (ls == "https" && p == "443") {
		p = ""
	}
	o := ls + "://" + h
	if p != "" {
		o += ":" + p
	}
	return propURL{raw: raw, origin: o}
}

// TestPropAccessPasswordStaysWithOrigin: the site password is handed out
// for a target exactly when the target's origin (scheme, host in any case,
// default port or not) is the origin of ACNOLOGIA_ACCESS_URL, or of
// ACNOLOGIA_URL when that is unset.
func TestPropAccessPasswordStaysWithOrigin(t *testing.T) {
	t.Setenv("ACNOLOGIA_ACCESS_PASSWORD", "")
	t.Setenv("ACNOLOGIA_ACCESS_URL", "")
	t.Setenv("ACNOLOGIA_URL", "")
	t.Setenv("COGITO_ACCESS_PASSWORD", "")
	t.Setenv("COGITO_ACCESS_URL", "")
	t.Setenv("COGITO_URL", "")
	rapid.Check(t, func(t *rapid.T) {
		pw := rapid.SampledFrom([]string{"", "a-site-password"}).Draw(t, "password")
		bound := genServerURL(t, "bound")
		other := genServerURL(t, "url")
		byAccessURL := rapid.Bool().Draw(t, "by_access_url")
		target := genServerURL(t, "target")
		os.Setenv("ACNOLOGIA_ACCESS_PASSWORD", pw)
		if byAccessURL {
			os.Setenv("ACNOLOGIA_ACCESS_URL", bound.raw)
			os.Setenv("ACNOLOGIA_URL", other.raw)
		} else {
			os.Setenv("ACNOLOGIA_ACCESS_URL", "")
			os.Setenv("ACNOLOGIA_URL", bound.raw)
		}
		got := accessPasswordFor(target.raw)
		want := ""
		if pw != "" && bound.origin != "" && target.origin == bound.origin {
			want = pw
		}
		if got != want {
			t.Fatalf("bound %q, target %q: got %q, want %q (origins %q and %q)", bound.raw, target.raw, got, want, bound.origin, target.origin)
		}
	})
}

// TestPropAccessHeaderOnlyOnFirstOrigin: along any redirect chain between
// servers (one of them also reached as localhost, another origin), the site
// password reaches a hop only when the hop's origin is the first request's.
func TestPropAccessHeaderOnlyOnFirstOrigin(t *testing.T) {
	var mu sync.Mutex
	var hops []string // "<origin> <header>"
	var srvs []*httptest.Server
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hops = append(hops, "http://"+strings.ToLower(r.Host)+" "+r.Header.Get(accessHeader))
		mu.Unlock()
		// /hop/<i>/<j>/...: redirect to the server named next.
		rest := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/hop"), "/"), "/")
		if len(rest) == 0 || rest[0] == "" {
			_, _ = io.WriteString(w, "{}")
			return
		}
		i, _ := strconv.Atoi(rest[0])
		http.Redirect(w, r, hopBase(srvs, i)+"/hop/"+strings.Join(rest[1:], "/"), http.StatusFound)
	})
	for range 3 {
		s := httptest.NewServer(h)
		defer s.Close()
		srvs = append(srvs, s)
	}
	c := &cli{}
	rapid.Check(t, func(t *rapid.T) {
		// 0..2 are the servers by IP, 3 is server 0 by the name localhost.
		chain := rapid.SliceOfN(rapid.IntRange(0, 3), 1, 6).Draw(t, "chain")
		path := "/hop"
		for _, i := range chain[1:] {
			path += "/" + strconv.Itoa(i)
		}
		mu.Lock()
		hops = nil
		mu.Unlock()
		req, _ := http.NewRequest("GET", hopBase(srvs, chain[0])+path+"/", nil)
		req.Header.Set(accessHeader, "a-site-password")
		resp, err := c.httpClient(0).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		mu.Lock()
		defer mu.Unlock()
		if len(hops) != len(chain) {
			t.Fatalf("chain %v made %d hops", chain, len(hops))
		}
		first := strings.Fields(hops[0])[0]
		for k, hop := range hops {
			o, v, _ := strings.Cut(hop, " ")
			if (v != "") != (o == first) {
				t.Fatalf("chain %v: hop %d to %s carried %q, first origin %s", chain, k, o, v, first)
			}
		}
	})
}

func hopBase(srvs []*httptest.Server, i int) string {
	if i == 3 {
		return strings.Replace(srvs[0].URL, "127.0.0.1", "localhost", 1)
	}
	return srvs[i].URL
}

// terminalAtoms are the pieces server text is drawn from: escape
// sequences, C1 controls written as runes and as lone bytes, bidi controls,
// invalid UTF-8, a real U+FFFD, multibyte runes and plain text.
var terminalAtoms = []string{
	"\x1b[2J", "\x1b]52;c;ZWNobyBoaQ==\x07", "\x1b]8;;https://evil.example\x1b\\", "\u009b2K", "\x9b", "\x7f",
	"\u202e", "\u2066", "\u200f", "\x00", "\r", "\n", "\t", "\xff", "\xe2\x82", "\ufffd", "é", "日本", "🙂",
	"plain", " ", "a", "key-1", `"`, `\`,
}

func genTerminalText(t *rapid.T, label string) string {
	return strings.Join(rapid.SliceOfN(rapid.SampledFrom(terminalAtoms), 0, 12).Draw(t, label), "")
}

// safeForTerminal reports whether s is valid UTF-8 with no control or bidi
// rune other than those in allow.
func safeForTerminal(s, allow string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unsafeRune(r) && !strings.ContainsRune(allow, r) {
			return false
		}
	}
	return true
}

// TestPropServerTextSafeForTerminal: clean leaves valid UTF-8 with no
// control or bidi rune and changes text that has none of them not at all;
// clip is that, cut to at most n runes; cleanJSON of indented JSON keeps
// only newlines and tabs raw and still decodes to the same value.
func TestPropServerTextSafeForTerminal(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		s := genTerminalText(t, "s")
		c := clean(s)
		if !safeForTerminal(c, "") {
			t.Fatalf("clean(%q) = %q", s, c)
		}
		if safeForTerminal(s, "") && c != s {
			t.Fatalf("clean changed safe text %q to %q", s, c)
		}
		n := rapid.IntRange(3, 40).Draw(t, "n")
		cl := clip(s, n)
		if !safeForTerminal(cl, "") || utf8.RuneCountInString(cl) > n {
			t.Fatalf("clip(%q, %d) = %q", s, n, cl)
		}
		if utf8.RuneCountInString(c) <= n && cl != c {
			t.Fatalf("clip(%q, %d) = %q cut text that fit", s, n, cl)
		}

		// JSON as a server sends it, invalid bytes and all, then indented.
		vals := rapid.SliceOfN(rapid.Custom(func(t *rapid.T) string { return genTerminalText(t, "v") }), 1, 4).Draw(t, "values")
		raw := `{"a":[`
		for i, v := range vals {
			if i > 0 {
				raw += ","
			}
			raw += `"` + jsonBody(v) + `"`
		}
		raw += `],"b":{"c":"` + jsonBody(s) + `"}}`
		var want any
		if err := json.Unmarshal([]byte(raw), &want); err != nil {
			t.Fatalf("generated JSON %q: %v", raw, err)
		}
		ind, err := json.MarshalIndent(json.RawMessage(raw), "", "  ")
		if err != nil {
			// Invalid UTF-8 inside a string: print it the way --json does.
			ind = []byte(raw)
		}
		out := cleanJSON(ind)
		if !safeForTerminal(string(out), "\n\t\r") {
			t.Fatalf("cleanJSON(%q) = %q", ind, out)
		}
		var got any
		if err := json.Unmarshal(out, &got); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("cleanJSON(%q) = %q decodes to %#v (%v), want %#v", ind, out, got, err, want)
		}
	})
}

// jsonBody is s as the inside of a JSON string the way a careless server
// writes it: quotes, backslashes and C0 controls escaped, everything else
// (DEL, C1, bidi, invalid bytes) left raw.
func jsonBody(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c < 0x20:
			b.WriteString(`\u00`)
			b.WriteString(strconv.FormatInt(int64(c)>>4, 16))
			b.WriteString(strconv.FormatInt(int64(c)&15, 16))
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// TestPropVerifyLinkOnlyServerHost: a sign in link from the server is
// opened only when it is http(s) on the host the person typed (any case,
// any port), has no user info, is not opaque and is no downgrade from
// https; anything else yields the typed server's own page, unopened.
func TestPropVerifyLinkOnlyServerHost(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		sScheme := rapid.SampledFrom([]string{"http", "https"}).Draw(t, "server_scheme")
		sHost := rapid.SampledFrom([]string{"key.example.com", "127.0.0.1", "[::1]", "localhost"}).Draw(t, "server_host")
		server := sScheme + "://" + sHost + rapid.SampledFrom([]string{"", ":8080", ":443"}).Draw(t, "server_port")
		code := rapid.SampledFrom([]string{"WDJB-MJHT", "X Y", "a&b=c"}).Draw(t, "code")

		scheme := rapid.SampledFrom([]string{"https", "http", "HTTPS", "file", "javascript", "mailto", "smb", ""}).Draw(t, "scheme")
		sameHost := rapid.Bool().Draw(t, "same_host")
		host := rapid.SampledFrom([]string{"evil.example", sHost + ".evil.example", "evil.example/" + sHost, ""}).Draw(t, "other_host")
		if sameHost {
			host = rapid.SampledFrom([]string{sHost, strings.ToUpper(sHost)}).Draw(t, "host")
		}
		user := rapid.SampledFrom([]string{"", "", "u@", "u:p@"}).Draw(t, "user")
		opaque := rapid.IntRange(0, 4).Draw(t, "opaque") == 0
		port := rapid.SampledFrom([]string{"", ":5173", ":443"}).Draw(t, "port")
		link := scheme + "://" + user + host + port + "/cli/authorize?code=" + url.QueryEscape(code)
		if opaque {
			link = scheme + ":" + host + "/cli/authorize"
		}
		st := deviceStart{UserCode: code, VerificationURIComplete: link}
		if rapid.IntRange(0, 4).Draw(t, "uri_only") == 0 {
			st = deviceStart{UserCode: code, VerificationURI: strings.TrimSuffix(link, "?code="+url.QueryEscape(code))}
		}

		ls := strings.ToLower(scheme)
		want := !opaque && user == "" && sameHost && (ls == "https" || (ls == "http" && sScheme == "http"))
		got, ok := verifyLink(server, st)
		local := server + "/cli/authorize?code=" + url.QueryEscape(code)
		if ok != want {
			t.Fatalf("server %s, link %+v: ok %v, want %v (%q)", server, st, ok, want, got)
		}
		if !ok && got != local {
			t.Fatalf("server %s, link %+v: fallback %q, want %q", server, st, got, local)
		}
		if ok {
			u, err := url.Parse(got)
			if err != nil || !browserLink(got) || !strings.EqualFold(u.Hostname(), strings.Trim(sHost, "[]")) {
				t.Fatalf("server %s, link %+v: opened %q", server, st, got)
			}
		}
	})
}
