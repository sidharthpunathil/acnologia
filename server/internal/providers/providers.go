// Package providers knows how each upstream API signals rate limits, quota
// exhaustion and bad keys, and how to check a key's remaining quota.
package providers

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type Outcome string

const (
	OK             Outcome = "ok"
	RateLimited    Outcome = "rate_limited"
	QuotaExhausted Outcome = "quota_exhausted"
	Invalid        Outcome = "invalid"
	Error          Outcome = "error"
	// Busy means the key is healthy but at the provider's concurrency cap.
	// Rotate now, cool briefly, and do not escalate the backoff.
	Busy Outcome = "busy"
	// Banned means the provider suspended the account. Terminal until an
	// operator resets the key; health checks never revive it.
	Banned Outcome = "banned"
)

// Outcomes lists every outcome, in the order the dashboard shows them.
var Outcomes = []Outcome{OK, RateLimited, Busy, QuotaExhausted, Invalid, Banned, Error}

func ParseOutcome(s string) (Outcome, bool) {
	switch o := Outcome(s); o {
	case OK, RateLimited, Busy, QuotaExhausted, Invalid, Banned, Error:
		return o, true
	}
	return "", false
}

// Rotates reports whether the outcome is the key's fault, so another key may succeed.
func (o Outcome) Rotates() bool {
	return o == RateLimited || o == Busy || o == QuotaExhausted || o == Invalid || o == Banned
}

// ProviderFault reports whether the outcome says the provider itself is
// failing, which is what the circuit breaker counts.
func (o Outcome) ProviderFault() bool { return o == Error }

type Result struct {
	Outcome    Outcome
	RetryAfter time.Duration
	ResetAt    *time.Time
	Message    string
	// Quota is what the response headers said about the key's quota, when
	// the spec names quota headers.
	Quota QuotaReading
}

// QuotaReading is quota state read from response headers. Nil fields were absent.
type QuotaReading struct {
	Limit     *int64
	Remaining *int64
	ResetAt   *time.Time
}

func (q QuotaReading) Empty() bool { return q.Limit == nil && q.Remaining == nil && q.ResetAt == nil }

type CheckResult struct {
	Valid          bool
	QuotaLimit     *int64
	QuotaRemaining *int64
	ResetAt        *time.Time
	CooldownUntil  *time.Time
	Message        string
	// HTTPStatus is the health endpoint's status code, when one was called.
	HTTPStatus int
}

// MaxRetryAfter caps any wait an upstream asks for. A larger value is
// almost certainly an error, and an uncapped one could park a key for years.
const MaxRetryAfter = 24 * time.Hour

// ClampSeconds turns a seconds value into a duration in [0, MaxRetryAfter]
// without overflowing.
func ClampSeconds(f float64) time.Duration {
	if !(f > 0) { // also catches NaN
		return 0
	}
	if f >= MaxRetryAfter.Seconds() {
		return MaxRetryAfter
	}
	return time.Duration(f * float64(time.Second))
}

// MaxCount caps a quota number read from a provider. It is far past any
// real quota and leaves room to add and subtract without overflowing.
const MaxCount = 1 << 62

// ClampCount turns a quota number into a count in [0, MaxCount]. A negative
// balance is nothing left, and a huge or non numeric value cannot overflow
// the conversion, which Go leaves to the platform.
func ClampCount(f float64) int64 {
	if !(f > 0) { // also catches NaN
		return 0
	}
	if f >= MaxCount {
		return MaxCount
	}
	return int64(math.Round(f))
}

// ParseRetryAfter reads a Retry-After header in seconds or HTTP date form.
func ParseRetryAfter(h http.Header) time.Duration {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		return ClampSeconds(float64(n))
	}
	if t, err := http.ParseTime(v); err == nil {
		return min(max(time.Until(t), 0), MaxRetryAfter)
	}
	return 0
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}
