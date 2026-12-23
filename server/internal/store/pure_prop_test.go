package store

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/sidharthpunathil/acnologia/server/internal/crypto"
	"pgregory.net/rapid"
)

// mixedRunes draws strings of 1 to 4 byte characters, heavy in emoji and
// accents so a byte cut often lands inside one.
func mixedRunes() *rapid.Generator[string] {
	return rapid.Custom(func(t *rapid.T) string {
		parts := []string{"a", "z", " ", "é", "ß", "€", "中", "😀", "🧪", "\u0301"}
		var b strings.Builder
		for range rapid.IntRange(0, 40).Draw(t, "n") {
			b.WriteString(rapid.SampledFrom(parts).Draw(t, "r"))
		}
		return b.String()
	})
}

// Every byte truncation keeps valid UTF-8: the result is a prefix of the
// input, at most n bytes, and no more than three bytes short of n (one
// character backed off).
func TestPropTruncateUTF8(t *testing.T) {
	cuts := map[string]func(string, int) string{
		"store.truncate": truncate, "store.TruncateUTF8": TruncateUTF8, "crypto.Truncate": crypto.Truncate,
	}
	rapid.Check(t, func(t *rapid.T) {
		s := mixedRunes().Draw(t, "s")
		n := rapid.OneOf(rapid.IntRange(0, len(s)+2), rapid.SampledFrom([]int{0, 1, len(s), max(len(s)-1, 0)})).Draw(t, "n")
		for name, cut := range cuts {
			got := cut(s, n)
			if !utf8.ValidString(got) {
				t.Fatalf("%s(%q, %d) = %q is not valid UTF-8", name, s, n, got)
			}
			if !strings.HasPrefix(s, got) || len(got) > n && len(s) > n {
				t.Fatalf("%s(%q, %d) = %q, not a prefix of at most n bytes", name, s, n, got)
			}
			if len(s) <= n && got != s {
				t.Fatalf("%s cut %q though it fits in %d bytes", name, s, n)
			}
			if len(s) > n && len(got) <= n-utf8.UTFMax {
				t.Fatalf("%s(%q, %d) = %q backed off more than one character", name, s, n, got)
			}
		}
	})
}

// uriPath is a right inverse of SQLite's URI path decoding: the escaped path
// has no query or fragment, and percent-decoding it gives the path back.
func TestPropURIPathDecodesBack(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		p := rapid.StringOfN(rapid.SampledFrom([]rune(`%?#&=0123456789abcdefABCDEF /\:C.é`)), 0, 30, -1).Draw(t, "p")
		u := uriPath(p)
		if strings.ContainsAny(u, "?#") {
			t.Fatalf("uriPath(%q) = %q keeps a query or fragment marker", p, u)
		}
		back, err := url.PathUnescape(strings.ReplaceAll(u, "+", "%2B"))
		if err != nil || back != p {
			t.Fatalf("uriPath(%q) = %q decodes to %q (%v)", p, u, back, err)
		}
	})
}

// A data dir named with URI punctuation opens, and the database lands
// inside it and nowhere else.
func TestPropOpenDirWithURIPunctuation(t *testing.T) {
	runs := 0
	rapid.Check(t, func(rt *rapid.T) {
		if runs++; runs > 20 { // each case opens a database
			return
		}
		name := rapid.StringOfN(rapid.SampledFrom([]rune(`%?#&=23fF ab`)), 1, 12, -1).
			Filter(func(s string) bool { return strings.TrimSpace(s) == s && s != "." }).Draw(rt, "name")
		tmp := t.TempDir()
		dir := filepath.Join(tmp, name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			rt.Fatal(err)
		}
		s, err := Open(dir)
		if err != nil {
			rt.Fatalf("Open(%q): %v", name, err)
		}
		if err := s.Close(); err != nil {
			rt.Fatal(err)
		}
		var found []string
		_ = filepath.Walk(tmp, func(p string, fi os.FileInfo, err error) error {
			if err == nil && fi.Name() == DBFile {
				found = append(found, p)
			}
			return nil
		})
		if len(found) != 1 || found[0] != filepath.Join(dir, DBFile) {
			rt.Fatalf("data dir %q: database files at %v", name, found)
		}
	})
}

func optLimit[T int64 | float64](t *rapid.T, label string, g *rapid.Generator[T]) *T {
	if !rapid.Bool().Draw(t, label+"Set") {
		return nil
	}
	v := g.Draw(t, label)
	return &v
}

// A request is admitted exactly when, for every limit set, one more
// request fits under the count and the estimate fits under the budget.
func TestPropAdmitLimitsCountsTheRequest(t *testing.T) {
	money := rapid.SampledFrom([]float64{0, 0.1, 0.2, 0.3, 0.1 + 0.2, 0.5, 0.9, 1, 1.5, 1e-10})
	rapid.Check(t, func(t *rapid.T) {
		reqs := rapid.Int64Range(0, 5)
		l := AppLimits{
			DailyRequests:   optLimit(t, "dailyReqs", reqs),
			MonthlyRequests: optLimit(t, "monthReqs", reqs),
			DailyBudget:     optLimit(t, "dailyBudget", money),
			MonthlyBudget:   optLimit(t, "monthBudget", money),
		}
		u := AppUsage{TodayRequests: reqs.Draw(t, "todayReqs"), TodayCost: money.Draw(t, "todayCost")}
		u.MonthRequests = u.TodayRequests + reqs.Draw(t, "monthExtra")
		u.MonthCost = u.TodayCost + money.Draw(t, "monthExtraCost")
		est := money.Draw(t, "est")
		if l.DailyBudget != nil && rapid.Bool().Draw(t, "exactRoom") {
			est = math.Max(*l.DailyBudget-u.TodayCost, 0)
		}
		fitsReq := func(used int64, lim *int64) bool { return lim == nil || used < *lim && used+1 <= *lim }
		fitsCost := func(used float64, lim *float64) bool { return lim == nil || used < *lim && used+est <= *lim+1e-9 }
		want := fitsReq(u.TodayRequests, l.DailyRequests) && fitsReq(u.MonthRequests, l.MonthlyRequests) &&
			fitsCost(u.TodayCost, l.DailyBudget) && fitsCost(u.MonthCost, l.MonthlyBudget)
		hit := AdmitLimits(l, u, time.Now(), est)
		if (hit == nil) != want {
			t.Fatalf("limits %s usage %+v est %v: admitted %v, want %v (%+v)", fmtLimits(l), u, est, hit == nil, want, hit)
		}
	})
}

func fmtLimits(l AppLimits) string {
	f := func(p any) string {
		switch v := p.(type) {
		case *int64:
			if v != nil {
				return fmt.Sprint(*v)
			}
		case *float64:
			if v != nil {
				return fmt.Sprint(*v)
			}
		}
		return "-"
	}
	return fmt.Sprintf("{day %s month %s $day %s $month %s}", f(l.DailyRequests), f(l.MonthlyRequests), f(l.DailyBudget), f(l.MonthlyBudget))
}

var propMethods = []string{"GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS", "get", "Post"}

// transportMsg draws an error text, sometimes with ": " inside and
// sometimes with a guard phrase at a random place.
func transportMsg(t *rapid.T) (msg string, guarded bool) {
	msg = rapid.SampledFrom([]string{"EOF", "dial tcp 10.0.0.1:443: connect: connection refused", "i/o timeout", "x: y: z", "tls: bad"}).Draw(t, "msg")
	if rapid.Bool().Draw(t, "guard") {
		g := rapid.SampledFrom(transportGuards).Draw(t, "phrase")
		at := rapid.IntRange(0, len(msg)).Draw(t, "at")
		msg, guarded = msg[:at]+g+msg[at:], true
	}
	return msg, guarded
}

// A proxy transport error names its call, and is read back as that call
// unless the error was this side's own (a guard phrase).
func TestPropParseTransportFailure(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		msg, guarded := transportMsg(t)
		var detail, wantM, wantP string
		valid := true
		switch rapid.IntRange(0, 3).Draw(t, "form") {
		case 0:
			wantM = rapid.SampledFrom(propMethods).Draw(t, "method")
			wantP = "/" + rapid.StringMatching(`[a-z0-9/{}:._-]{0,12}`).Draw(t, "path")
			detail = "upstream: " + wantM + " " + wantP + ": " + msg
			wantM = strings.ToUpper(wantM)
		case 1:
			wantM, wantP = "MCP", rapid.StringMatching(`[a-z_]{1,10}`).Draw(t, "tool")
			detail = "MCP " + wantP + ": " + msg
		case 2: // not a method, or a path without its slash
			if rapid.Bool().Draw(t, "badMethod") {
				detail = "upstream: " + rapid.SampledFrom([]string{"FOO", "DIAL", "TRACE"}).Draw(t, "m") + " /x: " + msg
			} else {
				detail = "upstream: GET " + rapid.StringMatching(`[a-z]{1,6}`).Draw(t, "p") + ": " + msg
			}
			valid = false
		case 3: // some other error event
			detail = rapid.SampledFrom([]string{"proxy: no key", "egress: proxy down", "upstream: GET /v1/x", "MCP : x", "", "upstream: dial tcp: refused"}).Draw(t, "other")
			valid = false
		}
		m, p, ok := ParseTransportFailure(detail)
		if want := valid && !guarded; ok != want || ok && (m != wantM || p != wantP) {
			t.Fatalf("ParseTransportFailure(%q) = %q %q %v, want %q %q %v", detail, m, p, ok, wantM, wantP, want)
		}
	})
}

// The fold counts against an endpoint exactly the proxied answers
// ProxyVerdict calls bad plus the status 0 transport failures
// ParseTransportFailure reads as that endpoint.
func TestPropFoldCountsTransportFailures(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	n := 0
	rapid.Check(t, func(t *rapid.T) {
		n++
		sv, err := s.CreateService(ctx, &Service{Slug: fmt.Sprintf("fold-%d", n), Name: "F", Provider: "serpapi", BaseURL: "https://x.io", AuthType: "query", AuthName: "k", Strategy: "round_robin"})
		if err != nil {
			t.Fatal(err)
		}
		type ep struct{ m, p string }
		wantOK, wantFail := map[ep]int64{}, map[ep]int64{}
		at := time.Now().Unix()
		for range rapid.IntRange(1, 25).Draw(t, "events") {
			m := strings.ToUpper(rapid.SampledFrom(propMethods[:3]).Draw(t, "m"))
			p := rapid.SampledFrom([]string{"/a", "/b"}).Draw(t, "p")
			sid := sv.ID
			if rapid.IntRange(0, 9).Draw(t, "noService") == 0 {
				sid = 0
			}
			var kind, detail string
			var status int
			if rapid.Bool().Draw(t, "proxy") {
				kind, detail = "proxy", m+" "+p
				status = rapid.SampledFrom([]int{0, 200, 302, 400, 404, 405, 429, 500, 503}).Draw(t, "status")
				if ok, bad := ProxyVerdict(status); sid != 0 && ok {
					wantOK[ep{m, p}]++
				} else if sid != 0 && bad {
					wantFail[ep{m, p}]++
				}
			} else {
				msg, guarded := transportMsg(t)
				kind, detail = "error", "upstream: "+m+" "+p+": "+msg
				status = rapid.SampledFrom([]int{0, 0, 200, 502}).Draw(t, "status")
				if !guarded && status == 0 && sid != 0 {
					wantFail[ep{m, p}]++
				}
			}
			if _, err := s.DB.Exec(`INSERT INTO events(ts,kind,service_id,status_code,latency_ms,detail) VALUES(?,?,?,?,?,?)`,
				at, kind, nz(sid), status, 10, detail); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := s.FoldEndpointStats(ctx, func(_ int64, _, p string) string { return p }, 7, 0); err != nil {
			t.Fatal(err)
		}
		rows, err := s.DB.Query(`SELECT method, path, SUM(ok), SUM(fail) FROM endpoint_stats WHERE service_id=? GROUP BY method, path`, sv.ID)
		if err != nil {
			t.Fatal(err)
		}
		gotOK, gotFail := map[ep]int64{}, map[ep]int64{}
		for rows.Next() {
			var e ep
			var ok, fail int64
			if err := rows.Scan(&e.m, &e.p, &ok, &fail); err != nil {
				t.Fatal(err)
			}
			if ok > 0 {
				gotOK[e] = ok
			}
			if fail > 0 {
				gotFail[e] = fail
			}
		}
		rows.Close()
		if fmt.Sprint(gotOK) != fmt.Sprint(wantOK) || fmt.Sprint(gotFail) != fmt.Sprint(wantFail) {
			t.Fatalf("folded ok %v fail %v, want ok %v fail %v", gotOK, gotFail, wantOK, wantFail)
		}
	})
}

// A key's daily requests are its leases plus its proxied calls answered
// under 400; a proxied 4xx or 5xx is never also a request.
func TestPropKeyDailyStatsRequests(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	sv := testService(t, s)
	n := 0
	rapid.Check(t, func(t *rapid.T) {
		n++
		k, err := s.CreateKey(ctx, NewKey{ServiceID: sv.ID, Label: "k", SecretEnc: []byte("x"), SecretFP: fmt.Sprintf("daily-%d", n), Tier: "primary", Weight: 1})
		if err != nil {
			t.Fatal(err)
		}
		type tally struct{ req, errs, rl int }
		want := map[string]*tally{}
		now := time.Now()
		for range rapid.IntRange(0, 30).Draw(t, "events") {
			kind := rapid.SampledFrom([]string{"lease", "proxy", "proxy", "error", "invalid", "banned", "rate_limited", "busy", "quota_exhausted"}).Draw(t, "kind")
			status := rapid.SampledFrom([]int{0, 200, 399, 400, 429, 500}).Draw(t, "status")
			ts := now.Add(-time.Duration(rapid.IntRange(0, 13*24*60).Draw(t, "minutesAgo")) * time.Minute)
			if _, err := s.DB.Exec(`INSERT INTO events(ts,kind,key_id,status_code) VALUES(?,?,?,?)`, ts.Unix(), kind, k.ID, status); err != nil {
				t.Fatal(err)
			}
			day := ts.UTC().Format("2006-01-02")
			if want[day] == nil {
				want[day] = &tally{}
			}
			switch {
			case kind == "lease" || kind == "proxy" && status < 400:
				want[day].req++
			case kind == "error" || kind == "invalid" || kind == "banned":
				want[day].errs++
			case kind == "rate_limited" || kind == "busy" || kind == "quota_exhausted":
				want[day].rl++
			}
		}
		got, err := s.KeyDailyStats(ctx, k.ID, 14)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(want) {
			t.Fatalf("got %d days, want %d", len(got), len(want))
		}
		for _, d := range got {
			w := want[d.Day]
			if w == nil || d.Requests != w.req || d.Errors != w.errs || d.RateLimited != w.rl {
				t.Fatalf("day %s: got %+v, want %+v", d.Day, d, w)
			}
		}
	})
}

// Prune keeps every event when retention is zero or less, and with a
// positive retention deletes exactly the events older than it.
func TestPropPruneEventRetention(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	rapid.Check(t, func(t *rapid.T) {
		if _, err := s.DB.Exec(`DELETE FROM events`); err != nil {
			t.Fatal(err)
		}
		ret := rapid.SampledFrom([]time.Duration{-time.Hour, 0, time.Second, time.Hour, 30 * 24 * time.Hour}).Draw(t, "retention")
		now := time.Now()
		var keep int
		ages := rapid.SliceOfN(rapid.SampledFrom([]time.Duration{0, 10 * time.Second, 30 * time.Minute, 2 * time.Hour,
			29 * 24 * time.Hour, 31 * 24 * time.Hour, 3 * 365 * 24 * time.Hour}), 0, 20).Draw(t, "ages")
		for _, age := range ages {
			if _, err := s.DB.Exec(`INSERT INTO events(ts,kind,status_code) VALUES(?,?,0)`, now.Add(-age).Unix(), "proxy"); err != nil {
				t.Fatal(err)
			}
			// Ages sit at least 9s off every retention, so the clock moving
			// during the test cannot change the answer.
			if ret <= 0 || age < ret {
				keep++
			}
		}
		if err := s.Prune(ctx, ret); err != nil {
			t.Fatal(err)
		}
		var left int
		if err := s.DB.QueryRow(`SELECT COUNT(*) FROM events`).Scan(&left); err != nil {
			t.Fatal(err)
		}
		if left != keep {
			t.Fatalf("retention %v over ages %v: %d events left, want %d", ret, ages, left, keep)
		}
	})
}

// Prune drops usage rows past the longest window any read looks at and
// nothing a read sees: token, grant and tag usage read the same before
// and after, no row is older than the cut, and a second prune does nothing.
func TestPropPruneUsageKeepsWhatReadsSee(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	app, err := s.CreateApp(ctx, &App{Name: "u", Mode: "both", Active: true}, "prune-usage")
	if err != nil {
		t.Fatal(err)
	}
	rapid.Check(t, func(t *rapid.T) {
		for _, tb := range []string{"tag_usage", "app_token_usage", "oauth_grant_usage"} {
			if _, err := s.DB.Exec(`DELETE FROM ` + tb); err != nil {
				t.Fatal(err)
			}
		}
		now := time.Now().UTC()
		dayAt := rapid.Custom(func(t *rapid.T) string {
			switch rapid.IntRange(0, 3).Draw(t, "where") {
			case 0:
				return dayOf(now.AddDate(0, 0, -rapid.IntRange(365, 369).Draw(t, "nearCut")))
			case 1:
				return dayOf(now.AddDate(0, 0, -rapid.IntRange(0, 40).Draw(t, "recent")))
			case 2:
				return rapid.SampledFrom([]string{"2024-02-29", "2023-01-01", "2021-03-01", dayOf(now)[:7] + "-01"}).Draw(t, "special")
			}
			return dayOf(now.AddDate(0, 0, -rapid.IntRange(0, 5*365).Draw(t, "any")))
		})
		days := rapid.SliceOfNDistinct(dayAt, 1, 30, rapid.ID[string]).Draw(t, "days")
		for i, d := range days {
			tok := int64(i%3 + 1)
			if _, err := s.DB.Exec(`INSERT INTO app_token_usage(token_id,app_id,day,requests,cost) VALUES(?,?,?,?,?)`, tok, app.ID, d, i+1, 0.5); err != nil {
				t.Fatal(err)
			}
			if _, err := s.DB.Exec(`INSERT INTO oauth_grant_usage(grant_id,app_id,day,requests,cost) VALUES(?,?,?,?,?)`, fmt.Sprint("g", tok), app.ID, d, i+1, 0.5); err != nil {
				t.Fatal(err)
			}
			if _, err := s.DB.Exec(`INSERT INTO tag_usage(app_id,tag_key,tag_value,day,requests,cost) VALUES(?,?,?,?,?,?)`, app.ID, "customer", fmt.Sprint("c", tok), d, i+1, 0.5); err != nil {
				t.Fatal(err)
			}
		}
		read := func() string {
			var b strings.Builder
			for tok := int64(1); tok <= 3; tok++ {
				u1, err1 := s.GetTokenUsage(ctx, tok, now)
				u2, err2 := s.GetGrantUsage(ctx, fmt.Sprint("g", tok), now)
				u3, err3 := s.GetTagUsage(ctx, app.ID, "customer", fmt.Sprint("c", tok), now)
				if err1 != nil || err2 != nil || err3 != nil {
					t.Fatal(err1, err2, err3)
				}
				fmt.Fprintf(&b, "%+v %+v %+v\n", u1, u2, u3)
			}
			for _, d := range []int{1, 30, 365, 366} {
				rows, err := s.TagUsage(ctx, app.ID, d, 100, now)
				if err != nil {
					t.Fatal(err)
				}
				for _, r := range rows {
					fmt.Fprintf(&b, "%d %+v\n", d, r)
				}
			}
			return b.String()
		}
		before := read()
		cut := dayOf(time.Now().AddDate(0, 0, -usageRetentionDays))
		for range 2 {
			if err := s.Prune(ctx, 0); err != nil {
				t.Fatal(err)
			}
			for _, tb := range []string{"tag_usage", "app_token_usage", "oauth_grant_usage"} {
				var old int
				if err := s.DB.QueryRow(`SELECT COUNT(*) FROM `+tb+` WHERE day<?`, cut).Scan(&old); err != nil {
					t.Fatal(err)
				}
				if old != 0 {
					t.Fatalf("%d %s rows older than %s after prune", old, tb, cut)
				}
			}
			if after := read(); after != before {
				t.Fatalf("reads changed by prune:\nbefore\n%s\nafter\n%s", before, after)
			}
		}
	})
}
