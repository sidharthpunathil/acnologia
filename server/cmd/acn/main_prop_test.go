package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sidharthpunathil/acnologia/server/internal/ctl"
	"pgregory.net/rapid"
)

// TestPropVersionServerAsksServer: acn version (or --version) prints the
// local version only without --server; with --server anywhere on the line
// the client asks the server, and prints the server's version.
func TestPropVersionServerAsksServer(t *testing.T) {
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/admin/version" {
			w.WriteHeader(404)
			_, _ = io.WriteString(w, `{"error":{"code":"not_found","message":"not found"}}`)
			return
		}
		asked.Add(1)
		_, _ = io.WriteString(w, `{"current":"v9.9.9","latest":"v9.9.9","update_available":false}`)
	}))
	defer srv.Close()
	t.Setenv("ACNOLOGIA_CTL_CONFIG", filepath.Join(t.TempDir(), "ctl.json"))
	t.Setenv("ACNOLOGIA_URL", srv.URL)
	t.Setenv("ACNOLOGIA_TOKEN", "acnadm_x")
	rapid.Check(t, func(t *rapid.T) {
		args := []string{rapid.SampledFrom([]string{"version", "--version", "services", "help"}).Draw(t, "first")}
		args = append(args, rapid.SliceOfN(rapid.SampledFrom([]string{"--server", "--json", "--dry-run"}), 0, 3).Draw(t, "rest")...)
		isVersion := args[0] == "version" || args[0] == "--version"
		server := slices.Contains(args[1:], "--server")
		if got := localVersion(args); got != (isVersion && !server) {
			t.Fatalf("localVersion(%q) = %v", args, got)
		}
		if !isVersion || !server {
			return
		}
		asked.Store(0)
		var out, errb bytes.Buffer
		code := ctl.RunAs("acn", args, strings.NewReader(""), &out, &errb)
		if code != 0 || asked.Load() != 1 || !strings.Contains(out.String(), "v9.9.9") {
			t.Fatalf("acn %q: exit %d, asked the server %d times, printed %q %q", args, code, asked.Load(), out.String(), errb.String())
		}
	})
}
