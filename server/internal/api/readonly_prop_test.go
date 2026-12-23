package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// TestPropReadOnlyTokenNeverTouchesLeases: whichever lease route or MCP
// tool a read-only app token calls (lease, renew, report, with exclusive,
// rotate and any outcome), it is refused, gets no secret, creates or
// claims no lease, leaves its sibling token's lease as it was, and moves
// no key.
func TestPropReadOnlyTokenNeverTouchesLeases(t *testing.T) {
	e := newEnv(t)
	e.addKeys(map[string]any{"secret": "rokey-secret-01"}, map[string]any{"secret": "rokey-secret-02"})
	id, full := e.app(map[string]any{"name": "site"})
	ro := e.newAppToken(id, map[string]any{"name": "viewer", "read_only": true}).Token
	fullH := []string{"Authorization", "Bearer " + full}
	m := &mcpClient{e: e, tok: ro}
	state := func(rt *rapid.T) string {
		var s string
		if err := e.st.DB.QueryRow(`SELECT (SELECT COUNT(*) FROM leases)||'/'||(SELECT group_concat(id||outcome||expires_at, ',') FROM leases)||'/'||
			(SELECT group_concat(status||COALESCE(cooldown_until,0)||consecutive_fails||last_error, ',') FROM keys)`).Scan(&s); err != nil {
			rt.Fatal(err)
		}
		return s
	}
	rapid.Check(t, func(rt *rapid.T) {
		var l leaseDTO
		e.do(http.DefaultClient, "POST", "/api/v1/lease", map[string]any{"service": "serpapi"}, 200, &l, fullH...)
		defer e.do(http.DefaultClient, "POST", "/api/v1/leases/"+l.LeaseID+"/report", map[string]any{"outcome": "ok"}, 200, nil, fullH...)
		before := state(rt)
		outcome := rapid.SampledFrom([]string{"ok", "rate_limited", "invalid", "quota_exhausted", "banned", "error"}).Draw(rt, "outcome")
		rotate := rapid.Bool().Draw(rt, "rotate")
		exclusive := rapid.Bool().Draw(rt, "exclusive")
		var refused bool
		var out string
		switch op := rapid.SampledFrom([]string{"lease", "renew", "report", "get_key", "renew_key", "report_key"}).Draw(rt, "op"); op {
		case "lease", "renew", "report":
			path, body := "/api/v1/lease", map[string]any{"service": "serpapi", "exclusive": exclusive}
			if op == "renew" {
				path, body = "/api/v1/leases/"+l.LeaseID+"/renew", map[string]any{"ttl_sec": 600}
			} else if op == "report" {
				path, body = "/api/v1/leases/"+l.LeaseID+"/report", map[string]any{"outcome": outcome, "rotate": rotate, "retry_after_sec": 60}
			}
			b, _ := json.Marshal(body)
			req, _ := http.NewRequest("POST", e.srv.URL+path, strings.NewReader(string(b)))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+ro)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				rt.Fatal(err)
			}
			var raw strings.Builder
			buf := make([]byte, 4096)
			for {
				n, err := resp.Body.Read(buf)
				raw.Write(buf[:n])
				if err != nil {
					break
				}
			}
			resp.Body.Close()
			refused, out = resp.StatusCode == 403, raw.String()
		default:
			args := map[string]any{"service": "serpapi", "exclusive": exclusive}
			if op != "get_key" {
				args = map[string]any{"lease_id": l.LeaseID, "ttl_sec": 600, "outcome": outcome, "rotate": rotate}
			}
			res, isErr := m.tool(op, args)
			b, _ := json.Marshal(res)
			refused, out = isErr, string(b)
		}
		if !refused {
			rt.Fatalf("read-only token was not refused: %s", out)
		}
		if strings.Contains(out, "rokey-secret") {
			rt.Fatalf("read-only token got a secret: %s", out)
		}
		if after := state(rt); after != before {
			rt.Fatalf("read-only call changed leases or keys:\n%s\n%s", before, after)
		}
	})
}
