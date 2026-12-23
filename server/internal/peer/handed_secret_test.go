package peer

import (
	"strings"
	"testing"
)

// The redactor masks a key's parts too, so a part that is a word or a
// phrase would let an owner blank that text on the receiver.
func TestCheckHandedSecretParts(t *testing.T) {
	t.Parallel()
	for _, s := range []string{
		`{"a":"Authorization","b":"application"}`,
		`{"k":"acn_srv_abcdefghijklmnop","p":"short-pw"}`,
		"user-login:short-pw-x",
		`{"k":"aaaaaaaaaaaaaaaaaaaa","p":"share revoked by someone"}`,
		"Handed over by",
		"the quarterly report draft",
	} {
		if checkHandedSecret(s) == nil {
			t.Errorf("accepted %q", s)
		}
	}
	for _, s := range []string{
		"ownerkey1-handover",
		"sk-abcdefghijklmnopqrstuvwxyz012345",
		"user-login:Zx9-long-password-123",
		`{"login":"someone@example.com","password":"Zx9-long-password-123"}`,
	} {
		if err := checkHandedSecret(s); err != nil {
			t.Errorf("refused %q: %v", s, err)
		}
	}
	if err := checkHandedSecret(`{"a":"Authorization","b":"application"}`); err == nil || !strings.Contains(err.Error(), "part") {
		t.Errorf("error %v", err)
	}
}
