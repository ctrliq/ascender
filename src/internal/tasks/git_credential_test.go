package tasks

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func scmCredential(inputs map[string]any) *credentialData {
	return &credentialData{ID: 1, Kind: "scm", Namespace: "scm", inputs: inputs}
}

func bobCredential(password string) *credentialData {
	return scmCredential(map[string]any{"username": "bob", "password": password})
}

func TestGitCredentialForRequirements(t *testing.T) {
	for _, c := range []struct{ url, origin, username, password string }{
		{"https://git.example.com/org/repo.git", "https://git.example.com", "bob", "secret"},
		{"http://git.example.com:8080/org/repo.git", "http://git.example.com:8080", "bob", "secret"},
		{"https://[fd00::11]:8443/repo.git", "https://[fd00::11]:8443", "bob", "secret"},
		{"https://al%40ice:p%40ss@git.example.com/repo.git", "https://git.example.com", "al@ice", "p@ss"},
		{"https://100%:x%zz@git.example.com/repo.git", "https://git.example.com", "100%", "x%zz"},
		{"https://bob:p%40s%s@git.example.com/repo.git", "https://git.example.com", "bob", "p@s%s"},
	} {
		env := map[string]string{}
		addGitCredentialEnv(env, c.url, bobCredential("secret"))
		helper := env["GIT_CONFIG_VALUE_0"]
		if env["GIT_CONFIG_COUNT"] != "1" || env["GIT_CONFIG_KEY_0"] != "credential."+c.origin+".helper" {
			t.Errorf("%s: env = %v", c.url, env)
		}
		if !strings.Contains(helper, c.username) || strings.Contains(helper, c.password) || env["ASCENDER_SCM_PASSWORD"] != c.password {
			t.Errorf("%s: helper = %s, password = %q", c.url, helper, env["ASCENDER_SCM_PASSWORD"])
		}
		if _, err := envFile(env); err != nil {
			t.Errorf("%s: %v", c.url, err)
		}
		// Some services take a token as the username, so neither may be
		// shown on the job.
		safe := buildSafeEnv(env)
		if safe["ASCENDER_SCM_PASSWORD"] != hiddenPassword || safe["GIT_CONFIG_VALUE_0"] != hiddenPassword {
			t.Errorf("%s: safe env = %v", c.url, safe)
		}
	}
}

func TestNoGitCredentialForRequirements(t *testing.T) {
	bob := bobCredential("secret")
	for _, c := range []struct {
		name, url string
		cred      *credentialData
	}{
		{"no credential", "https://git.example.com/repo.git", nil},
		{"no username", "https://git.example.com/repo.git", scmCredential(map[string]any{"password": "secret"})},
		{"scp-style", "git@git.example.com:org/repo.git", bob},
		{"ssh", "ssh://git@git.example.com/repo.git", bob},
		{"no host", "https:///repo.git", bob},
		{"empty", "", bob},
		// envFile would refuse the whole update.
		{"line break in the password", "https://git.example.com/repo.git", bobCredential("secret\n")},
		{"line break in the URL's password", "https://bob:a%0Ab@git.example.com/repo.git", bob},
		{"NUL in the username", "https://git.example.com/repo.git", scmCredential(map[string]any{"username": "b\x00b"})},
	} {
		env := map[string]string{"FOO": "BAR"}
		addGitCredentialEnv(env, c.url, c.cred)
		if !maps.Equal(env, map[string]string{"FOO": "BAR"}) {
			t.Errorf("%s: env = %v", c.name, env)
		}
	}
}

func TestGitCredentialKeepsConfiguredGitConfig(t *testing.T) {
	env := map[string]string{"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "http.sslVerify", "GIT_CONFIG_VALUE_0": "false"}
	addGitCredentialEnv(env, "https://git.example.com/r.git", bobCredential("secret"))
	if env["GIT_CONFIG_COUNT"] != "2" || env["GIT_CONFIG_KEY_0"] != "http.sslVerify" || env["GIT_CONFIG_VALUE_0"] != "false" ||
		env["GIT_CONFIG_KEY_1"] != "credential.https://git.example.com.helper" {
		t.Errorf("env = %v", env)
	}
	for _, count := range []string{"", "x", "-1", "+1"} {
		env := map[string]string{"GIT_CONFIG_COUNT": count}
		addGitCredentialEnv(env, "https://git.example.com/r.git", bobCredential("secret"))
		if env["GIT_CONFIG_COUNT"] != "1" || env["GIT_CONFIG_KEY_0"] == "" {
			t.Errorf("count %q: env = %v", count, env)
		}
	}
}

// credentialFill asks git for a URL's credential with only env's git
// configuration.
func credentialFill(t *testing.T, env map[string]string, url string) ([]string, error) {
	t.Helper()
	cmd := exec.Command("git", "credential", "fill")
	cmd.Dir = t.TempDir()
	cmd.Stdin = strings.NewReader("url=" + url + "\n\n")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + cmd.Dir, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0"}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.Output()
	return strings.Split(string(out), "\n"), err
}

func TestGitAcceptsTheCredentialHelper(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git here")
	}
	password := `p@s'"$HOME %s\n` + "`x` w"
	env := map[string]string{}
	addGitCredentialEnv(env, "https://git.example.com/r.git", bobCredential(password))

	lines, err := credentialFill(t, env, "https://git.example.com/other/role.git")
	if err != nil || !slices.Contains(lines, "username=bob") || !slices.Contains(lines, "password="+password) {
		t.Errorf("same server: %q, %v", lines, err)
	}
	lines, err = credentialFill(t, env, "https://deploy@git.example.com/other/role.git")
	if err != nil || !slices.Contains(lines, "username=deploy") || !slices.Contains(lines, "password="+password) {
		t.Errorf("username in the URL: %q, %v", lines, err)
	}
	for _, other := range []string{
		"https://git.example.org/r.git",
		"http://git.example.com/r.git",
		"https://git.example.com:8443/r.git",
		"https://git.example.com.evil.test/r.git",
	} {
		lines, err := credentialFill(t, env, other)
		if err == nil || strings.Contains(strings.Join(lines, "\n"), "password=") {
			t.Errorf("%s: %q, %v", other, lines, err)
		}
	}

	// A username is quoted for the shell git runs the helper with.
	username := `o'b "$HOME" $(id); x`
	env = map[string]string{}
	addGitCredentialEnv(env, "https://git.example.com/r.git", scmCredential(map[string]any{"username": username, "password": "secret"}))
	lines, err = credentialFill(t, env, "https://git.example.com/r.git")
	if err != nil || !slices.Contains(lines, "username="+username) {
		t.Errorf("quoted username: %q, %v", lines, err)
	}
}

func TestGitCredentialHelperOfTheUserComesFirst(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git here")
	}
	store := filepath.Join(t.TempDir(), "store")
	if err := os.WriteFile(store, []byte("https://deploy:token@git.example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ helper, username string }{
		{"store --file=" + shellQuote(store), "deploy"},
		// Gives no username, so the project's is used with it.
		{"!f() { echo password=token; }; f", "bob"},
	} {
		env := map[string]string{"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "credential.helper", "GIT_CONFIG_VALUE_0": c.helper}
		addGitCredentialEnv(env, "https://git.example.com/r.git", bobCredential("secret"))
		lines, err := credentialFill(t, env, "https://git.example.com/role.git")
		if err != nil || !slices.Contains(lines, "username="+c.username) || !slices.Contains(lines, "password=token") {
			t.Errorf("%s: %q, %v", c.helper, lines, err)
		}
	}
}

// A username or password of only spaces is a value like any other: the shell
// must not trim it away and have the helper answer over it.
func TestGitCredentialHelperKeepsBlankValues(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git here")
	}
	env := map[string]string{}
	addGitCredentialEnv(env, "https://git.example.com/r.git", bobCredential("secret"))
	lines, err := credentialFill(t, env, "https://%20@git.example.com/role.git")
	if err != nil || !slices.Contains(lines, "username= ") || !slices.Contains(lines, "password=secret") {
		t.Errorf("username in the URL: %q, %v", lines, err)
	}

	env = map[string]string{"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "credential.helper", "GIT_CONFIG_VALUE_0": `!f() { echo "password= "; }; f`}
	addGitCredentialEnv(env, "https://git.example.com/r.git", bobCredential("secret"))
	lines, err = credentialFill(t, env, "https://git.example.com/role.git")
	if err != nil || !slices.Contains(lines, "username=bob") || !slices.Contains(lines, "password= ") {
		t.Errorf("password of an earlier helper: %q, %v", lines, err)
	}
}
