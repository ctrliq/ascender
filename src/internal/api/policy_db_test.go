package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/ctrliq/ascender/internal/auth"
	"github.com/ctrliq/ascender/internal/db"
	"github.com/ctrliq/ascender/internal/policy"
)

// TestPolicyEnforcement drives the policy resources and the start check
// against a real database: a superuser without the role is refused, a
// policy administrator configures internal mode and a policy, and the
// start check of an existing job is refused, allowed, and settled by the
// failure mode when the policy errors. Nothing is changed but what the
// test adds, which it removes; the job itself is only evaluated.
func TestPolicyEnforcement(t *testing.T) {
	d := newDBServer(t, "zz-policy-admin")
	ctx := context.Background()
	q := d.DB.Pool

	var jobID int64
	if err := q.QueryRow(ctx, `SELECT uj.id FROM main_unifiedjob uj JOIN main_job j ON j.unifiedjob_ptr_id = uj.id ORDER BY uj.id DESC LIMIT 1`).Scan(&jobID); err != nil {
		t.Skip("no job to evaluate")
	}

	// The settings as they were, restored afterwards.
	saved := map[string][]byte{}
	rows, err := q.Query(ctx, `SELECT key, value FROM ascender_policy_setting`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var k string
		var v []byte
		if err := rows.Scan(&k, &v); err != nil {
			t.Fatal(err)
		}
		saved[k] = v
	}
	rows.Close()
	// Policies the database already has are switched off for the test,
	// and back on afterwards.
	var others []int64
	orows, err := q.Query(ctx, `UPDATE ascender_policy SET enabled = false WHERE enabled AND name NOT LIKE 'zz-test-%' RETURNING id`)
	if err != nil {
		t.Fatal(err)
	}
	for orows.Next() {
		var id int64
		_ = orows.Scan(&id)
		others = append(others, id)
	}
	orows.Close()
	t.Cleanup(func() { _, _ = q.Exec(ctx, `UPDATE ascender_policy SET enabled = true WHERE id = ANY($1)`, others) })
	var firstDecision, firstAudit int64
	_ = q.QueryRow(ctx, `SELECT COALESCE(max(id), 0) FROM ascender_policy_decision`).Scan(&firstDecision)
	_ = q.QueryRow(ctx, `SELECT COALESCE(max(id), 0) FROM ascender_policy_audit`).Scan(&firstAudit)
	t.Cleanup(func() {
		_, _ = q.Exec(ctx, `DELETE FROM ascender_policy WHERE name LIKE 'zz-test-%'`)
		_, _ = q.Exec(ctx, `DELETE FROM ascender_policy_decision WHERE id > $1 AND unified_job_id = $2`, firstDecision, jobID)
		_, _ = q.Exec(ctx, `DELETE FROM ascender_policy_audit WHERE id > $1 AND actor_id = $2`, firstAudit, d.user.ID)
		// Only the two settings the test changes, in place: a secret's
		// encryption is tied to its row.
		for _, k := range []string{"POLICY_MODE", "POLICY_ON_ERROR"} {
			if v, ok := saved[k]; ok {
				_, _ = q.Exec(ctx, `UPDATE ascender_policy_setting SET value = $2::jsonb WHERE key = $1`, k, string(v))
			} else {
				_, _ = q.Exec(ctx, `DELETE FROM ascender_policy_setting WHERE key = $1`, k)
			}
		}
		_, _ = q.Exec(ctx, `DELETE FROM main_activitystream WHERE actor_id = $1`, d.user.ID)
	})

	// A superuser without the role is refused everything.
	if code, _ := d.do("GET", "/api/v2/policies/", nil); code != 403 {
		t.Fatalf("superuser without the role: %d", code)
	}
	if code, _ := d.do("GET", "/api/v2/policy_settings/", nil); code != 403 {
		t.Fatalf("superuser settings without the role: %d", code)
	}

	// A superuser may grant the role to themselves.
	var roleID int64
	if err := q.QueryRow(ctx, `SELECT id FROM main_rbac_roles WHERE singleton_name = 'policy_administrator'`).Scan(&roleID); err != nil {
		t.Fatal(err)
	}
	if code, body := d.do("POST", fmt.Sprintf("/api/v2/roles/%d/users/", roleID), map[string]any{"id": d.user.ID}); code != 204 {
		t.Fatalf("grant: %d %s", code, body)
	}
	if d.user, err = auth.UserByID(ctx, q, d.user.ID); err != nil || !d.user.IsPolicyAdmin {
		t.Fatalf("not a policy administrator after the grant: %v", err)
	}
	var granted bool
	_ = q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ascender_policy_audit WHERE id > $1 AND action = 'grant' AND object_type = 'role')`, firstAudit).Scan(&granted)
	if !granted {
		t.Error("the grant was not audited")
	}

	if code, body := d.do("PATCH", "/api/v2/policy_settings/", map[string]any{"POLICY_MODE": "internal", "POLICY_ON_ERROR": "fail_closed"}); code != 200 {
		t.Fatalf("settings: %d %s", code, body)
	}

	create := func(name, expr string) int64 {
		t.Helper()
		code, body := d.do("POST", "/api/v2/policies/", map[string]any{"name": name, "expression": expr, "message": "refused by " + name, "job_types": []string{"job"}})
		if code != 201 {
			t.Fatalf("create %s: %d %s", name, code, body)
		}
		var p struct{ ID int64 }
		_ = json.Unmarshal([]byte(body), &p)
		return p.ID
	}

	// A deny policy matching the job refuses it at start.
	id := create("zz-test-deny", fmt.Sprintf("input.id == %d", jobID))
	expl := d.PolicyStartCheck(ctx, jobID)
	if !strings.Contains(expl, "refused by zz-test-deny") {
		t.Fatalf("start check: %q", expl)
	}
	var stage, result string
	if err := q.QueryRow(ctx, `SELECT stage, result FROM ascender_policy_decision WHERE unified_job_id = $1 AND id > $2 ORDER BY id DESC LIMIT 1`, jobID, firstDecision).Scan(&stage, &result); err != nil {
		t.Fatal(err)
	}
	if stage != policy.StageStart || result != policy.ResultDenied {
		t.Fatalf("decision: %s %s", stage, result)
	}

	// Disabled, the policy no longer refuses.
	if code, body := d.do("PATCH", fmt.Sprintf("/api/v2/policies/%d/", id), map[string]any{"enabled": false}); code != 200 {
		t.Fatalf("disable: %d %s", code, body)
	}
	if expl := d.PolicyStartCheck(ctx, jobID); expl != "" {
		t.Fatalf("disabled policy refused: %q", expl)
	}

	// A save from a stale read changes nothing; the API reads it again.
	stale, err := policy.Get(ctx, q, id)
	if err != nil {
		t.Fatal(err)
	}
	if code, body := d.do("PATCH", fmt.Sprintf("/api/v2/policies/%d/", id), map[string]any{"description": "first"}); code != 200 {
		t.Fatalf("describe: %d %s", code, body)
	}
	stale.Enabled = true
	if err := policy.Update(ctx, q, stale); !db.IsNoRows(err) {
		t.Fatalf("stale save: %v", err)
	}
	if p, _ := policy.Get(ctx, q, id); p == nil || p.Enabled || p.Description != "first" {
		t.Fatalf("after the stale save: %+v", p)
	}

	// A delete records the policy as it was deleted.
	gone := create("zz-test-gone", `false`)
	if code, body := d.do("DELETE", fmt.Sprintf("/api/v2/policies/%d/", gone), nil); code != 204 {
		t.Fatalf("delete: %d %s", code, body)
	}
	var snapName string
	if err := q.QueryRow(ctx, `SELECT snapshot->>'name' FROM ascender_policy_audit WHERE object_type = 'policy' AND object_id = $1 AND action = 'delete'`, gone).Scan(&snapName); err != nil || snapName != "zz-test-gone" {
		t.Fatalf("delete audit: %q %v", snapName, err)
	}

	// A policy failing at run time: refused when failing closed, allowed
	// when failing open.
	create("zz-test-error", `input.no_such_field == 1`)
	if expl := d.PolicyStartCheck(ctx, jobID); !strings.Contains(expl, "could not be evaluated") {
		t.Fatalf("fail closed: %q", expl)
	}
	if code, body := d.do("PATCH", "/api/v2/policy_settings/", map[string]any{"POLICY_ON_ERROR": "fail_open"}); code != 200 {
		t.Fatalf("fail open: %d %s", code, body)
	}
	if expl := d.PolicyStartCheck(ctx, jobID); expl != "" {
		t.Fatalf("fail open refused: %q", expl)
	}

	// The refusal path leaves a job that is no longer waiting alone.
	var finished int64
	if err := q.QueryRow(ctx, `SELECT id FROM main_unifiedjob WHERE status IN ('successful', 'failed') ORDER BY id DESC LIMIT 1`).Scan(&finished); err == nil {
		var before string
		_ = q.QueryRow(ctx, `SELECT status FROM main_unifiedjob WHERE id = $1`, finished).Scan(&before)
		if err := d.FailRefusedJob(ctx, finished, "zz-test"); !errors.Is(err, ErrNotRefusable) {
			t.Errorf("refusing finished job %d: %v", finished, err)
		}
		var after, expl string
		_ = q.QueryRow(ctx, `SELECT status, job_explanation FROM main_unifiedjob WHERE id = $1`, finished).Scan(&after, &expl)
		if after != before || expl == "zz-test" {
			t.Errorf("finished job %d changed: %s -> %s %q", finished, before, after, expl)
		}
	}

	// Revoking leaves the superuser without access again.
	if code, body := d.do("POST", fmt.Sprintf("/api/v2/roles/%d/users/", roleID), map[string]any{"id": d.user.ID, "disassociate": true}); code != 204 {
		t.Fatalf("revoke: %d %s", code, body)
	}
	if d.user, err = auth.UserByID(ctx, q, d.user.ID); err != nil || d.user.IsPolicyAdmin {
		t.Fatalf("still a policy administrator: %v", err)
	}
	if code, _ := d.do("GET", "/api/v2/policies/", nil); code != 403 {
		t.Fatalf("after revoke: %d", code)
	}
}

// A launch is refused in its own transaction, and its decision is
// recorded afterwards under the id the refusal named, without a job. The
// template is a scratch database's, which nothing else keeps from
// launching.
func TestPolicyLaunchRefusal(t *testing.T) {
	r := policyRig(t, "zz-policy-launch")
	d, q, ctx := r.d, r.db.Pool, context.Background()
	jt := r.jobTemplate(t, "zz-policy-launch-jt", nil)
	// The pickers' list of a scope type's objects.
	if code, body := d.do("GET", "/api/v2/policy_scope_objects/job_template/?name__icontains=zz-policy-launch&order_by=name", nil); code != 200 ||
		!strings.Contains(body, `"count":1`) || !strings.Contains(body, fmt.Sprintf(`"id":%d,"type":"job_template","name":"zz-policy-launch-jt"`, jt)) {
		t.Fatalf("scope objects: %d %s", code, body)
	}
	if code, _ := d.do("GET", "/api/v2/policy_scope_objects/organization/", nil); code != 200 {
		t.Fatalf("organizations: %d", code)
	}
	if code, _ := d.do("GET", "/api/v2/policy_scope_objects/global/", nil); code != 404 {
		t.Fatalf("global: %d", code)
	}
	if code, body := d.do("PATCH", "/api/v2/policy_settings/", map[string]any{"POLICY_MODE": "internal"}); code != 200 {
		t.Fatalf("internal mode: %d %s", code, body)
	}
	// The template names no execution environment: the policies see the
	// one the job would run in, and a job allowed to start keeps it.
	ee := scratchInsert(t, r.db, "main_executionenvironment", map[string]any{"name": "zz-bad-ee", "image": "zz/bad:1", "managed": false, "pull": ""})
	code, body := d.do("POST", "/api/v2/policies/", map[string]any{"name": "zz-test-ee", "expression": `input.execution_environment.image == "zz/bad:1"`,
		"message": "bad image", "job_types": []string{"job"}})
	if code != 201 {
		t.Fatalf("create image policy: %d %s", code, body)
	}
	eePolicy := d.id(body)
	if code, body := d.do("POST", fmt.Sprintf("/api/v2/job_templates/%d/launch/", jt), map[string]any{}); code != 400 || !strings.Contains(body, "bad image") {
		t.Fatalf("launch with the default image: %d %s", code, body)
	}
	if code, body := d.do("PATCH", fmt.Sprintf("/api/v2/policies/%d/", eePolicy), map[string]any{"expression": `input.execution_environment.image == "zz/other"`}); code != 200 {
		t.Fatalf("relax: %d %s", code, body)
	}
	code, body = d.do("POST", fmt.Sprintf("/api/v2/job_templates/%d/launch/", jt), map[string]any{})
	if code != 201 {
		t.Fatalf("launch: %d %s", code, body)
	}
	launched := d.id(body)
	if expl := d.PolicyStartCheck(ctx, launched); expl != "" {
		t.Fatalf("start check: %q", expl)
	}
	var kept *int64
	if err := q.QueryRow(ctx, `SELECT execution_environment_id FROM main_unifiedjob WHERE id = $1`, launched).Scan(&kept); err != nil || kept == nil || *kept != ee {
		t.Fatalf("execution environment kept: %v %v, want %d", kept, err, ee)
	}
	// A failed read of the environment is an error decision, which fails
	// closed; it is not a document without an environment.
	if code, body := d.do("PATCH", "/api/v2/policy_settings/", map[string]any{"POLICY_ON_ERROR": "fail_closed"}); code != 200 {
		t.Fatalf("fail closed: %d %s", code, body)
	}
	eng := d.PolicyEngine()
	resolve := eng.ResolveExecutionEnvironment
	eng.ResolveExecutionEnvironment = func(context.Context, db.Querier, int64, string) (*int64, error) {
		return nil, errors.New("zz lookup failed")
	}
	if _, err := q.Exec(ctx, `UPDATE main_unifiedjob SET execution_environment_id = NULL WHERE id = $1`, launched); err != nil {
		t.Fatal(err)
	}
	expl := d.PolicyStartCheck(ctx, launched)
	eng.ResolveExecutionEnvironment = resolve
	if expl == "" {
		t.Fatal("start allowed although the execution environment could not be read")
	}
	var errResult, errs string
	if err := q.QueryRow(ctx, `SELECT result, errors::text FROM ascender_policy_decision WHERE unified_job_id = $1 ORDER BY id DESC LIMIT 1`, launched).Scan(&errResult, &errs); err != nil ||
		errResult != policy.ResultError || !strings.Contains(errs, "zz lookup failed") {
		t.Fatalf("decision on a failed environment read: %q %s %v", errResult, errs, err)
	}
	if code, body := d.do("DELETE", fmt.Sprintf("/api/v2/policies/%d/", eePolicy), nil); code != 204 {
		t.Fatalf("delete image policy: %d %s", code, body)
	}

	code, body = d.do("POST", "/api/v2/policies/", map[string]any{"name": "zz-test-launch", "expression": "true", "message": "no launches",
		"scope_type": "job_template", "scope_id": jt, "job_types": []string{"job"}})
	if code != 201 {
		t.Fatalf("create launch policy: %d %s", code, body)
	}
	var before int64
	_ = q.QueryRow(ctx, `SELECT count(*) FROM main_unifiedjob`).Scan(&before)
	code, body = d.do("POST", fmt.Sprintf("/api/v2/job_templates/%d/launch/", jt), map[string]any{})
	var refusal struct {
		Decision   int64    `json:"policy_decision"`
		Violations []string `json:"policy_violations"`
	}
	_ = json.Unmarshal([]byte(body), &refusal)
	if code != 400 || refusal.Decision == 0 || len(refusal.Violations) != 1 || !strings.Contains(refusal.Violations[0], "no launches") {
		t.Fatalf("launch not refused by policy: %d %s", code, body)
	}
	var after int64
	_ = q.QueryRow(ctx, `SELECT count(*) FROM main_unifiedjob`).Scan(&after)
	if after != before {
		t.Errorf("a refused launch kept a job: %d -> %d", before, after)
	}
	var result string
	var job *int64
	if err := q.QueryRow(ctx, `SELECT result, unified_job_id FROM ascender_policy_decision WHERE id = $1`, refusal.Decision).Scan(&result, &job); err != nil {
		t.Fatalf("decision %d not recorded: %v", refusal.Decision, err)
	}
	if result != policy.ResultDenied || job != nil {
		t.Errorf("decision %d: %s, job %v", refusal.Decision, result, job)
	}
}

// policyRig is a scratch rig with the Go migrations applied and its user
// a policy administrator.
func policyRig(t *testing.T, name string) *parityRig {
	t.Helper()
	r := newParityRig(t, name)
	ctx := context.Background()
	if _, err := r.db.Migrate(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)), true); err != nil {
		t.Fatal(err)
	}
	q := r.db.Pool
	var roleID int64
	if err := q.QueryRow(ctx, `SELECT id FROM main_rbac_roles WHERE singleton_name = 'policy_administrator'`).Scan(&roleID); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Exec(ctx, `INSERT INTO main_rbac_roles_members (role_id, user_id) VALUES ($1, $2)`, roleID, r.d.user.ID); err != nil {
		t.Fatal(err)
	}
	var err error
	if r.d.user, err = auth.UserByID(ctx, q, r.d.user.ID); err != nil || !r.d.user.IsPolicyAdmin {
		t.Fatalf("not a policy administrator: %v", err)
	}
	return r
}

// The custom OPA headers are secrets: stored encrypted, shown and audited
// as $encrypted$ per header, and kept when sent back so.
func TestPolicyCustomHeadersSecret(t *testing.T) {
	r := policyRig(t, "zz-policy-headers")
	d, q, ctx := r.d, r.db.Pool, context.Background()
	code, body := d.do("PATCH", "/api/v2/policy_settings/", map[string]any{"OPA_AUTH_CUSTOM_HEADERS": map[string]any{"X-Key": "s3cret"}})
	if code != 200 || strings.Contains(body, "s3cret") || !strings.Contains(body, `"X-Key":"$encrypted$"`) {
		t.Fatalf("set: %d %s", code, body)
	}
	var raw string
	if err := q.QueryRow(ctx, `SELECT value::text FROM ascender_policy_setting WHERE key = 'OPA_AUTH_CUSTOM_HEADERS'`).Scan(&raw); err != nil || strings.Contains(raw, "s3cret") || !strings.Contains(raw, "$encrypted$") {
		t.Fatalf("stored: %s %v", raw, err)
	}
	code, body = d.do("PATCH", "/api/v2/policy_settings/", map[string]any{"OPA_AUTH_CUSTOM_HEADERS": map[string]any{"X-Key": "$encrypted$", "X-Other": "1"}})
	if code != 200 || !strings.Contains(body, `"X-Other":"$encrypted$"`) {
		t.Fatalf("add: %d %s", code, body)
	}
	cfg, err := policy.LoadConfig(ctx, q, d.Cfg.SecretKey)
	if err != nil || cfg.OPA.Headers["X-Key"] != "s3cret" || cfg.OPA.Headers["X-Other"] != "1" {
		t.Fatalf("headers: %v %v", cfg.OPA.Headers, err)
	}
	var leaked bool
	_ = q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ascender_policy_audit WHERE changes::text LIKE '%s3cret%')
		OR EXISTS (SELECT 1 FROM main_activitystream WHERE changes LIKE '%s3cret%')`).Scan(&leaked)
	if leaked {
		t.Error("a header value reached the audit log or the activity stream")
	}
}
