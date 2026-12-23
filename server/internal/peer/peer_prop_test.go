package peer

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/catalog"
	"github.com/sidharthpunathil/acnologia/server/internal/crypto"
	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// fewChecks lowers rapid's check count for a property that works through
// the store, unless -rapid.checks was given.
func fewChecks(t *testing.T, n int) {
	f := flag.Lookup("rapid.checks")
	if f == nil || f.Value.String() != f.DefValue {
		return
	}
	_ = f.Value.Set(strconv.Itoa(n))
	t.Cleanup(func() { _ = f.Value.Set(f.DefValue) })
}

// field draws a redeem field with no newline: the canonical messages join
// fields with newlines, so only such fields have one reading.
var field = rapid.OneOf(rapid.SampledFrom([]string{"", "acn_srv_a", "acn_srv_b", "shr_1", "nonce-0123456789abcdef", "BOXKEY="}),
	rapid.StringMatching(`[ -~]{0,24}`))

// TestPropRedeemSignatureBindsEveryField: a v3 redeem signature verifies
// for exactly the owner, share, invite hash, nonce, receiver and box key it
// was made for and the key that made it: changing any one field, even by
// one byte, or the key fails, and a v1 or v2 signature never passes as v3
// (nor v3 as either).
func TestPropRedeemSignatureBindsEveryField(t *testing.T) {
	type keyPair struct {
		pub  ed25519.PublicKey
		priv ed25519.PrivateKey
	}
	var pairs []keyPair
	for range 3 {
		pub, priv, _ := ed25519.GenerateKey(rand.Reader)
		pairs = append(pairs, keyPair{pub, priv})
	}
	rapid.Check(t, func(t *rapid.T) {
		signer := rapid.IntRange(0, len(pairs)-1).Draw(t, "signer")
		var f [6]string
		for i := range f {
			f[i] = field.Draw(t, fmt.Sprintf("field%d", i))
		}
		sig := SignRedeemV3(pairs[signer].priv, f[0], f[1], f[2], f[3], f[4], f[5])
		g := f
		if rapid.Bool().Draw(t, "change") {
			i := rapid.IntRange(0, 5).Draw(t, "which")
			switch rapid.IntRange(0, 2).Draw(t, "how") {
			case 0:
				g[i] += rapid.SampledFrom([]string{"x", " ", "0"}).Draw(t, "append")
			case 1:
				if g[i] != "" {
					b := []byte(g[i])
					b[rapid.IntRange(0, len(b)-1).Draw(t, "at")] ^= 1
					g[i] = string(b)
				} else {
					g[i] = "a"
				}
			case 2:
				g[i] = field.Draw(t, "other")
			}
		}
		verifier := rapid.IntRange(0, len(pairs)-1).Draw(t, "verifier")
		got := VerifyRedeemV3(pairs[verifier].pub, sig, g[0], g[1], g[2], g[3], g[4], g[5])
		if want := g == f && verifier == signer; got != want {
			t.Fatalf("signed %q by %d, verified %q by %d: %v, want %v", f, signer, g, verifier, got, want)
		}
		// Versions never pass for one another.
		v1 := SignRedeem(pairs[signer].priv, f[1], f[2], f[3], f[4])
		v2 := SignRedeemBox(pairs[signer].priv, f[1], f[2], f[3], f[4], f[5])
		if VerifyRedeemV3(pairs[signer].pub, v1, f[0], f[1], f[2], f[3], f[4], f[5]) ||
			VerifyRedeemV3(pairs[signer].pub, v2, f[0], f[1], f[2], f[3], f[4], f[5]) ||
			VerifyRedeem(pairs[signer].pub, sig, f[1], f[2], f[3], f[4]) ||
			VerifyRedeemBox(pairs[signer].pub, sig, f[1], f[2], f[3], f[4], f[5]) {
			t.Fatal("a signature passed for another message version")
		}
	})
}

// secretGen draws handed over secrets near the edges of what a key looks
// like: short, spaced, control and high bytes, JSON with short parts, and
// login:password with a short password.
var secretGen = rapid.OneOf(
	rapid.StringMatching(`[!-~]{12,40}`),
	rapid.StringMatching(`[!-~]{15,16}`),
	rapid.StringMatching(`[ -~\t\x7f]{10,30}`),
	rapid.StringMatching(`[a-z]{4,10} [a-z]{4,10} [a-z]{4,10}`),
	rapid.Custom(func(t *rapid.T) string {
		return rapid.StringMatching(`[!-~]{14,20}`).Draw(t, "base") + rapid.SampledFrom([]string{"é", "\u200b", "\x00", "\xff", "名"}).Draw(t, "odd")
	}),
	rapid.Custom(func(t *rapid.T) string {
		return rapid.StringMatching(`[a-z0-9-]{3,12}`).Draw(t, "login") + ":" + rapid.StringMatching(`[!-9;-~]{4,24}`).Draw(t, "password")
	}),
	rapid.Custom(func(t *rapid.T) string {
		b, _ := json.Marshal(map[string]string{"login": rapid.StringMatching(`[a-z@.]{8,20}`).Draw(t, "jl"), "password": rapid.StringMatching(`[!-~]{4,24}`).Draw(t, "jp")})
		return string(b)
	}),
)

func printable(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] <= ' ' || s[i] > '~' {
			return false
		}
	}
	return true
}

// TestPropHandedSecretShape: a handed over secret is taken only when it
// and every part the redactor would mask (JSON values, the password of
// login:password) is at least 16 bytes of printable ASCII without space.
func TestPropHandedSecretShape(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		s := secretGen.Draw(t, "secret")
		err := checkHandedSecret(s)
		if err == nil && (len(s) < MinHandedSecret || !printable(s)) {
			t.Fatalf("took %q", s)
		}
		whole := len(s) >= MinHandedSecret && printable(s)
		if whole && !strings.Contains(s, ":") && !strings.HasPrefix(s, "{") && err != nil {
			t.Fatalf("refused a plain key %q: %v", s, err)
		}
		if whole && !strings.HasPrefix(s, "{") {
			if _, pw, ok := strings.Cut(s, ":"); ok {
				if wantOK := len(pw) < 8 || len(pw) >= MinHandedSecret; (err == nil) != wantOK {
					t.Fatalf("login:password %q (password %d bytes): err %v", s, len(pw), err)
				}
			}
		}
		for _, v := range providers.SecretVariants(s) {
			if err == nil && (len(v) < MinHandedSecret || !printable(v)) {
				t.Fatalf("took %q with the masked part %q", s, v)
			}
		}
	})
}

// handoverLink makes a trusted handover link with a share id of its own.
func handoverLink(t *rapid.T, y *Syncer) *store.PeerLink {
	enc, _ := y.Box.Encrypt("acn_token_for_the_link")
	l, err := y.Store.CreatePeerLink(context.Background(), &store.PeerLink{PeerID: "acn_srv_owner", PeerName: "Owner", PeerURL: "http://owner.invalid",
		PeerPublicKey: "x", RemoteShareID: fmt.Sprintf("hsh%d", propShares.Add(1)), TokenEnc: enc, Status: LinkActive,
		Prefix: fmt.Sprintf("h%d", propShares.Load()), Mode: ModeHandover, Trusted: true}, 0)
	if err != nil {
		t.Fatal(err)
	}
	l, err = y.Store.GetPeerLink(context.Background(), l.ID)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// TestPropHandoverStoresOnlyKeyShapedSecrets: of the keys an owner hands
// over, the receiver stores exactly those that open with its own box key
// for this share, key id and server and pass checkHandedSecret; anything
// sealed for another binding, tampered or shaped like a phrase is left out.
func TestPropHandoverStoresOnlyKeyShapedSecrets(t *testing.T) {
	fewChecks(t, 40)
	y, _ := propSyncer(t)
	ctx := context.Background()
	priv, err := BoxKeys(ctx, y.Store, y.Box)
	if err != nil {
		t.Fatal(err)
	}
	self, err := y.selfID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	other, _ := ecdh.X25519().GenerateKey(rand.Reader)
	rapid.Check(t, func(t *rapid.T) {
		link := handoverLink(t, y)
		defer func() { _, _ = y.wipeLink(ctx, link, "test") }()
		hk := HandoverKeys{ShareID: link.RemoteShareID, LeaseSec: 600,
			Services: []HandoverService{{Slug: "search", Name: "Search", Provider: "serpapi", BaseURL: "https://api.example.com", AuthType: "query", AuthName: "api_key"}}}
		want := map[string]bool{}
		for i := range rapid.IntRange(1, 5).Draw(t, "keys") {
			id := int64(i + 1)
			secret := secretGen.Draw(t, "secret")
			share, kid, recv, to := link.RemoteShareID, id, self, BoxPublicKey(priv)
			switch rapid.IntRange(0, 6).Draw(t, "binding") {
			case 0:
				share += "x"
			case 1:
				kid++
			case 2:
				recv = "acn_srv_someone_else"
			case 3:
				to = BoxPublicKey(other)
			}
			sealed, err := Seal(to, share, kid, recv, secret)
			if err != nil {
				t.Fatal(err)
			}
			opens := share == link.RemoteShareID && kid == id && recv == self && to == BoxPublicKey(priv)
			if rapid.IntRange(0, 6).Draw(t, "tamper") == 0 {
				raw, _ := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(sealed, SealPrefix))
				raw[rapid.IntRange(0, len(raw)-1).Draw(t, "byte")] ^= 0x40
				sealed, opens = SealPrefix+base64.RawURLEncoding.EncodeToString(raw), false
			}
			hk.Keys = append(hk.Keys, HandoverKey{ID: id, Service: "search", Label: "k", Tier: "primary", Sealed: sealed, ValidUntil: time.Now().Add(time.Hour)})
			if opens && checkHandedSecret(secret) == nil {
				want[secret] = true
			}
		}
		y.mu.Lock()
		_, _ = y.applyHandover(ctx, link, LinkActive, &handoverFetch{keys: hk})
		y.mu.Unlock()
		held, err := y.Store.HandoverKeys(ctx, link.ID)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, k := range held {
			s, err := y.Box.Decrypt(k.SecretEnc)
			if err != nil {
				t.Fatal(err)
			}
			if checkHandedSecret(s) != nil {
				t.Fatalf("stored %q, which checkHandedSecret refuses", s)
			}
			got[s] = true
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("stored %q, want %q", keysOf(got), keysOf(want))
		}
	})
}

func keysOf(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestPropSealOpensOnlyForItsBinding: a sealed secret opens to itself only
// with the receiver's private key and the very share, key id and receiver
// it was sealed for; any other binding, another key or a changed byte of
// the ciphertext fails with ErrSealed.
func TestPropSealOpensOnlyForItsBinding(t *testing.T) {
	keys := make([]*ecdh.PrivateKey, 2)
	for i := range keys {
		keys[i], _ = ecdh.X25519().GenerateKey(rand.Reader)
	}
	rapid.Check(t, func(t *rapid.T) {
		share, recv := field.Draw(t, "share"), field.Draw(t, "receiver")
		kid := rapid.Int64Range(-2, 1<<40).Draw(t, "keyID")
		secret := rapid.String().Draw(t, "secret")
		sealed, err := Seal(BoxPublicKey(keys[0]), share, kid, recv, secret)
		if err != nil {
			t.Fatal(err)
		}
		s2, k2, r2, with, tampered := share, kid, recv, 0, false
		switch rapid.IntRange(0, 5).Draw(t, "change") {
		case 1:
			s2 = field.Draw(t, "share2")
		case 2:
			k2 = rapid.Int64Range(-2, 1<<40).Draw(t, "keyID2")
		case 3:
			r2 = field.Draw(t, "receiver2")
		case 4:
			with = 1
		case 5:
			raw, _ := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(sealed, SealPrefix))
			i := rapid.IntRange(0, len(raw)-1).Draw(t, "byte")
			raw[i] ^= byte(rapid.IntRange(1, 255).Draw(t, "flip"))
			sealed, tampered = SealPrefix+base64.RawURLEncoding.EncodeToString(raw), true
		}
		got, err := Open(keys[with], sealed, s2, k2, r2)
		same := s2 == share && k2 == kid && r2 == recv && with == 0 && !tampered
		switch {
		case same && (err != nil || got != secret):
			t.Fatalf("opened to %q (%v), want %q", got, err, secret)
		case !same && err == nil:
			t.Fatalf("opened with share %q/%q key %d/%d receiver %q/%q private key %d tampered %v", share, s2, kid, k2, recv, r2, with, tampered)
		case !same && !errors.Is(err, ErrSealed):
			t.Fatalf("error %v, want ErrSealed", err)
		}
	})
}

// TestPropCleanNameSafe: a server name another server sends comes out as
// valid UTF-8 of at most 100 bytes on one line, with no control or
// invisible format characters and no space at either end.
func TestPropCleanNameSafe(t *testing.T) {
	odd := rapid.SampledFrom([]string{"\u202e", "\u200b", "\u2028", "\u2029", "\n", "\r", "\t", "\x00", "\x7f", "\ufeff", "\u0085", "\xff", " ", "名", "😀", "<!channel>", "[x](https://evil.io)"})
	rapid.Check(t, func(t *rapid.T) {
		var b strings.Builder
		for range rapid.IntRange(0, 40).Draw(t, "parts") {
			if rapid.Bool().Draw(t, "odd") {
				b.WriteString(odd.Draw(t, "piece"))
			} else {
				b.WriteString(rapid.StringN(0, 12, -1).Draw(t, "text"))
			}
		}
		in := b.String()
		got := CleanName(in)
		if !utf8.ValidString(got) || len(got) > 100 || got != strings.TrimSpace(got) {
			t.Fatalf("CleanName(%q) = %q", in, got)
		}
		for _, r := range got {
			if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
				t.Fatalf("CleanName(%q) keeps %U", in, r)
			}
		}
		if CleanName(got) != got {
			t.Fatalf("CleanName is not stable on %q", got)
		}
	})
}

// TestPropServerKeysCreatedOnce: however many first uses race, and
// whatever reads fail in between, the identity key and the box key are
// each made once: every caller that gets a key gets the stored one, a
// failed read returns an error, and the stored keys never change after
// they first exist.
func TestPropServerKeysCreatedOnce(t *testing.T) {
	fewChecks(t, 15)
	box, _ := crypto.New(bytes.Repeat([]byte{7}, 32))
	rapid.Check(t, func(t *rapid.T) {
		dir, err := os.MkdirTemp("", "propkeys")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(dir)
		st, err := store.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		ctx := context.Background()
		stored := map[string]string{}
		check := func() {
			for _, k := range []string{metaKey, metaBoxKey} {
				v, found, err := st.LookupMeta(ctx, k)
				if err != nil {
					t.Fatal(err)
				}
				if was, ok := stored[k]; ok && (!found || v != was) {
					t.Fatalf("%s changed after it was made", k)
				}
				if found {
					stored[k] = v
				}
			}
		}
		get := func(c context.Context, which int) (string, error) {
			if which == 0 {
				k, err := Keys(c, st, box)
				if err != nil {
					return "", err
				}
				return ServerID(k.Public().(ed25519.PublicKey)), nil
			}
			k, err := BoxKeys(c, st, box)
			if err != nil {
				return "", err
			}
			return BoxPublicKey(k), nil
		}
		for range rapid.IntRange(1, 6).Draw(t, "steps") {
			which := rapid.IntRange(0, 1).Draw(t, "which")
			switch rapid.IntRange(0, 2).Draw(t, "op") {
			case 0: // callers race
				n := rapid.IntRange(1, 16).Draw(t, "callers")
				got := make([]string, n)
				errs := make([]error, n)
				var wg sync.WaitGroup
				start := make(chan struct{})
				for i := range n {
					wg.Go(func() { <-start; got[i], errs[i] = get(ctx, which) })
				}
				close(start)
				wg.Wait()
				want, err := get(ctx, which)
				if err != nil {
					t.Fatal(err)
				}
				for i := range n {
					if errs[i] == nil && got[i] != want {
						t.Fatalf("caller %d got key %s, stored is %s", i, got[i], want)
					}
				}
			case 1: // a read that fails
				c, cancel := context.WithCancel(ctx)
				cancel()
				if _, err := get(c, which); err == nil {
					t.Fatal("a failed read returned a key")
				}
			case 2: // the meta table is unreadable for a moment
				if _, err := st.DB.Exec(`ALTER TABLE meta RENAME TO meta_away`); err != nil {
					t.Fatal(err)
				}
				_, err := get(ctx, which)
				if _, rerr := st.DB.Exec(`ALTER TABLE meta_away RENAME TO meta`); rerr != nil {
					t.Fatal(rerr)
				}
				if err == nil {
					t.Fatal("a failed read returned a key")
				}
			}
			check()
		}
	})
}

// revokeEnv is a receiver with one handover link per check, pinned to an
// owner key.
type revokeEnv struct {
	y          *Syncer
	self       string
	owner      ed25519.PrivateKey
	ownerPub   ed25519.PublicKey
	other      ed25519.PrivateKey
	manifest   []byte
	manifestMu sync.Mutex
}

func newRevokeEnv(t *testing.T) *revokeEnv {
	e := &revokeEnv{}
	y, _ := propSyncer(t)
	e.y = y
	// The owner answers manifests with whatever the test set.
	y.Client = func(bool) *http.Client {
		return &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			e.manifestMu.Lock()
			body := e.manifest
			e.manifestMu.Unlock()
			if body == nil {
				body = []byte(`{}`)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body)), Header: http.Header{"Content-Type": {"application/json"}}, Request: r}, nil
		})}
	}
	self, err := y.selfID(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	e.self = self
	e.ownerPub, e.owner, _ = ed25519.GenerateKey(rand.Reader)
	_, e.other, _ = ed25519.GenerateKey(rand.Reader)
	return e
}

func (e *revokeEnv) link(t *rapid.T) *store.PeerLink {
	enc, _ := e.y.Box.Encrypt("acn_token_for_the_link")
	l, err := e.y.Store.CreatePeerLink(context.Background(), &store.PeerLink{PeerID: ServerID(e.ownerPub), PeerName: "Owner", PeerURL: "http://owner.invalid",
		PeerPublicKey: base64.StdEncoding.EncodeToString(e.ownerPub), RemoteShareID: fmt.Sprintf("rsh%d", propShares.Add(1)), TokenEnc: enc,
		Status: LinkActive, Prefix: fmt.Sprintf("r%d", propShares.Load()), Mode: ModeHandover, Trusted: true}, 0)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func signRevoke(priv ed25519.PrivateKey, ownerID, share, receiver string, ts int64, nonce string) RevokeRequest {
	return RevokeRequest{ShareID: share, OwnerID: ownerID, ReceiverID: receiver, TS: ts, Nonce: nonce,
		Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(priv, RevokeMessage(share, receiver, ts, nonce)))}
}

func (e *revokeEnv) nonces(t *rapid.T) int {
	var n int
	if err := e.y.Store.DB.QueryRow(`SELECT COUNT(*) FROM peer_nonces WHERE scope=?`, "revoke:"+ServerID(e.ownerPub)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestPropRevokePushAcceptedOnce: over pushes signed by the pinned owner or
// someone else, with timestamps up to 20 minutes off, nonces of every
// length, other receivers and replays as the clock moves on, a push is
// accepted only when the receiver, the pinned signature, a skew within 5
// minutes and a fresh nonce of 16 to 128 bytes all check out, each nonce
// is accepted at most once, and only accepted pushes leave a nonce behind.
func TestPropRevokePushAcceptedOnce(t *testing.T) {
	fewChecks(t, 50)
	e := newRevokeEnv(t)
	ctx := context.Background()
	rapid.Check(t, func(t *rapid.T) {
		link := e.link(t)
		clock := time.Now()
		before := e.nonces(t)
		accepted := map[string]bool{}
		var sent []RevokeRequest
		for range rapid.IntRange(1, 10).Draw(t, "pushes") {
			clock = clock.Add(time.Duration(rapid.IntRange(0, 600).Draw(t, "elapsed")) * time.Second)
			var req RevokeRequest
			signer := 0
			if len(sent) > 0 && rapid.IntRange(0, 3).Draw(t, "replay") == 0 {
				req = rapid.SampledFrom(sent).Draw(t, "again")
			} else {
				skew := time.Duration(rapid.IntRange(-1200, 1200).Draw(t, "skew")) * time.Second
				n := rapid.SampledFrom([]int{8, 15, 16, 24, 128, 129}).Draw(t, "nonceLen")
				nonce := rapid.StringMatching(fmt.Sprintf(`[A-Za-z0-9_-]{%d}`, n)).Draw(t, "nonce")
				if len(accepted) > 0 && rapid.IntRange(0, 4).Draw(t, "reuseNonce") == 0 {
					nonce = rapid.SampledFrom(keysOf(accepted)).Draw(t, "used")
				}
				recv := e.self
				if rapid.IntRange(0, 6).Draw(t, "otherReceiver") == 0 {
					recv = "acn_srv_someone_else"
				}
				signer = rapid.IntRange(0, 3).Draw(t, "signer")
				priv := e.owner
				if signer == 0 {
					priv = e.other
				}
				req = signRevoke(priv, ServerID(e.ownerPub), link.RemoteShareID, recv, clock.Add(skew).Unix(), nonce)
				sent = append(sent, req)
			}
			_, err := e.y.HandleRevoke(ctx, req, clock)
			signed := VerifyRevoke(e.ownerPub, req)
			skew := clock.Sub(time.Unix(req.TS, 0))
			want := req.ReceiverID == e.self && signed && skew <= RevokeSkew && skew >= -RevokeSkew &&
				len(req.Nonce) >= 16 && len(req.Nonce) <= 128 && !accepted[req.Nonce]
			if (err == nil) != want {
				t.Fatalf("push (signed %v, skew %v, nonce %d bytes, receiver ok %v, used %v): err %v, want accepted=%v",
					signed, skew, len(req.Nonce), req.ReceiverID == e.self, accepted[req.Nonce], err, want)
			}
			if err == nil {
				accepted[req.Nonce] = true
			} else if req.ReceiverID == e.self && !signed && !errors.Is(err, ErrRevokeSignature) {
				t.Fatalf("a push signed by another key failed with %v", err)
			}
			if got := e.nonces(t) - before; got != len(accepted) {
				t.Fatalf("%d nonces stored for %d accepted pushes", got, len(accepted))
			}
		}
	})
}

// TestPropOwnerIdentityPinned: whatever manifests the owner answers syncs
// with, whatever states its refusals report and whatever is saved on the
// link, the owner's id and public key stay what the link was made with,
// and a revoke signed by any other key is refused.
func TestPropOwnerIdentityPinned(t *testing.T) {
	fewChecks(t, 40)
	e := newRevokeEnv(t)
	ctx := context.Background()
	rapid.Check(t, func(t *rapid.T) {
		link := e.link(t)
		pinnedID, pinnedKey := link.PeerID, link.PeerPublicKey
		for range rapid.IntRange(1, 10).Draw(t, "steps") {
			switch rapid.IntRange(0, 3).Draw(t, "op") {
			case 0: // a sync with whatever the owner answers
				otherPub, _, _ := ed25519.GenerateKey(rand.Reader)
				m := map[string]any{"name": rapid.SampledFrom([]string{"Owner", "Evil\u202eOwner", ""}).Draw(t, "name"),
					"status": rapid.SampledFrom([]string{LinkActive, LinkPaused, LinkExpired, "weird"}).Draw(t, "status"),
					"mode":   ModeHandover, "owner": map[string]any{"id": ServerID(otherPub), "public_key": base64.StdEncoding.EncodeToString(otherPub)},
					"peer_id": ServerID(otherPub), "public_key": base64.StdEncoding.EncodeToString(otherPub)}
				raw, _ := json.Marshal(m)
				e.manifestMu.Lock()
				e.manifest = raw
				e.manifestMu.Unlock()
				_, _ = e.y.Sync(ctx, link.ID)
			case 1:
				e.y.MarkRemoteState(ctx, link.ID, rapid.SampledFrom([]string{LinkPaused, LinkExpired, LinkActive}).Draw(t, "state"))
			case 2: // a save carrying other identity fields
				cur, err := e.y.Store.GetPeerLink(ctx, link.ID)
				if err != nil {
					t.Fatal(err)
				}
				cur.PeerID, cur.PeerPublicKey, cur.PeerName = "acn_srv_forged", base64.StdEncoding.EncodeToString(make([]byte, 32)), "Forged"
				_ = e.y.Store.SavePeerLinkState(ctx, cur)
			case 3: // a revoke signed by another key
				nb := make([]byte, 16)
				_, _ = rand.Read(nb)
				req := signRevoke(e.other, pinnedID, link.RemoteShareID, e.self, time.Now().Unix(), base64.RawURLEncoding.EncodeToString(nb))
				if _, err := e.y.HandleRevoke(ctx, req, time.Now()); !errors.Is(err, ErrRevokeSignature) {
					t.Fatalf("a revoke signed by another key: %v", err)
				}
			}
			cur, err := e.y.Store.GetPeerLink(ctx, link.ID)
			if err != nil {
				t.Fatal(err)
			}
			if cur.PeerID != pinnedID || cur.PeerPublicKey != pinnedKey {
				t.Fatalf("the owner's identity moved from %s to %s", pinnedID, cur.PeerID)
			}
		}
	})
}

// secretFields names what a wire type field must never be called: the
// manifest, preview and their parts carry no key data.
var secretFields = []string{"secret", "token", "password", "sealed", "key"}

func checkNoSecretFields(t *testing.T, typ reflect.Type, path string, seen map[reflect.Type]bool) {
	for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice {
		typ = typ.Elem()
	}
	if typ.Kind() != reflect.Struct || seen[typ] {
		return
	}
	seen[typ] = true
	for i := range typ.NumField() {
		f := typ.Field(i)
		name := strings.ToLower(f.Name + " " + f.Tag.Get("json"))
		for _, bad := range secretFields {
			if strings.Contains(name, bad) {
				t.Errorf("%s.%s may carry key data", path, f.Name)
			}
		}
		checkNoSecretFields(t, f.Type, path+"."+f.Name, seen)
	}
}

// TestPropManifestReceiverBounds: whatever manifest an owner sends (huge
// lists, invalid slugs, the peer placeholder provider, repeats, any
// status), one sync creates at most 200 services, each with a valid slug
// under the link's prefix and never for the placeholder provider, and a
// local service the latest active manifest leaves out keeps no active key.
// The manifest and preview types have no field for key data.
func TestPropManifestReceiverBounds(t *testing.T) {
	seen := map[reflect.Type]bool{}
	for _, v := range []any{Manifest{}, PreviewResponse{}} {
		checkNoSecretFields(t, reflect.TypeOf(v), reflect.TypeOf(v).Name(), seen)
	}
	fewChecks(t, 25)
	y, _ := propSyncer(t)
	ctx := context.Background()
	slugGen := rapid.OneOf(rapid.SampledFrom([]string{"search", "web", "Bad Slug", "../x", "", "-x", "a_b", strings.Repeat("s", 60)}), rapid.StringMatching(`[a-z][a-z0-9-]{0,10}`))
	provGen := rapid.SampledFrom([]string{"serpapi", "tavily", providers.PeerSlug, "no-such-provider", ""})
	rapid.Check(t, func(t *rapid.T) {
		link := propLink(t, y, ModeProxy)
		for range rapid.IntRange(1, 4).Draw(t, "syncs") {
			cur, err := y.Store.GetPeerLink(ctx, link.ID)
			if err != nil {
				t.Fatal(err)
			}
			if cur.Status == LinkRevoked || len(cur.TokenEnc) == 0 {
				return
			}
			n := rapid.SampledFrom([]int{0, 1, 2, 3, 5, 205}).Draw(t, "services")
			var ms []ManifestService
			for i := range n {
				s := ManifestService{Slug: slugGen.Draw(t, "slug"), Name: "S", Provider: provGen.Draw(t, "provider")}
				if n > 10 {
					s.Slug, s.Provider = fmt.Sprintf("bulk-%d", i), "serpapi"
				}
				ms = append(ms, s)
			}
			status := rapid.SampledFrom([]string{LinkActive, LinkActive, LinkPaused, LinkExpired, ""}).Draw(t, "status")
			before := len(cur.Services)
			if err := y.apply(ctx, cur, "acn_token_for_the_link", &Manifest{Status: status, Services: ms}); err != nil {
				t.Fatal(err)
			}
			after, err := y.Store.GetPeerLink(ctx, link.ID)
			if err != nil {
				t.Fatal(err)
			}
			if made := len(after.Services) - before; made > maxManifestEntries {
				t.Fatalf("one sync made %d services", made)
			}
			present := map[string]bool{}
			if manifestStatus(&Manifest{Status: status}) == LinkActive {
				for i, s := range ms {
					if i < maxManifestEntries {
						present[s.Slug] = true
					}
				}
			}
			for slug, id := range after.Services {
				sv, err := y.Store.GetService(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				if !catalog.ValidSlug(sv.Slug) || !strings.HasPrefix(sv.Slug, after.Prefix+"-") || !catalog.ValidSlug(slug) {
					t.Fatalf("made service %q for %q", sv.Slug, slug)
				}
				if sv.PeerProvider == providers.PeerSlug {
					t.Fatalf("made service %s for the placeholder provider", sv.Slug)
				}
				if present[slug] {
					continue
				}
				ks, _ := y.Store.ListKeys(ctx, id, true)
				for _, k := range ks {
					if k.Status == store.StatusActive {
						t.Fatalf("service %s is out of the manifest but key %d is active", sv.Slug, k.ID)
					}
				}
			}
		}
	})
}
