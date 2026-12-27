package web

import "testing"

// isHostEvent follows the old UI's isHostEvent.
func TestIsHostEvent(t *testing.T) {
	res := map[string]any{"res": map[string]any{"changed": true}}
	named := map[string]any{"host": "localhost"}
	for _, c := range []struct {
		name string
		e    map[string]any
		want bool
	}{
		{"inventory host", map[string]any{"type": "job_event", "host": float64(3), "event_data": map[string]any{}}, true},
		{"result without an inventory host", map[string]any{"type": "job_event", "host": nil, "event_data": res}, true},
		{"job event naming a host only", map[string]any{"type": "job_event", "host": nil, "event": "runner_on_start", "event_data": named}, false},
		{"project update naming a host", map[string]any{"type": "project_update_event", "event": "runner_on_start", "event_data": named}, true},
		{"build naming a host", map[string]any{"type": "execution_environment_builder_build_event", "event": "runner_on_ok", "event_data": named}, true},
		{"build task with a result", map[string]any{"type": "execution_environment_builder_build_event", "event": "runner_on_ok", "event_data": res}, true},
		{"skipped build task", map[string]any{"type": "execution_environment_builder_build_event", "event": "runner_on_skipped", "event_data": named}, false},
		{"play start", map[string]any{"type": "execution_environment_builder_build_event", "event": "playbook_on_play_start", "event_data": map[string]any{}}, false},
		{"empty result", map[string]any{"type": "job_event", "event_data": map[string]any{"res": ""}}, false},
	} {
		if got := isHostEvent(c.e); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
