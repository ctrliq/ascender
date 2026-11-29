package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ctrliq/ascender/internal/activity"
	"github.com/ctrliq/ascender/internal/auth"
	"github.com/ctrliq/ascender/internal/db"
	"github.com/ctrliq/ascender/internal/models"
	"github.com/ctrliq/ascender/internal/policy"
)

// Policy enforcement's resources (docs/policies.md). They exist only in
// this application. A policy administrator manages them and a policy
// auditor reads them; being a system administrator gives neither.

func init() {
	resourceRegistrars = append(resourceRegistrars, func(s *Server, mux *http.ServeMux) {
		s.route(mux, "/api/v2/policies/{$}", methodMap{"GET": s.policyList, "POST": s.policyCreate}, s.optionsFiltered("policies", policyOptionsAllow))
		s.route(mux, "/api/v2/policies/builder/{$}", methodMap{"GET": s.policyBuilder}, nil)
		s.route(mux, "/api/v2/policies/validate/{$}", methodMap{"POST": s.policyValidate}, nil)
		s.route(mux, "/api/v2/policies/test/{$}", methodMap{"POST": s.policyTest}, nil)
		s.route(mux, "/api/v2/policies/{id}/{$}", methodMap{"GET": s.policyDetail, "PUT": s.policyUpdate, "PATCH": s.policyUpdate, "DELETE": s.policyDelete}, s.optionsFiltered("policies", policyOptionsAllow))
		s.route(mux, "/api/v2/policies/{id}/versions/{$}", methodMap{"GET": s.policyVersions}, nil)
		s.route(mux, "/api/v2/policy_opa_paths/{$}", methodMap{"GET": s.opaPathList, "POST": s.opaPathCreate}, s.optionsFiltered("policy_opa_paths", policyOptionsAllow))
		s.route(mux, "/api/v2/policy_opa_paths/{id}/{$}", methodMap{"GET": s.opaPathDetail, "PUT": s.opaPathUpdate, "PATCH": s.opaPathUpdate, "DELETE": s.opaPathDelete}, s.optionsFiltered("policy_opa_paths", policyOptionsAllow))
		s.route(mux, "/api/v2/policy_settings/{$}", methodMap{"GET": s.policySettingsGet, "PUT": s.policySettingsUpdate, "PATCH": s.policySettingsUpdate}, nil)
		s.route(mux, "/api/v2/policy_settings/test_opa/{$}", methodMap{"POST": s.policyTestOPA}, nil)
		s.route(mux, "/api/v2/policy_decisions/{$}", methodMap{"GET": s.policyDecisionList}, s.optionsFor("policy_decisions"))
		s.route(mux, "/api/v2/policy_decisions/{id}/{$}", methodMap{"GET": s.policyDecisionDetail}, s.optionsFor("policy_decisions"))
		s.route(mux, "/api/v2/policy_audit/{$}", methodMap{"GET": s.policyAuditList}, s.optionsFor("policy_audit"))
		s.route(mux, "/api/v2/policy_scope_objects/{scope_type}/{$}", methodMap{"GET": s.policyScopeObjects}, nil)
	})
}

// policyOptionsAllow keeps POST, PUT and PATCH in OPTIONS for policy
// administrators only.
func policyOptionsAllow(r *http.Request, u *auth.User, method string) bool {
	return u != nil && u.IsPolicyAdmin && u.CanWrite()
}

// policyReader is a request from a policy administrator or auditor.
func policyReader(r *http.Request) (*auth.User, error) {
	u, err := RequireUser(r)
	if err != nil {
		return nil, err
	}
	if !u.CanReadPolicies() {
		return nil, ErrForbidden
	}
	return u, nil
}

// policyWriter is a writing request from a policy administrator.
func policyWriter(r *http.Request) (*auth.User, error) {
	u, err := RequireWrite(r)
	if err != nil {
		return nil, err
	}
	if !u.IsPolicyAdmin {
		return nil, ErrForbidden
	}
	return u, nil
}

// plainJSON turns a request value (OMaps, json.Numbers) into plain JSON
// values: maps, slices, float64.
func plainJSON(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

// scopeCollections are the API collections of the scope types.
var scopeCollections = map[string]string{
	policy.ScopeOrganization: "organizations", policy.ScopeInventory: "inventories", policy.ScopeProject: "projects",
	policy.ScopeJobTemplate: "job_templates", policy.ScopeWorkflowJobTemplate: "workflow_job_templates", policy.ScopeInventorySource: "inventory_sources",
}

func scopeChoices(withGlobal bool) [][2]string {
	labels := map[string]string{
		policy.ScopeGlobal: "Global", policy.ScopeOrganization: "Organization", policy.ScopeInventory: "Inventory", policy.ScopeProject: "Project",
		policy.ScopeJobTemplate: "Job Template", policy.ScopeWorkflowJobTemplate: "Workflow Job Template", policy.ScopeInventorySource: "Inventory Source",
	}
	var out [][2]string
	for _, st := range policy.ScopeTypes {
		if st == policy.ScopeGlobal && !withGlobal {
			continue
		}
		out = append(out, [2]string{st, labels[st]})
	}
	return out
}

var enforcementChoices = [][2]string{{policy.EnforceDeny, "Deny"}, {policy.EnforceWarn, "Warn"}, {policy.EnforceAudit, "Audit only"}}

// scopeObject renders a scope's summary, and whether its object exists.
func (s *Server) scopeObject(ctx context.Context, q db.Querier, scopeType string, id *int64) (*OMap, bool) {
	if scopeType == policy.ScopeGlobal || id == nil {
		return nil, scopeType == policy.ScopeGlobal
	}
	name, ok := policy.ScopeName(ctx, q, scopeType, *id)
	if !ok {
		return NewOMap().Set("id", *id).Set("type", scopeType).Set("name", "").Set("deleted", true), false
	}
	return NewOMap().Set("id", *id).Set("type", scopeType).Set("name", name), true
}

// scopeExists checks a scope object for a form.
func (s *Server) scopeExists(ctx context.Context, scopeType string) func(int64) bool {
	return func(id int64) bool {
		_, ok := policy.ScopeName(ctx, s.Q(), scopeType, id)
		return ok
	}
}

// ---------------------------------------------------------------- policies

var policyFields = &FieldSet{Model: "Policy", Fields: map[string]Field{
	"id": {SQL: "p.id", Kind: KindInt}, "name": {SQL: "p.name"}, "description": {SQL: "p.description"}, "enabled": {SQL: "p.enabled", Kind: KindBool},
	"enforcement": {SQL: "p.enforcement"}, "scope_type": {SQL: "p.scope_type"}, "scope_id": {SQL: "p.scope_id", Kind: KindInt},
	"version": {SQL: "p.version", Kind: KindInt}, "expression": {SQL: "p.expression"}, "message": {SQL: "p.message"},
	"created": {SQL: "p.created", Kind: KindDateTime}, "modified": {SQL: "p.modified", Kind: KindDateTime},
}, SearchFields: []string{"name", "description", "message"}}

func (s *Server) policyList(w http.ResponseWriter, r *http.Request) error {
	u, err := policyReader(r)
	if err != nil {
		return err
	}
	spec := ListSpec{Model: "Policy", From: "ascender_policy p", Columns: policy.Columns, PK: "p.id", Fields: policyFields, DefaultOrder: []string{"name"}}
	rows, count, page, err := runListOf(s, r, spec, nil, policy.ScanPolicy)
	if err != nil {
		return err
	}
	c := s.NewSerCtx(r, false)
	results := make([]any, 0, len(rows))
	for _, p := range rows {
		results = append(results, s.serializePolicy(c, u, p))
	}
	WriteJSON(w, 200, Paginate(r, page, count, results))
	return nil
}

func (s *Server) loadPolicy(r *http.Request) (*policy.Policy, error) {
	id, err := PathID(r)
	if err != nil {
		return nil, err
	}
	p, err := policy.Get(r.Context(), s.Q(), id)
	if db.IsNoRows(err) {
		return nil, NotFoundFor("Policy")
	}
	return p, err
}

func (s *Server) policyDetail(w http.ResponseWriter, r *http.Request) error {
	u, err := policyReader(r)
	if err != nil {
		return err
	}
	p, err := s.loadPolicy(r)
	if err != nil {
		return err
	}
	WriteJSON(w, 200, s.serializePolicy(s.NewSerCtx(r, true), u, p))
	return nil
}

func (s *Server) serializePolicy(c *SerCtx, u *auth.User, p *policy.Policy) *OMap {
	ctx := c.Ctx()
	related := NewOMap()
	setURL(related, "created_by", "users", p.CreatedByID)
	setURL(related, "modified_by", "users", p.ModifiedByID)
	related.Set("versions", SubURL("policies", p.ID, "versions"))
	related.Set("decisions", "/api/v2/policy_decisions/?policy="+fmt.Sprint(p.ID))
	scope, exists := s.scopeObject(ctx, s.Q(), p.ScopeType, p.ScopeID)
	if coll, ok := scopeCollections[p.ScopeType]; ok && exists {
		setURL(related, "scope", coll, p.ScopeID)
	}
	summary := NewOMap()
	if scope != nil {
		summary.Set("scope", scope)
	}
	c.putSummary(summary, "created_by", c.UserSummary, p.CreatedByID)
	c.putSummary(summary, "modified_by", c.UserSummary, p.ModifiedByID)
	edit := u.IsPolicyAdmin && u.CanWrite()
	summary.Set("user_capabilities", Caps("edit", edit, "delete", edit))
	o := Base(NewOMap(), p.ID, "policy", URLFor("policies", p.ID), related, summary, p.Created, p.Modified, p.Name, p.Description)
	var builder any
	if len(p.Builder) > 0 {
		_ = json.Unmarshal(p.Builder, &builder)
	}
	o.Set("enabled", p.Enabled).Set("enforcement", p.Enforcement).Set("scope_type", p.ScopeType).Set("scope_id", models.NullableID(p.ScopeID)).
		Set("scope_exists", exists).Set("job_types", p.JobTypes).Set("expression", p.Expression).Set("builder", builder).
		Set("message", p.Message).Set("version", p.Version)
	return o
}

// policyFromForm validates the policy fields onto p.
func (s *Server) policyFromForm(ctx context.Context, f *Form, p *policy.Policy) {
	p.Name = f.String("name", true, 512, p.Name)
	p.Description = f.String("description", false, 0, p.Description)
	p.Enabled = f.Bool("enabled", p.Enabled)
	p.Enforcement = f.Choice("enforcement", p.Enforcement, enforcementChoices, false)
	p.Message = f.String("message", false, 2048, p.Message)
	scopeType := f.Choice("scope_type", p.ScopeType, scopeChoices(true), false)
	if scopeType == policy.ScopeGlobal {
		p.ScopeType, p.ScopeID = scopeType, nil
	} else if !f.Errs.Has("scope_type") {
		cur := p.ScopeID
		if scopeType != p.ScopeType {
			cur = nil
		}
		id, set := f.ID("scope_id", cur, false, s.scopeExists(ctx, scopeType))
		if set {
			cur = id
		}
		if cur == nil && !f.Errs.Has("scope_id") {
			f.Errs.Add("scope_id", "Choose the object this policy applies to.")
		}
		p.ScopeType, p.ScopeID = scopeType, cur
	}
	if raw, ok := f.Raw("job_types"); ok {
		var types []string
		list, isList := plainJSON(raw).([]any)
		if raw != nil && !isList {
			f.Errs.Add("job_types", "Expected a list of items.")
		}
		for _, v := range list {
			t, _ := v.(string)
			if !slices.Contains(policy.JobTypes, t) {
				f.Errs.Add("job_types", fmt.Sprintf("\"%v\" is not a valid choice.", v))
				continue
			}
			if !slices.Contains(types, t) {
				types = append(types, t)
			}
		}
		if types == nil {
			types = []string{}
		}
		p.JobTypes = types
	}
	// The builder, when given, is what the expression is generated from;
	// an expression given alone is written by hand, and drops the builder.
	rawB, hasB := f.Raw("builder")
	if hasB && rawB != nil {
		b, _ := json.Marshal(plainJSON(rawB))
		n, err := policy.ParseBuilder(b)
		if err == nil {
			var expr string
			if expr, err = policy.ToCEL(n); err == nil {
				canon, _ := json.Marshal(n)
				p.Builder, p.Expression = canon, expr
			}
		}
		if err != nil {
			f.Errs.Add("builder", err.Error())
		}
	} else {
		if hasB {
			p.Builder = nil
		}
		if f.Has("expression") {
			p.Expression = f.String("expression", true, 0, p.Expression)
			p.Builder = nil
		} else if !f.Partial && p.Builder == nil {
			f.Errs.Add("expression", "This field is required.")
		}
	}
	if !f.Errs.Has("expression") && !f.Errs.Has("builder") && p.Expression != "" {
		if _, err := policy.Compile(p.Expression); err != nil {
			key := "expression"
			if p.Builder != nil {
				key = "builder"
			}
			f.Errs.Add(key, err.Error())
		}
	}
}

func (s *Server) policyNameTaken(ctx context.Context, name string, exclude int64) bool {
	var taken bool
	_ = s.Q().QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ascender_policy WHERE name = $1 AND id <> $2)`, name, exclude).Scan(&taken)
	return taken
}

// auditPolicy records a policy change in the policy audit log and the
// activity stream.
func (s *Server) auditPolicy(ctx context.Context, tx pgx.Tx, u *auth.User, action string, p *policy.Policy, changes map[string]any) error {
	id, ver := p.ID, p.Version
	var snap map[string]any
	if action != "delete" {
		snap = p.Snapshot()
	}
	if err := policy.RecordAudit(ctx, tx, policy.AuditEntry{ActorID: &u.ID, ActorUsername: u.Username, Action: action, ObjectType: "policy",
		ObjectID: &id, ObjectName: p.Name, Version: &ver, Changes: changes, Snapshot: snap}); err != nil {
		return err
	}
	return s.Activity.Record(ctx, tx, activity.Entry{Operation: action, Object1: "policy", Changes: changes, ActorID: &u.ID})
}

// snapshotDiff is {field: [before, after]} for the fields that changed;
// with no before, every field's value.
func snapshotDiff(before, after map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range after {
		if before == nil {
			out[k] = v
			continue
		}
		if !reflect.DeepEqual(plainJSON(before[k]), plainJSON(v)) {
			out[k] = []any{before[k], v}
		}
	}
	return out
}

func (s *Server) policyCreate(w http.ResponseWriter, r *http.Request) error {
	u, err := policyWriter(r)
	if err != nil {
		return err
	}
	body, err := ReadBody(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	p := &policy.Policy{Enabled: true, Enforcement: policy.EnforceDeny, ScopeType: policy.ScopeGlobal, JobTypes: []string{}, CreatedByID: &u.ID, ModifiedByID: &u.ID}
	f := NewForm(body, false)
	s.policyFromForm(ctx, f, p)
	if err := f.Err(); err != nil {
		return err
	}
	if s.policyNameTaken(ctx, p.Name, 0) {
		return FieldErrors{"name": {"Policy with this Name already exists."}}.Err()
	}
	err = s.DB.Tx(ctx, func(tx pgx.Tx) error {
		if err := policy.Insert(ctx, tx, p); err != nil {
			return err
		}
		return s.auditPolicy(ctx, tx, u, "create", p, snapshotDiff(nil, p.Snapshot()))
	})
	if err != nil {
		return err
	}
	w.Header().Set("Location", URLFor("policies", p.ID))
	WriteJSON(w, http.StatusCreated, s.serializePolicy(s.NewSerCtx(r, true), u, p))
	return nil
}

func (s *Server) policyUpdate(w http.ResponseWriter, r *http.Request) error {
	u, err := policyWriter(r)
	if err != nil {
		return err
	}
	body, err := ReadBody(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	// The change applies to the policy as it is when saved: a save that
	// finds it changed since it was read (another request's) reads it
	// again and applies the request to that, so that neither undoes the
	// other and the audit entry's changes are the ones this save made.
	for attempt := 0; ; attempt++ {
		p, err := s.loadPolicy(r)
		if err != nil {
			return err
		}
		before := p.Snapshot()
		f := NewForm(body, r.Method == http.MethodPatch)
		s.policyFromForm(ctx, f, p)
		if err := f.Err(); err != nil {
			return err
		}
		if s.policyNameTaken(ctx, p.Name, p.ID) {
			return FieldErrors{"name": {"Policy with this Name already exists."}}.Err()
		}
		changes := snapshotDiff(before, p.Snapshot())
		delete(changes, "version")
		if len(changes) > 0 {
			p.ModifiedByID = &u.ID
			err = s.DB.Tx(ctx, func(tx pgx.Tx) error {
				if err := policy.Update(ctx, tx, p); err != nil {
					return err
				}
				changes["version"] = []any{p.Version - 1, p.Version}
				return s.auditPolicy(ctx, tx, u, "update", p, changes)
			})
			if db.IsNoRows(err) && attempt < 4 {
				continue
			}
			if db.IsNoRows(err) {
				return Detail(http.StatusConflict, "The policy is being changed by another request; try again.")
			}
			if err != nil {
				return err
			}
		}
		WriteJSON(w, 200, s.serializePolicy(s.NewSerCtx(r, true), u, p))
		return nil
	}
}

func (s *Server) policyDelete(w http.ResponseWriter, r *http.Request) error {
	u, err := policyWriter(r)
	if err != nil {
		return err
	}
	p, err := s.loadPolicy(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	err = s.DB.Tx(ctx, func(tx pgx.Tx) error {
		// The snapshot is of the row deleted, whatever changed it since
		// it was read.
		deleted, err := policy.ScanPolicy(tx.QueryRow(ctx, `DELETE FROM ascender_policy p WHERE p.id = $1 RETURNING `+policy.Columns, p.ID))
		if db.IsNoRows(err) {
			return NotFoundFor("Policy")
		}
		if err != nil {
			return err
		}
		p = deleted
		// The deleted policy's last version stays in its snapshot.
		id, ver := p.ID, p.Version
		if err := policy.RecordAudit(ctx, tx, policy.AuditEntry{ActorID: &u.ID, ActorUsername: u.Username, Action: "delete", ObjectType: "policy",
			ObjectID: &id, ObjectName: p.Name, Version: &ver, Snapshot: p.Snapshot()}); err != nil {
			return err
		}
		return s.Activity.Record(ctx, tx, activity.Entry{Operation: "delete", Object1: "policy", Changes: map[string]any{"name": p.Name, "id": p.ID}, ActorID: &u.ID})
	})
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// policyVersions lists the policy's audit entries, newest first: each
// holds the policy as it was saved.
func (s *Server) policyVersions(w http.ResponseWriter, r *http.Request) error {
	if _, err := policyReader(r); err != nil {
		return err
	}
	id, err := PathID(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	q.Set("object_type", "policy")
	q.Set("object_id", fmt.Sprint(id))
	r2 := r.Clone(r.Context())
	r2.URL.RawQuery = q.Encode()
	return s.policyAuditListWith(w, r2)
}

// policyBuilder describes the condition builder: its fields, their
// operators, and the choices of a policy's other fields.
func (s *Server) policyBuilder(w http.ResponseWriter, r *http.Request) error {
	if _, err := policyReader(r); err != nil {
		return err
	}
	pairs := func(c [][2]string) []any {
		out := make([]any, 0, len(c))
		for _, x := range c {
			out = append(out, []string{x[0], x[1]})
		}
		return out
	}
	WriteJSON(w, 200, NewOMap().Set("fields", policy.Fields).Set("operators", policy.Operators).
		Set("scope_types", pairs(scopeChoices(true))).Set("enforcements", pairs(enforcementChoices)).Set("job_types", policy.JobTypes))
	return nil
}

// policyExpressionFrom reads builder or expression from a request body:
// the expression either stands for.
func policyExpressionFrom(body *OMap) (string, error) {
	if raw, ok := body.Get("builder"); ok && raw != nil {
		b, _ := json.Marshal(plainJSON(raw))
		n, err := policy.ParseBuilder(b)
		if err != nil {
			return "", err
		}
		return policy.ToCEL(n)
	}
	v, _ := body.Get("expression")
	expr, _ := v.(string)
	if expr == "" {
		return "", fmt.Errorf("An expression is required.")
	}
	return expr, nil
}

// policyValidate compiles a builder tree or an expression.
func (s *Server) policyValidate(w http.ResponseWriter, r *http.Request) error {
	if _, err := policyReader(r); err != nil {
		return err
	}
	body, err := ReadBody(r)
	if err != nil {
		return err
	}
	expr, err := policyExpressionFrom(body)
	if err == nil {
		_, err = policy.Compile(expr)
	}
	out := NewOMap().Set("valid", err == nil).Set("expression", expr)
	if err != nil {
		out.Set("error", err.Error())
	}
	WriteJSON(w, 200, out)
	return nil
}

// policyTest runs a builder tree or expression on the document of a job
// (job) or of a recorded decision (decision), recording nothing.
func (s *Server) policyTest(w http.ResponseWriter, r *http.Request) error {
	if _, err := policyReader(r); err != nil {
		return err
	}
	body, err := ReadBody(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	expr, exprErr := policyExpressionFrom(body)
	now := time.Now()
	var input map[string]any
	idOf := func(k string) int64 {
		v, _ := body.Get(k)
		switch t := v.(type) {
		case json.Number:
			n, _ := t.Int64()
			return n
		case string:
			var n int64
			fmt.Sscan(t, &n)
			return n
		}
		return 0
	}
	if id := idOf("decision"); id > 0 {
		var raw []byte
		var created time.Time
		if err := s.Q().QueryRow(ctx, `SELECT input, created FROM ascender_policy_decision WHERE id = $1`, id).Scan(&raw, &created); err != nil {
			return FieldErrors{"decision": {"No such policy decision."}}.Err()
		}
		_ = json.Unmarshal(raw, &input)
		now = created
	} else if id := idOf("job"); id > 0 {
		in, _, err := policy.BuildInput(ctx, s.Q(), id, now)
		if err != nil {
			return FieldErrors{"job": {"No such job, or one policies do not cover."}}.Err()
		}
		input = in
	} else {
		return FieldErrors{"job": {"Give a job or a policy decision to test against."}}.Err()
	}
	out := NewOMap().Set("expression", expr)
	if exprErr != nil {
		out.Set("violated", nil).Set("error", exprErr.Error())
	} else if violated, err := policy.TestExpression(ctx, expr, input, now); err != nil {
		out.Set("violated", nil).Set("error", err.Error())
	} else {
		out.Set("violated", violated)
	}
	out.Set("input", input)
	WriteJSON(w, 200, out)
	return nil
}

// ---------------------------------------------------------------- OPA paths

var opaPathFields = &FieldSet{Model: "OPA query path", Fields: map[string]Field{
	"id": {SQL: "op.id", Kind: KindInt}, "resource_type": {SQL: "op.resource_type"}, "resource_id": {SQL: "op.resource_id", Kind: KindInt},
	"query_path": {SQL: "op.query_path"}, "created": {SQL: "op.created", Kind: KindDateTime}, "modified": {SQL: "op.modified", Kind: KindDateTime},
}, SearchFields: []string{"query_path"}}

func (s *Server) opaPathList(w http.ResponseWriter, r *http.Request) error {
	u, err := policyReader(r)
	if err != nil {
		return err
	}
	spec := ListSpec{Model: "OPA query path", From: "ascender_policy_opa_path op", Columns: policy.OPAPathColumns, PK: "op.id", Fields: opaPathFields, DefaultOrder: []string{"resource_type", "resource_id"}}
	rows, count, page, err := runListOf(s, r, spec, nil, policy.ScanOPAPath)
	if err != nil {
		return err
	}
	c := s.NewSerCtx(r, false)
	results := make([]any, 0, len(rows))
	for _, o := range rows {
		results = append(results, s.serializeOPAPath(c, u, o))
	}
	WriteJSON(w, 200, Paginate(r, page, count, results))
	return nil
}

func (s *Server) loadOPAPath(r *http.Request) (*policy.OPAPath, error) {
	id, err := PathID(r)
	if err != nil {
		return nil, err
	}
	o, err := policy.ScanOPAPath(s.Q().QueryRow(r.Context(), `SELECT `+policy.OPAPathColumns+` FROM ascender_policy_opa_path op WHERE op.id = $1`, id))
	if db.IsNoRows(err) {
		return nil, NotFoundFor("OPA query path")
	}
	return o, err
}

func (s *Server) serializeOPAPath(c *SerCtx, u *auth.User, o *policy.OPAPath) *OMap {
	related := NewOMap()
	setURL(related, "created_by", "users", o.CreatedByID)
	setURL(related, "modified_by", "users", o.ModifiedByID)
	rid := o.ResourceID
	res, exists := s.scopeObject(c.Ctx(), s.Q(), o.ResourceType, &rid)
	if exists {
		setURL(related, "resource", scopeCollections[o.ResourceType], &rid)
	}
	summary := NewOMap()
	if res != nil {
		summary.Set("resource", res)
	}
	c.putSummary(summary, "created_by", c.UserSummary, o.CreatedByID)
	c.putSummary(summary, "modified_by", c.UserSummary, o.ModifiedByID)
	edit := u.IsPolicyAdmin && u.CanWrite()
	summary.Set("user_capabilities", Caps("edit", edit, "delete", edit))
	return NewOMap().Set("id", o.ID).Set("type", "policy_opa_path").Set("url", URLFor("policy_opa_paths", o.ID)).Set("related", related).
		Set("summary_fields", summary).Set("created", models.FormatTime(o.Created)).Set("modified", models.FormatTime(o.Modified)).
		Set("resource_type", o.ResourceType).Set("resource_id", o.ResourceID).Set("resource_exists", exists).Set("query_path", o.QueryPath)
}

func (s *Server) opaPathFromForm(ctx context.Context, f *Form, o *policy.OPAPath) {
	rt := f.Choice("resource_type", o.ResourceType, scopeChoices(false), true)
	if !f.Errs.Has("resource_type") {
		var cur *int64
		if rt == o.ResourceType && o.ResourceID != 0 {
			cur = &o.ResourceID
		}
		id, set := f.ID("resource_id", cur, true, s.scopeExists(ctx, rt))
		if set {
			cur = id
		}
		if cur != nil {
			o.ResourceID = *cur
		}
		o.ResourceType = rt
	}
	o.QueryPath = f.String("query_path", true, 512, o.QueryPath)
	if !f.Errs.Has("query_path") {
		if err := policy.ValidateQueryPath(o.QueryPath); err != nil {
			f.Errs.Add("query_path", err.Error())
		}
	}
}

func (s *Server) opaPathTaken(ctx context.Context, o *policy.OPAPath) bool {
	var taken bool
	_ = s.Q().QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ascender_policy_opa_path WHERE resource_type = $1 AND resource_id = $2 AND id <> $3)`, o.ResourceType, o.ResourceID, o.ID).Scan(&taken)
	return taken
}

func (s *Server) auditOPAPath(ctx context.Context, tx pgx.Tx, u *auth.User, action string, o *policy.OPAPath, changes map[string]any) error {
	id := o.ID
	name := fmt.Sprintf("%s %d", o.ResourceType, o.ResourceID)
	if err := policy.RecordAudit(ctx, tx, policy.AuditEntry{ActorID: &u.ID, ActorUsername: u.Username, Action: action, ObjectType: "opa_path",
		ObjectID: &id, ObjectName: name, Changes: changes}); err != nil {
		return err
	}
	return s.Activity.Record(ctx, tx, activity.Entry{Operation: action, Object1: "policy_opa_path", Changes: changes, ActorID: &u.ID})
}

func opaPathMap(o *policy.OPAPath) map[string]any {
	return map[string]any{"resource_type": o.ResourceType, "resource_id": o.ResourceID, "query_path": o.QueryPath}
}

func (s *Server) opaPathCreate(w http.ResponseWriter, r *http.Request) error {
	u, err := policyWriter(r)
	if err != nil {
		return err
	}
	body, err := ReadBody(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	o := &policy.OPAPath{CreatedByID: &u.ID, ModifiedByID: &u.ID}
	f := NewForm(body, false)
	s.opaPathFromForm(ctx, f, o)
	if err := f.Err(); err != nil {
		return err
	}
	if s.opaPathTaken(ctx, o) {
		return FieldErrors{"resource_id": {"This object already has a query path."}}.Err()
	}
	err = s.DB.Tx(ctx, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO ascender_policy_opa_path (created, modified, created_by_id, modified_by_id, resource_type, resource_id, query_path)
			VALUES (now(), now(), $1, $1, $2, $3, $4) RETURNING id, created, modified`, u.ID, o.ResourceType, o.ResourceID, o.QueryPath).Scan(&o.ID, &o.Created, &o.Modified); err != nil {
			return err
		}
		return s.auditOPAPath(ctx, tx, u, "create", o, snapshotDiff(nil, opaPathMap(o)))
	})
	if err != nil {
		return err
	}
	w.Header().Set("Location", URLFor("policy_opa_paths", o.ID))
	WriteJSON(w, http.StatusCreated, s.serializeOPAPath(s.NewSerCtx(r, true), u, o))
	return nil
}

func (s *Server) opaPathDetail(w http.ResponseWriter, r *http.Request) error {
	u, err := policyReader(r)
	if err != nil {
		return err
	}
	o, err := s.loadOPAPath(r)
	if err != nil {
		return err
	}
	WriteJSON(w, 200, s.serializeOPAPath(s.NewSerCtx(r, true), u, o))
	return nil
}

func (s *Server) opaPathUpdate(w http.ResponseWriter, r *http.Request) error {
	u, err := policyWriter(r)
	if err != nil {
		return err
	}
	o, err := s.loadOPAPath(r)
	if err != nil {
		return err
	}
	body, err := ReadBody(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	before := opaPathMap(o)
	f := NewForm(body, r.Method == http.MethodPatch)
	s.opaPathFromForm(ctx, f, o)
	if err := f.Err(); err != nil {
		return err
	}
	if s.opaPathTaken(ctx, o) {
		return FieldErrors{"resource_id": {"This object already has a query path."}}.Err()
	}
	if changes := snapshotDiff(before, opaPathMap(o)); len(changes) > 0 {
		err = s.DB.Tx(ctx, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `UPDATE ascender_policy_opa_path SET modified = now(), modified_by_id = $2, resource_type = $3, resource_id = $4, query_path = $5
				WHERE id = $1 RETURNING modified`, o.ID, u.ID, o.ResourceType, o.ResourceID, o.QueryPath).Scan(&o.Modified); err != nil {
				return err
			}
			o.ModifiedByID = &u.ID
			return s.auditOPAPath(ctx, tx, u, "update", o, changes)
		})
		if err != nil {
			return err
		}
	}
	WriteJSON(w, 200, s.serializeOPAPath(s.NewSerCtx(r, true), u, o))
	return nil
}

func (s *Server) opaPathDelete(w http.ResponseWriter, r *http.Request) error {
	u, err := policyWriter(r)
	if err != nil {
		return err
	}
	o, err := s.loadOPAPath(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	err = s.DB.Tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM ascender_policy_opa_path WHERE id = $1`, o.ID); err != nil {
			return err
		}
		return s.auditOPAPath(ctx, tx, u, "delete", o, opaPathMap(o))
	})
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// ---------------------------------------------------------------- settings

// policySettingsObject renders the settings, secrets as $encrypted$ when
// set.
func (s *Server) policySettingsObject(ctx context.Context) (*OMap, error) {
	vals, set, err := policy.LoadValues(ctx, s.Q(), s.Cfg.SecretKey)
	if err != nil {
		return nil, err
	}
	o := NewOMap()
	for _, st := range policy.Settings {
		v := vals[st.Key]
		if st.Secret {
			if set[st.Key] {
				v = policy.RedactSetting(st, v)
			} else if st.Type != "object" {
				v = ""
			}
		}
		o.Set(st.Key, v)
	}
	return o, nil
}

func (s *Server) policySettingsGet(w http.ResponseWriter, r *http.Request) error {
	if _, err := policyReader(r); err != nil {
		return err
	}
	o, err := s.policySettingsObject(r.Context())
	if err != nil {
		return err
	}
	WriteJSON(w, 200, o)
	return nil
}

// policySettingsFromBody validates the settings a body changes: key ->
// value, nil meaning reset to the default. A secret sent back as
// $encrypted$ keeps its stored value and is left out.
func policySettingsFromBody(body *OMap, put bool) (map[string]any, FieldErrors) {
	errs := FieldErrors{}
	out := map[string]any{}
	for _, k := range body.Keys() {
		if _, ok := policy.SettingByKey(k); !ok {
			errs.Add(k, "Unknown setting.")
		}
	}
	for _, st := range policy.Settings {
		raw, ok := body.Get(st.Key)
		if !ok {
			if put {
				out[st.Key] = nil
			}
			continue
		}
		v := plainJSON(raw)
		if st.Secret && v == "$encrypted$" {
			continue
		}
		if v == nil {
			out[st.Key] = nil
			continue
		}
		nv, err := policy.ValidateSetting(st.Key, v)
		if err != nil {
			errs.Add(st.Key, err.Error())
			continue
		}
		out[st.Key] = nv
	}
	return out, errs
}

func (s *Server) policySettingsUpdate(w http.ResponseWriter, r *http.Request) error {
	u, err := policyWriter(r)
	if err != nil {
		return err
	}
	body, err := ReadBody(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	changes, errs := policySettingsFromBody(body, r.Method == http.MethodPut)
	if len(errs) > 0 {
		return errs.Err()
	}
	before, _, err := policy.LoadValues(ctx, s.Q(), s.Cfg.SecretKey)
	if err != nil {
		return err
	}
	err = s.DB.Tx(ctx, func(tx pgx.Tx) error {
		for _, st := range policy.Settings {
			v, ok := changes[st.Key]
			if !ok {
				continue
			}
			v = policy.KeepEncrypted(st, v, before[st.Key])
			after := v
			if v == nil {
				after = st.Default
			}
			if reflect.DeepEqual(plainJSON(before[st.Key]), plainJSON(after)) {
				continue
			}
			if v == nil {
				if err := policy.ResetSetting(ctx, tx, st.Key); err != nil {
					return err
				}
			} else if err := policy.WriteSetting(ctx, tx, s.Cfg.SecretKey, st.Key, v, &u.ID); err != nil {
				return err
			}
			shownBefore, shownAfter := before[st.Key], after
			if st.Secret {
				shownBefore, shownAfter = "$encrypted$", "$encrypted$"
				if st.Type == "object" {
					shownBefore, shownAfter = policy.RedactSetting(st, before[st.Key]), policy.RedactSetting(st, after)
				}
			}
			diff := map[string]any{st.Key: []any{shownBefore, shownAfter}}
			if err := policy.RecordAudit(ctx, tx, policy.AuditEntry{ActorID: &u.ID, ActorUsername: u.Username, Action: "update", ObjectType: "setting",
				ObjectName: st.Key, Changes: diff}); err != nil {
				return err
			}
			if err := s.Activity.Record(ctx, tx, activity.Entry{Operation: "update", Object1: "setting", Changes: diff, ActorID: &u.ID,
				Setting: map[string]any{"name": st.Key, "category": "Policy"}}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	o, err := s.policySettingsObject(ctx)
	if err != nil {
		return err
	}
	WriteJSON(w, 200, o)
	return nil
}

// policyTestOPA checks the OPA connection with the stored settings, or
// with the values the body gives (unsaved changes on the settings form).
func (s *Server) policyTestOPA(w http.ResponseWriter, r *http.Request) error {
	if _, err := policyWriter(r); err != nil {
		return err
	}
	body, err := ReadBody(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	vals, _, err := policy.LoadValues(ctx, s.Q(), s.Cfg.SecretKey)
	if err != nil {
		return err
	}
	changes, errs := policySettingsFromBody(body, false)
	if len(errs) > 0 {
		return errs.Err()
	}
	for k, v := range changes {
		st, _ := policy.SettingByKey(k)
		if v == nil {
			v = st.Default
		}
		vals[k] = policy.KeepEncrypted(*st, v, vals[k])
	}
	cfg := policy.ConfigFrom(vals)
	path := cfg.OPA.DefaultPath
	if p, ok := body.Get("query_path"); ok {
		path, _ = p.(string)
	}
	tctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out := NewOMap()
	if err := policy.TestOPA(tctx, cfg.OPA, path); err != nil {
		out.Set("success", false).Set("error", err.Error())
	} else {
		out.Set("success", true)
	}
	WriteJSON(w, 200, out)
	return nil
}

// ---------------------------------------------------------------- decisions

var policyDecisionFields = &FieldSet{Model: "Policy decision", Fields: map[string]Field{
	"id": {SQL: "d.id", Kind: KindInt}, "created": {SQL: "d.created", Kind: KindDateTime}, "stage": {SQL: "d.stage"}, "mode": {SQL: "d.mode"},
	"result": {SQL: "d.result"}, "fail_open": {SQL: "d.fail_open", Kind: KindBool}, "unified_job": {SQL: "d.unified_job_id", Kind: KindInt},
	"job_type": {SQL: "d.job_type"}, "job_name": {SQL: "d.job_name"}, "unified_job_template": {SQL: "d.unified_job_template_id", Kind: KindInt},
	"user": {SQL: "d.user_id", Kind: KindInt}, "username": {SQL: "d.username"}, "duration_ms": {SQL: "d.duration_ms", Kind: KindInt},
}, SearchFields: []string{"job_name", "username"}}

const policyDecisionColumns = `d.id, d.created, d.stage, d.mode, d.result, d.fail_open, d.unified_job_id, d.job_type, d.job_name, d.unified_job_template_id,
	d.user_id, d.username, d.duration_ms, d.input, d.evaluations, d.violations, d.warnings, d.errors`

type policyDecisionRow struct {
	ID                                    int64
	Created                               time.Time
	Stage, Mode, Result, JobType, JobName string
	FailOpen                              bool
	JobID, TemplateID, UserID             *int64
	Username                              string
	DurationMs                            int64
	Input, Evaluations, Violations, Warns []byte
	Errors                                []byte
}

func scanPolicyDecision(row pgx.Row) (*policyDecisionRow, error) {
	d := &policyDecisionRow{}
	err := row.Scan(&d.ID, &d.Created, &d.Stage, &d.Mode, &d.Result, &d.FailOpen, &d.JobID, &d.JobType, &d.JobName, &d.TemplateID,
		&d.UserID, &d.Username, &d.DurationMs, &d.Input, &d.Evaluations, &d.Violations, &d.Warns, &d.Errors)
	return d, err
}

// jobCollections are the API collections of the job types.
var jobCollections = map[string]string{
	policy.TypeJob: "jobs", policy.TypeProjectUpdate: "project_updates", policy.TypeInventoryUpdate: "inventory_updates",
	policy.TypeAdHocCommand: "ad_hoc_commands", policy.TypeSystemJob: "system_jobs", policy.TypeWorkflowJob: "workflow_jobs",
}

func policyJSON(b []byte) any {
	var v any
	if len(b) == 0 || json.Unmarshal(b, &v) != nil {
		return nil
	}
	return v
}

func (s *Server) serializePolicyDecision(ctx context.Context, d *policyDecisionRow, detail bool) *OMap {
	related := NewOMap()
	if coll, ok := jobCollections[d.JobType]; ok && d.JobID != nil {
		var exists bool
		_ = s.Q().QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM main_unifiedjob WHERE id = $1)`, *d.JobID).Scan(&exists)
		if exists {
			setURL(related, "unified_job", coll, d.JobID)
		}
	}
	setURL(related, "user", "users", d.UserID)
	o := NewOMap().Set("id", d.ID).Set("type", "policy_decision").Set("url", URLFor("policy_decisions", d.ID)).Set("related", related).
		Set("created", models.FormatTime(d.Created)).Set("stage", d.Stage).Set("mode", d.Mode).Set("result", d.Result).Set("fail_open", d.FailOpen).
		Set("unified_job", models.NullableID(d.JobID)).Set("job_type", d.JobType).Set("job_name", d.JobName).
		Set("unified_job_template", models.NullableID(d.TemplateID)).Set("user", models.NullableID(d.UserID)).Set("username", d.Username).
		Set("duration_ms", d.DurationMs).Set("violations", policyJSON(d.Violations)).Set("warnings", policyJSON(d.Warns)).Set("errors", policyJSON(d.Errors)).
		Set("evaluations", policyJSON(d.Evaluations))
	if detail {
		o.Set("input", policyJSON(d.Input))
	}
	return o
}

// withoutParam returns the request with a query parameter removed, for a
// filter the field set does not express.
func withoutParam(r *http.Request, key string) (*http.Request, string) {
	q := r.URL.Query()
	v := q.Get(key)
	if !q.Has(key) {
		return r, ""
	}
	q.Del(key)
	r2 := r.Clone(r.Context())
	u := *r.URL
	u.RawQuery = q.Encode()
	r2.URL = &u
	return r2, v
}

func (s *Server) policyDecisionList(w http.ResponseWriter, r *http.Request) error {
	if _, err := policyReader(r); err != nil {
		return err
	}
	// ?policy=<id>: the decisions that evaluated the policy. The field set
	// does not know it, so the list reads the request without it; the
	// page links are made from the request as sent, and keep it.
	listReq, policyID := withoutParam(r, "policy")
	var extra func(q *Query)
	if policyID != "" {
		var id int64
		if _, err := fmt.Sscan(policyID, &id); err != nil {
			return BadRequest("policy must be a policy id.")
		}
		extra = func(q *Query) {
			q.And(`d.evaluations @> ` + q.Arg(fmt.Sprintf(`[{"policy_id": %d}]`, id)) + `::jsonb`)
		}
	}
	spec := ListSpec{Model: "Policy decision", From: "ascender_policy_decision d", Columns: policyDecisionColumns, PK: "d.id", Fields: policyDecisionFields, DefaultOrder: []string{"-id"}}
	rows, count, page, err := runListOf(s, listReq, spec, extra, scanPolicyDecision)
	if err != nil {
		return err
	}
	results := make([]any, 0, len(rows))
	for _, d := range rows {
		results = append(results, s.serializePolicyDecision(r.Context(), d, false))
	}
	WriteJSON(w, 200, Paginate(r, page, count, results))
	return nil
}

func (s *Server) policyDecisionDetail(w http.ResponseWriter, r *http.Request) error {
	if _, err := policyReader(r); err != nil {
		return err
	}
	id, err := PathID(r)
	if err != nil {
		return err
	}
	d, err := scanPolicyDecision(s.Q().QueryRow(r.Context(), `SELECT `+policyDecisionColumns+` FROM ascender_policy_decision d WHERE d.id = $1`, id))
	if db.IsNoRows(err) {
		return NotFoundFor("Policy decision")
	}
	if err != nil {
		return err
	}
	WriteJSON(w, 200, s.serializePolicyDecision(r.Context(), d, true))
	return nil
}

// ---------------------------------------------------------------- audit

var policyAuditFields = &FieldSet{Model: "Policy audit entry", Fields: map[string]Field{
	"id": {SQL: "a.id", Kind: KindInt}, "created": {SQL: "a.created", Kind: KindDateTime}, "actor": {SQL: "a.actor_id", Kind: KindInt},
	"actor_username": {SQL: "a.actor_username"}, "action": {SQL: "a.action"}, "object_type": {SQL: "a.object_type"},
	"object_id": {SQL: "a.object_id", Kind: KindInt}, "object_name": {SQL: "a.object_name"}, "version": {SQL: "a.version", Kind: KindInt},
}, SearchFields: []string{"object_name", "actor_username"}}

type policyAuditRow struct {
	ID                                      int64
	Created                                 time.Time
	ActorID, ObjectID, Version              *int64
	ActorUsername, Action, ObjectType, Name string
	Changes, Snapshot                       []byte
}

func scanPolicyAudit(row pgx.Row) (*policyAuditRow, error) {
	a := &policyAuditRow{}
	err := row.Scan(&a.ID, &a.Created, &a.ActorID, &a.ActorUsername, &a.Action, &a.ObjectType, &a.ObjectID, &a.Name, &a.Version, &a.Changes, &a.Snapshot)
	return a, err
}

func (s *Server) policyAuditList(w http.ResponseWriter, r *http.Request) error {
	if _, err := policyReader(r); err != nil {
		return err
	}
	return s.policyAuditListWith(w, r)
}

func (s *Server) policyAuditListWith(w http.ResponseWriter, r *http.Request) error {
	spec := ListSpec{Model: "Policy audit entry", From: "ascender_policy_audit a",
		Columns: `a.id, a.created, a.actor_id, a.actor_username, a.action, a.object_type, a.object_id, a.object_name, a.version, a.changes, a.snapshot`,
		PK:      "a.id", Fields: policyAuditFields, DefaultOrder: []string{"-id"}}
	rows, count, page, err := runListOf(s, r, spec, nil, scanPolicyAudit)
	if err != nil {
		return err
	}
	results := make([]any, 0, len(rows))
	for _, a := range rows {
		related := NewOMap()
		setURL(related, "actor", "users", a.ActorID)
		if a.ObjectType == "policy" && a.ObjectID != nil && a.Action != "delete" {
			setURL(related, "policy", "policies", a.ObjectID)
		}
		results = append(results, NewOMap().Set("id", a.ID).Set("type", "policy_audit_entry").Set("related", related).
			Set("created", models.FormatTime(a.Created)).Set("actor", models.NullableID(a.ActorID)).Set("actor_username", a.ActorUsername).
			Set("action", a.Action).Set("object_type", a.ObjectType).Set("object_id", models.NullableID(a.ObjectID)).Set("object_name", a.Name).
			Set("version", models.NullableID(a.Version)).Set("changes", policyJSON(a.Changes)).Set("snapshot", policyJSON(a.Snapshot)))
	}
	WriteJSON(w, 200, Paginate(r, page, count, results))
	return nil
}

// auditPolicyRole records a grant or revocation of a policy role, in the
// transaction that made it.
func (s *Server) auditPolicyRole(ctx context.Context, tx pgx.Tx, actor *auth.User, rr *roleRow, userID int64, add bool) error {
	action := "revoke"
	if add {
		action = "grant"
	}
	var username string
	_ = tx.QueryRow(ctx, `SELECT username FROM auth_user WHERE id = $1`, userID).Scan(&username)
	e := policy.AuditEntry{Action: action, ObjectType: "role", ObjectName: *rr.SingletonName,
		Changes: map[string]any{"role": *rr.SingletonName, "user": userID, "username": username}}
	if actor != nil {
		e.ActorID, e.ActorUsername = &actor.ID, actor.Username
	}
	return policy.RecordAudit(ctx, tx, e)
}

// policyScopeObjectFields filter and order the objects a scope can name.
var policyScopeObjectFields = &FieldSet{Model: "Policy scope object", Fields: map[string]Field{
	"id": {SQL: "o.id", Kind: KindInt}, "name": {SQL: "o.name"},
}, SearchFields: []string{"name"}}

// policyScopeObjects lists the objects of a scope type, id and name, for
// the policy and OPA path forms' pickers: a policy administrator chooses
// scopes whatever else they may read, as the API accepts any object, so
// the pickers do not go through the objects' own (role-filtered) lists.
func (s *Server) policyScopeObjects(w http.ResponseWriter, r *http.Request) error {
	if _, err := policyReader(r); err != nil {
		return err
	}
	st := r.PathValue("scope_type")
	t, ok := policy.ScopeTables[st]
	if !ok {
		return NotFoundFor("scope type")
	}
	from := "(SELECT id, name FROM " + t.Table + ") o"
	if t.IDCol != "id" {
		from = "(SELECT x." + t.IDCol + " AS id, u.name FROM " + t.Table + " x JOIN main_unifiedjobtemplate u ON u.id = x." + t.IDCol + ") o"
	}
	spec := ListSpec{Model: "Policy scope object", From: from, Columns: "o.id, o.name", PK: "o.id", Fields: policyScopeObjectFields, DefaultOrder: []string{"name"}}
	rows, count, page, err := runListOf(s, r, spec, nil, func(row pgx.Row) (*OMap, error) {
		var id int64
		var name string
		if err := row.Scan(&id, &name); err != nil {
			return nil, err
		}
		return NewOMap().Set("id", id).Set("type", st).Set("name", name), nil
	})
	if err != nil {
		return err
	}
	results := make([]any, 0, len(rows))
	for _, o := range rows {
		results = append(results, o)
	}
	WriteJSON(w, 200, Paginate(r, page, count, results))
	return nil
}
