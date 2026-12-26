package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"

	"maps"

	"github.com/ctrliq/ascender/internal/activity"
	"github.com/ctrliq/ascender/internal/auth"
)

// An instance group's execution settings: its own podman options, exposed
// host paths and environment, instead of (or, for the environment, on top
// of) the Jobs settings. They become podman flags, host mounts and
// environment on the execution nodes, so only a superuser changes them,
// and task_env can hold the secrets ASCENDER_TASK_ENV can, so only those
// who may read the Jobs settings see them.
type igExecutionSettings struct {
	// Each is nil while the group follows the global setting. An empty
	// list is a value: no options, no paths.
	ContainerRunOptions []string
	IsolationShowPaths  []string
	TaskEnv             map[string]string
}

// igExecutionFields are the settings' keys, in the serializer's order.
var igExecutionFields = []string{"container_run_options", "isolation_show_paths", "task_env"}

// value is the setting of a key as the API shows it: nil when unset.
func (e *igExecutionSettings) value(key string) any {
	switch key {
	case "container_run_options":
		if e.ContainerRunOptions != nil {
			return e.ContainerRunOptions
		}
	case "isolation_show_paths":
		if e.IsolationShowPaths != nil {
			return e.IsolationShowPaths
		}
	case "task_env":
		if e.TaskEnv != nil {
			return e.TaskEnv
		}
	}
	return nil
}

// column is the setting of a key as its jsonb column holds it: SQL NULL
// when unset, not a JSON null.
func (e *igExecutionSettings) column(key string) []byte {
	v := e.value(key)
	if v == nil {
		return nil
	}
	b, _ := json.Marshal(v)
	return b
}

// scan reads the three columns.
func (e *igExecutionSettings) scan(options, paths, env []byte) error {
	for _, c := range []struct {
		key  string
		raw  []byte
		into any
	}{{"container_run_options", options, &e.ContainerRunOptions}, {"isolation_show_paths", paths, &e.IsolationShowPaths}, {"task_env", env, &e.TaskEnv}} {
		if len(c.raw) == 0 {
			continue
		}
		if err := json.Unmarshal(c.raw, c.into); err != nil {
			return fmt.Errorf("instance group %s: %w", c.key, err)
		}
	}
	return nil
}

// changed is the first key whose setting differs from o's, or "".
func (e *igExecutionSettings) changed(o *igExecutionSettings) string {
	switch {
	case (e.ContainerRunOptions == nil) != (o.ContainerRunOptions == nil) || !slices.Equal(e.ContainerRunOptions, o.ContainerRunOptions):
		return "container_run_options"
	case (e.IsolationShowPaths == nil) != (o.IsolationShowPaths == nil) || !slices.Equal(e.IsolationShowPaths, o.IsolationShowPaths):
		return "isolation_show_paths"
	case (e.TaskEnv == nil) != (o.TaskEnv == nil) || !maps.Equal(e.TaskEnv, o.TaskEnv):
		return "task_env"
	}
	return ""
}

// activityChanges adds the settings to a group's activity stream entry,
// which only superusers and system auditors read.
func (e *igExecutionSettings) activityChanges(changes map[string]any) {
	for _, k := range igExecutionFields {
		v := e.value(k)
		if v != nil {
			b, _ := activity.PyJSON(v)
			v = string(b)
		}
		changes[k] = v
	}
}

// seesExecutionSettings: those who may read the Jobs settings.
func seesExecutionSettings(u *auth.User) bool {
	return u != nil && (u.IsSuperuser || u.IsSystemAuditor)
}

func errExecutionSettingForbidden(key string) error {
	return Detail(http.StatusForbidden, "Only a system administrator can change "+key+".")
}

// executionSettingsSendable refuses the settings from a group admin who
// may not see them, whatever the value: an answer that told an unchanged
// value from a changed one would let them guess a stored secret.
func executionSettingsSendable(u *auth.User, body *OMap) error {
	if seesExecutionSettings(u) || body == nil {
		return nil
	}
	for _, k := range igExecutionFields {
		if body.Has(k) {
			return errExecutionSettingForbidden(k)
		}
	}
	return nil
}

// executionSettingsFromForm validates the settings onto g with the fields
// the global settings use, so that the same values pass.
func (s *Server) executionSettingsFromForm(ctx context.Context, f *Form, g *instanceGroup) {
	list := func(key, class string, into *[]string) {
		raw, ok := f.Raw(key)
		if !ok {
			return
		}
		if raw == nil {
			*into = nil
			return
		}
		v, ferr := s.validateField(ctx, &settingSpec{Class: class}, raw)
		if ferr != nil {
			addFieldError(f.Errs, key, ferr)
			return
		}
		items, _ := v.([]any)
		out := make([]string, 0, len(items))
		for _, it := range items {
			out = append(out, fmt.Sprint(it))
		}
		*into = out
	}
	list("container_run_options", "StringListField", &g.ContainerRunOptions)
	list("isolation_show_paths", "StringListIsolatedPathField", &g.IsolationShowPaths)
	raw, ok := f.Raw("task_env")
	if !ok {
		return
	}
	if raw == nil {
		g.TaskEnv = nil
		return
	}
	v, ferr := s.validateField(ctx, &settingSpec{Class: "KeyValueField"}, raw)
	if ferr != nil {
		addFieldError(f.Errs, "task_env", ferr)
		return
	}
	m, _ := v.(map[string]any)
	g.TaskEnv = make(map[string]string, len(m))
	for k, x := range m {
		g.TaskEnv[k] = fmt.Sprint(x)
	}
}

// addFieldError adds a settings field's error to a form's. A list's errors
// come by index, which a form's flat messages name instead.
func addFieldError(errs FieldErrors, key string, ferr fieldError) {
	switch t := ferr.(type) {
	case []string:
		for _, m := range t {
			errs.Add(key, m)
		}
	case map[string]any:
		for _, i := range slices.Sorted(maps.Keys(t)) {
			msgs, _ := t[i].([]string)
			for _, m := range msgs {
				errs.Add(key, fmt.Sprintf("Item %s: %s", i, m))
			}
		}
	default:
		errs.Add(key, fmt.Sprint(t))
	}
}

// executionSettingDefaults puts the global settings a group follows into
// an instance group's OPTIONS, for a form to start from. Only for a
// superuser, who alone may set them.
func (s *Server) executionSettingDefaults(ctx context.Context, u *auth.User, doc *OMap) {
	if !u.IsSuperuser {
		return
	}
	actions, _ := omapGet(doc, "actions").(*OMap)
	if actions == nil {
		return
	}
	for _, method := range []string{"POST", "PUT"} {
		fields, _ := omapGet(actions, method).(*OMap)
		if fields == nil {
			continue
		}
		for key, setting := range map[string]string{"container_run_options": "DEFAULT_CONTAINER_RUN_OPTIONS", "isolation_show_paths": "ASCENDER_ISOLATION_SHOW_PATHS"} {
			field, _ := omapGet(fields, key).(*OMap)
			if field == nil {
				continue
			}
			value := s.Settings.List(ctx, setting)
			if value == nil {
				value = []any{}
			}
			field.Set("default", value)
		}
	}
}
