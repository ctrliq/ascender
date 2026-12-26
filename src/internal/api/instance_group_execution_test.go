package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

// execRig is a scratch server with one instance group, whose admin the
// test user is when it is not a superuser.
type execRig struct {
	*dbServer
	t    *testing.T
	id   int64
	path string
}

func newExecRig(t *testing.T) *execRig {
	t.Helper()
	d, database := newScratchServer(t, "zz-ig-exec")
	r := &execRig{dbServer: d, t: t}
	st, resp := d.do("POST", "/api/v2/instance_groups/", map[string]any{"name": "zz-east"})
	d.expect(st, resp, http.StatusCreated, "")
	r.id = d.id(resp)
	r.path = fmt.Sprintf("/api/v2/instance_groups/%d/", r.id)
	if _, err := database.Pool.Exec(context.Background(), `INSERT INTO main_rbac_roles_members (role_id, user_id) SELECT admin_role_id, $2 FROM main_instancegroup WHERE id = $1`, r.id, d.user.ID); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *execRig) send(method, path string, body any, want int) map[string]any {
	r.t.Helper()
	st, resp := r.do(method, path, body)
	r.expect(st, resp, want, "")
	out := map[string]any{}
	_ = json.Unmarshal([]byte(resp), &out)
	return out
}

func TestInstanceGroupExecutionSettings(t *testing.T) {
	r := newExecRig(t)
	ctx := context.Background()
	got := r.send("GET", r.path, nil, 200)
	for _, k := range igExecutionFields {
		if v, ok := got[k]; !ok || v != nil {
			t.Errorf("a new group's %s is %v, want null", k, v)
		}
	}
	got = r.send("PATCH", r.path, map[string]any{"container_run_options": []string{"--network", "pasta"}, "isolation_show_paths": []string{"/etc/pki:/etc/pki:O"},
		"task_env": map[string]any{"HTTPS_PROXY": "proxy.lab:3128", "RETRIES": 3}}, 200)
	for k, want := range map[string]any{"container_run_options": []any{"--network", "pasta"}, "isolation_show_paths": []any{"/etc/pki:/etc/pki:O"},
		"task_env": map[string]any{"HTTPS_PROXY": "proxy.lab:3128", "RETRIES": "3"}} {
		if !reflect.DeepEqual(got[k], want) {
			t.Errorf("%s = %#v, want %#v", k, got[k], want)
		}
	}
	// Neither a PATCH nor a PUT that leaves them out changes them.
	r.send("PATCH", r.path, map[string]any{"max_forks": 3}, 200)
	if got = r.send("PUT", r.path, map[string]any{"name": "zz-east"}, 200); got["container_run_options"] == nil || got["task_env"] == nil {
		t.Errorf("a PUT without the settings cleared them: %v", got)
	}
	// An empty value is a value; null is not one, in the database either.
	if got = r.send("PATCH", r.path, map[string]any{"container_run_options": []string{}, "isolation_show_paths": []string{}, "task_env": map[string]any{}}, 200); !reflect.DeepEqual(got["container_run_options"], []any{}) ||
		!reflect.DeepEqual(got["isolation_show_paths"], []any{}) || !reflect.DeepEqual(got["task_env"], map[string]any{}) {
		t.Errorf("empty values read back as %v", got)
	}
	r.send("PATCH", r.path, map[string]any{"container_run_options": nil, "isolation_show_paths": nil, "task_env": nil}, 200)
	var null bool
	if err := r.Q().QueryRow(ctx, `SELECT container_run_options IS NULL AND isolation_show_paths IS NULL AND task_env IS NULL FROM main_instancegroup WHERE id = $1`, r.id).Scan(&null); err != nil || !null {
		t.Errorf("cleared settings are not NULL (%v)", err)
	}

	for _, c := range []struct {
		field string
		value any
	}{
		{"container_run_options", "--network pasta"}, {"container_run_options", []any{map[string]any{"network": "pasta"}}}, {"container_run_options", []any{nil}},
		{"isolation_show_paths", []string{"relative/path"}}, {"isolation_show_paths", []string{"/src:/dest:bogus"}}, {"isolation_show_paths", []string{"/a:/b:z:z"}},
		{"task_env", []string{"FOO=bar"}}, {"task_env", map[string]any{"FOO": map[string]any{"nested": "v"}}}, {"task_env", map[string]any{"FOO": nil}},
	} {
		if got = r.send("PATCH", r.path, map[string]any{c.field: c.value}, 400); got[c.field] == nil {
			t.Errorf("%s = %v: error %v does not name the field", c.field, c.value, got)
		}
	}
}

func TestContainerGroupTakesNoPodmanOptions(t *testing.T) {
	r := newExecRig(t)
	refused := func(method, path string, body map[string]any) {
		t.Helper()
		if got := r.send(method, path, body, 400); !strings.Contains(fmt.Sprint(got["container_run_options"]), "pod_spec_override") {
			t.Errorf("%s %v: %v", method, body, got)
		}
	}
	refused("POST", "/api/v2/instance_groups/", map[string]any{"name": "zz-pods", "is_container_group": true, "container_run_options": []string{}})
	pods := int64(r.send("POST", "/api/v2/instance_groups/", map[string]any{"name": "zz-pods", "is_container_group": true}, 201)["id"].(float64))
	path := fmt.Sprintf("/api/v2/instance_groups/%d/", pods)
	refused("PATCH", path, map[string]any{"container_run_options": []string{"--network", "pasta"}})
	r.send("PATCH", path, map[string]any{"isolation_show_paths": []string{"/etc/pki"}, "task_env": map[string]string{"FOO": "bar"}, "container_run_options": nil}, 200)

	// Nor can a group with podman options become one, but register_queue
	// makes it one without them.
	r.send("PATCH", r.path, map[string]any{"container_run_options": []string{"--network", "pasta"}}, 200)
	refused("PATCH", r.path, map[string]any{"is_container_group": true})
	if _, _, err := r.RegisterQueue(context.Background(), QueueRegistration{Name: "zz-east", IsContainerGroup: true}); err != nil {
		t.Fatal(err)
	}
	if got := r.send("PATCH", r.path, map[string]any{"max_forks": 4}, 200); got["is_container_group"] != true || got["container_run_options"] != nil {
		t.Errorf("registered as a container group: %v", got)
	}
}

// Only a superuser changes the settings, and only a superuser or a system
// auditor learns them: not from the group, its lists, its activity, a
// filter, an ordering, or the answer to a guess.
func TestInstanceGroupExecutionSettingsAccess(t *testing.T) {
	r := newExecRig(t)
	ctx := context.Background()
	const secret = "http://user:zz-sekrit@proxy.lab:3128"
	stored := map[string]any{"container_run_options": []string{"--network", "pasta"}, "isolation_show_paths": []string{"/etc/pki"}, "task_env": map[string]string{"HTTPS_PROXY": secret}}
	r.send("PATCH", r.path, stored, 200)
	opts := func() *OMap {
		st, resp := r.do("OPTIONS", r.path, nil)
		r.expect(st, resp, 200, "")
		doc, err := DecodeOrdered(resp)
		if err != nil {
			t.Fatal(err)
		}
		return doc.(*OMap)
	}
	if d := omapGet(opts(), "actions", "PUT", "container_run_options", "default"); fmt.Sprint(d) != "[--network slirp4netns:enable_ipv6=true]" {
		t.Errorf("a superuser's default is %v", d)
	}
	if d, ok := omapGet(opts(), "actions", "PUT", "isolation_show_paths", "default").([]any); !ok || len(d) != 0 {
		t.Errorf("a superuser's default paths are %v", d)
	}

	scratchInsert(t, r.DB, "main_unifiedjob", map[string]any{"name": "zz", "status": "successful", "instance_group_id": r.id, "polymorphic_ctype_id": r.CT.ID("main.job")})

	r.user.IsSuperuser = false
	for _, path := range []string{r.path, "/api/v2/instance_groups/", "/api/v2/activity_stream/"} {
		if st, resp := r.do("GET", path, nil); st != 200 || strings.Contains(resp, "sekrit") || strings.Contains(resp, `"task_env"`) || strings.Contains(resp, "pasta") {
			t.Errorf("a group admin's GET %s: %d %s", path, st, resp)
		}
	}
	if omapGet(opts(), "actions", "PUT") == nil {
		t.Error("a group admin has no PUT")
	}
	if d := omapGet(opts(), "actions", "PUT", "container_run_options", "default"); d != nil {
		t.Errorf("a group admin sees the global setting %v", d)
	}
	r.send("PATCH", r.path, map[string]any{"max_forks": 10}, 200)
	r.send("PUT", r.path, map[string]any{"name": "zz-east"}, 200)
	for k, v := range stored {
		// The stored value and another get the same answer.
		for _, v := range []any{v, nil, "x", []string{"--privileged"}, map[string]string{"LD_PRELOAD": "/tmp/evil.so"}} {
			st, resp := r.do("PATCH", r.path, map[string]any{k: v})
			if want := fmt.Sprintf(`{"detail":"Only a system administrator can change %s."}`, k); st != 403 || resp != want {
				t.Errorf("a group admin's %s = %v: %d %s", k, v, st, resp)
			}
		}
	}

	// A system auditor who administers the group sees them and may send
	// them back, not change them.
	r.user.IsSystemAuditor = true
	if got := r.send("GET", r.path, nil, 200); fmt.Sprint(got["task_env"]) != "map[HTTPS_PROXY:"+secret+"]" {
		t.Errorf("an auditor sees %v", got["task_env"])
	}
	r.send("PATCH", r.path, stored, 200)
	for k := range stored {
		r.send("PATCH", r.path, map[string]any{k: nil}, 403)
	}
	r.user.IsSystemAuditor = false

	for _, k := range igExecutionFields {
		for _, q := range []string{k + "__icontains=sekrit", k + "__startswith=x", k + "__isnull=true", k + "=x", "not__" + k + "__icontains=x", "or__" + k + "__icontains=x", "chain__" + k + "__icontains=x", "order_by=" + k, "order_by=-" + k} {
			if st, resp := r.do("GET", "/api/v2/instance_groups/?"+q, nil); st == 200 {
				t.Errorf("filter %s is allowed: %s", q, resp)
			}
		}
		for _, list := range []string{"unified_jobs", "jobs"} {
			for _, q := range []string{"instance_group__" + k + "__icontains=" + url.QueryEscape("sekrit"), "order_by=instance_group__" + k} {
				if st, _ := r.do("GET", "/api/v2/"+list+"/?"+q, nil); st == 200 {
					t.Errorf("filter %s?%s is allowed", list, q)
				}
			}
		}
	}
	if st, resp := r.do("GET", "/api/v2/instance_groups/?search=sekrit", nil); st != 200 || !strings.Contains(resp, `"count":0`) {
		t.Errorf("search: %d %s", st, resp)
	}
	r.user.IsSuperuser = true
	var n int
	if err := r.Q().QueryRow(ctx, `SELECT count(*) FROM main_activitystream WHERE object1 = 'instance_group' AND operation = 'update' AND changes::text LIKE '%task_env%'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d activity entries for the change, want 1 (%v)", n, err)
	}
}
