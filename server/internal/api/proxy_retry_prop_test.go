package api

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// seqUp answers each key as the plan says and logs every attempt in order.
type seqUp struct {
	mu   sync.Mutex
	plan map[string]string
	log  []string
}

func (u *seqUp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	k := r.Header.Get("X-Key")
	u.mu.Lock()
	do, planned := u.plan[k]
	if planned && r.URL.Path == "/thing" {
		u.log = append(u.log, do)
	}
	u.mu.Unlock()
	switch do {
	case "drop":
		if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
			conn.Close()
		}
	case "refuse":
		w.WriteHeader(429)
		_, _ = io.WriteString(w, `{"error":"slow down"}`)
	case "fail":
		w.WriteHeader(503)
		_, _ = io.WriteString(w, `{"error":"down"}`)
	default:
		_, _ = io.WriteString(w, `{"ok":true}`)
	}
}

// A GET may be sent again, so when a later attempt cannot reach the
// upstream, the client gets the last answer an earlier attempt received
// (its status), never 502 upstream_unreachable; 502 only when no attempt
// got an answer.
func TestPropGetKeepsLastUpstreamAnswer(t *testing.T) {
	e, s := newFeatureEnv(t)
	s.Breakers.Spacing = 0
	up := &seqUp{}
	ts := httptest.NewServer(up)
	t.Cleanup(ts.Close)
	_, tok := e.app(map[string]any{"name": "x"})
	status := map[string]int{"refuse": 429, "fail": 503, "ok": 200}
	check := 0
	rapid.Check(t, propBudget(30, func(t *rapid.T) {
		check++
		slug := fmt.Sprintf("last-%d", check)
		var sv store.Service
		e.do(e.super, "POST", "/api/admin/services", map[string]any{"provider": "generic", "slug": slug, "name": slug, "base_url": ts.URL,
			"auth_type": "header", "auth_name": "X-Key", "max_attempts": 5}, 201, &sv)
		// A new generic service on the same base URL may borrow the keys
		// of the earlier ones (one account), so every key keeps its
		// behaviour for the whole run.
		plan := map[string]string{}
		var keys []map[string]any
		for j := range rapid.IntRange(2, 4).Draw(t, "keys") {
			k := fmt.Sprintf("%s-k%d", slug, j)
			plan[k] = rapid.SampledFrom([]string{"refuse", "drop", "drop", "fail", "ok"}).Draw(t, "behavior")
			keys = append(keys, map[string]any{"secret": k})
		}
		e.do(e.super, "POST", fmt.Sprintf("/api/admin/services/%d/keys", sv.ID), map[string]any{"keys": keys}, 201, nil)
		up.mu.Lock()
		if up.plan == nil {
			up.plan = map[string]string{}
		}
		for k, v := range plan {
			up.plan[k] = v
		}
		up.log = nil
		up.mu.Unlock()
		r, body := call(e.t, e, "GET", "/proxy/"+slug+"/thing", tok)
		up.mu.Lock()
		log := append([]string(nil), up.log...)
		up.mu.Unlock()
		want := 502
		for _, do := range log {
			if do != "drop" {
				want = status[do]
			}
		}
		if r.StatusCode != want {
			t.Fatalf("attempts %v: client got %d, want the last answer %d: %s", log, r.StatusCode, want, body)
		}
		if want != 502 && strings.Contains(body, "upstream_unreachable") {
			t.Fatalf("attempts %v: an earlier answer was hidden behind upstream_unreachable", log)
		}
	}))
}
