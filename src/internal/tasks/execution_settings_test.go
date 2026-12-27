package tasks

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ctrliq/ascender/internal/models"
)

// settle sets global settings on every task process of the rig.
func (r *claimRig) settle(t *testing.T, values map[string]any) {
	t.Helper()
	for k, v := range values {
		if err := r.d[0].Settings.Set(context.Background(), k, v); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range r.d {
		if err := d.Settings.Reload(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

// Every way a run reaches a container (podman here, a worker on an
// execution node, a pod) takes the group's value of a setting, an empty
// one too, and the global one where the group has none.
func TestExecutionSettings(t *testing.T) {
	r := newClaimRig(t)
	ctx, d := context.Background(), r.d[0]
	r.settle(t, map[string]any{"DEFAULT_CONTAINER_RUN_OPTIONS": []any{"--network", "slirp4netns:enable_ipv6=true"}, "ASCENDER_ISOLATION_SHOW_PATHS": []any{"/etc/pki"},
		"ASCENDER_TASK_ENV": map[string]any{"FOO": "global", "KEEP": "me"}, "ASCENDER_MOUNT_ISOLATED_PATHS_ON_K8S": true})
	ee := &models.ExecutionEnvironment{Image: "example.com/ee"}
	for _, c := range []struct {
		name               string
		columns            map[string]any
		options            []any
		mounts, podMounts  any
		foo, noProxy, keep string
	}{
		{"follows", nil, []any{"--user=root", "--network", "slirp4netns:enable_ipv6=true"}, []any{"/etc/pki:/etc/pki:z"}, "/etc/pki>/etc/pki ro=false", "global", "", "me"},
		{"own", map[string]any{"container_run_options": `["--network", "pasta"]`, "isolation_show_paths": `["/srv/certs:/etc/pki:ro"]`, "task_env": `{"FOO": "group", "NO_PROXY": ".lab"}`},
			[]any{"--user=root", "--network", "pasta"}, []any{"/srv/certs:/etc/pki:ro"}, "/srv/certs>/etc/pki ro=true", "group", ".lab", "me"},
		{"empty", map[string]any{"container_run_options": `[]`, "isolation_show_paths": `[]`, "task_env": `{}`}, []any{"--user=root"}, nil, "", "global", "", "me"},
	} {
		set := map[string]any{"name": "zz-" + c.name, "policy_instance_list": "[]"}
		for k, v := range c.columns {
			set[k] = v
		}
		id := insertRow(t, r.db, "main_instancegroup", set)
		es, err := d.executionSettingsFor(ctx, &id)
		if err != nil {
			t.Fatal(err)
		}
		p, err := d.eeWorkerParams(ctx, ee, es)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(p["container_options"], c.options) || !reflect.DeepEqual(p["container_volume_mounts"], c.mounts) {
			t.Errorf("%s: worker options %v, mounts %v", c.name, p["container_options"], p["container_volume_mounts"])
		}
		// A build's own options follow the group's on an execution node
		// too, and change nothing of the group's.
		withBuild := es
		withBuild.extraRunOptions = []string{"--privileged"}
		p, err = d.eeWorkerParams(ctx, ee, withBuild)
		if err != nil {
			t.Fatal(err)
		}
		if want := append(append([]any{}, c.options...), "--privileged"); !reflect.DeepEqual(p["container_options"], want) {
			t.Errorf("%s: build worker options %v, want %v", c.name, p["container_options"], want)
		}
		if got := d.containerRunOptions(ctx, es); len(got) > 0 && got[len(got)-1] == "--privileged" {
			t.Errorf("%s: the group's options took the build's: %v", c.name, got)
		}
		spec, err := d.podDefinition(ctx, &containerGroup{Name: "zz", MeshNode: "hop"}, 1, ee, es, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := podMounts(spec); got != c.podMounts {
			t.Errorf("%s: pod mounts %q, want %q", c.name, got, c.podMounts)
		}
		env := (&baseRun{d: d, ctx: ctx, settings: es}).baseEnv()
		if env["FOO"] != c.foo || env["NO_PROXY"] != c.noProxy || env["KEEP"] != c.keep {
			t.Errorf("%s: FOO=%q NO_PROXY=%q KEEP=%q", c.name, env["FOO"], env["NO_PROXY"], env["KEEP"])
		}
	}
	// The group's variables are laid over a copy, not over the setting.
	if v, _ := d.Settings.Get(ctx, "ASCENDER_TASK_ENV"); fmt.Sprint(v) != "map[FOO:global KEEP:me]" {
		t.Errorf("ASCENDER_TASK_ENV is now %v", v)
	}
	if es, err := d.executionSettingsFor(ctx, nil); err != nil || es.runOptions != nil || es.showPaths != nil || es.taskEnv != nil {
		t.Errorf("no group: %+v, %v", es, err)
	}
}

func podMounts(spec map[string]any) string {
	ps := spec["spec"].(map[string]any)
	paths := map[any]any{}
	vols, _ := ps["volumes"].([]any)
	for _, v := range vols {
		m := v.(map[string]any)
		paths[m["name"]] = m["hostPath"].(map[string]any)["path"]
	}
	mounts, _ := ps["containers"].([]any)[0].(map[string]any)["volumeMounts"].([]any)
	var out []string
	for _, v := range mounts {
		m := v.(map[string]any)
		out = append(out, fmt.Sprintf("%v>%v ro=%v", paths[m["name"]], m["mountPath"], m["readOnly"]))
	}
	return strings.Join(out, " ")
}

// An ad hoc command runs with the settings of the group it was placed in;
// a project update with those of the control plane group, even the sync of
// a job, which is recorded in the job's group.
func TestRunTakesItsGroupsExecutionSettings(t *testing.T) {
	r := newClaimRig(t)
	ctx, d := context.Background(), r.d[0]
	podman := filepath.Join(t.TempDir(), "podman")
	if err := os.WriteFile(podman, []byte("#!/bin/sh\ncat >/dev/null </dev/null\nprintf '%s' '{\"awx_display.py\": \"x\"}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	d.Cfg.ContainerRuntime, d.Cfg.ProjectsRoot, d.Cfg.JobOutputRoot = podman, t.TempDir(), t.TempDir()
	r.settle(t, map[string]any{"ASCENDER_ISOLATION_BASE_PATH": t.TempDir()})
	if _, err := r.db.Pool.Exec(ctx, `UPDATE main_instancegroup SET container_run_options = '["--network", "zz-control"]', isolation_show_paths = '["/srv/control"]', task_env = '{"WHERE": "control"}' WHERE name = 'controlplane'`); err != nil {
		t.Fatal(err)
	}
	east := insertRow(t, r.db, "main_instancegroup", map[string]any{"name": "zz-east", "policy_instance_list": "[]", "container_run_options": `["--network", "zz-east"]`,
		"isolation_show_paths": `["/srv/east"]`, "task_env": `{"WHERE": "east"}`})
	org := insertRow(t, r.db, "main_organization", map[string]any{"name": "zz"})
	ee := insertRow(t, r.db, "main_executionenvironment", map[string]any{"name": "zz", "image": "example.com/ee", "pull": "never"})
	inv := insertRow(t, r.db, "main_inventory", map[string]any{"name": "zz", "organization_id": org})
	task := func(ctype string) int64 {
		return insertRow(t, r.db, "main_unifiedjob", map[string]any{"name": "zz", "status": "waiting", "launch_type": "sync", "polymorphic_ctype_id": r.ct.ID(ctype),
			"instance_group_id": east, "execution_node": "zz-a", "controller_node": "zz-a", "execution_environment_id": ee, "created": time.Now(), "dependencies_processed": true})
	}
	check := func(id int64, own, other string) {
		t.Helper()
		var status, args, explanation, traceback string
		var env []byte
		if err := r.db.Pool.QueryRow(ctx, `SELECT status, job_args, job_env, job_explanation, result_traceback FROM main_unifiedjob WHERE id = $1`, id).Scan(&status, &args, &env, &explanation, &traceback); err != nil {
			t.Fatal(err)
		}
		vars := map[string]any{}
		_ = json.Unmarshal(env, &vars)
		if !strings.Contains(args, `"--network", "zz-`+own+`"`) || !strings.Contains(args, "/srv/"+own+":/srv/"+own+":z") || vars["WHERE"] != own ||
			strings.Contains(args, "zz-"+other) || strings.Contains(args, "/srv/"+other) || strings.Contains(args, "slirp4netns") {
			t.Errorf("%s run: WHERE=%v, %s (%s %s %s)", own, vars["WHERE"], args, status, explanation, traceback)
		}
	}

	cmd := task("main.adhoccommand")
	insertRow(t, r.db, "main_adhoccommand", map[string]any{"unifiedjob_ptr_id": cmd, "module_name": "ping", "inventory_id": inv, "forks": 1, "job_type": "run"})
	if err := d.runAdHocCommand(ctx, ctx, cmd); err != nil {
		t.Logf("ad hoc command: %v", err)
	}
	check(cmd, "east", "control")

	project := insertRow(t, r.db, "main_unifiedjobtemplate", map[string]any{"name": "zz", "organization_id": org, "polymorphic_ctype_id": r.ct.ID("main.project")})
	insertRow(t, r.db, "main_project", map[string]any{"unifiedjobtemplate_ptr_id": project, "scm_type": "git", "scm_url": "https://example.invalid/zz.git", "local_path": "_1__zz"})
	sync := task("main.projectupdate")
	if _, err := r.db.Pool.Exec(ctx, `UPDATE main_unifiedjob SET unified_job_template_id = $2 WHERE id = $1`, sync, project); err != nil {
		t.Fatal(err)
	}
	insertRow(t, r.db, "main_projectupdate", map[string]any{"unifiedjob_ptr_id": sync, "project_id": project, "scm_type": "git", "scm_url": "https://example.invalid/zz.git", "local_path": "_1__zz", "job_type": "check", "job_tags": "update_git"})
	if err := d.runProjectUpdate(ctx, ctx, sync); err != nil {
		t.Logf("project update: %v", err)
	}
	check(sync, "control", "east")
}
