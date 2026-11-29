package web

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	"github.com/ctrliq/ascender/internal/policy"
)

// Policy enforcement's pages (docs/policies.md): the policies of the
// internal engine, the decisions, and the settings with the OPA query
// paths and the audit log. Policy administrators and auditors see them;
// a system administrator does not, unless granted one of those roles.

func (u *UI) registerPolicies(mux *http.ServeMux) {
	mux.HandleFunc("/policies", u.protected(u.policyList))
	mux.HandleFunc("/policies/{$}", u.protected(u.policyList))
	mux.HandleFunc("/policies/add", u.protected(u.policyAdd))
	mux.HandleFunc("/policies/{id}", u.protected(toDetails))
	mux.HandleFunc("/policies/{id}/details", u.protected(u.policyTab))
	mux.HandleFunc("/policies/{id}/versions", u.protected(u.policyTab))
	mux.HandleFunc("/policies/{id}/decisions", u.protected(u.policyTab))
	mux.HandleFunc("/policies/{id}/edit", u.protected(u.policyEdit))
	mux.HandleFunc("/policy_decisions", u.protected(u.policyDecisionList))
	mux.HandleFunc("/policy_decisions/{$}", u.protected(u.policyDecisionList))
	mux.HandleFunc("/policy_decisions/{id}", u.protected(u.policyDecisionDetail))
	mux.HandleFunc("/policy_settings", u.protected(u.policySettingsRedirect))
	mux.HandleFunc("/policy_settings/{$}", u.protected(u.policySettingsRedirect))
	mux.HandleFunc("/policy_settings/details", u.protected(u.policySettingsTab))
	mux.HandleFunc("/policy_settings/opa_paths", u.protected(u.policySettingsTab))
	mux.HandleFunc("/policy_settings/audit", u.protected(u.policySettingsTab))
	mux.HandleFunc("/policy_settings/edit", u.protected(u.policySettingsEdit))
	mux.HandleFunc("/policy_settings/opa_paths/add", u.protected(u.opaPathAdd))
	mux.HandleFunc("/policy_settings/opa_paths/{id}/edit", u.protected(u.opaPathEdit))
}

// policyAllowed answers a page a user without a policy role asks for
// with a 404, as the old UI's routes did for pages a user may not see.
func (u *UI) policyAllowed(w http.ResponseWriter, r *http.Request, uc *userContext, write bool) bool {
	if uc.User.CanReadPolicies() && (!write || uc.User.IsPolicyAdmin) {
		return true
	}
	u.notFound(w, r, uc)
	return false
}

var (
	policyEnforcementLabels = map[string]string{policy.EnforceDeny: "Deny", policy.EnforceWarn: "Warn", policy.EnforceAudit: "Audit only"}
	policyScopeLabels       = map[string]string{
		policy.ScopeGlobal: "Global", policy.ScopeOrganization: "Organization", policy.ScopeInventory: "Inventory", policy.ScopeProject: "Project",
		policy.ScopeJobTemplate: "Job Template", policy.ScopeWorkflowJobTemplate: "Workflow Job Template", policy.ScopeInventorySource: "Inventory Source",
	}
	policyJobTypeLabels = map[string]string{
		policy.TypeJob: "Playbook Run", policy.TypeWorkflowJob: "Workflow Job", policy.TypeProjectUpdate: "Source Control Update",
		policy.TypeInventoryUpdate: "Inventory Sync", policy.TypeAdHocCommand: "Command", policy.TypeSystemJob: "Management Job",
	}
	// policyScopeResources are the API collections a scope's lookup lists,
	// and the UI paths of their objects.
	policyScopeResources = map[string][2]string{
		policy.ScopeOrganization: {"organizations", "/organizations/%s/details"}, policy.ScopeInventory: {"inventories", "/inventories/inventory/%s/details"},
		policy.ScopeProject: {"projects", "/projects/%s/details"}, policy.ScopeJobTemplate: {"job_templates", "/templates/job_template/%s/details"},
		policy.ScopeWorkflowJobTemplate: {"workflow_job_templates", "/templates/workflow_job_template/%s/details"},
		policy.ScopeInventorySource:     {"inventory_sources", ""},
	}
	policyResultLabels = map[string]string{policy.ResultAllowed: "Allowed", policy.ResultWarned: "Warned", policy.ResultDenied: "Denied", policy.ResultError: "Error"}
)

// policyScopeHref is the UI link of a scope object, "" when there is none.
func policyScopeHref(scopeType string, id any) string {
	res, ok := policyScopeResources[scopeType]
	if !ok || res[1] == "" || str(id) == "" {
		return ""
	}
	return strings.Replace(res[1], "%s", str(id), 1)
}

func (u *UI) policyPage(r *http.Request, uc *userContext, title, nav string) *page {
	p := u.newPage(r, uc, title)
	p.Nav = navigation(uc, nav)
	p.Data["policyMode"] = uc.PolicyMode
	p.Data["enforcementLabels"] = policyEnforcementLabels
	p.Data["scopeLabels"] = policyScopeLabels
	p.Data["jobTypeLabels"] = policyJobTypeLabels
	p.Data["resultLabels"] = policyResultLabels
	return p
}

var policySearchKeys = []map[string]string{{"name": "Name", "key": "name__icontains"}, {"name": "Description", "key": "description__icontains"},
	{"name": "Message", "key": "message__icontains"}}

func (u *UI) policyList(w http.ResponseWriter, r *http.Request, uc *userContext) {
	if !u.policyAllowed(w, r, uc, false) {
		return
	}
	p := u.policyPage(r, uc, "Policies", "/policies")
	if err := u.listPage(r, p, "policies", "/api/v2/policies/", url.Values{"order_by": {"name"}}, searchLabels(policySearchKeys)); err != nil {
		u.api.Log.ErrorContext(r.Context(), "policy list", "err", err)
	}
	p.Data["searchKeys"] = policySearchKeys
	p.Data["canAdd"] = uc.User.IsPolicyAdmin && uc.User.CanWrite()
	u.render(w, r, "policies_list", p)
}

func (u *UI) policyTab(w http.ResponseWriter, r *http.Request, uc *userContext) {
	if !u.policyAllowed(w, r, uc, false) {
		return
	}
	pol, ok := u.loadObject(w, r, uc, "/api/v2/policies/"+r.PathValue("id")+"/")
	if !ok {
		return
	}
	id := str(pol["id"])
	tab := strings.TrimPrefix(r.URL.Path, "/policies/"+id+"/")
	titles := map[string]string{"details": "Details", "versions": "Versions", "decisions": "Decisions"}
	p := u.policyPage(r, uc, titles[tab], "/policies")
	p.Data["policy"] = pol
	p.Data["tab"] = tab
	p.Data["scopeHref"] = policyScopeHref(str(pol["scope_type"]), pol["scope_id"])
	p.Data["tabs"] = []map[string]string{
		{"key": "details", "href": "/policies/" + id + "/details", "label": "Details"},
		{"key": "versions", "href": "/policies/" + id + "/versions", "label": "Versions"},
		{"key": "decisions", "href": "/policies/" + id + "/decisions", "label": "Decisions"},
	}
	switch tab {
	case "details":
		if b, err := json.MarshalIndent(pol["builder"], "", "  "); err == nil && pol["builder"] != nil {
			p.Data["builderJSON"] = string(b)
		}
	case "versions":
		if err := u.listPage(r, p, "versions", "/api/v2/policies/"+id+"/versions/", url.Values{"order_by": {"-id"}}, nil); err != nil {
			u.api.Log.ErrorContext(r.Context(), "policy versions", "err", err)
		}
	case "decisions":
		if err := u.listPage(r, p, "decisions", "/api/v2/policy_decisions/", url.Values{"order_by": {"-id"}, "policy": {id}}, searchLabels(policyDecisionSearchKeys)); err != nil {
			u.api.Log.ErrorContext(r.Context(), "policy decisions", "err", err)
		}
		p.Data["searchKeys"] = policyDecisionSearchKeys
	}
	u.render(w, r, "policies_detail", p)
}

// policyFormPost reads the policy form: the builder's tree (kept in a
// hidden field by policies.js) or the hand-written expression, as the
// editor field says.
func policyFormPost(r *http.Request) (map[string]any, map[string]any) {
	f := r.PostForm
	jobTypes := []any{}
	for _, t := range f["job_types"] {
		jobTypes = append(jobTypes, t)
	}
	values := map[string]any{
		"name": f.Get("name"), "description": f.Get("description"), "enabled": f.Get("enabled") != "", "enforcement": f.Get("enforcement"),
		"scope_type": f.Get("scope_type"), "scope": map[string]any{"id": f.Get("scope_id"), "name": f.Get("scope_id_name")},
		"job_types": f["job_types"], "message": f.Get("message"), "editor": f.Get("editor"), "builder_json": f.Get("builder_json"),
		"expression": f.Get("expression"),
	}
	payload := map[string]any{
		"name": f.Get("name"), "description": f.Get("description"), "enabled": f.Get("enabled") != "", "enforcement": f.Get("enforcement"),
		"scope_type": f.Get("scope_type"), "job_types": jobTypes, "message": f.Get("message"),
	}
	if f.Get("scope_type") != policy.ScopeGlobal {
		if v := f.Get("scope_id"); v != "" {
			payload["scope_id"] = atoiDefault(v, 0)
		} else {
			payload["scope_id"] = nil
		}
	}
	if f.Get("editor") == "expression" {
		payload["builder"] = nil
		payload["expression"] = f.Get("expression")
	} else {
		var tree any
		if err := json.Unmarshal([]byte(f.Get("builder_json")), &tree); err != nil || tree == nil {
			tree = map[string]any{}
		}
		payload["builder"] = tree
	}
	return payload, values
}

func (u *UI) policyFormPage(r *http.Request, uc *userContext, title string) *page {
	p := u.policyPage(r, uc, title, "/policies")
	p.Data["enforcements"] = policy.Enforcements
	p.Data["scopeTypes"] = policy.ScopeTypes
	p.Data["jobTypes"] = policy.JobTypes
	scopeRes := map[string]string{}
	for k, v := range policyScopeResources {
		scopeRes[k] = v[0]
	}
	p.Data["scopeResources"] = scopeRes
	return p
}

func (u *UI) policyAdd(w http.ResponseWriter, r *http.Request, uc *userContext) {
	if !u.policyAllowed(w, r, uc, true) {
		return
	}
	p := u.policyFormPage(r, uc, "Create new policy")
	if r.Method == http.MethodPost {
		payload, values := policyFormPost(r)
		u.submitForm(w, r, p, "policies_form", "POST", "/api/v2/policies/", payload, values, "/policies/{id}/details")
		return
	}
	p.Data["values"] = map[string]any{
		"enabled": true, "enforcement": policy.EnforceDeny, "scope_type": policy.ScopeGlobal, "scope": map[string]any{"id": "", "name": ""},
		"job_types": []string{}, "editor": "builder", "builder_json": `{"op":"and","children":[]}`,
	}
	u.render(w, r, "policies_form", p)
}

func (u *UI) policyEdit(w http.ResponseWriter, r *http.Request, uc *userContext) {
	if !u.policyAllowed(w, r, uc, true) {
		return
	}
	pol, ok := u.loadObject(w, r, uc, "/api/v2/policies/"+r.PathValue("id")+"/")
	if !ok {
		return
	}
	id := str(pol["id"])
	p := u.policyFormPage(r, uc, "Edit details")
	p.Data["policy"] = pol
	if r.Method == http.MethodPost {
		payload, values := policyFormPost(r)
		u.submitForm(w, r, p, "policies_form", "PUT", "/api/v2/policies/"+id+"/", payload, values, "/policies/"+id+"/details")
		return
	}
	editor, builderJSON := "expression", `{"op":"and","children":[]}`
	if pol["builder"] != nil {
		editor = "builder"
		if b, err := json.Marshal(pol["builder"]); err == nil {
			builderJSON = string(b)
		}
	}
	var jobTypes []string
	if l, ok := pol["job_types"].([]any); ok {
		for _, t := range l {
			jobTypes = append(jobTypes, str(t))
		}
	}
	scope := map[string]any{"id": "", "name": ""}
	if sc, ok := dig(pol, "summary_fields", "scope").(map[string]any); ok {
		scope = map[string]any{"id": str(sc["id"]), "name": str(sc["name"])}
	}
	p.Data["values"] = map[string]any{
		"name": str(pol["name"]), "description": str(pol["description"]), "enabled": pol["enabled"] == true, "enforcement": str(pol["enforcement"]),
		"scope_type": str(pol["scope_type"]), "scope": scope, "job_types": jobTypes, "message": str(pol["message"]),
		"editor": editor, "builder_json": builderJSON, "expression": str(pol["expression"]),
	}
	u.render(w, r, "policies_form", p)
}

var policyDecisionSearchKeys = []map[string]string{{"name": "Job name", "key": "job_name__icontains"}, {"name": "Username", "key": "username__icontains"},
	{"name": "Result", "key": "result"}, {"name": "Stage", "key": "stage"}, {"name": "Job type", "key": "job_type"}}

func (u *UI) policyDecisionList(w http.ResponseWriter, r *http.Request, uc *userContext) {
	if !u.policyAllowed(w, r, uc, false) {
		return
	}
	p := u.policyPage(r, uc, "Policy Decisions", "/policy_decisions")
	if err := u.listPage(r, p, "decisions", "/api/v2/policy_decisions/", url.Values{"order_by": {"-id"}}, searchLabels(policyDecisionSearchKeys)); err != nil {
		u.api.Log.ErrorContext(r.Context(), "policy decision list", "err", err)
	}
	p.Data["searchKeys"] = policyDecisionSearchKeys
	u.render(w, r, "policy_decisions_list", p)
}

func (u *UI) policyDecisionDetail(w http.ResponseWriter, r *http.Request, uc *userContext) {
	if !u.policyAllowed(w, r, uc, false) {
		return
	}
	d, ok := u.loadObject(w, r, uc, "/api/v2/policy_decisions/"+r.PathValue("id")+"/")
	if !ok {
		return
	}
	p := u.policyPage(r, uc, "Details", "/policy_decisions")
	p.Data["decision"] = d
	if b, err := json.MarshalIndent(d["input"], "", "  "); err == nil {
		p.Data["inputJSON"] = string(b)
	}
	p.Data["jobHref"] = ""
	if rel := str(dig(d, "related", "unified_job")); rel != "" {
		p.Data["jobHref"] = jobUIPath(str(d["job_type"]), str(d["unified_job"]))
	}
	u.render(w, r, "policy_decisions_detail", p)
}

// jobUIPath is the output page of a job of a policy job type.
func jobUIPath(jobType, id string) string {
	seg := map[string]string{
		policy.TypeJob: "playbook", policy.TypeWorkflowJob: "workflow", policy.TypeProjectUpdate: "project", policy.TypeInventoryUpdate: "inventory",
		policy.TypeAdHocCommand: "command", policy.TypeSystemJob: "management",
	}[jobType]
	if seg == "" || id == "" {
		return ""
	}
	return "/jobs/" + seg + "/" + id + "/output"
}

func (u *UI) policySettingsRedirect(w http.ResponseWriter, r *http.Request, uc *userContext) {
	http.Redirect(w, r, "/policy_settings/details", http.StatusFound)
}

func (u *UI) policySettingsTabs() []map[string]string {
	return []map[string]string{
		{"key": "details", "href": "/policy_settings/details", "label": "Settings"},
		{"key": "opa_paths", "href": "/policy_settings/opa_paths", "label": "OPA Query Paths"},
		{"key": "audit", "href": "/policy_settings/audit", "label": "Audit Log"},
	}
}

var policyAuditSearchKeys = []map[string]string{{"name": "Object name", "key": "object_name__icontains"}, {"name": "Changed by (username)", "key": "actor_username__icontains"},
	{"name": "Object type", "key": "object_type"}, {"name": "Action", "key": "action"}}

var opaPathSearchKeys = []map[string]string{{"name": "Query path", "key": "query_path__icontains"}, {"name": "Resource type", "key": "resource_type"}}

func (u *UI) policySettingsTab(w http.ResponseWriter, r *http.Request, uc *userContext) {
	if !u.policyAllowed(w, r, uc, false) {
		return
	}
	tab := strings.TrimPrefix(r.URL.Path, "/policy_settings/")
	titles := map[string]string{"details": "Policy Settings", "opa_paths": "OPA Query Paths", "audit": "Audit Log"}
	p := u.policyPage(r, uc, titles[tab], "/policy_settings")
	p.Data["tab"] = tab
	p.Data["tabs"] = u.policySettingsTabs()
	p.Data["canEdit"] = uc.User.IsPolicyAdmin && uc.User.CanWrite()
	switch tab {
	case "details":
		res, err := u.apiCall(r, "GET", "/api/v2/policy_settings/", nil)
		if err != nil || res.Status != 200 {
			u.api.Log.ErrorContext(r.Context(), "policy settings", "err", err)
		} else {
			p.Data["settings"] = settingRowsForMode(policySettingRows(res.Data), str(res.Data["POLICY_MODE"]))
		}
	case "opa_paths":
		if err := u.listPage(r, p, "opa_paths", "/api/v2/policy_opa_paths/", url.Values{"order_by": {"resource_type,resource_id"}}, searchLabels(opaPathSearchKeys)); err != nil {
			u.api.Log.ErrorContext(r.Context(), "opa paths", "err", err)
		}
		p.Data["searchKeys"] = opaPathSearchKeys
	case "audit":
		if err := u.listPage(r, p, "audit", "/api/v2/policy_audit/", url.Values{"order_by": {"-id"}}, searchLabels(policyAuditSearchKeys)); err != nil {
			u.api.Log.ErrorContext(r.Context(), "policy audit", "err", err)
		}
		p.Data["searchKeys"] = policyAuditSearchKeys
	}
	u.render(w, r, "policy_settings", p)
}

// policySettingRow is one setting as the settings pages show it.
type policySettingRow struct {
	policy.Setting
	Value   any
	Display string
}

func policySettingRows(vals map[string]any) map[string][]policySettingRow {
	out := map[string][]policySettingRow{}
	for _, st := range policy.Settings {
		v := vals[st.Key]
		row := policySettingRow{Setting: st, Value: v}
		switch st.Type {
		case "choice":
			row.Display = str(v)
			for _, c := range st.Choices {
				if c[0] == str(v) {
					row.Display = c[1]
				}
			}
		case "boolean":
			row.Display = "Off"
			if v == true {
				row.Display = "On"
			}
		case "object":
			// A form sent back with errors keeps the text as typed.
			text, ok := v.(string)
			if !ok {
				b, _ := json.MarshalIndent(v, "", "  ")
				text = string(b)
			}
			row.Display = text
			row.Value = text
		default:
			row.Display = str(v)
		}
		out[st.Group] = append(out[st.Group], row)
	}
	return out
}

// settingRowsForMode keeps the settings the mode uses: disabled only the
// mode, internal the general settings, external everything.
func settingRowsForMode(rows map[string][]policySettingRow, mode string) map[string][]policySettingRow {
	switch mode {
	case policy.ModeInternal:
		rows["opa"] = nil
	case policy.ModeExternal:
	default:
		rows["opa"] = nil
		var keep []policySettingRow
		for _, r := range rows["general"] {
			if r.Key == "POLICY_MODE" {
				keep = append(keep, r)
			}
		}
		rows["general"] = keep
	}
	return rows
}

func (u *UI) policySettingsEdit(w http.ResponseWriter, r *http.Request, uc *userContext) {
	if !u.policyAllowed(w, r, uc, true) {
		return
	}
	p := u.policyPage(r, uc, "Edit Policy Settings", "/policy_settings")
	if r.Method == http.MethodPost {
		f := r.PostForm
		payload := map[string]any{}
		values := map[string]any{}
		for _, st := range policy.Settings {
			raw := f.Get(st.Key)
			values[st.Key] = raw
			switch st.Type {
			case "boolean":
				payload[st.Key] = raw != ""
				values[st.Key] = raw != ""
			case "integer", "float":
				var n json.Number = json.Number(strings.TrimSpace(raw))
				if raw == "" {
					payload[st.Key] = nil
				} else {
					payload[st.Key] = n
				}
			case "object":
				var obj any
				if strings.TrimSpace(raw) == "" {
					obj = map[string]any{}
				} else if err := json.Unmarshal([]byte(raw), &obj); err != nil {
					obj = raw
				}
				payload[st.Key] = obj
			default:
				payload[st.Key] = raw
			}
		}
		res, err := u.apiCall(r, "PATCH", "/api/v2/policy_settings/", payload)
		if err == nil && res.Status == 200 {
			http.Redirect(w, r, "/policy_settings/details", http.StatusFound)
			return
		}
		p.Data["settings"] = policySettingRows(values)
		u.renderForm(w, r, p, "policy_settings_form", values, apiErrors(res))
		return
	}
	res, err := u.apiCall(r, "GET", "/api/v2/policy_settings/", nil)
	if err != nil || res.Status != 200 {
		u.notFound(w, r, uc)
		return
	}
	p.Data["settings"] = policySettingRows(res.Data)
	u.render(w, r, "policy_settings_form", p)
}

func opaPathFormPost(r *http.Request) (map[string]any, map[string]any) {
	f := r.PostForm
	values := map[string]any{"resource_type": f.Get("resource_type"), "resource": map[string]any{"id": f.Get("resource_id"), "name": f.Get("resource_id_name")},
		"query_path": f.Get("query_path")}
	payload := map[string]any{"resource_type": f.Get("resource_type"), "query_path": f.Get("query_path"), "resource_id": nil}
	if v := f.Get("resource_id"); v != "" {
		payload["resource_id"] = atoiDefault(v, 0)
	}
	return payload, values
}

func (u *UI) opaPathFormPage(r *http.Request, uc *userContext, title string) *page {
	p := u.policyPage(r, uc, title, "/policy_settings")
	var types []string
	scopeRes := map[string]string{}
	for _, st := range policy.ScopeTypes {
		if st != policy.ScopeGlobal {
			types = append(types, st)
			scopeRes[st] = policyScopeResources[st][0]
		}
	}
	p.Data["scopeTypes"] = types
	p.Data["scopeResources"] = scopeRes
	return p
}

func (u *UI) opaPathAdd(w http.ResponseWriter, r *http.Request, uc *userContext) {
	if !u.policyAllowed(w, r, uc, true) {
		return
	}
	p := u.opaPathFormPage(r, uc, "Add OPA query path")
	if r.Method == http.MethodPost {
		payload, values := opaPathFormPost(r)
		u.submitForm(w, r, p, "policy_opa_path_form", "POST", "/api/v2/policy_opa_paths/", payload, values, "/policy_settings/opa_paths")
		return
	}
	p.Data["values"] = map[string]any{"resource_type": policy.ScopeOrganization, "resource": map[string]any{"id": "", "name": ""}}
	u.render(w, r, "policy_opa_path_form", p)
}

func (u *UI) opaPathEdit(w http.ResponseWriter, r *http.Request, uc *userContext) {
	if !u.policyAllowed(w, r, uc, true) {
		return
	}
	o, ok := u.loadObject(w, r, uc, "/api/v2/policy_opa_paths/"+r.PathValue("id")+"/")
	if !ok {
		return
	}
	id := str(o["id"])
	p := u.opaPathFormPage(r, uc, "Edit OPA query path")
	p.Data["path"] = o
	if r.Method == http.MethodPost {
		payload, values := opaPathFormPost(r)
		u.submitForm(w, r, p, "policy_opa_path_form", "PUT", "/api/v2/policy_opa_paths/"+id+"/", payload, values, "/policy_settings/opa_paths")
		return
	}
	res := map[string]any{"id": str(o["resource_id"]), "name": str(dig(o, "summary_fields", "resource", "name"))}
	p.Data["values"] = map[string]any{"resource_type": str(o["resource_type"]), "resource": res, "query_path": str(o["query_path"])}
	u.render(w, r, "policy_opa_path_form", p)
}

// policyRolesOf is the user Roles tab's policy panel: the two policy
// roles, whether the user holds each, and whether the viewer may change
// that (a system administrator both, a policy administrator the auditor
// role). The roles are granted through /api/v2/roles/{id}/users/.
func (u *UI) policyRolesOf(r *http.Request, uc *userContext, userID string) []map[string]any {
	var out []map[string]any
	for _, field := range []string{"policy_administrator", "policy_auditor"} {
		roles := u.listResults(r, "/api/v2/roles/?singleton_name="+field)
		if len(roles) == 0 {
			continue
		}
		role, _ := roles[0].(map[string]any)
		rid := str(role["id"])
		granted := len(u.listResults(r, "/api/v2/roles/"+rid+"/users/?id="+url.QueryEscape(userID))) > 0
		can := uc.User.CanWrite() && (uc.User.IsSuperuser || (uc.User.IsPolicyAdmin && field == "policy_auditor"))
		out = append(out, map[string]any{"id": rid, "field": field, "name": str(role["name"]), "description": str(role["description"]), "granted": granted, "canChange": can})
	}
	return out
}
