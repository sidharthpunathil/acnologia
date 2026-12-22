package api

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// spendReasonLimit bounds the reasons listed; the rest are summed in Other.
const spendReasonLimit = 100

// spendKeyLimit bounds the keys listed per reason.
const spendKeyLimit = 5

// spendGroupLimit bounds the request lines read to build the reasons, the
// costliest first. Apps choose their paths, so a range may hold one request
// line per request; the traffic of the rest is summed in Other.
var spendGroupLimit = 5000

type spendRef struct {
	ID   int64  `json:"id,omitempty"`
	Slug string `json:"slug,omitempty"`
	Name string `json:"name"`
}

type spendKey struct {
	ID       int64   `json:"id"`
	Label    string  `json:"label"`
	Requests int64   `json:"requests"`
	CostUSD  float64 `json:"cost_usd"`
}

// spendReason is one thing money was spent on, with the sentence that says so.
type spendReason struct {
	Kind string `json:"kind"` // "provider" or "ai"
	// What the spend was for, as one sentence.
	Why string `json:"why"`
	// Provider spend: the app that sent the requests, the service and
	// endpoint they went to, the offer that priced them and the keys used.
	App       *spendRef  `json:"app,omitempty"`
	Service   *spendRef  `json:"service,omitempty"`
	Operation string     `json:"operation,omitempty"`
	Offer     string     `json:"offer,omitempty"`
	Keys      []spendKey `json:"keys,omitempty"`
	Requests  int64      `json:"requests,omitempty"`
	// Claude spend: the feature, what it was for, who ran it and the model.
	Feature string    `json:"feature,omitempty"`
	For     string    `json:"for,omitempty"`
	User    string    `json:"user,omitempty"`
	Model   string    `json:"model,omitempty"`
	Calls   int64     `json:"calls,omitempty"`
	CostUSD float64   `json:"cost_usd"`
	Share   float64   `json:"share"`
	FirstAt time.Time `json:"first_at"`
	LastAt  time.Time `json:"last_at"`
}

type spendExplanation struct {
	Since         string        `json:"since"`
	Until         string        `json:"until"`
	TotalUSD      float64       `json:"total_usd"`
	ProviderUSD   float64       `json:"provider_usd"`
	AIUSD         float64       `json:"ai_usd"`
	Requests      int64         `json:"requests"`
	UnpricedCalls int64         `json:"unpriced_requests"`
	Reasons       []spendReason `json:"reasons"`
	Other         *spendReason  `json:"other,omitempty"`
	RetentionDays int           `json:"event_retention_days"`
}

// explainSpend is GET /api/admin/usage/explain?days=30 or ?day=2026-12-07:
// what the money was spent on, largest first. Provider spend is grouped by
// app, service and endpoint (ids in paths folded so one endpoint is one
// row), Claude spend by feature and what it ran for. Members can read it,
// like the usage report; hidden keys' traffic is left out for anyone but a
// superadmin.
func (s *Server) explainSpend(w http.ResponseWriter, r *http.Request) {
	from, to, err := spendRange(r, time.Now())
	if err != nil {
		writeErr(w, 400, "invalid", err.Error())
		return
	}
	u := userFrom(r)
	var viewer int64
	if u != nil {
		viewer = u.ID
	}
	ex, err := s.buildSpendExplanation(r.Context(), from, to, isSuper(r), viewer)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	ex.RetentionDays = s.Cfg.EventRetentionDays
	writeJSON(w, 200, ex)
}

// spendRange reads ?day=YYYY-MM-DD (one UTC day) or ?days=N (the last N UTC
// days, today included; default 30).
func spendRange(r *http.Request, now time.Time) (time.Time, time.Time, error) {
	q := r.URL.Query()
	if d := q.Get("day"); d != "" {
		day, err := time.Parse("2006-01-02", d)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("day must be a date like 2026-12-07")
		}
		return day, day.AddDate(0, 0, 1), nil
	}
	days := 30
	if v := q.Get("days"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > usageMaxDays {
			return time.Time{}, time.Time{}, fmt.Errorf("days must be a whole number from 1 to %d", usageMaxDays)
		}
		days = n
	}
	y, m, d := now.UTC().Date()
	end := time.Date(y, m, d+1, 0, 0, 0, 0, time.UTC)
	return end.AddDate(0, 0, -days), end, nil
}

func (s *Server) buildSpendExplanation(ctx context.Context, from, to time.Time, super bool, viewer int64) (*spendExplanation, error) {
	ex := &spendExplanation{Since: from.UTC().Format("2006-01-02"), Until: to.UTC().AddDate(0, 0, -1).Format("2006-01-02"), Reasons: []spendReason{}}
	groups, err := s.Store.SpendGroups(ctx, from, to, super, spendGroupLimit)
	if err != nil {
		return nil, err
	}
	var appIDs, svcIDs, keyIDs []int64
	seen := map[[2]int64]bool{}
	note := func(kind, id int64, list *[]int64) {
		if id != 0 && !seen[[2]int64{kind, id}] {
			seen[[2]int64{kind, id}] = true
			*list = append(*list, id)
		}
	}
	for _, g := range groups {
		note(0, g.AppID, &appIDs)
		note(1, g.ServiceID, &svcIDs)
		note(2, g.KeyID, &keyIDs)
	}
	names, err := s.Store.LookupSpendNames(ctx, appIDs, svcIDs, keyIDs)
	if err != nil {
		return nil, err
	}

	type agg struct {
		r    spendReason
		keys map[int64]*spendKey
	}
	byOp := map[string]*agg{}
	for _, g := range groups {
		ex.Requests += g.Requests
		ex.ProviderUSD += g.CostUSD
		if g.CostUSD == 0 {
			ex.UnpricedCalls += g.Requests
		}
		sv := names.Services[g.ServiceID]
		op, offer := "lease", ""
		if g.Kind == "proxy" {
			method, path, ok := splitRequestLine(g.Detail)
			if ok {
				op = method + " " + foldPathIDs(path)
				if spec := providers.Get(sv.Provider); spec != nil {
					if o := spec.OffersFor(method, path).Specific; o != nil {
						offer = o.Name
					}
				}
			} else {
				op = strings.TrimSpace(g.Detail)
			}
		}
		k := fmt.Sprintf("%d|%d|%s", g.AppID, g.ServiceID, op)
		a := byOp[k]
		if a == nil {
			a = &agg{r: spendReason{Kind: "provider", Operation: op, Offer: offer, FirstAt: time.Unix(g.First, 0).UTC(), LastAt: time.Unix(g.Last, 0).UTC()}, keys: map[int64]*spendKey{}}
			if g.AppID != 0 {
				a.r.App = &spendRef{ID: g.AppID, Name: nameOr(names.Apps[g.AppID], "deleted app", g.AppID)}
			}
			if g.ServiceID != 0 {
				a.r.Service = &spendRef{ID: g.ServiceID, Slug: sv.Slug, Name: nameOr(sv.Name, "deleted service", g.ServiceID)}
			}
			byOp[k] = a
		}
		if a.r.Offer == "" {
			a.r.Offer = offer
		}
		a.r.Requests += g.Requests
		a.r.CostUSD += g.CostUSD
		if t := time.Unix(g.First, 0).UTC(); t.Before(a.r.FirstAt) {
			a.r.FirstAt = t
		}
		if t := time.Unix(g.Last, 0).UTC(); t.After(a.r.LastAt) {
			a.r.LastAt = t
		}
		if g.KeyID != 0 {
			sk := a.keys[g.KeyID]
			if sk == nil {
				sk = &spendKey{ID: g.KeyID, Label: nameOr(names.Keys[g.KeyID], "deleted key", g.KeyID)}
				a.keys[g.KeyID] = sk
			}
			sk.Requests += g.Requests
			sk.CostUSD += g.CostUSD
		}
	}
	for _, a := range byOp {
		for _, k := range a.keys {
			a.r.Keys = append(a.r.Keys, *k)
		}
		sort.Slice(a.r.Keys, func(i, j int) bool {
			if a.r.Keys[i].CostUSD != a.r.Keys[j].CostUSD {
				return a.r.Keys[i].CostUSD > a.r.Keys[j].CostUSD
			}
			if a.r.Keys[i].Requests != a.r.Keys[j].Requests {
				return a.r.Keys[i].Requests > a.r.Keys[j].Requests
			}
			return a.r.Keys[i].ID < a.r.Keys[j].ID
		})
		if len(a.r.Keys) > spendKeyLimit {
			a.r.Keys = a.r.Keys[:spendKeyLimit]
		}
		a.r.Why = providerWhy(a.r)
		ex.Reasons = append(ex.Reasons, a.r)
	}
	// Past the limit, the totals come from SQLite and the request lines not
	// read are summed in Other.
	var rest *spendReason
	var restLines int64
	if len(groups) >= spendGroupLimit {
		t, err := s.Store.SpendTotals(ctx, from, to, super)
		if err != nil {
			return nil, err
		}
		if restLines = t.Groups - int64(len(groups)); restLines > 0 {
			rest = &spendReason{Requests: max(t.Requests-ex.Requests, 0), CostUSD: max(t.CostUSD-ex.ProviderUSD, 0),
				FirstAt: time.Unix(t.First, 0).UTC(), LastAt: time.Unix(t.Last, 0).UTC()}
		}
		ex.Requests, ex.ProviderUSD, ex.UnpricedCalls = t.Requests, t.CostUSD, t.UnpricedRequests
	}

	ai, err := s.Store.AISpendGroups(ctx, from, to)
	if err != nil {
		return nil, err
	}
	labels := map[string]string{}
	for _, g := range ai {
		ex.AIUSD += g.CostUSD
		label, ok := labels[g.Ref]
		if !ok {
			label = s.Store.AIRefLabel(ctx, g.Ref, viewer, super)
			labels[g.Ref] = label
		}
		r := spendReason{Kind: "ai", Feature: g.Feature, For: label, User: g.UserEmail, Model: g.Model, Calls: g.Calls, CostUSD: g.CostUSD,
			FirstAt: time.Unix(g.First, 0).UTC(), LastAt: time.Unix(g.Last, 0).UTC()}
		r.Why = aiWhy(r)
		ex.Reasons = append(ex.Reasons, r)
	}

	ex.TotalUSD = ex.ProviderUSD + ex.AIUSD
	sort.SliceStable(ex.Reasons, func(i, j int) bool {
		a, b := ex.Reasons[i], ex.Reasons[j]
		if a.CostUSD != b.CostUSD {
			return a.CostUSD > b.CostUSD
		}
		if a.Requests+a.Calls != b.Requests+b.Calls {
			return a.Requests+a.Calls > b.Requests+b.Calls
		}
		return a.Why < b.Why
	})
	if extra := len(ex.Reasons) - spendReasonLimit; extra > 0 || rest != nil {
		var others []spendReason
		if extra > 0 {
			others = ex.Reasons[spendReasonLimit:]
			ex.Reasons = ex.Reasons[:spendReasonLimit]
		}
		if rest != nil {
			// Its times span all of the range's traffic: the lines it sums
			// were not read one by one.
			others = append(others, *rest)
		}
		other := &spendReason{Kind: "other"}
		for i, r := range others {
			other.CostUSD += r.CostUSD
			other.Requests += r.Requests
			other.Calls += r.Calls
			if i == 0 || r.FirstAt.Before(other.FirstAt) {
				other.FirstAt = r.FirstAt
			}
			if r.LastAt.After(other.LastAt) {
				other.LastAt = r.LastAt
			}
		}
		switch {
		case rest == nil:
			other.Why = fmt.Sprintf("%d smaller reasons together", extra)
		case extra > 0:
			other.Why = fmt.Sprintf("%d smaller reasons and %s to %s together", extra, countOf(rest.Requests, "request"), countOf(restLines, "more request line"))
		default:
			other.Why = fmt.Sprintf("%s to %s together", countOf(rest.Requests, "request"), countOf(restLines, "more request line"))
		}
		ex.Other = other
	}
	if ex.TotalUSD > 0 {
		for i := range ex.Reasons {
			ex.Reasons[i].Share = ex.Reasons[i].CostUSD / ex.TotalUSD
		}
		if ex.Other != nil {
			ex.Other.Share = ex.Other.CostUSD / ex.TotalUSD
		}
	}
	return ex, nil
}

func nameOr(name, gone string, id int64) string {
	if name != "" {
		return name
	}
	return gone + " " + strconv.FormatInt(id, 10)
}

// splitRequestLine reads "POST /v1/x (queued 120ms for a free key)" as the
// method and the path.
func splitRequestLine(detail string) (method, path string, ok bool) {
	method, rest, ok := strings.Cut(strings.TrimSpace(detail), " ")
	if !ok || method == "" || strings.ToUpper(method) != method || !strings.HasPrefix(rest, "/") {
		return "", "", false
	}
	if i := strings.Index(rest, " ("); i >= 0 {
		rest = rest[:i]
	}
	if i := strings.IndexAny(rest, "?#"); i >= 0 {
		rest = rest[:i]
	}
	return method, rest, true
}

// foldPathIDs replaces path segments that look like ids (numbers, UUIDs,
// long hex or long mixed letter and digit tokens such as voice ids) with
// {id}, so requests to one endpoint group together.
func foldPathIDs(path string) string {
	segs := strings.Split(path, "/")
	for i, s := range segs {
		if looksLikeID(s) {
			segs[i] = "{id}"
		}
	}
	return strings.Join(segs, "/")
}

func looksLikeID(s string) bool {
	if s == "" {
		return false
	}
	var digits, letters, other, hex int
	for _, c := range s {
		switch {
		case c >= '0' && c <= '9':
			digits++
		case unicode.IsLetter(c):
			letters++
			if (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
				hex++
			}
		default:
			other++
		}
	}
	switch {
	case letters == 0 && other == 0: // 12345
		return true
	case len(s) == 36 && strings.Count(s, "-") == 4 && other == 4: // a UUID
		return true
	case other == 0 && digits > 0 && hex == letters && len(s) >= 12: // long hex
		return true
	case other <= 2 && digits >= 2 && letters >= 2 && len(s) >= 16: // a mixed token such as a voice id
		return true
	}
	return false
}

func providerWhy(r spendReason) string {
	who := "Requests with no app"
	if r.App != nil {
		who = r.App.Name
	}
	where := "a deleted service"
	if r.Service != nil {
		where = r.Service.Name
	}
	what := r.Operation
	if r.Offer != "" {
		what = r.Offer + " (" + r.Operation + ")"
	}
	if r.Operation == "lease" {
		return fmt.Sprintf("%s leased %s keys %s", who, where, times(r.Requests))
	}
	return fmt.Sprintf("%s called %s %s %s", who, where, what, times(r.Requests))
}

func aiWhy(r spendReason) string {
	feature := map[string]string{
		store.AIFeatureAssistant: "The Assistant",
		store.AIFeatureBuilder:   "The provider builder",
		store.AIFeatureFill:      "Form filling",
		"refresh":                "The provider refresh",
	}[r.Feature]
	if feature == "" {
		feature = "Claude (" + r.Feature + ")"
	}
	s := fmt.Sprintf("%s made %s to Claude", feature, countOf(r.Calls, "call"))
	if r.For != "" {
		s += " for " + r.For
	}
	if r.User != "" {
		s += ", run by " + r.User
	}
	return s
}

func times(n int64) string {
	if n == 1 {
		return "once"
	}
	return strconv.FormatInt(n, 10) + " times"
}

func countOf(n int64, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return strconv.FormatInt(n, 10) + " " + word + "s"
}
