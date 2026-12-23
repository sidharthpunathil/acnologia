package api

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/peer"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// postJSON sends body as JSON with no session and returns status and body.
func postJSON(t interface{ Fatal(...any) }, url string, body any, hdr ...string) (int, string) {
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", url, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

// v3Redeem is the redeem request receiver signs today for an invite of
// owner, with its own identity and box key.
func v3Redeem(t *testing.T, owner, receiver *env, invite string) (peer.RedeemRequest, ed25519.PrivateKey, string) {
	ctx := context.Background()
	inv, err := peer.ParseInvite(invite)
	if err != nil {
		t.Fatal(err)
	}
	o, _, err := peer.Self(ctx, owner.st, owner.api.Pool.Box, "test", owner.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	self, priv, err := peer.Self(ctx, receiver.st, receiver.api.Pool.Box, "test", receiver.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	nonce := "nonce-0123456789abcdef"
	return peer.RedeemRequest{Invite: inv.Secret, ShareID: inv.ShareID, ID: self.ID, Name: self.Name, URL: self.URL,
		PublicKey: self.PublicKey, Nonce: nonce, BoxPublicKey: self.BoxPublicKey, OwnerID: o.ID,
		Signature: peer.SignRedeemV3(priv, o.ID, inv.ShareID, peer.InviteHash(inv.Secret), nonce, self.ID, self.BoxPublicKey)}, priv, o.ID
}

// TestPropRedeemAcceptsOnlyBoundSignature: a share is redeemed only by a
// request whose id matches its public key, whose nonce is 16 to 128 bytes,
// and whose signature verifies for exactly the submitted fields under one
// canonical message: v3 naming this server as the owner, or for an older
// receiver v2 (with a box key) or v1. A redeem meant for another owner, or
// signed over other fields, is refused. A handover share needs a box key,
// and the one stored is the one signed.
func TestPropRedeemAcceptsOnlyBoundSignature(t *testing.T) {
	fewChecks(t, 40)
	a, b := newEnv(t), newEnv(t)
	a.addKeys(map[string]any{"secret": "ownerkey1-redeem"})
	otherPub, otherPriv, _ := ed25519.GenerateKey(rand.Reader)
	otherBox, _ := ecdh.X25519().GenerateKey(rand.Reader)
	otherBoxKey := base64.StdEncoding.EncodeToString(otherBox.PublicKey().Bytes())
	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		mode := rapid.SampledFrom([]string{"proxy", "handover"}).Draw(rt, "mode")
		body := map[string]any{"name": "R", "services": []string{"serpapi"}}
		if mode == "handover" {
			body["mode"], body["private_network"] = "handover", true
		}
		sh := a.newShare(body)
		req, priv, self := v3Redeem(t, a, b, sh.Invite)
		receiverBox := req.BoxPublicKey
		inv, _ := peer.ParseInvite(sh.Invite)
		hash := peer.InviteHash(inv.Secret)

		req.Nonce = rapid.SampledFrom([]string{"nonce-0123456789abcdef", strings.Repeat("n", 15), strings.Repeat("n", 16),
			strings.Repeat("n", 128), strings.Repeat("n", 129), "nonce-01234\n56789", ""}).Draw(rt, "nonce")
		req.OwnerID = rapid.SampledFrom([]string{self, self, peer.ServerID(otherPub), ""}).Draw(rt, "owner")
		req.BoxPublicKey = rapid.SampledFrom([]string{receiverBox, receiverBox, otherBoxKey, "not-a-key", ""}).Draw(rt, "box")
		idOK := rapid.IntRange(0, 6).Draw(rt, "badID") != 0
		if !idOK {
			req.ID = peer.ServerID(otherPub)
		}
		signer := priv
		if rapid.IntRange(0, 6).Draw(rt, "otherSigner") == 0 {
			signer = otherPriv
		}
		// What the signature covers: the submitted fields under one
		// version, or something else.
		msg := rapid.SampledFrom([]string{"v3", "v3", "v2", "v1", "v3-owner-self", "v3-other-box", "garbage"}).Draw(rt, "signed")
		var covers string // the canonical message the oracle accepts, or ""
		switch msg {
		case "v3":
			req.Signature = peer.SignRedeemV3(signer, req.OwnerID, req.ShareID, hash, req.Nonce, req.ID, req.BoxPublicKey)
			covers = "v3"
		case "v2":
			req.Signature = peer.SignRedeemBox(signer, req.ShareID, hash, req.Nonce, req.ID, req.BoxPublicKey)
			covers = "v2"
		case "v1":
			req.Signature = peer.SignRedeem(signer, req.ShareID, hash, req.Nonce, req.ID)
			covers = "v1"
		case "v3-owner-self":
			req.Signature = peer.SignRedeemV3(signer, self, req.ShareID, hash, req.Nonce, req.ID, req.BoxPublicKey)
			if req.OwnerID == self {
				covers = "v3"
			}
		case "v3-other-box":
			req.Signature = peer.SignRedeemV3(signer, req.OwnerID, req.ShareID, hash, req.Nonce, req.ID, otherBoxKey)
			if req.BoxPublicKey == otherBoxKey {
				covers = "v3"
			}
		case "garbage":
			req.Signature = base64.StdEncoding.EncodeToString(make([]byte, 64))
		}
		var wantVersion string
		switch {
		case req.OwnerID != "":
			wantVersion = "v3"
		case req.BoxPublicKey != "":
			wantVersion = "v2"
		default:
			wantVersion = "v1"
		}
		_, boxErr := peer.ParseBoxPublicKey(req.BoxPublicKey)
		want := idOK && signer.Equal(priv) && len(req.Nonce) >= 16 && len(req.Nonce) <= 128 &&
			covers == wantVersion && (req.OwnerID == "" || req.OwnerID == self) &&
			(req.BoxPublicKey == "" || boxErr == nil) && (mode == "proxy" || req.BoxPublicKey != "")
		status, raw := postJSON(rt, a.srv.URL+"/api/peer/v1/redeem", req)
		if (status == 200) != want {
			rt.Fatalf("%s share, owner %q, box %q, nonce %d bytes, id ok %v, signed %s by the receiver %v: %d %s, want accepted=%v",
				mode, req.OwnerID, req.BoxPublicKey, len(req.Nonce), idOK, msg, signer.Equal(priv), status, raw, want)
		}
		if status == 200 && mode == "handover" {
			var stored string
			if err := a.st.DB.QueryRowContext(ctx, `SELECT peer_box_public_key FROM shares WHERE id=?`, req.ShareID).Scan(&stored); err != nil {
				rt.Fatal(err)
			}
			if stored != req.BoxPublicKey {
				rt.Fatalf("stored box key %q, signed %q", stored, req.BoxPublicKey)
			}
		}
	})
}

// shareToken is a share token of one kind, made fresh on a.
type tokenKind string

const (
	kindActive    tokenKind = "server share, active"
	kindHandover  tokenKind = "server share, handover"
	kindPaused    tokenKind = "server share, paused"
	kindRevoked   tokenKind = "server share, revoked"
	kindExpired   tokenKind = "server share, timer ended"
	kindTimerRev  tokenKind = "server share, timer ended with revoke"
	kindPerson    tokenKind = "person share"
	kindLink      tokenKind = "reusable link"
	kindApp       tokenKind = "app"
	kindNoToken   tokenKind = "no token"
	kindBadFormat tokenKind = "made up token"
)

func (e *env) serverShareToken(t *testing.T, receiver *env, handover bool) (string, string) {
	body := map[string]any{"name": "S", "services": []string{"serpapi"}, "providers": []string{"tavily"}}
	if handover {
		body["mode"], body["private_network"] = "handover", true
	}
	sh := e.newShare(body)
	req, _, _ := v3Redeem(t, e, receiver, sh.Invite)
	status, raw := postJSON(t, e.srv.URL+"/api/peer/v1/redeem", req)
	if status != 200 {
		t.Fatalf("redeem: %d %s", status, raw)
	}
	var out peer.RedeemResponse
	_ = json.Unmarshal([]byte(raw), &out)
	return out.Token, sh.Share.ID
}

// TestPropPeerRoutesServeOnlyServerShares: the server to server routes
// (manifest, leave, provider logo, handed over keys, report) answer 2xx
// only to the token of an active share with another server. A person's
// share token, a link share token, an app token, a made up token and a
// share that is paused, revoked or whose timer ended are refused.
func TestPropPeerRoutesServeOnlyServerShares(t *testing.T) {
	fewChecks(t, 40)
	a, b := newEnv(t), newEnv(t)
	a.addKeys(map[string]any{"secret": "ownerkey1-routes"})
	kinds := []tokenKind{kindActive, kindHandover, kindPaused, kindRevoked, kindExpired, kindTimerRev, kindPerson, kindLink, kindApp, kindNoToken, kindBadFormat}
	routes := []struct{ method, path string }{
		{"GET", "/api/peer/v1/manifest"}, {"POST", "/api/peer/v1/leave"}, {"GET", "/api/peer/v1/providers/tavily/logo"},
		{"GET", "/api/peer/v1/keys"}, {"POST", "/api/peer/v1/report"},
	}
	appN := 0
	rapid.Check(t, func(rt *rapid.T) {
		kind := rapid.SampledFrom(kinds).Draw(rt, "token")
		route := rapid.SampledFrom(routes).Draw(rt, "route")
		var tok string
		switch kind {
		case kindActive, kindPaused, kindRevoked, kindExpired, kindTimerRev:
			var id string
			tok, id = a.serverShareToken(t, b, false)
			switch kind {
			case kindPaused:
				a.do(a.super, "POST", "/api/admin/shares/"+id+"/pause", nil, 200, nil)
			case kindRevoked:
				a.do(a.super, "POST", "/api/admin/shares/"+id+"/revoke", nil, 200, nil)
			case kindExpired, kindTimerRev:
				action := "expire"
				if kind == kindTimerRev {
					action = "revoke"
				}
				if _, err := a.st.DB.Exec(`UPDATE shares SET expires_at=?, end_action=? WHERE id=?`, time.Now().Add(-time.Minute).Unix(), action, id); err != nil {
					rt.Fatal(err)
				}
			}
		case kindHandover:
			tok, _ = a.serverShareToken(t, b, true)
		case kindPerson:
			_, code := a.newPersonShare(map[string]any{"name": "P", "services": []string{"serpapi"}})
			tok, _ = a.redeemProxy(code)
		case kindLink:
			_, code := a.newLinkShare(map[string]any{"name": "L", "services": []string{"serpapi"}})
			tok, _ = a.redeemProxy(code)
		case kindApp:
			appN++
			_, tok = a.app(map[string]any{"name": fmt.Sprintf("app%d", appN)})
		case kindBadFormat:
			tok = "acn_" + strings.Repeat("x", 40)
		}
		req, _ := http.NewRequest(route.method, a.srv.URL+route.path, strings.NewReader(`{"keys":[]}`))
		req.Header.Set("Content-Type", "application/json")
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			rt.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		ok := resp.StatusCode >= 200 && resp.StatusCode < 300
		server := kind == kindActive || kind == kindHandover
		if ok && !server {
			rt.Fatalf("%s %s with a %s token: %d %s", route.method, route.path, kind, resp.StatusCode, raw)
		}
		if !server && resp.StatusCode != 401 && resp.StatusCode != 403 {
			rt.Fatalf("%s %s with a %s token: %d %s, want 401 or 403", route.method, route.path, kind, resp.StatusCode, raw)
		}
		if server && route.path == "/api/peer/v1/manifest" && !ok {
			rt.Fatalf("an active share's manifest: %d %s", resp.StatusCode, raw)
		}
		if kind == kindTimerRev && !strings.Contains(string(raw), "share_revoked") {
			rt.Fatalf("a share whose timer ended with revoke: %d %s", resp.StatusCode, raw)
		}
	})
}

// TestPropReceiverReportTouchesOwnShare: whatever a receiver reports with
// one handover share's token (any key ids, negative counts, any status
// word), only that share's handover records change, counts stay at or
// above zero and statuses stay known words.
func TestPropReceiverReportTouchesOwnShare(t *testing.T) {
	fewChecks(t, 40)
	a, b := newEnv(t), newEnv(t)
	keys := a.addKeys(map[string]any{"secret": "ownerkey1-report-aaaa"}, map[string]any{"secret": "ownerkey2-report-bbbb"})
	tok1, sh1 := a.serverShareToken(t, b, true)
	tok2, sh2 := a.serverShareToken(t, b, true)
	for _, tok := range []string{tok1, tok2} {
		if st, _, _ := peerCall(t, "GET", a.srv.URL+"/api/peer/v1/keys", tok); st != 200 {
			t.Fatalf("keys: %d", st)
		}
	}
	rows := func(rt interface{ Fatal(...any) }, share string) string {
		r, err := a.st.DB.Query(`SELECT key_id, peer_id, service, label, handed_at, renewed_at, valid_until, COALESCE(wiped_at,-1), wipe_reason,
			COALESCE(reported_requests,-1), reported_status, COALESCE(reported_at,-1) FROM share_handovers WHERE share_id=? ORDER BY key_id`, share)
		if err != nil {
			rt.Fatal(err)
		}
		defer r.Close()
		var out []string
		for r.Next() {
			var v [12]any
			ptrs := make([]any, len(v))
			for i := range v {
				ptrs[i] = &v[i]
			}
			if err := r.Scan(ptrs...); err != nil {
				rt.Fatal(err)
			}
			out = append(out, fmt.Sprint(v))
		}
		return strings.Join(out, "\n")
	}
	if rows(t, sh2) == "" || rows(t, sh1) == "" {
		t.Fatal("no handover records to compare")
	}
	ids := []int64{keys[0].ID, keys[1].ID, 0, -1, 999999}
	rapid.Check(t, func(rt *rapid.T) {
		before := rows(rt, sh2)
		var rep []map[string]any
		for range rapid.IntRange(0, 4).Draw(rt, "entries") {
			rep = append(rep, map[string]any{"id": rapid.SampledFrom(ids).Draw(rt, "id"),
				"requests": rapid.SampledFrom([]int64{0, 1, 5, -1, -1 << 40, 1 << 40}).Draw(rt, "requests"),
				"status":   rapid.SampledFrom([]string{"active", "disabled", "cooldown", "pwned", "", "<script>"}).Draw(rt, "status")})
		}
		status, raw := postJSON(rt, a.srv.URL+"/api/peer/v1/report", map[string]any{"keys": rep}, "Authorization", "Bearer "+tok1)
		if status != 200 {
			rt.Fatalf("report: %d %s", status, raw)
		}
		if after := rows(rt, sh2); after != before {
			rt.Fatalf("share 1's report changed share 2's records:\n%s\n->\n%s", before, after)
		}
		r, err := a.st.DB.Query(`SELECT COALESCE(reported_requests,0), reported_status FROM share_handovers`)
		if err != nil {
			rt.Fatal(err)
		}
		defer r.Close()
		for r.Next() {
			var n int64
			var st string
			if err := r.Scan(&n, &st); err != nil {
				rt.Fatal(err)
			}
			switch st {
			case "", "active", "disabled", "exhausted", "invalid", "banned", "cooldown", "unknown":
			default:
				rt.Fatalf("stored status %q", st)
			}
			if n < 0 {
				rt.Fatalf("stored %d requests", n)
			}
		}
	})
}

// TestPropRevealSecretsOnlyAfterRecord: whatever keys a reveal share
// covers (hidden or not, in rotation or not) and wherever the claim's
// transaction fails (the share update, any reveal record, the app), the
// answer carries a secret only when every returned key has its reveal
// record and the share is claimed, and the keys returned are exactly the
// shown, in rotation keys of the share's services.
func TestPropRevealSecretsOnlyAfterRecord(t *testing.T) {
	fewChecks(t, 30)
	e := newEnv(t)
	for _, q := range []string{
		`CREATE TABLE prop_fail(at_ INTEGER NOT NULL, n INTEGER NOT NULL)`,
		`INSERT INTO prop_fail(at_, n) VALUES(0, 0)`,
		`CREATE TRIGGER prop_fail_reveal BEFORE INSERT ON share_reveals WHEN (SELECT at_ FROM prop_fail)=1
			AND (SELECT COUNT(*) FROM share_reveals WHERE share_id=NEW.share_id) >= (SELECT n FROM prop_fail)
			BEGIN SELECT RAISE(ABORT, 'disk full'); END`,
		`CREATE TRIGGER prop_fail_claim BEFORE UPDATE OF claimed_at ON shares WHEN (SELECT at_ FROM prop_fail)=2
			BEGIN SELECT RAISE(ABORT, 'disk full'); END`,
		`CREATE TRIGGER prop_fail_app BEFORE UPDATE ON apps WHEN (SELECT at_ FROM prop_fail)=3
			BEGIN SELECT RAISE(ABORT, 'disk full'); END`,
	} {
		if _, err := e.st.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	seq := 0
	rapid.Check(t, func(rt *rapid.T) {
		if _, err := e.st.DB.Exec(`UPDATE prop_fail SET at_=0`); err != nil {
			rt.Fatal(err)
		}
		// Fresh keys for this check: the earlier checks' are disabled.
		if _, err := e.st.DB.Exec(`UPDATE keys SET status='disabled'`); err != nil {
			rt.Fatal(err)
		}
		secrets := map[string]bool{}
		want := map[string]bool{}
		for range rapid.IntRange(1, 4).Draw(rt, "keys") {
			seq++
			secret := fmt.Sprintf("revealkey-%04d-abcdefgh", seq)
			hidden := rapid.IntRange(0, 3).Draw(rt, "hidden") == 0
			k := e.addKeys(map[string]any{"secret": secret, "hidden": hidden})[0]
			status := rapid.SampledFrom([]string{"active", "active", "cooling", "exhausted", "disabled", "invalid", "banned"}).Draw(rt, "status")
			if _, err := e.st.DB.Exec(`UPDATE keys SET status=? WHERE id=?`, status, k.ID); err != nil {
				rt.Fatal(err)
			}
			secrets[secret] = true
			if !hidden && status != "disabled" && status != "invalid" && status != "banned" {
				want[secret] = true
			}
		}
		st, raw := e.send(e.super, "POST", "/api/admin/shares", []byte(`{"name":"Raw","services":["serpapi"],"mode":"reveal","recipient":"person","label":"Dana"}`))
		if st == 400 && strings.Contains(raw, "no_revealable_keys") {
			if len(want) != 0 {
				rt.Fatalf("a share over %d revealable keys was refused: %s", len(want), raw)
			}
			return
		}
		var psh personShareResp
		if st != 201 || json.Unmarshal([]byte(raw), &psh) != nil {
			rt.Fatalf("create reveal share: %d %s", st, raw)
		}
		id, code := psh.Share.ID, strings.TrimPrefix(psh.ClaimURL, e.srv.URL+"/claim/")
		fault := rapid.IntRange(0, 3).Draw(rt, "fault")
		n := rapid.IntRange(0, 3).Draw(rt, "failAt")
		if _, err := e.st.DB.Exec(`UPDATE prop_fail SET at_=?, n=?`, fault, n); err != nil {
			rt.Fatal(err)
		}
		status, out, raw := e.claim("redeem", code)
		_, _ = e.st.DB.Exec(`UPDATE prop_fail SET at_=0`)
		var claimed *int64
		_ = e.st.DB.QueryRow(`SELECT claimed_at FROM shares WHERE id=?`, id).Scan(&claimed)
		recorded := map[int64]bool{}
		r, err := e.st.DB.Query(`SELECT key_id FROM share_reveals WHERE share_id=?`, id)
		if err != nil {
			rt.Fatal(err)
		}
		for r.Next() {
			var k int64
			_ = r.Scan(&k)
			recorded[k] = true
		}
		r.Close()
		leaked := false
		for s := range secrets {
			if strings.Contains(raw, s) {
				leaked = true
			}
		}
		if status != 200 {
			if leaked {
				rt.Fatalf("a failed claim (%d) carried a secret: %s", status, raw)
			}
			return
		}
		if claimed == nil {
			rt.Fatalf("secrets went out with the share unclaimed: %s", raw)
		}
		keys, _ := out["keys"].([]any)
		got := map[string]bool{}
		for _, k := range keys {
			m := k.(map[string]any)
			got[m["secret"].(string)] = true
		}
		if len(got) != len(want) || len(recorded) != len(want) {
			rt.Fatalf("revealed %d keys with %d records, want %d", len(got), len(recorded), len(want))
		}
		for s := range want {
			if !got[s] {
				rt.Fatalf("did not reveal %s", s)
			}
		}
	})
}

// sharingRouteGuard reports whether a route belongs to the superadmin
// group for sharing, the provider refresh and AI prices and models.
func sharingRouteGuard(path string) bool {
	for _, p := range []string{"/api/admin/shares", "/api/admin/peers", "/api/admin/identity", "/api/admin/providers/refresh",
		"/api/admin/ai/prices", "/api/admin/ai/models", "/api/admin/ai/rules"} {
		if path == p || strings.HasPrefix(path, p+"/") {
			return true
		}
	}
	return strings.HasPrefix(path, "/api/admin/providers/") && strings.HasSuffix(path, "/refresh")
}

func concretePath(p string) string {
	r := strings.NewReplacer("{id}", "999999", "{slug}", "serpapi", "{model}", "claude-opus-5-5")
	return r.Replace(p)
}

// TestPropSuperadminRoutesRefuseOthers: every write to sharing (shares,
// peers, identity), the provider refresh and Claude's prices, models and
// rules is refused to admins, members, app tokens and admin tokens scoped
// below admin, and to a form post even from a superadmin; and every
// control MCP tool for those routes is listed for superadmins only. The
// sharing routes open without a session are exactly the well-known
// identity, peer preview, redeem and revoke, and claim preview and redeem.
func TestPropSuperadminRoutesRefuseOthers(t *testing.T) {
	fewChecks(t, 5)
	e := newEnv(t)
	admin := e.adminClient()
	e.do(e.super, "POST", "/api/admin/users", map[string]any{"email": "mem@x.io", "password": "memberpass12", "role": "member"}, 201, nil)
	member := client()
	e.do(member, "POST", "/api/auth/login", map[string]any{"email": "mem@x.io", "password": "memberpass12"}, 200, nil)
	_, appTok := e.app(map[string]any{"name": "routes"})
	tokens := map[string]string{}
	for _, scope := range []string{"read", "write"} {
		var at struct {
			Token string `json:"token"`
		}
		e.do(e.super, "POST", "/api/admin/tokens", map[string]any{"name": "t-" + scope, "scope": scope}, 201, &at)
		tokens[scope] = at.Token
	}
	var guarded []walkedRoute
	var open []walkedRoute
	for _, r := range e.api.walkRoutes() {
		if sharingRouteGuard(r.Path) && r.Method != "GET" && r.Method != "HEAD" && r.Method != "OPTIONS" {
			guarded = append(guarded, r)
		}
		if strings.HasPrefix(r.Path, "/api/peer/") || strings.HasPrefix(r.Path, "/api/claim/") || r.Path == "/.well-known/acnologia" {
			open = append(open, r)
		}
	}
	if len(guarded) < 20 {
		t.Fatalf("found only %d guarded routes: %v", len(guarded), guarded)
	}
	send := func(rt *rapid.T, c *http.Client, method, path, ctype, body, bearer string) (int, string) {
		req, _ := http.NewRequest(method, e.srv.URL+path, strings.NewReader(body))
		if ctype != "" {
			req.Header.Set("Content-Type", ctype)
		}
		if ctype == "application/json" {
			req.Header.Set("X-Requested-With", "test")
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := c.Do(req)
		if err != nil {
			rt.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp.StatusCode, string(raw)
	}
	rapid.Check(t, func(rt *rapid.T) {
		for _, r := range guarded {
			path := concretePath(r.Path)
			body := rapid.SampledFrom([]string{`{}`, `{"name":"x","services":["serpapi"]}`, `{"apply":"auto"}`, `[]`}).Draw(rt, "body")
			for _, who := range []struct {
				name   string
				c      *http.Client
				bearer string
				ctype  string
				want   []int
			}{
				{"admin", admin, "", "application/json", []int{403}},
				{"member", member, "", "application/json", []int{403}},
				{"write token", http.DefaultClient, tokens["write"], "application/json", []int{403}},
				{"read token", http.DefaultClient, tokens["read"], "application/json", []int{403}},
				{"app token", http.DefaultClient, appTok, "application/json", []int{401, 403}},
				{"no session", http.DefaultClient, "", "application/json", []int{401}},
				{"superadmin form", e.super, "", rapid.SampledFrom([]string{"application/x-www-form-urlencoded", "text/plain", "multipart/form-data; boundary=x"}).Draw(rt, "form"), []int{415, 400}},
			} {
				method := r.Method
				if r.All {
					method = "POST"
				}
				b := body
				if who.name == "superadmin form" {
					b = "name=x&services=serpapi"
				}
				status, raw := send(rt, who.c, method, path, who.ctype, b, who.bearer)
				okStatus := false
				for _, w := range who.want {
					okStatus = okStatus || status == w
				}
				if !okStatus {
					rt.Fatalf("%s %s as %s: %d %s, want %v", method, path, who.name, status, raw, who.want)
				}
			}
		}
	})
	// The control MCP lists tools for those routes to superadmins only.
	for _, tl := range ctlTools {
		if tl.Path == "" || tl.Method == "" || tl.Method == "GET" {
			continue
		}
		p := strings.Split(tl.Path, "?")[0]
		if sharingRouteGuard(p) && tl.Role != store.RoleSuperadmin {
			t.Errorf("control tool %s (%s %s) is listed for %s", tl.Name, tl.Method, tl.Path, tl.Role)
		}
	}
	// No session: only the listed sharing routes answer.
	openOK := map[string]bool{"GET /.well-known/acnologia": true, "POST /api/peer/v1/preview": true, "POST /api/peer/v1/redeem": true,
		"POST /api/peer/v1/revoke": true, "POST /api/claim/v1/preview": true, "POST /api/claim/v1/redeem": true}
	for _, r := range open {
		status, raw := func() (int, string) {
			req, _ := http.NewRequest(r.Method, e.srv.URL+concretePath(r.Path), strings.NewReader(`{}`))
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, string(b)
		}()
		key := r.Method + " " + r.Path
		unauth := status == 401 && bodyCode(raw) == "unauthenticated"
		if openOK[key] {
			if unauth {
				t.Errorf("%s is open by design but asks for a token: %s", key, raw)
			}
			continue
		}
		if !unauth {
			t.Errorf("%s answered %d without a token: %s", key, status, raw)
		}
	}
}
