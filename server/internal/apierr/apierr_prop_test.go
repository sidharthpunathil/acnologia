package apierr

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// TestPropEnvelopeComplete (AE1): for every registered code and any
// message, the envelope written on a response carries the registry's hint,
// its fix when it has one and a doc link, the message as given, exactly one
// X-Request-Id equal to request_id (a preset one is kept), and a
// retry_after_sec that is absent or at least 0 whatever Retry-After says.
// An unknown code still gets the errors doc.
func TestPropEnvelopeComplete(t *testing.T) {
	codes := Codes()
	if len(codes) == 0 {
		t.Fatal("no codes")
	}
	rapid.Check(t, func(t *rapid.T) {
		code := rapid.OneOf(rapid.SampledFrom(codes), rapid.SampledFrom([]string{"not_a_code", ""})).Draw(t, "code")
		msg := rapid.String().Draw(t, "message")
		w := httptest.NewRecorder()
		preset := ""
		if rapid.Bool().Draw(t, "preset id") {
			preset = "req_" + rapid.StringMatching(`[A-Za-z0-9]{6,12}`).Draw(t, "id")
			w.Header().Set("X-Request-Id", preset)
		}
		retry := ""
		switch rapid.IntRange(0, 5).Draw(t, "retry-after") {
		case 1:
			retry = strconv.Itoa(rapid.IntRange(0, 1<<20).Draw(t, "seconds"))
		case 2:
			retry = strconv.Itoa(rapid.IntRange(-1000, -1).Draw(t, "negative"))
		case 3:
			retry = time.Now().Add(-time.Duration(rapid.IntRange(1, 1e6).Draw(t, "past")) * time.Second).UTC().Format(http.TimeFormat)
		case 4:
			retry = time.Now().Add(time.Duration(rapid.IntRange(1, 1e6).Draw(t, "future")) * time.Second).UTC().Format(http.TimeFormat)
		case 5:
			retry = rapid.SampledFrom([]string{"soon", "1.5", " 7 ", "-0", "+3"}).Draw(t, "junk")
		}
		if retry != "" {
			w.Header().Set("Retry-After", retry)
		}
		e := Envelope(w, code, msg)
		raw, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if got["code"] != code || got["message"] != toValidUTF8(msg) {
			t.Fatalf("code %v message %q, sent %q %q", got["code"], got["message"], code, msg)
		}
		ids := w.Header().Values("X-Request-Id")
		if len(ids) != 1 || got["request_id"] != ids[0] || preset != "" && ids[0] != preset {
			t.Fatalf("X-Request-Id %q, request_id %v, preset %q", ids, got["request_id"], preset)
		}
		if v, ok := got["retry_after_sec"]; ok {
			if n, _ := v.(float64); n < 0 {
				t.Fatalf("retry_after_sec %v from %q", v, retry)
			}
		}
		h, known := Lookup(code)
		doc, _ := got["doc_url"].(string)
		if !known {
			if doc != DocPath {
				t.Fatalf("unknown code %q got doc %q", code, doc)
			}
			return
		}
		if got["hint"] != h.Hint || h.Hint == "" || doc != h.DocURL(code) || doc == "" {
			t.Fatalf("%s: hint %v doc %q, registry %q %q", code, got["hint"], doc, h.Hint, h.DocURL(code))
		}
		if _, hasFix := got["fix"]; hasFix == h.Fix.Empty() {
			t.Fatalf("%s: fix %v, registry %+v", code, got["fix"], h.Fix)
		}
	})
}

// toValidUTF8 is how encoding/json writes a string with invalid UTF-8.
func toValidUTF8(s string) string {
	b, _ := json.Marshal(s)
	var out string
	_ = json.Unmarshal(b, &out)
	return out
}
