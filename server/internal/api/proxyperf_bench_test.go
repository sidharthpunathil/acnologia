package api

// Proxy and lease throughput, in process (no client socket): one service
// with 4 keys, one app token, an upstream that answers 200 at once. Each
// benchmark reports req/s, the p50 and p99 of one call, and the process CPU
// time per call, which stays steady on a busy machine when wall clock does
// not.
//
//	go test ./internal/api -run XXX -bench 'PerfProxy|PerfLease' -benchmem -benchtime=2s
//
// On a shared machine, build the test binary once per tree (go test -c) and
// run them in interleaved rounds, comparing medians.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// cpuTime is the process's user and system CPU time so far.
func cpuTime() time.Duration {
	var ru syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

func perfReport(b *testing.B, lat []time.Duration, el, cpu time.Duration) {
	b.StopTimer()
	if len(lat) == 0 {
		return
	}
	b.ReportMetric(float64(cpu.Microseconds())/float64(len(lat)), "cpu-µs/op")
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	b.ReportMetric(float64(len(lat))/el.Seconds(), "req/s")
	b.ReportMetric(float64(hpPct(lat, .50).Microseconds()), "p50-µs")
	b.ReportMetric(float64(hpPct(lat, .99).Microseconds()), "p99-µs")
}

func perfRun(b *testing.B, parallel bool, op func(h http.Handler, token string)) {
	e := newHPEnv(b)
	h := e.api.Router()
	for range 50 {
		op(h, e.token)
	}
	b.ReportAllocs()
	b.ResetTimer()
	start, cpu0 := time.Now(), cpuTime()
	if !parallel {
		lat := make([]time.Duration, 0, b.N)
		for range b.N {
			t := time.Now()
			op(h, e.token)
			lat = append(lat, time.Since(t))
		}
		perfReport(b, lat, time.Since(start), cpuTime()-cpu0)
		return
	}
	var mu sync.Mutex
	var all []time.Duration
	b.SetParallelism(8)
	b.RunParallel(func(pb *testing.PB) {
		var local []time.Duration
		for pb.Next() {
			t := time.Now()
			op(h, e.token)
			local = append(local, time.Since(t))
		}
		mu.Lock()
		all = append(all, local...)
		mu.Unlock()
	})
	perfReport(b, all, time.Since(start), cpuTime()-cpu0)
}

func perfProxyOp(b *testing.B) func(h http.Handler, token string) {
	return func(h http.Handler, token string) {
		req := httptest.NewRequest("GET", "/proxy/gen/v1/small", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			b.Errorf("proxy status %d %s", rec.Code, rec.Body.String())
		}
	}
}

// perfLeaseOp leases a key and reports it ok, so its slot is freed.
func perfLeaseOp(b *testing.B) func(h http.Handler, token string) {
	return func(h http.Handler, token string) {
		req := httptest.NewRequest("POST", "/api/v1/lease", strings.NewReader(`{"service":"gen"}`))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			b.Errorf("lease status %d %s", rec.Code, rec.Body.String())
			return
		}
		var l struct {
			LeaseID string `json:"lease_id"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &l)
		req = httptest.NewRequest("POST", "/api/v1/leases/"+l.LeaseID+"/report", strings.NewReader(`{"outcome":"ok"}`))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			b.Errorf("report status %d %s", rec.Code, rec.Body.String())
		}
	}
}

func BenchmarkPerfProxySeq(b *testing.B) { perfRun(b, false, perfProxyOp(b)) }
func BenchmarkPerfProxyPar(b *testing.B) { perfRun(b, true, perfProxyOp(b)) }
func BenchmarkPerfLeaseSeq(b *testing.B) { perfRun(b, false, perfLeaseOp(b)) }
func BenchmarkPerfLeasePar(b *testing.B) { perfRun(b, true, perfLeaseOp(b)) }
