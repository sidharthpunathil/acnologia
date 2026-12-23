package api

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// auditedWriter fails the test when the response carries the secret
// before the reveal's audit row is stored.
type auditedWriter struct {
	http.ResponseWriter
	secret  string
	stored  func() int
	before  int
	early   bool
	written bytes.Buffer
}

func (w *auditedWriter) Write(b []byte) (int, error) {
	if bytes.Contains(b, []byte(w.secret)) && w.stored() <= w.before {
		w.early = true
	}
	w.written.Write(b)
	return w.ResponseWriter.Write(b)
}

// TestPropRevealOnlyAfterAudit: over any sequence of reveals, with the
// audit insert failing or not and callers that hang up before or while
// the handler runs, a response carries the secret only once a key.reveal
// row for it is stored, the reveals that showed a secret are never more
// than the rows added, a failed audit write answers 503
// audit_unavailable without the secret, and a key handed over by another
// server or a peer share token is never revealed.
func TestPropRevealOnlyAfterAudit(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	keys := e.addKeys(map[string]any{"secret": "sk-reveal-prop-0001"}, map[string]any{"secret": "sk-handed-prop-0002"})
	link, err := e.st.CreatePeerLink(ctx, &store.PeerLink{PeerID: "acn_srv_owner", PeerName: "Owner", PeerURL: "https://o.example",
		PeerPublicKey: "x", RemoteShareID: "sh1", Status: "active", Prefix: "own", Mode: store.ShareModeHandover}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.DB.Exec(`UPDATE keys SET peer_link_id=? WHERE id=?`, link.ID, keys[1].ID); err != nil {
		t.Fatal(err)
	}
	peerSvc, err := e.st.CreateService(ctx, &store.Service{Slug: "own-peer", Name: "Peer", Provider: providers.PeerSlug, BaseURL: "https://o.example/proxy/x",
		AuthType: "bearer", AuthName: "Authorization", Strategy: "round_robin", CooldownSec: 1, MaxAttempts: 1})
	if err != nil {
		t.Fatal(err)
	}
	enc, _ := e.api.Pool.Box.Encrypt("acn_share_token_prop_0003")
	tokKey, err := e.st.CreateKey(ctx, store.NewKey{ServiceID: peerSvc.ID, Label: "token", SecretEnc: enc, SecretFP: "tok", Tier: "primary", Weight: 1})
	if err != nil {
		t.Fatal(err)
	}
	type target struct {
		id     int64
		secret string
		never  bool
	}
	targets := []target{{keys[0].ID, "sk-reveal-prop-0001", false}, {keys[1].ID, "sk-handed-prop-0002", true}, {tokKey.ID, "acn_share_token_prop_0003", true}}
	h := e.api.PublicHandler()
	cookie := e.cookieOf(e.super)
	rows := func() int {
		var n int
		if err := e.st.DB.QueryRow(`SELECT COUNT(*) FROM audit WHERE action='key.reveal'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	failing := false
	rapid.Check(t, func(rt *rapid.T) {
		shown, start := 0, rows()
		for i := range rapid.IntRange(1, 6).Draw(rt, "reveals") {
			if f := rapid.Bool().Draw(rt, "auditFails"); f != failing {
				q := `DROP TRIGGER fail_reveal_audit`
				if f {
					q = `CREATE TRIGGER fail_reveal_audit BEFORE INSERT ON audit WHEN NEW.action='key.reveal' BEGIN SELECT RAISE(ABORT, 'audit unavailable'); END`
				}
				if _, err := e.st.DB.Exec(q); err != nil {
					rt.Fatal(err)
				}
				failing = f
			}
			tg := rapid.SampledFrom(targets).Draw(rt, "key")
			rctx, cancel := context.WithCancel(ctx)
			hangUp := rapid.IntRange(0, 2).Draw(rt, "hangUp")
			if hangUp == 1 {
				cancel()
			}
			req := httptest.NewRequestWithContext(rctx, "POST", "/api/admin/keys/"+itoa(int(tg.id))+"/reveal", strings.NewReader("{}"))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Cookie", cookie)
			rec := httptest.NewRecorder()
			before := rows()
			w := &auditedWriter{ResponseWriter: rec, secret: tg.secret, stored: rows, before: before}
			if hangUp == 2 {
				go cancel()
			}
			h.ServeHTTP(w, req)
			cancel()
			added := rows() - before
			body := w.written.String()
			hasSecret := strings.Contains(body, tg.secret)
			if w.early {
				rt.Fatalf("reveal %d: the secret was written before its audit row", i)
			}
			if hasSecret != (added == 1) && !(added == 1 && rec.Code != 200) || added > 1 {
				rt.Fatalf("reveal %d of key %d: code %d, secret shown %v, audit rows added %d", i, tg.id, rec.Code, hasSecret, added)
			}
			if tg.never && (hasSecret || added != 0 || hangUp == 0 && rec.Code != 403) {
				rt.Fatalf("reveal %d of a key that is never revealed: code %d, secret %v, rows %d", i, rec.Code, hasSecret, added)
			}
			if failing && !tg.never && rec.Code != 0 && rec.Code != 200 && hangUp == 0 && (rec.Code != 503 || !strings.Contains(body, "audit_unavailable")) {
				rt.Fatalf("reveal %d with the audit failing: code %d %s", i, rec.Code, body)
			}
			if hasSecret {
				shown++
			}
		}
		if shown > rows()-start {
			rt.Fatalf("%d reveals showed the secret, %d audit rows were added", shown, rows()-start)
		}
	})
}
