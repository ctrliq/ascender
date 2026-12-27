package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ctrliq/ascender/internal/auth"
)

// A builder's instance groups: an ordered list like a job template's, kept
// by a copy, and the preferred groups of the builds it launches; without
// any, a build has none and runs on the control plane.
func TestEEBuilderInstanceGroups(t *testing.T) {
	d, database := newScratchServer(t, "zz-eeb-groups")
	ctx := context.Background()
	send := func(method, path string, body any, want int) map[string]any {
		t.Helper()
		st, resp := d.do(method, path, body)
		d.expect(st, resp, want, "")
		out := map[string]any{}
		_ = json.Unmarshal([]byte(resp), &out)
		return out
	}
	org := send("POST", "/api/v2/organizations/", map[string]any{"name": "zz-eeb-org"}, http.StatusCreated)["id"]
	project := send("POST", "/api/v2/projects/", map[string]any{"name": "zz-eeb-project", "organization": org, "scm_type": "git", "scm_url": "https://example.com/zz.git"}, http.StatusCreated)["id"]
	if _, err := database.Pool.Exec(ctx, `UPDATE main_project SET execution_environment_files = '["ee/execution-environment.yml"]' WHERE unifiedjobtemplate_ptr_id = $1`, project); err != nil {
		t.Fatal(err)
	}
	b := send("POST", "/api/v2/execution_environment_builders/", map[string]any{"name": "zz-eeb", "organization": org, "project": project,
		"execution_environment_file": "ee/execution-environment.yml", "image": "registry.example.com/zz/ee", "tag": "v1"}, http.StatusCreated)
	path := fmt.Sprintf("/api/v2/execution_environment_builders/%v/", b["id"])
	// The project's summary, in the list (loaded for the page at once) and
	// in the detail.
	wantProject := fmt.Sprintf("map[allow_override:false description: id:%v name:zz-eeb-project scm_type:git status:pending]", project)
	list := send("GET", "/api/v2/execution_environment_builders/", nil, http.StatusOK)["results"].([]any)
	if got := fmt.Sprint(list[0].(map[string]any)["summary_fields"].(map[string]any)["project"]); got != wantProject {
		t.Errorf("the list's project summary is %s, want %s", got, wantProject)
	}
	if got := fmt.Sprint(send("GET", path, nil, http.StatusOK)["summary_fields"].(map[string]any)["project"]); got != wantProject {
		t.Errorf("the detail's project summary is %s, want %s", got, wantProject)
	}
	// The tag goes in its own field: the build appends it to the image.
	if got := fmt.Sprint(send("PATCH", path, map[string]any{"image": "registry.example.com/zz/ee:v2"}, http.StatusBadRequest)["image"]); got != "[The container image name registry.example.com/zz/ee:v2 includes a tag or digest; set the tag in the tag field.]" {
		t.Errorf("an image with a tag: %s", got)
	}
	if got := b["related"].(map[string]any)["instance_groups"]; got != path+"instance_groups/" {
		t.Errorf("related instance_groups = %v", got)
	}
	first := send("POST", "/api/v2/instance_groups/", map[string]any{"name": "zz-eeb-first"}, http.StatusCreated)["id"]
	second := send("POST", "/api/v2/instance_groups/", map[string]any{"name": "zz-eeb-second"}, http.StatusCreated)["id"]

	groups := func(p string) []any {
		t.Helper()
		var ids []any
		for _, g := range send("GET", p+"instance_groups/", nil, http.StatusOK)["results"].([]any) {
			ids = append(ids, g.(map[string]any)["id"])
		}
		return ids
	}
	cache := func(build map[string]any) string {
		t.Helper()
		var raw *string
		if err := database.Pool.QueryRow(ctx, `SELECT preferred_instance_groups_cache::text FROM main_unifiedjob WHERE id = $1`, build["id"]).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if raw == nil {
			return "NULL"
		}
		return *raw
	}

	if got := groups(path); len(got) != 0 {
		t.Fatalf("a new builder has groups %v", got)
	}
	if got := cache(send("POST", path+"launch/", map[string]any{}, http.StatusCreated)); got != "NULL" {
		t.Errorf("a build of a builder without groups prefers %s, want NULL", got)
	}
	send("POST", path+"instance_groups/", map[string]any{"id": second}, http.StatusNoContent)
	send("POST", path+"instance_groups/", map[string]any{"id": first}, http.StatusNoContent)
	if got := groups(path); fmt.Sprint(got) != fmt.Sprint([]any{second, first}) {
		t.Errorf("groups %v, want [%v %v] in the order added", got, second, first)
	}
	if got, want := cache(send("POST", path+"launch/", map[string]any{}, http.StatusCreated)), fmt.Sprintf("[%v, %v]", second, first); got != want {
		t.Errorf("a build prefers %s, want %s", got, want)
	}
	// The build list filters on a build's own fields, as its OPTIONS says.
	if got := send("GET", fmt.Sprintf("/api/v2/builds/?execution_environment_builder=%v&source_project_update__isnull=true&scm_revision=", b["id"]), nil, http.StatusOK)["count"]; fmt.Sprint(got) != "2" {
		t.Errorf("builds of the builder: %v, want 2", got)
	}
	// Each build names its builder, loaded for the page at once.
	for _, item := range send("GET", "/api/v2/builds/", nil, http.StatusOK)["results"].([]any) {
		sf := item.(map[string]any)["summary_fields"].(map[string]any)
		if got := fmt.Sprint(sf["execution_environment_builder"]); !strings.Contains(got, "name:zz-eeb ") {
			t.Errorf("a build's builder summary is %s", got)
		}
	}
	if got := send("GET", path+"builds/?scm_revision=zz-none", nil, http.StatusOK)["count"]; fmt.Sprint(got) != "0" {
		t.Errorf("builds of another revision: %v, want 0", got)
	}
	cp := send("POST", path+"copy/", map[string]any{"name": "zz-eeb copy"}, http.StatusCreated)
	if got := groups(fmt.Sprintf("/api/v2/execution_environment_builders/%v/", cp["id"])); fmt.Sprint(got) != fmt.Sprint([]any{second, first}) {
		t.Errorf("the copy's groups are %v", got)
	}
	send("POST", path+"instance_groups/", map[string]any{"id": second, "disassociate": true}, http.StatusNoContent)
	if got := groups(path); fmt.Sprint(got) != fmt.Sprint([]any{first}) {
		t.Errorf("after a disassociate, groups %v", got)
	}
	// Deleting a group takes it out of the builder's list.
	send("DELETE", fmt.Sprintf("/api/v2/instance_groups/%v/", first), nil, http.StatusNoContent)
	if got := groups(path); len(got) != 0 {
		t.Errorf("a deleted group is still listed: %v", got)
	}
}

// Deleting an organization deletes its builders, with their roles, and is
// refused while a build of one of them runs, even one started while the
// builder belonged to another organization.
func TestEEBuilderOrganizationDelete(t *testing.T) {
	d, database := newScratchServer(t, "zz-eeb-orgdel")
	ctx := context.Background()
	send := func(method, path string, body any, want int) map[string]any {
		t.Helper()
		st, resp := d.do(method, path, body)
		d.expect(st, resp, want, "")
		out := map[string]any{}
		_ = json.Unmarshal([]byte(resp), &out)
		return out
	}
	first := send("POST", "/api/v2/organizations/", map[string]any{"name": "zz-eeb-org-first"}, http.StatusCreated)["id"]
	second := send("POST", "/api/v2/organizations/", map[string]any{"name": "zz-eeb-org-second"}, http.StatusCreated)["id"]
	project := send("POST", "/api/v2/projects/", map[string]any{"name": "zz-eeb-orgdel-project", "organization": first, "scm_type": "git", "scm_url": "https://example.com/zz.git"}, http.StatusCreated)["id"]
	if _, err := database.Pool.Exec(ctx, `UPDATE main_project SET execution_environment_files = '["execution-environment.yml"]' WHERE unifiedjobtemplate_ptr_id = $1`, project); err != nil {
		t.Fatal(err)
	}
	b := send("POST", "/api/v2/execution_environment_builders/", map[string]any{"name": "zz-eeb-orgdel", "organization": first, "project": project,
		"execution_environment_file": "execution-environment.yml", "image": "registry.example.com/zz/ee", "tag": "v1"}, http.StatusCreated)
	path := fmt.Sprintf("/api/v2/execution_environment_builders/%v/", b["id"])
	build := send("POST", path+"launch/", map[string]any{}, http.StatusCreated)["id"]
	if _, err := database.Pool.Exec(ctx, `UPDATE main_unifiedjob SET status = 'running' WHERE id = $1`, build); err != nil {
		t.Fatal(err)
	}
	user := send("POST", "/api/v2/users/", map[string]any{"username": "zz-eeb-orgdel-user", "password": "zz-Password-1"}, http.StatusCreated)["id"]
	admin := b["summary_fields"].(map[string]any)["object_roles"].(map[string]any)["admin_role"].(map[string]any)["id"]
	send("POST", fmt.Sprintf("/api/v2/users/%v/roles/", user), map[string]any{"id": admin}, http.StatusNoContent)

	send("PATCH", path, map[string]any{"organization": second}, http.StatusOK)
	send("DELETE", fmt.Sprintf("/api/v2/organizations/%v/", second), nil, http.StatusConflict)
	if _, err := database.Pool.Exec(ctx, `UPDATE main_unifiedjob SET status = 'successful' WHERE id = $1`, build); err != nil {
		t.Fatal(err)
	}
	send("DELETE", fmt.Sprintf("/api/v2/organizations/%v/", second), nil, http.StatusNoContent)
	send("GET", path, nil, http.StatusNotFound)
	var roles, members int
	if err := database.Pool.QueryRow(ctx, `SELECT count(*) FROM main_rbac_roles r JOIN django_content_type ct ON ct.id = r.content_type_id
		WHERE ct.app_label = 'main' AND ct.model = 'executionenvironmentbuilder' AND r.object_id = $1`, b["id"]).Scan(&roles); err != nil {
		t.Fatal(err)
	}
	if err := database.Pool.QueryRow(ctx, `SELECT count(*) FROM main_rbac_roles_members WHERE role_id = $1`, admin).Scan(&members); err != nil {
		t.Fatal(err)
	}
	if roles != 0 || members != 0 {
		t.Errorf("the deleted builder left %d roles and %d memberships", roles, members)
	}
}

// An organization's execution environment admin who may use a project
// creates a builder of it; a project they may not use is refused.
func TestEEBuilderCreateByOrgAdmin(t *testing.T) {
	d, database := newScratchServer(t, "zz-eeb-orgadmin")
	ctx := context.Background()
	send := func(method, path string, body any, want int) map[string]any {
		t.Helper()
		st, resp := d.do(method, path, body)
		d.expect(st, resp, want, "")
		out := map[string]any{}
		_ = json.Unmarshal([]byte(resp), &out)
		return out
	}
	org := send("POST", "/api/v2/organizations/", map[string]any{"name": "zz-eeb-orgadmin-org"}, http.StatusCreated)
	project := func(name string) map[string]any {
		p := send("POST", "/api/v2/projects/", map[string]any{"name": name, "organization": org["id"], "scm_type": "git", "scm_url": "https://example.com/zz.git"}, http.StatusCreated)
		if _, err := database.Pool.Exec(ctx, `UPDATE main_project SET execution_environment_files = '["execution-environment.yml"]' WHERE unifiedjobtemplate_ptr_id = $1`, p["id"]); err != nil {
			t.Fatal(err)
		}
		return p
	}
	usable, other := project("zz-eeb-orgadmin-usable"), project("zz-eeb-orgadmin-other")
	user := send("POST", "/api/v2/users/", map[string]any{"username": "zz-eeb-orgadmin-user", "password": "zz-Password-1"}, http.StatusCreated)["id"]
	role := func(obj map[string]any, name string) any {
		return obj["summary_fields"].(map[string]any)["object_roles"].(map[string]any)[name].(map[string]any)["id"]
	}
	send("POST", fmt.Sprintf("/api/v2/users/%v/roles/", user), map[string]any{"id": role(org, "execution_environment_admin_role")}, http.StatusNoContent)
	send("POST", fmt.Sprintf("/api/v2/users/%v/roles/", user), map[string]any{"id": role(usable, "use_role")}, http.StatusNoContent)

	admin := d.user
	u, err := auth.UserByID(ctx, database.Pool, int64(user.(float64)))
	if err != nil {
		t.Fatal(err)
	}
	d.user = u
	defer func() { d.user = admin }()
	builder := map[string]any{"name": "zz-eeb-orgadmin", "organization": org["id"], "project": usable["id"],
		"execution_environment_file": "execution-environment.yml", "image": "registry.example.com/zz/ee", "tag": "v1"}
	send("POST", "/api/v2/execution_environment_builders/", builder, http.StatusCreated)
	builder["name"], builder["project"] = "zz-eeb-orgadmin-other", other["id"]
	send("POST", "/api/v2/execution_environment_builders/", builder, http.StatusForbidden)
}

// A build's events carry the parent each was stored with, which the job
// output uses to collapse a play or a task.
func TestEEBuildEventsParent(t *testing.T) {
	d, database := newScratchServer(t, "zz-eeb-events")
	ctx := context.Background()
	send := func(method, path string, body any, want int) map[string]any {
		t.Helper()
		st, resp := d.do(method, path, body)
		d.expect(st, resp, want, "")
		out := map[string]any{}
		_ = json.Unmarshal([]byte(resp), &out)
		return out
	}
	org := send("POST", "/api/v2/organizations/", map[string]any{"name": "zz-eeb-events-org"}, http.StatusCreated)["id"]
	project := send("POST", "/api/v2/projects/", map[string]any{"name": "zz-eeb-events-project", "organization": org, "scm_type": "git", "scm_url": "https://example.com/zz.git"}, http.StatusCreated)["id"]
	if _, err := database.Pool.Exec(ctx, `UPDATE main_project SET execution_environment_files = '["execution-environment.yml"]' WHERE unifiedjobtemplate_ptr_id = $1`, project); err != nil {
		t.Fatal(err)
	}
	b := send("POST", "/api/v2/execution_environment_builders/", map[string]any{"name": "zz-eeb-events", "organization": org, "project": project,
		"execution_environment_file": "execution-environment.yml", "image": "registry.example.com/zz/ee", "tag": "v1"}, http.StatusCreated)
	build := int64(send("POST", fmt.Sprintf("/api/v2/execution_environment_builders/%v/launch/", b["id"]), map[string]any{}, http.StatusCreated)["id"].(float64))
	const table, col = "main_executionenvironmentbuilderbuildevent", "execution_environment_builder_build_id"
	scratchEvent(t, d, database, table, col, build, map[string]any{"event": "playbook_on_play_start", "counter": 1, "uuid": "zz-play", "event_data": "{}"})
	task := scratchEvent(t, d, database, table, col, build, map[string]any{"event": "playbook_on_task_start", "counter": 2, "uuid": "zz-task", "parent_uuid": "zz-play", "event_data": "{}"})
	// The websocket sends the parent too.
	created := colOf[time.Time](ctx, d.Q(), "main_unifiedjob", "created", build)
	msg, err := d.eventPayload(ctx, &wsEventRef{Table: table, ID: task, JobCreated: created})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := msg.Get("parent_uuid"); got != "zz-play" {
		t.Errorf("the websocket sends the task's parent_uuid as %v, want zz-play", got)
	}
	results := send("GET", fmt.Sprintf("/api/v2/builds/%d/events/", build), nil, http.StatusOK)["results"].([]any)
	if len(results) != 2 {
		t.Fatalf("%d events, want 2", len(results))
	}
	if got := results[1].(map[string]any)["parent_uuid"]; got != "zz-play" {
		t.Errorf("the task's parent_uuid is %v, want zz-play", got)
	}
	if got := send("GET", fmt.Sprintf("/api/v2/builds/%d/events/?parent_uuid=zz-play", build), nil, http.StatusOK)["count"]; fmt.Sprint(got) != "1" {
		t.Errorf("events under the play: %v, want 1", got)
	}
}

// A build is listed, and so followed over the websocket, only for those who
// may read its builder: once the builder moves to another organization,
// the first one's admins see its builds no more, as its detail refuses them.
func TestEEBuildAccessAfterMove(t *testing.T) {
	d, database := newScratchServer(t, "zz-eeb-move")
	ctx := context.Background()
	send := func(method, path string, body any, want int) map[string]any {
		t.Helper()
		st, resp := d.do(method, path, body)
		d.expect(st, resp, want, "")
		out := map[string]any{}
		_ = json.Unmarshal([]byte(resp), &out)
		return out
	}
	first := send("POST", "/api/v2/organizations/", map[string]any{"name": "zz-eeb-move-first"}, http.StatusCreated)
	second := send("POST", "/api/v2/organizations/", map[string]any{"name": "zz-eeb-move-second"}, http.StatusCreated)["id"]
	project := send("POST", "/api/v2/projects/", map[string]any{"name": "zz-eeb-move-project", "organization": first["id"], "scm_type": "git", "scm_url": "https://example.com/zz.git"}, http.StatusCreated)["id"]
	if _, err := database.Pool.Exec(ctx, `UPDATE main_project SET execution_environment_files = '["execution-environment.yml"]' WHERE unifiedjobtemplate_ptr_id = $1`, project); err != nil {
		t.Fatal(err)
	}
	b := send("POST", "/api/v2/execution_environment_builders/", map[string]any{"name": "zz-eeb-move", "organization": first["id"], "project": project,
		"execution_environment_file": "execution-environment.yml", "image": "registry.example.com/zz/ee", "tag": "v1"}, http.StatusCreated)
	path := fmt.Sprintf("/api/v2/execution_environment_builders/%v/", b["id"])
	build := send("POST", path+"launch/", map[string]any{}, http.StatusCreated)["id"]
	user := send("POST", "/api/v2/users/", map[string]any{"username": "zz-eeb-move-user", "password": "zz-Password-1"}, http.StatusCreated)["id"]
	orgAdmin := first["summary_fields"].(map[string]any)["object_roles"].(map[string]any)["admin_role"].(map[string]any)["id"]
	send("POST", fmt.Sprintf("/api/v2/users/%v/roles/", user), map[string]any{"id": orgAdmin}, http.StatusNoContent)

	admin := d.user
	u, err := auth.UserByID(ctx, database.Pool, int64(user.(float64)))
	if err != nil {
		t.Fatal(err)
	}
	listed := func() float64 {
		t.Helper()
		d.user = u
		defer func() { d.user = admin }()
		return send("GET", fmt.Sprintf("/api/v2/unified_jobs/?id=%v", build), nil, http.StatusOK)["count"].(float64)
	}
	if n := listed(); n != 1 {
		t.Fatalf("the organization's admin sees %v of its builder's builds, want 1", n)
	}
	send("PATCH", path, map[string]any{"organization": second}, http.StatusOK)
	if n := listed(); n != 0 {
		t.Errorf("the first organization's admin still sees %v builds of the moved builder", n)
	}
	d.user = u
	send("GET", fmt.Sprintf("/api/v2/builds/%v/", build), nil, http.StatusForbidden)
	d.user = admin
}

// Builds filter on their builder's fields, through the build list and the
// unified job list alike.
func TestEEBuildFilterByBuilder(t *testing.T) {
	d, database := newScratchServer(t, "zz-eeb-filter")
	ctx := context.Background()
	send := func(method, path string, body any, want int) map[string]any {
		t.Helper()
		st, resp := d.do(method, path, body)
		d.expect(st, resp, want, "")
		out := map[string]any{}
		_ = json.Unmarshal([]byte(resp), &out)
		return out
	}
	org := send("POST", "/api/v2/organizations/", map[string]any{"name": "zz-eeb-filter-org"}, http.StatusCreated)["id"]
	project := send("POST", "/api/v2/projects/", map[string]any{"name": "zz-eeb-filter-project", "organization": org, "scm_type": "git", "scm_url": "https://example.com/zz.git"}, http.StatusCreated)["id"]
	if _, err := database.Pool.Exec(ctx, `UPDATE main_project SET execution_environment_files = '["execution-environment.yml"]' WHERE unifiedjobtemplate_ptr_id = $1`, project); err != nil {
		t.Fatal(err)
	}
	b := send("POST", "/api/v2/execution_environment_builders/", map[string]any{"name": "zz-eeb-filter-builder", "organization": org, "project": project,
		"execution_environment_file": "execution-environment.yml", "image": "registry.example.com/zz/ee", "tag": "v1"}, http.StatusCreated)
	send("POST", fmt.Sprintf("/api/v2/execution_environment_builders/%v/launch/", b["id"]), map[string]any{}, http.StatusCreated)
	for _, c := range []struct {
		query string
		want  float64
	}{
		{"/api/v2/builds/?execution_environment_builder__name__icontains=eeb-filter-builder", 1},
		{"/api/v2/builds/?execution_environment_builder__name__icontains=zz-no-such", 0},
		{"/api/v2/builds/?execution_environment_builder__organization__name=zz-eeb-filter-org", 1},
		{"/api/v2/builds/?execution_environment_builder__project__name=zz-eeb-filter-project", 1},
		{"/api/v2/unified_jobs/?executionenvironmentbuilderbuild__execution_environment_builder__name__icontains=eeb-filter-builder", 1},
		{"/api/v2/unified_jobs/?executionenvironmentbuilderbuild__execution_environment_builder__name__icontains=zz-no-such", 0},
		{fmt.Sprintf("/api/v2/execution_environment_builders/%v/builds/?execution_environment_builder__name=zz-eeb-filter-builder", b["id"]), 1},
		{"/api/v2/execution_environment_builders/?project__name=zz-eeb-filter-project", 1},
	} {
		if n := send("GET", c.query, nil, http.StatusOK)["count"]; n != c.want {
			t.Errorf("%s: count %v, want %v", c.query, n, c.want)
		}
	}
}

// role_level keeps the builders on whose role of that name the user holds
// one, as for any model with roles.
func TestEEBuilderRoleLevel(t *testing.T) {
	d, database := newScratchServer(t, "zz-eeb-rolelevel")
	ctx := context.Background()
	send := func(method, path string, body any, want int) map[string]any {
		t.Helper()
		st, resp := d.do(method, path, body)
		d.expect(st, resp, want, "")
		out := map[string]any{}
		_ = json.Unmarshal([]byte(resp), &out)
		return out
	}
	org := send("POST", "/api/v2/organizations/", map[string]any{"name": "zz-eeb-rl-org"}, http.StatusCreated)["id"]
	project := send("POST", "/api/v2/projects/", map[string]any{"name": "zz-eeb-rl-project", "organization": org, "scm_type": "git", "scm_url": "https://example.com/zz.git"}, http.StatusCreated)["id"]
	if _, err := database.Pool.Exec(ctx, `UPDATE main_project SET execution_environment_files = '["execution-environment.yml"]' WHERE unifiedjobtemplate_ptr_id = $1`, project); err != nil {
		t.Fatal(err)
	}
	builder := func(name string) map[string]any {
		return send("POST", "/api/v2/execution_environment_builders/", map[string]any{"name": name, "organization": org, "project": project,
			"execution_environment_file": "execution-environment.yml", "image": "registry.example.com/zz/ee", "tag": "v1"}, http.StatusCreated)
	}
	admin, read := builder("zz-eeb-rl-admin"), builder("zz-eeb-rl-read")
	user := send("POST", "/api/v2/users/", map[string]any{"username": "zz-eeb-rl-user", "password": "zz-Password-1"}, http.StatusCreated)["id"]
	role := func(o map[string]any, n string) any {
		return o["summary_fields"].(map[string]any)["object_roles"].(map[string]any)[n].(map[string]any)["id"]
	}
	send("POST", fmt.Sprintf("/api/v2/users/%v/roles/", user), map[string]any{"id": role(admin, "admin_role")}, http.StatusNoContent)
	send("POST", fmt.Sprintf("/api/v2/users/%v/roles/", user), map[string]any{"id": role(read, "read_role")}, http.StatusNoContent)
	superuser := d.user
	u, err := auth.UserByID(ctx, database.Pool, int64(user.(float64)))
	if err != nil {
		t.Fatal(err)
	}
	d.user = u
	defer func() { d.user = superuser }()
	names := func(level string) string {
		t.Helper()
		var out []string
		for _, r := range send("GET", "/api/v2/execution_environment_builders/?order_by=name&role_level="+level, nil, http.StatusOK)["results"].([]any) {
			out = append(out, r.(map[string]any)["name"].(string))
		}
		return strings.Join(out, ",")
	}
	if got := names("admin_role"); got != "zz-eeb-rl-admin" {
		t.Errorf("role_level=admin_role: %s", got)
	}
	if got := names("read_role"); got != "zz-eeb-rl-admin,zz-eeb-rl-read" {
		t.Errorf("role_level=read_role: %s", got)
	}
}
