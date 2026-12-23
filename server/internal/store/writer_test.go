package store

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// holdWriter takes the one writer connection, so group writes queue up
// behind it until release is called.
func holdWriter(t *testing.T, s *Store) (release func()) {
	t.Helper()
	tx, err := s.DB.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	// BEGIN is deferred; a write makes it hold the write lock too.
	if _, err := tx.Exec(`INSERT INTO meta(k,v) VALUES('hold','1') ON CONFLICT(k) DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	return func() { _ = tx.Rollback() }
}

// waitPending waits until a leader runs and n jobs in all have been written
// and not finished. It counts the leader's batch as well as the queue: how
// many jobs the leader took before it blocked on the writer depends on
// scheduling, so the queue alone is not a reliable count.
func waitPending(t *testing.T, g *groupWriter, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		g.mu.Lock()
		p, lead := g.pending, g.leading
		g.mu.Unlock()
		if lead && p >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d jobs pending (leading %v), want %d", p, lead, n)
		}
		time.Sleep(time.Millisecond)
	}
}

func testService(t *testing.T, s *Store) *Service {
	t.Helper()
	svc, err := s.CreateService(context.Background(), &Service{Slug: "svc", Name: "Svc", Provider: "custom", BaseURL: "http://127.0.0.1:1",
		AuthType: "bearer", AuthName: "Authorization", Strategy: "round_robin", CooldownSec: 30, MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func testKey(t *testing.T, s *Store, svc *Service, fp string, hidden bool) *Key {
	t.Helper()
	k, err := s.CreateKey(context.Background(), NewKey{ServiceID: svc.ID, Label: fp, SecretEnc: []byte("x"), SecretFP: fp, Hint: "...",
		Tier: "primary", Weight: 1, Priority: 100, Hidden: hidden})
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// N concurrent usage records, some with a cancelled context as when the
// client hangs up, all count.
func TestRecordAppUsageConcurrentExact(t *testing.T) {
	t.Parallel()
	s := openTest(t)
	ctx := context.Background()
	a, err := s.CreateApp(ctx, &App{Name: "a", Mode: "both", Active: true}, "h")
	if err != nil {
		t.Fatal(err)
	}
	gone, cancel := context.WithCancel(ctx)
	cancel()
	const n = 300
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c := ctx
			if i%3 == 0 {
				c = gone
			}
			errs <- s.RecordAppUsage(c, a.ID, 0.001, false)
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	u, err := s.GetAppUsage(ctx, a.ID, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if u.TodayRequests != n {
		t.Fatalf("recorded %d requests, want %d", u.TodayRequests, n)
	}
}

// A job that fails inside a group transaction rolls back only itself.
func TestGroupBatchIsolatesFailures(t *testing.T) {
	t.Parallel()
	s := openTest(t)
	if err := s.SetMeta(context.Background(), "taken", "x"); err != nil {
		t.Fatal(err)
	}
	release := holdWriter(t, s)
	var wg sync.WaitGroup
	results := make([]error, 12)
	job := func(i int) {
		defer wg.Done()
		k := "k" + itoa(i)
		if i == 5 {
			k = "taken" // a plain INSERT of an existing key fails
		}
		results[i] = s.gw.write(wstmt{`INSERT INTO meta(k,v) VALUES(?, 'v')`, []any{k}})
	}
	wg.Add(1)
	go job(0) // the leader, waiting for the writer
	waitPending(t, s.gw, 1)
	for i := 1; i < len(results); i++ {
		wg.Add(1)
		go job(i)
	}
	waitPending(t, s.gw, len(results))
	release()
	wg.Wait()
	for i, err := range results {
		var v string
		got := s.DB.QueryRow(`SELECT v FROM meta WHERE k=?`, "k"+itoa(i)).Scan(&v)
		if i == 5 {
			if err == nil {
				t.Fatal("the failing job reported no error")
			}
			continue
		}
		if err != nil || got != nil {
			t.Fatalf("job %d: err %v, row %v", i, err, got)
		}
	}
}

// When a job's error makes SQLite roll back the whole group transaction (a
// full disk here, through max_page_count), every caller is told what
// happened to its own write: the jobs before it were rolled back and fail,
// and the jobs after it run on their own and succeed.
func TestGroupBatchWholeRollback(t *testing.T) {
	t.Parallel()
	s := openTest(t)
	if _, err := s.DB.Exec(`CREATE TABLE t(id INTEGER PRIMARY KEY, v BLOB)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO t(id,v) VALUES(1,'a'),(3,'c')`); err != nil {
		t.Fatal(err)
	}
	var pages int
	if err := s.DB.QueryRow(`PRAGMA page_count`).Scan(&pages); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`PRAGMA max_page_count=` + itoa(pages)); err != nil {
		t.Fatal(err)
	}
	jobs := []*wjob{
		{stmts: []wstmt{{`UPDATE t SET v='A' WHERE id=1`, nil}}},
		{stmts: []wstmt{{`INSERT INTO t(id,v) VALUES(2,?)`, []any{strings.Repeat("x", 200000)}}}},
		{stmts: []wstmt{{`UPDATE t SET v='C' WHERE id=3`, nil}}},
	}
	s.gw.run(jobs)
	var v1, v3 string
	_ = s.DB.QueryRow(`SELECT v FROM t WHERE id=1`).Scan(&v1)
	_ = s.DB.QueryRow(`SELECT v FROM t WHERE id=3`).Scan(&v3)
	if jobs[1].err == nil {
		t.Fatal("the job that filled the disk reported no error")
	}
	if jobs[0].err == nil || v1 != "a" {
		t.Fatalf("job before the failure: err %v, value %q (want an error and the old value)", jobs[0].err, v1)
	}
	if jobs[2].err != nil || v3 != "C" {
		t.Fatalf("job after the failure: err %v, value %q (want success and the new value)", jobs[2].err, v3)
	}
	// The writer is usable afterwards.
	if _, err := s.DB.Exec(`PRAGMA max_page_count=1073741823`); err != nil {
		t.Fatal(err)
	}
	if err := s.gw.write(wstmt{`UPDATE t SET v='A' WHERE id=1`, nil}); err != nil {
		t.Fatal(err)
	}
}

// Close lets every queued write commit before closing, and refuses writes
// after it.
func TestCloseDrainsQueuedWrites(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	release := holdWriter(t, s)
	const n = 8
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.AddEvent(ctx, NewEvent{Kind: "proxy", Detail: "x"})
		}()
	}
	waitPending(t, s.gw, n)
	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	select {
	case <-closed:
		t.Fatal("Close returned while writes were queued")
	case <-time.After(50 * time.Millisecond):
	}
	release()
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if err := s.gw.write(wstmt{`SELECT 1`, nil}); !errors.Is(err, errStoreClosed) {
		t.Fatalf("write after Close: %v", err)
	}
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var got int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM events`).Scan(&got); err != nil || got != n {
		t.Fatalf("events after reopen: %d %v, want %d", got, err, n)
	}
}

// A rate limit or ban is written before ApplyEffect returns, so the next
// pick, reading through the read pool, already skips the key. The OK effect
// that goes through group commit writes what the direct one did.
func TestEffectsVisibleToNextPick(t *testing.T) {
	t.Parallel()
	s := openTest(t)
	ctx := context.Background()
	svc := testService(t, s)
	a := testKey(t, s, svc, "a", false)
	b := testKey(t, s, svc, "b", false)

	until := time.Now().Add(time.Minute)
	fails := 1
	if err := s.ApplyEffect(ctx, a.ID, KeyEffect{CooldownUntil: &until, ConsecutiveFails: &fails}); err != nil {
		t.Fatal(err)
	}
	keys, err := s.CandidateKeys(ctx, svc.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		if k.ID == a.ID && k.Available(time.Now()) {
			t.Fatal("rate limited key still available to the next pick")
		}
	}
	banned := StatusBanned
	if err := s.ApplyEffect(ctx, b.ID, KeyEffect{Status: &banned}); err != nil {
		t.Fatal(err)
	}
	if hasKey(t, s, svc.ID, b.ID) {
		t.Fatal("banned key still a candidate")
	}

	// The grouped OK effect, with and without counting down the quota.
	ten := int64(10)
	if err := s.UpdateKey(ctx, a.ID, KeyPatch{QuotaLimit: func() **int64 { p := &ten; return &p }()}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`UPDATE keys SET quota_remaining=3, consecutive_fails=4 WHERE id=?`, a.ID); err != nil {
		t.Fatal(err)
	}
	zero := 0
	if err := s.ApplyEffect(ctx, a.ID, KeyEffect{ConsecutiveFails: &zero, MarkOK: true, DecrementQuota: true}); err != nil {
		t.Fatal(err)
	}
	k, err := s.GetKey(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if k.ConsecutiveFails != 0 || k.QuotaRemaining == nil || *k.QuotaRemaining != 2 || k.LastOKAt == nil {
		t.Fatalf("OK effect: fails %d remaining %v ok_at %v", k.ConsecutiveFails, k.QuotaRemaining, k.LastOKAt)
	}
	if err := s.ApplyEffect(ctx, a.ID, KeyEffect{ConsecutiveFails: &zero, MarkOK: true}); err != nil {
		t.Fatal(err)
	}
	if k, _ = s.GetKey(ctx, a.ID); k.QuotaRemaining == nil || *k.QuotaRemaining != 2 {
		t.Fatalf("OK effect without decrement changed quota: %v", k.QuotaRemaining)
	}
}

// Events of a hidden key, written through group commit, still go with the
// key, whether it is deleted itself or with its service.
func TestHiddenKeyEventsDeletedWithKey(t *testing.T) {
	t.Parallel()
	s := openTest(t)
	ctx := context.Background()
	svc := testService(t, s)
	hid := testKey(t, s, svc, "hidden", true)
	vis := testKey(t, s, svc, "visible", false)
	for i := 0; i < 5; i++ {
		s.AddEvent(ctx, NewEvent{Kind: "proxy", ServiceID: svc.ID, KeyID: hid.ID})
		s.AddEvent(ctx, NewEvent{Kind: "proxy", ServiceID: svc.ID, KeyID: vis.ID})
	}
	count := func(id int64) int {
		var n int
		if err := s.DB.QueryRow(`SELECT COUNT(*) FROM events WHERE key_id=?`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if count(hid.ID) != 5 {
		t.Fatalf("hidden key events written: %d", count(hid.ID))
	}
	if err := s.DeleteKey(ctx, hid.ID); err != nil {
		t.Fatal(err)
	}
	if n := count(hid.ID); n != 0 {
		t.Fatalf("%d events of a deleted hidden key left", n)
	}
	if n := count(vis.ID); n != 5 {
		t.Fatalf("visible key events: %d, want 5", n)
	}
	hid2 := testKey(t, s, svc, "hidden2", true)
	s.AddEvent(ctx, NewEvent{Kind: "proxy", ServiceID: svc.ID, KeyID: hid2.ID})
	if err := s.DeleteService(ctx, svc.ID); err != nil {
		t.Fatal(err)
	}
	if n := count(hid2.ID); n != 0 {
		t.Fatalf("%d events of a hidden key left after its service went", n)
	}
}

// An event for a hidden key written after the key is gone (the proxy
// records a request once the upstream answers) is not stored, so it never
// shows to admins and members once nothing marks it hidden. A deleted
// visible key's late event is kept as before.
func TestHiddenKeyLateEventStaysHidden(t *testing.T) {
	t.Parallel()
	s := openTest(t)
	ctx := context.Background()
	svc := testService(t, s)
	byDelete := testKey(t, s, svc, "deleted", true)
	byWipe := testKey(t, s, svc, "wiped", true)
	vis := testKey(t, s, svc, "visible", false)
	if err := s.DeleteKey(ctx, byDelete.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WipeKeys(ctx, []int64{byWipe.ID}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteKey(ctx, vis.ID); err != nil {
		t.Fatal(err)
	}
	svc2, err := s.CreateService(ctx, &Service{Slug: "svc2", Name: "Svc2", Provider: "custom", BaseURL: "http://127.0.0.1:1",
		AuthType: "bearer", AuthName: "Authorization", Strategy: "round_robin", CooldownSec: 30, MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	byService := testKey(t, s, svc2, "service keys", true)
	if err := s.DeleteServiceKeys(ctx, svc2.ID); err != nil {
		t.Fatal(err)
	}
	for _, k := range []*Key{byDelete, byWipe, byService, vis} {
		s.AddEvent(ctx, NewEvent{Kind: "proxy", ServiceID: k.ServiceID, KeyID: k.ID, StatusCode: 200, Cost: 1, Detail: k.Label})
	}
	evs, err := s.ListEvents(ctx, EventFilter{ExcludeHidden: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 || evs[0].KeyID == nil || *evs[0].KeyID != vis.ID {
		t.Fatalf("events shown to a non-superadmin: %+v", evs)
	}
	if n, _ := s.CountEvents(ctx, time.Time{}, true); n != 1 {
		t.Fatalf("%d events stored, want only the visible key's", n)
	}
}

// Concurrent claims of one lease's outcome, batched in one group commit,
// leave exactly one winner, whose outcome is stored; a lost claim rolls
// back the rest of its job and nothing else in the batch.
func TestGroupClaimOneWinner(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	svc := testService(t, s)
	k := testKey(t, s, svc, "fp", false)
	a, err := s.CreateApp(ctx, &App{Name: "a", Mode: "both", Active: true}, "h")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := s.CreateLease(ctx, &Lease{ID: "lse_1", KeyID: k.ID, AppID: a.ID, ServiceID: svc.ID, CreatedAt: now, ExpiresAt: now.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	release := holdWriter(t, s)
	const n = 8
	var wg sync.WaitGroup
	results := make([]error, n)
	claim := func(i int) {
		defer wg.Done()
		results[i] = s.gw.writeClaim(wstmt{`UPDATE leases SET outcome=? WHERE id=? AND outcome=''`, []any{"o" + itoa(i), "lse_1"}},
			wstmt{`INSERT INTO meta(k,v) VALUES(?, 'v')`, []any{"claim" + itoa(i)}})
	}
	wg.Add(1)
	go claim(0)
	waitPending(t, s.gw, 1)
	for i := 1; i < n; i++ {
		wg.Add(1)
		go claim(i)
	}
	wg.Add(1)
	var other error
	go func() { defer wg.Done(); other = s.gw.write(wstmt{`INSERT INTO meta(k,v) VALUES('other', 'v')`, nil}) }()
	waitPending(t, s.gw, n+1)
	release()
	wg.Wait()
	winner := -1
	for i, err := range results {
		var v string
		row := s.DB.QueryRow(`SELECT v FROM meta WHERE k=?`, "claim"+itoa(i)).Scan(&v)
		switch {
		case err == nil && row == nil && winner < 0:
			winner = i
		case errors.Is(err, errNothingClaimed) && row != nil:
		default:
			t.Fatalf("claim %d: err %v, its other write %v (winner %d)", i, err, row, winner)
		}
	}
	var outcome string
	if err := s.DB.QueryRow(`SELECT outcome FROM leases WHERE id='lse_1'`).Scan(&outcome); err != nil || winner < 0 || outcome != "o"+itoa(winner) {
		t.Fatalf("outcome %q (%v), winner %d", outcome, err, winner)
	}
	if other != nil {
		t.Fatalf("a job batched with the lost claims failed: %v", other)
	}
	if err := s.ClaimLeaseOutcome(ctx, "lse_1", "again"); !errors.Is(err, ErrLeaseReported) {
		t.Fatalf("a second report: %v", err)
	}
}

// MarkUsedThen's callback runs once the write has committed, before
// MarkUsed returns: a read in it already sees the use.
func TestMarkUsedSettledAfterCommit(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	k := testKey(t, s, testService(t, s), "fp", false)
	var seen int64 = -1
	if err := s.MarkUsedThen(ctx, k.ID, func() {
		_ = s.r.QueryRowContext(ctx, `SELECT usage_total FROM keys WHERE id=?`, k.ID).Scan(&seen)
	}); err != nil {
		t.Fatal(err)
	}
	if seen != 1 {
		t.Fatalf("the callback read usage %d, want the committed 1", seen)
	}
}
