package tasks

import (
	"context"
	"slices"
	"testing"

	"github.com/ctrliq/ascender/internal/models"
)

func TestSlicedHosts(t *testing.T) {
	var hosts []*models.Host
	for _, n := range []string{"foo0", "foo1", "foo2", "foo3", "foo4", "foo5"} {
		hosts = append(hosts, &models.Host{Name: n})
	}
	names := func(hs []*models.Host) []string {
		var out []string
		for _, h := range hs {
			out = append(out, h.Name)
		}
		return out
	}
	limited := map[string]bool{"foo0": true, "foo1": true, "foo5": true}
	for _, c := range []struct {
		number, count int64
		pinned        string
		limited       map[string]bool
		want          []string
	}{
		{1, 1, "", nil, []string{"foo0", "foo1", "foo2", "foo3", "foo4", "foo5"}},
		{1, 3, "", nil, []string{"foo0", "foo3"}},
		{3, 3, "", nil, []string{"foo2", "foo5"}},
		{2, 3, "foo5", nil, []string{"foo1", "foo4", "foo5"}},
		// The hosts the limit targets are distributed among themselves:
		// with limit foo0,foo1,foo5 and 3 slices, each slice has one of
		// them. The others keep their slice from the rows above.
		{1, 3, "", limited, []string{"foo0", "foo3"}},
		{2, 3, "", limited, []string{"foo1", "foo4"}},
		{3, 3, "", limited, []string{"foo2", "foo5"}},
		// A pinned host is in every slice, targeted or not.
		{1, 2, "foo5", limited, []string{"foo0", "foo2", "foo4", "foo5"}},
		{2, 2, "foo5", limited, []string{"foo1", "foo3", "foo5"}},
		{2, 2, "foo3", limited, []string{"foo1", "foo3", "foo4"}},
	} {
		got := names(slicedHosts(hosts, c.number, c.count, c.pinned, c.limited))
		if !slices.Equal(got, c.want) {
			t.Errorf("slice %d/%d pinned %q limited %v: %v, want %v", c.number, c.count, c.pinned, c.limited != nil, got, c.want)
		}
	}
}

// A slice of the run evaluates the limit against the enabled hosts, as the
// launch counted them: a disabled host named all must not stand for the
// pattern all, or both slices would be left without a host.
func TestJobRunSliceIgnoresDisabledHosts(t *testing.T) {
	database := claimScratchDB(t)
	ctx := context.Background()
	org := insertRow(t, database, "main_organization", map[string]any{"name": "zz-slice-org"})
	invID := insertRow(t, database, "main_inventory", map[string]any{"name": "zz-slice-inv", "organization_id": org, "kind": "", "variables": ""})
	for name, enabled := range map[string]bool{"a": true, "b": true, "all": false} {
		insertRow(t, database, "main_host", map[string]any{"name": name, "inventory_id": invID, "enabled": enabled, "ansible_facts": "{}", "variables": ""})
	}
	inv, err := models.GetInventory(ctx, database.Pool, invID)
	if err != nil {
		t.Fatal(err)
	}
	d := &Dispatcher{DB: database}
	for slice, want := range map[int64][]string{1: {"a"}, 2: {"b"}} {
		r := &jobRun{baseRun: baseRun{d: d, ctx: ctx}, inventory: inv,
			job: &models.Job{Limit: "all", JobSliceCount: 2, JobSliceNumber: slice}}
		hosts, err := r.inventoryHosts(false)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, h := range hosts {
			got = append(got, h.Name)
		}
		if !slices.Equal(got, want) {
			t.Errorf("slice %d: %v, want %v", slice, got, want)
		}
	}
}
