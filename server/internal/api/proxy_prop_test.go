package api

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// An app with a limit is never let through when its usage cannot be read:
// the request gets 503 limits_unavailable with a Retry-After and reaches no
// upstream. An app with no limit needs no usage read and is served; once
// usage reads again, the limited app is served too.
func TestPropAdmissionFailsClosed(t *testing.T) {
	e, _ := newFeatureEnv(t)
	up, _ := e.upstream("adm", nil, "adm-key-0001")
	_, free := e.app(map[string]any{"name": "free"})
	ctx := context.Background()
	n := 0
	rapid.Check(t, propBudget(10, func(t *rapid.T) {
		n++
		kind := rapid.SampledFrom([]string{"daily_requests", "monthly_requests", "daily_budget", "monthly_budget"}).Draw(t, "limit")
		var v any = rapid.IntRange(1000, 5000).Draw(t, "requests")
		if strings.HasSuffix(kind, "budget") {
			v = float64(rapid.IntRange(100, 900).Draw(t, "budget"))
		}
		_, tok := e.app(map[string]any{"name": fmt.Sprint("lim", n), "limits": map[string]any{kind: v}})
		if _, err := e.st.DB.ExecContext(ctx, `ALTER TABLE app_usage RENAME TO app_usage_off`); err != nil {
			t.Fatal(err)
		}
		restored := false
		restore := func() {
			if !restored {
				restored = true
				if _, err := e.st.DB.ExecContext(ctx, `ALTER TABLE app_usage_off RENAME TO app_usage`); err != nil {
					t.Fatal(err)
				}
			}
		}
		defer restore()
		before := up.total.Load()
		method := rapid.SampledFrom([]string{"GET", "POST"}).Draw(t, "method")
		for i := range rapid.IntRange(1, 3).Draw(t, "calls") {
			r, body := call(e.t, e, method, fmt.Sprintf("/proxy/adm/x/%d/%d", n, i), tok)
			if r.StatusCode != 503 || !strings.Contains(body, "limits_unavailable") || r.Header.Get("Retry-After") == "" {
				t.Fatalf("a %s limit with unreadable usage: %d %s", kind, r.StatusCode, body)
			}
		}
		if got := up.total.Load(); got != before {
			t.Fatalf("a refused request reached the upstream %d times", got-before)
		}
		if r, body := call(e.t, e, "GET", fmt.Sprintf("/proxy/adm/free/%d", n), free); r.StatusCode != 200 {
			t.Fatalf("an app with no limit: %d %s", r.StatusCode, body)
		}
		restore()
		if r, body := call(e.t, e, "GET", fmt.Sprintf("/proxy/adm/again/%d", n), tok); r.StatusCode != 200 {
			t.Fatalf("usage reads again, the app is still refused: %d %s", r.StatusCode, body)
		}
	}))
}

type idemEntry struct {
	body, answer string
	status       int
}

// Idempotency-Key against a model: a request is replayed (no upstream
// call) exactly when the same token sent the same key earlier with the
// same body and got a storable answer (not 408, 425, 429 or a 5xx); the
// same token and key with another body then gets 422; another token of the
// app never sees it. A replay is answered even past the app's request
// limit and adds nothing to its usage.
func TestPropIdempotencyModel(t *testing.T) {
	e, s := newFeatureEnv(t)
	up, sv := e.upstream("idem", nil, "idem-key-0001")
	var next atomic.Int32
	up.answer = func(_ string, r *http.Request) (int, map[string]string, string) {
		b, _ := io.ReadAll(r.Body)
		st := int(next.Load())
		return st, nil, fmt.Sprintf(`{"status":%d,"echo":%q,"n":%d}`, st, b, up.total.Load())
	}
	ctx := context.Background()
	keys, err := e.st.ListKeys(ctx, sv.ID, true)
	if err != nil || len(keys) != 1 {
		t.Fatalf("keys %v %v", keys, err)
	}
	n := 0
	rapid.Check(t, propBudget(15, func(t *rapid.T) {
		n++
		limit := rapid.IntRange(1, 3).Draw(t, "daily requests")
		appID, tok0 := e.app(map[string]any{"name": fmt.Sprint("idem", n), "limits": map[string]any{"daily_requests": limit}})
		toks := []string{tok0}
		for i := range rapid.IntRange(1, 2).Draw(t, "more tokens") {
			toks = append(toks, e.newAppToken(appID, map[string]any{"name": fmt.Sprint("t", i)}).Token)
		}
		model := map[string]idemEntry{}
		usage := func() store.AppUsage {
			u, err := e.st.GetAppUsage(ctx, appID, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			return u
		}
		for step := range rapid.IntRange(5, 20).Draw(t, "steps") {
			ti := rapid.IntRange(0, len(toks)-1).Draw(t, fmt.Sprint("token", step))
			key := rapid.SampledFrom([]string{"a", "b", "c"}).Draw(t, fmt.Sprint("key", step))
			body := rapid.SampledFrom([]string{`{"amount":1}`, `{"amount":2}`}).Draw(t, fmt.Sprint("body", step))
			status := rapid.SampledFrom([]int{200, 201, 400, 404, 408, 425, 429, 500, 503}).Draw(t, fmt.Sprint("status", step))
			next.Store(int32(status))
			mk := fmt.Sprint(ti, "/", key)
			hits, u0 := up.total.Load(), usage()
			r, got := callBody(e.t, e, "POST", "/proxy/idem/charge", toks[ti], body, "Idempotency-Key", key)
			ran := up.total.Load() - hits
			replayed := r.Header.Get("Idempotent-Replayed") == "true"
			if prev, ok := model[mk]; ok {
				u1 := usage()
				if u1.TodayRequests != u0.TodayRequests || u1.TodayCost != u0.TodayCost {
					t.Fatalf("step %d: a replay or refusal recorded usage %+v -> %+v", step, u0, u1)
				}
				if ran != 0 {
					t.Fatalf("step %d: a stored key reached the upstream again", step)
				}
				if prev.body == body {
					if !replayed || r.StatusCode != prev.status || got != prev.answer {
						t.Fatalf("step %d: want the replay of %d %s, got %d replayed=%v %s", step, prev.status, prev.answer, r.StatusCode, replayed, got)
					}
				} else if r.StatusCode != 422 || !strings.Contains(got, "idempotency_key_reused") {
					t.Fatalf("step %d: the key again with another body: %d %s", step, r.StatusCode, got)
				}
			} else {
				if replayed {
					t.Fatalf("step %d: replayed an answer this token never stored (key %s): %s", step, key, got)
				}
				switch {
				case ran == 1:
					if r.StatusCode != status {
						t.Fatalf("step %d: the upstream answered %d, the client got %d %s", step, status, r.StatusCode, got)
					}
					if status != 408 && status != 425 && status != 429 && status < 500 {
						model[mk] = idemEntry{body: body, answer: got, status: status}
					}
				case ran == 0 && r.StatusCode == 429 && strings.Contains(got, "daily_requests"):
					// Refused by the request limit: nothing stored.
				default:
					t.Fatalf("step %d: a new key ran %d times and answered %d %s", step, ran, r.StatusCode, got)
				}
			}
			// The verdicts a 429 or 5xx leave on the key and the breaker are
			// not what this checks.
			if status == 429 || status >= 500 || status == 408 || status == 425 {
				e.do(e.super, "POST", fmt.Sprintf("/api/admin/keys/%d/reset", keys[0].ID), nil, 200, nil)
				s.Breakers.Reset(sv.ID)
			}
		}
	}))
}

// However many requests with one token, Idempotency-Key and body race,
// the upstream runs it once; the others get 409 idempotency_in_progress
// with a Retry-After, or the replay, and a request after them replays.
func TestPropIdempotencyConcurrentOnce(t *testing.T) {
	e, _ := newFeatureEnv(t)
	up, _ := e.upstream("race", nil, "race-key-0001", "race-key-0002")
	var gate atomic.Pointer[chan struct{}]
	up.answer = func(string, *http.Request) (int, map[string]string, string) {
		if g := gate.Load(); g != nil {
			select {
			case <-*g:
			case <-time.After(2 * time.Second):
			}
		}
		return 200, nil, `{"ok":true}`
	}
	_, tok := e.app(map[string]any{"name": "racer"})
	n := 0
	rapid.Check(t, propBudget(12, func(t *rapid.T) {
		n++
		workers := rapid.IntRange(2, 24).Draw(t, "requests")
		hold := time.Duration(rapid.IntRange(0, 30).Draw(t, "hold ms")) * time.Millisecond
		key := fmt.Sprint("once-", n)
		g := make(chan struct{})
		gate.Store(&g)
		before := up.total.Load()
		start := make(chan struct{})
		var wg sync.WaitGroup
		codes := make([]int, workers)
		replays := make([]bool, workers)
		retry := make([]string, workers)
		for i := range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				req, _ := http.NewRequest("POST", e.srv.URL+"/proxy/race/send", strings.NewReader(`{"x":1}`))
				req.Header.Set("Authorization", "Bearer "+tok)
				req.Header.Set("Idempotency-Key", key)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				codes[i], replays[i], retry[i] = resp.StatusCode, resp.Header.Get("Idempotent-Replayed") == "true", resp.Header.Get("Retry-After")
			}()
		}
		close(start)
		time.Sleep(hold)
		close(g)
		wg.Wait()
		gate.Store(nil)
		if ran := up.total.Load() - before; ran != 1 {
			t.Fatalf("%d racing requests ran %d times upstream: %v", workers, ran, codes)
		}
		fresh := 0
		for i, c := range codes {
			switch {
			case c == 200 && !replays[i]:
				fresh++
			case c == 200 && replays[i]:
			case c == 409 && retry[i] != "":
			default:
				t.Fatalf("request %d: %d (replayed %v, Retry-After %q)", i, c, replays[i], retry[i])
			}
		}
		if fresh != 1 {
			t.Fatalf("%d requests got a fresh answer: %v", fresh, codes)
		}
		r, _ := callBody(e.t, e, "POST", "/proxy/race/send", tok, `{"x":1}`, "Idempotency-Key", key)
		if r.StatusCode != 200 || r.Header.Get("Idempotent-Replayed") != "true" {
			t.Fatalf("after the race the key does not replay: %d", r.StatusCode)
		}
	}))
}

// An event stream reaches the client event by event, with the response
// cache on and with or without an Idempotency-Key: the upstream sends the
// next event only after the client has read the last one, so a proxy that
// buffered the answer would never finish.
func TestPropEventStreamNeverBuffered(t *testing.T) {
	e, _ := newFeatureEnv(t)
	var acks atomic.Pointer[chan struct{}]
	var events atomic.Int32
	_, tok := e.app(map[string]any{"name": "streamer"})
	sse := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "public, max-age=60")
		w.WriteHeader(200)
		ack := *acks.Load()
		for i := range int(events.Load()) {
			_, _ = fmt.Fprintf(w, "data: %d\n\n", i)
			w.(http.Flusher).Flush()
			select {
			case <-ack:
			case <-time.After(3 * time.Second):
				return
			}
		}
	})
	ts := httptest.NewServer(sse)
	t.Cleanup(ts.Close)
	var sv store.Service
	e.do(e.super, "POST", "/api/admin/services", map[string]any{"provider": "generic", "slug": "sse", "name": "sse", "base_url": ts.URL, "auth_type": "header", "auth_name": "X-Key"}, 201, &sv)
	e.do(e.super, "POST", fmt.Sprintf("/api/admin/services/%d/keys", sv.ID), map[string]any{"keys": []map[string]any{{"secret": "sse-key-0001"}}}, 201, nil)
	n := 0
	rapid.Check(t, propBudget(8, func(t *rapid.T) {
		n++
		k := rapid.IntRange(2, 5).Draw(t, "events")
		events.Store(int32(k))
		ack := make(chan struct{})
		acks.Store(&ack)
		method := rapid.SampledFrom([]string{"GET", "POST"}).Draw(t, "method")
		req, _ := http.NewRequest(method, fmt.Sprintf("%s/proxy/sse/stream/%d", e.srv.URL, n), nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		if rapid.Bool().Draw(t, "idempotency key") {
			req.Header.Set("Idempotency-Key", fmt.Sprint("sse-", n))
		}
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		resp, err := http.DefaultClient.Do(req.WithContext(ctx))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		rd := bufio.NewReader(resp.Body)
		for i := range k {
			deadline := time.Now().Add(2 * time.Second)
			for {
				line, err := rd.ReadString('\n')
				if err != nil {
					t.Fatalf("event %d of %d never came on its own (buffered?): %v", i, k, err)
				}
				if strings.HasPrefix(line, "data: ") {
					if strings.TrimSpace(strings.TrimPrefix(line, "data: ")) != fmt.Sprint(i) {
						t.Fatalf("event %d read as %q", i, line)
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("event %d late", i)
				}
			}
			select {
			case ack <- struct{}{}:
			case <-time.After(3 * time.Second):
				t.Fatalf("the upstream stopped waiting after event %d", i)
			}
		}
	}))
}
