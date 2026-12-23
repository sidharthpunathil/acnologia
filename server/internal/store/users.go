package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const userCols = `id, email, name, password_hash, role, disabled, created_at, last_login_at`

func scanUser(row interface{ Scan(...any) error }) (*User, error) {
	var u User
	var created int64
	var last sql.NullInt64
	var disabled int
	if err := row.Scan(&u.ID, &u.Email, &u.Name, &u.PasswordHash, &u.Role, &disabled, &created, &last); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	u.Disabled = disabled == 1
	u.CreatedAt = time.Unix(created, 0).UTC()
	u.LastLoginAt = toTime(last)
	return &u, nil
}

func (s *Store) CountUsers(ctx context.Context) (int, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

func (s *Store) CountSuperadmins(ctx context.Context) (int, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE role='superadmin' AND disabled=0`).Scan(&n)
	return n, err
}

// CreateUser adds a user under an id no user had before (usersHighWater).
func (s *Store) CreateUser(ctx context.Context, email, name, hash string, role Role) (*User, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	id, err := nextID(ctx, tx, usersHighWater, "users_seq")
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO users(id,email,name,password_hash,role,created_at) VALUES(?,?,?,?,?,?)`,
		id, email, name, hash, role, now()); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetUser(ctx, id)
}

func (s *Store) GetUser(ctx context.Context, id int64) (*User, error) {
	return scanUser(s.DB.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE id=?`, id))
}

func (s *Store) GetUserByEmail(ctx context.Context, email string) (*User, error) {
	return scanUser(s.DB.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE email=?`, email))
}

func (s *Store) ListUsers(ctx context.Context) ([]*User, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+userCols+` FROM users ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*User{}
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// ErrLastSuperadmin refuses a write that would leave users but no active
// superadmin.
var ErrLastSuperadmin = errors.New("keep at least one active superadmin")

// keepsSuperadmin refuses, inside tx, a write that took the last active
// superadmin away: wasActive says the user it changed was one before. The
// count runs in the write's own transaction on the single writer, so two
// concurrent demotions or deletions cannot both see another one left.
func keepsSuperadmin(ctx context.Context, tx *sql.Tx, wasActive bool) error {
	if !wasActive {
		return nil
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE role='superadmin' AND disabled=0`).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return ErrLastSuperadmin
	}
	return nil
}

// activeSuperadmin reports whether user id is an active superadmin, read
// inside tx.
func activeSuperadmin(ctx context.Context, tx *sql.Tx, id int64) (bool, error) {
	var n int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE id=? AND role='superadmin' AND disabled=0`, id).Scan(&n)
	return n > 0, err
}

type UserPatch struct {
	Name         *string
	Role         *Role
	Disabled     *bool
	PasswordHash *string
}

// UpdateUser applies the patch. A role or disabled change that would leave
// no active superadmin is refused with ErrLastSuperadmin.
func (s *Store) UpdateUser(ctx context.Context, id int64, p UserPatch) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	wasSuper, err := activeSuperadmin(ctx, tx, id)
	if err != nil {
		return err
	}
	if p.Name != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE users SET name=? WHERE id=?`, *p.Name, id); err != nil {
			return err
		}
	}
	if p.Role != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE users SET role=? WHERE id=?`, *p.Role, id); err != nil {
			return err
		}
	}
	if p.Disabled != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE users SET disabled=? WHERE id=?`, b2i(*p.Disabled), id); err != nil {
			return err
		}
		if *p.Disabled {
			if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id=?`, id); err != nil {
				return err
			}
		}
	}
	if p.PasswordHash != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE users SET password_hash=? WHERE id=?`, *p.PasswordHash, id); err != nil {
			return err
		}
	}
	if err := keepsSuperadmin(ctx, tx, wasSuper); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteUser removes the user, and with it the admin write answers kept
// for their Idempotency-Keys, some of which hold a token shown once. The
// last active superadmin is never deleted (ErrLastSuperadmin).
func (s *Store) DeleteUser(ctx context.Context, id int64) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	wasSuper, err := activeSuperadmin(ctx, tx, id)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM users WHERE id=?`, id); err != nil {
		return err
	}
	if err := keepsSuperadmin(ctx, tx, wasSuper); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM admin_idempotency WHERE scope LIKE ?`, fmt.Sprintf("u%d|%%", id)); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) TouchLogin(ctx context.Context, id int64) {
	_, _ = s.DB.ExecContext(ctx, `UPDATE users SET last_login_at=? WHERE id=?`, now(), id)
}

// CreateSession signs the user in, but only while their password hash is
// still passwordHash (the one the caller checked) and they are not
// disabled; otherwise ErrNotFound. A sign in with the old password that
// was still running when the password changed must not outlive the change:
// the change ends the sessions that exist, and this one cannot start after.
func (s *Store) CreateSession(ctx context.Context, tokenHash string, userID int64, passwordHash string, ttl time.Duration) error {
	res, err := s.DB.ExecContext(ctx, `INSERT INTO sessions(token_hash,user_id,created_at,expires_at)
		SELECT ?, id, ?, ? FROM users WHERE id=? AND password_hash=? AND disabled=0`,
		tokenHash, now(), time.Now().Add(ttl).Unix(), userID, passwordHash)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) SessionUser(ctx context.Context, tokenHash string) (*User, error) {
	return scanUser(s.DB.QueryRowContext(ctx, `SELECT `+prefixed("u.", userCols)+` FROM sessions s JOIN users u ON u.id=s.user_id
		WHERE s.token_hash=? AND s.expires_at>? AND u.disabled=0`, tokenHash, now()))
}

func (s *Store) DeleteSession(ctx context.Context, tokenHash string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash=?`, tokenHash)
	return err
}

func (s *Store) DeleteUserSessions(ctx context.Context, userID int64, exceptHash string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM sessions WHERE user_id=? AND token_hash<>?`, userID, exceptHash)
	return err
}

func prefixed(p, cols string) string {
	out := ""
	field := ""
	flush := func() {
		if field != "" {
			if out != "" {
				out += ", "
			}
			out += p + field
			field = ""
		}
	}
	for _, c := range cols {
		switch c {
		case ',':
			flush()
		case ' ':
		default:
			field += string(c)
		}
	}
	flush()
	return out
}
