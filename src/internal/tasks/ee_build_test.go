package tasks

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ctrliq/ascender/internal/models"
)

// A build runs build_ee.yml from a copy of its builder's project, in the
// control plane execution environment, privileged unless
// EXECUTION_ENVIRONMENT_BUILDER_CONTAINER_OPTIONS names other options. With
// Galaxy credentials on the organization it builds a copy of the definition
// that names them in a config file beside it.
func TestEEBuildRun(t *testing.T) {
	r := newClaimRig(t)
	ctx, d := context.Background(), r.d[0]
	// The fake runtime keeps a copy of the private data directory (the
	// mount on /runner/) and its arguments, and ends the run as failed.
	keep := t.TempDir()
	podman := filepath.Join(t.TempDir(), "podman")
	script := `#!/bin/sh
cat >/dev/null </dev/null
case "$*" in *--entrypoint*) printf '%s' '{"awx_display.py": "x"}'; exit 0;; esac
echo "$*" > ` + keep + `/args
for a in "$@"; do case "$a" in */:/runner/:Z) cp -r "${a%/:/runner/:Z}" ` + keep + `/pdd;; esac; done
exit 1
`
	if err := os.WriteFile(podman, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	projects := t.TempDir()
	d.Cfg.ContainerRuntime, d.Cfg.ProjectsRoot, d.Cfg.JobOutputRoot = podman, projects, t.TempDir()
	r.settle(t, map[string]any{"ASCENDER_ISOLATION_BASE_PATH": t.TempDir()})
	// The definition's directory is a link only the execution environment
	// can follow: the controller reads and writes where it leads.
	if err := os.MkdirAll(filepath.Join(projects, "zz_ee", "defs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/runner/project/defs", filepath.Join(projects, "zz_ee", "ee")); err != nil {
		t.Fatal(err)
	}
	definition := "version: 3\nadditional_build_steps:\n  prepend_galaxy: RUN true\n"
	if err := os.WriteFile(filepath.Join(projects, "zz_ee", "defs", "execution-environment.yml"), []byte(definition), 0o644); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	org := insertRow(t, r.db, "main_organization", map[string]any{"name": "zz", "description": "", "max_hosts": 0, "created": now, "modified": now})
	ee := insertRow(t, r.db, "main_executionenvironment", map[string]any{"name": "zz control", "image": "example.com/ee", "pull": "never", "managed": true,
		"description": "", "created": now, "modified": now})
	_ = ee
	ctype := insertRow(t, r.db, "main_credentialtype", map[string]any{"name": "zz Galaxy", "kind": "galaxy", "namespace": "galaxy_api_token", "managed": true,
		"description": "", "inputs": "{}", "injectors": "{}", "created": now, "modified": now})
	galaxy := insertRow(t, r.db, "main_credential", map[string]any{"name": "zz galaxy", "credential_type_id": ctype, "organization_id": org, "description": "",
		"inputs": `{"url": "https://galaxy.example.com/", "token": "zz-token"}`, "created": now, "modified": now})
	insertRow(t, r.db, "main_organizationgalaxycredentialmembership", map[string]any{"organization_id": org, "credential_id": galaxy, "position": 0})
	project := insertRow(t, r.db, "main_unifiedjobtemplate", map[string]any{"name": "zz", "organization_id": org, "polymorphic_ctype_id": r.ct.ID("main.project"),
		"status": "ok", "description": "", "created": now, "modified": now})
	insertRow(t, r.db, "main_project", map[string]any{"unifiedjobtemplate_ptr_id": project, "scm_type": "", "local_path": "zz_ee"})
	builder := insertRow(t, r.db, "main_executionenvironmentbuilder", map[string]any{"name": "zz", "description": "", "image": "registry.example.com/zz/ee",
		"tag": "v1", "execution_environment_file": "ee/execution-environment.yml", "organization_id": org, "project_id": project, "created": now, "modified": now})
	b, err := models.GetExecutionEnvironmentBuilder(ctx, r.db.Pool, builder)
	if err != nil {
		t.Fatal(err)
	}
	var id int64
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if id, err = models.CreateExecutionEnvironmentBuild(ctx, tx, r.ct, b, nil, "manual"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.Pool.Exec(ctx, `UPDATE main_unifiedjob SET status = 'waiting', execution_node = 'zz-a', controller_node = 'zz-a' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if err := d.runEEBuild(ctx, ctx, id); err != nil {
		t.Logf("build: %v", err)
	}

	var status, args, explanation, traceback string
	var eeID *int64
	if err := r.db.Pool.QueryRow(ctx, `SELECT status, job_args, job_explanation, result_traceback, execution_environment_id FROM main_unifiedjob WHERE id = $1`, id).
		Scan(&status, &args, &explanation, &traceback, &eeID); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || !strings.Contains(args, `"--privileged"`) || !strings.Contains(args, `"example.com/ee"`) || !strings.HasSuffix(args, `"@/runner/env/extravars", ".ascender_build_ee.yml"]`) {
		t.Errorf("status %s, args %s (%s %s)", status, args, explanation, traceback)
	}
	if eeID == nil {
		t.Error("the build recorded no execution environment")
	}
	pdd := filepath.Join(keep, "pdd")
	read := func(rel string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(pdd, rel))
		if err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
		return string(b)
	}
	if !strings.Contains(read("project/.ascender_build_ee.yml"), "ansible-builder") {
		t.Error("the playbook is not in the project copy")
	}
	extra := read("env/extravars")
	for _, want := range []string{"!unsafe 'execution_environment_image': !unsafe 'registry.example.com/zz/ee'\n", "!unsafe 'execution_environment_tag': !unsafe 'v1'\n",
		"!unsafe 'execution_environment_build_file': !unsafe 'defs/.ascender-execution-environment.yml'\n"} {
		if !strings.Contains(extra, want) {
			t.Errorf("extra vars lack %q:\n%s", want, extra)
		}
	}
	if cfg := read("project/defs/.ascender_galaxy.cfg"); cfg != "[galaxy]\nserver_list = server0\n\n[galaxy_server.server0]\nurl = https://galaxy.example.com/\ntoken = zz-token\n\n" {
		t.Errorf("galaxy config:\n%s", cfg)
	}
	want := `{
  "version": 3,
  "additional_build_steps": {
    "prepend_galaxy": [
      "RUN true",
      "ENV ANSIBLE_CONFIG=/build/ascender/.ascender_galaxy.cfg"
    ]
  },
  "additional_build_files": [
    {
      "src": ".ascender_galaxy.cfg",
      "dest": "ascender"
    }
  ]
}
`
	if got := read("project/defs/.ascender-execution-environment.yml"); got != want {
		t.Errorf("definition:\n%s\nwant:\n%s", got, want)
	}
	if got := read("project/defs/execution-environment.yml"); got != definition {
		t.Errorf("the definition itself changed:\n%s", got)
	}

	// The options setting replaces --privileged.
	r.settle(t, map[string]any{"EXECUTION_ENVIRONMENT_BUILDER_CONTAINER_OPTIONS": []any{"--cap-add=SYS_ADMIN"}})
	tx, err = r.db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if id, err = models.CreateExecutionEnvironmentBuild(ctx, tx, r.ct, b, nil, "manual"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.Pool.Exec(ctx, `UPDATE main_unifiedjob SET status = 'waiting', execution_node = 'zz-a', controller_node = 'zz-a' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if err := d.runEEBuild(ctx, ctx, id); err != nil {
		t.Logf("build: %v", err)
	}
	if err := r.db.Pool.QueryRow(ctx, `SELECT job_args FROM main_unifiedjob WHERE id = $1`, id).Scan(&args); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(args, "--privileged") || !strings.Contains(args, `"--cap-add=SYS_ADMIN"`) {
		t.Errorf("args with the options setting: %s", args)
	}

	// A builder whose project is gone fails its build without running it.
	if _, err := r.db.Pool.Exec(ctx, `UPDATE main_executionenvironmentbuilder SET project_id = NULL WHERE id = $1`, builder); err != nil {
		t.Fatal(err)
	}
	b.ProjectID = nil
	tx, err = r.db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if id, err = models.CreateExecutionEnvironmentBuild(ctx, tx, r.ct, b, nil, "manual"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.Pool.Exec(ctx, `UPDATE main_unifiedjob SET status = 'waiting' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	_ = d.runEEBuild(ctx, ctx, id)
	if err := r.db.Pool.QueryRow(ctx, `SELECT status, job_explanation FROM main_unifiedjob WHERE id = $1`, id).Scan(&status, &explanation); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || explanation != "Execution environment build could not start because it does not have a valid project." {
		t.Errorf("without a project: %s, %q", status, explanation)
	}
}
