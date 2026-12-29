package api

import (
	"context"

	"github.com/ctrliq/ascender/internal/db"
	"github.com/ctrliq/ascender/internal/hostpattern"
	"github.com/ctrliq/ascender/internal/models"
)

// LimitMatchedHosts evaluates a job's limit against an inventory the way
// Ansible will (see hostpattern): the names of the inventory's hosts the
// limit targets, disabled ones only with includeDisabled. ok is false
// when there is no limit, or one only Ansible can evaluate (subscripts,
// @ limit files): the caller then goes by the whole inventory.
//
// The hosts and groups are those InventoryScriptData writes, a group's
// hosts including its descendant groups' hosts; a smart inventory has no
// groups.
func LimitMatchedHosts(ctx context.Context, q db.Querier, v *models.Inventory, limit string, includeDisabled bool) (matched map[string]bool, ok bool, err error) {
	l, ok := hostpattern.Parse(limit)
	if !ok {
		return nil, false, nil
	}
	sql, args, err := inventoryHostsSQL(v, "h.name", includeDisabled)
	if err != nil {
		return nil, false, err
	}
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, false, err
	}
	inv := &hostpattern.Inventory{Groups: map[string][]string{}}
	known := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, false, err
		}
		inv.Hosts = append(inv.Hosts, name)
		known[name] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if v.Kind != "smart" {
		// Every group with the hosts of it and its descendants
		// (main_group_parents: from_group_id is the child); UNION stops
		// at cycles.
		rows, err := q.Query(ctx, `WITH RECURSIVE tree(root, gid) AS (
				SELECT id, id FROM main_group WHERE inventory_id = $1
				UNION SELECT t.root, gp.from_group_id FROM tree t JOIN main_group_parents gp ON gp.to_group_id = t.gid)
			SELECT g.name, h.name FROM tree t JOIN main_group g ON g.id = t.root
				LEFT JOIN main_group_hosts gh ON gh.group_id = t.gid LEFT JOIN main_host h ON h.id = gh.host_id`, v.ID)
		if err != nil {
			return nil, false, err
		}
		for rows.Next() {
			var group string
			var host *string
			if err := rows.Scan(&group, &host); err != nil {
				rows.Close()
				return nil, false, err
			}
			members := inv.Groups[group]
			if host != nil && known[*host] {
				members = append(members, *host)
			}
			inv.Groups[group] = members
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, false, err
		}
		// An explicit ungrouped keeps its child groups' hosts (see
		// hostpattern.Inventory).
		rows, err = q.Query(ctx, `SELECT c.name FROM main_group_parents gp
				JOIN main_group p ON p.id = gp.to_group_id JOIN main_group c ON c.id = gp.from_group_id
			WHERE p.inventory_id = $1 AND p.name = 'ungrouped'`, v.ID)
		if err != nil {
			return nil, false, err
		}
		for rows.Next() {
			var child string
			if err := rows.Scan(&child); err != nil {
				rows.Close()
				return nil, false, err
			}
			if inv.Children == nil {
				inv.Children = map[string][]string{}
			}
			inv.Children["ungrouped"] = append(inv.Children["ungrouped"], child)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, false, err
		}
	}
	matched, ok = l.Match(inv)
	return matched, ok, nil
}
