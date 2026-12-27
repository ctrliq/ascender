package tasks

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ctrliq/ascender/internal/models"
)

// A build of a project that updates on launch depends on a fresh check
// update of it, as a job does: a recent one is reused, and is the build's
// source project update. The build is marked as having processed its
// dependencies either way.
func TestEEBuildDependencies(t *testing.T) {
	b := newBlockRig(t)
	ctx := context.Background()
	d := b.d[0]
	for _, c := range []struct {
		name           string
		updateOnLaunch bool
		wantLink       bool
	}{
		{"updates on launch", true, true},
		{"does not update on launch", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			project := b.project()
			if _, err := b.db.Pool.Exec(ctx, `UPDATE main_project SET scm_update_on_launch = $2, scm_update_cache_timeout = 3600 WHERE unifiedjobtemplate_ptr_id = $1`, project, c.updateOnLaunch); err != nil {
				t.Fatal(err)
			}
			update := b.task("main.projectupdate", "successful", "manual", 0, project, map[string]any{"project_id": project})
			if _, err := b.db.Pool.Exec(ctx, `UPDATE main_unifiedjob SET finished = now() WHERE id = $1`, update); err != nil {
				t.Fatal(err)
			}
			// Made as a launch makes it, with its dependencies to process.
			builder, err := models.GetExecutionEnvironmentBuilder(ctx, b.db.Pool, b.builder())
			if err != nil {
				t.Fatal(err)
			}
			var id int64
			if err := b.db.Tx(ctx, func(tx pgx.Tx) error {
				id, err = models.CreateExecutionEnvironmentBuild(ctx, tx, b.ct, builder, nil, "manual")
				return err
			}); err != nil {
				t.Fatal(err)
			}
			uj, err := models.ScanUnifiedJob(b.db.Pool.QueryRow(ctx, `SELECT `+models.UnifiedJobColumns+` FROM main_unifiedjob uj WHERE uj.id = $1`, id))
			if err != nil {
				t.Fatal(err)
			}
			proj, err := models.GetProject(ctx, b.db.Pool, project)
			if err != nil {
				t.Fatal(err)
			}
			r := &eeBuildRun{baseRun: baseRun{d: d, ctx: ctx, id: id, logKey: "execution_environment_builder_build", started: time.Now()}, uj: uj, project: proj}
			if st, err := r.runDependencies(ctx); st != "" || err != nil {
				t.Fatalf("runDependencies = %q, %v", st, err)
			}
			var linked, processed, source bool
			if err := b.db.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM main_unifiedjob_dependent_jobs WHERE from_unifiedjob_id = $1 AND to_unifiedjob_id = $2),
				(SELECT dependencies_processed FROM main_unifiedjob WHERE id = $1),
				(SELECT source_project_update_id IS NOT DISTINCT FROM $2 FROM main_executionenvironmentbuilderbuild WHERE unifiedjob_ptr_id = $1)`, id, update).Scan(&linked, &processed, &source); err != nil {
				t.Fatal(err)
			}
			if linked != c.wantLink || !processed || source != c.wantLink {
				t.Errorf("depends on the recent update: %v (want %v); dependencies processed: %v; its source project update: %v", linked, c.wantLink, processed, source)
			}
		})
	}
}
