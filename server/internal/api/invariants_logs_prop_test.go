package api

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/keyscrub"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// lockedBuf is a log sink safe for concurrent writers.
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// However a proxied request fails (refused dial, a reset after the request
// was sent, a 4xx that quotes the key), no event row and no request log
// line carries the request's query string, any of its query values, the
// app token or any form of the pool key.
func TestPropEventsAndLogsCarryNoQueryOrSecret(t *testing.T) {
	logs := &lockedBuf{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	e, _ := newFeatureEnv(t)
	// A port nothing listens on.
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	closed := "http://" + ln.Addr().String()
	ln.Close()
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/reset" {
			if c, _, err := http.NewResponseController(w).Hijack(); err == nil {
				c.Close()
			}
			return
		}
		w.WriteHeader(400)
		_, _ = fmt.Fprintf(w, `{"error":{"message":"bad key %s%s"}}`, r.URL.Query().Get("api_key"), r.Header.Get("X-Key"))
	}))
	t.Cleanup(echo.Close)
	_, tok := e.app(map[string]any{"name": "x"})
	ctx := context.Background()
	check := 0
	rapid.Check(t, propBudget(30, func(t *rapid.T) {
		check++
		auth := rapid.SampledFrom([]string{"query", "header"}).Draw(t, "auth")
		target := rapid.SampledFrom([]string{"closed", "reset", "echo"}).Draw(t, "upstream")
		base := echo.URL
		if target == "closed" {
			base = closed
		}
		name := "X-Key"
		if auth == "query" {
			name = "api_key"
		}
		slug := fmt.Sprintf("leak-%d", check)
		secret := fmt.Sprintf("poolsecret%04dXYZ", check)
		var sv store.Service
		e.do(e.super, "POST", "/api/admin/services", map[string]any{"provider": "generic", "slug": slug, "name": slug, "base_url": base,
			"auth_type": auth, "auth_name": name, "max_attempts": 1}, 201, &sv)
		e.do(e.super, "POST", fmt.Sprintf("/api/admin/services/%d/keys", sv.ID), map[string]any{"keys": []map[string]any{{"secret": secret}}}, 201, nil)
		qv := fmt.Sprintf("qvalue%dQQ", check)
		path := "/proxy/" + slug + "/thing"
		if target == "reset" {
			path = "/proxy/" + slug + "/reset"
		}
		params := []string{"q=" + qv}
		if rapid.Bool().Draw(t, "token in query") {
			params = append(params, tokenParam+"="+tok)
		}
		method := rapid.SampledFrom([]string{"GET", "POST"}).Draw(t, "method")
		req, _ := http.NewRequest(method, e.srv.URL+path+"?"+strings.Join(params, "&"), strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
		evs, err := e.st.ListEvents(ctx, store.EventFilter{ServiceID: sv.ID, Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		forbidden := []string{qv, tok}
		forms := keyscrub.Forms(secret)
		for _, ev := range evs {
			for _, f := range forbidden {
				if strings.Contains(ev.Detail, f) {
					t.Fatalf("%s %s on %s: event %q holds %q", method, target, auth, ev.Detail, f)
				}
			}
			if strings.Contains(ev.Detail, "?") {
				t.Fatalf("%s %s on %s: event %q holds a query string", method, target, auth, ev.Detail)
			}
			if keyscrub.Contains([]byte(ev.Detail), forms) {
				t.Fatalf("event %q holds the key", ev.Detail)
			}
		}
		out := logs.String()
		for _, line := range strings.Split(out, "\n") {
			if !strings.Contains(line, slug) {
				continue
			}
			for _, f := range forbidden {
				if strings.Contains(line, f) {
					t.Fatalf("log line %q holds %q", line, f)
				}
			}
			if keyscrub.Contains([]byte(line), forms) {
				t.Fatalf("log line %q holds the key", line)
			}
		}
	}))
}
