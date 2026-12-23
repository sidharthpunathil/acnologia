package api

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// proxyPost sends a POST with body through the proxy. chunked hides the
// length, so the budget is charged as the body is read.
func proxyPost(t *testing.T, e *env, tok, body string, chunked bool) (int, string) {
	t.Helper()
	var rd io.Reader = strings.NewReader(body)
	if chunked {
		rd = io.MultiReader(rd) // no Len, so the client sends it chunked
	}
	req, _ := http.NewRequest("POST", e.srv.URL+"/proxy/svc/x", rd)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// waitBodiesFree waits for the requests that answered to hand their body
// budget back: a handler's deferred release can run after the client has
// its answer.
func waitBodiesFree(t *testing.T, s *Server) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		s.bodies.mu.Lock()
		total, n := s.bodies.total, len(s.bodies.by)
		s.bodies.mu.Unlock()
		if total == 0 && n == 0 {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("body budget not handed back: %d bytes for %d apps", total, n)
		}
	}
}

// TestProxyBodyBudget: bodies held in memory are capped per app and server
// wide. Past the cap a request is refused before its body is read, the
// budget comes back when requests end, and other apps are not held back by
// one app's share.
func TestProxyBodyBudget(t *testing.T) {
	t.Parallel()
	e, s := newFeatureEnv(t)
	e.upstream("svc", nil, "k1")
	appID, tok := e.app(map[string]any{"name": "uploader"})
	_, other := e.app(map[string]any{"name": "other"})
	serverMax, appMax := s.bodyCaps()
	body := strings.Repeat("x", 4<<10)

	for _, chunked := range []bool{false, true} {
		if code, out := proxyPost(t, e, tok, body, chunked); code != 200 {
			t.Fatalf("chunked %v: %d %s", chunked, code, out)
		}
	}
	waitBodiesFree(t, s)

	// The app already holds nearly its share.
	if !s.bodies.take(appID, appMax-1024, serverMax, appMax) {
		t.Fatal("take")
	}
	for _, chunked := range []bool{false, true} {
		code, out := proxyPost(t, e, tok, body, chunked)
		if code != 503 || !strings.Contains(out, "proxy_bodies_busy") {
			t.Fatalf("chunked %v: over the app's share: %d %s", chunked, code, out)
		}
	}
	if code, out := proxyPost(t, e, other, body, false); code != 200 {
		t.Fatalf("another app: %d %s", code, out)
	}
	s.bodies.give(appID, appMax-1024)
	if code, out := proxyPost(t, e, tok, body, false); code != 200 {
		t.Fatalf("after the share came back: %d %s", code, out)
	}
	waitBodiesFree(t, s)
}

// TestProxyBoundsSlowBodies: a proxied body trickled in a byte at a time is
// cut off, so it cannot hold the connection and the bytes so far open.
func TestProxyBoundsSlowBodies(t *testing.T) {
	shortBodyTimeout(t)
	e, s := newFeatureEnv(t)
	e.upstream("svc", nil, "k1")
	_, tok := e.app(map[string]any{"name": "slow"})
	c, err := net.Dial("tcp", strings.TrimPrefix(e.srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	req := "POST /proxy/svc/x HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer " + tok + "\r\nContent-Length: 100000\r\n\r\nx"
	if _, err := io.WriteString(c, req); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("no answer to a slow body: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	waitBodiesFree(t, s)
}
