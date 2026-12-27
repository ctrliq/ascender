package tasks

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ctrliq/ascender/internal/models"
	"github.com/ctrliq/ascender/internal/pyyaml"
)

// This file runs an execution environment build
// (docs/execution_environment_builder.md): the builder's project is synced
// and copied as for a job, and build_ee.yml, run from the copy in the
// control plane execution environment with the privileges buildah needs,
// builds the definition file with ansible-builder and buildah and pushes
// the image. Its events are stored as the build's own.

//go:embed eebuild/build_ee.yml
var buildEEPlaybook []byte

const (
	// eeBuildPlaybookName is the playbook's name in the copied project, one
	// a project file is unlikely to have.
	eeBuildPlaybookName = ".ascender_build_ee.yml"
	// eeBuildGalaxyConfigName is the ansible.cfg naming the organization's
	// Galaxy servers, written beside the definition.
	eeBuildGalaxyConfigName = ".ascender_galaxy.cfg"
	// eeBuildDefinitionName is the copy of the definition that adds it.
	eeBuildDefinitionName = ".ascender-execution-environment.yml"
)

// eeBuildRun is the state of one build.
type eeBuildRun struct {
	baseRun
	uj      *models.UnifiedJob
	build   *models.ExecutionEnvironmentBuild
	builder *models.ExecutionEnvironmentBuilder
	project *models.Project
}

// runEEBuild executes one execution environment build.
func (d *Dispatcher) runEEBuild(jobCtx, bg context.Context, id int64) (err error) {
	build, err := models.GetExecutionEnvironmentBuild(bg, d.DB.Pool, id)
	if err != nil {
		return err
	}
	uj, err := models.ScanUnifiedJob(d.DB.Pool.QueryRow(bg, `SELECT `+models.UnifiedJobColumns+` FROM main_unifiedjob uj WHERE uj.id = $1`, id))
	if err != nil {
		return err
	}
	r := &eeBuildRun{baseRun: d.newBaseRun(bg, id, "execution_environment_builder_build", "main.executionenvironmentbuilderbuild"), uj: uj, build: build}
	defer r.recoverPanic("execution environment build", r.finish, &err)
	status := uj.Status
	if err := r.startable("execution environment build", &status, uj.CancelFlag); err != nil {
		return err
	}
	if r.builder, err = models.GetExecutionEnvironmentBuilder(bg, d.DB.Pool, build.BuilderID); err != nil {
		return err
	}
	if r.builder.ProjectID != nil {
		r.project, _ = models.GetProject(bg, d.DB.Pool, *r.builder.ProjectID)
	}
	// A build runs in the control plane's execution environment, which
	// carries ansible-builder and buildah, wherever it runs.
	r.executionEnvironment(&uj.ExecutionEnvironmentID, func() *int64 {
		return models.ControlPlaneExecutionEnvironmentID(bg, d.DB.Pool)
	})
	// The group the task manager placed it in: the control plane, or one
	// of its builder's instance groups.
	return r.runTask(jobCtx, runSteps{what: "execution environment build", group: d.jobInstanceGroup(bg, id), dependencies: r.runDependencies,
		place: r.place, execute: r.execute, finish: r.finish, tracebackFor: func(string, string) bool { return true }})
}

// runDependencies is a job's dependency step for a build: a project that
// updates on launch gets a fresh check update first (unless a recent one
// exists), and a failed update fails the build. The update it depends on is
// the build's source_project_update, since the copy comes from what it
// fetched, until a sync of the build's own replaces it.
func (r *eeBuildRun) runDependencies(jobCtx context.Context) (string, error) {
	defer func() {
		_, _ = r.d.DB.Pool.Exec(r.ctx, `UPDATE main_unifiedjob SET dependencies_processed = true WHERE id = $1`, r.id)
	}()
	if r.uj.DependenciesProcessed || r.project == nil || !r.project.SCMUpdateOnLaunch {
		return "", nil
	}
	puID, st, err := r.projectUpdateDependency(jobCtx, r.project)
	if err != nil || st != "" {
		return st, err
	}
	if _, err := r.d.DB.Pool.Exec(r.ctx, `UPDATE main_executionenvironmentbuilderbuild SET source_project_update_id = $2 WHERE unifiedjob_ptr_id = $1`, r.id, puID); err != nil {
		return "error", err
	}
	r.project, _ = models.GetProject(r.ctx, r.d.DB.Pool, r.project.ID)
	return "", nil
}

// place returns the build's execution node: one of its builder's groups'
// over the mesh, a pod of a container group, or this node. On this node
// under Kubernetes the build is local work of the node's receptor, as a
// project update is.
func (r *eeBuildRun) place(igID *int64) (string, error) {
	node, err := r.placeOnGroup(igID)
	if err != nil {
		return "", err
	}
	if r.cg == nil && r.remote == "" {
		r.localWork = r.d.localWorkOnReceptor(r.ctx)
	}
	return node, nil
}

func (r *eeBuildRun) timeoutSeconds() int64 {
	return r.timeoutFrom("DEFAULT_JOB_TIMEOUT", 0)
}

// execute is BaseTask.run for the build: it returns the final status.
func (r *eeBuildRun) execute(jobCtx context.Context) (status string, err error) {
	d, ctx, id := r.d, r.ctx, r.id
	d.lifecycle(ctx, id, "pre_run")
	if r.project == nil {
		r.explain("Execution environment build could not start because it does not have a valid project.")
		return "failed", nil
	}
	if r.ee == nil {
		r.explain("Execution environment build could not start because no Execution Environment could be found.")
		return "error", nil
	}
	if err := models.EnsureEventPartition(ctx, d.DB.Pool, "main_executionenvironmentbuilderbuildevent", r.uj.Created); err != nil {
		return "error", err
	}
	cleanup, err := r.preparePDD("inventory", "env", "artifacts")
	if err != nil {
		return "error", err
	}
	defer cleanup()
	pdd := r.pdd

	// build_project_dir: the project synced and copied as for a job, the
	// playbook dropped into the copy.
	ps := &projectSync{d: d, ctx: ctx, project: r.project, jobID: id, pdd: pdd, eeID: r.uj.ExecutionEnvironmentID,
		link: func(puID int64) {
			_, _ = d.DB.Pool.Exec(ctx, `UPDATE main_executionenvironmentbuilderbuild SET source_project_update_id = $2 WHERE unifiedjob_ptr_id = $1`, id, puID)
		},
		explain: r.explain, log: r.log}
	rev, canceled, err := ps.run(jobCtx)
	if err != nil {
		return "failed", err
	}
	if canceled {
		return "canceled", nil
	}
	if jobCtx.Err() != nil {
		return r.preRunInterrupted(), nil
	}
	if rev != "" {
		if _, err := d.DB.Pool.Exec(ctx, `UPDATE main_executionenvironmentbuilderbuild SET scm_revision = $2 WHERE unifiedjob_ptr_id = $1`, id, rev); err != nil {
			return "error", err
		}
	}
	projectDir := filepath.Join(pdd, "project")
	if msg := checkBuildSources(projectDir, r.builder.ExecutionEnvironmentFile); msg != "" {
		r.explain(msg)
		return "failed", nil
	}
	if err := writeJobFile(projectDir, filepath.Join(projectDir, eeBuildPlaybookName), buildEEPlaybook, 0o644); err != nil {
		return "error", err
	}
	buildFile, err := r.addGalaxyServers(projectDir)
	if err != nil {
		return "error", err
	}
	if err := os.WriteFile(filepath.Join(pdd, "inventory", "hosts"), []byte("localhost,"), 0o600); err != nil {
		return "error", err
	}

	// build_extra_vars_file: nothing in it is a template.
	b := r.builder
	vars := []kv{{"execution_environment_image", b.Image}, {"execution_environment_tag", b.Tag},
		{"execution_environment_file", b.ExecutionEnvironmentFile}, {"execution_environment_build_file", buildFile}}
	// Local work shares the receptor's container, and so its buildah
	// storage, with other builds: keep this one's images to itself.
	if r.localWork {
		vars = append(vars, kv{"execution_environment_private_storage", true})
	}
	if b.CredentialID != nil {
		creds, err := d.loadCredentials(ctx, []int64{*b.CredentialID})
		if err != nil {
			return "error", err
		}
		if len(creds) > 0 {
			c := creds[0]
			verify := true
			if _, ok := c.inputs["verify_ssl"]; ok {
				verify = c.getBool("verify_ssl")
			}
			vars = append(vars, kv{"registry_credential", map[string]any{"host": c.get("host"), "username": c.get("username"), "password": c.get("password"), "verify_ssl": verify}})
		}
	}
	extra, err := safeDump(vars, map[string]any{})
	if err != nil {
		return "error", err
	}
	if err := os.WriteFile(filepath.Join(pdd, "env", "extravars"), []byte(extra), 0o400); err != nil {
		return "error", err
	}

	// build_env
	env := r.baseEnv()
	env["ANSIBLE_RETRY_FILES_ENABLED"] = "False"
	env["ANSIBLE_ASK_PASS"] = "False"
	env["ANSIBLE_BECOME_ASK_PASS"] = "False"
	env["DISPLAY"] = ""
	safeEnv := buildSafeEnv(env)
	r.writeRunnerSettings(r.runnerSettings(r.timeoutSeconds()))

	// buildah needs more of the kernel than a job does: privileged, unless
	// EXECUTION_ENVIRONMENT_BUILDER_CONTAINER_OPTIONS names a tighter set.
	// They follow the group's run options, here and on an execution node.
	runOptions := d.settingStrings(ctx, "EXECUTION_ENVIRONMENT_BUILDER_CONTAINER_OPTIONS")
	if len(runOptions) == 0 {
		runOptions = []string{"--privileged"}
	}
	r.settings.extraRunOptions = runOptions
	cr, st, err := r.prepareContainer(jobCtx, env, safeEnv, r.timeoutSeconds(), containerOptions{})
	if cr == nil {
		return st, err
	}
	defer cr.cleanup()
	cfg := cr.cfg
	cfg.Args = []string{"ansible-playbook", "-i", "/runner/inventory", "-e", "@/runner/env/extravars", eeBuildPlaybookName}
	if err := r.recordStart(cfg, safeEnv); err != nil {
		return "error", err
	}

	sink := newJobEventSink(ctx, d, &models.Job{UnifiedJob: models.UnifiedJob{ID: id, Created: r.uj.Created}}, nil, "", nil)
	sink.projectUpdate, sink.eeBuild = true, true
	d.lifecycle(ctx, id, "preparing_playbook")
	d.lifecycle(ctx, id, "running_playbook")
	var res runnerResult
	var runErr error
	if r.worker() {
		// On Kubernetes the control plane's receptor runs it, as it does a
		// project update, and a pod of a container group or a worker on an
		// execution node runs it elsewhere. A pod's privileges are its pod
		// specification's to give.
		kw := workerKwargs(id, cr.workerEnv, nil, r.runnerSettings(r.timeoutSeconds()), nil)
		kw["playbook"] = eeBuildPlaybookName
		var pr podResult
		if r.localWork {
			pr, runErr = d.runLocalWork(jobCtx, ctx, r.hold, id, pdd, kw, "", sink.handle, r.log)
		} else {
			pr, runErr = r.runWorker(jobCtx, kw, "", sink.handle)
		}
		res = pr.runnerResult
		if pr.Explanation != "" {
			r.explain(pr.Explanation)
		}
		if pr.Traceback != "" {
			r.traceback = pr.Traceback
		}
	} else {
		res, runErr = cfg.run(jobCtx, func(msg string, kv ...any) { r.log(msg, kv...) }, sink.handle)
	}
	d.lifecycle(ctx, id, "post_run")
	if r.hold.abandoned() || r.shutdownRequeue(res.Status, "") {
		sink.abandon()
		return "", nil
	}
	sinkErr := sink.close()
	_, _ = d.DB.Pool.Exec(ctx, `UPDATE main_unifiedjob SET emitted_events = $2 WHERE id = $1`, id, sink.count)
	if runErr != nil {
		return "error", runErr
	}
	if sinkErr != nil {
		r.traceback = "Failed to save job events: " + sinkErr.Error()
	}
	status = r.mapRunnerStatus(res.Status)
	r.recordAnsibleVersion()
	return status, nil
}

// finish writes the final status.
func (r *eeBuildRun) finish(status string) error {
	return r.finishUnified(status, time.Now(), nil, status, nil)
}

// addGalaxyServers returns the definition file to build, relative to the
// project. ansible-galaxy installs the definition's collections and roles
// inside the image build, which never sees the run's environment, so the
// organization's Galaxy servers go in as a config file: added to the build
// files of a copy of the definition, with ANSIBLE_CONFIG pointed at it in
// the galaxy stage, set last so they win over any config the definition
// names, as they do for a project update. Only that intermediate stage
// holds the file. An ENV of the tokens themselves would be echoed by
// buildah into the output; a file is only ever shown as its path. Without
// Galaxy credentials the definition is built as it is.
func (r *eeBuildRun) addGalaxyServers(projectDir string) (string, error) {
	file := r.builder.ExecutionEnvironmentFile
	orgID := r.builder.OrganizationID
	creds, err := r.d.galaxyCredentials(r.ctx, orgID)
	if err != nil || len(creds) == 0 {
		return file, err
	}
	// Read and written where the links lead (checkBuildSources has made
	// sure that is within the copy), and within the copy only.
	realFile, realDir, ok := definitionPaths(projectDir, file)
	if !ok {
		return file, fmt.Errorf("the execution environment file %s is not within the project", file)
	}
	raw, err := readJobFile(projectDir, filepath.Join(projectDir, filepath.FromSlash(realFile)), 1<<20)
	if err != nil {
		return file, err
	}
	out, ok, err := galaxyDefinition(raw)
	if err != nil || !ok {
		return file, err
	}
	dir := filepath.Join(projectDir, filepath.FromSlash(realDir))
	if err := writeJobFile(projectDir, filepath.Join(dir, eeBuildGalaxyConfigName), []byte(r.galaxyConfig(creds)), 0o600); err != nil {
		return file, err
	}
	if err := writeJobFile(projectDir, filepath.Join(dir, eeBuildDefinitionName), out, 0o600); err != nil {
		return file, err
	}
	return path.Join(realDir, eeBuildDefinitionName), nil
}

// definitionPaths is where file, the definition, and its directory are in
// the project once every link on the way is followed (projectPath): the
// controller reads and writes there, since an absolute link to
// /runner/project leads somewhere only in the execution environment. The
// directory is the same one, so the files the definition names mean what
// they did.
func definitionPaths(projectDir, file string) (realFile, realDir string, ok bool) {
	realFile, ok = projectPath(projectDir, file)
	if !ok {
		return "", "", false
	}
	realDir, ok = projectPath(projectDir, path.Dir(file))
	return realFile, realDir, ok
}

// galaxyDefinition is raw, a definition, with the Galaxy config file added
// to its build files and ANSIBLE_CONFIG pointed at it last in its
// prepend_galaxy steps. It is read as ansible-builder reads it (PyYAML's
// safe_load: aliases and merge keys followed, a repeated key's last value
// kept) and written as JSON, which safe_load reads back the same, in the
// definition's order. ok is false for a definition the playbook will
// report as wrong, or whose prepend_galaxy is neither a string nor a list,
// which is built as it is.
func galaxyDefinition(raw []byte) (out []byte, ok bool, err error) {
	loaded, err := pyyaml.Load(string(raw))
	if err != nil {
		return nil, false, nil
	}
	top, isMap := loaded.(*pyyaml.Map)
	if !isMap {
		return nil, false, nil
	}
	// A value set replaces the one PyYAML kept, the last; the copy's maps
	// are new, so an alias's other uses keep theirs.
	top = &pyyaml.Map{Keys: slices.Clone(top.Keys), Vals: slices.Clone(top.Vals)}
	set := func(m *pyyaml.Map, key string, v any) {
		for i := len(m.Keys) - 1; i >= 0; i-- {
			if m.Keys[i] == key {
				m.Vals[i] = v
				return
			}
		}
		m.Keys, m.Vals = append(m.Keys, key), append(m.Vals, v)
	}
	files, _ := top.Get("additional_build_files")
	list, _ := files.([]any)
	set(top, "additional_build_files", append(slices.Clone(list), &pyyaml.Map{Keys: []string{"src", "dest"}, Vals: []any{eeBuildGalaxyConfigName, "ascender"}}))
	stepsV, _ := top.Get("additional_build_steps")
	steps, _ := stepsV.(*pyyaml.Map)
	if steps == nil {
		steps = &pyyaml.Map{}
	}
	steps = &pyyaml.Map{Keys: slices.Clone(steps.Keys), Vals: slices.Clone(steps.Vals)}
	var galaxy []any
	switch g, _ := steps.Get("prepend_galaxy"); g := g.(type) {
	case nil:
	case string:
		galaxy = []any{g}
	case []any:
		galaxy = slices.Clone(g)
	default:
		return nil, false, nil
	}
	set(steps, "prepend_galaxy", append(galaxy, "ENV ANSIBLE_CONFIG=/build/ascender/"+eeBuildGalaxyConfigName))
	set(top, "additional_build_steps", steps)
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(top); err != nil {
		return nil, false, err
	}
	return b.Bytes(), true, nil
}

// eeBuildContainerProject is where the project copy is in the execution
// environment.
const eeBuildContainerProject = "/runner/project"

// checkBuildSources keeps a build to its project: the copy sits in the
// run's private data directory beside the extra variables, which hold the
// registry credential, and the playbook reads the definition while
// ansible-builder reads, and copies into the image, the files it names.
// So no link in the project may lead out of it, and the definition and
// the requirement and build files it names must be relative paths inside
// it, with every link on the way followed as the execution environment
// would follow it (resolveInProject). It returns why the build cannot go
// on, or "".
func checkBuildSources(projectDir, file string) string {
	var bad string
	_ = filepath.WalkDir(projectDir, func(p string, de os.DirEntry, err error) error {
		if err != nil || de.Type()&os.ModeSymlink == 0 {
			return nil
		}
		rel, err := filepath.Rel(projectDir, p)
		if err != nil {
			return nil
		}
		if !resolveInProject(projectDir, filepath.ToSlash(rel)) {
			bad = fmt.Sprintf("The project's link %s leads out of the project; an execution environment build only reads files within its project.", filepath.ToSlash(rel))
			return filepath.SkipAll
		}
		return nil
	})
	if bad != "" {
		return bad
	}
	outside := func(what, name string) string {
		return fmt.Sprintf("The execution environment file names %s %s, which is not within the project.", what, name)
	}
	if path.IsAbs(file) || !resolveInProject(projectDir, file) {
		return outside("itself as", file)
	}
	// The build writes the Galaxy config and the definition's copy beside
	// the definition: nothing of the project's may be there already, or a
	// link to one of them could read the Galaxy tokens as the definition.
	realFile, realDir, ok := definitionPaths(projectDir, file)
	if !ok {
		return outside("itself as", file)
	}
	if root, err := os.OpenRoot(projectDir); err == nil {
		defer root.Close()
		for _, name := range []string{eeBuildGalaxyConfigName, eeBuildDefinitionName} {
			rel := path.Join(realDir, name)
			if _, err := root.Lstat(filepath.FromSlash(rel)); err == nil {
				return fmt.Sprintf("The project has %s, a name an execution environment build keeps for a file of its own beside the execution environment file.", rel)
			}
		}
	}
	raw, err := readJobFile(projectDir, filepath.Join(projectDir, filepath.FromSlash(realFile)), 1<<20)
	if err != nil {
		return fmt.Sprintf("The execution environment file %s could not be read within the project.", file)
	}
	// Read as ansible-builder reads it (PyYAML's safe_load, where a
	// repeated key keeps its last value), and a definition that cannot be
	// read so is refused: what it names could not be checked.
	loaded, err := pyyaml.Load(string(raw))
	if err != nil {
		return fmt.Sprintf("The execution environment file %s is not valid YAML: %v", file, err)
	}
	def, _ := pyyaml.Plain(loaded).(map[string]any)
	deps, _ := def["dependencies"].(map[string]any)
	buildFiles, _ := def["additional_build_files"].([]any)
	// Named files are relative to the definition's directory, as named: not
	// cleaned, since a link in it changes what a later .. means.
	dir := path.Dir(file)
	named := func(what, v string) string {
		if path.IsAbs(v) || !resolveInProject(projectDir, dir+"/"+v) {
			return outside(what, v)
		}
		return ""
	}
	for _, key := range []string{"galaxy", "python", "system"} {
		if v, ok := deps[key].(string); ok {
			if msg := named("the "+key+" requirements file", v); msg != "" {
				return msg
			}
		}
	}
	for _, f := range buildFiles {
		f, _ := f.(map[string]any)
		if v, ok := f["src"].(string); ok {
			if msg := named("the build file", v); msg != "" {
				return msg
			}
		}
	}
	return ""
}

// resolveInProject follows rel, a slash-separated path from the project's
// root, a component at a time as the execution environment would, and
// reports whether it ends inside the project. A link is followed wherever
// it is met, its target read from the directory holding it; an absolute
// target is inside only under /runner/project, where the execution
// environment has the copy. A component that does not exist is taken as
// it is. A glob component (ansible-builder globs a build file's src) may
// match a link, so a .. after one is never taken to stay inside.
func resolveInProject(projectDir, rel string) bool {
	_, ok := projectPath(projectDir, rel)
	return ok
}

// projectPath follows rel as resolveInProject does and returns where it
// ends, slash-separated from the project's root, and whether that is
// inside the project.
func projectPath(projectDir, rel string) (string, bool) {
	cur := projectDir
	rest := strings.Split(rel, "/")
	globbed := false
	for hops := 0; len(rest) > 0; {
		c := rest[0]
		rest = rest[1:]
		switch c {
		case "", ".":
			continue
		case "..":
			if globbed {
				return "", false
			}
			cur = filepath.Dir(cur)
			continue
		}
		if strings.ContainsAny(c, "*?[") {
			globbed = true
		}
		next := filepath.Join(cur, c)
		info, err := os.Lstat(next)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			cur = next
			continue
		}
		if hops++; hops > 255 {
			return "", false // a loop, or a chain no build needs
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", false
		}
		target = filepath.ToSlash(target)
		if path.IsAbs(target) {
			// The rest of the target is followed as it is, not cleaned.
			r, ok := strings.CutPrefix(target, eeBuildContainerProject)
			if !ok || (r != "" && !strings.HasPrefix(r, "/")) {
				return "", false
			}
			cur, target = projectDir, r
		}
		rest = append(strings.Split(target, "/"), rest...)
	}
	r, err := filepath.Rel(projectDir, cur)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(r), true
}

// galaxyConfig is the ansible.cfg pointing ansible-galaxy at the Galaxy
// credentials in their order, as configparser wrote it.
func (r *eeBuildRun) galaxyConfig(creds []*credentialData) string {
	var b strings.Builder
	servers := make([]string, len(creds))
	for i := range creds {
		servers[i] = fmt.Sprintf("server%d", i)
	}
	b.WriteString("[galaxy]\nserver_list = " + strings.Join(servers, ",") + "\n")
	if r.d.Settings.Bool(r.ctx, "GALAXY_IGNORE_CERTS") {
		b.WriteString("ignore_certs = True\n")
	}
	b.WriteString("\n")
	for i, c := range creds {
		fmt.Fprintf(&b, "[galaxy_server.server%d]\nurl = %s\n", i, c.get("url"))
		if t := c.get("token"); t != "" {
			b.WriteString("token = " + t + "\n")
		}
		if a := c.get("auth_url"); a != "" {
			b.WriteString("auth_url = " + a + "\n")
		}
		b.WriteString("\n")
	}
	return b.String()
}
