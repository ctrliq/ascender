package tasks

import (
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
		// Only the hosts the limit targets are distributed: with limit
		// foo0,foo1,foo5 and 3 slices, each slice has one of them.
		{1, 3, "", limited, []string{"foo0"}},
		{2, 3, "", limited, []string{"foo1"}},
		{3, 3, "", limited, []string{"foo5"}},
		// A pinned host is in every slice, targeted or not.
		{1, 2, "foo5", limited, []string{"foo0", "foo5"}},
		{2, 2, "foo5", limited, []string{"foo1", "foo5"}},
		{2, 2, "foo3", limited, []string{"foo1", "foo3"}},
	} {
		got := names(slicedHosts(hosts, c.number, c.count, c.pinned, c.limited))
		if !slices.Equal(got, c.want) {
			t.Errorf("slice %d/%d pinned %q limited %v: %v, want %v", c.number, c.count, c.pinned, c.limited != nil, got, c.want)
		}
	}
}
