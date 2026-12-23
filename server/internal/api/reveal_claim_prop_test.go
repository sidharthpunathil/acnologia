package api

import (
	"fmt"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// TestPropRevealClaimRecordedFirst: a reveal share's claim shows a person
// raw keys only together with their durable record: when the share_reveals
// insert fails the claim shows no secret, and when it succeeds every key
// shown has its share_reveals row.
func TestPropRevealClaimRecordedFirst(t *testing.T) {
	e := newEnv(t)
	e.addKeys(map[string]any{"secret": "claimreveal-01", "label": "one"}, map[string]any{"secret": "claimreveal-02", "label": "two"},
		map[string]any{"secret": "claimreveal-03", "label": "three"})
	n := 0
	rapid.Check(t, func(rt *rapid.T) {
		n++
		if n > 30 { // each case creates and claims a share
			return
		}
		body := map[string]any{"name": fmt.Sprint("raw", n), "services": []string{"serpapi"}, "mode": "reveal"}
		if c := rapid.IntRange(0, 3).Draw(rt, "count"); c > 0 {
			body["key_scopes"] = map[string]any{"serpapi": map[string]any{"mode": "count", "count": c}}
		}
		sh, code := e.newPersonShare(body)
		fail := rapid.Bool().Draw(rt, "recordFails")
		if fail {
			if _, err := e.st.DB.Exec(`CREATE TRIGGER fail_share_reveal BEFORE INSERT ON share_reveals BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
				rt.Fatal(err)
			}
			defer func() { _, _ = e.st.DB.Exec(`DROP TRIGGER fail_share_reveal`) }()
		}
		st, out, raw := e.claim("redeem", code)
		if fail {
			if st == 200 || strings.Contains(raw, "claimreveal-") {
				rt.Fatalf("claim with the record failing: %d %s", st, raw)
			}
			return
		}
		if st != 200 {
			rt.Fatalf("claim: %d %s", st, raw)
		}
		keys, _ := out["keys"].([]any)
		var rows int
		if err := e.st.DB.QueryRow(`SELECT COUNT(*) FROM share_reveals WHERE share_id=?`, sh.Share.ID).Scan(&rows); err != nil {
			rt.Fatal(err)
		}
		if len(keys) == 0 || rows != len(keys) {
			rt.Fatalf("claim showed %d keys, %d share_reveals rows", len(keys), rows)
		}
		for _, k := range keys {
			m := k.(map[string]any)
			var c int
			if err := e.st.DB.QueryRow(`SELECT COUNT(*) FROM share_reveals WHERE share_id=? AND label=?`, sh.Share.ID, m["label"]).Scan(&c); err != nil || c != 1 {
				rt.Fatalf("key %v shown without its record (%v)", m["label"], err)
			}
		}
	})
}
