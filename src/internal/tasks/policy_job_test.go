package tasks

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ctrliq/ascender/internal/models"
	"github.com/ctrliq/ascender/internal/policy"
)

// A playbook job is checked by its run, after its dependencies, not when
// it is claimed: an inventory sync on launch that adds hosts after the
// claim, and the revision the project sync checked out, are what the
// policies see.
func TestPlaybookJobCheckedAfterDependencies(t *testing.T) {
	r := newWFRig(t)
	ctx, q := context.Background(), r.db.Pool
	if _, err := r.db.Migrate(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)), true); err != nil {
		t.Fatal(err)
	}
	if err := policy.WriteSetting(ctx, q, "zz", "POLICY_MODE", "internal", nil); err != nil {
		t.Fatal(err)
	}
	if err := policy.Insert(ctx, q, &policy.Policy{Name: "zz-hosts", Enabled: true, Enforcement: "deny", ScopeType: "global",
		JobTypes: []string{"job"}, Expression: "input.inventory.total_hosts > 1", Message: "too many hosts"}); err != nil {
		t.Fatal(err)
	}
	org := insertRow(t, r.db, "main_organization", map[string]any{"name": "zz-org", "created": time.Now(), "modified": time.Now()})
	inv := insertRow(t, r.db, "main_inventory", map[string]any{"name": "zz-inv", "organization_id": org, "kind": "", "total_hosts": 1,
		"created": time.Now(), "modified": time.Now()})
	id := insertRow(t, r.db, "main_unifiedjob", map[string]any{"name": "zz-job", "status": "waiting", "launch_type": "manual",
		"polymorphic_ctype_id": r.ct.ID("main.job"), "organization_id": org, "created": time.Now()})
	insertRow(t, r.db, "main_job", map[string]any{"unifiedjob_ptr_id": id, "job_type": "run", "forks": 1, "inventory_id": inv, "artifacts": "{}"})
	decisions := func() int {
		var n int
		if err := q.QueryRow(ctx, `SELECT count(*) FROM ascender_policy_decision WHERE unified_job_id = $1`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	if refused, err := r.d.claimPolicyRefused(ctx, id, r.ct.ID("main.job")); refused || err != nil {
		t.Fatalf("claim checked a playbook job: %v %v", refused, err)
	}
	if n := decisions(); n != 0 {
		t.Fatalf("claim recorded %d decisions for a playbook job", n)
	}

	// An inventory sync on launch adds hosts.
	if _, err := q.Exec(ctx, `UPDATE main_inventory SET total_hosts = 5 WHERE id = $1`, inv); err != nil {
		t.Fatal(err)
	}
	job, err := models.GetJob(ctx, q, id)
	if err != nil {
		t.Fatal(err)
	}
	run := &jobRun{baseRun: r.d.newBaseRun(ctx, id, "job", "main.job"), job: job}
	// The project sync checks out a revision, which the check sees.
	if err := run.recordRevision("zz0123abcd"); err != nil {
		t.Fatal(err)
	}
	if expl := run.policyCheck(); !strings.Contains(expl, "too many hosts") {
		t.Fatalf("run's check: %q", expl)
	}
	var hosts int64
	var rev string
	if err := q.QueryRow(ctx, `SELECT (input->'inventory'->>'total_hosts')::bigint, input->>'scm_revision' FROM ascender_policy_decision WHERE unified_job_id = $1`, id).Scan(&hosts, &rev); err != nil ||
		hosts != 5 || rev != "zz0123abcd" {
		t.Fatalf("decision saw %d hosts and revision %q (%v), want 5 and zz0123abcd", hosts, rev, err)
	}
}
