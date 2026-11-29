package web

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Job Radar: a live picture of where work runs. Every instance that runs
// jobs is a node, sized and coloured by the capacity it has used, and every
// inventory sits on a ring around them; a job links the instance it runs
// on (its execution_node) to its inventory, and a link thickens and warms
// with the number of jobs in the window. The page reads a snapshot from
// /job_radar/data, through the API as the signed-in user, and reads it
// again when the websocket reports a job's status change. On a larger site
// the centre can show instance groups instead, each expanding into its
// members.

func (u *UI) registerJobRadar(mux *http.ServeMux) {
	mux.HandleFunc("/job_radar", u.protected(u.jobRadar))
	mux.HandleFunc("/job_radar/{$}", u.protected(u.jobRadar))
	mux.HandleFunc("GET /job_radar/data", u.protected(u.jobRadarData))
}

func (u *UI) jobRadar(w http.ResponseWriter, r *http.Request, uc *userContext) {
	if !(uc.User.IsSuperuser || uc.User.IsSystemAuditor) {
		u.notFound(w, r, uc)
		return
	}
	p := u.newPage(r, uc, "Job Radar")
	p.Nav = navigation(uc, "/job_radar")
	p.Data["d3"] = true
	u.render(w, r, "job_radar", p)
}

// jobRadarWindows are the windows, in minutes, the page offers. 0 is
// "Now": the jobs under way, and those that finished in the last
// jobRadarNowGrace, so that the page sees how a job it watched ended.
var jobRadarWindows = map[int]bool{0: true, 15: true, 60: true, 240: true, 1440: true}

const jobRadarNowGrace = 30 * time.Second

// jobRadarJobTypes are the kinds of unified job that run against an
// inventory, with their list endpoints.
var jobRadarJobTypes = []struct{ kind, path string }{
	{"job", "/api/v2/jobs/"},
	{"ad_hoc_command", "/api/v2/ad_hoc_commands/"},
	{"inventory_update", "/api/v2/inventory_updates/"},
}

func (u *UI) jobRadarData(w http.ResponseWriter, r *http.Request, uc *userContext) {
	if !(uc.User.IsSuperuser || uc.User.IsSystemAuditor) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	window, err := strconv.Atoi(r.URL.Query().Get("window"))
	if err != nil || !jobRadarWindows[window] {
		window = 60
	}
	now := time.Now().UTC()
	span := time.Duration(window) * time.Minute
	if window == 0 {
		span = jobRadarNowGrace
	}
	since := now.Add(-span).Format("2006-01-02T15:04:05.000000Z")

	instances := []map[string]any{}
	if all, _, _ := u.listAll(r, "/api/v2/instances/?order_by=hostname"); all != nil {
		for _, v := range all {
			i, _ := v.(map[string]any)
			if i == nil || i["node_type"] == "hop" {
				continue
			}
			instances = append(instances, map[string]any{
				"id": i["id"], "hostname": i["hostname"], "node_type": i["node_type"], "node_state": i["node_state"],
				"enabled": i["enabled"], "capacity": i["capacity"], "consumed_capacity": i["consumed_capacity"],
				"jobs_running": i["jobs_running"],
			})
		}
	}

	// Instance groups with the hostnames of their members, for the view by
	// group (a job names the group it ran in).
	groups := []map[string]any{}
	if all, _, _ := u.listAll(r, "/api/v2/instance_groups/?order_by=name"); all != nil {
		for _, v := range all {
			g, _ := v.(map[string]any)
			if g == nil {
				continue
			}
			members := []any{}
			if g["is_container_group"] != true {
				if ms, _, _ := u.listAll(r, "/api/v2/instance_groups/"+str(g["id"])+"/instances/?order_by=hostname"); ms != nil {
					for _, m := range ms {
						if mi, _ := m.(map[string]any); mi != nil && mi["node_type"] != "hop" {
							members = append(members, mi["hostname"])
						}
					}
				}
			}
			groups = append(groups, map[string]any{
				"id": g["id"], "name": g["name"], "is_container_group": g["is_container_group"],
				"capacity": g["capacity"], "consumed_capacity": g["consumed_capacity"],
				"jobs_running": g["jobs_running"], "instances": members,
			})
		}
	}

	inventories := []map[string]any{}
	if all, _, _ := u.listAll(r, "/api/v2/inventories/?order_by=name"); all != nil {
		for _, v := range all {
			i, _ := v.(map[string]any)
			if i == nil {
				continue
			}
			inventories = append(inventories, map[string]any{
				"id": i["id"], "name": i["name"], "kind": i["kind"], "total_hosts": i["total_hosts"],
			})
		}
	}

	// Each kind twice: what is under way now, and what finished in the
	// window. A job can be in both reads only by finishing between them.
	jobs := []map[string]any{}
	seen := map[string]bool{}
	for _, t := range jobRadarJobTypes {
		for _, q := range []url.Values{
			{"status__in": {"pending,waiting,running"}},
			{"finished__gt": {since}},
		} {
			q.Set("order_by", "-id")
			q.Set("page_size", "200")
			for _, v := range u.listResults(r, t.path+"?"+q.Encode()) {
				j, _ := v.(map[string]any)
				if j == nil || j["inventory"] == nil {
					continue
				}
				key := t.kind + ":" + str(j["id"])
				if seen[key] {
					continue
				}
				seen[key] = true
				jobs = append(jobs, map[string]any{
					"id": j["id"], "type": t.kind, "name": j["name"], "status": j["status"],
					"inventory": j["inventory"], "node": j["execution_node"], "instance_group": j["instance_group"],
					"started": j["started"], "finished": j["finished"],
				})
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"now": now.Format(time.RFC3339), "window": window,
		"instances": instances, "instance_groups": groups, "inventories": inventories, "jobs": jobs,
	})
}
