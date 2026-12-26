package tasks

import (
	"context"
	"testing"
	"time"

	"github.com/ctrliq/ascender/internal/models"
)

// A build whose output another task takes over is resumed as a job is: the
// events saved before are not saved again, the rest are, and the build is
// finished with the status its work unit reports.
func TestEEBuildResume(t *testing.T) {
	b := newBlockRig(t)
	ctx := context.Background()
	d := b.d[0]
	ctype := b.ct.ID("main.executionenvironmentbuilderbuild")
	if !d.jobCanDetach(ctype) {
		t.Fatal("a build cannot detach, so it is never resumed")
	}
	id := b.task("main.executionenvironmentbuilderbuild", "running", "manual", 0, 0, map[string]any{"execution_environment_builder_id": b.builder()})
	// The task that takes the build over owns it.
	var created time.Time
	if err := b.db.Pool.QueryRow(ctx, `UPDATE main_unifiedjob SET celery_task_id = 'zz-task' WHERE id = $1 RETURNING created`, id).Scan(&created); err != nil {
		t.Fatal(err)
	}
	if err := models.EnsureEventPartition(ctx, b.db.Pool, "main_executionenvironmentbuilderbuildevent", created); err != nil {
		t.Fatal(err)
	}
	ev := func(counter int, event string) runnerEvent {
		return runnerEvent{"event": event, "counter": counter, "uuid": "zz-" + event, "start_line": counter - 1, "end_line": counter,
			"stdout": event, "event_data": map[string]any{}, "created": time.Now().UTC().Format(time.RFC3339Nano)}
	}
	// What the first task saved before it stopped.
	first := newJobEventSink(ctx, d, &models.Job{UnifiedJob: models.UnifiedJob{ID: id, Created: created}}, nil, "", nil)
	first.projectUpdate, first.eeBuild = true, true
	first.handle(ev(1, "playbook_on_start"))
	if err := first.close(); err != nil {
		t.Fatal(err)
	}

	rs, err := d.prepareResume(ctx, &monitoredJob{id: id, ctype: ctype, created: created}, "zz-task")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range []runnerEvent{ev(1, "playbook_on_start"), ev(2, "playbook_on_play_start"), ev(3, "playbook_on_stats")} {
		rs.handle(e)
	}
	rs.finish("successful", true)

	var events, distinct, emitted int
	var status string
	var finished *time.Time
	if err := b.db.Pool.QueryRow(ctx, `SELECT count(*), count(DISTINCT counter) FROM main_executionenvironmentbuilderbuildevent
		WHERE execution_environment_builder_build_id = $1 AND job_created = $2`, id, created).Scan(&events, &distinct); err != nil {
		t.Fatal(err)
	}
	if err := b.db.Pool.QueryRow(ctx, `SELECT status, finished, emitted_events FROM main_unifiedjob WHERE id = $1`, id).Scan(&status, &finished, &emitted); err != nil {
		t.Fatal(err)
	}
	if events != 3 || distinct != 3 || emitted != 3 {
		t.Errorf("%d events (%d counters), %d emitted; want 3 of each", events, distinct, emitted)
	}
	if status != "successful" || finished == nil {
		t.Errorf("status %q, finished %v; want successful and a finish time", status, finished)
	}
}
