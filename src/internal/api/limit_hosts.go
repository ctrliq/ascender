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
		// Every group with the hosts of it and its descendants: each
		// membership is carried up to the parents (main_group_parents:
		// from_group_id is the child), UNION keeping one row per group
		// and host, which also stops at cycles. A group without hosts
		// comes back once, with none.
		rows, err := q.Query(ctx, `WITH RECURSIVE member(gid, hid) AS (
				SELECT gh.group_id, gh.host_id FROM main_group_hosts gh JOIN main_group g ON g.id = gh.group_id WHERE g.inventory_id = $1
				UNION SELECT gp.to_group_id, m.hid FROM member m JOIN main_group_parents gp ON gp.from_group_id = m.gid)
			SELECT g.name, h.name FROM main_group g LEFT JOIN member m ON m.gid = g.id LEFT JOIN main_host h ON h.id = m.hid
			WHERE g.inventory_id = $1`, v.ID)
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
		// Each group's child groups: an explicit ungrouped keeps its
		// children's hosts, and groups Ansible merges when it renames
		// them pass their hosts up to each other's parents (see
		// hostpattern.Inventory).
		rows, err = q.Query(ctx, `SELECT p.name, c.name FROM main_group_parents gp
				JOIN main_group p ON p.id = gp.to_group_id JOIN main_group c ON c.id = gp.from_group_id
			WHERE p.inventory_id = $1`, v.ID)
		if err != nil {
			return nil, false, err
		}
		inv.Children = map[string][]string{}
		for rows.Next() {
			var parent, child string
			if err := rows.Scan(&parent, &child); err != nil {
				rows.Close()
				return nil, false, err
			}
			inv.Children[parent] = append(inv.Children[parent], child)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, false, err
		}
	}
	matched, ok = l.Match(inv)
	return matched, ok, nil
}
