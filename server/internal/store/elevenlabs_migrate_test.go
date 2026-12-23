package store

import (
	"context"
	"testing"
)

// ElevenLabs services left on the old round_robin default move to the
// sequential strategy, and so does the seeded provider's default; a strategy
// chosen on purpose stays.
func TestMigrateElevenLabsSequential(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s, err := openBaseline(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, sv := range []*Service{
		{Slug: "el", Name: "EL", Provider: "elevenlabs", BaseURL: "https://api.elevenlabs.io", AuthType: "header", AuthName: "xi-api-key", Strategy: "round_robin", MaxAttempts: 1},
		{Slug: "el2", Name: "EL2", Provider: "elevenlabs", BaseURL: "https://api.elevenlabs.io", AuthType: "header", AuthName: "xi-api-key", Strategy: "least_used", MaxAttempts: 1},
		{Slug: "other", Name: "O", Provider: "generic", BaseURL: "https://x.example", AuthType: "header", AuthName: "Authorization", Strategy: "round_robin", MaxAttempts: 1},
	} {
		if _, err := s.CreateService(ctx, sv); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.DB.Exec(`INSERT INTO providers(slug,name,builtin,source,spec,created_at,updated_at)
		VALUES('elevenlabs','ElevenLabs',1,'builtin','{"defaults":{"strategy":"round_robin","cooldown_sec":5}}',1,1)`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	want := map[string]string{"el": "sequential", "el2": "least_used", "other": "round_robin"}
	for slug, strategy := range want {
		var got string
		if err := s2.DB.QueryRow(`SELECT strategy FROM services WHERE slug=?`, slug).Scan(&got); err != nil || got != strategy {
			t.Fatalf("%s strategy %q (%v), want %q", slug, got, err, strategy)
		}
	}
	var def string
	if err := s2.DB.QueryRow(`SELECT json_extract(spec,'$.defaults.strategy') FROM providers WHERE slug='elevenlabs'`).Scan(&def); err != nil || def != "sequential" {
		t.Fatalf("provider default %q (%v), want sequential", def, err)
	}
}
