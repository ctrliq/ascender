package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/ctrliq/ascender/internal/db"
)

// TestLastSuperuserGuard: the only System Administrator cannot lose the
// role, by PATCH or by leaving the role, while one of several can.
func TestLastSuperuserGuard(t *testing.T) {
	d := newDBServer(t, "zz_last_superuser")
	ctx := context.Background()
	x := zzPlainUser(t, d, "zz_last_superuser_x")
	// The PATCHes link activity entries to x, which zzPlainUser's cleanup
	// (run before the entries are removed) cannot get past: delete x the
	// way the API does, before either.
	t.Cleanup(func() {
		if err := d.DB.Tx(ctx, func(tx pgx.Tx) error {
			return d.Cascade.Delete(ctx, tx, "auth_user", "id", []int64{x.ID})
		}); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})

	// The check itself, in a transaction that leaves the test user the
	// only superuser and is rolled back, so the database's own
	// administrators are never touched.
	tx, err := db.Begin(ctx, d.DB.Pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE auth_user SET is_superuser = false WHERE is_superuser AND id <> $1`, d.user.ID); err != nil {
		t.Fatal(err)
	}
	if err := checkNotLastSuperuser(ctx, tx, d.user.ID); !errors.Is(err, errLastSuperuser) {
		t.Errorf("sole superuser: got %v, want errLastSuperuser", err)
	}
	if err := checkNotLastSuperuser(ctx, tx, x.ID); err != nil {
		t.Errorf("not a superuser: got %v", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	// One of several superusers may still be demoted, both ways.
	userPath := fmt.Sprintf("/api/v2/users/%d/", x.ID)
	isSuper := func() bool {
		var b bool
		if err := d.Q().QueryRow(ctx, `SELECT is_superuser FROM auth_user WHERE id = $1`, x.ID).Scan(&b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	code, body := d.do(http.MethodPatch, userPath, map[string]any{"is_superuser": true})
	d.expect(code, body, http.StatusOK, "")
	code, body = d.do(http.MethodPatch, userPath, map[string]any{"is_superuser": false})
	d.expect(code, body, http.StatusOK, "")
	if isSuper() {
		t.Fatal("PATCH did not demote a superuser that was not the last")
	}

	var role int64
	if err := d.Q().QueryRow(ctx, `SELECT id FROM main_rbac_roles WHERE singleton_name = 'system_administrator'`).Scan(&role); err != nil {
		t.Fatal(err)
	}
	code, body = d.do(http.MethodPatch, userPath, map[string]any{"is_superuser": true})
	d.expect(code, body, http.StatusOK, "")
	code, body = d.do(http.MethodPost, userPath+"roles/", map[string]any{"id": role, "disassociate": true})
	d.expect(code, body, http.StatusNoContent, "")
	if isSuper() {
		t.Fatal("leaving the role did not demote a superuser that was not the last")
	}
}

// TestLastSuperuserHandlers: in a database of its own, where the test user
// is the only superuser, PATCH and both ways of leaving the System
// Administrator role are refused and change nothing.
func TestLastSuperuserHandlers(t *testing.T) {
	d, database := newScratchServer(t, "zz_sole_superuser")
	ctx := context.Background()
	var role int64
	if err := database.Pool.QueryRow(ctx, `SELECT id FROM main_rbac_roles WHERE singleton_name = 'system_administrator'`).Scan(&role); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Pool.Exec(ctx, `INSERT INTO main_rbac_roles_members (role_id, user_id) VALUES ($1, $2)`, role, d.user.ID); err != nil {
		t.Fatal(err)
	}
	userPath := fmt.Sprintf("/api/v2/users/%d/", d.user.ID)
	for _, c := range []struct {
		name, method, path string
		body               map[string]any
	}{
		{"PATCH", http.MethodPatch, userPath, map[string]any{"is_superuser": false}},
		{"user roles", http.MethodPost, userPath + "roles/", map[string]any{"id": role, "disassociate": true}},
		{"role users", http.MethodPost, fmt.Sprintf("/api/v2/roles/%d/users/", role), map[string]any{"id": d.user.ID, "disassociate": true}},
	} {
		code, body := d.do(c.method, c.path, c.body)
		if code != http.StatusForbidden || !strings.Contains(body, `"Cannot remove the last System Administrator."`) {
			t.Errorf("%s: got %d %s, want 403 Cannot remove the last System Administrator.", c.name, code, body)
		}
		var super, member bool
		if err := database.Pool.QueryRow(ctx, `SELECT is_superuser, EXISTS (SELECT 1 FROM main_rbac_roles_members WHERE role_id = $2 AND user_id = $1) FROM auth_user WHERE id = $1`,
			d.user.ID, role).Scan(&super, &member); err != nil {
			t.Fatal(err)
		}
		if !super || !member {
			t.Errorf("%s: is_superuser %v, member %v after the refusal, want both true", c.name, super, member)
		}
	}
}
