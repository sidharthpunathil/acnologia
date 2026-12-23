package acnologia

// Property tests for past fixes, drawn from a seeded generator so a failure
// names the seed that reproduces it. The SDK has no dependencies, so these
// use math/rand rather than a property testing library.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	mrand "math/rand/v2"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

const propRuns = 500

// propCheck runs prop propRuns times, each with its own seeded generator.
func propCheck(t *testing.T, prop func(t *testing.T, r *mrand.Rand)) {
	t.Helper()
	for seed := uint64(1); seed <= propRuns; seed++ {
		r := mrand.New(mrand.NewPCG(seed, 0x5eed))
		ok := t.Run("", func(t *testing.T) { prop(t, r) })
		if !ok {
			t.Fatalf("failed with seed %d", seed)
		}
	}
}

func pick[T any](r *mrand.Rand, xs ...T) T { return xs[r.IntN(len(xs))] }

// propSecret draws a secret of 8 to 40 characters from the characters that
// encode differently in a raw, query escaped and path escaped URL: spaces,
// + / = & ? % and multibyte runes among letters and digits.
func propSecret(r *mrand.Rand) string {
	var b strings.Builder
	for range 8 + r.IntN(33) {
		b.WriteString(pick(r, "a", "Z", "0", "9", "-", "_", ".", "~", " ", "+", "/", "=", "&", "?", "%", ":", "@", "é", "日", "🙂"))
	}
	return b.String()
}

// TestPropReportMessageNeverHoldsSecret: whatever an error says about the
// key (raw, query escaped or path escaped, anywhere, including across the
// 500 byte cut), the report message WithKey sends holds none of those forms,
// is at most 500 bytes and is valid UTF-8; printing a Lease or Client in
// any verb never shows the secret or token.
func TestPropReportMessageNeverHoldsSecret(t *testing.T) {
	propCheck(t, func(t *testing.T, r *mrand.Rand) {
		secret := propSecret(r)
		forms := []string{secret, url.QueryEscape(secret), url.PathEscape(secret)}
		var b strings.Builder
		for range r.IntN(8) {
			switch r.IntN(4) {
			case 0:
				b.WriteString(pick(r, forms...))
			case 1:
				b.WriteString(`Get "https://api.example.com/v1/x?api_key=` + url.QueryEscape(secret) + `": dial tcp: refused; `)
			case 2:
				b.WriteString("https://api.example.com/key/" + url.PathEscape(secret) + "/data ")
			default:
				b.WriteString(strings.Repeat(pick(r, "x", "é", "日本 "), r.IntN(200)))
			}
		}
		// Sometimes put a form of the secret right across byte 500.
		if r.IntN(3) == 0 {
			f := pick(r, forms...)
			pad := 500 - r.IntN(len(f)+1)
			if pad > b.Len() {
				b.WriteString(strings.Repeat("y", pad-b.Len()))
			}
			b.WriteString(f)
		}
		msg := b.String()

		errs := []error{
			errors.New(msg),
			&ErrRateLimited{Message: msg},
			&ErrQuotaExhausted{Message: msg},
			&ErrInvalidKey{Message: msg},
		}
		for _, err := range errs {
			rep, _ := classify(err, secret)
			got := rep.Message
			for _, f := range forms {
				if strings.Contains(got, f) {
					t.Fatalf("secret %q: %T report message %q holds %q", secret, err, got, f)
				}
			}
			if len(got) > maxReportMessage || !utf8.ValidString(got) {
				t.Fatalf("secret %q: report message of %d bytes, valid UTF-8 %v", secret, len(got), utf8.ValidString(got))
			}
		}

		l := Lease{LeaseID: "l1", KeyID: 7, Service: "svc", Secret: secret, Auth: Auth{Type: "query", Name: "api_key"}, BaseURL: "https://api.example.com"}
		c := New("http://acn.example", secret)
		for _, v := range []any{l, &l, *c, c} {
			for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
				if s := fmt.Sprintf(verb, v); strings.Contains(s, secret) {
					t.Fatalf("%s of %T shows the secret: %s", verb, v, s)
				}
			}
		}
	})
}

// propCertsPEM makes n self-signed certificates and their PEM.
func propCertsPEM(t *testing.T, n int) (ders [][]byte, pems []string) {
	t.Helper()
	for i := range n {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tpl := &x509.Certificate{SerialNumber: big.NewInt(int64(i + 1)), Subject: pkix.Name{CommonName: fmt.Sprintf("root %d", i)},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
		der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, pub, priv)
		if err != nil {
			t.Fatal(err)
		}
		ders = append(ders, der)
		pems = append(pems, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})))
	}
	return ders, pems
}

// TestPropForwardProxyEnvKeepsSystemRoots: ForwardProxyEnv points
// SSL_CERT_FILE and REQUESTS_CA_BUNDLE at the bundle (never the CA alone,
// unless the caller names the same file for both), NODE_EXTRA_CA_CERTS at
// the CA, and keeps localhost off the proxy; the bundle holds every system
// root, however the roots file ends, followed by the CA.
func TestPropForwardProxyEnvKeepsSystemRoots(t *testing.T) {
	c, _ := setupV02(t)
	ders, pems := propCertsPEM(t, 6)
	propCheck(t, func(t *testing.T, r *mrand.Rand) {
		caPath := pick(r, "", "ca.pem", "/etc/acn/ca.pem")
		var bundleArgs []string
		switch r.IntN(4) {
		case 1:
			bundleArgs = []string{""}
		case 2:
			bundleArgs = []string{pick(r, "bundle.pem", "/tmp/b.pem")}
		case 3:
			bundleArgs = []string{caPath}
		}
		env, err := c.ForwardProxyEnv(context.Background(), caPath, bundleArgs...)
		if err != nil {
			t.Fatal(err)
		}
		wantCA, wantBundle := caPath, DefaultCABundlePath
		if wantCA == "" {
			wantCA = DefaultCAPath
		}
		if len(bundleArgs) > 0 && bundleArgs[0] != "" {
			wantBundle = bundleArgs[0]
		}
		if env["NODE_EXTRA_CA_CERTS"] != wantCA || env["SSL_CERT_FILE"] != wantBundle || env["REQUESTS_CA_BUNDLE"] != wantBundle {
			t.Fatalf("ca %q, bundle %q: env %v", caPath, bundleArgs, env)
		}
		if env["SSL_CERT_FILE"] == env["NODE_EXTRA_CA_CERTS"] && (len(bundleArgs) == 0 || bundleArgs[0] != caPath) {
			t.Fatalf("ca %q, bundle %q: SSL_CERT_FILE is the CA alone", caPath, bundleArgs)
		}
		for _, k := range []string{"NO_PROXY", "no_proxy"} {
			for _, h := range []string{"localhost", "127.0.0.1", "::1"} {
				if !strings.Contains(","+env[k]+",", ","+h+",") {
					t.Fatalf("%s=%q leaves %s on the proxy", k, env[k], h)
				}
			}
		}

		// The bundle: roots (any number, any trailing text) then the CA.
		ca := r.IntN(len(ders))
		var roots strings.Builder
		var want [][]byte
		for i := range ders {
			if i != ca && r.IntN(2) == 0 {
				roots.WriteString(pick(r, "", "# root\n", "\n"))
				roots.WriteString(pems[i])
				want = append(want, ders[i])
			}
		}
		text := roots.String()
		if len(want) > 0 {
			text = strings.TrimRight(text, "\n") + pick(r, "", "\n", "\n\n\n", "\r\n", "\n# end")
		}
		var got [][]byte
		rest := []byte(caBundle(text, strings.TrimRight(pems[ca], pick(r, "", "\n"))))
		for {
			var blk *pem.Block
			if blk, rest = pem.Decode(rest); blk == nil {
				break
			}
			got = append(got, blk.Bytes)
		}
		if !reflect.DeepEqual(got, append(want, ders[ca])) {
			t.Fatalf("bundle of %d roots holds %d certificates, want %d", len(want), len(got), len(want)+1)
		}
	})
}
