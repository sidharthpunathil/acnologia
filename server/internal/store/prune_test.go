package store

import (
	"context"
	"os"
	"testing"
	"time"
)

// Prune deletes in batches until nothing old is left, across several
// batches, and keeps everything newer.
func TestPruneBatches(t *testing.T) {
	t.Parallel()
	s := openTest(t)
	ctx := context.Background()
	svc, err := s.CreateService(ctx, &Service{Slug: "svc", Name: "Svc", Provider: "custom", BaseURL: "http://127.0.0.1:1",
		AuthType: "bearer", AuthName: "Authorization", Strategy: "round_robin", CooldownSec: 30, MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	k, err := s.CreateKey(ctx, NewKey{ServiceID: svc.ID, Label: "k", SecretEnc: []byte("x"), SecretFP: "fp", Hint: "...", Tier: "primary", Weight: 1, Priority: 100})
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.CreateApp(ctx, &App{Name: "a", Mode: "both", Active: true}, "h")
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().AddDate(0, 0, -40).Unix()
	fresh := time.Now().Add(-time.Hour).Unix()
	oldN, freshN := 2*pruneBatch+7, 25
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < oldN+freshN; i++ {
		ts := old
		if i >= oldN {
			ts = fresh
		}
		if _, err := tx.Exec(`INSERT INTO events(ts,kind) VALUES(?, 'proxy')`, ts); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO leases(id,key_id,app_id,service_id,created_at,expires_at) VALUES(?,?,?,?,?,?)`,
			"l"+itoa(i), k.ID, a.ID, svc.ID, ts, ts+60); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := s.Prune(ctx, 30*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"events", "leases"} {
		var n int
		if err := s.DB.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != freshN {
			t.Fatalf("%s: %d rows left, want %d", table, n, freshN)
		}
	}
	// A retention of zero keeps events forever; old leases still go.
	if _, err := s.DB.Exec(`INSERT INTO events(ts,kind) VALUES(?, 'proxy')`, old); err != nil {
		t.Fatal(err)
	}
	if err := s.Prune(ctx, 0); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM events`).Scan(&n)
	if n != freshN+1 {
		t.Fatalf("retention 0 deleted events: %d left", n)
	}
}

// Prune drops OAuth clients nothing refers to once they are a day old, and
// keeps fresh ones and any a connection or a code names.
func TestPruneOAuthClients(t *testing.T) {
	t.Parallel()
	s := openTest(t)
	ctx := context.Background()
	u, err := s.CreateUser(ctx, "owner@x.io", "Owner", "h", RoleSuperadmin)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * oauthClientUnused)
	fresh := time.Now().Add(-time.Hour)
	add := func(id, kind string, created time.Time, fetched *time.Time) {
		t.Helper()
		if err := s.SaveOAuthClient(ctx, &OAuthClient{ID: id, Name: id, RedirectURIs: []string{"http://127.0.0.1/cb"}, Kind: kind,
			CreatedAt: created, FetchedAt: fetched}); err != nil {
			t.Fatal(err)
		}
	}
	add("dcr-old", OAuthClientDCR, old, nil)
	add("dcr-fresh", OAuthClientDCR, fresh, nil)
	add("dcr-granted", OAuthClientDCR, old, nil)
	add("dcr-coded", OAuthClientDCR, old, nil)
	add("https://a.example/old", OAuthClientCIMD, old, &old)
	add("https://a.example/refetched", OAuthClientCIMD, old, &fresh)
	add("https://a.example/granted", OAuthClientCIMD, old, &old)
	for _, id := range []string{"dcr-granted", "https://a.example/granted"} {
		if _, err := s.DB.Exec(`INSERT INTO oauth_grants(id,client_id,user_id,resource,created_at,revoked_at) VALUES(?,?,?,?,?,?)`,
			"g-"+id, id, u.ID, "https://x/mcp", old.Unix(), old.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.DB.Exec(`INSERT INTO oauth_codes(hash,client_id,redirect_uri,code_challenge,resource,user_id,created_at,expires_at)
		VALUES('c','dcr-coded','http://127.0.0.1/cb','x','https://x/mcp',?,?,?)`, u.ID, time.Now().Unix(), time.Now().Add(time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	if err := s.Prune(ctx, 0); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{
		"dcr-old": false, "dcr-fresh": true, "dcr-granted": true, "dcr-coded": true,
		"https://a.example/old": false, "https://a.example/refetched": true, "https://a.example/granted": true,
	} {
		_, err := s.GetOAuthClient(ctx, id)
		if got := err == nil; got != want {
			t.Errorf("%s: kept %v, want %v (%v)", id, got, want, err)
		}
	}
}

// The WAL check on the prune tick finds the WAL next to the database.
func TestWarnLargeWALFindsFile(t *testing.T) {
	t.Parallel()
	s := openTest(t)
	var file string
	if err := s.DB.QueryRow(`SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&file); err != nil || file == "" {
		t.Fatalf("main database file %q: %v", file, err)
	}
	if _, err := os.Stat(file + "-wal"); err != nil {
		t.Fatalf("no WAL at %s-wal: %v", file, err)
	}
	s.warnLargeWAL(context.Background())
}

// Prune drops caller tag and token usage older than the longest window
// anything reads, and keeps this month and the last 366 days.
func TestPruneTagUsage(t *testing.T) {
	t.Parallel()
	s := openTest(t)
	ctx := context.Background()
	a, err := s.CreateApp(ctx, &App{Name: "a", Mode: "both", Active: true}, "h")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	days := map[string]bool{ // day -> kept
		dayOf(now):                     true,
		dayOf(now.AddDate(0, 0, -365)): true,
		dayOf(now.AddDate(0, 0, -usageRetentionDays)):   true,
		dayOf(now.AddDate(0, 0, -usageRetentionDays-1)): false,
		dayOf(now.AddDate(-3, 0, 0)):                    false,
	}
	for d := range days {
		if _, err := s.DB.Exec(`INSERT INTO tag_usage(app_id,tag_key,tag_value,day,requests,cost) VALUES(?,?,?,?,1,0.5)`, a.ID, "customer", "c1", d); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(`INSERT INTO app_token_usage(token_id,app_id,day,requests,cost) VALUES(?,?,?,1,0.5)`, 7, a.ID, d); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Prune(ctx, 0); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"tag_usage", "app_token_usage"} {
		for d, kept := range days {
			var n int
			if err := s.DB.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE day=?`, d).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if (n == 1) != kept {
				t.Fatalf("%s %s: %d rows, kept=%v", table, d, n, kept)
			}
		}
	}
	rows, err := s.TagUsage(ctx, a.ID, 366, 10, now)
	if err != nil || len(rows) != 1 || rows[0].Requests != 2 {
		t.Fatalf("usage by tag after prune: %+v %v", rows, err)
	}
}
