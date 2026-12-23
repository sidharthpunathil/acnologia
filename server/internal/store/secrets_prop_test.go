package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"

	"pgregory.net/rapid"
)

// secretPlaces put one encrypted blob in each place that holds secrets.
var secretPlaces = map[string]func(s *Store, svc *Service, n int, blob []byte) error{
	"key": func(s *Store, svc *Service, n int, blob []byte) error {
		_, _, err := s.CreateKeys(context.Background(), []NewKey{{ServiceID: svc.ID, Label: "k", SecretEnc: blob, SecretFP: fmt.Sprint("fp-", n)}})
		return err
	},
	"trashed key": func(s *Store, svc *Service, n int, blob []byte) error {
		ks, _, err := s.CreateKeys(context.Background(), []NewKey{{ServiceID: svc.ID, Label: "t", SecretEnc: blob, SecretFP: fmt.Sprint("fp-", n)}})
		if err != nil {
			return err
		}
		_, err = s.DB.Exec(`UPDATE keys SET deleted_at=1 WHERE id=?`, ks[0].ID)
		return err
	},
	"webhook url": func(s *Store, _ *Service, _ int, blob []byte) error {
		_, err := s.DB.Exec(`INSERT INTO webhooks(name,url_enc,created_at) VALUES('h',?,1)`, blob)
		return err
	},
	"webhook secret": func(s *Store, _ *Service, _ int, blob []byte) error {
		_, err := s.DB.Exec(`INSERT INTO webhooks(name,url_enc,secret_enc,created_at) VALUES('h','',?,1)`, blob)
		return err
	},
	"egress proxy": func(s *Store, _ *Service, _ int, blob []byte) error {
		_, err := s.DB.Exec(`INSERT INTO egress_proxies(name,url_enc,created_at) VALUES('e',?,1)`, blob)
		return err
	},
	"peer token": func(s *Store, _ *Service, n int, blob []byte) error {
		_, err := s.DB.Exec(`INSERT INTO peer_links(peer_id,peer_url,peer_public_key,remote_share_id,token_enc,status,prefix,created_at)
			VALUES('p','https://p.example','pk',?,?,'active','p',1)`, fmt.Sprint("sh-", n), blob)
		return err
	},
	"oauth client secret": func(s *Store, svc *Service, _ int, blob []byte) error {
		_, err := s.DB.Exec(`INSERT INTO service_oauth_clients(service_id,client_id,client_secret_enc,updated_at) VALUES(?,'c',?,1)
			ON CONFLICT(service_id) DO UPDATE SET client_secret_enc=excluded.client_secret_enc`, svc.ID, blob)
		return err
	},
	"oauth refresh token": func(s *Store, svc *Service, n int, blob []byte) error {
		ks, _, err := s.CreateKeys(context.Background(), []NewKey{{ServiceID: svc.ID, Label: "o", SecretEnc: blob, SecretFP: fmt.Sprint("fp-", n)}})
		if err != nil {
			return err
		}
		_, err = s.DB.Exec(`INSERT INTO oauth_credentials(key_id,service_id,refresh_enc,connected_at,updated_at) VALUES(?,?,?,1,1)`, ks[0].ID, svc.ID, blob)
		return err
	},
	"provider build test key": func(s *Store, _ *Service, _ int, blob []byte) error {
		_, err := s.DB.Exec(`INSERT INTO agent_runs(kind,status,input,test_key_enc,created_at) VALUES('build','running','{}',?,1)`, blob)
		return err
	},
}

// A secret written under master key A opens only with A: VerifySecrets
// fails for a key that cannot open a secret in any place that holds them,
// trashed keys and OAuth secrets included, and passes for the right key.
func TestPropVerifySecretsRefusesWrongKey(t *testing.T) {
	t.Parallel()
	names := make([]string, 0, len(secretPlaces))
	for n := range secretPlaces {
		names = append(names, n)
	}
	decryptWith := func(k byte) func([]byte) (string, error) {
		return func(b []byte) (string, error) {
			if len(b) == 0 || b[0] != k {
				return "", errors.New("cipher: message authentication failed")
			}
			return string(b[1:]), nil
		}
	}
	n := 0
	tmpl := templateDir(t)
	rapid.Check(t, func(rt *rapid.T) {
		s, err := Open(freshCopy(t, rt, tmpl))
		if err != nil {
			rt.Fatal(err)
		}
		defer s.Close()
		svc, err := s.CreateService(context.Background(), &Service{Slug: "svc", Name: "Svc", Provider: "generic", BaseURL: "https://x.example",
			AuthType: "header", AuthName: "Authorization", Strategy: "round_robin", CooldownSec: 60, MaxAttempts: 3})
		if err != nil {
			rt.Fatal(err)
		}
		// Each place holds secrets under one key: A, the key this database
		// was made with.
		places := rapid.SliceOfDistinct(rapid.SampledFrom(names), func(s string) string { return s }).Draw(rt, "places")
		for _, p := range places {
			for range rapid.IntRange(1, 2).Draw(rt, "rows") {
				n++
				if err := secretPlaces[p](s, svc, n, append([]byte{'A'}, bytes.Repeat([]byte{'s'}, 8)...)); err != nil {
					rt.Fatalf("%s: %v", p, err)
				}
			}
		}
		ctx := context.Background()
		if err := s.VerifySecrets(ctx, decryptWith('A')); err != nil {
			rt.Fatalf("the right key fails with secrets in %v: %v", places, err)
		}
		err = s.VerifySecrets(ctx, decryptWith('B'))
		if len(places) > 0 && err == nil {
			rt.Fatalf("a wrong key passes with secrets in %v", places)
		}
		if len(places) == 0 && err != nil {
			rt.Fatalf("an empty database fails a key: %v", err)
		}
	})
}
