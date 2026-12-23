package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"golang.org/x/crypto/bcrypt"
	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/agent"
	"github.com/sidharthpunathil/acnologia/server/internal/catalog"
	"github.com/sidharthpunathil/acnologia/server/internal/config"
	"github.com/sidharthpunathil/acnologia/server/internal/crypto"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// Every password the server accepts can sign in: validPassword never lets
// through one bcrypt refuses or cuts, whatever its length in bytes or
// where a multibyte character straddles the 72 byte limit.
func TestPropPasswordAcceptedIsUsable(t *testing.T) {
	char := rapid.SampledFrom([]string{"a", "Z", "7", " ", "é", "€", "𝄞", "\x00"})
	hashed := 0
	rapid.Check(t, func(t *rapid.T) {
		// Lengths cluster around 72 bytes, where the old rule broke.
		n := rapid.OneOf(rapid.IntRange(0, 200), rapid.IntRange(60, 80)).Draw(t, "chars")
		var b strings.Builder
		for range n {
			b.WriteString(char.Draw(t, "char"))
			if b.Len() > 210 {
				break
			}
		}
		p := b.String()
		if !validPassword(p) {
			if len(p) >= 10 && len(p) <= 72 {
				t.Fatalf("a %d byte password was refused", len(p))
			}
			return
		}
		h, err := bcrypt.GenerateFromPassword([]byte(p), bcrypt.MinCost)
		if err != nil {
			t.Fatalf("validPassword took a %d byte password bcrypt refuses: %v", len(p), err)
		}
		if bcrypt.CompareHashAndPassword(h, []byte(p)) != nil {
			t.Fatalf("a %d byte password does not match its own hash", len(p))
		}
		// No other password the server would take matches its hash (bcrypt
		// reads 72 bytes, so only a longer p+"x" may still match).
		if len(p) < 72 && bcrypt.CompareHashAndPassword(h, []byte(p+"x")) == nil {
			t.Fatalf("a %d byte password was cut: a longer one matches its hash", len(p))
		}
		// The handler's own hash, at the server's cost, for a few draws.
		if hashed < 5 && len(p) > 60 {
			hashed++
			w := httptest.NewRecorder()
			hs, ok := hashPassword(w, p)
			if !ok || bcrypt.CompareHashAndPassword([]byte(hs), []byte(p)) != nil {
				t.Fatalf("hashPassword stored a hash a %d byte password cannot sign in with (%d)", len(p), w.Code)
			}
		}
	})
}

// loginModel is the reference for the login limiter: the attempts each key
// made in the last loginWindow.
type loginModel map[string][]time.Time

func (m loginModel) live(k string, now time.Time) int {
	n := 0
	for _, t := range m[k] {
		if now.Sub(t) < loginWindow {
			n++
		}
	}
	return n
}

// The login limiter against a model: reserve passes exactly when every key
// has fewer than loginMaxFails attempts in the window and then counts one
// on each, reset clears a key, and allow never adds an entry, however many
// keys it is asked about.
func TestPropLoginLimiterModel(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		now := time.Unix(1_700_000_000, 0)
		l := newLoginLimiter()
		l.now = func() time.Time { return now }
		m := loginModel{}
		ips := []string{"10.0.0.1", "10.0.0.2", "2001:db8::/64"}
		emails := []string{"email:root@x.io", "email:ana@x.io"}
		reserved := map[string]bool{}
		for i := range rapid.IntRange(1, 80).Draw(t, "steps") {
			switch rapid.IntRange(0, 9).Draw(t, fmt.Sprint("op", i)) {
			case 0:
				now = now.Add(time.Duration(rapid.IntRange(1, 700).Draw(t, "advance s")) * time.Second)
			case 1:
				k := rapid.SampledFrom(append(ips, emails...)).Draw(t, "reset")
				l.reset(k)
				delete(m, k)
			case 2:
				// allow on keys that never failed adds nothing.
				before := len(l.hits) + len(l.accounts)
				k := fmt.Sprintf("192.0.2.%d", rapid.IntRange(0, 255).Draw(t, "unknown"))
				if !reserved[k] && !l.allow(k) {
					t.Fatalf("an address that never tried was refused")
				}
				if !reserved[k] && len(l.hits)+len(l.accounts) > before {
					t.Fatalf("allow(%s) grew the table", k)
				}
			default:
				keys := []string{rapid.SampledFrom(ips).Draw(t, "ip")}
				if rapid.Bool().Draw(t, "real account") {
					keys = append(keys, rapid.SampledFrom(emails).Draw(t, "email"))
				}
				want := true
				for _, k := range keys {
					if m.live(k, now) >= loginMaxFails {
						want = false
					}
				}
				if got := l.reserve(keys...); got != want {
					t.Fatalf("reserve(%v) = %v, model says %v (%v)", keys, got, want, m)
				}
				if want {
					for _, k := range keys {
						m[k] = append(m[k], now)
						reserved[k] = true
					}
				}
			}
			for _, k := range append(ips, emails...) {
				if got, want := l.allow(k), m.live(k, now) < loginMaxFails; got != want {
					t.Fatalf("allow(%s) = %v, model says %v", k, got, want)
				}
			}
		}
	})
}

// A parallel burst of attempts against one account, from one address or
// many, never gets more than loginMaxFails to the password check, and the
// account still counts when the address table is full of live entries.
func TestPropLoginLimiterBurst(t *testing.T) {
	fulls := 0
	rapid.Check(t, func(t *rapid.T) {
		l := newLoginLimiter()
		// Filling the table is slow, so only a few checks do.
		full := rapid.Bool().Draw(t, "address table full") && fulls < 2
		if full {
			fulls++
			now := time.Now()
			for i := range limiterCap {
				l.hits[fmt.Sprintf("fill-%d", i)] = []time.Time{now}
			}
		}
		n := rapid.IntRange(10, 200).Draw(t, "attempts")
		addrs := rapid.IntRange(1, 50).Draw(t, "addresses")
		if full {
			addrs = min(addrs, 8) // each new address scans the full table
		}
		var passed atomic.Int64
		perAddr := make([]atomic.Int64, addrs)
		var wg sync.WaitGroup
		for i := range n {
			wg.Add(1)
			go func(a int) {
				defer wg.Done()
				if l.reserve(fmt.Sprintf("198.51.100.%d", a), "email:root@x.io") {
					passed.Add(1)
					perAddr[a].Add(1)
				}
			}(i % addrs)
		}
		wg.Wait()
		if p := passed.Load(); p > loginMaxFails {
			t.Fatalf("%d of %d attempts from %d addresses reached the check (full=%v)", p, n, addrs, full)
		}
		for a := range perAddr {
			if p := perAddr[a].Load(); p > loginMaxFails {
				t.Fatalf("address %d got %d attempts", a, p)
			}
		}
		if passed.Load() < min(int64(n), loginMaxFails) {
			t.Fatalf("only %d of %d attempts passed an empty limiter", passed.Load(), n)
		}
	})
}

// Through the login route: however the attempts forge X-Real-IP or
// X-Forwarded-For and whatever port each new connection uses, the count is
// the model's: wrong passwords are checked until loginMaxFails, then every
// attempt, the right one too, gets 429; a right one before that resets.
func TestPropLoginRouteLimitedLikeModel(t *testing.T) {
	e := newEnv(t)
	// A user whose hash is cheap to check, so many attempts stay fast.
	fast, _ := bcrypt.GenerateFromPassword([]byte("supersecret1"), bcrypt.MinCost)
	if _, err := e.st.CreateUser(context.Background(), "fast@x.io", "Fast", string(fast), store.RoleMember); err != nil {
		t.Fatal(err)
	}
	rapid.Check(t, propBudget(3, func(t *rapid.T) {
		e.api.limiter = newLoginLimiter()
		ipFails, acctFails := 0, 0
		for i := range rapid.IntRange(11, 16).Draw(t, "attempts") {
			// An unknown email is checked against the slow dummy hash, so
			// it comes up less often.
			email := rapid.SampledFrom([]string{"fast@x.io", "fast@x.io", "fast@x.io", "fast@x.io", "nobody@x.io"}).Draw(t, fmt.Sprint("email", i))
			right := email == "fast@x.io" && rapid.IntRange(0, 5).Draw(t, fmt.Sprint("right", i)) == 0
			pw := "wrongwrong1"
			if right {
				pw = "supersecret1"
			}
			c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
			hdr := []string{"X-Real-IP", fmt.Sprintf("10.9.%d.%d", i, rapid.IntRange(0, 255).Draw(t, "real ip")),
				"X-Forwarded-For", fmt.Sprintf("10.8.0.%d, 10.7.0.%d", i, i)}
			b, _ := json.Marshal(map[string]string{"email": email, "password": pw})
			code := e.raw(c, "POST", "/api/auth/login", "application/json", b, hdr...).StatusCode
			known := email == "fast@x.io"
			limited := ipFails >= loginMaxFails || (known && acctFails >= loginMaxFails)
			want := 401
			switch {
			case limited:
				want = 429
			case right:
				want = 200
				ipFails, acctFails = 0, 0
			default:
				ipFails++
				if known {
					acctFails++
				}
			}
			if code != want {
				t.Fatalf("attempt %d (%s right=%v): got %d, model %d (ip %d, account %d)", i, email, right, code, want, ipFails, acctFails)
			}
		}
	}))
}

// bareServer is a server with an empty database: no superadmin yet.
func bareServer(t *testing.T) (*httptest.Server, *store.Store) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	box, _ := crypto.New(bytes.Repeat([]byte{7}, 32))
	cat := &catalog.Catalog{Store: st}
	if err := cat.Boot(context.Background()); err != nil {
		t.Fatal(err)
	}
	ag := agent.New(agent.Config{}, st, cat, box)
	s := New(config.Config{Version: "test", MaxBodyBytes: 1 << 20}, st, testPool(st, box), cat, ag,
		fstest.MapFS{"index.html": {Data: []byte("ui")}}, []byte("# Acnologia"))
	srv := httptest.NewServer(s.Router())
	t.Cleanup(srv.Close)
	return srv, st
}

// However many setup calls race on an empty server, exactly one creates a
// superadmin and the rest are told setup is done.
func TestPropSetupCreatesOneSuperadmin(t *testing.T) {
	outer := t
	rapid.Check(t, propBudget(4, func(t *rapid.T) {
		srv, st := bareServer(outer)
		n := rapid.IntRange(2, 16).Draw(t, "racers")
		codes := make([]int, n)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				b, _ := json.Marshal(map[string]string{"email": fmt.Sprintf("admin%d@x.io", i), "password": "supersecret1"})
				req, _ := http.NewRequest("POST", srv.URL+"/api/auth/setup", bytes.NewReader(b))
				req.Header.Set("Content-Type", "application/json")
				<-start
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					return
				}
				resp.Body.Close()
				codes[i] = resp.StatusCode
			}()
		}
		close(start)
		wg.Wait()
		ok, conflict := 0, 0
		for _, c := range codes {
			switch c {
			case 200:
				ok++
			case 409:
				conflict++
			}
		}
		users, err := st.CountUsers(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if ok != 1 || conflict != n-1 || users != 1 {
			t.Fatalf("%d racers: %d created, %d refused, %d users (codes %v)", n, ok, conflict, users, codes)
		}
	}))
}
