package api

import (
	"flag"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// A parallel burst of guesses from one client never gets more wrong guesses
// looked up than its budget, and a right guess never spends it: reserve
// checks and counts in one step, refund gives a right guess back.
func TestPropGuessLimitsAtomic(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		budget := rapid.IntRange(1, 40).Draw(rt, "budget")
		global := rapid.IntRange(0, 60).Draw(rt, "global")
		n := rapid.IntRange(1, 500).Draw(rt, "guesses")
		right := rapid.SliceOfN(rapid.Bool(), n, n).Draw(rt, "right")
		c := newClientLimit(budget, 0, global, 0)
		now := time.Now()
		var wrong, looked atomic.Int64
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(ok bool) {
				defer wg.Done()
				g, allowed := c.reserve("1.2.3.4", now)
				if !allowed {
					return
				}
				looked.Add(1)
				if ok {
					c.refund(g)
				} else {
					wrong.Add(1)
				}
			}(right[i])
		}
		wg.Wait()
		if w := wrong.Load(); w > int64(budget) {
			rt.Fatalf("%d wrong guesses looked up against a budget of %d", w, budget)
		}
		// Every right guess was given back, so the budget left is the
		// budget less the misses.
		cw := c.clients["1.2.3.4"]
		if cw != nil && int64(cw.n) != wrong.Load() {
			rt.Fatalf("client counted %d, but %d guesses missed", cw.n, wrong.Load())
		}
		// Another client's budget is untouched by this one.
		if _, ok := c.reserve("5.6.7.8", now); !ok {
			rt.Fatal("another client was refused by this client's burst")
		}
	})
}

// The same at the HTTP level: a parallel burst of bad codes on /oauth/token
// from one address gets at most the per client budget (30 a minute) of
// lookups (400 invalid_grant); the rest are refused unseen with 429.
func TestPropOAuthTokenBurstBounded(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	fewChecks(t, 25)
	rapid.Check(t, func(rt *rapid.T) {
		e.api.oauthSt().misses = newClientLimit(30, 500, 300, 20000)
		n := rapid.IntRange(1, 120).Draw(rt, "burst")
		var looked, limited atomic.Int64
		var wg sync.WaitGroup
		form := url.Values{"grant_type": {"authorization_code"}, "client_id": {"acnci_x"}, "code": {"acnc_guess"},
			"redirect_uri": {"http://127.0.0.1/cb"}, "code_verifier": {strings.Repeat("v", 43)}}.Encode()
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				resp, err := http.Post(e.srv.URL+"/oauth/token", "application/x-www-form-urlencoded", strings.NewReader(form))
				if err != nil {
					return
				}
				resp.Body.Close()
				switch resp.StatusCode {
				case http.StatusTooManyRequests:
					limited.Add(1)
				default:
					looked.Add(1)
				}
			}()
		}
		wg.Wait()
		if l := looked.Load(); l > 30 {
			rt.Fatalf("%d of %d bad codes were checked against a budget of 30", l, n)
		}
		if looked.Load()+limited.Load() != int64(n) {
			rt.Fatalf("lost answers: %d looked, %d limited, %d sent", looked.Load(), limited.Load(), n)
		}
	})
}

// fewChecks lowers rapid's check count for a property that drives the HTTP
// server, unless -rapid.checks was given.
func fewChecks(t *testing.T, n int) {
	f := flag.Lookup("rapid.checks")
	if f == nil || f.Value.String() != f.DefValue {
		return
	}
	_ = f.Value.Set(strconv.Itoa(n))
	t.Cleanup(func() { _ = f.Value.Set(f.DefValue) })
}
