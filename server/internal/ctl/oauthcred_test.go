package ctl

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// acn oauth setup sends --tenant only when it is given, so leaving it out
// keeps the stored one and --tenant "" goes back to the default.
func TestOAuthSetupTenant(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/admin/services":
			_, _ = w.Write([]byte(`{"services":[{"id":7,"slug":"graph","name":"Graph","provider":"microsoft-graph"}]}`))
		case r.Method == "PUT" && r.URL.Path == "/api/admin/services/7/oauth":
			var b map[string]any
			_ = json.NewDecoder(r.Body).Decode(&b)
			bodies = append(bodies, b)
			_, _ = w.Write([]byte(`{"service":"graph"}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	for _, args := range [][]string{
		{"oauth", "setup", "graph", "--client-id", "cid", "--client-secret", "s", "--tenant", "contoso.onmicrosoft.com"},
		{"oauth", "setup", "graph", "--client-id", "cid", "--client-secret", "s"},
		{"oauth", "setup", "graph", "--client-id", "cid", "--client-secret", "s", "--tenant", ""},
	} {
		c, out, errb, _ := newTestCLI(t, "")
		t.Setenv("ACNOLOGIA_URL", srv.URL)
		t.Setenv("ACNOLOGIA_TOKEN", "acnadm_test")
		if code := c.exec(args); code != 0 {
			t.Fatalf("%v: exit %d: %s %s", args, code, out, errb)
		}
	}
	if len(bodies) != 3 || bodies[0]["tenant"] != "contoso.onmicrosoft.com" || bodies[2]["tenant"] != "" {
		t.Fatalf("bodies %v", bodies)
	}
	if _, sent := bodies[1]["tenant"]; sent {
		t.Fatalf("tenant sent without --tenant: %v", bodies[1])
	}
}

// acn oauth connect opens the sign in link and polls until it is used.
func TestOAuthConnectWaits(t *testing.T) {
	var polls atomic.Int32
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/admin/services":
			_, _ = w.Write([]byte(`{"services":[{"id":7,"slug":"gsc","name":"GSC","provider":"google"}]}`))
		case r.Method == "POST" && r.URL.Path == "/api/admin/services/7/oauth/connect":
			_ = json.NewDecoder(r.Body).Decode(&got)
			w.WriteHeader(201)
			_, _ = w.Write([]byte(`{"connect_id":"oc_1","status":"pending","url":"https://accounts.example/auth?x=1","status_url":"/api/admin/oauth/connects/oc_1"}`))
		case r.URL.Path == "/api/admin/oauth/connects/oc_1":
			if polls.Add(1) < 3 {
				_, _ = w.Write([]byte(`{"connect_id":"oc_1","status":"pending"}`))
				return
			}
			_, _ = w.Write([]byte(`{"connect_id":"oc_1","status":"done","key_id":12,"account":"ana@example.com"}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	c, out, errb, opened := newTestCLI(t, "")
	c.sleep = func(time.Duration) {}
	t.Setenv("ACNOLOGIA_URL", srv.URL)
	t.Setenv("ACNOLOGIA_TOKEN", "acnadm_test")
	if code := c.exec([]string{"oauth", "connect", "gsc", "--field", "developer_token=dt"}); code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errb)
	}
	if len(*opened) != 1 || !strings.HasPrefix((*opened)[0], "https://accounts.example/auth") {
		t.Fatalf("opened %v", *opened)
	}
	if f, _ := got["fields"].(map[string]any); f["developer_token"] != "dt" {
		t.Fatalf("body %v", got)
	}
	if !strings.Contains(out.String(), "Connected ana@example.com as key 12") || polls.Load() != 3 {
		t.Fatalf("out %q after %d polls", out, polls.Load())
	}
}

// acn oauth connect hands the OS launcher http(s) links only, and prints the
// server's link through clean.
func TestOAuthConnectOpensOnlyHTTP(t *testing.T) {
	for _, tc := range []struct {
		link string
		open bool
	}{
		{"https://accounts.google.com/o/oauth2/v2/auth?x=1", true},
		{"file:///etc/passwd", false},
		{`\\203.0.113.5\s\a.exe`, false},
		{"javascript:alert(1)", false},
		{"-a Calculator", false},
		{"/Applications/Calculator.app", false},
		{"vscode://x/y", false},
		{"https://user:pw@evil.example/", false},
		{"https://accounts.example/auth?\x1b]52;c;eA==\x07", false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/api/admin/services":
				_, _ = w.Write([]byte(`{"services":[{"id":7,"slug":"gsc","name":"GSC","provider":"google"}]}`))
			case r.URL.Path == "/api/admin/services/7/oauth/connect":
				w.WriteHeader(201)
				_ = json.NewEncoder(w).Encode(map[string]string{"connect_id": "oc_1", "status": "pending", "url": tc.link})
			default:
				_, _ = w.Write([]byte(`{"connect_id":"oc_1","status":"done","key_id":12,"account":"ana@example.com"}`))
			}
		}))
		c, out, errb, opened := newTestCLI(t, "")
		c.sleep = func(time.Duration) {}
		t.Setenv("ACNOLOGIA_URL", srv.URL)
		t.Setenv("ACNOLOGIA_TOKEN", "acnadm_test")
		code := c.exec([]string{"oauth", "connect", "gsc"})
		srv.Close()
		if code != 0 {
			t.Fatalf("%q: exit %d: %s %s", tc.link, code, out, errb)
		}
		if got := len(*opened) == 1; got != tc.open {
			t.Fatalf("%q: opened %v, want open %v", tc.link, *opened, tc.open)
		}
		if strings.ContainsAny(errb.String(), "\x1b\x07") {
			t.Fatalf("%q: raw control characters in %q", tc.link, errb)
		}
	}
}
