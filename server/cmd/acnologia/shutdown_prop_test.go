package main

import (
	"context"
	"flag"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// TestPropServeDrainsBeforeReturn: whatever requests are in flight when the
// signal comes (each finishing within the grace), and however long the
// background work takes, serve returns only once every handler and the
// background work have finished, and every request gets its answer.
func TestPropServeDrainsBeforeReturn(t *testing.T) {
	if f := flag.Lookup("rapid.checks"); f != nil && f.Value.String() == f.DefValue {
		_ = f.Value.Set("20")
		t.Cleanup(func() { _ = f.Value.Set(f.DefValue) })
	}
	rapid.Check(t, func(t *rapid.T) {
		durs := rapid.SliceOfN(rapid.IntRange(0, 60), 0, 8).Draw(t, "handler_ms")
		bgMs := rapid.IntRange(0, 60).Draw(t, "background_ms")
		cancelAfter := rapid.IntRange(0, 20).Draw(t, "cancel_after_ms")

		var active, started atomic.Int32
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			active.Add(1)
			defer active.Add(-1)
			started.Add(1)
			d, _ := strconv.Atoi(r.URL.Query().Get("ms"))
			time.Sleep(time.Duration(d) * time.Millisecond)
			_, _ = w.Write([]byte("ok"))
		})
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var bgDone atomic.Bool
		served := make(chan error, 1)
		go func() {
			served <- serve(ctx, cancel, newHTTPServer("", h), ln, 2*time.Second, func() {
				<-ctx.Done()
				time.Sleep(time.Duration(bgMs) * time.Millisecond)
				bgDone.Store(true)
			})
		}()

		// Every request is in its handler before the signal. One connection
		// per request: a spare connection the client dialed but never used
		// would hold Shutdown (Go waits on new connections) past the grace.
		client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
		var wg sync.WaitGroup
		answers := make(chan string, len(durs))
		for _, d := range durs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				resp, err := client.Get("http://" + ln.Addr().String() + "/?ms=" + strconv.Itoa(d))
				if err != nil {
					answers <- err.Error()
					return
				}
				b, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				answers <- string(b)
			}()
		}
		for deadline := time.Now().Add(2 * time.Second); int(started.Load()) < len(durs); {
			if time.Now().After(deadline) {
				t.Fatalf("%d of %d requests started", started.Load(), len(durs))
			}
			time.Sleep(time.Millisecond)
		}
		time.Sleep(time.Duration(cancelAfter) * time.Millisecond)
		cancel()
		if err := <-served; err != nil {
			t.Fatalf("serve: %v", err)
		}
		if n := active.Load(); n != 0 {
			t.Fatalf("serve returned with %d handlers still running", n)
		}
		if !bgDone.Load() {
			t.Fatal("serve returned before the background work finished")
		}
		wg.Wait()
		close(answers)
		for a := range answers {
			if a != "ok" {
				t.Fatalf("an in-flight request got %q", a)
			}
		}
	})
}
