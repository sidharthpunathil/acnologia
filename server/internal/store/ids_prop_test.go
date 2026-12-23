package store

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// TestPropIDsNeverReused: keys, services, apps and app tokens never hand
// out an id again, whatever was deleted, trashed, purged, wiped or pruned
// in between and across restarts. Each new id is above every id the table
// ever issued, and keys_seq never goes down.
func TestPropIDsNeverReused(t *testing.T) {
	tmpl := templateDir(t)
	rapid.Check(t, func(rt *rapid.T) {
		dir := freshCopy(t, rt, tmpl)
		s, err := Open(dir)
		if err != nil {
			rt.Fatal(err)
		}
		defer func() { s.Close() }()
		ctx := context.Background()
		issued := map[string]int64{} // table -> highest id issued
		var services, keys, apps, tokens []int64
		var trash []string
		keySeq := int64(0)
		n := 0
		fresh := func(table string, id int64) {
			if id <= issued[table] {
				rt.Fatalf("new %s id %d, ids up to %d were issued already", table, id, issued[table])
			}
			issued[table] = id
		}
		newest := func(rt *rapid.T, ids []int64, label string) (int64, int) {
			i := len(ids) - 1
			if !rapid.Bool().Draw(rt, label+"Newest") {
				i = rapid.IntRange(0, len(ids)-1).Draw(rt, label)
			}
			return ids[i], i
		}
		drop := func(ids []int64, i int) []int64 { return slices.Delete(ids, i, i+1) }
		addService := func() {
			n++
			sv, err := s.CreateService(ctx, &Service{Slug: fmt.Sprintf("ids-%d", n), Name: "S", Provider: "generic", BaseURL: "https://x.example",
				AuthType: "header", AuthName: "Authorization", Strategy: "round_robin", CooldownSec: 1, MaxAttempts: 1})
			if err != nil {
				rt.Fatal(err)
			}
			fresh("services", sv.ID)
			services = append(services, sv.ID)
		}
		addService()
		rt.Repeat(map[string]func(*rapid.T){
			"create service": func(rt *rapid.T) { addService() },
			"delete service": func(rt *rapid.T) {
				if len(services) < 2 {
					return
				}
				id, i := newest(rt, services, "service")
				if err := s.DeleteService(ctx, id); err != nil {
					rt.Fatal(err)
				}
				services = drop(services, i)
				keys = keys[:0]
				rows, err := s.DB.Query(`SELECT id FROM keys WHERE deleted_at IS NULL ORDER BY id`)
				if err != nil {
					rt.Fatal(err)
				}
				for rows.Next() {
					var id int64
					_ = rows.Scan(&id)
					keys = append(keys, id)
				}
				rows.Close()
			},
			"create keys": func(rt *rapid.T) {
				sid := rapid.SampledFrom(services).Draw(rt, "keyService")
				var nks []NewKey
				for range rapid.IntRange(1, 3).Draw(rt, "batch") {
					fp := fmt.Sprintf("fp-%d", rapid.IntRange(0, 6).Draw(rt, "fp")) // duplicates are skipped
					nks = append(nks, NewKey{ServiceID: sid, Label: fp, SecretEnc: []byte(fp), SecretFP: fp, Tier: "primary", Weight: 1,
						Hidden: rapid.Bool().Draw(rt, "hidden")})
				}
				made, _, err := s.CreateKeys(ctx, nks)
				if err != nil {
					rt.Fatal(err)
				}
				for _, k := range made {
					fresh("keys", k.ID)
					keys = append(keys, k.ID)
				}
			},
			"delete key": func(rt *rapid.T) {
				if len(keys) == 0 {
					return
				}
				id, i := newest(rt, keys, "key")
				var err error
				switch rapid.IntRange(0, 2).Draw(rt, "how") {
				case 0:
					err = s.DeleteKey(ctx, id)
				case 1:
					_, err = s.WipeKeys(ctx, []int64{id})
				case 2:
					var it *TrashItem
					if it, err = s.TrashKeyByID(ctx, id, nil); err == nil {
						trash = append(trash, it.ID)
					}
				}
				if err != nil {
					rt.Fatal(err)
				}
				keys = drop(keys, i)
			},
			"purge or restore trash": func(rt *rapid.T) {
				if len(trash) == 0 {
					return
				}
				i := rapid.IntRange(0, len(trash)-1).Draw(rt, "trash")
				if rapid.Bool().Draw(rt, "purge") {
					_, _ = s.PurgeTrash(ctx, trash[i]) // its service may be gone
				} else if it, err := s.RestoreTrash(ctx, trash[i]); err == nil && it.Kind == TrashKey {
					keys = append(keys, it.TargetID)
				}
				trash = slices.Delete(trash, i, i+1)
			},
			"create app": func(rt *rapid.T) {
				n++
				var a *App
				var err error
				switch rapid.IntRange(0, 2).Draw(rt, "appKind") {
				case 0:
					a, err = s.CreateApp(ctx, &App{Name: "a", Mode: "both", Active: true}, fmt.Sprint("h", n))
				case 1:
					a, err = s.CreateBareApp(ctx, &App{Name: "bare", Mode: "both", Active: true}, fmt.Sprint("p", n))
				case 2:
					a, _, err = s.CreateAppWithToken(ctx, &App{Name: "t", Mode: "both", Active: true}, "Default", "p", fmt.Sprint("w", n), 0)
				}
				if err != nil {
					rt.Fatal(err)
				}
				fresh("apps", a.ID)
				apps = append(apps, a.ID)
				toks, err := s.ListAppTokens(ctx, a.ID)
				if err != nil {
					rt.Fatal(err)
				}
				for _, tk := range toks {
					fresh("app_tokens", tk.ID)
					tokens = append(tokens, tk.ID)
				}
			},
			"delete app": func(rt *rapid.T) {
				if len(apps) == 0 {
					return
				}
				id, i := newest(rt, apps, "app")
				if err := s.DeleteApp(ctx, id); err != nil {
					rt.Fatal(err)
				}
				apps = drop(apps, i)
			},
			"create token": func(rt *rapid.T) {
				if len(apps) == 0 {
					return
				}
				n++
				app := rapid.SampledFrom(apps).Draw(rt, "tokenApp")
				var tk *AppToken
				var err error
				if rapid.Bool().Draw(rt, "rotate") {
					tk, err = s.RotateAppToken(ctx, app, "r", "p", fmt.Sprint("r", n), 0, false)
				} else {
					tk, err = s.CreateAppToken(ctx, app, "t", "p", fmt.Sprint("t", n), 0, nil)
				}
				if err != nil {
					rt.Fatal(err)
				}
				fresh("app_tokens", tk.ID)
				tokens = append(tokens, tk.ID)
			},
			"delete token": func(rt *rapid.T) {
				if len(tokens) == 0 {
					return
				}
				id, i := newest(rt, tokens, "token")
				if _, err := s.DB.Exec(`DELETE FROM app_tokens WHERE id=?`, id); err != nil {
					rt.Fatal(err)
				}
				tokens = drop(tokens, i)
			},
			"add event or lease": func(rt *rapid.T) {
				var kid, aid, tid int64
				if len(keys) > 0 {
					kid = keys[len(keys)-1]
				}
				if len(apps) > 0 {
					aid = apps[len(apps)-1]
				}
				if len(tokens) > 0 {
					tid = tokens[len(tokens)-1]
				}
				sid := services[len(services)-1]
				s.AddEvent(WithAppToken(ctx, tid), NewEvent{Kind: "proxy", ServiceID: sid, KeyID: kid, AppID: aid, StatusCode: 200})
				if kid != 0 && aid != 0 && rapid.Bool().Draw(rt, "lease") {
					n++
					if err := s.CreateLease(ctx, &Lease{ID: fmt.Sprint("l", n), KeyID: kid, AppID: aid, ServiceID: sid,
						CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Minute)}); err != nil {
						rt.Fatal(err)
					}
				}
			},
			"prune events": func(rt *rapid.T) {
				if _, err := s.DB.Exec(`DELETE FROM events`); err != nil {
					rt.Fatal(err)
				}
			},
			"reopen": func(rt *rapid.T) {
				if err := s.Close(); err != nil {
					rt.Fatal(err)
				}
				if s, err = Open(dir); err != nil {
					rt.Fatal(err)
				}
			},
			"": func(rt *rapid.T) {
				var v string
				if err := s.DB.QueryRow(`SELECT COALESCE((SELECT v FROM meta WHERE k='keys_seq'),'0')`).Scan(&v); err != nil {
					rt.Fatal(err)
				}
				seq, _ := strconv.ParseInt(v, 10, 64)
				if seq < keySeq {
					rt.Fatalf("keys_seq went down from %d to %d", keySeq, seq)
				}
				keySeq = seq
			},
		})
	})
}

// Every insert into a table whose ids are never reused names the id it
// took from the high water mark: SQLite picking MAX(id)+1 would reuse a
// deleted row's id.
func TestInsertsTakeExplicitIDs(t *testing.T) {
	insert := regexp.MustCompile(`(?is)INSERT\s+(OR\s+\w+\s+)?INTO\s+(keys|services|apps|app_tokens)\s*\(\s*(\w+)`)
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		af, err := parser.ParseFile(token.NewFileSet(), f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range af.Decls {
			fd, ok := d.(*ast.FuncDecl)
			// The baseline's first copy of legacy tokens fills a table it
			// just created, before any token id was handed out or recorded.
			if !ok || fd.Body == nil || fd.Name.Name == "migrateAppTokens" {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				for _, m := range insert.FindAllStringSubmatch(lit.Value, -1) {
					if m[3] != "id" {
						t.Errorf("%s: %s: INSERT INTO %s lets SQLite choose the id (first column %s)", f, fd.Name.Name, m[2], m[3])
					}
				}
				return true
			})
		}
	}
}
