package store

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/redact"
)

// scrubStore opens a store whose redactor loads its secrets the way the
// server's does, through SecretBlobs (the blobs are the plain secrets here).
func scrubStore(t *testing.T) *Store {
	s := openTest(t)
	s.SetRedactor(redact.New(func(ctx context.Context) ([]string, error) {
		blobs, err := s.SecretBlobs(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]string, len(blobs))
		for i, b := range blobs {
			out[i] = string(b)
		}
		return out, nil
	}))
	return s
}

func scrubService(t *testing.T, s *Store) *Service {
	sv, err := s.CreateService(context.Background(), &Service{Slug: "gh", Name: "GH", Provider: "custom", BaseURL: "http://127.0.0.1:1",
		AuthType: "bearer", AuthName: "Authorization", Strategy: "round_robin", CooldownSec: 30, MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	return sv
}

// within stops the whole test when f does not return in time: a write
// waiting on the one writer connection forever. A stuck writer stays stuck,
// so there is nothing left to shrink.
func within(tt *testing.T, ops []string, i int, f func()) {
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		tt.Fatalf("%q (op %d of %q) did not return: the writer is stuck", ops[i], i, ops)
	}
}

// Every store write that scrubs text returns, whatever the redactor's state:
// a stale redactor reloads through the read pool, never through the writer
// a transaction holds. Writes come in random order with keys added and the
// redactor invalidated anywhere between them.
func TestPropScrubNeverBlocksWriter(tt *testing.T) {
	s := scrubStore(tt)
	ctx := context.Background()
	sv := scrubService(tt, s)
	n := 0
	rapid.Check(tt, func(t *rapid.T) {
		n++
		run, err := s.CreateRefreshRun(ctx, "manual", "x", "m", []string{"gh"}, nil, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		eg, err := s.CreateEgress(ctx, &EgressProxy{Name: "p", URLEnc: []byte("http://proxy-secret-1234:8080")})
		if err != nil {
			t.Fatal(err)
		}
		job, err := s.CreateJob(ctx, "k", "t", 0, "", "api")
		if err != nil {
			t.Fatal(err)
		}
		items, err := s.RefreshItems(ctx, run.ID)
		if err != nil || len(items) != 1 {
			t.Fatalf("items: %v", err)
		}
		ops := map[string]func(i int){
			"add key": func(i int) {
				if _, err := s.CreateKey(ctx, NewKey{ServiceID: sv.ID, Label: fmt.Sprint(i), SecretEnc: []byte(fmt.Sprintf("pool-secret-%d-%04d", n, i)), SecretFP: fmt.Sprint(n, "-", i)}); err != nil {
					t.Fatal(err)
				}
			},
			"invalidate":   func(int) { s.Redactor().Invalidate() },
			"event":        func(i int) { s.AddEvent(ctx, NewEvent{Kind: "proxy", Detail: "d", Data: map[string]any{"i": i}}) },
			"refresh item": func(int) { _ = s.FinishRefreshItem(ctx, items[0].ID, ItemResult{Status: ItemApplied, Detail: "d"}) },
			"review":       func(int) { _, _ = s.CreateRefreshReview(ctx, &RefreshReview{Slug: "gh", RunID: run.ID, Summary: "s"}) },
			"job":          func(int) { _, _ = s.FinishJob(ctx, job.ID, []byte(`{"ok":true}`), "") },
			"egress check": func(int) { _ = s.RecordEgressCheck(ctx, eg.ID, "1.2.3.4", "e") },
			"service mcp":  func(int) { _ = s.SaveServiceMCP(ctx, &ServiceMCP{ServiceID: sv.ID, LastError: "e"}) },
			"run finish":   func(int) { _ = s.FinishRefreshRun(ctx, run.ID, RefreshDone, "r") },
			"keys status":  func(int) { _ = s.SetServiceKeysStatus(ctx, sv.ID, StatusActive, "e") },
		}
		names := make([]string, 0, len(ops))
		for k := range ops {
			names = append(names, k)
		}
		seq := rapid.SliceOfN(rapid.SampledFrom(sortStrings(names)), 1, 12).Draw(t, "ops")
		for i, op := range seq {
			within(tt, seq, i, func() { ops[op](i) })
		}
	})
}

func sortStrings(a []string) []string {
	for i := 1; i < len(a); i++ {
		for j := i; j > 0 && a[j] < a[j-1]; j-- {
			a[j], a[j-1] = a[j-1], a[j]
		}
	}
	return a
}

// Free text a store write keeps is cut only after it is scrubbed, so a
// secret that straddles the cut leaves no piece of 8 bytes or more.
func TestPropStoredTextCutAfterScrub(t *testing.T) {
	t.Parallel()
	s := scrubStore(t)
	ctx := context.Background()
	sv := scrubService(t, s)
	n := 0
	rapid.Check(t, func(t *rapid.T) {
		n++
		secret := rapid.StringMatching(`[a-z0-9_-]{24,40}`).Draw(t, "secret")
		if _, err := s.CreateKey(ctx, NewKey{ServiceID: sv.ID, Label: "k", SecretEnc: []byte(secret), SecretFP: fmt.Sprint(n)}); err != nil {
			t.Fatal(err)
		}
		pad := rapid.IntRange(4000-len(secret), 4000).Draw(t, "pad")
		text := strings.Repeat("a", pad) + secret + " tail"
		run, err := s.CreateRefreshRun(ctx, "manual", "x", "m", []string{"gh"}, nil, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		items, err := s.RefreshItems(ctx, run.ID)
		if err != nil || len(items) != 1 {
			t.Fatalf("items: %v", err)
		}
		if err := s.FinishRefreshItem(ctx, items[0].ID, ItemResult{Status: ItemApplied, Detail: text}); err != nil {
			t.Fatal(err)
		}
		id, err := s.CreateRefreshReview(ctx, &RefreshReview{Slug: "gh", RunID: run.ID, Summary: text})
		if err != nil {
			t.Fatal(err)
		}
		items, err = s.RefreshItems(ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		rv, err := s.GetRefreshReview(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		for what, got := range map[string]string{"item detail": items[0].Detail, "review summary": rv.Summary} {
			for i := 0; i+8 <= len(secret); i++ {
				if strings.Contains(got, secret[i:i+8]) {
					t.Fatalf("%s keeps %q of the secret: ...%s", what, secret[i:i+8], got[max(0, len(got)-60):])
				}
			}
		}
	})
}

// Notification data and job results are scrubbed by value: a known secret
// with characters encoding/json escapes (<, >, &, ") is gone from every
// decoded string, and what is stored is still valid JSON.
func TestPropStoredJSONScrubbed(t *testing.T) {
	t.Parallel()
	s := scrubStore(t)
	ctx := context.Background()
	sv := scrubService(t, s)
	n := 0
	rapid.Check(t, func(t *rapid.T) {
		n++
		secret := rapid.StringMatching(`[A-Za-z0-9<>&"]{8,24}`).Draw(t, "secret")
		if _, err := s.CreateKey(ctx, NewKey{ServiceID: sv.ID, Label: "k", SecretEnc: []byte(secret), SecretFP: fmt.Sprint(n)}); err != nil {
			t.Fatal(err)
		}
		around := rapid.StringMatching(`[a-z <>&"/]{0,12}`)
		msg := around.Draw(t, "before") + secret + around.Draw(t, "after")
		data := map[string]any{"msg": msg, "nested": map[string]any{"list": []any{msg, 3}}}
		s.AddEvent(ctx, NewEvent{Kind: "notice", Data: data})
		evs, err := s.ListEvents(ctx, EventFilter{Limit: 1})
		if err != nil || len(evs) != 1 {
			t.Fatalf("events: %v %d", err, len(evs))
		}
		res, _ := json.Marshal(data)
		job, err := s.CreateJob(ctx, "k", "t", 0, "", "api")
		if err != nil {
			t.Fatal(err)
		}
		j, err := s.FinishJob(ctx, job.ID, res, "")
		if err != nil {
			t.Fatal(err)
		}
		var stored string
		if err := s.DB.QueryRowContext(ctx, `SELECT data FROM events ORDER BY id DESC LIMIT 1`).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		for what, b := range map[string][]byte{"event data": []byte(stored), "job result": j.Result} {
			if !json.Valid(b) {
				t.Fatalf("%s is not JSON: %s", what, b)
			}
			var v any
			_ = json.Unmarshal(b, &v)
			if hasString(v, secret) {
				t.Fatalf("%s keeps the secret %q: %s", what, secret, b)
			}
		}
	})
}

func hasString(v any, secret string) bool {
	switch x := v.(type) {
	case string:
		return strings.Contains(x, secret)
	case []any:
		for _, c := range x {
			if hasString(c, secret) {
				return true
			}
		}
	case map[string]any:
		for k, c := range x {
			if strings.Contains(k, secret) || hasString(c, secret) {
				return true
			}
		}
	}
	return false
}

// No store function scrubs text once it has begun a transaction: Scrub may
// reload the redactor, which must never wait on the writer the transaction
// holds.
func TestNoScrubInsideTransaction(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, f, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			begin := token.NoPos
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				switch sel.Sel.Name {
				case "BeginTx", "Begin":
					if begin == token.NoPos {
						begin = call.Pos()
					}
				case "Scrub", "Redactor", "SecretBlobs":
					if begin != token.NoPos && call.Pos() > begin {
						t.Errorf("%s: %s calls %s after BeginTx", fset.Position(call.Pos()), fn.Name.Name, sel.Sel.Name)
					}
				}
				return true
			})
		}
	}
}
