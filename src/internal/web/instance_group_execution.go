package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"sort"
	"strings"

	"github.com/ctrliq/ascender/internal/api"
)

// ExecutionSettingsFields and ExecutionSettingsDetails: the podman
// options, exposed paths and environment an instance group sets for its
// own jobs. Only a superuser changes them, so only a superuser's form has
// them, and a group they are left out of keeps what it has.

// execSettingKeys are the settings in the order they are shown; empty is
// what the editor of one with no global value starts from.
var execSettingKeys = []struct{ key, empty string }{
	{"container_run_options", "[]"}, {"isolation_show_paths", "[]"}, {"task_env", "{}"},
}

// execSettingsForm reads the settings a superuser's form posted into the
// payload and the form's values. One that is not overridden goes as null,
// to follow the global setting. It returns the errors of editors whose
// text is not the JSON the field takes.
func execSettingsForm(r *http.Request, p *page, container bool, payload, values map[string]any) map[string][]string {
	errs := map[string][]string{}
	for _, s := range execSettingKeys {
		on := r.PostForm.Get("override_"+s.key) != ""
		text := strings.ReplaceAll(r.PostForm.Get(s.key), "\r\n", "\n")
		values["override_"+s.key], values[s.key] = on, text
		payload[s.key] = nil
		if !on || (container && s.key == "container_run_options") {
			continue
		}
		raw := json.RawMessage(strings.TrimSpace(text))
		if s.key == "task_env" {
			var env map[string]any
			if json.Unmarshal(raw, &env) != nil || env == nil {
				errs[s.key] = []string{p.Loc.T("Enter a JSON object of variable names and values.")}
				continue
			}
		} else {
			var list []string
			if json.Unmarshal(raw, &list) != nil || list == nil {
				errs[s.key] = []string{p.Loc.T("Enter a JSON list of strings.")}
				continue
			}
		}
		payload[s.key] = raw
	}
	return errs
}

// execSettingsValues are the form's values for group g (nil for a new
// one). An editor that is off holds the global value, where overriding
// starts from.
func (u *UI) execSettingsValues(r *http.Request, g, values map[string]any) {
	defaults := u.igPostDefaults(r)
	for _, s := range execSettingKeys {
		v := g[s.key]
		values["override_"+s.key] = v != nil
		if v == nil {
			v = defaults[s.key]
		}
		text := s.empty
		if v != nil {
			text = indentJSON(v)
		}
		values[s.key] = text
	}
}

// indentJSON is JSON.stringify(v, null, 2).
func indentJSON(v any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if enc.Encode(v) != nil {
		return ""
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// igPostDefaults are the defaults of the fields of the instance groups'
// OPTIONS, in their document order where they are objects.
func (u *UI) igPostDefaults(r *http.Request) map[string]any {
	out := map[string]any{}
	res, err := u.apiCall(r, "OPTIONS", "/api/v2/instance_groups/", nil)
	if err != nil || res.Status != 200 {
		return out
	}
	doc, err := api.DecodeOrdered(string(res.Raw))
	if err != nil {
		return out
	}
	var cur any = doc
	for _, k := range []string{"actions", "POST"} {
		m, ok := cur.(*api.OMap)
		if !ok {
			return out
		}
		cur, _ = m.Get(k)
	}
	fields, ok := cur.(*api.OMap)
	if !ok {
		return out
	}
	for _, k := range fields.Keys() {
		f, _ := fields.Get(k)
		if m, ok := f.(*api.OMap); ok {
			if d, ok := m.Get("default"); ok {
				out[k] = d
			}
		}
	}
	return out
}

// execSettingsDetails are the settings the group sets itself, for its
// details page. One left to the global setting is not shown; nor is any to
// a user the API hides them from.
func execSettingsDetails(p *page, g map[string]any) []map[string]any {
	var out []map[string]any
	add := func(cy, label, help string, lines []string) {
		if len(lines) == 0 {
			lines = []string{p.Loc.T("None")}
		}
		out = append(out, map[string]any{"cy": cy, "label": label, "help": help, "text": strings.Join(lines, "\n")})
	}
	strs := func(l []any) []string {
		var s []string
		for _, v := range l {
			s = append(s, str(v))
		}
		return s
	}
	if l, ok := g["container_run_options"].([]any); ok {
		var lines []string
		if len(l) > 0 {
			lines = []string{strings.Join(strs(l), " ")}
		}
		add("instance-group-container-run-options", p.Loc.T("Container run options"),
			p.Loc.T("Options passed to podman run for the jobs of this group, instead of the global Container Run Options."), lines)
	}
	if l, ok := g["isolation_show_paths"].([]any); ok {
		add("instance-group-isolation-show-paths", p.Loc.T("Paths to expose to isolated jobs"),
			p.Loc.T("Paths exposed to the jobs of this group, instead of the global ones."), strs(l))
	}
	if m, ok := g["task_env"].(map[string]any); ok && len(m) > 0 {
		var lines []string
		for k, v := range m {
			lines = append(lines, k+"="+str(v))
		}
		sort.Strings(lines)
		add("instance-group-task-env", p.Loc.T("Environment variables"),
			p.Loc.T("Environment variables set for the jobs of this group, on top of the global Extra Environment Variables."), lines)
	}
	return out
}
