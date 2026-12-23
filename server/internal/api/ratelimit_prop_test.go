package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/peer"
)

// win is a reference fixed window: it starts at the first look after the
// last one ran out.
type win struct {
	since time.Time
	n     int
	per   time.Duration
}

func (w *win) look(now time.Time) {
	if now.Sub(w.since) >= w.per {
		w.since, w.n = now, 0
	}
}

// gateModel is the access gate's guess limits as a reference: per client a
// minute and a day window, and one minute window for everyone.
type gateModel struct {
	min, day map[string]*win
	all      win
}

// client returns c's windows. As in the limiter, a client is tracked from
// its first counted miss on, so its windows start there: until then they
// are fresh ones, kept only when a miss is counted.
func (m *gateModel) client(c string) (mn, dy *win, tracked bool) {
	if m.min[c] == nil {
		return &win{per: gateFailWindow}, &win{per: 24 * time.Hour}, false
	}
	return m.min[c], m.day[c], true
}

// Every guess at the access password, from the lock screen or the header,
// against a reference: a client's misses never pass 5 a minute or 50 a
// day, everyone's misses never pass 20 a minute, a limited client is
// refused even with the right password, a client with budget left is
// refused only while the global minute is full, and a known client (one
// that unlocked before) never waits on the global window.
func TestPropGateGuessesFollowModel(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		now := time.Unix(1_700_000_000, 0)
		g := newAccessGate("right-password-1", nil)
		g.now = func() time.Time { return now }
		m := &gateModel{min: map[string]*win{}, day: map[string]*win{}, all: win{per: gateFailWindow}}
		// More clients than the global window has room for at 5 each.
		clients := []string{"198.51.100.1", "198.51.100.2", "198.51.100.3", "198.51.100.4", "198.51.100.5",
			"198.51.100.6", "203.0.113.9", "2001:db8:1::/64"}
		for i := range rapid.IntRange(1, 200).Draw(t, "events") {
			if rapid.IntRange(0, 25).Draw(t, fmt.Sprint("tick", i)) == 0 {
				now = now.Add(rapid.SampledFrom([]time.Duration{time.Second, 30 * time.Second, time.Minute, 2 * time.Hour, 25 * time.Hour}).Draw(t, "advance"))
			}
			c := rapid.SampledFrom(clients).Draw(t, "client")
			right := rapid.IntRange(0, 4).Draw(t, "right") == 0
			known := rapid.IntRange(0, 5).Draw(t, "known") == 0
			secret := "wrong-guess"
			if right {
				secret = "right-password-1"
			}
			mn, dy, tracked := m.client(c)
			mn.look(now)
			dy.look(now)
			ownFull := mn.n >= gateFailLimit || dy.n >= gateDailyLimit
			touchAll := !known || !right
			if touchAll {
				m.all.look(now)
			}
			allFull := m.all.n >= gateGlobalFailLimit
			wantLimited := ownFull || (!known && allFull)

			ok, limited, wait := g.tryUnlock(c, secret, known)
			if limited != wantLimited {
				t.Fatalf("event %d %s right=%v known=%v: limited=%v, model %v (own %d/%d, all %d)", i, c, right, known, limited, wantLimited, mn.n, dy.n, m.all.n)
			}
			if limited && (ok || wait <= 0) {
				t.Fatalf("a limited guess opened (%v) or named no wait (%v)", ok, wait)
			}
			if !ownFull && limited && (known || wait > gateFailWindow) {
				t.Fatalf("a client with budget left waits %v (known=%v)", wait, known)
			}
			if !limited && ok != right {
				t.Fatalf("guess right=%v answered ok=%v", right, ok)
			}
			if !limited && !right {
				if !tracked {
					m.min[c], m.day[c] = mn, dy
				}
				mn.n++
				dy.n++
				if !allFull {
					m.all.n++
				}
			}
			if mn.n > gateFailLimit || dy.n > gateDailyLimit || m.all.n > gateGlobalFailLimit {
				t.Fatalf("budget passed: client %d/min %d/day, everyone %d/min", mn.n, dy.n, m.all.n)
			}
		}
	})
}

// Two addresses in one IPv6 /64 are one client, any other two are not.
func TestPropClientKeyGroupsIPv6Slash64(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		hi := rapid.Uint64Range(0, 1<<20).Draw(t, "prefix")
		lo1, lo2 := rapid.Uint64().Draw(t, "host 1"), rapid.Uint64().Draw(t, "host 2")
		hi2 := hi
		if rapid.Bool().Draw(t, "other prefix") {
			hi2 = hi + 1
		}
		addr := func(h, l uint64) string {
			return fmt.Sprintf("[2001:db8:%x:%x:%x:%x:%x:%x]:443", h>>16&0xffff, h&0xffff, l>>48&0xffff, l>>32&0xffff, l>>16&0xffff, l&0xffff)
		}
		r1, r2 := httptest.NewRequest("GET", "/", nil), httptest.NewRequest("GET", "/", nil)
		r1.RemoteAddr, r2.RemoteAddr = addr(hi, lo1), addr(hi2, lo2)
		if same := clientKey(r1) == clientKey(r2); same != (hi == hi2) {
			t.Fatalf("%s and %s: same client %v", r1.RemoteAddr, r2.RemoteAddr, same)
		}
	})
}

// Claim links, invites and signed revokes: for any interleaving of junk
// from attackers and real secrets from a victim, the victim's real secret
// is never refused, and each attacker's misses that are looked up stay
// within its own budget (10 a minute, 100 a day).
func TestPropSecretLimitSparesRealSecrets(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		now := time.Unix(1_700_000_000, 0)
		l := newSecretLimit()
		mins, days := map[string]*win{}, map[string]*win{}
		for i := range rapid.IntRange(1, 300).Draw(t, "requests") {
			if rapid.IntRange(0, 9).Draw(t, fmt.Sprint("tick", i)) == 0 {
				now = now.Add(rapid.SampledFrom([]time.Duration{time.Second, time.Minute, 3 * time.Hour, 25 * time.Hour}).Draw(t, "advance"))
			}
			c := rapid.SampledFrom([]string{"victim", "a1", "a2", "a3", "a4"}).Draw(t, "client")
			valid := c == "victim"
			g, ok := l.c.reserve(c, now)
			if valid {
				if !ok {
					t.Fatalf("request %d: the victim's real secret was refused", i)
				}
				l.refund(g)
				continue
			}
			if mins[c] == nil {
				mins[c], days[c] = &win{per: time.Minute}, &win{per: 24 * time.Hour}
			}
			mins[c].look(now)
			days[c].look(now)
			if want := mins[c].n < secretClientLimit && days[c].n < secretClientDaily; ok != want {
				t.Fatalf("request %d from %s: looked up %v, want %v (%d/min %d/day)", i, c, ok, want, mins[c].n, days[c].n)
			}
			if ok {
				mins[c].n++
				days[c].n++
			}
		}
	})
}

// The CLI device flow: a poll with a live device code never counts or is
// refused, one address holds at most devicePendingPerClient live requests,
// and an address's unknown codes are refused only past its own budget.
func TestPropDeviceLimitsPerSource(t *testing.T) {
	e := newEnv(t)
	clock := useFakeClock(e)
	rapid.Check(t, propBudget(40, func(t *rapid.T) {
		e.api.devices = newDeviceStore()
		e.api.devices.now = clock.now
		type live struct {
			code, addr string
			at         time.Time
		}
		var codes []live
		unknown := map[string]*win{}
		for i := range rapid.IntRange(1, 60).Draw(t, "steps") {
			addr := rapid.SampledFrom([]string{"198.51.100.7:1000", "198.51.100.8:2000", "203.0.113.1:3000"}).Draw(t, "addr")
			host := strings.Split(addr, ":")[0]
			post := func(path, body string) *httptest.ResponseRecorder {
				r := httptest.NewRequest("POST", path, strings.NewReader(body))
				r.RemoteAddr = addr
				r.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				if strings.HasSuffix(path, "/token") {
					e.api.cliDeviceToken(w, r)
				} else {
					e.api.cliDeviceCreate(w, r)
				}
				return w
			}
			switch op := rapid.SampledFrom([]string{"create", "create", "poll live", "poll unknown", "wait"}).Draw(t, fmt.Sprint("op", i)); {
			case op == "wait":
				clock.add(rapid.SampledFrom([]time.Duration{6 * time.Second, time.Minute}).Draw(t, "advance"))
			case op == "create":
				w := post("/api/cli/device", `{"client":"acn"}`)
				if w.Code == 200 {
					var out deviceStart
					_ = json.Unmarshal(w.Body.Bytes(), &out)
					codes = append(codes, live{out.DeviceCode, host, clock.now()})
				}
				n := 0
				for _, c := range codes {
					if c.addr == host && clock.now().Sub(c.at) < deviceTTL {
						n++
					}
				}
				if n > devicePendingPerClient {
					t.Fatalf("%s holds %d pending sign ins", host, n)
				}
			case op == "poll live" && len(codes) > 0:
				// Each poll waits its interval, as a CLI does.
				clock.add(deviceInterval)
				lv := codes[rapid.IntRange(0, len(codes)-1).Draw(t, "code")]
				if clock.now().Sub(lv.at) >= deviceTTL {
					break
				}
				w := post("/api/cli/device/token", `{"device_code":"`+lv.code+`"}`)
				if w.Code == 429 {
					t.Fatalf("a live device poll was refused: %s", w.Body)
				}
			case op == "poll unknown":
				if unknown[host] == nil {
					unknown[host] = &win{per: time.Minute}
				}
				uw := unknown[host]
				uw.look(clock.now())
				w := post("/api/cli/device/token", `{"device_code":"made-up-`+fmt.Sprint(i)+`"}`)
				if w.Code == 429 && uw.n < devicePollClientLimit {
					t.Fatalf("%s refused after %d unknown polls", host, uw.n)
				}
				if w.Code != 429 {
					uw.n++
				}
			}
		}
	}))
}

// A flood of junk revoke pushes from any number of other addresses never
// keeps the owner's signed revoke out: it is taken from a fresh address,
// and the handed over keys go.
func TestPropRevokeJunkNeverBlocksOwner(t *testing.T) {
	outer := t
	rapid.Check(t, propBudget(4, func(t *rapid.T) {
		a, b := newEnv(outer), newEnv(outer)
		a.addKeys(map[string]any{"secret": "ownerkey1-handover"})
		sh := a.newShare(map[string]any{"name": "Keys", "services": []string{"serpapi"}, "mode": "handover"})
		link := b.connect(sh.Invite, 201)
		ctx := context.Background()
		ownerPriv, err := peer.Keys(ctx, a.st, a.api.Pool.Box)
		if err != nil {
			t.Fatal(err)
		}
		owner, _, _ := peer.Self(ctx, a.st, a.api.Pool.Box, "test", a.srv.URL)
		recv, recvPriv, _ := peer.Self(ctx, b.st, b.api.Pool.Box, "test", b.srv.URL)
		post := func(from string, body []byte) int {
			r := httptest.NewRequest("POST", "/api/peer/v1/revoke", bytes.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			r.RemoteAddr = from + ":4000"
			w := httptest.NewRecorder()
			b.srv.Config.Handler.ServeHTTP(w, r)
			return w.Code
		}
		addrs := rapid.IntRange(1, 6).Draw(t, "junk addresses")
		for i := range rapid.IntRange(0, 60).Draw(t, "junk") {
			var body []byte
			switch rapid.SampledFrom([]string{"wrong signer", "malformed", "other share"}).Draw(t, "kind") {
			case "wrong signer":
				body, _ = json.Marshal(peer.SignRevoke(recvPriv, owner.ID, sh.Share.ID, recv.ID, time.Now()))
			case "malformed":
				body = []byte(`{"share_id":`)
			case "other share":
				body, _ = json.Marshal(peer.SignRevoke(recvPriv, owner.ID, "nope", recv.ID, time.Now()))
			}
			if c := post(fmt.Sprintf("203.0.113.%d", i%addrs), body); c == 200 {
				t.Fatalf("a junk revoke was taken")
			}
		}
		good, _ := json.Marshal(peer.SignRevoke(ownerPriv, owner.ID, sh.Share.ID, recv.ID, time.Now()))
		if c := post("198.51.100.7", good); c != 200 {
			t.Fatalf("the owner's signed revoke after junk from %d addresses: %d", addrs, c)
		}
		if n := len(handedKeys(outer, b, link.ID)); n != 0 {
			t.Fatalf("revoke left %d keys", n)
		}
	}))
}
