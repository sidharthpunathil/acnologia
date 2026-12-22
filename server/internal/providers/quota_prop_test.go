package providers

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// quotaFloat draws any number a provider might send: negatives, fractions,
// values past int64, and the non numbers a string field can hold.
var quotaFloat = rapid.OneOf(
	rapid.Float64(),
	rapid.Float64Range(-1e6, 1e6),
	rapid.SampledFrom([]float64{math.NaN(), math.Inf(1), math.Inf(-1), -5, -0.4, 0.5, 1e19, -1e19, 9.3e18, math.MaxInt64, math.MaxFloat64}),
)

func inCountRange(t *rapid.T, name string, v *int64) {
	if v != nil && (*v < 0 || *v > MaxCount) {
		t.Fatalf("%s = %d, outside [0, %d]", name, *v, int64(MaxCount))
	}
}

// Quota numbers read from a health check body or quota headers are nil or
// a count in [0, MaxCount], the same on every platform: no negative
// balance, and no float to int conversion past int64.
func TestPropQuotaReadingsBounded(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		body := map[string]any{}
		for _, f := range []string{"limit", "remaining", "used"} {
			if !rapid.Bool().Draw(t, "has_"+f) {
				continue
			}
			v := quotaFloat.Draw(t, f)
			if math.IsNaN(v) || math.IsInf(v, 0) || rapid.Bool().Draw(t, f+"_as_string") {
				body[f] = strconv.FormatFloat(v, 'g', -1, 64)
			} else {
				body[f] = v
			}
		}
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		s := Spec{BaseURL: "https://api.example.com", Auth: Auth{Type: "bearer"}, Health: &Health{Method: "GET", Path: "/me",
			Quota: &QuotaPaths{Limit: []string{"limit"}, Remaining: []string{"remaining"}, Used: []string{"used"}}}}
		c := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
		})}
		res, err := s.Check(context.Background(), c, "", "sk")
		if err != nil {
			t.Fatal(err)
		}
		inCountRange(t, "check limit", res.QuotaLimit)
		inCountRange(t, "check remaining", res.QuotaRemaining)

		h := http.Header{}
		h.Set("X-Limit", strconv.FormatFloat(quotaFloat.Draw(t, "hdr_limit"), 'g', -1, 64))
		h.Set("X-Remaining", strconv.FormatFloat(quotaFloat.Draw(t, "hdr_remaining"), 'g', -1, 64))
		hs := Spec{Quota: QuotaInfo{Headers: &QuotaHeaders{Limit: "X-Limit", Remaining: "X-Remaining"}}}
		q := hs.ReadQuota(h)
		inCountRange(t, "header limit", q.Limit)
		inCountRange(t, "header remaining", q.Remaining)
	})
}

// ClampCount is exact on whole numbers in range and saturates outside it.
func TestPropClampCount(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.Int64Range(0, 1<<52).Draw(t, "n")
		if got := ClampCount(float64(n)); got != n {
			t.Fatalf("ClampCount(%d) = %d", n, got)
		}
		f := quotaFloat.Draw(t, "f")
		got := ClampCount(f)
		if got < 0 || got > MaxCount {
			t.Fatalf("ClampCount(%v) = %d", f, got)
		}
		if f >= MaxCount && got != MaxCount {
			t.Fatalf("ClampCount(%v) = %d, want the cap", f, got)
		}
	})
}
