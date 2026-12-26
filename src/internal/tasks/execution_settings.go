package tasks

import (
	"context"
	"encoding/json"
	"fmt"
)

// executionSettings are what an instance group sets for the containers of
// its jobs (docs/instance_group_execution_settings.md): the columns
// container_run_options and isolation_show_paths, which replace the Jobs
// settings, and task_env, which is laid over ASCENDER_TASK_ENV. A nil one
// follows the global setting; an empty list is a value.
type executionSettings struct {
	runOptions []string
	showPaths  []string
	taskEnv    map[string]string
	// extraRunOptions follow the run options for one run, wherever it
	// runs (an execution environment build's privileges); not a group's.
	extraRunOptions []string
}

// executionSettingsFor reads the settings of group igID; no group follows
// the global ones. A run stops on an error rather than go on without the
// settings its nodes need.
func (d *Dispatcher) executionSettingsFor(ctx context.Context, igID *int64) (es executionSettings, err error) {
	if igID == nil {
		return es, nil
	}
	var options, paths, env []byte
	if err := d.DB.Pool.QueryRow(ctx, `SELECT container_run_options, isolation_show_paths, task_env FROM main_instancegroup WHERE id = $1`, *igID).Scan(&options, &paths, &env); err != nil {
		return es, fmt.Errorf("execution settings of instance group %d: %w", *igID, err)
	}
	for _, c := range []struct {
		raw  []byte
		into any
	}{{options, &es.runOptions}, {paths, &es.showPaths}, {env, &es.taskEnv}} {
		if len(c.raw) == 0 {
			continue
		}
		if err := json.Unmarshal(c.raw, c.into); err != nil {
			return executionSettings{}, fmt.Errorf("execution settings of instance group %d: %w", *igID, err)
		}
	}
	return es, nil
}

// containerRunOptions are the group's podman options, or
// DEFAULT_CONTAINER_RUN_OPTIONS, then the run's own extra options.
func (d *Dispatcher) containerRunOptions(ctx context.Context, es executionSettings) []string {
	opts := es.runOptions
	if opts == nil {
		opts = d.settingStrings(ctx, "DEFAULT_CONTAINER_RUN_OPTIONS")
	}
	if len(es.extraRunOptions) == 0 {
		return opts
	}
	return append(append([]string{}, opts...), es.extraRunOptions...)
}

// isolationShowPaths are the host paths the group's jobs see, or
// ASCENDER_ISOLATION_SHOW_PATHS.
func (d *Dispatcher) isolationShowPaths(ctx context.Context, es executionSettings) []string {
	if es.showPaths != nil {
		return es.showPaths
	}
	return d.settingStrings(ctx, "ASCENDER_ISOLATION_SHOW_PATHS")
}

// taskEnv is ASCENDER_TASK_ENV with the group's variables on top.
func (d *Dispatcher) taskEnv(ctx context.Context, es executionSettings) map[string]any {
	out := map[string]any{}
	if v, ok := d.Settings.Get(ctx, "ASCENDER_TASK_ENV"); ok {
		if m, ok := v.(map[string]any); ok {
			for k, x := range m {
				out[k] = x
			}
		}
	}
	for k, x := range es.taskEnv {
		out[k] = x
	}
	return out
}

func (d *Dispatcher) settingStrings(ctx context.Context, key string) []string {
	list := d.Settings.List(ctx, key)
	out := make([]string, 0, len(list))
	for _, v := range list {
		out = append(out, fmt.Sprint(v))
	}
	return out
}
