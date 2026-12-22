package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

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
