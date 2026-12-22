package store

import (
	"context"
	"testing"

	"pgregory.net/rapid"
)

// Jobs run in the server process, so after a restart none is queued or
// running: whatever the last stop cut off is failed, and finished jobs stay
// as they were. A second start right after changes nothing.
func TestPropNoJobOutlivesRestart(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		dir := t.TempDir()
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
