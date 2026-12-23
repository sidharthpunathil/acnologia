package api

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// headerKey is a key made of header name characters, so an upstream can
// echo it in a header name.
const headerKey = "Echokey-0123456789abc"

// An Idempotency-Key replay never hands out the key that served the first
// request, in the body or in a header name, whatever the app's mode was
// when the answer was stored and is when it is replayed (an app that may
// read the key can become proxy only in between), for a success and for an
// error answer alike.
func TestPropIdempotentReplayNeverHoldsKey(t *testing.T) {
	t.Parallel()
	e, _ := newFeatureEnv(t)
	for slug, key := range map[string]string{"echo": echoSecret, "echoh": headerKey} {
		up, _ := e.upstream(slug, nil, key)
		up.answer = func(k string, r *http.Request) (int, map[string]string, string) {
			code, hdr, body := echoUpstream(k, r)
			hdr["X-Seen-"+k] = "1"
			return code, hdr, body
		}
	}
	n := 0
	rapid.Check(t, func(rt *rapid.T) {
		n++
		slug := rapid.SampledFrom([]string{"echo", "echoh"}).Draw(rt, "service")
		key := map[string]string{"echo": echoSecret, "echoh": headerKey}[slug]
		path := rapid.SampledFrom([]string{"/plain", "/fail"}).Draw(rt, "path")
		first := rapid.SampledFrom([]string{"both", "proxy"}).Draw(rt, "first_mode")
		then := rapid.SampledFrom([]string{"both", "proxy"}).Draw(rt, "replay_mode")
		id, tok := e.app(map[string]any{"name": fmt.Sprint("app", n), "mode": first})
		idem := fmt.Sprint("k-", n)
		r1, b1 := callBody(t, e, "POST", "/proxy/"+slug+path, tok, `{}`, "Idempotency-Key", idem)
		if first == "proxy" && (hasKeyForm(b1, key) || headerNameHolds(r1.Header, key)) {
			rt.Fatalf("a proxy only app read the key: %s", b1)
		}
		e.do(e.super, "PATCH", "/api/admin/apps/"+itoa(int(id)), map[string]any{"mode": then}, 200, nil)
		r2, b2 := callBody(t, e, "POST", "/proxy/"+slug+path, tok, `{}`, "Idempotency-Key", idem)
		if r2.Header.Get("Idempotent-Replayed") != "true" {
			rt.Fatalf("not a replay: %d %s", r2.StatusCode, b2)
		}
		if hasKeyForm(b2, key) || headerNameHolds(r2.Header, key) {
			rt.Fatalf("replay (%s then %s) holds the key: %v %s", first, then, r2.Header, b2)
		}
	})
}

func headerNameHolds(h http.Header, key string) bool {
	for name := range h {
		if strings.Contains(strings.ToLower(name), strings.ToLower(key)) {
			return true
		}
	}
	return false
}
