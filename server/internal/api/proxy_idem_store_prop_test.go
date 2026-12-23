package api

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"pgregory.net/rapid"
)

// TestPropIdempotentRetryRunsOnce: for any response cache size (off,
// tiny, roomy), any burst of unrelated cacheable traffic and any number of
// restarts between retries, repeating a request with the same token,
// Idempotency-Key and body reaches the provider once. A storable first
// answer is replayed as it was; one that could not be kept (an event
// stream, or over the size cap) is refused with 422
// idempotency_unreplayable, never run again.
func TestPropIdempotentRetryRunsOnce(t *testing.T) {
	type world struct {
		e       *env
		restart func() *env
	}
	var mu sync.Mutex
	hits := map[string]int{}
	answers := map[string]string{"small": `{"ok":"` + strings.Repeat("s", 1000) + `"}`, "mid": strings.Repeat("m", 1<<20+1),
		"big": strings.Repeat("b", idemMaxBody+1), "sse": "data: one\n\ndata: two\n\n"}
	var worlds []*world
	for _, size := range []int64{0, 16 << 10, 8 << 20} {
		e, restart := newIdemEnv(t, size)
		pay, _ := e.upstream("pay", nil, "k1")
		pay.answer = func(_ string, r *http.Request) (int, map[string]string, string) {
			mu.Lock()
			hits[r.URL.Path]++
			mu.Unlock()
			kind := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			if kind == "sse" {
				return 200, map[string]string{"Content-Type": "text/event-stream"}, answers[kind]
			}
			return 201, map[string]string{"X-Order": r.URL.Path}, answers[kind]
		}
		pages, _ := e.upstream("pages", map[string]any{"cache_ttl_sec": 60}, "k2")
		pages.answer = func(_ string, r *http.Request) (int, map[string]string, string) {
			return 200, nil, `{"page":"` + r.URL.Path + strings.Repeat("x", 2000) + `"}`
		}
		worlds = append(worlds, &world{e: e, restart: restart})
	}
	n := 0
	rapid.Check(t, func(rt *rapid.T) {
		n++
		if n > 12 { // each case moves megabytes and may restart a server
			return
		}
		w := rapid.SampledFrom(worlds).Draw(rt, "cache")
		_, tok := w.e.app(map[string]any{"name": fmt.Sprint("idem", n)})
		kind := rapid.SampledFrom([]string{"small", "small", "mid", "big", "sse"}).Draw(rt, "answer")
		path := fmt.Sprintf("/proxy/pay/order/%d/%s", n, kind)
		body := fmt.Sprintf(`{"order":%d}`, n)
		key := fmt.Sprint("order-", n)
		r1, b1 := callBody(t, w.e, "POST", path, tok, body, "Idempotency-Key", key)
		if r1.StatusCode >= 300 || b1 != answers[kind] {
			rt.Fatalf("first call: %d, %d bytes", r1.StatusCode, len(b1))
		}
		replayable := kind == "small" || kind == "mid"
		for i := range rapid.IntRange(1, 3).Draw(rt, "retries") {
			for j := range rapid.IntRange(0, 10).Draw(rt, "noise") {
				call(t, w.e, "GET", fmt.Sprintf("/proxy/pages/p/%d/%d", n, j), tok)
			}
			if rapid.IntRange(0, 3).Draw(rt, "restart") == 0 {
				w.e = w.restart()
				w.e.do(w.e.super, "POST", "/api/auth/login", map[string]any{"email": "root@x.io", "password": "supersecret1"}, 200, nil)
			}
			r, b := callBody(t, w.e, "POST", path, tok, body, "Idempotency-Key", key)
			if replayable {
				if r.Header.Get("Idempotent-Replayed") != "true" || r.StatusCode != r1.StatusCode || b != b1 || r.Header.Get("X-Order") != path[len("/proxy/pay"):] {
					rt.Fatalf("retry %d of a %s answer: %d replayed=%q, %d bytes", i, kind, r.StatusCode, r.Header.Get("Idempotent-Replayed"), len(b))
				}
			} else if r.StatusCode != 422 || !strings.Contains(b, "idempotency_unreplayable") {
				rt.Fatalf("retry %d of a %s answer: %d %.200s", i, kind, r.StatusCode, b)
			}
			mu.Lock()
			h := hits[path[len("/proxy/pay"):]]
			mu.Unlock()
			if h != 1 {
				rt.Fatalf("retry %d of a %s answer: the provider got %d calls", i, kind, h)
			}
		}
	})
}
