package tasks

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/ctrliq/ascender/internal/activity"
	"github.com/ctrliq/ascender/internal/api"
	"github.com/ctrliq/ascender/internal/config"
	"github.com/ctrliq/ascender/internal/db"
	"github.com/ctrliq/ascender/internal/models"
	"github.com/ctrliq/ascender/internal/settings"
)

// A sync with overwrite set deletes the hosts and groups the source made
// that its inventory no longer lists (ctrliq/ascender#1224); without
// overwrite they stay. A host added by hand is never the source's to delete.
func TestPerformUpdateOverwriteDeletesVanishedHosts(t *testing.T) {
	testPerformUpdateOverwrite(t, claimScratchDB(t))
}

func testPerformUpdateOverwrite(t *testing.T, database *db.DB) {
	ctx := context.Background()
	cts, err := models.LoadContentTypes(ctx, database.Pool)
	if err != nil {
		t.Fatal(err)
	}
	cascader, err := models.LoadCascader(ctx, database.Pool)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := settings.LoadRegistry()
	if err != nil {
		t.Fatal(err)
	}
	store := settings.NewStore(database, registry, "zz")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := &config.Config{ClusterHostID: "zz-inv", Version: "test"}
	srv := &api.Server{Cfg: cfg, DB: database, Settings: store, CT: cts, Roles: models.RoleFactory{CT: cts}, Cascade: cascader, Activity: activity.New("zz-inv"), Log: log}
	d := &Dispatcher{Cfg: cfg, DB: database, CT: cts, Log: log, Settings: store, API: srv}
	ilog := func(int, string, ...any) {}

	org := insertRow(t, database, "main_organization", map[string]any{"name": "zz-org"})

	// ansible-inventory --list output for an INI file with a [web] group.
	listing := func(hosts ...string) []byte {
		quoted := make([]string, len(hosts))
		for i, h := range hosts {
			quoted[i] = `"` + h + `"`
		}
		return []byte(`{"_meta": {"hostvars": {}}, "all": {"children": ["ungrouped", "web"]}, "web": {"hosts": [` + strings.Join(quoted, ", ") + `]}}`)
	}
	hostNames := func(inv int64) string {
		t.Helper()
		rows, err := database.Pool.Query(ctx, `SELECT name FROM main_host WHERE inventory_id = $1 ORDER BY name`, inv)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var names []string
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				t.Fatal(err)
			}
			names = append(names, n)
		}
		return strings.Join(names, ",")
	}

	for _, tc := range []struct {
		name      string
		overwrite bool
		want      string
	}{
		{"overwrite", true, "manual,web1,web2"},
		{"keep", false, "manual,web1,web2,web3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invID := insertRow(t, database, "main_inventory", map[string]any{"name": "zz-inv-" + tc.name, "organization_id": org, "kind": "", "variables": ""})
			ujt := insertRow(t, database, "main_unifiedjobtemplate", map[string]any{"name": "zz-src-" + tc.name, "status": "never updated"})
			insertRow(t, database, "main_inventorysource", map[string]any{"unifiedjobtemplate_ptr_id": ujt, "inventory_id": invID, "source": "scm",
				"overwrite": tc.overwrite, "source_vars": "", "source_path": "hosts.ini"})
			insertRow(t, database, "main_host", map[string]any{"name": "manual", "inventory_id": invID, "enabled": true, "ansible_facts": "{}", "variables": ""})
			inventory, err := models.GetInventory(ctx, database.Pool, invID)
			if err != nil {
				t.Fatal(err)
			}
			iu := &models.InventoryUpdate{Source: "scm", Overwrite: tc.overwrite, InventorySourceID: &ujt}
			opts := importOptions{overwrite: tc.overwrite}
			if err := d.performUpdate(ctx, opts, listing("web1", "web2", "web3"), iu, inventory, "zz", ilog); err != nil {
				t.Fatal(err)
			}
			if got := hostNames(invID); got != "manual,web1,web2,web3" {
				t.Fatalf("first sync: %s", got)
			}
			if err := d.performUpdate(ctx, opts, listing("web1", "web2"), iu, inventory, "zz", ilog); err != nil {
				t.Fatal(err)
			}
			if got := hostNames(invID); got != tc.want {
				t.Errorf("second sync: %s, want %s", got, tc.want)
			}
		})
	}
}
