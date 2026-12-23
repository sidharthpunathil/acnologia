package ctl

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"pgregory.net/rapid"
)

// TestPropDryRunOnlySaysWhatWouldHappen: any write command run with
// --dry-run sends every admin write with dry_run=1 and prints only the
// server's "would" line (or the raw answer with --json), never the
// command's success output; a failed dry run exits non-zero with no
// success output; a command that makes no write prints what it prints
// without --dry-run.
func TestPropDryRunOnlySaysWhatWouldHappen(t *testing.T) {
	var mu sync.Mutex
	var leaked []string // admin writes sent without dry_run=1
	refuse := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		admin := strings.HasPrefix(r.URL.Path, "/api/admin/")
		if admin && isWrite(r.Method) {
			if r.URL.Query().Get("dry_run") != "1" {
				leaked = append(leaked, r.Method+" "+r.URL.String())
				_, _ = io.WriteString(w, `{"ok":true,"keys":[{}],"restored":{"kind":"service","name":"serpapi"},"purged":{"kind":"service","name":"serpapi"}}`)
				return
			}
			if refuse {
				w.WriteHeader(409)
				_, _ = io.WriteString(w, `{"error":{"code":"conflict","message":"it would clash"}}`)
				return
			}
			b, _ := json.Marshal(map[string]any{"dry_run": true, "would": r.Method + " " + r.URL.Path})
			_, _ = w.Write(b)
			return
		}
		switch r.URL.Path {
		case "/api/admin/services":
			_, _ = io.WriteString(w, `{"services":[{"id":7,"slug":"serpapi","provider":"serpapi","key_counts":{"total":3,"available":2}}]}`)
		case "/api/admin/trash":
			_, _ = io.WriteString(w, `{"items":[{"id":"trs_1","kind":"service","name":"serpapi","keys":2,"deleted_by":"ops@x.io","expires_at":"2030-01-01T00:00:00Z"}]}`)
		case "/api/admin/apps":
			_, _ = io.WriteString(w, `{"apps":[{"id":1,"name":"bot"}]}`)
		default:
			w.WriteHeader(404)
			_, _ = io.WriteString(w, `{"error":{"code":"not_found","message":"not found"}}`)
		}
	}))
	defer srv.Close()
	t.Setenv("ACNOLOGIA_CTL_CONFIG", filepath.Join(t.TempDir(), "ctl.json"))
	t.Setenv("ACNOLOGIA_URL", srv.URL)
	t.Setenv("ACNOLOGIA_TOKEN", "acnadm_good")

	type command struct {
		args  []string
		stdin string
		write string // "METHOD /path" of its one admin write, "" for none
	}
	commands := []command{
		{args: []string{"api", "POST", "/api/admin/apps", "--data", `{"name":"x"}`}, write: "POST /api/admin/apps"},
		{args: []string{"api", "DELETE", "/api/admin/keys/5"}, write: "DELETE /api/admin/keys/5"},
		{args: []string{"api", "PATCH", "/api/admin/services/7", "--data", `{"name":"y"}`}, write: "PATCH /api/admin/services/7"},
		{args: []string{"api", "PUT", "/api/admin/settings", "--data", `{}`}, write: "PUT /api/admin/settings"},
		{args: []string{"trash", "restore", "trs_1"}, write: "POST /api/admin/trash/trs_1/restore"},
		{args: []string{"trash", "purge", "trs_1"}, write: "DELETE /api/admin/trash/trs_1"},
		{args: []string{"keys", "add", "serpapi"}, stdin: "k-one\nmain, k-two\n", write: "POST /api/admin/services/7/keys"},
		{args: []string{"api", "GET", "/api/admin/apps"}},
		{args: []string{"trash"}},
		{args: []string{"services"}},
	}
	run := func(stdin string, args []string) (int, string) {
		var out, errb bytes.Buffer
		code := Run(args, strings.NewReader(stdin), &out, &errb)
		return code, out.String()
	}
	rapid.Check(t, func(t *rapid.T) {
		cmd := rapid.SampledFrom(commands).Draw(t, "command")
		asJSON := rapid.Bool().Draw(t, "json")
		withKey := rapid.Bool().Draw(t, "idempotency_key")
		refusing := rapid.IntRange(0, 3).Draw(t, "refuse") == 0
		flagFirst := rapid.Bool().Draw(t, "flag_first")
		mu.Lock()
		refuse, leaked = refusing, nil
		mu.Unlock()

		args := append([]string{}, cmd.args...)
		if asJSON {
			args = append(args, "--json")
		}
		if withKey {
			args = append([]string{"--idempotency-key", "k1"}, args...)
		}
		dry := append([]string{}, args...)
		if flagFirst {
			dry = append([]string{"--dry-run"}, dry...)
		} else {
			dry = append(dry, "--dry-run")
		}
		code, out := run(cmd.stdin, dry)
		mu.Lock()
		sent := leaked
		mu.Unlock()
		if len(sent) > 0 {
			t.Fatalf("%v sent writes without dry_run=1: %v", dry, sent)
		}
		refused := refusing

		switch {
		case cmd.write == "":
			plainCode, plain := run(cmd.stdin, args)
			if code != plainCode || out != plain {
				t.Fatalf("%v printed %q (%d), without --dry-run %q (%d)", dry, out, code, plain, plainCode)
			}
		case refused:
			if code == 0 {
				t.Fatalf("%v exited 0 on a refused dry run: %q", dry, out)
			}
			for _, s := range []string{"Added", "Restored", "Deleted for good", `"ok"`} {
				if strings.Contains(out, s) {
					t.Fatalf("%v printed success on a refused dry run: %q", dry, out)
				}
			}
		case asJSON:
			var got struct {
				DryRun bool   `json:"dry_run"`
				Would  string `json:"would"`
			}
			if code != 0 || json.Unmarshal([]byte(out), &got) != nil || !got.DryRun || got.Would != cmd.write {
				t.Fatalf("%v printed %q (%d), want the dry run answer for %s", dry, out, code, cmd.write)
			}
		default:
			if want := "Dry run: would " + cmd.write + "\n"; code != 0 || out != want {
				t.Fatalf("%v printed %q (%d), want %q", dry, out, code, want)
			}
		}
	})
}
