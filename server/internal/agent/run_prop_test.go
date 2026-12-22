package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"pgregory.net/rapid"

	"github.com/sidharthpunathil/acnologia/server/internal/catalog"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// runEdges is the run state machine: the statuses each status may move to.
var runEdges = map[string][]string{
	"queued":       {"running", "cancelled", "failed"},
	"running":      {"testing", "needs_review", "publishing", "failed", "cancelled"},
	"testing":      {"running", "needs_review", "publishing", "failed", "cancelled"},
	"needs_review": {"publishing"},
	"publishing":   {"published", "needs_review", "failed"},
}

// reachable reports whether one step can take a run from one status to
// another through runEdges (a step such as finish passes through several).
func reachable(from, to string) bool {
	seen := map[string]bool{from: true}
	next := []string{from}
	for len(next) > 0 {
		cur := next[0]
		next = next[1:]
		for _, n := range runEdges[cur] {
			if n == to {
				return true
			}
			if !seen[n] {
				seen[n] = true
				next = append(next, n)
			}
		}
	}
	return false
}

type runHarness struct {
	a    *Agent
	base json.RawMessage
	seq  atomic.Int64
}

func newRunHarness(t *testing.T) *runHarness {
	a := newTestAgent(t)
	p, err := a.Store.GetProvider(context.Background(), "serpapi")
	if err != nil {
		t.Fatal(err)
	}
	return &runHarness{a: a, base: p.Spec}
}

// queue adds a create run with test keys, as Submit does, and its draft.
func (h *runHarness) queue(t *rapid.T, slug string, auto bool) (*store.AgentRun, *draft) {
	enc, _ := h.a.Box.Encrypt("sk-test-1")
	all, _ := json.Marshal([]string{"sk-test-1", "sk-test-2"})
	encAll, _ := h.a.Box.Encrypt(string(all))
	run, err := h.a.Store.CreateRun(context.Background(), &store.AgentRun{Kind: "create_provider", Status: "queued", Title: slug,
		Input:      store.AgentInput{AutoPublish: auto, CreateService: true, HasTestKey: true, TestKeyCount: 2},
		TestKeyEnc: enc, TestKeysEnc: encAll, CreatedBy: "root@x.io"})
	if err != nil {
		t.Fatal(err)
	}
	d := &draft{Input: catalog.Input{Slug: slug, Name: "Acme " + slug, Category: "Search", Spec: h.base}}
	return run, d
}

// finish is what execute does once the agent accepted a draft.
func (h *runHarness) finish(run *store.AgentRun, d *draft) {
	s := &runState{run: run, accepted: d, summary: "done"}
	h.a.finish(context.Background(), s)
	h.a.endRun(run.ID, s)
}

func (h *runHarness) published(t *rapid.T, id int64) int {
	var n int
	if err := h.a.Store.DB.QueryRow(`SELECT COUNT(*) FROM provider_versions WHERE note LIKE ?`, fmt.Sprintf("%% (run %d)", id)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// check holds the run invariants: every status change follows runEdges,
// the live check key exists only while the agent works, the test keys only
// until the run ends (or while it waits for review), a cancelled or failed
// run published nothing, and a create run never wrote over a provider.
func (h *runHarness) check(t *rapid.T, prev map[int64]string) {
	ctx := context.Background()
	for id, was := range prev {
		r, err := h.a.Store.GetRun(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if r.Status != was && !reachable(was, r.Status) {
			t.Fatalf("run %d moved %s -> %s", id, was, r.Status)
		}
		working := r.Status == "queued" || r.Status == "running" || r.Status == "testing"
		if r.TestKeyEnc != nil && !working {
			t.Fatalf("run %d is %s with its live check key", id, r.Status)
		}
		if r.TestKeysEnc != nil && !working && r.Status != "needs_review" && r.Status != "publishing" {
			t.Fatalf("run %d is %s with its test keys", id, r.Status)
		}
		if (r.Status == "cancelled" || r.Status == "failed") && h.published(t, id) > 0 {
			t.Fatalf("run %d is %s but published a provider", id, r.Status)
		}
		prev[id] = r.Status
	}
	var over int
	_ = h.a.Store.DB.QueryRow(`SELECT COUNT(*) FROM provider_versions WHERE note LIKE 'built by AI (run %' AND version>1`).Scan(&over)
	if over > 0 {
		t.Fatalf("a create run wrote over an existing provider")
	}
}

// TestPropAgentRunStateMachine: random interleavings of the run steps
// (start, submit, finish, fail, cancel, publish, restart, a crash while
// publishing, and cancel racing finish) keep the run invariants.
func TestPropAgentRunStateMachine(t *testing.T) {
	h := newRunHarness(t)
	ctx := context.Background()
	rapid.Check(t, func(t *rapid.T) {
		prefix := fmt.Sprintf("acme%d", h.seq.Add(1))
		prev := map[int64]string{}
		runs := map[int64]*store.AgentRun{}
		drafts := map[int64]*draft{}
		var ids []int64
		for range rapid.IntRange(1, 12).Draw(t, "steps") {
			op := rapid.IntRange(0, 9).Draw(t, "op")
			if op == 0 || len(ids) == 0 {
				slug := prefix + "-" + rapid.SampledFrom([]string{"a", "b"}).Draw(t, "slug")
				run, d := h.queue(t, slug, rapid.Bool().Draw(t, "auto"))
				runs[run.ID], drafts[run.ID], prev[run.ID] = run, d, "queued"
				ids = append(ids, run.ID)
				h.check(t, prev)
				continue
			}
			id := rapid.SampledFrom(ids).Draw(t, "run")
			run, d := runs[id], drafts[id]
			switch op {
			case 1: // execute starts
				_, _ = h.a.Store.ClaimRun(ctx, id, "queued", "running")
			case 2: // submit_provider
				st := "testing"
				_, _ = h.a.Store.UpdateRunFrom(ctx, id, runWorking, prStatus(&st))
			case 3:
				h.finish(run, d)
			case 4:
				h.a.fail(ctx, id, "boom")
				h.a.endRun(id, &runState{run: run})
			case 5:
				_ = h.a.Cancel(ctx, id)
			case 6:
				_, _ = h.a.PublishDraft(ctx, id, "root@x.io")
			case 7: // restart
				_ = h.a.Boot(ctx)
			case 8: // the server stops while publishing
				if ok, _ := h.a.Store.ClaimRun(ctx, id, "needs_review", "publishing"); ok {
					h.check(t, prev)
					_ = h.a.Boot(ctx)
				}
			case 9: // cancel racing the end of the run
				var wg sync.WaitGroup
				wg.Add(2)
				go func() { defer wg.Done(); _ = h.a.Cancel(ctx, id) }()
				go func() { defer wg.Done(); h.finish(run, d) }()
				wg.Wait()
			}
			h.check(t, prev)
		}
	})
}

// TestPropAgentCreateNeverOverwrites: create runs for one slug published at
// once: exactly one publishes, the rest are refused and wait for review.
func TestPropAgentCreateNeverOverwrites(t *testing.T) {
	h := newRunHarness(t)
	ctx := context.Background()
	rapid.Check(t, func(t *rapid.T) {
		slug := fmt.Sprintf("dup%d", h.seq.Add(1))
		n := rapid.IntRange(2, 3).Draw(t, "runs")
		var ids []int64
		for range n {
			run, d := h.queue(t, slug, false)
			// Waiting for review with its draft, as finish leaves it.
			raw, _ := json.Marshal(d)
			if _, err := h.a.Store.DB.Exec(`UPDATE agent_runs SET status='needs_review', draft=?, test_key_enc=NULL WHERE id=?`, string(raw), run.ID); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, run.ID)
		}
		var wg sync.WaitGroup
		var okN atomic.Int32
		for _, id := range ids {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := h.a.PublishDraft(ctx, id, "root@x.io"); err == nil {
					okN.Add(1)
				} else if !strings.Contains(err.Error(), "taken") {
					t.Errorf("publish: %v", err)
				}
			}()
		}
		wg.Wait()
		if okN.Load() != 1 {
			t.Fatalf("%d of %d publishes succeeded", okN.Load(), n)
		}
		vs, _ := h.a.Store.ProviderVersions(ctx, slug)
		if len(vs) != 1 {
			t.Fatalf("%d versions of %s", len(vs), slug)
		}
		svs, _ := h.a.Store.ListServices(ctx)
		made := 0
		for _, sv := range svs {
			if sv.Provider == slug {
				made++
			}
		}
		if made != 1 {
			t.Fatalf("%d services made for %s", made, slug)
		}
	})
}
