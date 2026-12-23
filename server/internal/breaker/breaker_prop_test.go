package breaker

import (
	"runtime"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// TestPropBreakerNotifiesInOrder: with Failure, Success, Reset and probes
// racing on one service under changing thresholds, the notifications
// alternate starting with down, the last one matches the final state, and
// the failures counted never exceed the threshold (run with -race).
func TestPropBreakerNotifiesInOrder(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		s := New()
		s.Spacing = 0
		var mu sync.Mutex
		var got []bool
		s.OnChange = func(_ int64, down bool, _ string) {
			runtime.Gosched()
			mu.Lock()
			got = append(got, down)
			mu.Unlock()
		}
		cfgOf := func(th int) Settings { return Settings{Threshold: th, Window: time.Hour, Reset: 0} }
		type op struct{ kind, app, threshold int }
		gen := rapid.Custom(func(t *rapid.T) op {
			return op{rapid.IntRange(0, 4).Draw(t, "kind"), rapid.IntRange(1, 2).Draw(t, "app"), rapid.IntRange(1, 4).Draw(t, "threshold")}
		})
		workers := rapid.SliceOfN(rapid.SliceOfN(gen, 1, 12), 1, 4).Draw(t, "workers")
		last := 4
		var wg sync.WaitGroup
		for _, ops := range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for _, o := range ops {
					c := cfgOf(o.threshold)
					switch o.kind {
					case 0, 1:
						s.Failure(1, int64(o.app), c, "503")
					case 2:
						s.Success(1)
					case 3:
						s.Reset(1)
					case 4:
						if ok, _ := s.Allow(1, int64(o.app), c); ok {
							s.Abort(1, int64(o.app))
						}
					}
					runtime.Gosched()
				}
			}()
		}
		wg.Wait()
		for _, ops := range workers {
			last = min(last, ops[len(ops)-1].threshold)
		}
		st := s.Status(1, cfgOf(last))
		for i, down := range got {
			if down != (i%2 == 0) {
				t.Fatalf("notifications %v do not alternate from down", got)
			}
		}
		if down := st.State != Closed; down != (len(got) > 0 && got[len(got)-1]) {
			t.Fatalf("state %s, notifications %v", st.State, got)
		}
		if st.Failures > last {
			t.Fatalf("%d failures counted, threshold %d", st.Failures, last)
		}
	})
}

// TestPropBreakerFailuresWithinThreshold: one caller lowering the
// threshold between failures never sees more failures than it.
func TestPropBreakerFailuresWithinThreshold(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		s := New()
		s.Spacing = 0
		var th int
		for _, x := range rapid.SliceOfN(rapid.IntRange(1, 6), 1, 20).Draw(t, "thresholds") {
			th = x
			c := Settings{Threshold: th, Window: time.Hour, Reset: time.Hour}
			s.Failure(1, 1, c, "503")
			if st := s.Status(1, c); st.Failures > th {
				t.Fatalf("%d failures counted, threshold %d", st.Failures, th)
			}
			if rapid.Bool().Draw(t, "reset") {
				s.Reset(1)
			}
		}
	})
}
