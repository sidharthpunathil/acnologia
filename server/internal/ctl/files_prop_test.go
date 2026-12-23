package ctl

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// TestPropKeysAddIgnoresBOM: a keys file of labelled and bare secrets with
// blank and comment lines, LF or CRLF, sends the same keys whether or not it
// starts with a byte order mark, and the keys it sends are the entries
// written, with no U+FEFF anywhere.
func TestPropKeysAddIgnoresBOM(t *testing.T) {
	f := &fake{}
	srv := httptest.NewServer(f)
	defer srv.Close()
	t.Setenv("ACNOLOGIA_CTL_CONFIG", filepath.Join(t.TempDir(), "ctl.json"))
	t.Setenv("ACNOLOGIA_URL", srv.URL)
	t.Setenv("ACNOLOGIA_TOKEN", "acnadm_good")
	dir := t.TempDir()
	secret := rapid.StringMatching(`[A-Za-z0-9_\-]{1,24}`)
	label := rapid.StringMatching(`[A-Za-z][A-Za-z0-9 _\-]{0,10}[A-Za-z0-9]`)
	n := 0
	rapid.Check(t, func(t *rapid.T) {
		type entry struct{ label, secret string }
		entries := rapid.SliceOfN(rapid.Custom(func(t *rapid.T) entry {
			e := entry{secret: secret.Draw(t, "secret")}
			if rapid.Bool().Draw(t, "labelled") {
				e.label = label.Draw(t, "label")
			}
			return e
		}), 1, 6).Draw(t, "entries")
		crlf := rapid.Bool().Draw(t, "crlf")
		var lines []string
		filler := func() {
			for range rapid.IntRange(0, 2).Draw(t, "filler") {
				lines = append(lines, rapid.SampledFrom([]string{"", "   ", "# a comment", "#k-not-a-key", "\t"}).Draw(t, "line"))
			}
		}
		filler()
		var want []map[string]any
		for _, e := range entries {
			if e.label == "" {
				lines = append(lines, e.secret)
				want = append(want, map[string]any{"secret": e.secret})
			} else {
				lines = append(lines, e.label+rapid.SampledFrom([]string{",", ", ", " , "}).Draw(t, "comma")+e.secret)
				want = append(want, map[string]any{"label": e.label, "secret": e.secret})
			}
			filler()
		}
		nl := "\n"
		if crlf {
			nl = "\r\n"
		}
		body := strings.Join(lines, nl)
		if rapid.Bool().Draw(t, "final_newline") {
			body += nl
		}
		send := func(text string) []map[string]any {
			n++
			p := filepath.Join(dir, fmt.Sprintf("keys-%d.txt", n))
			if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
			f.added = nil
			var out, errb bytes.Buffer
			if code := Run([]string{"keys", "add", "serpapi", p}, strings.NewReader(""), &out, &errb); code != 0 {
				t.Fatalf("keys add %q: %d %s", text, code, errb.String())
			}
			return f.added
		}
		plain, marked := send(body), send(bom+body)
		if !reflect.DeepEqual(plain, want) {
			t.Fatalf("file %q sent %v, want %v", body, plain, want)
		}
		if !reflect.DeepEqual(marked, plain) {
			t.Fatalf("with a byte order mark, file %q sent %q, without %q", body, marked, plain)
		}
		for _, k := range marked {
			for _, v := range k {
				if strings.Contains(fmt.Sprint(v), bom) {
					t.Fatalf("sent %q", marked)
				}
			}
		}
	})
}

// propCerts makes n small self-signed certificates.
func propCerts(t *testing.T, n int) [][]byte {
	t.Helper()
	var out [][]byte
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
		out = append(out, der)
	}
	return out
}

// pemCerts is the DER of every CERTIFICATE block in b, in order.
func pemCerts(b []byte) [][]byte {
	var out [][]byte
	for {
		var blk *pem.Block
		blk, b = pem.Decode(b)
		if blk == nil {
			return out
		}
		if blk.Type == "CERTIFICATE" {
			out = append(out, blk.Bytes)
		}
	}
}

// TestPropCABundleKeepsSystemRoots: the bundle written for SSL_CERT_FILE
// and REQUESTS_CA_BUNDLE holds every root of the system file, however that
// file ends or is commented, followed by the Acnologia CA, and the system
// roots are never taken from a bundle the CLI wrote itself.
func TestPropCABundleKeepsSystemRoots(t *testing.T) {
	certs := propCerts(t, 9)
	ca, pool := certs[0], certs[1:]
	dir := t.TempDir()
	skip := filepath.Join(dir, "acn")
	if err := os.MkdirAll(skip, 0o700); err != nil {
		t.Fatal(err)
	}
	saved := systemRootPaths
	t.Cleanup(func() { systemRootPaths = saved })
	n := 0
	rapid.Check(t, func(t *rapid.T) {
		idx := rapid.SliceOfNDistinct(rapid.IntRange(0, len(pool)-1), 0, len(pool), rapid.ID[int]).Draw(t, "roots")
		var roots bytes.Buffer
		var want [][]byte
		for _, i := range idx {
			roots.WriteString(rapid.SampledFrom([]string{"", "# comment\n", "\n", "Subject: x\r\n"}).Draw(t, "before"))
			roots.Write(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pool[i]}))
			want = append(want, pool[i])
		}
		trail := rapid.SampledFrom([]string{"", "\n", "\n\n\n", "\r\n", "\n# end", "\r\n# end\r\n"}).Draw(t, "trail")
		r := roots.Bytes()
		if len(idx) > 0 && trail != "\n" {
			r = append(bytes.TrimRight(r, "\n"), trail...)
		}
		caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca})
		if rapid.Bool().Draw(t, "ca_no_newline") {
			caPEM = bytes.TrimRight(caPEM, "\n")
		}
		got := pemCerts(caBundle(r, caPEM))
		if !reflect.DeepEqual(got, append(want, ca)) {
			t.Fatalf("bundle of %d roots (trail %q) holds %d certificates, want %d", len(want), trail, len(got), len(want)+1)
		}

		// systemRoots: SSL_CERT_FILE wins unless it sits in the CLI's dir.
		n++
		inSkip := rapid.Bool().Draw(t, "ssl_cert_file_in_proxy_dir")
		envFile := filepath.Join(dir, fmt.Sprintf("env-%d.pem", n))
		if inSkip {
			envFile = filepath.Join(skip, fmt.Sprintf("acnologia-ca-bundle-%d.pem", n))
		}
		sys := filepath.Join(dir, fmt.Sprintf("sys-%d.pem", n))
		if err := os.WriteFile(envFile, caBundle(r, caPEM), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(sys, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pool[0]}), 0o600); err != nil {
			t.Fatal(err)
		}
		systemRootPaths = []string{filepath.Join(dir, "missing.pem"), sys}
		env := func(k string) string {
			if k == "SSL_CERT_FILE" {
				return envFile
			}
			return ""
		}
		goos := rapid.SampledFrom([]string{"linux", "darwin", "windows"}).Draw(t, "goos")
		p, b := systemRoots(goos, env, skip)
		switch {
		case goos == "windows":
			if p != "" || b != nil {
				t.Fatalf("windows: roots from %q", p)
			}
		case inSkip:
			if p != sys {
				t.Fatalf("SSL_CERT_FILE %s in %s: roots from %q, want %s", envFile, skip, p, sys)
			}
		default:
			if p != envFile {
				t.Fatalf("SSL_CERT_FILE %s: roots from %q", envFile, p)
			}
		}
	})
}
