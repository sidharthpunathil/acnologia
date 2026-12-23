package redact

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// captureHandler keeps the records a Handler passes on.
type captureHandler struct{ recs *[]slog.Record }

func (c captureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (c captureHandler) Handle(_ context.Context, r slog.Record) error {
	*c.recs = append(*c.recs, r)
	return nil
}
func (c captureHandler) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c captureHandler) WithGroup(string) slog.Handler      { return c }

func attrText(a slog.Attr) string {
	v := a.Value.Resolve()
	if v.Kind() == slog.KindGroup {
		var b strings.Builder
		for _, g := range v.Group() {
			b.WriteString(attrText(g) + " ")
		}
		return b.String()
	}
	return v.String()
}

// For any set of known secrets and any text holding them raw, query escaped
// or path escaped (alone, side by side or with a provider prefix in front),
// String removes every one, a second pass changes nothing, and log records
// through the Handler (message, string, error and grouped attributes) hold
// none of them either.
func TestPropRedactorRemovesKnownSecrets(t *testing.T) {
	secretGen := rapid.StringMatching(`(sk-|AIza|ghp_)?[A-Za-z0-9+/=:@._~-]{8,24}`)
	fill := rapid.StringMatching(`[a-z ,.:=&?/"]{0,12}`)
	rapid.Check(t, func(t *rapid.T) {
		secrets := rapid.SliceOfNDistinct(secretGen, 1, 4, rapid.ID[string]).Draw(t, "secrets")
		r := withKnownT(t, secrets...)
		var b strings.Builder
		for range rapid.IntRange(1, 6).Draw(t, "parts") {
			b.WriteString(fill.Draw(t, "fill"))
			s := rapid.SampledFrom(secrets).Draw(t, "secret")
			switch rapid.IntRange(0, 4).Draw(t, "form") {
			case 0:
				b.WriteString(s)
			case 1:
				b.WriteString(url.QueryEscape(s))
			case 2:
				b.WriteString(url.PathEscape(s))
			case 3:
				b.WriteString("https://api.example/v1?key=" + url.QueryEscape(s) + "&q=1")
			case 4:
				b.WriteString("Authorization: Bearer " + s)
			}
		}
		text := b.String()
		ctx := context.Background()
		out := r.String(ctx, text)
		for _, s := range secrets {
			for _, form := range []string{s, url.QueryEscape(s), url.PathEscape(s)} {
				if strings.Contains(out, form) {
					t.Fatalf("String(%q) = %q still holds %q", text, out, form)
				}
			}
		}
		if again := r.String(ctx, out); again != out {
			t.Fatalf("a second scrub changed %q to %q", out, again)
		}
		var recs []slog.Record
		h := NewHandler(captureHandler{&recs})
		h.Use(r)
		slog.New(h).Info(text, "s", text, "err", errors.New(text), slog.Group("g", "inner", text))
		for _, rec := range recs {
			logged := rec.Message
			rec.Attrs(func(a slog.Attr) bool { logged += " " + attrText(a); return true })
			for _, s := range secrets {
				if strings.Contains(logged, s) {
					t.Fatalf("log record %q still holds %q", logged, s)
				}
			}
		}
	})
}
