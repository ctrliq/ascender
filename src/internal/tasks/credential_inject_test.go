package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ctrliq/ascender/internal/api"
	"github.com/ctrliq/ascender/internal/models"
)

// injectRig runs injectCredential for a credential of a custom type with
// the given fields, injectors (JSON, in their stored order) and inputs.
type injectRig struct {
	t    *testing.T
	pdd  string
	logs []string
}

func newInjectRig(t *testing.T) *injectRig {
	pdd := t.TempDir()
	if err := os.MkdirAll(filepath.Join(pdd, "env"), 0o700); err != nil {
		t.Fatal(err)
	}
	return &injectRig{t: t, pdd: pdd}
}

func (g *injectRig) cred(fields []models.CredentialField, injectors string, inputs map[string]any) *credentialData {
	g.t.Helper()
	c := &credentialData{ID: 1, typeIn: models.CredentialTypeInputs{Fields: fields}, inputs: map[string]any{}, stored: map[string]bool{}, dynamic: map[string]bool{}, injectorsRaw: json.RawMessage(injectors)}
	if err := json.Unmarshal([]byte(injectors), &c.injectors); err != nil {
		g.t.Fatal(err)
	}
	for k, v := range inputs {
		c.inputs[k] = v
		c.stored[k] = true
	}
	return c
}

func (g *injectRig) inject(c *credentialData, env map[string]string) (map[string]string, map[string]string, []string, error) {
	if env == nil {
		env = map[string]string{}
	}
	safe := map[string]string{}
	var args []string
	ci := &credInjector{pdd: g.pdd, logf: func(msg string, _ ...any) { g.logs = append(g.logs, msg) }}
	err := ci.injectCredential(c, env, safe, &args)
	return env, safe, args, err
}

// readContainerFile reads the file a /runner path names.
func (g *injectRig) readContainerFile(p string) string {
	g.t.Helper()
	rel, ok := strings.CutPrefix(p, "/runner/")
	if !ok {
		g.t.Fatalf("not a container path: %q", p)
	}
	b, err := os.ReadFile(filepath.Join(g.pdd, rel))
	if err != nil {
		g.t.Fatal(err)
	}
	return string(b)
}

// C1: the injectors are Jinja, filters and statements included, rendered
// against the inputs and, for the stored environment, the masked inputs.
func TestInjectorsRenderJinja(t *testing.T) {
	g := newInjectRig(t)
	fields := []models.CredentialField{{ID: "user", Type: "string"}, {ID: "pass", Type: "string", Secret: true}, {ID: "debug", Type: "boolean"}, {ID: "region", Type: "string"}}
	injectors := `{"file": {"template": "[auth]\nuser={{ user | upper }}\n{% if debug %}debug=1\n{% endif %}"},
		"env": {"MY_USER": "{{ user | default('nobody') }}-{{ region | default('none', true) }}", "MY_PASS": "{{ pass }}", "MY_CFG": "{{ tower.filename }}", "MY_CFG2": "{{ ascender.filename }}",
			"MY_DEBUG": "{{ debug }}", "MY_JOIN": "{{ [user, 'x'] | join(',') }}"},
		"extra_vars": {"{{ user }}_var": "{{ pass | length }}", "nested": {"list": ["{{ user }}", "{% if debug %}on{% else %}off{% endif %}"]}}}`
	c := g.cred(fields, injectors, map[string]any{"user": "alice", "pass": "s3cret", "debug": true, "region": ""})
	env, safe, args, err := g.inject(c, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"MY_USER": "alice-none", "MY_PASS": "s3cret", "MY_DEBUG": "True", "MY_JOIN": "alice,x"}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("env %s = %q, want %q", k, env[k], v)
		}
	}
	if safe["MY_PASS"] != hiddenPassword || safe["MY_USER"] != "alice-none" {
		t.Errorf("safe env: %v", safe)
	}
	if env["MY_CFG"] == "" || env["MY_CFG"] != env["MY_CFG2"] || safe["MY_CFG"] != env["MY_CFG"] {
		t.Fatalf("filename: %q %q %q", env["MY_CFG"], env["MY_CFG2"], safe["MY_CFG"])
	}
	if got := g.readContainerFile(env["MY_CFG"]); got != "[auth]\nuser=ALICE\ndebug=1\n" {
		t.Errorf("file: %q", got)
	}
	if len(args) != 2 || args[0] != "-e" {
		t.Fatalf("args: %v", args)
	}
	ev := g.readContainerFile(strings.TrimPrefix(args[1], "@"))
	// (PyYAML wrote the list items without the indent; the YAML reads the
	// same.)
	wantEV := "!unsafe 'alice_var': !unsafe '6'\n!unsafe 'nested':\n  !unsafe 'list':\n    - !unsafe 'alice'\n    - !unsafe 'on'\n"
	if ev != wantEV {
		t.Errorf("extra vars:\n%s\nwant:\n%s", ev, wantEV)
	}
}

// Multi-file injectors: each file is written in the stored order, and a
// later template sees the paths of the files written before it.
func TestInjectorFilesInOrder(t *testing.T) {
	g := newInjectRig(t)
	fields := []models.CredentialField{{ID: "key", Type: "string"}}
	injectors := `{"file": {"template.key": "{{ key }}", "template.cfg": "key_file={{ tower.filename.key }} missing={{ tower.filename.nope }}"},
		"env": {"KEY_FILE": "{{ ascender.filename.key }}", "CFG_FILE": "{{ ascender.filename.cfg }}"}}`
	c := g.cred(fields, injectors, map[string]any{"key": "abc"})
	env, _, args, err := g.inject(c, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(args) != 0 {
		t.Errorf("args: %v", args)
	}
	if got := g.readContainerFile(env["KEY_FILE"]); got != "abc" {
		t.Errorf("key file: %q", got)
	}
	if got := g.readContainerFile(env["CFG_FILE"]); got != "key_file="+env["KEY_FILE"]+" missing=" {
		t.Errorf("cfg file: %q (key file %s)", got, env["KEY_FILE"])
	}
}

// A template error fails the job with the exception's traceback, as the
// exception inject_credential let through did.
func TestInjectorTemplateErrorsFailTheJob(t *testing.T) {
	cases := map[string]string{
		`{"env": {"X": "{{ missing.attr }}"}}`:         "jinja2.exceptions.UndefinedError: 'missing' is undefined",
		`{"env": {"X": "{{ user }"}}`:                  "jinja2.exceptions.TemplateSyntaxError: unexpected '}'",
		`{"file": {"template": "{{ 1 / 0 }}"}}`:        "ZeroDivisionError: division by zero",
		`{"extra_vars": {"x": ["{{ user }}", 5]}}`:     "TypeError: Can't compile non template nodes",
		`{"env": {"X": "{{ ''.__class__.__mro__ }}"}}`: "jinja2.exceptions.SecurityError: access to attribute '__class__' of 'str' object is unsafe.",
		`{"env": {"X": "{{ tower.filename.a }}"}}`:     "jinja2.exceptions.UndefinedError: 'ascender.main.models.credential.ReservedNamespace object' has no attribute 'filename'",
	}
	for injectors, want := range cases {
		g := newInjectRig(t)
		c := g.cred([]models.CredentialField{{ID: "user", Type: "string"}}, injectors, map[string]any{"user": "u"})
		_, _, _, err := g.inject(c, nil)
		var ie *injectorError
		if !errors.As(err, &ie) {
			t.Errorf("%s: %v, want an injector error", injectors, err)
			continue
		}
		lines := strings.Split(strings.TrimRight(ie.traceback, "\n"), "\n")
		if !strings.HasPrefix(ie.traceback, "Traceback (most recent call last):\n") || lines[len(lines)-1] != want {
			t.Errorf("%s: traceback %q, want last line %q", injectors, ie.traceback, want)
		}
	}
}

// C2: the env injectors may set anything but Ansible's variables and
// ENV_BLOCKLIST; ASCENDER_* and AWX_* are allowed.
func TestInjectorEnvVarRule(t *testing.T) {
	g := newInjectRig(t)
	injectors := `{"env": {"ASCENDER_HOST": "{{ host }}", "ASCENDER_VERIFY_SSL": "{{ verify_ssl }}", "AWX_OTHER": "o", "MY_VAR": "m",
		"ANSIBLE_CONFIG": "bad", "PATH": "bad", "AWX_HOST": "bad", "JOB_ID": "bad", "INVENTORY_UPDATE_ID": "bad"}}`
	c := g.cred([]models.CredentialField{{ID: "host", Type: "string"}, {ID: "verify_ssl", Type: "boolean"}}, injectors, map[string]any{"host": "https://a.example"})
	env, safe, _, err := g.inject(c, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"ASCENDER_HOST": "https://a.example", "ASCENDER_VERIFY_SSL": "False", "AWX_OTHER": "o", "MY_VAR": "m"}
	if fmt.Sprint(env) != fmt.Sprint(want) || fmt.Sprint(safe) != fmt.Sprint(want) {
		t.Errorf("env %v\nsafe %v\nwant %v", env, safe, want)
	}
	wantLogs := []string{
		"Ignoring prohibited env var ANSIBLE_CONFIG, reason: ['Environment variable ANSIBLE_CONFIG may affect Ansible configuration so its use is not allowed in credentials.']",
		"Ignoring prohibited env var AWX_HOST, reason: ['Environment variable AWX_HOST is not allowed to be used in credentials.']",
		"Ignoring prohibited env var INVENTORY_UPDATE_ID, reason: ['Environment variable INVENTORY_UPDATE_ID is not allowed to be used in credentials.']",
		"Ignoring prohibited env var JOB_ID, reason: ['Environment variable JOB_ID is not allowed to be used in credentials.']",
		"Ignoring prohibited env var PATH, reason: ['Environment variable PATH is not allowed to be used in credentials.']",
	}
	if strings.Join(g.logs, "\n") != strings.Join(wantLogs, "\n") {
		t.Errorf("logs:\n%s", strings.Join(g.logs, "\n"))
	}
}

// The managed "CIQ Ascender Automation Platform" type keeps its
// ASCENDER_* variables.
func TestInjectorManagedAscenderType(t *testing.T) {
	m, ok := models.ManagedCredentialTypes["ascender"]
	if !ok {
		t.Fatal("no managed ascender type")
	}
	g := newInjectRig(t)
	var in models.CredentialTypeInputs
	if err := json.Unmarshal(m.Inputs, &in); err != nil {
		t.Fatal(err)
	}
	c := g.cred(in.Fields, string(m.Injectors), map[string]any{"host": "https://a.example", "username": "admin", "password": "pw", "verify_ssl": true})
	c.Managed = true
	env, safe, _, err := g.inject(c, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"ASCENDER_HOST", "ASCENDER_USERNAME", "ASCENDER_PASSWORD", "ASCENDER_VERIFY_SSL"} {
		if _, ok := env[k]; !ok {
			t.Errorf("%s missing: %v", k, env)
		}
	}
	if env["ASCENDER_PASSWORD"] != "pw" || safe["ASCENDER_PASSWORD"] != hiddenPassword {
		t.Errorf("password: %q / %q", env["ASCENDER_PASSWORD"], safe["ASCENDER_PASSWORD"])
	}
}

// C6: an inventory update (INVENTORY_UPDATE_ID in the environment) gets
// no extra vars from a custom type; its env and files still apply.
func TestInjectorNoExtraVarsForInventoryUpdates(t *testing.T) {
	g := newInjectRig(t)
	c := g.cred([]models.CredentialField{{ID: "token", Type: "string"}}, `{"env": {"TOKEN": "{{ token }}"}, "extra_vars": {"token": "{{ token }}"}}`, map[string]any{"token": "t"})
	env, _, args, err := g.inject(c, map[string]string{"INVENTORY_UPDATE_ID": "12"})
	if err != nil {
		t.Fatal(err)
	}
	if len(args) != 0 || env["TOKEN"] != "t" {
		t.Errorf("args %v env %v", args, env)
	}
	// Not even rendered: a broken extra var does not fail the update.
	c = g.cred(nil, `{"extra_vars": {"x": "{{ missing.attr }}"}}`, nil)
	if _, _, args, err := g.inject(c, map[string]string{"INVENTORY_UPDATE_ID": "12"}); err != nil || len(args) != 0 {
		t.Errorf("args %v err %v", args, err)
	}
	// A job gets them.
	c = g.cred([]models.CredentialField{{ID: "token", Type: "string"}}, `{"extra_vars": {"token": "{{ token }}"}}`, map[string]any{"token": "t"})
	if _, _, args, err := g.inject(c, nil); err != nil || len(args) != 2 {
		t.Errorf("args %v err %v", args, err)
	}
}

// C7: the namespace holds every input and looked up value as it is: a
// dict or list a lookup gave renders as Python shows it, an empty one is
// left out, and a value with no length (a number, None) fails the job
// with the TypeError len() raised.
func TestInjectorLookupValues(t *testing.T) {
	g := newInjectRig(t)
	fields := []models.CredentialField{{ID: "doc", Type: "string"}, {ID: "items", Type: "string", Secret: true}, {ID: "empty", Type: "string"}, {ID: "flag", Type: "boolean"}}
	injectors := `{"env": {"DOC": "{{ doc }}", "DOC_A": "{{ doc.a }}", "ITEMS": "{{ items | join('+') }}", "EMPTY": "{{ empty | default('unset') }}", "FLAG": "{{ flag }}"}}`
	c := g.cred(fields, injectors, nil)
	for k, v := range map[string]any{"doc": map[string]any{"a": "x", "b": []any{true, nil}}, "items": []any{"p", "q"}, "empty": map[string]any{}, "flag": true} {
		c.inputs[k] = v
		c.dynamic[k] = true
	}
	env, safe, _, err := g.inject(c, nil)
	if err != nil {
		t.Fatal(err)
	}
	// flag: a boolean field missing from the stored inputs is False,
	// whatever a lookup gave it.
	want := map[string]string{"DOC": "{'a': 'x', 'b': [True, None]}", "DOC_A": "x", "ITEMS": "p+q", "EMPTY": "unset", "FLAG": "False"}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("env %s = %q, want %q", k, env[k], v)
		}
	}
	if safe["ITEMS"] != "*+*+*+*+*+*+*+*+*+*" || safe["DOC"] != want["DOC"] {
		t.Errorf("safe env: %v", safe)
	}

	for v, typ := range map[any]string{float64(5): "int", 1.5: "float", nil: "NoneType", json.Number("7"): "int"} {
		c := g.cred([]models.CredentialField{{ID: "n", Type: "string"}}, `{"env": {"N": "{{ n }}"}}`, nil)
		c.inputs["n"] = v
		c.dynamic["n"] = true
		_, _, _, err := g.inject(c, nil)
		var ie *injectorError
		if !errors.As(err, &ie) || !strings.HasSuffix(ie.traceback, fmt.Sprintf("TypeError: object of type '%s' has no len()\n", typ)) {
			t.Errorf("%#v: %v", v, err)
		}
	}
}

// The extra vars' top level is written in the injectors' stored order,
// as safe_dump wrote each entry of the rendered dict in turn.
func TestInjectorExtraVarsOrder(t *testing.T) {
	g := newInjectRig(t)
	c := g.cred([]models.CredentialField{{ID: "a", Type: "string"}}, `{"extra_vars": {"zeta": "1", "alpha": {"y": "{{ a }}", "b": "2"}, "{{ a }}": "k", "mid": "x"}}`, map[string]any{"a": "mid"})
	_, _, args, err := g.inject(c, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := g.readContainerFile(strings.TrimPrefix(args[1], "@"))
	want := "!unsafe 'zeta': !unsafe '1'\n!unsafe 'alpha':\n  !unsafe 'b': !unsafe '2'\n  !unsafe 'y': !unsafe 'mid'\n!unsafe 'mid': !unsafe 'x'\n"
	if got != want {
		t.Errorf("extra vars:\n%s\nwant:\n%s", got, want)
	}
}

// Only ascender and tower are reserved (RESERVED_NAMESPACE_NAMES): a
// field may be called awx.
func TestInjectorReservedNames(t *testing.T) {
	g := newInjectRig(t)
	c := g.cred([]models.CredentialField{{ID: "awx", Type: "string"}}, `{"env": {"A": "{{ awx }}", "T": "{{ tower.filename }}|{{ ascender }}"}}`, map[string]any{"awx": "v"})
	env, _, _, err := g.inject(c, nil)
	if err != nil {
		t.Fatal(err)
	}
	if env["A"] != "v" || env["T"] != "|<ascender.main.models.credential.CredentialType.inject_credential.<locals>.ReservedNamespace object at 0x7f0000000000>" {
		t.Errorf("env: %v", env)
	}
}

// The Doppler type sets what Doppler's CLI reads: the project, the config
// and the API host only when given, and the host only when it is not
// Doppler's own.
func TestInjectorDopplerToken(t *testing.T) {
	m, ok := models.ManagedCredentialTypes["doppler_token"]
	if !ok {
		t.Fatal("no managed doppler_token type")
	}
	var in models.CredentialTypeInputs
	if err := json.Unmarshal(m.Inputs, &in); err != nil {
		t.Fatal(err)
	}
	g := newInjectRig(t)
	for _, tc := range []struct {
		inputs map[string]any
		want   map[string]string
	}{
		{map[string]any{"url": "https://api.doppler.com", "token": "dp.st.dev.abc"},
			map[string]string{"DOPPLER_TOKEN": "dp.st.dev.abc"}},
		{map[string]any{"url": "https://doppler.example.com/", "token": "dp.st.x", "project": "web", "config": "prd"},
			map[string]string{"DOPPLER_TOKEN": "dp.st.x", "DOPPLER_PROJECT": "web", "DOPPLER_CONFIG": "prd", "DOPPLER_API_HOST": "https://doppler.example.com"}},
	} {
		c := g.cred(in.Fields, string(m.Injectors), tc.inputs)
		c.Managed, c.Namespace = true, "doppler_token"
		env, safe, _, err := g.inject(c, nil)
		if err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(env) != fmt.Sprint(tc.want) {
			t.Errorf("env: got %v, want %v", env, tc.want)
		}
		if safe["DOPPLER_TOKEN"] != hiddenPassword {
			t.Errorf("the stored environment shows the token: %q", safe["DOPPLER_TOKEN"])
		}
	}
	for _, half := range []map[string]any{{"token": "t", "project": "web"}, {"token": "t", "config": "prd"}} {
		c := g.cred(in.Fields, string(m.Injectors), half)
		c.Managed, c.Namespace = true, "doppler_token"
		if _, _, _, err := g.inject(c, nil); err == nil {
			t.Errorf("%v: a project without a config, or the other way round, was injected", half)
		}
	}
}

// fakeSigner records the audiences it signs for.
type fakeSigner struct{ audiences []string }

func (f *fakeSigner) Token(_ context.Context, audience string, forPlaybook bool) (string, error) {
	if !forPlaybook {
		return "", errors.New("signed for a lookup")
	}
	f.audiences = append(f.audiences, audience)
	return "jwt-for-" + audience, nil
}

// The Google Cloud type writes the job's token and an external_account
// configuration naming it, for Google's libraries and gcloud: the
// provider's name is the STS audience, and the token's unless the
// credential gives another.
func TestInjectorGCPWorkloadIdentity(t *testing.T) {
	m, ok := models.ManagedCredentialTypes["gcp_workload_identity"]
	if !ok {
		t.Fatal("no managed gcp_workload_identity type")
	}
	var in models.CredentialTypeInputs
	if err := json.Unmarshal(m.Inputs, &in); err != nil {
		t.Fatal(err)
	}
	const provider = "projects/123456789012/locations/global/workloadIdentityPools/ascender/providers/ascender"
	for _, tc := range []struct {
		name        string
		inputs      map[string]any
		tokenAud    string
		impersonate string
		project     string
	}{
		{"defaults", map[string]any{"workload_identity_provider": provider}, "//iam.googleapis.com/" + provider, "", ""},
		{"in its audience form, with a service account and project",
			map[string]any{"workload_identity_provider": " //iam.googleapis.com/" + provider + "/", "service_account": "netapp-facts@infra-123.iam.gserviceaccount.com", "project": "infra-123"},
			"//iam.googleapis.com/" + provider, "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/netapp-facts@infra-123.iam.gserviceaccount.com:generateAccessToken", "infra-123"},
		{"allowed audience", map[string]any{"workload_identity_provider": "https://iam.googleapis.com/" + provider, "audience": "https://ascender.example.com/gcp"}, "https://ascender.example.com/gcp", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newInjectRig(t)
			c := g.cred(in.Fields, string(m.Injectors), tc.inputs)
			c.Managed, c.Namespace = true, "gcp_workload_identity"
			signer := &fakeSigner{}
			env, safe := map[string]string{}, map[string]string{}
			var args []string
			ci := &credInjector{pdd: g.pdd, logf: func(string, ...any) {}, workload: signer}
			if err := ci.injectCredential(c, env, safe, &args); err != nil {
				t.Fatal(err)
			}
			if fmt.Sprint(signer.audiences) != fmt.Sprint([]string{tc.tokenAud}) {
				t.Errorf("signed for %v, want %q", signer.audiences, tc.tokenAud)
			}
			// The generic type's variable is left to it: a job may have both.
			if v, ok := env["ASCENDER_WORKLOAD_IDENTITY_TOKEN_FILE"]; ok {
				t.Errorf("ASCENDER_WORKLOAD_IDENTITY_TOKEN_FILE = %q", v)
			}
			cfgPath := env["GOOGLE_APPLICATION_CREDENTIALS"]
			if env["CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE"] != cfgPath || env["GCP_AUTH_KIND"] != "application" {
				t.Errorf("env: %v", env)
			}
			var cfg map[string]any
			if err := json.Unmarshal([]byte(g.readContainerFile(cfgPath)), &cfg); err != nil {
				t.Fatal(err)
			}
			tokenFile, _ := cfg["credential_source"].(map[string]any)["file"].(string)
			if got := g.readContainerFile(tokenFile); got != "jwt-for-"+tc.tokenAud {
				t.Errorf("token file holds %q", got)
			}
			want := map[string]any{"type": "external_account", "audience": "//iam.googleapis.com/" + provider, "subject_token_type": "urn:ietf:params:oauth:token-type:jwt",
				"token_url": "https://sts.googleapis.com/v1/token", "credential_source": map[string]any{"file": tokenFile, "format": map[string]any{"type": "text"}}}
			if tc.impersonate != "" {
				want["service_account_impersonation_url"] = tc.impersonate
			}
			if fmt.Sprint(cfg) != fmt.Sprint(want) {
				t.Errorf("external_account:\n got %v\nwant %v", cfg, want)
			}
			for _, k := range []string{"GCP_PROJECT", "GOOGLE_CLOUD_PROJECT", "CLOUDSDK_CORE_PROJECT"} {
				if env[k] != tc.project {
					t.Errorf("%s = %q, want %q", k, env[k], tc.project)
				}
			}
			for k, v := range env {
				if strings.Contains(v, "jwt-for-") || strings.Contains(safe[k], "jwt-for-") {
					t.Errorf("the token is in the environment: %s", k)
				}
			}
		})
	}

	g := newInjectRig(t)
	for _, bad := range []map[string]any{
		{"workload_identity_provider": "projects/my-project/locations/global/workloadIdentityPools/p/providers/x"},
		{"workload_identity_provider": "projects/123/locations/global/workloadIdentityPools/p"},
		{"workload_identity_provider": provider, "service_account": "projects/-/serviceAccounts/x"},
	} {
		c := g.cred(in.Fields, string(m.Injectors), bad)
		c.Managed, c.Namespace = true, "gcp_workload_identity"
		ci := &credInjector{pdd: g.pdd, logf: func(string, ...any) {}, workload: &fakeSigner{}}
		if err := ci.injectCredential(c, map[string]string{}, map[string]string{}, new([]string)); err == nil {
			t.Errorf("%v was injected", bad)
		}
	}
	// Outside a run there is no job to sign for.
	c := g.cred(in.Fields, string(m.Injectors), map[string]any{"workload_identity_provider": provider})
	c.Managed, c.Namespace = true, "gcp_workload_identity"
	var wiErr *api.WorkloadIdentityError
	if _, _, _, err := g.inject(c, nil); !errors.As(err, &wiErr) {
		t.Errorf("no running job: %v", err)
	}
}
