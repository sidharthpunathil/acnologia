package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// userOp is one write a superadmin can make to another user.
type userOp struct {
	target   int // index into the users
	kind     string
	role     Role
	disabled bool
}

func drawUserOp(t *rapid.T, n int, label string) userOp {
	return userOp{
		target:   rapid.IntRange(0, n-1).Draw(t, label+"_target"),
		kind:     rapid.SampledFrom([]string{"role", "disabled", "delete"}).Draw(t, label+"_kind"),
		role:     rapid.SampledFrom([]Role{RoleSuperadmin, RoleAdmin, RoleMember}).Draw(t, label+"_role"),
		disabled: rapid.Bool().Draw(t, label+"_disabled"),
	}
}

func (o userOp) apply(ctx context.Context, s *Store, id int64) error {
	switch o.kind {
	case "role":
		return s.UpdateUser(ctx, id, UserPatch{Role: &o.role})
	case "disabled":
		return s.UpdateUser(ctx, id, UserPatch{Disabled: &o.disabled})
	}
	return s.DeleteUser(ctx, id)
}

type modelUser struct {
	role     Role
	disabled bool
	gone     bool
}

func activeSupers(m []modelUser) int {
	n := 0
	for _, u := range m {
		if !u.gone && !u.disabled && u.role == RoleSuperadmin {
			n++
		}
	}
	return n
}

// Once a user exists, at least one active superadmin remains, whatever
// order role changes, disables and deletes come in, run one at a time
// (checked against a model: only a write that would leave none is
// refused) or all at once.
func TestPropAtLeastOneActiveSuperadmin(t *testing.T) {
	t.Parallel()
	s := openTest(t)
	ctx := context.Background()
	check := func(rt *rapid.T, when string) {
		users, _ := s.CountUsers(ctx)
		supers, _ := s.CountSuperadmins(ctx)
		if users > 0 && supers < 1 {
			rt.Fatalf("%s: %d users and no active superadmin", when, users)
		}
	}
	round := 0
	rapid.Check(t, func(rt *rapid.T) {
		round++
		if _, err := s.DB.ExecContext(ctx, `DELETE FROM users`); err != nil {
			rt.Fatal(err)
		}
		n := rapid.IntRange(1, 5).Draw(rt, "users")
		ids := make([]int64, n)
		model := make([]modelUser, n)
		for i := range ids {
			role := RoleSuperadmin
			if i > 0 {
				role = rapid.SampledFrom([]Role{RoleSuperadmin, RoleAdmin, RoleMember}).Draw(rt, fmt.Sprintf("role%d", i))
			}
			u, err := s.CreateUser(ctx, fmt.Sprintf("u%d-%d@x.io", round, i), "", "h", role)
			if err != nil {
				rt.Fatal(err)
			}
			ids[i], model[i] = u.ID, modelUser{role: role}
		}

		// One at a time, against the model.
		for step, steps := 0, rapid.IntRange(0, 12).Draw(rt, "steps"); step < steps; step++ {
			op := drawUserOp(rt, n, fmt.Sprintf("op%d", step))
			if model[op.target].gone {
				continue
			}
			next := append([]modelUser(nil), model...)
			switch op.kind {
			case "role":
				next[op.target].role = op.role
			case "disabled":
				next[op.target].disabled = op.disabled
			default:
				next[op.target].gone = true
			}
			wantRefused := activeSupers(model) > 0 && activeSupers(next) == 0
			err := op.apply(ctx, s, ids[op.target])
			switch {
			case wantRefused && !errors.Is(err, ErrLastSuperadmin):
				rt.Fatalf("step %d %+v: want ErrLastSuperadmin, got %v", step, op, err)
			case !wantRefused && err != nil:
				rt.Fatalf("step %d %+v: refused a write that keeps a superadmin: %v", step, op, err)
			case !wantRefused:
				model = next
			}
			check(rt, fmt.Sprintf("after step %d", step))
		}

		// All at once: concurrent writes cannot each see another
		// superadmin left and together remove them all.
		ops := rapid.SliceOfN(rapid.Custom(func(t *rapid.T) userOp { return drawUserOp(t, n, "c") }), 1, 10).Draw(rt, "concurrent")
		var wg sync.WaitGroup
		errs := make([]error, len(ops))
		for i, op := range ops {
			wg.Add(1)
			go func(i int, op userOp) {
				defer wg.Done()
				errs[i] = op.apply(ctx, s, ids[op.target])
			}(i, op)
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil && !errors.Is(err, ErrLastSuperadmin) && !errors.Is(err, ErrNotFound) {
				rt.Fatalf("concurrent op %+v: %v", ops[i], err)
			}
		}
		check(rt, "after the concurrent writes")
	})
}

// A sign in that checked the password before it changed never yields a
// session that outlives the change: interleave sign ins (the hash read at
// the start, the session made at the end), password changes that keep the
// changer's own session, and disables, and the sessions SessionUser
// accepts are exactly the ones the model says are live.
func TestPropPasswordChangeEndsOtherSessions(t *testing.T) {
	t.Parallel()
	s := openTest(t)
	ctx := context.Background()
	round := 0
	rapid.Check(t, func(rt *rapid.T) {
		round++
		u, err := s.CreateUser(ctx, fmt.Sprintf("p%d@x.io", round), "", "h0", RoleAdmin)
		if err != nil {
			rt.Fatal(err)
		}
		hash, version, disabled := "h0", 0, false
		var pending []string // hashes read by sign ins still running
		var tokens []string
		live := map[string]bool{}
		rt.Repeat(map[string]func(*rapid.T){
			"beginLogin": func(rt *rapid.T) {
				pending = append(pending, hash)
			},
			"finishLogin": func(rt *rapid.T) {
				if len(pending) == 0 {
					rt.Skip("no sign in running")
				}
				i := rapid.IntRange(0, len(pending)-1).Draw(rt, "login")
				read := pending[i]
				pending = append(pending[:i], pending[i+1:]...)
				tok := fmt.Sprintf("tok-%d-%d", round, len(tokens))
				tokens = append(tokens, tok)
				err := s.CreateSession(ctx, tok, u.ID, read, time.Hour)
				want := read == hash && !disabled
				if want != (err == nil) {
					rt.Fatalf("sign in with hash %s (current %s, disabled %v): err %v", read, hash, disabled, err)
				}
				if err == nil {
					live[tok] = true
				}
			},
			"changePassword": func(rt *rapid.T) {
				keep := ""
				if len(tokens) > 0 && rapid.Bool().Draw(rt, "fromSession") {
					keep = rapid.SampledFrom(tokens).Draw(rt, "keep")
				}
				version++
				hash = fmt.Sprintf("h%d", version)
				if err := s.UpdateUser(ctx, u.ID, UserPatch{PasswordHash: &hash}); err != nil {
					rt.Fatal(err)
				}
				if err := s.DeleteUserSessions(ctx, u.ID, keep); err != nil {
					rt.Fatal(err)
				}
				kept := live[keep]
				live = map[string]bool{}
				if kept {
					live[keep] = true
				}
			},
			"setDisabled": func(rt *rapid.T) {
				d := rapid.Bool().Draw(rt, "disabled")
				if err := s.UpdateUser(ctx, u.ID, UserPatch{Disabled: &d}); err != nil {
					rt.Fatal(err)
				}
				disabled = d
				if d {
					live = map[string]bool{}
				}
			},
			"": func(rt *rapid.T) {
				// Every session row of the user is one SessionUser accepts
				// while the user is enabled, so comparing the rows is
				// comparing what signs in.
				rows, err := s.DB.QueryContext(ctx, `SELECT token_hash FROM sessions WHERE user_id=?`, u.ID)
				if err != nil {
					rt.Fatal(err)
				}
				got := map[string]bool{}
				for rows.Next() {
					var tok string
					_ = rows.Scan(&tok)
					got[tok] = true
				}
				rows.Close()
				for tok := range got {
					if !live[tok] {
						rt.Fatalf("session %s outlived a password change or disable (hash %s, disabled %v)", tok, hash, disabled)
					}
				}
				for tok := range live {
					if _, err := s.SessionUser(ctx, tok); err != nil {
						rt.Fatalf("live session %s refused: %v", tok, err)
					}
				}
			},
		})
	})
}
