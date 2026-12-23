package clientip

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// xffEntry draws one X-Forwarded-For entry with the address it names, ""
// for junk: plain, with a port, bracketed, mapped, zoned, blank.
var xffEntry = rapid.Custom(func(t *rapid.T) [2]string {
	v4 := netip.AddrFrom4([4]byte{rapid.Byte().Draw(t, "a"), rapid.Byte().Draw(t, "b"), 7, rapid.Byte().Draw(t, "d")})
	v6 := netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, 14: rapid.Byte().Draw(t, "x"), 15: 1})
	switch rapid.IntRange(0, 10).Draw(t, "form") {
	case 0:
		return [2]string{v4.String(), v4.String()}
	case 1:
		return [2]string{v4.String() + ":8080", v4.String()}
	case 2:
		return [2]string{v6.String(), v6.String()}
	case 3:
		return [2]string{"[" + v6.String() + "]:443", v6.String()}
	case 4:
		return [2]string{"[" + v6.String() + "]", v6.String()}
	case 5:
		return [2]string{"::ffff:" + v4.String(), v4.String()}
	case 6:
		return [2]string{" " + v4.String() + " ", v4.String()}
	case 7:
		return [2]string{"fe80::1%eth0", "fe80::1%eth0"}
	case 8:
		return [2]string{"", ""}
	case 9: // a stray bracket is read leniently
		return [2]string{rapid.SampledFrom([]string{"[::1", "::1]"}).Draw(t, "bracket"), "::1"}
	}
	return [2]string{rapid.SampledFrom([]string{"unknown", "1.2.3", "1.2.3.4.5", "evil.example", "300.1.1.1", "_hidden", "1.2.3.4:x:y"}).Draw(t, "junk"), ""}
})

// TestPropForwardedFromTheRight (CI1): the client IP is the entry hops
// from the right of every X-Forwarded-For line read as one list, or none
// when that entry is no address or the list is shorter. With a named client
// IP header, that header alone counts: X-Forwarded-For, True-Client-IP and
// X-Real-IP change nothing.
func TestPropForwardedFromTheRight(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		h := http.Header{}
		var flat []string
		for range rapid.IntRange(0, 3).Draw(t, "lines") {
			var parts []string
			for range rapid.IntRange(1, 3).Draw(t, "entries") {
				e := xffEntry.Draw(t, "entry")
				parts = append(parts, e[0])
				flat = append(flat, e[1])
			}
			h.Add("X-Forwarded-For", strings.Join(parts, ","))
		}
		if rapid.Bool().Draw(t, "spoof") {
			h.Set("True-Client-IP", "9.9.9.9")
			h.Set("X-Real-IP", "8.8.8.8")
		}
		hops := rapid.IntRange(-1, 4).Draw(t, "hops")
		want := ""
		if n := max(hops, 1); len(flat) >= n {
			want = flat[len(flat)-n]
		}
		got := Forwarded(h, hops, "")
		if got != want {
			t.Fatalf("XFF %q hops %d: %q, want %q", h.Values("X-Forwarded-For"), hops, got, want)
		}
		if got != "" {
			if a, err := netip.ParseAddr(got); err != nil || a.String() != got || a.Is4In6() {
				t.Fatalf("%q is not a canonical address", got)
			}
		}
		// A named header alone decides.
		e := xffEntry.Draw(t, "header value")
		h2 := h.Clone()
		h2.Set("Fly-Client-Ip", e[0])
		if got := Forwarded(h2, hops, "Fly-Client-Ip"); got != e[1] {
			t.Fatalf("Fly-Client-IP %q read as %q, want %q", e[0], got, e[1])
		}
		h2.Del("X-Forwarded-For")
		h2.Set("X-Real-IP", "1.1.1.1")
		if got := Forwarded(h2, hops, "Fly-Client-Ip"); got != e[1] {
			t.Fatalf("other headers changed the named one's answer to %q", got)
		}

		// The middleware: True-Client-IP and X-Real-IP never move
		// RemoteAddr, and what it sets is what Forwarded says.
		var seen string
		mw := Middleware(hops, "")(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { seen = r.RemoteAddr }))
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = "192.0.2.10:5555"
		r.Header = h.Clone()
		mw.ServeHTTP(httptest.NewRecorder(), r)
		if want == "" && seen != "192.0.2.10:5555" || want != "" && seen != want {
			t.Fatalf("RemoteAddr became %q, Forwarded says %q", seen, want)
		}
		if seen == "9.9.9.9" || seen == "8.8.8.8" {
			t.Fatalf("a client header set RemoteAddr to %q", seen)
		}
	})
}
