package tasks

import (
	"context"
	"testing"
	"time"
)

// A task a workflow node spawned starts only once its node links it, and
// one never linked is failed after unlinkedChildGrace.
func TestUnlinkedWorkflowChildren(t *testing.T) {
	r := newWFRig(t)
	ctx, q := context.Background(), r.db.Pool
	parent := r.workflowJob(t, "running", nil)
	status := func(id int64) string {
		t.Helper()
		var s string
		if err := q.QueryRow(ctx, `SELECT status FROM main_unifiedjob WHERE id = $1`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	age := func(id int64, d time.Duration) {
		t.Helper()
		if _, err := q.Exec(ctx, `UPDATE main_unifiedjob SET created = now() - make_interval(secs => $2) WHERE id = $1`, id, d.Seconds()); err != nil {
			t.Fatal(err)
		}
	}

	// A nested workflow job waits for its node, however old.
	nested := r.workflowJob(t, "pending", map[string]any{"launch_type": "workflow"})
	age(nested, 30*time.Second)
	if ok, err := workflowStartable(ctx, q, nested); err != nil || ok {
		t.Fatalf("unlinked nested workflow startable: %v %v", ok, err)
	}
	if ok, err := startWorkflowJob(ctx, q, nested); err != nil || ok {
		t.Fatalf("unlinked nested workflow started: %v %v", ok, err)
	}
	r.node(t, parent, &nested, nil)
	if ok, err := workflowStartable(ctx, q, nested); err != nil || !ok {
		t.Fatalf("linked nested workflow not startable: %v %v", ok, err)
	}

	// A dependency claim passes over an unlinked one.
	dep := r.job(t, "pending", time.Time{}, "{}")
	if r.d.claimPendingDependency(ctx, dep) {
		t.Fatal("claimed an unlinked workflow child as a dependency")
	}
	r.node(t, parent, &dep, nil)
	if !r.d.claimPendingDependency(ctx, dep) {
		t.Fatal("did not claim a linked workflow child")
	}

	// The sweep fails only the unlinked ones past the grace period.
	stale := r.job(t, "pending", time.Time{}, "{}")
	age(stale, 2*unlinkedChildGrace)
	young := r.job(t, "pending", time.Time{}, "{}")
	linked := r.job(t, "pending", time.Time{}, "{}")
	age(linked, 2*unlinkedChildGrace)
	r.node(t, parent, &linked, nil)
	r.d.failUnlinkedWorkflowChildren(ctx)
	if s := status(stale); s != "failed" {
		t.Errorf("stale unlinked child: %s, want failed", s)
	}
	if s := status(young); s != "pending" {
		t.Errorf("young unlinked child: %s, want pending", s)
	}
	if s := status(linked); s != "pending" {
		t.Errorf("linked child: %s, want pending", s)
	}
}
