package tasks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A build reads only its project: a link out of it, or a definition that
// names a file outside it, stops the build before anything reads them.
func TestCheckBuildSources(t *testing.T) {
	for _, c := range []struct {
		name  string
		def   string
		links map[string]string
		want  string // a part of the message, "" for none
	}{
		{"plain definition", "version: 3\ndependencies:\n  python: requirements.txt\n", nil, ""},
		{"inline dependencies", "version: 3\ndependencies:\n  python:\n    - jmespath\n", nil, ""},
		{"link within the project", "version: 3\n", map[string]string{"req.txt": "ee/requirements.txt", "abs.txt": "/runner/project/ee/requirements.txt"}, ""},
		{"definition linked out", "", map[string]string{"ee/execution-environment.yml": "../../env/extravars"}, "link ee/execution-environment.yml"},
		{"requirements linked out", "version: 3\n", map[string]string{"ee/requirements.txt": "/runner/env/extravars"}, "link ee/requirements.txt"},
		{"requirements outside", "version: 3\ndependencies:\n  python: ../../env/extravars\n", nil, "python requirements file ../../env/extravars"},
		{"absolute requirements", "version: 3\ndependencies:\n  galaxy: /runner/env/extravars\n", nil, "galaxy requirements file /runner/env/extravars"},
		{"build file outside", "version: 3\nadditional_build_files:\n  - src: ../../env/*\n    dest: configs\n", nil, "build file ../../env/*"},
		{"unparsable definition", "version: [3\n", nil, "is not valid YAML"},
		// PyYAML keeps a repeated key's last value; the check reads it so.
		{"repeated key", "version: 3\nversion: 3\ndependencies:\n  python: ../../env/extravars\n", nil, "python requirements file ../../env/extravars"},
		// A link's target that reads as inside but goes out through
		// another link.
		{"link out through a link", "version: 3\n", map[string]string{"ee/up": "..", "ee/requirements.txt": "up/../env/extravars"}, "link ee/requirements.txt"},
		{"name out through a link", "version: 3\ndependencies:\n  python: up/../env/extravars\n", map[string]string{"ee/up": ".."}, "python requirements file up/../env/extravars"},
		{"absolute link through a link", "version: 3\n", map[string]string{"ee/up": "/runner/project", "ee/requirements.txt": "/runner/project/ee/up/../env/extravars"}, "link ee/requirements.txt"},
		{"glob out", "version: 3\nadditional_build_files:\n  - src: u*/../env/*\n    dest: configs\n", map[string]string{"ee/up": ".."}, "build file u*/../env/*"},
		{"link loop", "version: 3\n", map[string]string{"ee/a": "b", "ee/b": "a"}, "link ee/a"},
		// The names the build writes beside the definition are its own.
		{"galaxy config taken", "version: 3\n", map[string]string{"ee/.ascender_galaxy.cfg": "execution-environment.yml"}, "ee/.ascender_galaxy.cfg, a name"},
		{"definition copy taken", "version: 3\n", map[string]string{"ee/.ascender-execution-environment.yml": "execution-environment.yml"}, "ee/.ascender-execution-environment.yml, a name"},
		{"chain within the project", "version: 3\ndependencies:\n  python: up/ee/requirements.txt\n", map[string]string{"ee/up": "..", "ee/requirements.txt": "up/ee/real.txt"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			pdd := t.TempDir()
			project := filepath.Join(pdd, "project")
			for _, d := range []string{filepath.Join(project, "ee"), filepath.Join(pdd, "env")} {
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(pdd, "env", "extravars"), []byte("password: zz-secret\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if c.def != "" {
				if err := os.WriteFile(filepath.Join(project, "ee", "execution-environment.yml"), []byte(c.def), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for name, target := range c.links {
				if err := os.Symlink(target, filepath.Join(project, filepath.FromSlash(name))); err != nil {
					t.Fatal(err)
				}
			}
			got := checkBuildSources(project, "ee/execution-environment.yml")
			if c.want == "" && got != "" || c.want != "" && !strings.Contains(got, c.want) {
				t.Errorf("checkBuildSources = %q, want %q", got, c.want)
			}
		})
	}
}

// An absolute link to /runner/project leads somewhere only in the execution
// environment; the controller follows it within the project instead, so a
// definition reached through one is read, and the names the build keeps are
// looked for where the link leads.
func TestCheckBuildSourcesAbsoluteDefinitionLink(t *testing.T) {
	for _, c := range []struct {
		name, link, target, file, taken, want string
	}{
		{"definition", "ee.yml", "/runner/project/defs/ee.yml", "ee.yml", "", ""},
		{"directory", "ee", "/runner/project/defs", "ee/ee.yml", "", ""},
		{"directory, name taken", "ee", "/runner/project/defs", "ee/ee.yml", ".ascender_galaxy.cfg", "defs/.ascender_galaxy.cfg, a name"},
		{"directory, names outside", "ee", "/runner/project/defs", "ee/ee.yml", "", "python requirements file ../../x"},
	} {
		t.Run(c.name, func(t *testing.T) {
			project := t.TempDir()
			if err := os.MkdirAll(filepath.Join(project, "defs"), 0o700); err != nil {
				t.Fatal(err)
			}
			def := "version: 3\ndependencies:\n  python: requirements.txt\n"
			if strings.Contains(c.want, "../../x") {
				def = "version: 3\ndependencies:\n  python: ../../x\n"
			}
			if err := os.WriteFile(filepath.Join(project, "defs", "ee.yml"), []byte(def), 0o600); err != nil {
				t.Fatal(err)
			}
			if c.taken != "" {
				if err := os.WriteFile(filepath.Join(project, "defs", c.taken), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(c.target, filepath.Join(project, c.link)); err != nil {
				t.Fatal(err)
			}
			got := checkBuildSources(project, c.file)
			if c.want == "" && got != "" || c.want != "" && !strings.Contains(got, c.want) {
				t.Errorf("checkBuildSources = %q, want %q", got, c.want)
			}
		})
	}
}
