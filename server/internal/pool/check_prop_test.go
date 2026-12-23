package pool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/redact"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// checkedService adds a service of provider slug at base to the pool's store.
func checkedService(t interface{ Fatal(...any) }, p *Pool, slug, base, authType, authName string) *store.Service {
	n := propSvcSeq.Add(1)
	sv, err := p.Store.CreateService(context.Background(), &store.Service{Slug: fmt.Sprint("chk-", n), Name: fmt.Sprint("C", n), Provider: slug,
		BaseURL: base, AuthType: authType, AuthName: authName, Strategy: "round_robin", CooldownSec: 1, MaxAttempts: 1})
	if err != nil {
		t.Fatal(err)
	}
	return sv
}

// propSecretKey stores a key with the given secret on sv.
func propSecretKey(t interface{ Fatal(...any) }, p *Pool, sv *store.Service, secret string) *store.Key {
	n := propKeySeq.Add(1)
	enc, err := p.Box.Encrypt(secret)
	if err != nil {
		t.Fatal(err)
	}
	k, err := p.Store.CreateKey(context.Background(), store.NewKey{ServiceID: sv.ID, Label: fmt.Sprint("sk", n), SecretEnc: enc,
		SecretFP: fmt.Sprint("skfp", n), Hint: "x", Tier: "primary", Weight: 1, Priority: 100})
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func getKey(t interface{ Fatal(...any) }, st *store.Store, id int64) *store.Key {
	k, err := st.GetKey(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// A health check that keeps finding nothing left, with no reset time from
// the provider, never pushes a future reset estimate later: once set to T,
// it stays T while T is ahead, and only a passed estimate is replaced, by
// one a day out.
func TestPropCheckKeepsQuotaResetEstimate(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"remaining":0}`))
	}))
	defer up.Close()
	const slug = "prop-spent"
	providers.Set(slug, &providers.Spec{BaseURL: up.URL, Auth: providers.Auth{Type: "header", Name: "X-Key"},
		Health: &providers.Health{Method: "GET", Path: "/me", Quota: &providers.QuotaPaths{Remaining: []string{"remaining"}}}})
	defer providers.Remove(slug)
	p, st, _, _ := leastUsedPool(t)
	ctx := context.Background()
	sv := checkedService(t, p, slug, up.URL, "header", "X-Key")
	rapid.Check(t, func(t *rapid.T) {
		k := newPropKey(t, p, sv, false)
		steps := rapid.IntRange(1, 10).Draw(t, "steps")
		for i := range steps {
			// Time passing: the stored estimate moves closer, or past.
			if rapid.Bool().Draw(t, fmt.Sprint("advance", i)) {
				secs := rapid.OneOf(rapid.Int64Range(1, 120), rapid.Int64Range(60, 3600), rapid.Int64Range(3600, 30*3600)).Draw(t, fmt.Sprint("by", i))
				if _, err := st.DB.ExecContext(ctx, `UPDATE keys SET quota_reset_at=quota_reset_at-? WHERE id=?`, secs, k.ID); err != nil {
					t.Fatal(err)
				}
			}
			before := getKey(t, st, k.ID)
			if err := p.Check(ctx, sv, before); err != nil {
				t.Fatalf("step %d: check: %v", i, err)
			}
			after := getKey(t, st, k.ID)
			if after.Status != store.StatusExhausted || after.QuotaResetAt == nil {
				t.Fatalf("step %d: status %s, reset %v after a check reading nothing left", i, after.Status, after.QuotaResetAt)
			}
			now := time.Now()
			if before.QuotaResetAt != nil && before.QuotaResetAt.After(now.Add(time.Second)) {
				if !after.QuotaResetAt.Equal(*before.QuotaResetAt) {
					t.Fatalf("step %d: reset estimate moved from %v to %v while still ahead", i, before.QuotaResetAt, after.QuotaResetAt)
				}
			} else if before.QuotaResetAt == nil || before.QuotaResetAt.Before(now.Add(-time.Second)) {
				if d := after.QuotaResetAt.Sub(now); d < 24*time.Hour-5*time.Second || d > 24*time.Hour+time.Second {
					t.Fatalf("step %d: a passed estimate became %v from now, want a day", i, d)
				}
			}
		}
	})
}

// A provider without a health check never has a check change a key: the
// check returns ErrNoHealthCheck and the key's status, last OK, last check
// time, error and quota are all as they were, whatever state it is in.
func TestPropCheckWithoutHealthLeavesKey(t *testing.T) {
	p, st, _, _ := leastUsedPool(t)
	ctx := context.Background()
	const slug = "prop-nohealth"
	providers.Set(slug, &providers.Spec{Auth: providers.Auth{Type: "header", Name: "X-Key"}})
	defer providers.Remove(slug)
	providerOf := map[bool]string{false: "generic", true: slug}
	rapid.Check(t, func(t *rapid.T) {
		sv := checkedService(t, p, providerOf[rapid.Bool().Draw(t, "custom")], "https://nohealth.example", "header", "X-Key")
		if rapid.Bool().Draw(t, "trusted") {
			if err := st.SetServiceTrusted(ctx, sv.ID); err != nil {
				t.Fatal(err)
			}
			sv.TargetTrusted = true
		}
		k := newPropKey(t, p, sv, rapid.Bool().Draw(t, "hidden"))
		status := rapid.SampledFrom([]string{store.StatusActive, store.StatusInvalid, store.StatusExhausted, store.StatusDisabled, store.StatusBanned}).Draw(t, "status")
		opt := func(name string, v any) any {
			if rapid.Bool().Draw(t, name) {
				return v
			}
			return nil
		}
		now := time.Now().Unix()
		if _, err := st.DB.ExecContext(ctx, `UPDATE keys SET status=?, last_error=?, quota_limit=?, quota_remaining=?, quota_reset_at=?, last_ok_at=?,
			cooldown_until=?, consecutive_fails=? WHERE id=?`,
			status, rapid.SampledFrom([]string{"", "invalid key: 401", "quota exhausted"}).Draw(t, "lastError"),
			opt("hasLimit", rapid.Int64Range(0, 1000).Draw(t, "limit")), opt("hasRemaining", rapid.Int64Range(0, 1000).Draw(t, "remaining")),
			opt("hasReset", now+rapid.Int64Range(-3600, 3600).Draw(t, "reset")), opt("hasOK", now-rapid.Int64Range(0, 86400).Draw(t, "ok")),
			opt("hasCooldown", now+rapid.Int64Range(-60, 600).Draw(t, "cool")), rapid.IntRange(0, 5).Draw(t, "fails"), k.ID); err != nil {
			t.Fatal(err)
		}
		before := getKey(t, st, k.ID)
		err := p.Check(ctx, sv, before)
		if !errors.Is(err, ErrNoHealthCheck) {
			t.Fatalf("check without a health check returned %v", err)
		}
		after := getKey(t, st, k.ID)
		b, _ := json.Marshal(before)
		a, _ := json.Marshal(after)
		if string(a) != string(b) {
			t.Fatalf("a check without a health check changed the key:\nbefore %s\nafter  %s", b, a)
		}
	})
}

// A health check never follows a redirect: whatever 3xx the upstream
// answers, to another path or another server, nothing reaches the target,
// with the key in a header or in the query.
func TestPropCheckNeverFollowsRedirect(t *testing.T) {
	var targetHits atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer target.Close()
	var mu sync.Mutex
	var code int
	var location string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			targetHits.Add(1)
			_, _ = w.Write([]byte(`{}`))
			return
		}
		mu.Lock()
		c, loc := code, location
		mu.Unlock()
		w.Header().Set("Location", loc)
		w.WriteHeader(c)
	}))
	defer up.Close()
	p, _, _, _ := leastUsedPool(t)
	ctx := context.Background()
	for _, auth := range []string{"header", "query"} {
		slug := "prop-redirect-" + auth
		providers.Set(slug, &providers.Spec{BaseURL: up.URL, Auth: providers.Auth{Type: auth, Name: "api_key"},
			Health: &providers.Health{Method: "GET", Path: "/check"}})
		defer providers.Remove(slug)
	}
	rapid.Check(t, func(t *rapid.T) {
		auth := rapid.SampledFrom([]string{"header", "query"}).Draw(t, "auth")
		sv := checkedService(t, p, "prop-redirect-"+auth, up.URL, auth, "api_key")
		c := rapid.SampledFrom([]int{301, 302, 303, 307, 308}).Draw(t, "code")
		loc := rapid.SampledFrom([]string{target.URL + "/steal", up.URL + "/elsewhere", "/elsewhere", target.URL + "/check?x=1"}).Draw(t, "location")
		mu.Lock()
		code, location = c, loc
		mu.Unlock()
		k := newPropKey(t, p, sv, false)
		before := targetHits.Load()
		_ = p.Check(ctx, sv, k)
		if targetHits.Load() != before {
			t.Fatalf("a %d to %s was followed with the key", code, location)
		}
	})
}

// A service from a peer link that is not on a private network is checked
// only at public addresses: a base URL that names or resolves to this
// machine is never reached, with or without an egress proxy set.
func TestPropPublicOnlyCheckNeverReachesPrivate(t *testing.T) {
	var hits atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer up.Close()
	u, _ := url.Parse(up.URL)
	port := u.Port()
	const slug = "prop-publiconly"
	providers.Set(slug, &providers.Spec{Auth: providers.Auth{Type: "header", Name: "X-Key"}, Health: &providers.Health{Method: "GET", Path: "/check"}})
	defer providers.Remove(slug)
	p, _, _, _ := leastUsedPool(t)
	ctx := context.Background()
	// Untouched by the test: the pool's own clients, as a server builds them.
	p.PublicClient = publicClient()
	rapid.Check(t, func(t *rapid.T) {
		host := rapid.SampledFrom([]string{"127.0.0.1", "localhost", "[::ffff:127.0.0.1]", "127.1", "0x7f.0.0.1"}).Draw(t, "host")
		base := "http://" + host + ":" + port
		sv := checkedService(t, p, slug, base, "header", "X-Key")
		link := rapid.Int64Range(1, 50).Draw(t, "link")
		trusted := rapid.Bool().Draw(t, "peerTrusted")
		// A service of a peer link, as the store reads it with its link's trust.
		fresh := *sv
		fresh.PeerLinkID, fresh.PeerTrusted = &link, trusted
		if fresh.PublicOnly() == trusted {
			t.Fatalf("PublicOnly() = %v with peer_trusted %v", fresh.PublicOnly(), trusted)
		}
		k := newPropKey(t, p, sv, false)
		before := hits.Load()
		err := p.Check(ctx, &fresh, k)
		reached := hits.Load() != before
		if fresh.PublicOnly() && reached {
			t.Fatalf("an untrusted peer service's check reached %s (%v)", base, err)
		}
		if c, err := p.checkClient(ctx, &fresh, k); fresh.PublicOnly() && (err != nil || c != p.PublicClient) {
			t.Fatalf("checkClient for an untrusted peer service: %v, %v", c, err)
		}
	})
}

// A key is only ever checked against its own service: checking it against
// another service fails with ErrWrongService before any request, and a
// check against its own sends it to that service's host alone.
func TestPropCheckRefusesOtherServicesKey(t *testing.T) {
	type hit struct{ path, key string }
	var mu sync.Mutex
	var hits []hit
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, hit{r.URL.Path, r.Header.Get("X-Key")})
		mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	}))
	defer up.Close()
	const slug = "prop-ownservice"
	providers.Set(slug, &providers.Spec{Auth: providers.Auth{Type: "header", Name: "X-Key"}, Health: &providers.Health{Method: "GET", Path: "/check"}})
	defer providers.Remove(slug)
	p, _, _, _ := leastUsedPool(t)
	ctx := context.Background()
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(2, 3).Draw(t, "services")
		var svcs []*store.Service
		var keys []*store.Key
		secrets := map[int64]string{}
		for i := range n {
			sv := checkedService(t, p, slug, fmt.Sprintf("%s/s%d", up.URL, i), "header", "X-Key")
			svcs = append(svcs, sv)
			for j := range rapid.IntRange(1, 2).Draw(t, fmt.Sprint("keys", i)) {
				sec := fmt.Sprintf("own-secret-%d-%d-%d", sv.ID, i, j)
				k := propSecretKey(t, p, sv, sec)
				keys = append(keys, k)
				secrets[k.ID] = sec
			}
		}
		for c := range rapid.IntRange(1, 6).Draw(t, "checks") {
			si := rapid.IntRange(0, n-1).Draw(t, fmt.Sprint("svc", c))
			sv := svcs[si]
			k := rapid.SampledFrom(keys).Draw(t, fmt.Sprint("key", c))
			mu.Lock()
			hits = nil
			mu.Unlock()
			err := p.Check(ctx, sv, k)
			mu.Lock()
			got := append([]hit(nil), hits...)
			mu.Unlock()
			if k.ServiceID != sv.ID {
				if !errors.Is(err, ErrWrongService) || len(got) != 0 {
					t.Fatalf("key of service %d checked against %d: err %v, requests %v", k.ServiceID, sv.ID, err, got)
				}
				continue
			}
			want := fmt.Sprintf("/s%d/check", si)
			for _, h := range got {
				if h.path != want || h.key != secrets[k.ID] {
					t.Fatalf("check of key %d on service %d sent %+v, want %s with its own key", k.ID, sv.ID, h, want)
				}
			}
			if len(got) != 1 {
				t.Fatalf("check of key %d on its service made %d requests", k.ID, len(got))
			}
		}
	})
}

// secretForms are the spellings of a secret that can reach a message: raw,
// query and path escaped, and JSON escaped.
func secretForms(secret string) []string {
	forms := []string{}
	for _, v := range providers.SecretVariants(secret) {
		j, _ := json.Marshal(v)
		forms = append(forms, v, url.QueryEscape(v), url.PathEscape(v), string(j[1:len(j)-1]))
	}
	return forms
}

// propSecret draws a secret with characters that escape differently in a
// query, a path and JSON: a plain token, a Basic login, or a JSON multi
// part secret.
func propSecret(t *rapid.T) string {
	tok := func(label string) string {
		body := rapid.StringOfN(rapid.SampledFrom([]rune("abcXYZ0189+/=:@?&%# ._~-\"\\<>é")), 6, 16, -1).Draw(t, label)
		return "Sk" + body + "Z9"
	}
	switch rapid.IntRange(0, 2).Draw(t, "shape") {
	case 1:
		return "user-" + tok("login") + ":" + tok("password")
	case 2:
		b, _ := json.Marshal(map[string]string{"id": tok("id"), "secret": tok("part")})
		return string(b)
	}
	return tok("secret")
}

// embed builds a message around secret forms, with multibyte text next to them.
func embedSecret(t *rapid.T, forms []string) string {
	var b strings.Builder
	for i := range rapid.IntRange(1, 4).Draw(t, "pieces") {
		b.WriteString(rapid.SampledFrom([]string{"", "é", "upstream said ", "key=", "\u4e16", "Bearer "}).Draw(t, fmt.Sprint("pre", i)))
		b.WriteString(rapid.SampledFrom(forms).Draw(t, fmt.Sprint("form", i)))
		b.WriteString(rapid.SampledFrom([]string{"", " ", "&x=1", "\""}).Draw(t, fmt.Sprint("post", i)))
	}
	return b.String()
}

func leaks(text string, forms []string) string {
	for _, f := range forms {
		if len(f) >= redact.MinKnown && strings.Contains(text, f) {
			return f
		}
	}
	return ""
}

// No stored key error carries a key: whatever form of the secret (raw,
// escaped, its parts) a health check transport error, an outcome message,
// an unconfirmed proxied verdict or an egress failure holds, the key's
// last_error holds none of them. A health check scrubs its own error even
// when the store has no redactor.
func TestPropStoredErrorsCarryNoSecret(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close() // connections are refused: the transport error quotes the URL
	const slug = "prop-queryauth"
	providers.Set(slug, &providers.Spec{Auth: providers.Auth{Type: "query", Name: "api_key"}, Health: &providers.Health{Method: "GET", Path: "/check"}})
	defer providers.Remove(slug)
	p, st, _, _ := leastUsedPool(t)
	ctx := context.Background()
	red := redact.New(func(ctx context.Context) ([]string, error) {
		blobs, err := st.SecretBlobs(ctx)
		if err != nil {
			return nil, err
		}
		var out []string
		for _, b := range blobs {
			if sec, err := p.Box.Decrypt(b); err == nil {
				out = append(out, providers.SecretVariants(sec)...)
			}
		}
		return out, nil
	})
	rapid.Check(t, func(t *rapid.T) {
		secret := propSecret(t)
		forms := secretForms(secret)
		withRedactor := rapid.Bool().Draw(t, "redactor")
		if withRedactor {
			st.SetRedactor(red)
		} else {
			st.SetRedactor(nil)
		}
		defer st.SetRedactor(nil)
		sv := checkedService(t, p, slug, deadURL, "query", "api_key")
		k := propSecretKey(t, p, sv, secret)
		path := "check"
		if withRedactor {
			path = rapid.SampledFrom([]string{"check", "apply", "proxied", "egress"}).Draw(t, "path")
		}
		msg := embedSecret(t, forms)
		var err error
		switch path {
		case "check":
			err = p.Check(ctx, sv, k)
			if err == nil {
				t.Fatal("a check against a closed port succeeded")
			}
			if f := leaks(err.Error(), forms); f != "" {
				t.Fatalf("check error %q carries %q", err, f)
			}
		case "apply":
			o := rapid.SampledFrom([]providers.Outcome{providers.RateLimited, providers.Busy, providers.Error, providers.Invalid, providers.Banned, providers.QuotaExhausted}).Draw(t, "outcome")
			err = p.Apply(ctx, sv, k, providers.Result{Outcome: o, Message: msg})
		case "proxied":
			o := rapid.SampledFrom([]providers.Outcome{providers.Invalid, providers.Banned, providers.QuotaExhausted}).Draw(t, "outcome")
			err = p.ApplyProxied(ctx, sv, k, 1, false, providers.Result{Outcome: o, Message: msg})
		case "egress":
			err = p.EgressFailed(ctx, k, msg)
		}
		if path != "check" && err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		got := getKey(t, st, k.ID)
		if f := leaks(got.LastError, forms); f != "" {
			t.Fatalf("%s stored last_error %q, which carries %q of secret %q", path, got.LastError, f, secret)
		}
	})
}
