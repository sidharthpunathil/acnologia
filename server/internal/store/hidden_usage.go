package store

import (
	"context"
	"time"
)

// WithoutHiddenUsage takes the traffic hidden keys served out of an app's
// usage and history, for someone who may not see hidden keys. The app's
// counters have no key, so the hidden part comes from the events (proxied
// calls and leases of hidden keys), as far back as their retention goes.
// Limits are still enforced, and checked, on the full counters.
func (s *Store) WithoutHiddenUsage(ctx context.Context, appID int64, u AppUsage, hist []UsageDay, at time.Time) (AppUsage, []UsageDay, error) {
	today := dayOf(at)
	month := today[:7] + "-01"
	since := month
	if len(hist) > 0 && hist[0].Day < since {
		since = hist[0].Day
	}
	from, err := time.Parse("2006-01-02", since)
	if err != nil {
		return u, hist, err
	}
	rows, err := s.r.QueryContext(ctx, `SELECT e.ts/86400,
		COALESCE(SUM(CASE WHEN e.kind IN ('proxy','lease') THEN 1 ELSE 0 END),0), COALESCE(SUM(e.cost),0)
		FROM events e WHERE e.app_id=? AND e.ts>=? AND e.key_id IN (SELECT id FROM keys WHERE hidden=1) GROUP BY 1`,
		appID, from.Unix())
	if err != nil {
		return u, hist, err
	}
	defer rows.Close()
	hidden := map[string]UsageDay{}
	for rows.Next() {
		var d int64
		var h UsageDay
		if err := rows.Scan(&d, &h.Requests, &h.Cost); err != nil {
			return u, hist, err
		}
		hidden[dayOf(time.Unix(d*86400, 0))] = h
	}
	if err := rows.Err(); err != nil {
		return u, hist, err
	}
	for day, h := range hidden {
		if day == today {
			u.TodayRequests, u.TodayCost = max(u.TodayRequests-h.Requests, 0), max(u.TodayCost-h.Cost, 0)
		}
		if day >= month && day <= today {
			u.MonthRequests, u.MonthCost = max(u.MonthRequests-h.Requests, 0), max(u.MonthCost-h.Cost, 0)
		}
	}
	out := make([]UsageDay, len(hist))
	for i, d := range hist {
		if h, ok := hidden[d.Day]; ok {
			d.Requests, d.Cost = max(d.Requests-h.Requests, 0), max(d.Cost-h.Cost, 0)
		}
		out[i] = d
	}
	return u, out, nil
}
