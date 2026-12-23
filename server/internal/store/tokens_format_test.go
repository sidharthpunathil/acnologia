package store

import "testing"

// A token another server hands over is kept and masked as a secret, so only
// the shape this server mints is taken, never a phrase behind the prefix.
func TestWellFormedAppToken(t *testing.T) {
	t.Parallel()
	for tok, want := range map[string]bool{
		"acn_" + "Abcdefghijklmnopqrstuvwxyz0123456789-_ABCDEF": true,
		"cog_" + "Abcdefghijklmnopqrstuvwxyz0123456789-_ABCDEF": true,
		"acn_:share revoked by":                                 false,
		"acn_short":                                             false,
		"acn_" + "Abcdefghijklmnopqrstuvwxyz0123456789:ABCDEF":  false,
		"acn_" + "Abcdefghijklmnopqrstuvwxyz 123456789-ABCDEF":  false,
		"acnadm_Abcdefghijklmnopqrstuvwxyz0123456789-_ABCDEF":   false,
		"": false,
	} {
		if got := WellFormedAppToken(tok); got != want {
			t.Errorf("WellFormedAppToken(%q) = %v, want %v", tok, got, want)
		}
	}
}
