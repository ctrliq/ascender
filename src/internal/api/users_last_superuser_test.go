package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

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

// TestLastSuperuserConcurrent: with two superusers, two removals sent at
// once (two demotions, or a delete and a demotion) cannot both pass. The
// test holds the guard's lock until both requests wait on it, so they
// overlap every time; without the lock they would never wait, and the
// test fails there instead of passing by luck.
func TestLastSuperuserConcurrent(t *testing.T) {
	for _, c := range []struct {
		name   string
		second func(b int64) (string, string, map[string]any)
		ok     int
	}{
		{"two demotions", func(b int64) (string, string, map[string]any) {
			return http.MethodPatch, fmt.Sprintf("/api/v2/users/%d/", b), map[string]any{"is_superuser": false}
		}, http.StatusOK},
		{"delete and demotion", func(b int64) (string, string, map[string]any) {
			return http.MethodDelete, fmt.Sprintf("/api/v2/users/%d/", b), nil
		}, http.StatusNoContent},
	} {
		t.Run(c.name, func(t *testing.T) {
			d, database := newScratchServer(t, "zz_concurrent_a")
			ctx := context.Background()
			// A PATCH that passes saves the user's profile, which would keep
			// newDBServer's cleanup from deleting the user.
			t.Cleanup(func() {
				if _, err := database.Pool.Exec(ctx, `DELETE FROM main_profile WHERE user_id = $1`, d.user.ID); err != nil {
					t.Errorf("profile: %v", err)
				}
			})
			var role, b int64
			if err := database.Pool.QueryRow(ctx, `SELECT id FROM main_rbac_roles WHERE singleton_name = 'system_administrator'`).Scan(&role); err != nil {
				t.Fatal(err)
			}
			if err := database.Pool.QueryRow(ctx, `INSERT INTO auth_user (password, is_superuser, username, first_name, last_name, email, is_staff, is_active, date_joined)
				VALUES ('!', true, 'zz_concurrent_b', '', '', '', false, true, now()) RETURNING id`).Scan(&b); err != nil {
				t.Fatal(err)
			}
			if _, err := database.Pool.Exec(ctx, `INSERT INTO main_rbac_roles_members (role_id, user_id) VALUES ($1, $2), ($1, $3)`, role, d.user.ID, b); err != nil {
				t.Fatal(err)
			}

			hold, err := db.Begin(ctx, database.Pool)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = hold.Rollback(ctx) }()
			if _, err := hold.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, db.AdvisoryLockKey("last_superuser")); err != nil {
				t.Fatal(err)
			}
			type result struct {
				code int
				body string
			}
			results := make(chan result, 2)
			send := func(method, path string, body map[string]any) {
				var payload any
				if body != nil {
					payload = body
				}
				code, out := d.do(method, path, payload)
				results <- result{code, out}
			}
			go send(http.MethodPatch, fmt.Sprintf("/api/v2/users/%d/", d.user.ID), map[string]any{"is_superuser": false})
			go send(c.second(b))

			deadline := time.Now().Add(10 * time.Second)
			for {
				var waiting int
				if err := database.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
					AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
				if waiting == 2 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("%d of 2 requests waiting on the last-superuser lock", waiting)
				}
				time.Sleep(20 * time.Millisecond)
			}
			if err := hold.Rollback(ctx); err != nil {
				t.Fatal(err)
			}

			var passed, refused int
			for range 2 {
				r := <-results
				switch {
				case r.code == http.StatusOK || r.code == c.ok:
					passed++
				case r.code == http.StatusForbidden:
					refused++
				default:
					t.Errorf("unexpected %d %s", r.code, r.body)
				}
			}
			var supers int
			if err := database.Pool.QueryRow(ctx, `SELECT count(*) FROM auth_user WHERE is_superuser`).Scan(&supers); err != nil {
				t.Fatal(err)
			}
			if passed != 1 || refused != 1 || supers != 1 {
				t.Errorf("%d passed, %d refused, %d superusers left; want 1, 1, 1", passed, refused, supers)
			}
		})
	}
}
