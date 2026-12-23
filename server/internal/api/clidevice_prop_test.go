package api

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

type deviceModel struct {
	dev, user string
	state     string // pending, approved, denied, gone
	scope     string
}

// CLI sign ins against a model: a request goes pending -> approved or
// denied, and then gone once the CLI collects the answer or it expires.
// One approval mints one token (a concurrent second approval gets 409),
// within the approver's role; each token reaches only its own device code,
// at most once; and every other poll says what the model says.
func TestPropCLIDeviceStateMachine(t *testing.T) {
	e := newEnv(t)
	e.do(e.super, "POST", "/api/admin/users", map[string]any{"email": "adm@x.io", "password": "adminpass123", "role": "admin"}, 201, nil)
	admin := client()
	e.do(admin, "POST", "/api/auth/login", map[string]any{"email": "adm@x.io", "password": "adminpass123"}, 200, nil)
	approvers := map[string]struct {
		rank int
		send func(path string, body map[string]any) (int, string)
	}{
		"superadmin": {3, func(p string, b map[string]any) (int, string) { return e.send(e.super, "POST", p, propJSON(b)) }},
		"admin":      {2, func(p string, b map[string]any) (int, string) { return e.send(admin, "POST", p, propJSON(b)) }},
	}
	scopeRank := map[string]int{store.ScopeRead: 1, store.ScopeWrite: 2, store.ScopeAdmin: 3}
	tokens := func() int {
		var n int
		_ = e.st.DB.QueryRow(`SELECT COUNT(*) FROM admin_tokens`).Scan(&n)
		return n
	}
	rapid.Check(t, propBudget(25, func(t *rapid.T) {
		e.api.devices = newDeviceStore()
		clock := useFakeClock(e)
		var reqs []*deviceModel
		seen := map[string]bool{}
		live := func() []*deviceModel {
			var out []*deviceModel
			for _, r := range reqs {
				if r.state != "gone" {
					out = append(out, r)
				}
			}
			return out
		}
		for step := range rapid.IntRange(1, 12).Draw(t, "steps") {
			before := tokens()
			minted := 0
			op := rapid.SampledFrom([]string{"create", "approve", "approve twice", "deny", "poll", "poll", "expire"}).Draw(t, fmt.Sprint("op", step))
			if op != "create" && op != "expire" && len(reqs) == 0 {
				op = "create"
			}
			switch op {
			case "create":
				if len(live()) >= 3 {
					break
				}
				clock.add(time.Minute) // past the per minute create limit
				st := e.deviceStart()
				reqs = append(reqs, &deviceModel{dev: st.DeviceCode, user: st.UserCode, state: "pending"})
			case "approve", "approve twice":
				r := rapid.SampledFrom(reqs).Draw(t, fmt.Sprint("req", step))
				who := rapid.SampledFrom([]string{"superadmin", "admin"}).Draw(t, fmt.Sprint("approver", step))
				scope := rapid.SampledFrom([]string{store.ScopeRead, store.ScopeWrite, store.ScopeAdmin}).Draw(t, fmt.Sprint("scope", step))
				ap := approvers[who]
				n := 1
				if op == "approve twice" {
					n = 2
				}
				codes := make([]int, n)
				var wg sync.WaitGroup
				for i := range n {
					wg.Add(1)
					go func() {
						defer wg.Done()
						codes[i], _ = ap.send("/api/cli/device/approve", map[string]any{"user_code": r.user, "scope": scope})
					}()
				}
				wg.Wait()
				ok := 0
				for _, c := range codes {
					switch {
					case c == 200:
						ok++
					case c == 403 && scopeRank[scope] > ap.rank:
					case c == 409 && (r.state != "pending" || n == 2):
					case c == 404 && r.state == "gone":
					default:
						t.Fatalf("step %d: approve of a %s request by a %s for %s: %v", step, r.state, who, scope, codes)
					}
				}
				want := 0
				if r.state == "pending" && scopeRank[scope] <= ap.rank {
					want = 1
				}
				if ok != want {
					t.Fatalf("step %d: %d of %d approvals of a %s request went through, want %d", step, ok, n, r.state, want)
				}
				if ok == 1 {
					r.state, r.scope = "approved", scope
					minted = 1
				}
			case "deny":
				r := rapid.SampledFrom(reqs).Draw(t, fmt.Sprint("req", step))
				c, b := e.send(e.super, "POST", "/api/cli/device/deny", propJSON(map[string]any{"user_code": r.user}))
				switch {
				case r.state == "pending" && c == 200:
					r.state = "denied"
				case r.state == "approved" || r.state == "denied":
					if c != 409 {
						t.Fatalf("step %d: deny of a %s request: %d %s", step, r.state, c, b)
					}
				case r.state == "gone":
					if c != 404 {
						t.Fatalf("step %d: deny of a gone request: %d %s", step, c, b)
					}
				default:
					t.Fatalf("step %d: deny of a %s request: %d %s", step, r.state, c, b)
				}
			case "poll":
				r := rapid.SampledFrom(reqs).Draw(t, fmt.Sprint("req", step))
				clock.add(6 * time.Second)
				code := r.dev
				if rapid.IntRange(0, 4).Draw(t, fmt.Sprint("guess", step)) == 0 {
					code = r.dev[:len(r.dev)-1] + "x"
				}
				c, b := rawCall(e, "POST", "/api/cli/device/token", "", map[string]any{"device_code": code})
				if code != r.dev {
					if c != 400 || !strings.Contains(b, "expired_token") {
						t.Fatalf("step %d: a wrong device code: %d %s", step, c, b)
					}
					break
				}
				switch r.state {
				case "pending":
					if c != 400 || !strings.Contains(b, "authorization_pending") {
						t.Fatalf("step %d: poll of a pending request: %d %s", step, c, b)
					}
				case "approved":
					var g deviceGrant
					_ = json.Unmarshal([]byte(b), &g)
					if c != 200 || g.Token == "" || g.Scope != r.scope || seen[g.Token] {
						t.Fatalf("step %d: poll of an approved request: %d %s", step, c, b)
					}
					seen[g.Token] = true
					r.state = "gone"
				case "denied":
					if c != 400 || !strings.Contains(b, "access_denied") {
						t.Fatalf("step %d: poll of a denied request: %d %s", step, c, b)
					}
					r.state = "gone"
				case "gone":
					if c != 400 || !strings.Contains(b, "expired_token") {
						t.Fatalf("step %d: poll of a gone request: %d %s", step, c, b)
					}
				}
			case "expire":
				clock.add(deviceTTL + time.Second)
				for _, r := range reqs {
					r.state = "gone"
				}
			}
			if got := tokens() - before; got != minted {
				t.Fatalf("step %d (%s): %d tokens minted, want %d", step, op, got, minted)
			}
		}
	}))
}
