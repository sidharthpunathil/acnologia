package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/sidharthpunathil/acnologia/server/internal/redact"
)

// The store is where text meets the database, so it is the choke point for
// redaction: event, audit, agent step, run and webhook error text, and key
// last_error, all go through Scrub before they are written. The redactor is
// attached by the server at startup (it needs the Box to decrypt the pool);
// without one, Scrub still applies context extras and patterns.

// SetRedactor attaches the Redactor used by Scrub.
func (s *Store) SetRedactor(r *redact.Redactor) { s.red.Store(r) }

// Redactor returns the attached Redactor, or nil.
func (s *Store) Redactor() *redact.Redactor {
	if s == nil {
		return nil
	}
	return s.red.Load()
}

// Scrub removes known and pattern matched secrets from text before it is
// stored, logged or sent anywhere. Call it before BeginTx, never inside a
// transaction: a stale redactor reloads, and a reload that needed the one
// writer connection the transaction holds would wait for it forever.
// SecretBlobs reads through the read pool for the same reason.
func (s *Store) Scrub(ctx context.Context, text string) string {
	return s.Redactor().String(ctx, text)
}

// keysChanged tells the redactor to reload the pool's secrets.
func (s *Store) keysChanged() { s.Redactor().Invalidate() }

// secretSources are the queries for the encrypted secrets the redactor
// should know: pool keys (trashed ones too), webhook URLs and signing
// secrets, egress proxy URLs, the share tokens this server holds for other
// servers, and OAuth client secrets and every connected account's refresh
// and access tokens.
var secretSources = []string{
	`SELECT secret_enc FROM keys`,
	`SELECT url_enc FROM webhooks`,
	`SELECT secret_enc FROM webhooks WHERE secret_enc IS NOT NULL`,
	`SELECT url_enc FROM egress_proxies`,
	`SELECT token_enc FROM peer_links WHERE token_enc IS NOT NULL`,
	`SELECT client_secret_enc FROM service_oauth_clients WHERE client_secret_enc IS NOT NULL`,
	`SELECT refresh_enc FROM oauth_credentials WHERE refresh_enc IS NOT NULL`,
	`SELECT access_enc FROM oauth_credentials WHERE access_enc IS NOT NULL`,
}

// VerifySecrets decrypts one stored secret from every place that holds
// them (secretSources, and the test keys of a provider build) and returns
// the first failure. With no master key check value stored yet, it is how
// startup tells a wrong master key from the right one: a database with
// only trashed keys, webhooks or OAuth secrets would otherwise take a new
// key and mix two in one table.
func (s *Store) VerifySecrets(ctx context.Context, decrypt func([]byte) (string, error)) error {
	for _, q := range slices.Concat(secretSources, []string{
		`SELECT test_key_enc FROM agent_runs WHERE test_key_enc IS NOT NULL`,
		`SELECT test_keys_enc FROM agent_runs WHERE test_keys_enc IS NOT NULL`,
	}) {
		var b []byte
		err := s.DB.QueryRowContext(ctx, q+` LIMIT 1`).Scan(&b)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if len(b) == 0 {
			continue
		}
		if _, err := decrypt(b); err != nil {
			return fmt.Errorf("%s: %w", strings.TrimPrefix(q, "SELECT "), err)
		}
	}
	return nil
}

// SecretBlobs returns every encrypted secret the redactor should know
// (secretSources).
func (s *Store) SecretBlobs(ctx context.Context) ([][]byte, error) {
	out := [][]byte{}
	for _, q := range secretSources {
		// The read pool: a reload must never wait for the writer, which
		// the caller may be holding.
		rows, err := s.rd.QueryContext(ctx, q)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var b []byte
			if err := rows.Scan(&b); err != nil {
				rows.Close()
				return nil, err
			}
			if len(b) > 0 {
				out = append(out, b)
			}
		}
		err = rows.Close()
		if err == nil {
			err = rows.Err()
		}
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
