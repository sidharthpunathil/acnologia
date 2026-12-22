package ctl

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

const (
	testCA    = "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"
	testRoots = "-----BEGIN CERTIFICATE-----\nROOTS\n-----END CERTIFICATE-----\n"
)

func proxyTestServer(t *testing.T) *httptest.Server {
	return proxyTestServerWith(t, `{"proxy_url":"http://proxy.example:8888","ca_url":"x/ca.pem","ca_fingerprint":"AB:CD","passthrough":true,
				"hosts":[{"host":"serpapi.com","service":"serpapi"}]}`)
}

// proxyTestServerWith answers the proxy setup with setup.
func proxyTestServerWith(t *testing.T, setup string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/admin/forward-proxy":
			_, _ = io.WriteString(w, setup)
		case "/api/v1/proxy/ca.pem":
			_, _ = io.WriteString(w, testCA)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// withRoots points the system root search at one file for the test.
func withRoots(t *testing.T, paths ...string) {
	old := systemRootPaths
	systemRootPaths = paths
	t.Cleanup(func() { systemRootPaths = old })
	t.Setenv("SSL_CERT_FILE", "")
}

// exportValue is the value an export line gives key, read the way a POSIX
// shell reads a word of plain and single quoted parts.
func exportValue(t *testing.T, out, key string) string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^export ` + key + `=(.*)$`).FindStringSubmatch(out)
	if m == nil {
		return ""
	}
	var b strings.Builder
	for w := m[1]; w != ""; {
		if w[0] != '\'' {
			if strings.ContainsAny(w[:1], "\"$`\\ ;&|<>()") {
				t.Fatalf("%s: unquoted shell syntax in %q", key, m[1])
			}
			b.WriteByte(w[0])
			w = w[1:]
			continue
		}
		end := strings.IndexByte(w[1:], '\'')
		if end < 0 {
			t.Fatalf("%s: unterminated quote in %q", key, m[1])
		}
		b.WriteString(w[1 : 1+end])
		w = w[2+end:]
		if strings.HasPrefix(w, `\'`) {
			b.WriteByte('\'')
			w = w[2:]
		}
	}
	return b.String()
}

func TestProxyCommands(t *testing.T) {
	srv := proxyTestServer(t)
	roots := filepath.Join(t.TempDir(), "roots.pem")
	if err := os.WriteFile(roots, []byte(testRoots), 0o644); err != nil {
		t.Fatal(err)
	}
	withRoots(t, roots)
	c, out, errb, _ := newTestCLI(t, "")
	t.Setenv("ACNOLOGIA_URL", srv.URL)
	t.Setenv("ACNOLOGIA_TOKEN", "acnadm_x")

	if code := c.exec([]string{"proxy"}); code != 0 || !strings.Contains(out.String(), "serpapi.com") || !strings.Contains(out.String(), "AB:CD") {
		t.Fatalf("proxy: %s %s", out, errb)
	}
	out.Reset()
	if code := c.exec([]string{"proxy", "env", "--token", "acn_abc"}); code != 0 {
		t.Fatalf("env: %s %s", out, errb)
	}
	env := out.String()
	if exportValue(t, env, "HTTPS_PROXY") != "http://app:acn_abc@proxy.example:8888" {
		t.Fatalf("env: %s %s", out, errb)
	}
	for _, k := range []string{"NO_PROXY", "no_proxy"} {
		if exportValue(t, env, k) != "localhost,127.0.0.1,::1" {
			t.Fatalf("%s missing: %s", k, env)
		}
	}
	// NODE_EXTRA_CA_CERTS adds to Node's roots, so it gets the CA alone.
	nodeCA := exportValue(t, env, "NODE_EXTRA_CA_CERTS")
	if b, _ := os.ReadFile(nodeCA); string(b) != testCA {
		t.Fatalf("NODE_EXTRA_CA_CERTS %q should hold the CA alone: %q", nodeCA, b)
	}
	// SSL_CERT_FILE and REQUESTS_CA_BUNDLE replace the trust store, so they
	// get the system roots plus the CA.
	bundle := exportValue(t, env, "SSL_CERT_FILE")
	if bundle == "" || bundle == nodeCA || exportValue(t, env, "REQUESTS_CA_BUNDLE") != bundle {
		t.Fatalf("SSL_CERT_FILE and REQUESTS_CA_BUNDLE should share a bundle: %s", env)
	}
	b, _ := os.ReadFile(bundle)
	if !strings.Contains(string(b), "ROOTS") || !strings.Contains(string(b), "MIIB") {
		t.Fatalf("bundle should hold the system roots and the CA: %q", b)
	}
	if filepath.Dir(bundle) != c.proxyDir() {
		t.Fatalf("bundle %s should live next to the CLI config %s", bundle, c.proxyDir())
	}

	// Running env again with its own output in effect must not nest the
	// bundle inside itself.
	t.Setenv("SSL_CERT_FILE", bundle)
	out.Reset()
	if code := c.exec([]string{"proxy", "env", "--token", "acn_abc"}); code != 0 {
		t.Fatalf("env again: %s", errb)
	}
	if b2, _ := os.ReadFile(bundle); strings.Count(string(b2), "MIIB") != 1 {
		t.Fatalf("the bundle should hold the CA once: %q", b2)
	}

	path := filepath.Join(t.TempDir(), "ca.pem")
	if code := c.exec([]string{"proxy", "ca", "--out", path}); code != 0 {
		t.Fatalf("ca: %s", errb)
	}
	if b, _ := os.ReadFile(path); string(b) != testCA {
		t.Fatal("CA not saved")
	}
	bpath := filepath.Join(t.TempDir(), "bundle.pem")
	if code := c.exec([]string{"proxy", "ca", "--bundle", "--out", bpath}); code != 0 {
		t.Fatalf("ca --bundle: %s", errb)
	}
	if b, _ := os.ReadFile(bpath); !strings.Contains(string(b), "ROOTS") || !strings.Contains(string(b), "MIIB") {
		t.Fatalf("ca --bundle: %q", b)
	}
}

// With no system bundle to combine, env sets NODE_EXTRA_CA_CERTS only and
// says why, rather than pointing SSL_CERT_FILE at the CA alone.
func TestProxyEnvWithoutSystemRoots(t *testing.T) {
	srv := proxyTestServer(t)
	withRoots(t, filepath.Join(t.TempDir(), "missing.pem"))
	c, out, errb, _ := newTestCLI(t, "")
	t.Setenv("ACNOLOGIA_URL", srv.URL)
	t.Setenv("ACNOLOGIA_TOKEN", "acnadm_x")
	if code := c.exec([]string{"proxy", "env"}); code != 0 {
		t.Fatalf("env: %s", errb)
	}
	env := out.String()
	if exportValue(t, env, "NODE_EXTRA_CA_CERTS") == "" || strings.Contains(env, "SSL_CERT_FILE") || strings.Contains(env, "REQUESTS_CA_BUNDLE") {
		t.Fatalf("only NODE_EXTRA_CA_CERTS should be set: %s", env)
	}
	if !strings.Contains(errb.String(), "no system certificate bundle") {
		t.Fatalf("env should say why: %s", errb)
	}
	if code := c.exec([]string{"proxy", "ca", "--bundle", "--out", filepath.Join(t.TempDir(), "b.pem")}); code == 0 {
		t.Fatal("ca --bundle with no system roots should fail")
	}
}

func TestSystemRootsWindows(t *testing.T) {
	if p, _ := systemRoots("windows", func(string) string { return "" }, ""); p != "" {
		t.Fatalf("windows has no root file: %q", p)
	}
	if runtime.GOOS == "windows" {
		return
	}
	f := filepath.Join(t.TempDir(), "mine.pem")
	_ = os.WriteFile(f, []byte(testRoots), 0o644)
	withRoots(t)
	env := func(k string) string {
		if k == "SSL_CERT_FILE" {
			return f
		}
		return ""
	}
	if p, _ := systemRoots("linux", env, ""); p != f {
		t.Fatalf("an existing SSL_CERT_FILE should be used: %q", p)
	}
	if p, _ := systemRoots("linux", env, filepath.Dir(f)); p != "" {
		t.Fatalf("a bundle in the CLI's own folder should be skipped: %q", p)
	}
}

// proxy env refuses a proxy URL that is not a plain http(s) host and port:
// its parts end up in lines a shell runs.
func TestProxyEnvRejectsShellSyntax(t *testing.T) {
	withRoots(t)
	for _, u := range []string{
		"http://$(touch pwned)",
		"http://x;id",
		`http://a\"b$(id)`,
		"http://a'b",
		"http://proxy.example:88$(id)",
		"file:///etc/passwd",
		"http://user:pw@proxy.example:8888",
		"",
	} {
		b, _ := json.Marshal(map[string]string{"proxy_url": u, "ca_fingerprint": "AB:CD"})
		srv := proxyTestServerWith(t, string(b))
		c, out, errb, _ := newTestCLI(t, "")
		t.Setenv("ACNOLOGIA_URL", srv.URL)
		t.Setenv("ACNOLOGIA_TOKEN", "acnadm_x")
		if code := c.exec([]string{"proxy", "env"}); code == 0 || strings.Contains(out.String(), "export") {
			t.Fatalf("%q: exit %d, out %q, err %q", u, code, out, errb)
		}
	}
}

// Every export line reads back, in a real shell, as the literal value: the
// shell expands only the token placeholder.
func TestProxyEnvQuoting(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if runtime.GOOS == "windows" || err != nil {
		t.Skip("no POSIX shell")
	}
	srv := proxyTestServerWith(t, `{"proxy_url":"https://[::1]:8443/path?q=1","ca_fingerprint":"$(touch pwned)"}`)
	roots := filepath.Join(t.TempDir(), "roots.pem")
	if err := os.WriteFile(roots, []byte(testRoots), 0o644); err != nil {
		t.Fatal(err)
	}
	withRoots(t, roots)
	c, out, errb, _ := newTestCLI(t, "")
	t.Setenv("ACNOLOGIA_URL", srv.URL)
	t.Setenv("ACNOLOGIA_TOKEN", "acnadm_x")
	work := t.TempDir()
	ca := filepath.Join(work, "it's $(touch pwned) `touch pwned`.pem")
	if code := c.exec([]string{"proxy", "env", "--ca", ca}); code != 0 {
		t.Fatalf("env: %s %s", out, errb)
	}
	script := out.String() + `printf '%s\n' "$HTTPS_PROXY" "$NODE_EXTRA_CA_CERTS" "$SSL_CERT_FILE"` + "\n"
	cmd := exec.Command(sh, "-c", script)
	cmd.Dir = work
	cmd.Env = append(os.Environ(), "ACN_APP_TOKEN=acn_t")
	got, err := cmd.Output()
	if err != nil {
		t.Fatalf("sh: %v\n%s", err, out)
	}
	lines := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n")
	if len(lines) != 3 || lines[0] != "https://app:acn_t@[::1]:8443" || lines[1] != ca ||
		filepath.Dir(lines[2]) != c.proxyDir() || !strings.HasPrefix(filepath.Base(lines[2]), "proxy-ca-bundle") {
		t.Fatalf("values: %q\n%s", lines, out)
	}
	if _, err := os.Stat(filepath.Join(work, "pwned")); err == nil {
		t.Fatalf("the shell ran a command from the output:\n%s", out)
	}
}

// The CA files are named from the server's fingerprint: only its hex digits
// count, so the files stay in the CLI's folder whatever the server sends.
func TestWriteCAFilesStaysInConfigDir(t *testing.T) {
	roots := filepath.Join(t.TempDir(), "roots.pem")
	if err := os.WriteFile(roots, []byte(testRoots), 0o644); err != nil {
		t.Fatal(err)
	}
	withRoots(t, roots)
	c, _, _, _ := newTestCLI(t, "")
	name := regexp.MustCompile(`^proxy-ca(-bundle)?(-[0-9a-f]{1,16})?\.pem$`)
	for _, fp := range []string{"/../../../x", "-/../../../.ssh/k", "$(id)", "`id`", "AB:CD:EF", ""} {
		ca, bundle, err := c.writeCAFiles([]byte(testCA), fp, "", "")
		if err != nil {
			t.Fatalf("%q: %v", fp, err)
		}
		for _, p := range []string{ca, bundle} {
			if filepath.Dir(p) != c.proxyDir() || !name.MatchString(filepath.Base(p)) {
				t.Fatalf("%q: wrote %s outside %s or with a bad name", fp, p, c.proxyDir())
			}
		}
	}
}

// acn proxy prints the server's text through clean, so it cannot send
// escape sequences to the terminal.
func TestProxyShowCleansServerText(t *testing.T) {
	bad := `\u001b]52;c;eA==\u0007\u009b2J` // JSON escapes: decoding makes them raw
	srv := proxyTestServerWith(t, `{"proxy_url":"http://p`+bad+`","ca_url":"`+bad+`","ca_fingerprint":"`+bad+`",
		"hosts":[{"host":"h`+bad+`","path":"/`+bad+`","service":"s`+bad+`"}]}`)
	c, out, errb, _ := newTestCLI(t, "")
	t.Setenv("ACNOLOGIA_URL", srv.URL)
	t.Setenv("ACNOLOGIA_TOKEN", "acnadm_x")
	if code := c.exec([]string{"proxy"}); code != 0 {
		t.Fatalf("proxy: %s %s", out, errb)
	}
	if strings.ContainsAny(out.String(), "\x1b\x07\u009b") {
		t.Fatalf("raw control characters in %q", out)
	}
}
