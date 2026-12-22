package store

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"time"
)

// SpendGroup is provider traffic through the pool that shares an app,
// service, key and request line (event detail) over a range.
type SpendGroup struct {
	AppID, ServiceID, KeyID int64
	Kind                    string
	Detail                  string
	Requests                int64
	CostUSD                 float64
	First, Last             int64
}

// AISpendGroup is Claude calls that share a feature, reference, user and
// model over a range.
type AISpendGroup struct {
	Feature, Ref, UserEmail, Model string
	UserID                         int64
	Calls                          int64
	CostUSD                        float64
	First, Last                    int64
}

// spendGroupsSQL reads the range through events_ts, as the usage report
// does, and groups by the request line so each endpoint can be explained.
const spendGroupsSQL = `SELECT COALESCE(e.app_id,0), COALESCE(e.service_id,0), COALESCE(e.key_id,0), e.kind, e.detail,
	COUNT(*), COALESCE(SUM(e.cost),0), MIN(e.ts), MAX(e.ts)
	FROM events e INDEXED BY events_ts
	WHERE e.ts>=? AND e.ts<? AND e.kind IN ('proxy','lease')`

// SpendTotal sums the provider traffic of a range over every group.
type SpendTotal struct {
	Groups, Requests int64
	CostUSD          float64
	// UnpricedRequests are the requests of groups that cost nothing.
	UnpricedRequests int64
	First, Last      int64
}

// SpendTotals sums what SpendGroups would return without its limit. The
// grouping runs in SQLite, so a range with very many request lines costs
// no memory here.
func (s *Store) SpendTotals(ctx context.Context, from, to time.Time, includeHidden bool) (SpendTotal, error) {
	q := `SELECT COUNT(*) AS n, COALESCE(SUM(e.cost),0) AS c, MIN(e.ts) AS f, MAX(e.ts) AS l
		FROM events e INDEXED BY events_ts
		WHERE e.ts>=? AND e.ts<? AND e.kind IN ('proxy','lease')`
	if !includeHidden {
		q += notHidden
	}
	q += ` GROUP BY COALESCE(e.app_id,0), COALESCE(e.service_id,0), COALESCE(e.key_id,0), e.kind, e.detail`
	var t SpendTotal
	err := s.r.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(n),0), COALESCE(SUM(c),0), COALESCE(SUM(CASE WHEN c=0 THEN n ELSE 0 END),0),
		COALESCE(MIN(f),0), COALESCE(MAX(l),0) FROM (`+q+`)`, from.Unix(), to.Unix()).
		Scan(&t.Groups, &t.Requests, &t.CostUSD, &t.UnpricedRequests, &t.First, &t.Last)
	return t, err
}

// SpendGroups is the provider traffic of [from, to) grouped by app, service,
// key and request line, the costliest (then busiest) limit groups. Apps
// choose their paths, so there may be one group per request; SpendTotals
// sums them all. Events of hidden keys are left out unless includeHidden is
// set.
func (s *Store) SpendGroups(ctx context.Context, from, to time.Time, includeHidden bool, limit int) ([]SpendGroup, error) {
	q := spendGroupsSQL
	if !includeHidden {
		q += notHidden
	}
	rows, err := s.r.QueryContext(ctx, q+` GROUP BY 1, 2, 3, 4, 5 ORDER BY 7 DESC, 6 DESC LIMIT ?`, from.Unix(), to.Unix(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SpendGroup
	for rows.Next() {
		var g SpendGroup
		if err := rows.Scan(&g.AppID, &g.ServiceID, &g.KeyID, &g.Kind, &g.Detail, &g.Requests, &g.CostUSD, &g.First, &g.Last); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// AISpendGroups is the Claude calls of [from, to) grouped by feature,
// reference, user and model.
func (s *Store) AISpendGroups(ctx context.Context, from, to time.Time) ([]AISpendGroup, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT feature, ref, user_email, COALESCE(MAX(user_id),0), model,
		COUNT(*), COALESCE(SUM(cost_usd),0), MIN(ts), MAX(ts)
		FROM ai_usage WHERE ts>=? AND ts<? GROUP BY feature, ref, user_email, model`, from.Unix(), to.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AISpendGroup
	for rows.Next() {
		var g AISpendGroup
		if err := rows.Scan(&g.Feature, &g.Ref, &g.UserEmail, &g.UserID, &g.Model, &g.Calls, &g.CostUSD, &g.First, &g.Last); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// SpendNames are the names a spend explanation shows for ids.
type SpendNames struct {
	Apps     map[int64]string
	Services map[int64]SpendService
	Keys     map[int64]string
}

// SpendService is what an explanation needs of a service.
type SpendService struct {
	Slug, Name, Provider string
}

// LookupSpendNames reads the names of the given apps, services and keys.
// Ids that no longer exist are absent from the maps.
func (s *Store) LookupSpendNames(ctx context.Context, apps, services, keys []int64) (SpendNames, error) {
	n := SpendNames{Apps: map[int64]string{}, Services: map[int64]SpendService{}, Keys: map[int64]string{}}
	each := func(q string, ids []int64, scan func(*sql.Rows) error) error {
		for len(ids) > 0 {
			batch := ids[:min(len(ids), 500)]
			ids = ids[len(batch):]
			args := make([]any, len(batch))
			for i, id := range batch {
				args[i] = id
			}
			rows, err := s.r.QueryContext(ctx, q+` WHERE id IN (?`+strings.Repeat(",?", len(batch)-1)+`)`, args...)
			if err != nil {
				return err
			}
			for rows.Next() {
				if err := scan(rows); err != nil {
					rows.Close()
					return err
				}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
		}
		return nil
	}
	if err := each(`SELECT id, name FROM apps`, apps, func(r *sql.Rows) error {
		var id int64
		var name string
		err := r.Scan(&id, &name)
		n.Apps[id] = name
		return err
	}); err != nil {
		return n, err
	}
	if err := each(`SELECT id, slug, name, provider FROM services`, services, func(r *sql.Rows) error {
		var id int64
		var sv SpendService
		err := r.Scan(&id, &sv.Slug, &sv.Name, &sv.Provider)
		n.Services[id] = sv
		return err
	}); err != nil {
		return n, err
	}
	err := each(`SELECT id, label FROM keys`, keys, func(r *sql.Rows) error {
		var id int64
		var label string
		err := r.Scan(&id, &label)
		n.Keys[id] = label
		return err
	})
	return n, err
}

// AIRefLabel says what a Claude call's reference was for: an Assistant
// conversation, a provider build run, a refresh run or a form. A thread's
// title is shown only to its owner (ownerID) or when showAll is set; others
// see that it was a conversation.
func (s *Store) AIRefLabel(ctx context.Context, ref string, viewerID int64, showAll bool) string {
	kind, idStr, ok := strings.Cut(ref, ":")
	if !ok {
		return ref
	}
	id, err := strconv.ParseInt(idStr, 10, 64)
	switch kind {
	case "thread":
		var title string
		var owner int64
		if err != nil || s.r.QueryRowContext(ctx, `SELECT title, user_id FROM chat_threads WHERE id=?`, id).Scan(&title, &owner) != nil {
			return "an Assistant conversation (deleted)"
		}
		if (showAll || owner == viewerID) && strings.TrimSpace(title) != "" {
			return "the Assistant conversation \"" + title + "\""
		}
		return "an Assistant conversation"
	case "run":
		var title, slug string
		if err != nil || s.r.QueryRowContext(ctx, `SELECT title, provider_slug FROM agent_runs WHERE id=?`, id).Scan(&title, &slug) != nil {
			return "a provider build (deleted)"
		}
		switch {
		case title != "":
			return "the provider build \"" + title + "\""
		case slug != "":
			return "the provider build for " + slug
		}
		return "a provider build"
	case "refresh":
		var trigger string
		if err != nil || s.r.QueryRowContext(ctx, `SELECT trigger FROM refresh_runs WHERE id=?`, id).Scan(&trigger) != nil {
			return "a provider refresh"
		}
		return "a provider refresh (" + trigger + ")"
	case "form":
		return "filling in the " + idStr + " form"
	}
	return ref
}
