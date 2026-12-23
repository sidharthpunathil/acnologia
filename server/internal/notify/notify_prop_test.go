package notify

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/sidharthpunathil/acnologia/server/internal/crypto"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
	"pgregory.net/rapid"
)

// fewChecks lowers rapid's check count for a property that runs servers
// and goroutines, unless -rapid.checks was given.
func fewChecks(t *testing.T, n int) {
	f := flag.Lookup("rapid.checks")
	if f == nil || f.Value.String() != f.DefValue {
		return
	}
	_ = f.Value.Set(strconv.Itoa(n))
	t.Cleanup(func() { _ = f.Value.Set(f.DefValue) })
}

// TestPropReceiverTextBounded: an error body becomes "" when it is empty
// or markup once whitespace is collapsed, and otherwise ": " and the
// collapsed text, cut to 160 runes plus an ellipsis, on one line of valid
// UTF-8.
func TestPropReceiverTextBounded(t *testing.T) {
	atoms := []string{"bad", "request", " ", "  ", "\n", "\r\n", "\t", "\u00a0", "\u2028", "<", "<html>", "é", "日本", "🙂", "\xff", "\xe2\x82", "no_team", strings.Repeat("x", 40)}
	rapid.Check(t, func(t *rapid.T) {
		body := strings.Join(rapid.SliceOfN(rapid.SampledFrom(atoms), 0, 30).Draw(t, "atoms"), "")
		if rapid.Bool().Draw(t, "long") {
			body += strings.Repeat(rapid.SampledFrom([]string{"a", "é", "🙂 "}).Draw(t, "fill"), rapid.IntRange(150, 170).Draw(t, "n"))
		}
		got := receiverText(rapid.SampledFrom([]string{"", "text/html", "application/json"}).Draw(t, "type"), []byte(body))
		collapsed := strings.Join(strings.Fields(strings.ToValidUTF8(body, "\uFFFD")), " ")
		if collapsed == "" || strings.HasPrefix(collapsed, "<") {
			if got != "" {
				t.Fatalf("receiverText(%q) = %q, want empty", body, got)
			}
			return
		}
		if !strings.HasPrefix(got, ": ") || !utf8.ValidString(got) || strings.ContainsAny(got, "\r\n\u2028\u0085") {
			t.Fatalf("receiverText(%q) = %q", body, got)
		}
		text := strings.TrimPrefix(got, ": ")
		if r := []rune(collapsed); len(r) > 160 {
			if text != string(r[:160])+"…" {
				t.Fatalf("receiverText(%q) = %q, want the first 160 runes and an ellipsis", body, got)
			}
		} else if text != collapsed {
			t.Fatalf("receiverText(%q) = %q, want %q", body, got, collapsed)
		}
	})
}

// propStore is one store for a whole property: opening one per check
// would spend the time budget on migrations.
func propStore(t *testing.T) (*store.Store, *crypto.Box) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	box, err := crypto.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	return st, box
}

// propNotifier is a fresh Notifier on st, with no webhooks left from an
// earlier check.
func propNotifier(t *rapid.T, st *store.Store, box *crypto.Box) *Notifier {
	hooks, err := st.ListWebhooks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hooks {
		if err := st.DeleteWebhook(context.Background(), h.ID); err != nil {
			t.Fatal(err)
		}
	}
	return New(st, box, &http.Client{})
}

func propHook(t *rapid.T, st *store.Store, box *crypto.Box, url string) *store.Webhook {
	ue, _ := box.Encrypt(url)
	h, err := st.CreateWebhook(context.Background(), &store.Webhook{Name: "p", URLEnc: ue, Format: "json", Active: true})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// keyOf is the key_id of a delivered JSON event.
func keyOf(r *http.Request) int64 {
	b, _ := io.ReadAll(r.Body)
	var e struct {
		KeyID int64 `json:"key_id"`
	}
	_ = json.Unmarshal(b, &e)
	return e.KeyID
}

// TestPropFailingHooksNeverDelayOthers: whatever mix of webhooks answer
// 500, answer 429 or hang (in whatever order they were made), every healthy
// webhook gets every event promptly and in the order emitted, and Run
// returns promptly once ctx ends, retry waits and hung requests included.
func TestPropFailingHooksNeverDelayOthers(t *testing.T) {
	fewChecks(t, 25)
	st, box := propStore(t)
	rapid.Check(t, func(t *rapid.T) {
		n := propNotifier(t, st, box)
		// A retry wait lasts until shutdown, standing in for 2s and 10s.
		n.sleep = func(ctx context.Context, _ time.Duration) error { <-ctx.Done(); return ctx.Err() }
		release := make(chan struct{})
		defer close(release)
		behaviours := rapid.SliceOfN(rapid.SampledFrom([]string{"ok", "500", "429", "hang"}), 1, 5).Draw(t, "hooks")
		if !slices.Contains(behaviours, "ok") {
			behaviours = append(behaviours, "ok")
		}
		var mu sync.Mutex
		got := map[int][]int64{}
		arrived := make(chan struct{}, 256)
		for i, b := range behaviours {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				k := keyOf(r)
				switch b {
				case "ok":
					mu.Lock()
					got[i] = append(got[i], k)
					mu.Unlock()
					arrived <- struct{}{}
				case "500":
					w.WriteHeader(500)
				case "429":
					w.WriteHeader(429)
				case "hang":
					select {
					case <-r.Context().Done():
					case <-release:
					}
				}
			}))
			defer srv.Close()
			propHook(t, st, box, srv.URL)
		}
		events := rapid.IntRange(1, 12).Draw(t, "events")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		ran := make(chan struct{})
		go func() { n.Run(ctx); close(ran) }()
		var want []int64
		for k := range events {
			n.Emit(Event{Type: KeyBanned, KeyID: int64(k + 1), Message: fmt.Sprintf("key %d banned", k+1)})
			want = append(want, int64(k+1))
		}
		healthy := 0
		for _, b := range behaviours {
			if b == "ok" {
				healthy++
			}
		}
		deadline := time.After(2 * time.Second)
		for range healthy * events {
			select {
			case <-arrived:
			case <-deadline:
				mu.Lock()
				defer mu.Unlock()
				t.Fatalf("hooks %v: healthy hooks got %v of events %v while others failed", behaviours, got, want)
			}
		}
		mu.Lock()
		for i, b := range behaviours {
			if b == "ok" && !slices.Equal(got[i], want) {
				mu.Unlock()
				t.Fatalf("hooks %v: hook %d saw %v, want %v in order", behaviours, i, got[i], want)
			}
		}
		mu.Unlock()
		cancel()
		select {
		case <-ran:
		case <-time.After(time.Second):
			t.Fatalf("hooks %v: Run did not return after cancel", behaviours)
		}
	})
}

// TestPropDeliveriesOnlyToLiveHooks: across any sequence of events and
// webhook changes (create, delete, turn off, turn back on, and a new
// webhook taking a deleted one's id), a webhook gets an event only when it
// was live and on when Run took the event, and a webhook that is gone or
// off by the next event gets nothing more: the events its worker still
// held, and the one it was stuck on, are dropped.
//
// Webhooks either answer at once or stall until the end of the run; the
// model is what each webhook must have received once the stalls end.
func TestPropDeliveriesOnlyToLiveHooks(t *testing.T) {
	fewChecks(t, 20)
	st, box := propStore(t)
	type hook struct {
		id       int64
		row      *store.Webhook
		stall    bool
		live     bool // exists and active in the store
		worker   bool // the model's Run has a worker for it
		stuck    bool // its worker is stalled on a request
		queued   []int64
		want     []int64
		mu       sync.Mutex
		got      []int64
		arrived  chan int64
		released chan struct{}
	}
	rapid.Check(t, func(t *rapid.T) {
		n := propNotifier(t, st, box)
		n.sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
		var hooks []*hook
		var servers []*httptest.Server
		defer func() {
			for _, h := range hooks {
				select {
				case <-h.released:
				default:
					close(h.released)
				}
			}
			for _, s := range servers {
				s.Close()
			}
		}()
		add := func(stall bool) *hook {
			h := &hook{stall: stall, live: true, arrived: make(chan int64, 256), released: make(chan struct{})}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				k := keyOf(r)
				h.mu.Lock()
				h.got = append(h.got, k)
				h.mu.Unlock()
				h.arrived <- k
				if h.stall {
					select {
					case <-r.Context().Done():
					case <-h.released:
					}
				}
			}))
			servers = append(servers, srv)
			h.row = propHook(t, st, box, srv.URL)
			h.id = h.row.ID
			hooks = append(hooks, h)
			return h
		}
		add(false) // a sentinel that is always on and always answers
		add(rapid.IntRange(0, 3).Draw(t, "first_answers") > 0)
		ctx, cancel := context.WithCancel(context.Background())
		ran := make(chan struct{})
		go func() { n.Run(ctx); close(ran) }()
		defer func() {
			cancel()
			<-ran
		}()
		await := func(h *hook, k int64, what string) {
			select {
			case got := <-h.arrived:
				if got != k {
					t.Fatalf("%s: hook %d got event %d, want %d", what, h.id, got, k)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("%s: hook %d never got event %d", what, h.id, k)
			}
		}

		var key int64
		for range rapid.IntRange(1, 16).Draw(t, "ops") {
			var subjects []*hook
			for _, h := range hooks[1:] {
				if h.row != nil {
					subjects = append(subjects, h)
				}
			}
			// Events half the time, so workers hold queued events when
			// their webhook changes.
			op := rapid.SampledFrom([]int{0, 0, 0, 0, 1, 2, 3, 4}).Draw(t, "op")
			if op > 0 && op < 4 && len(subjects) == 0 {
				op = 4
			}
			switch op {
			case 0: // an event
				key++
				n.Emit(Event{Type: KeyBanned, KeyID: key, Message: fmt.Sprintf("key %d banned", key)})
				var expect []*hook
				for _, h := range hooks {
					if !h.live {
						h.worker, h.stuck, h.queued = false, false, nil // stopGone
						continue
					}
					h.worker = true
					if h.stuck {
						h.queued = append(h.queued, key)
						continue
					}
					h.want = append(h.want, key)
					h.stuck = h.stall
					expect = append(expect, h)
				}
				// The sentinel's copy shows Run has read the list; the
				// others that take it at once must show it too.
				for _, h := range expect {
					await(h, key, "event")
				}
			case 1, 2, 3: // delete, turn off, turn on
				h := rapid.SampledFrom(subjects).Draw(t, "hook")
				var err error
				switch op {
				case 1:
					err = st.DeleteWebhook(context.Background(), h.id)
					h.row, h.live = nil, false
				case 2, 3:
					h.row.Active = op == 3
					err = st.UpdateWebhook(context.Background(), h.row)
					h.live = h.row.Active
				}
				if err != nil {
					t.Fatal(err)
				}
				n.Invalidate()
			case 4:
				add(rapid.Bool().Draw(t, "stall"))
				n.Invalidate()
			}
		}
		// End the stalls: a worker still running (no event has been taken
		// since its webhook went) finishes its request and delivers what it
		// held; a stopped one delivers nothing more.
		for _, h := range hooks {
			close(h.released)
			if h.worker {
				h.want = append(h.want, h.queued...)
			}
		}
		time.Sleep(20 * time.Millisecond)
		for _, h := range hooks {
			h.mu.Lock()
			deadline := time.Now().Add(2 * time.Second)
			for len(h.got) < len(h.want) && time.Now().Before(deadline) {
				h.mu.Unlock()
				time.Sleep(5 * time.Millisecond)
				h.mu.Lock()
			}
			got := slices.Clone(h.got)
			h.mu.Unlock()
			if !slices.Equal(got, h.want) {
				t.Fatalf("hook %d (stall %v, live %v): got events %v, want %v", h.id, h.stall, h.live, got, h.want)
			}
		}
	})
}
