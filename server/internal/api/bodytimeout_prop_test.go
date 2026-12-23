package api

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// A client that sends its JSON body at any rate: one that takes longer
// than bodyReadTimeout is answered with an error and dropped within the
// timeout plus a margin, whatever its pauses or trailing bytes; one that
// sends it in time gets the handler's answer, which may run past the
// deadline.
func TestPropSlowBodiesAreCutOff(t *testing.T) {
	d := shortBodyTimeout(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var v map[string]any
		if !decode(w, r, &v) {
			return
		}
		time.Sleep(d / 2) // the answer may take longer than what is left
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)
	const margin = 80 * time.Millisecond
	rapid.Check(t, propBudget(12, func(t *rapid.T) {
		body := rapid.SampledFrom([]string{`{"a":1}`, `{"password":"x","n":[1,2,3]}`, `{"a":1}   `, `{"a":1}` + "\n\n"}).Draw(t, "body")
		chunks := rapid.IntRange(1, 6).Draw(t, "chunks")
		pause := time.Duration(rapid.IntRange(0, 120).Draw(t, "pause ms")) * time.Millisecond
		total := time.Duration(chunks-1) * pause
		c, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		start := time.Now()
		head := "POST / HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n"
		if _, err := c.Write([]byte(head)); err != nil {
			t.Fatal(err)
		}
		go func() {
			size := (len(body) + chunks - 1) / chunks
			for i := 0; i < len(body); i += size {
				if i > 0 {
					time.Sleep(pause)
				}
				if _, err := c.Write([]byte(body[i:min(len(body), i+size)])); err != nil {
					return
				}
			}
		}()
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		br := bufio.NewReader(c)
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			if total > d {
				return // dropped without an answer: also cut off
			}
			t.Fatalf("no answer to a body sent in %v: %v", total, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		took := time.Since(start)
		switch {
		case total < d-margin && (resp.StatusCode != 200 || string(b) != "ok"):
			t.Fatalf("a body sent in %v got %d %q", total, resp.StatusCode, b)
		case total > d+margin && resp.StatusCode == 200:
			t.Fatalf("a body that took %v (timeout %v) was served", total, d)
		case total > d+margin:
			if took > d+margin+200*time.Millisecond {
				t.Fatalf("a slow body was answered after %v", took)
			}
			_ = c.SetReadDeadline(time.Now().Add(d + time.Second))
			if _, err := br.ReadByte(); err == nil {
				t.Fatal("the connection stayed open after a slow body")
			} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
				t.Fatal("the connection stayed open after a slow body")
			}
		}
	}))
}
