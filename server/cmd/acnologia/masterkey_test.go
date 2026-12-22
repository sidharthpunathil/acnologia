package main

import (
	"bytes"
	"context"
	"testing"

	"github.com/sidharthpunathil/acnologia/server/internal/crypto"
	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// A database from before the check value, holding secrets but no live key,
// refuses a different master key instead of taking it and mixing two.
func TestCheckMasterKeyWithoutLiveKeys(t *testing.T) {
	right, _ := crypto.New(bytes.Repeat([]byte{1}, 32))
	wrong, _ := crypto.New(bytes.Repeat([]byte{2}, 32))
	for name, put := range map[string]func(st *store.Store, blob []byte) error{
		"trashed key only": func(st *store.Store, blob []byte) error {
			ctx := context.Background()
			sv, err := st.CreateService(ctx, &store.Service{Slug: "svc", Name: "Svc", Provider: "generic", BaseURL: "https://x.example",
				AuthType: "header", AuthName: "Authorization", Strategy: "round_robin", CooldownSec: 60, MaxAttempts: 3})
			if err != nil {
				return err
			}
			ks, _, err := st.CreateKeys(ctx, []store.NewKey{{ServiceID: sv.ID, Label: "k", SecretEnc: blob, SecretFP: "fp"}})
			if err != nil {
				return err
			}
			_, err = st.DB.Exec(`UPDATE keys SET deleted_at=1 WHERE id=?`, ks[0].ID)
			return err
		},
		"webhook only": func(st *store.Store, blob []byte) error {
			_, err := st.DB.Exec(`INSERT INTO webhooks(name,url_enc,created_at) VALUES('h',?,1)`, blob)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			st, err := store.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			blob, err := right.Encrypt("secret")
			if err != nil {
				t.Fatal(err)
			}
			if err := put(st, blob); err != nil {
				t.Fatal(err)
			}
			if err := checkMasterKey(st, wrong); err == nil {
				t.Fatal("a wrong master key was accepted")
			}
			if _, found, _ := st.LookupMeta(context.Background(), "master_key_check"); found {
				t.Fatal("a refused key stored a check value")
			}
			if err := checkMasterKey(st, right); err != nil {
				t.Fatalf("the right key: %v", err)
			}
			if err := checkMasterKey(st, wrong); err == nil {
				t.Fatal("a wrong master key was accepted once the check value was stored")
			}
		})
	}
}
