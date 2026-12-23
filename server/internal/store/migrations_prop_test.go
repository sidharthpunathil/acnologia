package store

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"pgregory.net/rapid"
)

// shippedMigrations are the step names of migrations as committed, in order.
// A step that has shipped keeps its place for good: append to the list,
// never edit, reorder or remove.
var shippedMigrations = []string{
	"oauth client tenant",
	"oauth grant usage",
	"elevenlabs one key at a time",
	"hidden key late events",
	"idempotency by app",
	"key quota dead ends",
	"lease wire secret",
	"peer paused keys",
	"repair steps an older numbering skipped",
	"event ids never reused",
	"covering event indexes",
}

func TestMigrationsKeepShippedOrder(t *testing.T) {
	t.Parallel()
	if len(migrations) < len(shippedMigrations) {
		t.Fatalf("migrations has %d steps, %d have shipped", len(migrations), len(shippedMigrations))
	}
	for i, name := range shippedMigrations {
		if migrations[i].name != name {
			t.Fatalf("step %d (version %d) is %q, shipped as %q", i, baselineVersion+i+1, migrations[i].name, name)
		}
	}
}

// historicMigrations are the migration lists builds were made with. A
// database stamped by one of them carries its version number, so the
// current list has to bring it to the same schema as a fresh database.
var historicMigrations = [][]string{
	{"oauth grant usage"},   // 5f38afe, on main
	{"oauth client tenant"}, // bba8811
	{"oauth client tenant", "oauth grant usage"},
	{"oauth client tenant", "oauth grant usage", "elevenlabs one key at a time"},
	{"oauth client tenant", "oauth grant usage", "elevenlabs one key at a time", "hidden key late events"},
	{"oauth client tenant", "oauth grant usage", "elevenlabs one key at a time", "hidden key late events", "idempotency by app"}, // 40a86fa, on stage
	{"oauth client tenant", "oauth grant usage", "elevenlabs one key at a time", "idempotency by app"},                           // 20d4a63
	shippedMigrations,
}

// fatalT is what the helpers need from a *testing.T or a *rapid.T.
type fatalT interface {
	Helper()
	Fatal(args ...any)
	Fatalf(format string, args ...any)
}

func stepsNamed(t fatalT, names []string) []migration {
	t.Helper()
	out := make([]migration, 0, len(names))
	for _, n := range names {
		i := slices.IndexFunc(migrations, func(m migration) bool { return m.name == n })
		if i < 0 {
			t.Fatalf("no migration named %q", n)
		}
		out = append(out, migrations[i])
	}
	return out
}

// schemaShape is every table's columns, every index and trigger, as text
// that does not depend on the order columns were added in.
func schemaShape(t fatalT, db *sql.DB) string {
	t.Helper()
	rows, err := db.Query(`SELECT type, name, tbl_name, COALESCE(sql,'') FROM sqlite_master
		WHERE name NOT LIKE 'sqlite_%' ORDER BY type, name`)
	if err != nil {
		t.Fatal(err)
	}
	type obj struct{ typ, name, tbl, sql string }
	var objs []obj
	for rows.Next() {
		var o obj
		if err := rows.Scan(&o.typ, &o.name, &o.tbl, &o.sql); err != nil {
			t.Fatal(err)
		}
		objs = append(objs, o)
	}
	rows.Close()
	var b strings.Builder
	for _, o := range objs {
		if o.typ != "table" {
			fmt.Fprintf(&b, "%s %s on %s: %s\n", o.typ, o.name, o.tbl, strings.Join(strings.Fields(o.sql), " "))
			continue
		}
		cols, err := db.Query(`SELECT name, type, "notnull", COALESCE(dflt_value,''), pk FROM pragma_table_info(?) ORDER BY name`, o.name)
		if err != nil {
			t.Fatal(err)
		}
		for cols.Next() {
			var name, typ, dflt string
			var notnull, pk int
			if err := cols.Scan(&name, &typ, &notnull, &dflt, &pk); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&b, "table %s: %s %s notnull=%d default=%s pk=%d\n", o.name, name, typ, notnull, dflt, pk)
		}
		cols.Close()
		auto := strings.Contains(strings.ToUpper(o.sql), "AUTOINCREMENT")
		fmt.Fprintf(&b, "table %s autoincrement=%v\n", o.name, auto)
	}
	return b.String()
}

func shapeOf(t fatalT, dir string) string {
	t.Helper()
	db, err := sql.Open("sqlite", writerDSN(filepath.Join(dir, DBFile)))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	return schemaShape(t, db)
}

// A database stamped by any historic migration list, at any of its
// versions, ends with the schema a fresh database gets once the current
// list has run.
func TestPropMigrationsReachFreshSchema(t *testing.T) {
	t.Parallel()
	fresh := t.TempDir()
	s, err := Open(fresh)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	want := shapeOf(t, fresh)

	// The space is small; each start is computed once.
	var mu sync.Mutex
	seen := map[string]string{}
	rapid.Check(t, func(rt *rapid.T) {
		list := rapid.SampledFrom(historicMigrations).Draw(rt, "list")
		k := rapid.IntRange(0, len(list)).Draw(rt, "steps")
		key := fmt.Sprint(list[:k])
		mu.Lock()
		got, ok := seen[key]
		mu.Unlock()
		if !ok {
			dir := t.TempDir()
			old, err := open(dir, Options{}, stepsNamed(rt, list[:k]))
			if err != nil {
				rt.Fatal(err)
			}
			old.Close()
			cur, err := Open(dir)
			if err != nil {
				rt.Fatalf("reopen after %v: %v", list[:k], err)
			}
			cur.Close()
			got = shapeOf(rt, dir)
			mu.Lock()
			seen[key] = got
			mu.Unlock()
		}
		if got != want {
			rt.Fatalf("after %v then the current list the schema differs from a fresh one:\n%s", list[:k], diffLines(want, got))
		}
	})
}

func diffLines(want, got string) string {
	w, g := strings.Split(want, "\n"), strings.Split(got, "\n")
	var b strings.Builder
	for _, l := range w {
		if !slices.Contains(g, l) {
			b.WriteString("- " + l + "\n")
		}
	}
	for _, l := range g {
		if !slices.Contains(w, l) {
			b.WriteString("+ " + l + "\n")
		}
	}
	return b.String()
}
