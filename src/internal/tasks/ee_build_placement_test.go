package tasks

import (
	"context"
	"fmt"
	"testing"
)

// An execution environment build runs on the control plane when its
// builder names no instance groups, and in the first of its groups with
// room, as a job, when it does.
func TestEEBuildPlacement(t *testing.T) {
	r := newClaimRig(t)
	ctx := context.Background()
	d := r.d[0] // zz-a
	var cp int64
	if err := r.db.Pool.QueryRow(ctx, `SELECT id FROM main_instancegroup WHERE name = 'controlplane'`).Scan(&cp); err != nil {
		t.Fatal(err)
	}
	cg := insertRow(t, r.db, "main_instancegroup", map[string]any{"name": "zz-build-cg", "policy_instance_list": "[]", "is_container_group": true})
	// A group whose only node is zz-a's, and an empty one before it that
	// a build passes over.
	empty := insertRow(t, r.db, "main_instancegroup", map[string]any{"name": "zz-build-empty", "policy_instance_list": "[]"})
	hybrid := insertRow(t, r.db, "main_instancegroup", map[string]any{"name": "zz-build-hybrid", "policy_instance_list": "[]"})
	var zzA int64
	if err := r.db.Pool.QueryRow(ctx, `SELECT id FROM main_instance WHERE hostname = 'zz-a'`).Scan(&zzA); err != nil {
		t.Fatal(err)
	}
	insertRow(t, r.db, "main_instancegroup_instances", map[string]any{"instancegroup_id": hybrid, "instance_id": zzA})

	for _, c := range []struct {
		name           string
		groups         any
		wantGroup      int64
		wantExec, ctrl string
	}{
		{"no groups", nil, cp, "zz-a", "zz-a"},
		{"container group", fmt.Sprintf("[%d]", cg), cg, "", "zz-a"},
		{"first group with room", fmt.Sprintf("[%d, %d]", empty, hybrid), hybrid, "zz-a", "zz-a"},
	} {
		t.Run(c.name, func(t *testing.T) {
			id := insertRow(t, r.db, "main_unifiedjob", map[string]any{"name": "zz-build", "status": "pending", "launch_type": "manual", "task_impact": 1,
				"polymorphic_ctype_id": r.ct.ID("main.executionenvironmentbuilderbuild"), "preferred_instance_groups_cache": c.groups})
			got, _, outcome := d.claimLocked(ctx, []int64{})
			if outcome != claimPlaced || got != id {
				t.Fatalf("claim: %d %v, want %d placed", got, outcome, id)
			}
			var ig *int64
			var exec, ctrl string
			if err := r.db.Pool.QueryRow(ctx, `SELECT instance_group_id, execution_node, controller_node FROM main_unifiedjob WHERE id = $1`, id).Scan(&ig, &exec, &ctrl); err != nil {
				t.Fatal(err)
			}
			if ig == nil || *ig != c.wantGroup || exec != c.wantExec || ctrl != c.ctrl {
				t.Errorf("placed in group %v on %q controlled by %q, want %d on %q by %q", ig, exec, ctrl, c.wantGroup, c.wantExec, c.ctrl)
			}
			// Out of the way of the next case.
			if _, err := r.db.Pool.Exec(ctx, `UPDATE main_unifiedjob SET status = 'successful' WHERE id = $1`, id); err != nil {
				t.Fatal(err)
			}
		})
	}
}
