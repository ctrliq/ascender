package api

import (
	"context"
	"slices"
	"sort"
	"testing"

	"github.com/ctrliq/ascender/internal/models"
)

// A sliced launch with a limit makes no more slices than the limit
// targets enabled hosts (pinned hosts not counted), so that no slice is
// left without one; a limit only Ansible can evaluate goes by the whole
// inventory, and one targeting a single host runs one job.
func TestSlicedLaunchCountsLimitedHosts(t *testing.T) {
	r := &federatedRig{s: fedScratchServer(t)}
	s := r.s
	ctx := context.Background()
	r.org = fedInsert(t, s, "main_organization", map[string]any{"name": "zz-slice-org"})
	inv := r.inventory(t, "", []string{"foo0", "foo1", "foo2", "foo3", "foo4", "foo5"},
		map[string][]string{"evens": {"foo0", "foo2", "foo4"}})
	if _, err := s.DB.Pool.Exec(ctx, `UPDATE main_host SET enabled = false WHERE inventory_id = $1 AND name = 'foo3'`, inv); err != nil {
		t.Fatal(err)
	}
	ujt := fedInsert(t, s, "main_unifiedjobtemplate", map[string]any{"name": "zz-slice-jt", "status": "never updated",
		"polymorphic_ctype_id": s.CT.ID("main.jobtemplate"), "organization_id": r.org})
	fedInsert(t, s, "main_jobtemplate", map[string]any{"unifiedjobtemplate_ptr_id": ujt, "inventory_id": inv, "job_type": "run",
		"job_slice_count": 6, "ask_limit_on_launch": true, "survey_spec": "{}"})
	jt, err := models.GetJobTemplate(ctx, s.Q(), ujt)
	if err != nil {
		t.Fatal(err)
	}
	// launch launches with the prompts and returns the sliced workflow
	// job (nil for a plain job) and its slice count.
	launch := func(prompts models.JobPrompts) (*models.WorkflowJob, int64) {
		t.Helper()
		acc := &acceptedPrompts{Ignored: NewOMap(), JobPrompts: prompts}
		out, err := s.createJobFromTemplate(ctx, nil, jt, acc, nil, map[string]string{}, "manual", nil, spawnPrevent{})
		if err != nil {
			t.Fatal(err)
		}
		if out.WorkflowJob == nil {
			return nil, 0
		}
		var n int64
		if err := s.Q().QueryRow(ctx, `SELECT count(*) FROM main_workflowjobnode WHERE workflow_job_id = $1`, out.WorkflowJob.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return out.WorkflowJob, n
	}
	slices := func(limit *string) int64 {
		t.Helper()
		_, n := launch(models.JobPrompts{Limit: limit})
		return n
	}
	str := func(s string) *string { return &s }
	for _, c := range []struct {
		pinned string
		limit  *string
		want   int64
	}{
		{"", nil, 6},
		{"", str(""), 6},
		{"", str("foo0,foo1"), 2},
		{"", str("foo0:foo1:foo2"), 3},
		{"", str("evens"), 3},
		{"", str("evens:!foo0"), 2},
		{"", str("foo*"), 5},      // foo3 is disabled
		{"", str("foo3,foo4"), 0}, // one enabled host: a plain job
		{"", str("foo0"), 0},
		{"", str("nothing"), 0},
		{"", str("evens[0:1]"), 6}, // a subscript: left to Ansible
		{"", str("@hosts.txt"), 6},
		{"foo5", str("foo0,foo1,foo5"), 2},
		{"foo5", str("foo0,foo5"), 0},
		{"foo5", nil, 5},
	} {
		jt.JobSlicePinnedHosts = c.pinned
		if got := slices(c.limit); got != c.want {
			l := "<nil>"
			if c.limit != nil {
				l = *c.limit
			}
			t.Errorf("pinned %q, limit %q: %d slices, want %d", c.pinned, l, got, c.want)
		}
	}

	// A relaunch makes the slices the run's prompts (slice count and
	// limit) give now: refused only when that is not the run's count.
	jt.JobSlicePinnedHosts = ""
	three := int64(3)
	for _, c := range []struct {
		prompts models.JobPrompts
		want    int64
	}{
		{models.JobPrompts{Limit: str("foo0,foo1")}, 2},
		{models.JobPrompts{JobSliceCount: &three}, 3},
		{models.JobPrompts{JobSliceCount: &three, Limit: str("foo0,foo1,foo2,foo4")}, 3},
	} {
		wj, n := launch(c.prompts)
		if wj == nil || n != c.want {
			t.Fatalf("prompts %+v: %d slices, want %d", c.prompts, n, c.want)
		}
		if changed, err := s.sliceCountChanged(ctx, wj, jt); err != nil || changed {
			t.Errorf("prompts %+v: relaunch refused (%v), want allowed", c.prompts, err)
		}
	}
	wj, _ := launch(models.JobPrompts{Limit: str("foo0,foo1,foo2")})
	if _, err := s.DB.Pool.Exec(ctx, `UPDATE main_host SET enabled = false WHERE inventory_id = $1 AND name = 'foo2'`, inv); err != nil {
		t.Fatal(err)
	}
	if changed, err := s.sliceCountChanged(ctx, wj, jt); err != nil || !changed {
		t.Errorf("limit now targets 2 of the run's 3 hosts: relaunch allowed (%v), want refused", err)
	}
	// The relaunch uses the template's inventory now, not the run's.
	wj, _ = launch(models.JobPrompts{JobSliceCount: &three})
	small := r.inventory(t, "", []string{"bar0", "bar1"}, nil)
	jt.InventoryID = &small
	if changed, err := s.sliceCountChanged(ctx, wj, jt); err != nil || !changed {
		t.Errorf("template inventory now has 2 hosts: relaunch allowed (%v), want refused", err)
	}
	// A run on a prompted inventory that is then deleted is refused, though
	// the template's inventory would give the same count.
	jt.InventoryID = &inv
	other := r.inventory(t, "", []string{"baz0", "baz1", "baz2"}, nil)
	wj, _ = launch(models.JobPrompts{InventoryID: &other, JobSliceCount: &three})
	if changed, err := s.sliceCountChanged(ctx, wj, jt); err != nil || changed {
		t.Fatalf("prompted inventory: relaunch refused (%v), want allowed", err)
	}
	// What deleting it does (cascade.go: SetNull on both).
	for _, q := range []string{
		`UPDATE main_workflowjob SET inventory_id = NULL WHERE unifiedjob_ptr_id = $1`,
		`UPDATE main_joblaunchconfig SET inventory_id = NULL WHERE job_id = $1`,
	} {
		if _, err := s.DB.Pool.Exec(ctx, q, wj.ID); err != nil {
			t.Fatal(err)
		}
	}
	wj.InventoryID = nil
	if changed, err := s.sliceCountChanged(ctx, wj, jt); err != nil || !changed {
		t.Errorf("prompted inventory deleted: relaunch allowed (%v), want refused", err)
	}
}

// An explicit ungrouped group targets what Ansible's reconcile_inventory
// leaves in it: the hosts in no other group and its child groups' hosts,
// not a member that is also in another group.
func TestLimitMatchedHostsExplicitUngrouped(t *testing.T) {
	r := &federatedRig{s: fedScratchServer(t)}
	s := r.s
	ctx := context.Background()
	r.org = fedInsert(t, s, "main_organization", map[string]any{"name": "zz-ungrouped-org"})
	invID := r.inventory(t, "", []string{"lone", "db2", "orph", "free"},
		map[string][]string{"ungrouped": {"lone", "db2"}, "db": {"db2"}, "orphans": {"orph"}})
	if _, err := s.DB.Pool.Exec(ctx, `INSERT INTO main_group_parents (from_group_id, to_group_id)
		SELECT c.id, p.id FROM main_group c, main_group p
		WHERE c.inventory_id = $1 AND p.inventory_id = $1 AND c.name = 'orphans' AND p.name = 'ungrouped'`, invID); err != nil {
		t.Fatal(err)
	}
	inv, err := models.GetInventory(ctx, s.Q(), invID)
	if err != nil {
		t.Fatal(err)
	}
	matched, ok, err := LimitMatchedHosts(ctx, s.Q(), inv, "ungrouped", false)
	if err != nil || !ok {
		t.Fatalf("not evaluated: %v %v", ok, err)
	}
	var got []string
	for h := range matched {
		got = append(got, h)
	}
	sort.Strings(got)
	if want := []string{"free", "lone", "orph"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// A group targets its descendants' hosts through any shape of nesting: a
// diamond, a chain of empty groups, a cycle.
func TestLimitMatchedHostsNestedGroups(t *testing.T) {
	r := &federatedRig{s: fedScratchServer(t)}
	s := r.s
	ctx := context.Background()
	r.org = fedInsert(t, s, "main_organization", map[string]any{"name": "zz-nested-org"})
	invID := r.inventory(t, "", []string{"h1", "h2", "h3"}, map[string][]string{
		"top": nil, "left": nil, "right": nil, "leaf": {"h1"}, "e1": nil, "e2": nil, "cyc1": nil, "cyc2": {"h2"},
	})
	// child -> parent
	for _, e := range [][2]string{{"left", "top"}, {"right", "top"}, {"leaf", "left"}, {"leaf", "right"},
		{"e1", "top"}, {"e2", "e1"}, {"cyc2", "cyc1"}, {"cyc1", "cyc2"}} {
		if _, err := s.DB.Pool.Exec(ctx, `INSERT INTO main_group_parents (from_group_id, to_group_id)
			SELECT c.id, p.id FROM main_group c, main_group p
			WHERE c.inventory_id = $1 AND p.inventory_id = $1 AND c.name = $2 AND p.name = $3`, invID, e[0], e[1]); err != nil {
			t.Fatal(err)
		}
	}
	inv, err := models.GetInventory(ctx, s.Q(), invID)
	if err != nil {
		t.Fatal(err)
	}
	for limit, want := range map[string][]string{
		"top":         {"h1"},
		"left:&right": {"h1"},
		"cyc1":        {"h2"},
		"cyc2":        {"h2"},
		"e1":          nil,
		"all:!top":    {"h2", "h3"},
		"e2,h3":       {"h3"},
	} {
		matched, ok, err := LimitMatchedHosts(ctx, s.Q(), inv, limit, false)
		if err != nil || !ok {
			t.Fatalf("%q: not evaluated: %v %v", limit, ok, err)
		}
		var got []string
		for h := range matched {
			got = append(got, h)
		}
		sort.Strings(got)
		if !slices.Equal(got, want) {
			t.Errorf("%q: got %v, want %v", limit, got, want)
		}
	}
}

// Groups Ansible merges when it renames them (web-prod and web.prod into
// web_prod) give their hosts to each other's parents: under
// force_valid_group_names=always, top holds a to d. A limit whose hosts
// that changes is left to Ansible; one it doesn't is evaluated.
func TestLimitMatchedHostsMergedGroups(t *testing.T) {
	r := &federatedRig{s: fedScratchServer(t)}
	s := r.s
	ctx := context.Background()
	r.org = fedInsert(t, s, "main_organization", map[string]any{"name": "zz-merged-org"})
	invID := r.inventory(t, "", []string{"a", "b", "c", "d", "e", "f"},
		map[string][]string{"top": nil, "web-prod": {"a", "b"}, "web.prod": {"c", "d"}})
	if _, err := s.DB.Pool.Exec(ctx, `INSERT INTO main_group_parents (from_group_id, to_group_id)
		SELECT c.id, p.id FROM main_group c, main_group p
		WHERE c.inventory_id = $1 AND p.inventory_id = $1 AND c.name = 'web-prod' AND p.name = 'top'`, invID); err != nil {
		t.Fatal(err)
	}
	inv, err := models.GetInventory(ctx, s.Q(), invID)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := LimitMatchedHosts(ctx, s.Q(), inv, "all:!top", false); err != nil || ok {
		t.Errorf("all:!top: evaluated (%v), want it left to Ansible", err)
	}
	matched, ok, err := LimitMatchedHosts(ctx, s.Q(), inv, "e,f", false)
	if err != nil || !ok || len(matched) != 2 || !matched["e"] || !matched["f"] {
		t.Errorf("e,f: %v %v %v", matched, ok, err)
	}
}
