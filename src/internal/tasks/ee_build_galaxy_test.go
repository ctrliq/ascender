package tasks

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/ctrliq/ascender/internal/pyyaml"
)

// The Galaxy config goes into the definition ansible-builder reads: a
// repeated key's last value, through aliases and merge keys, leaving what
// else an alias names as it was.
func TestGalaxyDefinition(t *testing.T) {
	env := "ENV ANSIBLE_CONFIG=/build/ascender/" + eeBuildGalaxyConfigName
	cfg := map[string]any{"src": eeBuildGalaxyConfigName, "dest": "ascender"}
	mine := map[string]any{"src": "a", "dest": "b"}
	for _, c := range []struct {
		name  string
		def   string
		want  map[string]any // top-level values the copy must have
		build bool           // false: built as it is
	}{
		{"plain", "version: 3\nadditional_build_steps:\n  prepend_galaxy: RUN true\n", map[string]any{
			"additional_build_steps": map[string]any{"prepend_galaxy": []any{"RUN true", env}},
			"additional_build_files": []any{cfg}}, true},
		{"no steps or files", "version: 3\n", map[string]any{
			"additional_build_steps": map[string]any{"prepend_galaxy": []any{env}},
			"additional_build_files": []any{cfg}}, true},
		{"repeated keys", "version: 3\nadditional_build_files: []\nadditional_build_steps: {}\nadditional_build_files:\n  - src: a\n    dest: b\nadditional_build_steps:\n  prepend_galaxy: RUN true\n", map[string]any{
			"additional_build_steps": map[string]any{"prepend_galaxy": []any{"RUN true", env}},
			"additional_build_files": []any{mine, cfg}}, true},
		{"aliased build files", "x: &files\n  - src: a\n    dest: b\nversion: 3\nadditional_build_files: *files\n", map[string]any{
			"x":                      []any{mine},
			"additional_build_files": []any{mine, cfg}}, true},
		{"aliased prepend_galaxy", "version: 3\nadditional_build_steps:\n  prepend_base: &steps\n    - RUN true\n  prepend_galaxy: *steps\n", map[string]any{
			"additional_build_steps": map[string]any{"prepend_base": []any{"RUN true"}, "prepend_galaxy": []any{"RUN true", env}}}, true},
		{"aliased steps", "x: &steps\n  prepend_galaxy: RUN true\nversion: 3\nadditional_build_steps: *steps\n", map[string]any{
			"x":                      map[string]any{"prepend_galaxy": "RUN true"},
			"additional_build_steps": map[string]any{"prepend_galaxy": []any{"RUN true", env}}}, true},
		{"merge key", "x: &base\n  additional_build_steps:\n    prepend_galaxy: RUN true\nversion: 3\n<<: *base\n", map[string]any{
			"additional_build_steps": map[string]any{"prepend_galaxy": []any{"RUN true", env}}}, true},
		{"unparsable", "version: [3\n", nil, false},
		{"not a mapping", "- version: 3\n", nil, false},
		{"prepend_galaxy a mapping", "version: 3\nadditional_build_steps:\n  prepend_galaxy:\n    a: b\n", nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, ok, err := galaxyDefinition([]byte(c.def))
			if err != nil || ok != c.build {
				t.Fatalf("galaxyDefinition = ok %v, %v (want ok %v)", ok, err, c.build)
			}
			if !ok {
				return
			}
			loaded, err := pyyaml.Load(string(out))
			if err != nil {
				t.Fatalf("the copy does not load: %v\n%s", err, out)
			}
			got, _ := pyyaml.Plain(loaded).(map[string]any)
			if v, ok := got["version"].(json.Number); !ok || v != "3" {
				t.Errorf("version = %#v\n%s", got["version"], out)
			}
			for k, want := range c.want {
				if !reflect.DeepEqual(got[k], want) {
					t.Errorf("%s = %#v, want %#v\n%s", k, got[k], want, out)
				}
			}
		})
	}
}
