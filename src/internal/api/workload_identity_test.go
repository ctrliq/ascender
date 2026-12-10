package api

import (
	"context"
	"fmt"
	"log/slog"
	"testing"

	"github.com/jackc/pgx/v5"
)

// A staged key is published before it signs, so a relying party given the
// keys rather than the discovery URL can be updated ahead of the switch.
// One key at most is staged, and while one is, no other key can be made.
func TestWorkloadIdentityKeyStaging(t *testing.T) {
	d := newDBServer(t, "zz-wi-key-staging")
	ctx := context.Background()
	if _, err := d.DB.Migrate(ctx, slog.Default(), true); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := d.Q().QueryRow(ctx, `SELECT count(*) FROM main_workloadidentitykey`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n > 0 {
		t.Skip("the database has workload identity keys, which this test would rotate away")
	}
	var made []string
	t.Cleanup(func() {
		if _, err := d.Q().Exec(ctx, `DELETE FROM main_workloadidentitykey WHERE kid = ANY($1)`, made); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})
	rotate := func(mode string, keep int) (string, []string, error) {
		kid, dropped, err := d.RotateWorkloadIdentityKey(ctx, mode, keep)
		if err == nil && (mode == WIStage || mode == WIRotate) {
			made = append(made, kid)
		}
		return kid, dropped, err
	}
	must := func(mode string, keep int) (string, []string) {
		t.Helper()
		kid, dropped, err := rotate(mode, keep)
		if err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		return kid, dropped
	}
	// published is the keys of jwks.json, the signing one first, with
	// (staged) on a staged one.
	published := func() string {
		t.Helper()
		keys, err := d.wiKeys(ctx, d.Q())
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, k := range keys {
			if k.staged {
				out = append(out, k.kid+"(staged)")
			} else {
				out = append(out, k.kid)
			}
		}
		return fmt.Sprint(out)
	}
	signer := func() string {
		t.Helper()
		k, err := d.wiSigningKey(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return k.kid
	}
	refused := func(mode string) {
		t.Helper()
		if kid, _, err := rotate(mode, 1); err == nil {
			t.Errorf("%s was allowed: %s", mode, kid)
		}
	}

	refused(WIActivate) // nothing staged

	// A new installation stages its first key ahead of the first token;
	// the first token signs with it.
	a, _ := must(WIStage, 1)
	if got, want := published(), fmt.Sprint([]string{a + "(staged)"}); got != want {
		t.Errorf("staged first key: published %s, want %s", got, want)
	}
	refused(WIStage)
	refused(WIRotate)
	if got := signer(); got != a {
		t.Errorf("first token signed with %s, want the staged %s", got, a)
	}
	if got, want := published(), fmt.Sprint([]string{a}); got != want {
		t.Errorf("after the first token: published %s, want %s", got, want)
	}

	// Staged: published beside the signing key, signing nothing.
	b, _ := must(WIStage, 1)
	if got := signer(); got != a {
		t.Errorf("signing with %s while %s is staged, want %s", got, b, a)
	}
	if got, want := published(), fmt.Sprint([]string{a, b + "(staged)"}); got != want {
		t.Errorf("staged: published %s, want %s", got, want)
	}

	// Activated: signs, and the previous key stays published.
	if kid, dropped := must(WIActivate, 1); kid != b || len(dropped) != 0 {
		t.Errorf("activate: %s, dropped %v", kid, dropped)
	}
	if got := signer(); got != b {
		t.Errorf("signing with %s after activating %s", got, b)
	}
	if got, want := published(), fmt.Sprint([]string{b, a}); got != want {
		t.Errorf("activated: published %s, want %s", got, want)
	}

	// A plain rotation still signs with a new key at once.
	c, dropped := must(WIRotate, 1)
	if fmt.Sprint(dropped) != fmt.Sprint([]string{a}) {
		t.Errorf("rotate dropped %v, want %s", dropped, a)
	}
	if got, want := published(), fmt.Sprint([]string{c, b}); got != want {
		t.Errorf("rotated: published %s, want %s", got, want)
	}

	// --keep 0 drops every key that signed before; never a staged one.
	e, _ := must(WIStage, 1)
	if _, dropped := must(WIActivate, 0); fmt.Sprint(dropped) != fmt.Sprint([]string{c, b}) {
		t.Errorf("activate --keep 0 dropped %v, want %s %s", dropped, c, b)
	}
	if got, want := published(), fmt.Sprint([]string{e}); got != want {
		t.Errorf("after --keep 0: published %s, want %s", got, want)
	}
}

// Before migration 0011 has made the table of staged keys, the keys are
// read as they always were: none is staged, and nothing fails.
func TestWorkloadIdentityKeysBeforeStaging(t *testing.T) {
	d := newDBServer(t, "zz-wi-key-before-staging")
	ctx := context.Background()
	if _, err := d.DB.Migrate(ctx, slog.Default(), true); err != nil {
		t.Fatal(err)
	}
	errRollback := fmt.Errorf("rolled back")
	err := d.DB.Tx(ctx, func(tx pgx.Tx) error {
		var want int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM main_workloadidentitykey`).Scan(&want); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DROP TABLE ascender_workload_identity_staged_key`); err != nil {
			return err
		}
		rows, err := wiKeyRows(ctx, tx)
		if err != nil {
			t.Errorf("without the table: %v", err)
			return errRollback
		}
		if len(rows) != want {
			t.Errorf("without the table: %d keys, want %d", len(rows), want)
		}
		for _, r := range rows {
			if r.staged {
				t.Errorf("without the table, %s is staged", r.kid)
			}
		}
		return errRollback
	})
	if err != errRollback {
		t.Fatal(err)
	}
}
