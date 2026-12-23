package worker

import (
	"context"
	"flag"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sidharthpunathil/acnologia/server/internal/crypto"
	"github.com/sidharthpunathil/acnologia/server/internal/pool"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
	"pgregory.net/rapid"
)

// TestPropWorkerRunJoinsLoops: with any mix of the optional loops on (peer
// sync, refresh, sharing), callbacks that keep working for a while after
// ctx ends, and a cancel at any moment, Run returns only once no callback
// it started is still running.
func TestPropWorkerRunJoinsLoops(t *testing.T) {
	if f := flag.Lookup("rapid.checks"); f != nil && f.Value.String() == f.DefValue {
		_ = f.Value.Set("30")
		t.Cleanup(func() { _ = f.Value.Set(f.DefValue) })
	}
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	box, err := crypto.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	rapid.Check(t, func(t *rapid.T) {
		var running, calls atomic.Int32
		// slow stands in for a pass still writing when shutdown starts:
		// it runs on for d, after ctx ends when wait is set.
		slow := func(d time.Duration, wait bool) func(context.Context) {
			return func(ctx context.Context) {
				running.Add(1)
				calls.Add(1)
				if wait {
					<-ctx.Done()
				}
				time.Sleep(d)
				running.Add(-1)
			}
		}
		ms := func(label string) time.Duration {
			return time.Duration(rapid.IntRange(0, 40).Draw(t, label)) * time.Millisecond
		}
		w := &Worker{Store: st, Pool: pool.New(st, box)}
		if rapid.Bool().Draw(t, "peers") {
			w.Peers, w.PeerInterval = peersFunc(slow(ms("peers_ms"), rapid.Bool().Draw(t, "peers_waits"))), time.Duration(rapid.IntRange(1, 20).Draw(t, "peer_interval_ms"))*time.Millisecond
		}
		if rapid.Bool().Draw(t, "refresh") {
			w.Refresh = tickFunc(slow(ms("refresh_ms"), rapid.Bool().Draw(t, "refresh_waits")))
		}
		if rapid.Bool().Draw(t, "sharing") {
			w.Sharing = tickFunc(slow(ms("sharing_ms"), rapid.Bool().Draw(t, "sharing_waits")))
		}
		cancelAfter := ms("cancel_after_ms")
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { w.Run(ctx); close(done) }()
		time.Sleep(cancelAfter)
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("Run did not return after cancel")
		}
		if n := running.Load(); n != 0 {
			t.Fatalf("Run returned with %d of %d callbacks still running", n, calls.Load())
		}
	})
}
