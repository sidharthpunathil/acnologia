package api

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// shortBodyTimeout shortens decode's body deadline for one test.
func shortBodyTimeout(t *testing.T) time.Duration {
	prev := bodyReadTimeout
	bodyReadTimeout = 200 * time.Millisecond
	t.Cleanup(func() { bodyReadTimeout = prev })
	return bodyReadTimeout
}

// rawPost sends a POST whose Content-Length promises 100 bytes but whose
// body is only sent, and returns the status and whether the server then
// closed the connection, giving up after 5 seconds. It reports a failure
// with t.Error, not t.Fatal, so it may run on its own goroutine.
func rawPost(t *testing.T, url, path, sent string) (status int, closed bool) {
	t.Helper()
	c, err := net.Dial("tcp", strings.TrimPrefix(url, "http://"))
	if err != nil {
		t.Error(err)
		return 0, false
	}
	defer c.Close()
	req := "POST " + path + " HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n" + sent
	if _, err := c.Write([]byte(req)); err != nil {
		t.Error(err)
		return 0, false
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Errorf("%s: no answer to a slow body: %v", path, err)
		return 0, false
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	_, err = br.ReadByte()
	ne, isNet := err.(net.Error)
	return resp.StatusCode, err != nil && !(isNet && ne.Timeout())
}

// TestDecodeBoundsSlowBodies: an open route answers and drops a client that
// sends its body a byte at a time, instead of holding the connection.
func TestDecodeBoundsSlowBodies(t *testing.T) {
	shortBodyTimeout(t)
	e := newGateEnv(t)
	// The cases each wait out the deadline, so they run side by side.
	var wg sync.WaitGroup
	for name, sent := range map[string]string{
		"stalled body":          "{",
		"stalled after a value": `{"password":"x"}`,
	} {
		wg.Go(func() {
			status, closed := rawPost(t, e.srv.URL, "/api/gate/unlock", sent)
			if status != 400 || !closed {
				t.Errorf("%s: status %d, closed %v", name, status, closed)
			}
		})
	}
	wg.Wait()
	// A whole body is unaffected.
	e.do(client(), "POST", "/api/gate/unlock", map[string]any{"password": testAccessPassword}, 200, nil)
}

// TestDecodeLiftsDeadlineForTheResponse: once the body is read, a handler
// may run and stream past the body deadline without its context ending.
func TestDecodeLiftsDeadlineForTheResponse(t *testing.T) {
	d := shortBodyTimeout(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var v map[string]any
		if !decode(w, r, &v) {
			return
		}
		time.Sleep(3 * d)
		if r.Context().Err() != nil {
			http.Error(w, "context ended", 500)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	resp, err := http.Post(srv.URL, "application/json", strings.NewReader(`{"a":1}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
}

// TestBodyDeadlineEverywhere: a body trickled in a byte at a time is cut off
// on routes that read it outside decode (OAuth) and on routes that never
// read it, whose body net/http would otherwise wait for before answering.
func TestBodyDeadlineEverywhere(t *testing.T) {
	shortBodyTimeout(t)
	e := newGateEnv(t)
	var wg sync.WaitGroup
	for _, path := range []string{"/oauth/token", "/oauth/register", "/oauth/revoke", "/healthz", "/api/admin/services"} {
		wg.Go(func() {
			status, closed := rawPost(t, e.srv.URL, path, "{")
			if status == 0 || !closed {
				t.Errorf("%s: status %d, closed %v", path, status, closed)
			}
		})
	}
	wg.Wait()
}

// TestBodyDeadlineLiftsForTheResponse: once the body is in, a handler may
// run past the body deadline without its context ending, small body or
// large, whether or not it reads the body itself.
func TestBodyDeadlineLiftsForTheResponse(t *testing.T) {
	d := shortBodyTimeout(t)
	srv := httptest.NewServer(bodyDeadline(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/read" {
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
		}
		w.(http.Flusher).Flush()
		time.Sleep(3 * d)
		if r.Context().Err() != nil {
			http.Error(w, "context ended", 500)
			return
		}
		_, _ = w.Write([]byte("ok"))
	})))
	defer srv.Close()
	// Each case sleeps past the deadline, so they run side by side.
	var wg sync.WaitGroup
	for _, path := range []string{"/read", "/ignore"} {
		for _, size := range []int{10, bodyPrefetch + 10<<10} {
			wg.Go(func() {
				resp, err := http.Post(srv.URL+path, "application/octet-stream", strings.NewReader(strings.Repeat("x", size)))
				if err != nil {
					t.Error(err)
					return
				}
				b, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if path == "/ignore" && size > bodyPrefetch {
					return // a large body nobody reads: net/http closes the connection
				}
				if resp.StatusCode != 200 || string(b) != "ok" {
					t.Errorf("%s %d bytes: %d %s", path, size, resp.StatusCode, b)
				}
			})
		}
	}
	wg.Wait()
}
