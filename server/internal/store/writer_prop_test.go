package store

import (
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
