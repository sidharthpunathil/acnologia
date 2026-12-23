package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"pgregory.net/rapid"
)

// dumpOf is a database's schema shape, user_version and every row of every
// table, sorted, so two databases compare equal when they hold the same.
func dumpOf(t fatalT, dir string) string {
	t.Helper()
	db, err := sql.Open("sqlite", writerDSN(filepath.Join(dir, DBFile)))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	v, err := userVersion(db)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "user_version %d\n%s", v, schemaShape(t, db))
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var n string
		_ = rows.Scan(&n)
		tables = append(tables, n)
	}
	rows.Close()
	for _, tb := range tables {
		rs, err := db.Query(`SELECT * FROM "` + tb + `"`)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rs.Columns()
		var lines []string
		for rs.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rs.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			lines = append(lines, fmt.Sprintf("%v", vals))
		}
		rs.Close()
		slices.Sort(lines)
		fmt.Fprintf(&b, "rows %s %v: %s\n", tb, cols, strings.Join(lines, " | "))
	}
	return b.String()
}

func copyDB(t fatalT, from, to string) {
	b, err := os.ReadFile(filepath.Join(from, DBFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(to, DBFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// olderDatabase draws a database from before the current schema: the
// baseline with random apps, services and shares, a later column or table
// dropped, and an older user_version.
func olderDatabase(t *testing.T, rt *rapid.T, baseline string) string {
	dir := t.TempDir()
	copyDB(rt, baseline, dir)
	db, err := sql.Open("sqlite", writerDSN(filepath.Join(dir, DBFile)))
	if err != nil {
		rt.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	exec := func(q string, args ...any) {
		if _, err := db.Exec(q, args...); err != nil {
			rt.Fatal(q, err)
		}
	}
	strategy := rapid.SampledFrom([]string{"round_robin", "sequential"})
	provider := rapid.SampledFrom([]string{"openai", "elevenlabs", "serpapi"})
	nsvc := rapid.IntRange(0, 3).Draw(rt, "services")
	for i := 1; i <= nsvc; i++ {
		exec(`INSERT INTO services(id,slug,name,provider,base_url,auth_type,auth_name,strategy,cooldown_sec,max_attempts,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,1)`,
			i, fmt.Sprint("s", i), "S", provider.Draw(rt, "provider"), "https://x", "bearer", "Authorization", strategy.Draw(rt, "strategy"), 30, 3)
	}
	for i := 1; i <= rapid.IntRange(0, 3).Draw(rt, "apps"); i++ {
		exec(`INSERT INTO apps(id,name,token_hash,token_prefix,created_at) VALUES(?,?,?,?,1)`, i, fmt.Sprint("a", i), fmt.Sprint("H", i), "acn_x")
		if nsvc > 0 && rapid.Bool().Draw(rt, "share") {
			exec(`INSERT INTO shares(id,name,status,services,app_id,created_at) VALUES(?,?,'active',?,?,1)`, fmt.Sprint("sh", i), "to bob", `["s1"]`, i)
		}
	}
	for _, drop := range []string{`ALTER TABLE shares DROP COLUMN service_ids`, `ALTER TABLE keys DROP COLUMN last_ok_at`, `DROP TABLE app_tokens`} {
		if rapid.Bool().Draw(rt, drop) {
			exec(drop)
		}
	}
	exec(fmt.Sprintf(`PRAGMA user_version=%d`, rapid.SampledFrom([]int{0, baselineVersion}).Draw(rt, "version")))
	return dir
}

// TestPropFailedUpgradeChangesNothing: an upgrade that fails anywhere (a
// numbered step before or after its work, or a backfill a trigger aborts)
// leaves the database as it was: same version, schema and rows. Opened
// again without the failure, it ends where a clean upgrade from the same
// start ends.
func TestPropFailedUpgradeChangesNothing(t *testing.T) {
	baseline := t.TempDir()
	s, err := openBaseline(baseline)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	var runs atomic.Int32
	rapid.Check(t, func(rt *rapid.T) {
		if runs.Add(1) > 25 { // each case opens three databases
			return
		}
		dir := olderDatabase(t, rt, baseline)
		ref := t.TempDir()
		copyDB(rt, dir, ref)
		clean, err := Open(ref)
		if err != nil {
			rt.Fatalf("clean upgrade: %v", err)
		}
		clean.Close()
		want := dumpOf(rt, ref)

		steps := slices.Clone(migrations)
		trigger := ""
		if k := rapid.IntRange(0, len(steps)).Draw(rt, "failAt"); k < len(steps) {
			orig, after := steps[k].run, rapid.Bool().Draw(rt, "afterWork")
			steps[k].run = func(db *sql.DB) error {
				if after {
					if err := orig(db); err != nil {
						return err
					}
				}
				return errors.New("injected failure")
			}
		} else {
			table := rapid.SampledFrom([]string{"shares", "apps", "services", "meta"}).Draw(rt, "abortOn")
			trigger = `CREATE TRIGGER boom BEFORE UPDATE ON ` + table + ` BEGIN SELECT RAISE(ABORT,'simulated disk full'); END`
			db, err := sql.Open("sqlite", writerDSN(filepath.Join(dir, DBFile)))
			if err != nil {
				rt.Fatal(err)
			}
			_, err = db.Exec(trigger)
			db.Close()
			if err != nil {
				rt.Fatal(err)
			}
		}
		before := dumpOf(rt, dir)
		if s, err := open(dir, Options{}, steps); err == nil {
			s.Close()
			if trigger == "" {
				rt.Fatal("the upgrade with a failing step succeeded")
			}
		} else if after := dumpOf(rt, dir); after != before {
			rt.Fatalf("a failed upgrade (%v) changed the database:\n%s", err, diffLines(before, after))
		}
		if trigger != "" {
			db, err := sql.Open("sqlite", writerDSN(filepath.Join(dir, DBFile)))
			if err != nil {
				rt.Fatal(err)
			}
			_, err = db.Exec(`DROP TRIGGER boom`)
			db.Close()
			if err != nil {
				rt.Fatal(err)
			}
		}
		again, err := Open(dir)
		if err != nil {
			rt.Fatalf("upgrade after the failure: %v", err)
		}
		again.Close()
		if got := dumpOf(rt, dir); got != want {
			rt.Fatalf("retried upgrade differs from a clean one:\n%s", diffLines(want, got))
		}
	})
}

// TestPropBaselineIdempotent: the baseline (schema and migrate) run any
// number of times over a database it already brought up changes nothing.
func TestPropBaselineIdempotent(t *testing.T) {
	baseline := t.TempDir()
	s, err := openBaseline(baseline)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	var runs atomic.Int32
	rapid.Check(t, func(rt *rapid.T) {
		if runs.Add(1) > 25 {
			return
		}
		dir := olderDatabase(t, rt, baseline)
		s, err := openBaseline(dir)
		if err != nil {
			rt.Fatal(err)
		}
		s.Close()
		first := dumpOf(rt, dir)
		for range rapid.IntRange(1, 4).Draw(rt, "again") {
			s, err := openBaseline(dir)
			if err != nil {
				rt.Fatal(err)
			}
			if err := migrate(s.DB); err != nil {
				rt.Fatal(err)
			}
			s.Close()
		}
		if got := dumpOf(rt, dir); got != first {
			rt.Fatalf("running the baseline again changed the database:\n%s", diffLines(first, got))
		}
	})
}

// TestPropUpgradeCopyMatrix: an existing database below the latest version
// opened with MigrationBackup gets one private copy, at its own version
// and with its rows, before the upgrade; a new, current or newer one, or
// the option off, gets none, and a newer one is left byte for byte.
func TestPropUpgradeCopyMatrix(t *testing.T) {
	var runs atomic.Int32
	rapid.Check(t, func(rt *rapid.T) {
		if runs.Add(1) > 25 {
			return
		}
		latest := baselineVersion + len(migrations)
		dir := t.TempDir()
		from := rapid.IntRange(0, latest+1).Draw(rt, "from")
		empty := from == 0 && rapid.Bool().Draw(rt, "empty") // no database yet
		backup := rapid.Bool().Draw(rt, "backup")
		if !(from == 0 && empty) {
			k := min(max(from-baselineVersion, 0), len(migrations))
			s, err := open(dir, Options{}, migrations[:k])
			if err != nil {
				rt.Fatal(err)
			}
			addService(t, s)
			s.Close()
			db := rawDB(t, dir)
			if _, err := db.Exec(fmt.Sprintf(`PRAGMA user_version=%d`, from)); err != nil {
				rt.Fatal(err)
			}
			db.Close()
		}
		var raw []byte
		if from > latest {
			raw, _ = os.ReadFile(filepath.Join(dir, DBFile))
		}
		var before string
		if !(from == 0 && empty) {
			before = dumpOf(rt, dir)
		}
		s, err := OpenWith(dir, Options{MigrationBackup: backup})
		if from > latest {
			var tooNew *SchemaTooNewError
			if !errors.As(err, &tooNew) {
				rt.Fatalf("a newer database opened: %v", err)
			}
			if b, _ := os.ReadFile(filepath.Join(dir, DBFile)); string(b) != string(raw) {
				rt.Fatal("refusing a newer database changed its file")
			}
		} else if err != nil {
			rt.Fatal(err)
		} else {
			s.Close()
		}
		copies := upgradeCopies(t, dir)
		wantCopy := backup && !empty && max(from, baselineVersion) < latest
		if wantCopy != (len(copies) == 1) || len(copies) > 1 {
			rt.Fatalf("from v%d (empty %v, backup %v): copies %v", from, empty, backup, copies)
		}
		if !wantCopy {
			return
		}
		cp := filepath.Join(dir, copies[0])
		if fi, err := os.Stat(cp); err != nil || runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
			rt.Fatalf("copy mode %v %v", fi.Mode(), err)
		}
		cdir := t.TempDir()
		b, err := os.ReadFile(cp)
		if err != nil {
			rt.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cdir, DBFile), b, 0o600); err != nil {
			rt.Fatal(err)
		}
		if got := dumpOf(rt, cdir); got != before {
			rt.Fatalf("the copy is not the database as it was before the upgrade:\n%s", diffLines(before, got))
		}
	})
}
