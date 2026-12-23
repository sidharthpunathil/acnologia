package clientip

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// hopEntry draws one X-Forwarded-For entry a proxy could append, in any
// of the shapes proxies write, with the address it should read as.
func hopEntry() *rapid.Generator[[2]string] {
	return rapid.Custom(func(t *rapid.T) [2]string {
		a := rapid.IntRange(1, 254).Draw(t, "a")
		b := rapid.IntRange(0, 255).Draw(t, "b")
		v4 := fmt.Sprintf("203.0.%d.%d", b, a)
		v6 := fmt.Sprintf("2001:db8::%x", a)
		pad := rapid.SampledFrom([]string{"", " ", "  "}).Draw(t, "pad")
		var raw, want string
		switch rapid.IntRange(0, 7).Draw(t, "shape") {
		case 0:
			raw, want = v4, v4
		case 1:
			raw, want = v4+":"+fmt.Sprint(rapid.IntRange(1, 65535).Draw(t, "port")), v4
		case 2:
			raw, want = v6, v6
		case 3:
			raw, want = "["+v6+"]:443", v6
		case 4:
			raw, want = "["+v6+"]", v6
		case 5:
			raw, want = "::ffff:"+v4, v4
		case 6:
			raw, want = rapid.SampledFrom([]string{"unknown", "", "_hidden", "300.1.1.1", "1.2.3", "::g"}).Draw(t, "garbage"), ""
		case 7:
			raw, want = strings.ToUpper(v6), v6
		}
		return [2]string{pad + raw + pad, want}
	})
}

// clientJunk is what a client can put in front of the chain or in the
// headers it fully controls.
func clientJunk() *rapid.Generator[string] {
	return rapid.OneOf(
		rapid.SampledFrom([]string{"1.1.1.1", "10.0.0.1", "127.0.0.1", "::1", "8.8.8.8:53", "[2001:db8::bad]:1", "unknown", ""}),
		rapid.StringMatching(`[0-9a-f.:\[\] ]{0,20}`),
	)
}

// The client IP is the entry the trusted hop count names from the right
// of X-Forwarded-For (several header lines read as one list), parsed, or
// "" when it is no address or the chain is too short. Whatever the client
// put to the left of it, and whatever it sent as True-Client-IP or
// X-Real-IP, changes nothing. With a named header, only that header counts.
func TestPropForwardedIgnoresClientInput(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		hops := rapid.IntRange(0, 4).Draw(t, "hops")
		eff := max(hops, 1)
		appended := rapid.SliceOfN(hopEntry(), 0, eff).Draw(t, "appended")
		short := len(appended) < eff
		build := func(prefix []string) http.Header {
			var chain []string
			chain = append(chain, prefix...)
			for _, e := range appended {
				chain = append(chain, e[0])
			}
			h := http.Header{}
			// Split the list over 1 to 3 header lines.
			for len(chain) > 0 {
				n := rapid.IntRange(1, len(chain)).Draw(t, "line")
				h.Add("X-Forwarded-For", strings.Join(chain[:n], rapid.SampledFrom([]string{",", ", ", " ,"}).Draw(t, "sep")))
				chain = chain[n:]
			}
			for _, name := range []string{"True-Client-Ip", "X-Real-Ip", "Forwarded"} {
				if rapid.Bool().Draw(t, "set "+name) {
					h.Set(name, clientJunk().Draw(t, name))
				}
			}
			return h
		}
		var want string
		if !short {
			want = appended[0][1]
		}
		var prefix1 []string
		if !short {
			prefix1 = rapid.SliceOfN(clientJunk(), 0, 3).Draw(t, "client prefix")
		}
		got1 := Forwarded(build(prefix1), hops, "")
		if !short && got1 != want {
			t.Fatalf("hops %d, appended %q: got %q, want %q", hops, appended, got1, want)
		}
		if short && len(prefix1) == 0 && got1 != "" {
			t.Fatalf("a chain of %d shorter than %d hops read as %q", len(appended), eff, got1)
		}
		if !short {
			prefix2 := rapid.SliceOfN(clientJunk(), 0, 3).Draw(t, "other client prefix")
			if got2 := Forwarded(build(prefix2), hops, ""); got2 != got1 {
				t.Fatalf("the client's prefix moved the address: %q then %q", got1, got2)
			}
		}

		// A named header is all that counts.
		named := rapid.SampledFrom([]string{"Fly-Client-Ip", "Cf-Connecting-Ip", "X-Client-Ip"}).Draw(t, "named")
		e := hopEntry().Draw(t, "named value")
		h := build(nil)
		h.Set(named, e[0])
		if got := Forwarded(h, hops, named); got != e[1] {
			t.Fatalf("named header %s=%q read as %q, want %q", named, e[0], got, e[1])
		}

		// The middleware sets RemoteAddr to it, or keeps the socket's.
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = "192.0.2.10:5555"
		r.Header = build(prefix1)
		var seen string
		Middleware(hops, "")(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { seen = r.RemoteAddr })).ServeHTTP(httptest.NewRecorder(), r)
		wantSeen := Forwarded(r.Header, hops, "")
		if wantSeen == "" {
			wantSeen = "192.0.2.10:5555"
		}
		if seen != wantSeen {
			t.Fatalf("middleware set RemoteAddr %q, want %q", seen, wantSeen)
		}
	})
}
