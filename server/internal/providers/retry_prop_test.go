package providers

import (
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// retryValue draws what an upstream can put in a Retry-After header or a
// retry field: integers near the int64 limits, negatives, fractions, NaN
// and infinities, HTTP dates far in the past and future, and junk.
func retryValue(t *rapid.T, label string) string {
	switch rapid.IntRange(0, 5).Draw(t, label+"_kind") {
	case 0:
		return strconv.FormatInt(rapid.Int64().Draw(t, label), 10)
	case 1:
		return strconv.FormatInt(rapid.SampledFrom([]int64{0, 1, -1, 86399, 86400, 86401, math.MaxInt64, math.MinInt64,
			math.MaxInt64 / int64(time.Second), math.MaxInt64/int64(time.Second) + 1}).Draw(t, label), 10)
	case 2:
		return strconv.FormatFloat(quotaFloat.Draw(t, label), 'g', -1, 64)
	case 3:
		d := time.Duration(rapid.Int64Range(-1e6, 1e7).Draw(t, label)) * time.Hour
		return time.Now().Add(d).UTC().Format(http.TimeFormat)
	case 4:
		return rapid.SampledFrom([]string{"", " ", "junk", "1e400", "-1e400", "NaN", "Inf", "+Inf", "0x10", "99999999999999999999", " 30 "}).Draw(t, label)
	}
	return rapid.String().Draw(t, label)
}

func inRetryRange(t *rapid.T, what, in string, d time.Duration) {
	if d < 0 || d > MaxRetryAfter {
		t.Fatalf("%s(%q) = %v, outside [0, %v]", what, in, d, MaxRetryAfter)
	}
}

// Every wait read from an upstream is in [0, MaxRetryAfter]: a Retry-After
// header (seconds or a date), a fixed or body field retry, and ClampSeconds
// on any number, so no value overflows a duration or parks a key for years.
func TestPropRetryAfterBounded(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		v := retryValue(t, "value")
		h := http.Header{}
		h.Set("Retry-After", v)
		inRetryRange(t, "ParseRetryAfter", v, ParseRetryAfter(h))
		if d, err := parseSeconds(v); err == nil {
			inRetryRange(t, "parseSeconds", v, d)
		}
		f := quotaFloat.Draw(t, "seconds")
		inRetryRange(t, "ClampSeconds", strconv.FormatFloat(f, 'g', -1, 64), ClampSeconds(f))

		hh := http.Header{}
		hh.Set("X-Wait", v)
		inRetryRange(t, "header rule", v, (&RetryAfter{Source: "header", Value: "X-Wait"}).resolve(hh, func() any { return nil }))
		inRetryRange(t, "fixed rule", v, (&RetryAfter{Source: "fixed", Value: v}).resolve(http.Header{}, func() any { return nil }))
		var body any
		if n, err := strconv.ParseFloat(v, 64); err == nil && !math.IsNaN(n) && !math.IsInf(n, 0) {
			body = map[string]any{"retry": n}
		} else {
			body = map[string]any{"retry": v}
		}
		raw, _ := json.Marshal(body)
		var parsed any
		_ = json.Unmarshal(raw, &parsed)
		inRetryRange(t, "body_json rule", v, (&RetryAfter{Source: "body_json", Value: "retry"}).resolve(http.Header{}, func() any { return parsed }))
	})
}
