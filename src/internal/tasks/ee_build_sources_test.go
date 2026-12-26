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
		{"unparsable definition", "version: [3\n", nil, ""},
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
