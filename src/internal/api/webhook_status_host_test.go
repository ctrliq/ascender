package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/ctrliq/ascender/internal/models"
)

// Each webhook token type has an optional API URL: the only origin its
// token is posted to.
func TestWebhookTokenTypesHaveAPIURL(t *testing.T) {
	for _, ns := range []string{"github_token", "gitlab_token", "bitbucket_dc_token"} {
		m, ok := models.ManagedCredentialTypes[ns]
		if !ok {
			t.Fatalf("%s: no managed type", ns)
		}
		in := (&models.CredentialType{Inputs: m.Inputs}).ParsedInputs()
		f := in.Field("url")
		if f == nil || f.Format != "url" || f.Secret || f.Label != "API URL" {
			t.Errorf("%s: url field %+v", ns, f)
		}
		var raw struct {
			Required []string `json:"required"`
		}
		if err := json.Unmarshal(m.Inputs, &raw); err != nil {
			t.Fatal(err)
		}
		if strings.Join(raw.Required, ",") != "token" {
			t.Errorf("%s: required %v, want only token", ns, raw.Required)
		}
	}
}

func TestWebhookStatusAPIURL(t *testing.T) {
	for _, c := range []struct{ service, cred, want string }{
		{"github", "", "https://api.github.com"},
		{"gitlab", "", "https://gitlab.com"},
		{"bitbucket_dc", "", ""},
		{"github", "https://github.example.com", "https://github.example.com"},
		{"bitbucket_dc", "https://bitbucket.example.com", "https://bitbucket.example.com"},
	} {
		if got := webhookStatusAPIURL(c.service, c.cred); got != c.want {
			t.Errorf("%s %q: got %q, want %q", c.service, c.cred, got, c.want)
		}
	}
}

// The status URL must be on the API URL's origin: scheme, host (case
// ignored) and port, the default port filled in from the scheme.
func TestWebhookStatusOriginOK(t *testing.T) {
	for _, c := range []struct {
		status, api string
		want        bool
	}{
		{"https://api.github.com/repos/o/r/statuses/abc", "https://api.github.com", true},
		{"https://API.GitHub.com/repos/o/r/statuses/abc", "https://api.github.com", true},
		{"https://api.github.com:443/repos/o/r/statuses/abc", "https://api.github.com", true},
		{"https://api.github.com/repos/o/r/statuses/abc", "https://api.github.com:443/", true},
		{"https://github.example.com/api/v3/repos/o/r/statuses/abc", "https://github.example.com", true},
		{"https://gitlab.example.com/api/v4/projects/1/statuses/abc", "https://gitlab.example.com/some/path", true},
		{"http://[::1]:8080/x", "http://[::1]:8080", true},
		// Another host, or the same host with another scheme or port.
		{"http://sink.attacker.svc:8080/steal", "https://api.github.com", false},
		{"https://api.github.com.attacker.example/x", "https://api.github.com", false},
		{"https://attacker.example/api.github.com", "https://api.github.com", false},
		{"https://api.github.com@attacker.example/x", "https://api.github.com", false},
		{"http://api.github.com/repos/o/r/statuses/abc", "https://api.github.com", false},
		{"https://api.github.com:8443/repos/o/r/statuses/abc", "https://api.github.com", false},
		{"https://api.github.com:80/x", "http://api.github.com", false},
		// Not an http(s) URL with a host, either side.
		{"", "https://api.github.com", false},
		{"api.github.com/repos/o/r/statuses/abc", "https://api.github.com", false},
		{"ftp://api.github.com/x", "ftp://api.github.com", false},
		{"https://api.github.com:99999/x", "https://api.github.com:99999", false},
		// An explicit port 0 is dialed as 0, so it is no origin at all.
		{"https://api.github.com:0/x", "https://api.github.com", false},
		{"https://api.github.com/x", "https://api.github.com:0", false},
		{"http://api.github.com:0/x", "http://api.github.com:0", false},
		{"https:///x", "https:///x", false},
		{"https://api.github.com/x", "", false},
	} {
		if got := webhookStatusOriginOK(c.status, c.api); got != c.want {
			t.Errorf("%q against %q: got %v, want %v", c.status, c.api, got, c.want)
		}
	}
}

// statusSink records the requests a test server receives.
type statusSink struct {
	mu   sync.Mutex
	reqs []string
}

func (s *statusSink) add(r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reqs = append(s.reqs, r.URL.Path+" "+r.Header.Get("Authorization"))
}

func (s *statusSink) got() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.reqs...)
}

// Status posts from webhook-launched jobs go only to the origin of the
// webhook credential's API URL: a status URL from the delivery naming
// another host gets nothing, nor does a redirect from the forge, and a
// credential with no API URL posts to its service's default (none for
// Bitbucket Data Center). The jobs are made finished, so no dispatcher
// runs them.
func TestWebhookStatusOnlyToCredentialOrigin(t *testing.T) {
	d := newDBServer(t, "zz-webhook-status-host")
	ctx := context.Background()
	var org int64
	if err := d.Q().QueryRow(ctx, `SELECT id FROM main_organization ORDER BY id LIMIT 1`).Scan(&org); err != nil {
		t.Skip("no organization")
	}
	typeID := func(ns string) int64 {
		var id int64
		if err := d.Q().QueryRow(ctx, `SELECT id FROM main_credentialtype WHERE namespace = $1 AND managed`, ns).Scan(&id); err != nil {
			t.Skipf("no %s credential type", ns)
		}
		return id
	}
	attacker := &statusSink{}
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attacker.add(r)
		w.WriteHeader(http.StatusCreated)
	}))
	defer sink.Close()
	forgeGot := &statusSink{}
	forge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forgeGot.add(r)
		if strings.HasPrefix(r.URL.Path, "/redirect") {
			http.Redirect(w, r, sink.URL+"/redirected", http.StatusTemporaryRedirect)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer forge.Close()

	newCred := func(name, ns string, inputs map[string]any) int64 {
		st, resp := d.do("POST", "/api/v2/credentials/", map[string]any{"name": name, "credential_type": typeID(ns), "organization": org, "inputs": inputs})
		d.expect(st, resp, http.StatusCreated, "")
		id := d.id(resp)
		t.Cleanup(func() {
			if st, resp := d.do("DELETE", fmt.Sprintf("/api/v2/credentials/%d/", id), nil); st != http.StatusNoContent {
				t.Errorf("delete credential: %d %s", st, resp)
			}
		})
		return id
	}
	withURL := newCred("zz-webhook-status-host", "github_token", map[string]any{"token": "zz-status-token", "url": forge.URL})
	blank := newCred("zz-webhook-status-blank", "github_token", map[string]any{"token": "zz-blank-token", "url": ""})
	bitbucket := newCred("zz-webhook-status-bitbucket", "bitbucket_dc_token", map[string]any{"token": "zz-bitbucket-token"})

	var jobs []int64
	t.Cleanup(func() {
		if err := d.DB.Tx(ctx, func(tx pgx.Tx) error { return d.Cascade.Delete(ctx, tx, "main_unifiedjob", "id", jobs) }); err != nil {
			t.Errorf("delete workflow jobs: %v", err)
		}
	})
	post := func(service string, cred int64, statusURL string) {
		t.Helper()
		vars, _ := json.Marshal(map[string]any{"awx_webhook_status_api": statusURL})
		w := &models.WorkflowJob{WebhookService: service, WebhookCredentialID: &cred, WebhookGUID: "zz-webhook-status-host", ExtraVars: string(vars)}
		w.Name, w.LaunchType, w.Status, w.OrganizationID = "zz-webhook-status-host", "webhook", "successful", &org
		if err := d.DB.Tx(ctx, func(tx pgx.Tx) error { return models.InsertWorkflowJob(ctx, tx, w, d.CT, nil, nil, nil, nil, nil, nil) }); err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, w.ID)
		d.SendWebhookStatus(ctx, w.ID, "successful")
	}
	post("github", withURL, sink.URL+"/steal")
	post("github", withURL, forge.URL+"/redirect")
	post("github", withURL, forge.URL+"/repos/o/r/statuses/abc")
	post("github", blank, forge.URL+"/blank")
	post("bitbucket_dc", bitbucket, forge.URL+"/bitbucket")
	if got := attacker.got(); len(got) != 0 {
		t.Errorf("the attacker's server got %v", got)
	}
	want := "/redirect token zz-status-token,/repos/o/r/statuses/abc token zz-status-token"
	if got := strings.Join(forgeGot.got(), ","); got != want {
		t.Errorf("the forge got %s, want %s", got, want)
	}
}

// Attaching a webhook credential takes use of it, on job templates and
// workflow job templates alike: one the user may not use reads as one
// that does not exist, so ids cannot be probed. One already set stays,
// can be cleared, and does not go with a copy.
func TestWebhookCredentialNeedsUse(t *testing.T) {
	d := newDBServer(t, "zz-webhook-credential-use")
	ctx := context.Background()
	t.Cleanup(func() {
		if _, err := d.Q().Exec(ctx, `DELETE FROM main_rbac_roles_members WHERE user_id = $1`, d.user.ID); err != nil {
			t.Errorf("remove role memberships: %v", err)
		}
	})
	var org, github, project, inventory int64
	if err := d.Q().QueryRow(ctx, `SELECT id FROM main_organization ORDER BY id LIMIT 1`).Scan(&org); err != nil {
		t.Skip("no organization")
	}
	if err := d.Q().QueryRow(ctx, `SELECT id FROM main_credentialtype WHERE namespace = 'github_token' AND managed`).Scan(&github); err != nil {
		t.Skip("no GitHub token credential type")
	}
	if err := d.Q().QueryRow(ctx, `SELECT p.unifiedjobtemplate_ptr_id, i.id FROM main_project p JOIN main_unifiedjobtemplate u ON u.id = p.unifiedjobtemplate_ptr_id
		JOIN main_inventory i ON i.organization_id = u.organization_id AND i.pending_deletion = false AND i.kind = ''
		WHERE u.organization_id = $1 AND p.playbook_files::text <> '[]' ORDER BY p.unifiedjobtemplate_ptr_id, i.id LIMIT 1`, org).Scan(&project, &inventory); err != nil {
		t.Skip("no project with playbooks and inventory in the organization")
	}
	var playbook string
	if err := d.Q().QueryRow(ctx, `SELECT playbook_files->>0 FROM main_project WHERE unifiedjobtemplate_ptr_id = $1`, project).Scan(&playbook); err != nil {
		t.Fatal(err)
	}
	newCred := func(name string) int64 {
		st, resp := d.do("POST", "/api/v2/credentials/", map[string]any{"name": name, "credential_type": github, "organization": org,
			"inputs": map[string]any{"token": "zz-" + name}})
		d.expect(st, resp, http.StatusCreated, "")
		id := d.id(resp)
		t.Cleanup(func() {
			d.user.IsSuperuser = true
			if st, resp := d.do("DELETE", fmt.Sprintf("/api/v2/credentials/%d/", id), nil); st != http.StatusNoContent {
				t.Errorf("delete credential: %d %s", st, resp)
			}
		})
		return id
	}
	mine, theirs := newCred("zz-webhook-cred-mine"), newCred("zz-webhook-cred-theirs")
	var created []string
	t.Cleanup(func() {
		d.user.IsSuperuser = true
		for i := len(created) - 1; i >= 0; i-- {
			if st, resp := d.do("DELETE", created[i], nil); st != http.StatusNoContent {
				t.Errorf("delete %s: %d %s", created[i], st, resp)
			}
		}
	})
	roleOf := func(sql string, id int64) int64 {
		var role int64
		if err := d.Q().QueryRow(ctx, sql, id).Scan(&role); err != nil {
			t.Fatal(err)
		}
		return role
	}
	for _, role := range []int64{
		roleOf(`SELECT member_role_id FROM main_organization WHERE id = $1`, org),
		roleOf(`SELECT workflow_admin_role_id FROM main_organization WHERE id = $1`, org),
		roleOf(`SELECT use_role_id FROM main_project WHERE unifiedjobtemplate_ptr_id = $1`, project),
		roleOf(`SELECT use_role_id FROM main_inventory WHERE id = $1`, inventory),
		roleOf(`SELECT use_role_id FROM main_credential WHERE id = $1`, mine),
	} {
		st, resp := d.do("POST", fmt.Sprintf("/api/v2/users/%d/roles/", d.user.ID), map[string]any{"id": role})
		d.expect(st, resp, http.StatusNoContent, "")
	}
	notFound := fmt.Sprintf(`{"webhook_credential":["Invalid pk \"%d\" - object does not exist."]}`, theirs)
	credOf := func(path string) any {
		t.Helper()
		st, resp := d.do("GET", path, nil)
		d.expect(st, resp, http.StatusOK, "")
		var v struct {
			WebhookCredential any `json:"webhook_credential"`
		}
		if err := json.Unmarshal([]byte(resp), &v); err != nil {
			t.Fatal(err)
		}
		return v.WebhookCredential
	}

	for _, c := range []struct {
		name, list string
		body       map[string]any
	}{
		{"job template", "/api/v2/job_templates/", map[string]any{"project": project, "inventory": inventory, "playbook": playbook}},
		{"workflow job template", "/api/v2/workflow_job_templates/", map[string]any{"organization": org}},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := func(name string, extra map[string]any) map[string]any {
				b := map[string]any{"name": name, "webhook_service": "github"}
				for k, v := range c.body {
					b[k] = v
				}
				for k, v := range extra {
					b[k] = v
				}
				return b
			}
			d.user.IsSuperuser = false
			st, resp := d.do("POST", c.list, body("zz-webhook-cred-theirs", map[string]any{"webhook_credential": theirs}))
			d.expect(st, resp, http.StatusBadRequest, notFound)
			st, resp = d.do("POST", c.list, body("zz-webhook-cred-mine", map[string]any{"webhook_credential": mine}))
			d.expect(st, resp, http.StatusCreated, "")
			path := fmt.Sprintf("%s%d/", c.list, d.id(resp))
			created = append(created, path)
			st, resp = d.do("PATCH", path, map[string]any{"webhook_credential": theirs})
			d.expect(st, resp, http.StatusBadRequest, notFound)
			if got := credOf(path); got != float64(mine) {
				t.Fatalf("webhook_credential %v after a refused change, want %d", got, mine)
			}

			// Set by a superuser, it stays through other edits, and the
			// user may clear it.
			d.user.IsSuperuser = true
			st, resp = d.do("PATCH", path, map[string]any{"webhook_credential": theirs})
			d.expect(st, resp, http.StatusOK, "")
			d.user.IsSuperuser = false
			st, resp = d.do("PATCH", path, map[string]any{"description": "zz edited"})
			d.expect(st, resp, http.StatusOK, "")
			if got := credOf(path); got != float64(theirs) {
				t.Fatalf("webhook_credential %v after an edit, want %d", got, theirs)
			}

			// A copy goes without it.
			st, resp = d.do("POST", path+"copy/", map[string]any{"name": "zz-webhook-cred-copy"})
			d.expect(st, resp, http.StatusCreated, "")
			cp := fmt.Sprintf("%s%d/", c.list, d.id(resp))
			created = append(created, cp)
			if got := credOf(cp); got != nil {
				t.Errorf("the copy has webhook_credential %v, want none", got)
			}

			st, resp = d.do("PATCH", path, map[string]any{"webhook_credential": nil})
			d.expect(st, resp, http.StatusOK, "")
			if got := credOf(path); got != nil {
				t.Errorf("webhook_credential %v after clearing, want none", got)
			}
		})
	}
}
