package peer

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sidharthpunathil/acnologia/server/internal/catalog"
	"github.com/sidharthpunathil/acnologia/server/internal/crypto"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
	"pgregory.net/rapid"
)

// TestPropPeerCallsNeverFollowRedirects: whatever redirect an owner (or a
// receiver, for a revoke push) answers with, and whichever client the
// server was given, only the first request goes out: the share token, the
// signed invite and the signed revoke never reach where it points.
func TestPropPeerCallsNeverFollowRedirects(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var sink []string
	sinkSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		sink = append(sink, r.Header.Get("Authorization")+" "+string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer sinkSrv.Close()
	var redirect struct {
		code int
		to   string
	}
	owner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		code, to := redirect.code, redirect.to
		mu.Unlock()
		http.Redirect(w, r, to+r.URL.Path, code)
	}))
	defer owner.Close()
	// The sink on the owner's host, another port: Go keeps Authorization
	// on such a redirect.
	sinkURL := strings.Replace(sinkSrv.URL, "127.0.0.1", "localhost", 1)
	ownerHost := strings.Replace(owner.URL, "127.0.0.1", "localhost", 1)
	const token = "acn_sharetoken_secret"
	inv := Invite{URL: ownerHost, ShareID: "shr_1", Secret: "invite-secret"}
	calls := map[string]func(ctx context.Context, c *http.Client) error{
		"manifest": func(ctx context.Context, c *http.Client) error {
			_, err := FetchManifest(ctx, c, ownerHost, token)
			return err
		},
		"keys": func(ctx context.Context, c *http.Client) error {
			_, err := FetchHandoverKeys(ctx, c, ownerHost, token)
			return err
		},
		"leave": func(ctx context.Context, c *http.Client) error { return Leave(ctx, c, ownerHost, token) },
		"report": func(ctx context.Context, c *http.Client) error {
			return SendReport(ctx, c, ownerHost, token, UsageReport{})
		},
		"logo": func(ctx context.Context, c *http.Client) error {
			_, _, err := FetchProviderLogo(ctx, c, ownerHost, token, "widget")
			return err
		},
		"redeem": func(ctx context.Context, c *http.Client) error {
			_, err := Redeem(ctx, c, inv, RedeemRequest{Invite: inv.Secret, ShareID: inv.ShareID, Signature: "signed"})
			return err
		},
		"preview": func(ctx context.Context, c *http.Client) error { _, err := Preview(ctx, c, inv); return err },
		"revoke": func(ctx context.Context, c *http.Client) error {
			_, err := PushRevoke(ctx, c, ownerHost, RevokeRequest{ShareID: "shr_1", Signature: "signed"})
			return err
		},
	}
	names := []string{"manifest", "keys", "leave", "report", "logo", "redeem", "preview", "revoke"}
	clients := map[string]func() *http.Client{
		"default":  func() *http.Client { return DefaultClient(true) },
		"injected": func() *http.Client { return &http.Client{Timeout: 5 * time.Second} },
	}
	rapid.Check(t, func(t *rapid.T) {
		code := rapid.SampledFrom([]int{301, 302, 303, 307, 308}).Draw(t, "code")
		to := rapid.SampledFrom([]string{sinkURL, sinkSrv.URL, ownerHost + "/elsewhere"}).Draw(t, "to")
		mu.Lock()
		redirect.code, redirect.to = code, to
		sink = nil
		mu.Unlock()
		name := rapid.SampledFrom(names).Draw(t, "call")
		c := clients[rapid.SampledFrom([]string{"default", "injected"}).Draw(t, "client")]()
		err := calls[name](context.Background(), c)
		mu.Lock()
		got := sink
		mu.Unlock()
		if len(got) > 0 {
			t.Fatalf("%s followed a %d redirect: the sink got %q", name, code, got)
		}
		if re := AsRemote(err); re == nil || re.Status != code {
			t.Fatalf("%s: a redirect must be a refusal, got %v", name, err)
		}
	})
}

// propSyncer is a receiver whose owner is never called: Leave goes to a
// stub that counts. One store serves every check of a test; each check
// makes links of its own (propLink).
func propSyncer(t *testing.T) (*Syncer, *int) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	box, _ := crypto.New(bytes.Repeat([]byte{5}, 32))
	cat := &catalog.Catalog{Store: st}
	if err := cat.Boot(context.Background()); err != nil {
		t.Fatal(err)
	}
	leaves := new(int)
	stub := roundTrip(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/leave") {
			*leaves++
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{}`)), Header: http.Header{}, Request: r}, nil
	})
	return &Syncer{Store: st, Box: box, Catalog: cat, Client: func(bool) *http.Client { return &http.Client{Transport: stub} }}, leaves
}

var propShares atomic.Int64

// propLink connects a new share, with a token.
func propLink(t *rapid.T, y *Syncer, mode string) *store.PeerLink {
	enc, _ := y.Box.Encrypt("acn_token_for_the_link")
	link, err := y.Store.CreatePeerLink(context.Background(), &store.PeerLink{PeerID: "acn_srv_owner", PeerName: "Owner", PeerURL: "http://owner.invalid",
		PeerPublicKey: "x", RemoteShareID: fmt.Sprintf("sh%d", propShares.Add(1)), TokenEnc: enc, Status: LinkActive,
		Prefix: fmt.Sprintf("o%d", propShares.Load()), Mode: mode}, 0)
	if err != nil {
		t.Fatal(err)
	}
	return link
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestPropRevokedLinkHoldsNothing: whatever statuses the owner's manifests
// and refusals report, and whatever a person does to the share token's key,
// a link that says revoked or disconnected holds no token and no key, and a
// key a person disabled stays disabled until a person changes it.
func TestPropRevokedLinkHoldsNothing(t *testing.T) {
	t.Parallel()
	y, _ := propSyncer(t)
	rapid.Check(t, func(t *rapid.T) {
		link := propLink(t, y, ModeProxy)
		ctx := context.Background()
		const token = "acn_token_for_the_link"
		services := []ManifestService{{Slug: "widgets", Name: "Widgets", Provider: "widget"}, {Slug: "gadgets", Name: "Gadgets", Provider: "gadget"}}
		personDisabled := map[int64]bool{}
		for range rapid.IntRange(1, 25).Draw(t, "steps") {
			cur, err := y.Store.GetPeerLink(ctx, link.ID)
			if err != nil {
				t.Fatal(err)
			}
			switch rapid.IntRange(0, 3).Draw(t, "action") {
			case 0: // a sync applies a manifest
				st := rapid.SampledFrom([]string{LinkActive, LinkActive, LinkPaused, LinkExpired, LinkRevoked}).Draw(t, "manifest")
				n := rapid.IntRange(0, len(services)).Draw(t, "shared")
				if err := y.apply(ctx, cur, token, &Manifest{Status: st, Services: services[:n]}); err != nil {
					t.Fatal(err)
				}
			case 1: // a proxied call hears a refusal
				y.MarkRemoteState(ctx, link.ID, rapid.SampledFrom([]string{LinkPaused, LinkExpired, LinkRevoked}).Draw(t, "refusal"))
			case 2: // a person sets a share token key's status
				var ids []int64
				for _, sid := range cur.Services {
					ks, _ := y.Store.ListKeys(ctx, sid, true)
					for _, k := range ks {
						ids = append(ids, k.ID)
					}
				}
				if len(ids) == 0 {
					continue
				}
				id := rapid.SampledFrom(ids).Draw(t, "key")
				st := rapid.SampledFrom([]string{store.StatusActive, store.StatusDisabled}).Draw(t, "status")
				if err := y.Store.UpdateKey(ctx, id, store.KeyPatch{Status: &st}); err != nil {
					t.Fatal(err)
				}
				personDisabled[id] = st == store.StatusDisabled
			case 3: // disconnect
				if _, err := y.Disconnect(ctx, link.ID); err != nil {
					t.Fatal(err)
				}
			}
			now, err := y.Store.GetPeerLink(ctx, link.ID)
			if err != nil {
				t.Fatal(err)
			}
			var keys []*store.Key
			for _, sid := range now.Services {
				ks, _ := y.Store.ListKeys(ctx, sid, true)
				keys = append(keys, ks...)
			}
			if now.Status == LinkRevoked || now.Status == LinkDisconnected {
				if len(now.TokenEnc) != 0 || len(keys) != 0 {
					t.Fatalf("link %s still holds its token (%d bytes) and %d keys", now.Status, len(now.TokenEnc), len(keys))
				}
			}
			for _, k := range keys {
				if personDisabled[k.ID] && k.Status != store.StatusDisabled {
					t.Fatalf("key %d a person disabled is %s after a sync", k.ID, k.Status)
				}
			}
		}
	})
}

// installFailWipes adds a trigger that fails every delete of a key, as a
// full disk or a broken database would, while prop_fail_wipes.on is 1. It is
// made once: a trigger made and dropped at every switch would make each
// connection parse the whole schema again.
func installFailWipes(t *testing.T, st *store.Store) {
	for _, q := range []string{
		`CREATE TABLE prop_fail_wipes(on_ INTEGER NOT NULL)`,
		`INSERT INTO prop_fail_wipes(on_) VALUES(0)`,
		`CREATE TRIGGER prop_fail_wipes BEFORE DELETE ON keys WHEN (SELECT on_ FROM prop_fail_wipes)=1
			BEGIN SELECT RAISE(ABORT, 'disk full'); END`,
	} {
		if _, err := st.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

// failWipes switches the failing deletes on or off.
func failWipes(t *rapid.T, st *store.Store, on bool) {
	v := 0
	if on {
		v = 1
	}
	if _, err := st.DB.Exec(`UPDATE prop_fail_wipes SET on_=?`, v); err != nil {
		t.Fatal(err)
	}
}

// TestPropHandedKeysFollowTheirLink: through connects, handovers, failed
// wipes, disconnects, link removals, trash and restore and the passing of
// time, every handed over key belongs to the link that handed it (a live
// row with that id), never sits in the trash, a disconnected link holds
// none, and once deleting works the first tick after a lease ends deletes
// it. A disconnect that cannot delete the keys leaves the link as it was
// and does not tell the owner.
func TestPropHandedKeysFollowTheirLink(t *testing.T) {
	t.Parallel()
	y, leaves := propSyncer(t)
	st := y.Store
	installFailWipes(t, st)
	// share is the remote share id of each link id ever made; a key records
	// the share that handed it over. Both span the checks, which share the
	// store.
	share := map[int64]string{}
	keyShare := map[int64]string{}
	rapid.Check(t, func(t *rapid.T) {
		first := propLink(t, y, ModeHandover)
		if _, seen := share[first.ID]; seen {
			t.Fatalf("link id %d used again", first.ID)
		}
		share[first.ID] = first.RemoteShareID
		ctx := context.Background()
		clock := time.Now().Truncate(time.Second)
		svcOf := map[int64]int64{}
		var trash []string
		failing := false
		seq := 0
		// mine is the links this check made; the others are earlier checks'.
		mine := []int64{first.ID}
		links := func() []int64 {
			out := []int64{}
			for _, id := range mine {
				if _, err := st.GetPeerLink(ctx, id); err == nil {
					out = append(out, id)
				}
			}
			return out
		}
		defer failWipes(t, st, false)
		for range rapid.IntRange(1, 25).Draw(t, "steps") {
			seq++
			ticked := false
			switch rapid.IntRange(0, 7).Draw(t, "action") {
			case 0: // connect another share
				l := propLink(t, y, ModeHandover)
				if _, seen := share[l.ID]; seen {
					t.Fatalf("link id %d used again", l.ID)
				}
				share[l.ID] = l.RemoteShareID
				mine = append(mine, l.ID)
			case 1: // a sync hands a key over
				ids := links()
				if len(ids) == 0 {
					continue
				}
				lid := rapid.SampledFrom(ids).Draw(t, "link")
				l, _ := st.GetPeerLink(ctx, lid)
				if len(l.TokenEnc) == 0 {
					continue
				}
				sid, ok := svcOf[lid]
				if !ok {
					sv, err := st.CreateService(ctx, &store.Service{Slug: fmt.Sprintf("own-%d-%d", lid, propShares.Add(1)), Name: "S", Provider: "serpapi",
						BaseURL: "https://x.example", AuthType: "query", AuthName: "api_key", Strategy: "round_robin", CooldownSec: 1, MaxAttempts: 1})
					if err != nil {
						t.Fatal(err)
					}
					if err := st.SetServicePeer(ctx, sv.ID, lid, "s"); err != nil {
						t.Fatal(err)
					}
					sid, svcOf[lid] = sv.ID, sv.ID
				}
				lease := time.Duration(rapid.IntRange(1, 5).Draw(t, "lease")) * time.Minute
				secret := fmt.Sprintf("handed-%d", propShares.Add(1))
				k, err := st.CreateKey(ctx, store.NewKey{ServiceID: sid, Label: secret, SecretEnc: []byte(secret), SecretFP: secret, Hint: "…",
					Tier: "primary", Hidden: true, Weight: 1, Priority: 100,
					Handover: &store.KeyHandoverRef{LinkID: lid, RemoteKeyID: int64(seq), ValidUntil: clock.Add(lease)}})
				if err != nil {
					t.Fatal(err)
				}
				keyShare[k.ID] = share[lid]
				// A key added here too, so the service has something to trash.
				if rapid.Bool().Draw(t, "local") {
					if _, err := st.CreateKey(ctx, store.NewKey{ServiceID: sid, Label: "local", SecretEnc: []byte("l" + secret), SecretFP: "l" + secret,
						Hint: "…", Tier: "primary", Weight: 1, Priority: 100}); err != nil {
						t.Fatal(err)
					}
				}
			case 2: // deleting starts or stops failing
				failing = !failing
				failWipes(t, st, failing)
			case 3: // disconnect
				ids := links()
				if len(ids) == 0 {
					continue
				}
				lid := rapid.SampledFrom(ids).Draw(t, "link")
				before, _ := st.GetPeerLink(ctx, lid)
				left := *leaves
				if _, err := y.Disconnect(ctx, lid); err != nil {
					after, _ := st.GetPeerLink(ctx, lid)
					if !bytes.Equal(after.TokenEnc, before.TokenEnc) || after.Status != before.Status || *leaves != left {
						t.Fatalf("a failed disconnect changed the link (%s to %s) or told the owner", before.Status, after.Status)
					}
				}
			case 4: // remove a link with no token from the list (the API's rule)
				ids := links()
				if len(ids) == 0 {
					continue
				}
				lid := rapid.SampledFrom(ids).Draw(t, "link")
				if l, _ := st.GetPeerLink(ctx, lid); len(l.TokenEnc) == 0 {
					_ = st.DeletePeerLink(ctx, lid)
				}
			case 5: // trash a service
				var sids []int64
				for _, sid := range svcOf {
					sids = append(sids, sid)
				}
				if len(sids) == 0 {
					continue
				}
				sid := rapid.SampledFrom(sids).Draw(t, "service")
				if it, err := st.TrashServiceByID(ctx, sid, nil); err == nil {
					trash = append(trash, it.ID)
					for lid, s := range svcOf {
						if s == sid {
							delete(svcOf, lid)
						}
					}
				}
			case 6: // restore from the trash
				if len(trash) == 0 {
					continue
				}
				_, _ = st.RestoreTrash(ctx, rapid.SampledFrom(trash).Draw(t, "restore"))
			case 7: // time passes and the tick runs
				clock = clock.Add(time.Duration(rapid.IntRange(0, 6).Draw(t, "minutes")) * time.Minute)
				y.WipeExpired(ctx, clock)
				ticked = !failing
			}
			for _, h := range handedRows(t, st) {
				switch {
				case h.remote == nil:
					t.Fatalf("key %d belongs to link %d, which is gone", h.id, h.link)
				case *h.remote != keyShare[h.id]:
					t.Fatalf("key %d of share %s now belongs to link %d of share %s", h.id, keyShare[h.id], h.link, *h.remote)
				case h.trashed:
					t.Fatalf("handed over key %d sits in the trash", h.id)
				case h.noToken != nil && *h.noToken:
					t.Fatalf("key %d outlived the disconnect of link %d", h.id, h.link)
				case ticked && h.until <= clock.Unix():
					t.Fatalf("key %d outlived its lease and a tick", h.id)
				}
			}
		}
	})
}

type handedRow struct {
	id, link, until int64
	trashed         bool
	remote          *string
	noToken         *bool
}

// handedRows reads every handed over key with its link, closing the rows
// before any check fails: the writer has one connection.
func handedRows(t *rapid.T, st *store.Store) []handedRow {
	rows, err := st.DB.Query(`SELECT k.id, k.peer_link_id, k.deleted_at IS NOT NULL, k.peer_valid_until, l.remote_share_id, l.token_enc IS NULL
		FROM keys k LEFT JOIN peer_links l ON l.id=k.peer_link_id WHERE k.peer_link_id IS NOT NULL`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []handedRow
	for rows.Next() {
		var h handedRow
		if err := rows.Scan(&h.id, &h.link, &h.trashed, &h.until, &h.remote, &h.noToken); err != nil {
			t.Fatal(err)
		}
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}
