package store

import (
	"fmt"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// A group write job is all or nothing, alone or in a batch: a job reported
// failed left none of its rows, and a job reported done left all of them.
func TestPropGroupWriteJobAtomic(t *testing.T) {
	t.Parallel()
	s := openTest(t)
	if _, err := s.DB.Exec(`CREATE TABLE gw(job INTEGER NOT NULL, n INTEGER NOT NULL, v TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	const ins = `INSERT INTO gw(job,n,v) VALUES(?,?,?)`
	next := 0
	rapid.Check(t, func(rt *rapid.T) {
		type spec struct {
			id, stmts, fail int // fail is the failing statement, -1 for none
		}
		var specs []spec
		var jobs []*wjob
		for range rapid.IntRange(1, 12).Draw(rt, "jobs") {
			next++
			sp := spec{id: next, stmts: rapid.IntRange(1, 4).Draw(rt, "stmts"), fail: -1}
			if rapid.Bool().Draw(rt, "fails") {
				sp.fail = rapid.IntRange(0, sp.stmts-1).Draw(rt, "at")
			}
			j := &wjob{}
			for i := range sp.stmts {
				var v any = "x"
				if i == sp.fail {
					v = nil // NOT NULL
				}
				j.stmts = append(j.stmts, wstmt{ins, []any{sp.id, i, v}})
			}
			specs = append(specs, sp)
			jobs = append(jobs, j)
		}
		// Cut the jobs into batches; a batch of one runs on the direct path.
		for rest := jobs; len(rest) > 0; {
			n := rapid.IntRange(1, len(rest)).Draw(rt, "batch")
			s.gw.run(rest[:n])
			rest = rest[n:]
		}
		for i, sp := range specs {
			var rows int
			if err := s.DB.QueryRow(`SELECT COUNT(*) FROM gw WHERE job=?`, sp.id).Scan(&rows); err != nil {
				rt.Fatal(err)
			}
			failed := jobs[i].err != nil
			if failed != (sp.fail >= 0) {
				rt.Fatalf("job %d with %d statements, failing at %d, reported err %v", sp.id, sp.stmts, sp.fail, jobs[i].err)
			}
			if failed && rows != 0 {
				rt.Fatalf("job %d failed at statement %d and left %d of its %d rows", sp.id, sp.fail, rows, sp.stmts)
			}
			if !failed && rows != sp.stmts {
				rt.Fatalf("job %d succeeded with %d of its %d rows", sp.id, rows, sp.stmts)
			}
		}
	})
}

// A batch whose transaction SQLite rolls back whole (a full disk, here a
// page limit) still reports each job truthfully: a job's error is nil
// exactly when its writes are in the database afterwards, wherever the
// failing job sits in the batch and whatever else fails with it.
func TestPropGroupWriteOutcomeMatchesDisk(t *testing.T) {
	s := openTest(t)
	if _, err := s.DB.Exec(`CREATE TABLE gwd(id INTEGER PRIMARY KEY, v BLOB)`); err != nil {
		t.Fatal(err)
	}
	gen := 0
	rapid.Check(t, func(rt *rapid.T) {
		gen++
		if _, err := s.DB.Exec(`PRAGMA max_page_count=1073741823`); err != nil {
			rt.Fatal(err)
		}
		if _, err := s.DB.Exec(`DELETE FROM gwd; INSERT INTO gwd(id,v) VALUES(1,'a'),(2,'a'),(3,'a'),(4,'a'),(5,'a'),(6,'a'),(7,'a'),(8,'a')`); err != nil {
			rt.Fatal(err)
		}
		n := rapid.IntRange(1, 8).Draw(rt, "jobs")
		full := -1
		if rapid.IntRange(0, 3).Draw(rt, "fills") > 0 {
			full = rapid.SampledFrom([]int{0, n / 2, n - 1}).Draw(rt, "fullAt")
		}
		dup := -1
		if rapid.Bool().Draw(rt, "dup") {
			dup = rapid.IntRange(0, n-1).Draw(rt, "dupAt")
		}
		var pages, free, size int
		for q, v := range map[string]*int{`PRAGMA page_count`: &pages, `PRAGMA freelist_count`: &free, `PRAGMA page_size`: &size} {
			if err := s.DB.QueryRow(q).Scan(v); err != nil {
				rt.Fatal(err)
			}
		}
		blob := strings.Repeat("x", (free+64)*size)
		type check struct {
			q    string
			args []any
		}
		jobs := make([]*wjob, n)
		checks := make([]check, n)
		for i := range jobs {
			val := fmt.Sprintf("g%d-j%d", gen, i)
			switch {
			case i == full:
				jobs[i] = &wjob{stmts: []wstmt{{`INSERT INTO gwd(id,v) VALUES(?,?)`, []any{100 + i, blob}}}}
				checks[i] = check{`SELECT COUNT(*) FROM gwd WHERE id=?`, []any{100 + i}}
			case i == dup:
				// A statement error: rolls back to the job's savepoint only.
				jobs[i] = &wjob{stmts: []wstmt{{`UPDATE gwd SET v=? WHERE id=?`, []any{val, i + 1}}, {`INSERT INTO gwd(id,v) VALUES(1,'dup')`, nil}}}
				checks[i] = check{`SELECT COUNT(*) FROM gwd WHERE id=? AND v=?`, []any{i + 1, val}}
			default:
				jobs[i] = &wjob{stmts: []wstmt{{`UPDATE gwd SET v=? WHERE id=?`, []any{val, i + 1}}}}
				checks[i] = check{`SELECT COUNT(*) FROM gwd WHERE id=? AND v=?`, []any{i + 1, val}}
			}
		}
		if _, err := s.DB.Exec(`PRAGMA max_page_count=` + itoa(pages)); err != nil {
			rt.Fatal(err)
		}
		s.gw.run(jobs)
		if _, err := s.DB.Exec(`PRAGMA max_page_count=1073741823`); err != nil {
			rt.Fatal(err)
		}
		for i, j := range jobs {
			var c int
			if err := s.DB.QueryRow(checks[i].q, checks[i].args...).Scan(&c); err != nil {
				rt.Fatal(err)
			}
			if (j.err == nil) != (c == 1) {
				rt.Fatalf("job %d of %d (disk full at %d, duplicate at %d): reported err %v, persisted %v", i, n, full, dup, j.err, c == 1)
			}
			if i == full || i == dup {
				if j.err == nil {
					rt.Fatalf("job %d should have failed", i)
				}
			}
		}
	})
}
