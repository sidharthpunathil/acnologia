package store

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// TestPropRedactorKnowsEveryStoredSecret: right after any write that adds or
// replaces a stored secret (a key, a webhook URL or signing secret, an
// egress proxy URL, a peer share token, an OAuth client secret or account
// token), text naming that secret is stored scrubbed, whichever way it is
// stored: an event, an audit row, or a key's last error.
func TestPropRedactorKnowsEveryStoredSecret(t *testing.T) {
	s := scrubStore(t)
	ctx := context.Background()
	sv := scrubService(t, s)
	sink, err := s.CreateKey(ctx, NewKey{ServiceID: sv.ID, Label: "sink", SecretEnc: []byte("sink-secret-0000000000"), SecretFP: "sink"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Redactor().Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	n := 0
	rapid.Check(t, func(t *rapid.T) {
		n++
		secret := rapid.StringMatching(`[a-z0-9]{6}`).Draw(t, "head") + fmt.Sprintf("-%d-", n) + rapid.StringMatching(`[a-z]{10,20}`).Draw(t, "tail")
		sec := []byte(secret)
		var err error
		writer := rapid.SampledFrom([]string{"key", "key secret", "webhook", "webhook url", "webhook secret", "egress", "egress url",
			"peer link", "oauth client", "oauth credential", "oauth refresh"}).Draw(t, "writer")
		switch writer {
		case "key":
			_, err = s.CreateKey(ctx, NewKey{ServiceID: sv.ID, Label: "k", SecretEnc: sec, SecretFP: fmt.Sprint("w", n)})
		case "key secret":
			var k *Key
			if k, err = s.CreateKey(ctx, NewKey{ServiceID: sv.ID, Label: "k", SecretEnc: []byte(fmt.Sprintf("before-%d-xxxxxxxxxxxx", n)), SecretFP: fmt.Sprint("w", n)}); err == nil {
				if err = s.Redactor().Refresh(ctx); err == nil {
					err = s.UpdateKey(ctx, k.ID, KeyPatch{SecretEnc: sec, SecretFP: fmt.Sprint("w2-", n)})
				}
			}
		case "webhook":
			_, err = s.CreateWebhook(ctx, &Webhook{Name: "w", URLEnc: sec, Format: "json"})
		case "webhook secret":
			_, err = s.CreateWebhook(ctx, &Webhook{Name: "w", URLEnc: []byte("https://hook.example/x"), SecretEnc: sec, Format: "json"})
		case "webhook url":
			var w *Webhook
			if w, err = s.CreateWebhook(ctx, &Webhook{Name: "w", URLEnc: []byte("https://hook.example/y"), Format: "json"}); err == nil {
				if err = s.Redactor().Refresh(ctx); err == nil {
					w.URLEnc = sec
					err = s.UpdateWebhook(ctx, w)
				}
			}
		case "egress":
			_, err = s.CreateEgress(ctx, &EgressProxy{Name: "e", URLEnc: sec})
		case "egress url":
			var p *EgressProxy
			if p, err = s.CreateEgress(ctx, &EgressProxy{Name: "e", URLEnc: []byte("http://proxy.example:1")}); err == nil {
				if err = s.Redactor().Refresh(ctx); err == nil {
					p.URLEnc = sec
					err = s.UpdateEgress(ctx, p)
				}
			}
		case "peer link":
			_, err = s.CreatePeerLink(ctx, &PeerLink{PeerID: fmt.Sprint("acn_srv_", n), PeerURL: "https://o.example", PeerPublicKey: "k",
				RemoteShareID: fmt.Sprint("shr_", n), Status: "active", Prefix: "o", TokenEnc: sec}, 0)
		case "oauth client":
			err = s.SetServiceOAuthClient(ctx, ServiceOAuthClient{ServiceID: sv.ID, ClientID: "c", ClientSecretEnc: sec})
		case "oauth credential":
			err = s.PutOAuthCredential(ctx, OAuthCredential{KeyID: sink.ID, ServiceID: sv.ID, AccessEnc: sec, RefreshEnc: []byte("r-0000000000")})
		case "oauth refresh":
			if err = s.PutOAuthCredential(ctx, OAuthCredential{KeyID: sink.ID, ServiceID: sv.ID, AccessEnc: []byte("a-0000000000")}); err == nil {
				if err = s.Redactor().Refresh(ctx); err == nil {
					err = s.UpdateOAuthTokens(ctx, sink.ID, []byte("a-1111111111"), sec, time.Now().Add(time.Hour))
				}
			}
		}
		if err != nil {
			t.Fatalf("%s: %v", writer, err)
		}
		text := "upstream said: bad token " + secret + " (retry)"
		var stored string
		switch rapid.SampledFrom([]string{"event", "audit", "last error"}).Draw(t, "sink") {
		case "event":
			s.AddEvent(ctx, NewEvent{Kind: "error", ServiceID: sv.ID, Detail: text})
			err = s.DB.QueryRow(`SELECT detail FROM events ORDER BY id DESC LIMIT 1`).Scan(&stored)
		case "audit":
			s.AddAudit(ctx, nil, "test", "x", text)
			err = s.DB.QueryRow(`SELECT detail FROM audit ORDER BY id DESC LIMIT 1`).Scan(&stored)
		case "last error":
			if err = s.ApplyEffect(ctx, sink.ID, KeyEffect{LastError: &text}); err == nil {
				err = s.DB.QueryRow(`SELECT last_error FROM keys WHERE id=?`, sink.ID).Scan(&stored)
			}
		}
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(stored, secret) {
			t.Fatalf("after a %s write the stored text still holds the secret: %q", writer, stored)
		}
	})
}

// Every function that writes a column the redactor reads (secretSources)
// tells it to reload. Only writes that blank a secret are exempt: a
// redactor that still knows a removed secret over-redacts, nothing more.
func TestSecretColumnWritersInvalidateRedactor(t *testing.T) {
	write := regexp.MustCompile(`(?is)(INSERT INTO|UPDATE)\s+(keys|webhooks|egress_proxies|peer_links|service_oauth_clients|oauth_credentials)\b.*\b(secret_enc|url_enc|token_enc|client_secret_enc|refresh_enc|access_enc)\b`)
	blanks := map[string]bool{
		"wipeKeysTx":         true, // zeroes the secret; WipeKeys and DeletePeerLink reload
		"ClearPeerLinkToken": true, // sets the token to NULL
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		af, err := parser.ParseFile(token.NewFileSet(), f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range af.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil || blanks[fd.Name.Name] {
				continue
			}
			writes, reloads := false, false
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.BasicLit:
					writes = writes || x.Kind == token.STRING && write.MatchString(x.Value)
				case *ast.SelectorExpr:
					reloads = reloads || x.Sel.Name == "keysChanged"
				}
				return true
			})
			if writes && !reloads {
				t.Errorf("%s: %s writes a stored secret without calling keysChanged", f, fd.Name.Name)
			}
		}
	}
}
