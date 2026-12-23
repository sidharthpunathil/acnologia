// Package worker runs periodic housekeeping: daily usage reset, reviving
// exhausted keys, health checks, and pruning old rows.
package worker

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/sidharthpunathil/acnologia/server/internal/notify"
	"github.com/sidharthpunathil/acnologia/server/internal/pool"
	"github.com/sidharthpunathil/acnologia/server/internal/providers"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

type Worker struct {
	Store *store.Store
	Pool  *pool.Pool
	// HealthInterval is the environment's key health check interval. The
	// interval in effect is read from the store on every pass (a superadmin
	// can change it on the Settings page), with this as the fallback.
	HealthInterval time.Duration
	Retention      time.Duration
	// Peers refreshes the shares other servers gave this one, every
	// PeerInterval. Nil turns it off.
	Peers        interface{ SyncAll(context.Context) }
	PeerInterval time.Duration
	// Refresh checks once a minute whether the provider offers refresh is
	// due, and starts or resumes it. Nil turns it off.
	Refresh interface{ Tick(context.Context) }
	// Sharing runs once a minute: it deletes handed over keys whose lease
	// ended (no network needed) and applies share timers. Nil turns it off.
	Sharing interface{ Tick(context.Context) }

	lastPrune time.Time
	// cooling is the rest each key was last reported for (alerts.go).
	cooling map[int64]time.Time
	// emit stands in for Pool.Notify.Emit in tests.
	emit func(notify.Event)
}

// Run does housekeeping every 30 seconds. Health checks run in their own
// loop: they make one upstream call per key and can take minutes, which must
// not delay freeing expired lease slots or reviving exhausted keys.
//
// Run returns once ctx has ended and every loop it started has returned, so
// a caller can close the store after it.
func (w *Worker) Run(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	// Always running: the interval can be turned on from the Settings page
	// without a restart. A pass with the interval off does nothing.
	wg.Go(func() { w.runHealth(ctx) })
	// Folds proxied calls into per endpoint evidence (endpoint_stats.go).
	wg.Go(func() { w.runEndpointStats(ctx) })
	if w.Peers != nil && w.PeerInterval > 0 {
		wg.Go(func() { w.runPeers(ctx) })
	}
	if w.Refresh != nil {
		wg.Go(func() { w.runRefresh(ctx) })
	}
	if w.Sharing != nil {
		wg.Go(func() { w.runSharing(ctx) })
	}
	if w.Pool != nil && w.Pool.Notify != nil {
		wg.Go(func() { w.runAlerts(ctx) })
	}
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	w.tick(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			w.tick(ctx)
		}
	}
}

// runPeers syncs every peer link's manifest on its own loop: each sync is a
// call to another server and must not hold up housekeeping.
func (w *Worker) runPeers(ctx context.Context) {
	t := time.NewTicker(w.PeerInterval)
	defer t.Stop()
	w.Peers.SyncAll(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			w.Peers.SyncAll(ctx)
		}
	}
}

// runSharing runs the sharing housekeeping every minute, on its own loop:
// a timer that revokes a handover share pushes to another server.
func (w *Worker) runSharing(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	w.Sharing.Tick(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			w.Sharing.Tick(ctx)
		}
	}
}

// runRefresh asks the offers refresh every minute whether a run is due. A
// run itself goes on in the background, so this never waits on Claude.
func (w *Worker) runRefresh(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			w.Refresh.Tick(ctx)
		}
	}
}

func (w *Worker) runHealth(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	w.healthChecks(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			w.healthChecks(ctx)
		}
	}
}

func (w *Worker) tick(ctx context.Context) {
	w.resetDaily(ctx, time.Now())
	if n := w.Pool.SweepLeases(); n > 0 {
		slog.Info("released expired lease slots", "count", n)
	}
	if n, err := w.Store.ReactivateExhausted(ctx); err == nil && n > 0 {
		slog.Info("reactivated exhausted keys", "count", n)
	}
	if time.Since(w.lastPrune) >= 10*time.Minute {
		if err := w.Store.Prune(ctx, w.Retention); err != nil {
			slog.Warn("prune failed", "err", err)
		} else {
			w.lastPrune = time.Now()
		}
		// Finished jobs are kept a week; notification marks outlive the
		// longest period they guard (a month).
		_ = w.Store.PruneJobs(ctx, 7*24*time.Hour)
		_ = w.Store.PruneMarks(ctx, 62*24*time.Hour)
	}
}

// resetDaily zeroes the keys' usage today once a UTC day has begun. The
// store checks and moves the day mark in the same transaction as the reset,
// so a failed write leaves both for the next tick and never resets twice.
func (w *Worker) resetDaily(ctx context.Context, now time.Time) {
	if _, err := w.Store.ResetDailyUsage(ctx, now.UTC().Format("2006-01-02")); err != nil {
		slog.Warn("daily usage reset failed", "err", err)
	}
}

// healthChecks re-checks keys whose last check is older than the interval.
// Exhausted keys are rechecked hourly so they come back as soon as quota resets.
func (w *Worker) healthChecks(ctx context.Context) {
	every := w.Store.HealthInterval(ctx, w.HealthInterval)
	if every <= 0 {
		return
	}
	svcs, err := w.Store.ListServices(ctx)
	if err != nil {
		return
	}
	now := time.Now()
	for _, sv := range svcs {
		if providers.Get(sv.Provider).Health == nil {
			continue // no free endpoint to test keys with
		}
		keys, err := w.Store.ListKeys(ctx, sv.ID, true)
		if err != nil {
			continue
		}
		for _, k := range keys {
			if k.Status == store.StatusDisabled || k.Status == store.StatusBanned || (k.Hidden && !sv.TargetTrusted) {
				continue
			}
			// A check is one more request; do not push a capped key over its limit.
			if lim := k.ConcurrencyLimit(sv); lim > 0 && w.Pool.InFlight()[k.ID] >= lim {
				continue
			}
			interval := every
			if k.Status == store.StatusExhausted && interval > time.Hour {
				interval = time.Hour
			}
			if k.LastCheckedAt != nil && now.Sub(*k.LastCheckedAt) < interval {
				continue
			}
			cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			if err := w.Pool.Check(cctx, sv, k); err != nil && !errors.Is(err, pool.ErrNoHealthCheck) {
				slog.Warn("health check failed", "service", sv.Slug, "key", k.ID, "err", err)
			}
			cancel()
		}
	}
}
