package redact

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// A scrub that starts after Invalidate returned never lets through a secret
// added before that Invalidate, even while another scrub's reload (begun
// before the secret was added, or after) is still running. Run with -race.
func TestPropRedactorReloadSeesInvalidated(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		adds := rapid.IntRange(1, 4).Draw(t, "adds")
		readers := rapid.IntRange(1, 4).Draw(t, "readers")
		delay := time.Duration(rapid.IntRange(0, 1500).Draw(t, "delay_us")) * time.Microsecond
		var mu sync.Mutex
		var stored []string
		r := New(func(context.Context) ([]string, error) {
			mu.Lock()
			snap := append([]string(nil), stored...)
			mu.Unlock()
			time.Sleep(delay) // a slow decrypt of the pool
			return snap, nil
		})
		secret := func(i int) string { return fmt.Sprintf("newsecret-%d-bbbb", i) }
		var committed atomic.Int32 // secrets added and invalidated
		var wg sync.WaitGroup
		errs := make(chan string, readers*64)
		stop := make(chan struct{})
		for range readers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					n := int(committed.Load())
					var text strings.Builder
					for i := range n {
						text.WriteString("event detail: " + secret(i) + "\n")
					}
					out := r.String(context.Background(), text.String())
					for i := range n {
						if strings.Contains(out, secret(i)) {
							errs <- fmt.Sprintf("secret %d of %d left after its Invalidate: %q", i, n, out)
							return
						}
					}
				}
			}()
		}
		for i := range adds {
			mu.Lock()
			stored = append(stored, secret(i))
			mu.Unlock()
			r.Invalidate()
			committed.Add(1)
			time.Sleep(delay / 2)
		}
		time.Sleep(delay)
		close(stop)
		wg.Wait()
		close(errs)
		for e := range errs {
			t.Fatal(e)
		}
	})
}
