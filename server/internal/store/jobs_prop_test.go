package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"pgregory.net/rapid"
)

// Jobs run in the server process, so after a restart none is queued or
// running: whatever the last stop cut off is failed, and finished jobs stay
// as they were. A second start right after changes nothing.
func TestPropNoJobOutlivesRestart(t *testing.T) {
	t.Parallel()
	tmpl := templateDir(t)
	rapid.Check(t, func(rt *rapid.T) {
		dir := freshCopy(t, rt, tmpl)
		s, err := Open(dir)
		if err != nil {
			rt.Fatal(err)
		}
		ctx := context.Background()
		states := rapid.SliceOfN(rapid.SampledFrom([]string{JobQueued, JobRunning, JobDone, JobFailed}), 0, 8).Draw(rt, "states")
		ids := make([]int64, len(states))
		for i, st := range states {
			j, err := s.CreateJob(ctx, "check_keys", "svc", 0, "", "api")
			if err != nil {
				rt.Fatal(err)
			}
			ids[i] = j.ID
			switch st {
			case JobRunning:
				err = s.StartJob(ctx, j.ID)
			case JobDone:
				_, err = s.FinishJob(ctx, j.ID, []byte(`{}`), "")
			case JobFailed:
				_, err = s.FinishJob(ctx, j.ID, nil, "boom")
			}
			if err != nil {
				rt.Fatal(err)
			}
		}
		s.Close()
		restarts := rapid.IntRange(1, 2).Draw(rt, "restarts")
		for i := range restarts {
			if s, err = Open(dir); err != nil {
				rt.Fatal(err)
			}
			if i < restarts-1 {
				s.Close()
			}
		}
		defer s.Close()
		for i, id := range ids {
			j, err := s.GetJob(ctx, id)
			if err != nil {
				rt.Fatal(err)
			}
			want := states[i]
			if want == JobQueued || want == JobRunning {
				want = JobFailed
			}
			if j.Status != want {
				rt.Fatalf("job %d left %s at the stop is %s after a restart, want %s", id, states[i], j.Status, want)
			}
			if a, err := s.ActiveJob(ctx, "check_keys", "svc"); err == nil {
				rt.Fatalf("job %d is still active after a restart: %s", a.ID, a.Status)
			}
		}
	})
}

// templateDir is a data dir with an up to date, empty database, made once
// per test; freshCopy copies it so each property check starts from a new
// database without running every migration again.
func templateDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return dir
}

func freshCopy(t *testing.T, ft fatalT, template string) string {
	dir := t.TempDir()
	b, err := os.ReadFile(filepath.Join(template, DBFile))
	if err != nil {
		ft.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, DBFile), b, 0o600); err != nil {
		ft.Fatal(err)
	}
	return dir
}
