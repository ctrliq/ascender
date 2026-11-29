// Package policy decides whether a job may run. In internal mode it
// evaluates the CEL policies kept in ascender_policy; in external mode it
// asks an Open Policy Agent server, as AWX's policy-as-code does. Either
// way every decision is recorded in ascender_policy_decision, and every
// change to the configuration in ascender_policy_audit. See
// docs/policies.md.
package policy

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ctrliq/ascender/internal/db"
)

// Modes.
const (
	ModeDisabled = "disabled"
	ModeInternal = "internal"
	ModeExternal = "external"
)

// Enforcement levels of an internal policy.
const (
	EnforceDeny  = "deny"
	EnforceWarn  = "warn"
	EnforceAudit = "audit"
)

// Enforcements are the enforcement levels, in display order.
var Enforcements = []string{EnforceDeny, EnforceWarn, EnforceAudit}

// Scope types: what an internal policy, or an OPA path, applies to.
const (
	ScopeGlobal              = "global"
	ScopeOrganization        = "organization"
	ScopeInventory           = "inventory"
	ScopeProject             = "project"
	ScopeJobTemplate         = "job_template"
	ScopeWorkflowJobTemplate = "workflow_job_template"
	ScopeInventorySource     = "inventory_source"
)

// ScopeTypes are the scope types, in display order.
var ScopeTypes = []string{ScopeGlobal, ScopeOrganization, ScopeInventory, ScopeProject, ScopeJobTemplate, ScopeWorkflowJobTemplate, ScopeInventorySource}

// ScopeTables names, for each scope type but global, the table and name
// column its objects are read from.
var ScopeTables = map[string]struct{ Table, IDCol, NameSQL string }{
	ScopeOrganization:        {"main_organization", "id", "SELECT name FROM main_organization WHERE id = $1"},
	ScopeInventory:           {"main_inventory", "id", "SELECT name FROM main_inventory WHERE id = $1"},
	ScopeProject:             {"main_project", "unifiedjobtemplate_ptr_id", "SELECT t.name FROM main_project p JOIN main_unifiedjobtemplate t ON t.id = p.unifiedjobtemplate_ptr_id WHERE p.unifiedjobtemplate_ptr_id = $1"},
	ScopeJobTemplate:         {"main_jobtemplate", "unifiedjobtemplate_ptr_id", "SELECT t.name FROM main_jobtemplate p JOIN main_unifiedjobtemplate t ON t.id = p.unifiedjobtemplate_ptr_id WHERE p.unifiedjobtemplate_ptr_id = $1"},
	ScopeWorkflowJobTemplate: {"main_workflowjobtemplate", "unifiedjobtemplate_ptr_id", "SELECT t.name FROM main_workflowjobtemplate p JOIN main_unifiedjobtemplate t ON t.id = p.unifiedjobtemplate_ptr_id WHERE p.unifiedjobtemplate_ptr_id = $1"},
	ScopeInventorySource:     {"main_inventorysource", "unifiedjobtemplate_ptr_id", "SELECT t.name FROM main_inventorysource p JOIN main_unifiedjobtemplate t ON t.id = p.unifiedjobtemplate_ptr_id WHERE p.unifiedjobtemplate_ptr_id = $1"},
}

// ScopeName reads the name of a scope object; ok false when it is gone.
func ScopeName(ctx context.Context, q db.Querier, scopeType string, id int64) (string, bool) {
	t, ok := ScopeTables[scopeType]
	if !ok {
		return "", false
	}
	var name string
	if err := q.QueryRow(ctx, t.NameSQL, id).Scan(&name); err != nil {
		return "", false
	}
	return name, true
}

// Policy is an ascender_policy row.
type Policy struct {
	ID           int64
	Created      time.Time
	Modified     time.Time
	CreatedByID  *int64
	ModifiedByID *int64
	Name         string
	Description  string
	Enabled      bool
	Enforcement  string
	ScopeType    string
	ScopeID      *int64
	JobTypes     []string
	Expression   string
	Builder      json.RawMessage
	Message      string
	Version      int64
}

// Columns is the select list ScanPolicy reads (ascender_policy aliased p).
const Columns = `p.id, p.created, p.modified, p.created_by_id, p.modified_by_id, p.name, p.description, p.enabled, p.enforcement,
	p.scope_type, p.scope_id, p.job_types, p.expression, p.builder, p.message, p.version`

// ScanPolicy reads one row selected with Columns.
func ScanPolicy(row pgx.Row) (*Policy, error) {
	p := &Policy{}
	var jobTypes []byte
	var builder []byte
	err := row.Scan(&p.ID, &p.Created, &p.Modified, &p.CreatedByID, &p.ModifiedByID, &p.Name, &p.Description, &p.Enabled, &p.Enforcement,
		&p.ScopeType, &p.ScopeID, &jobTypes, &p.Expression, &builder, &p.Message, &p.Version)
	if err != nil {
		return nil, err
	}
	p.JobTypes = []string{}
	_ = json.Unmarshal(jobTypes, &p.JobTypes)
	if len(builder) > 0 && string(builder) != "null" {
		p.Builder = builder
	}
	return p, nil
}

// Get loads a policy; db.IsNoRows(err) when absent.
func Get(ctx context.Context, q db.Querier, id int64) (*Policy, error) {
	return ScanPolicy(q.QueryRow(ctx, `SELECT `+Columns+` FROM ascender_policy p WHERE p.id = $1`, id))
}

// Insert creates a policy, filling its id and timestamps.
func Insert(ctx context.Context, q db.Querier, p *Policy) error {
	jt, _ := json.Marshal(p.JobTypes)
	return q.QueryRow(ctx, `INSERT INTO ascender_policy (created, modified, created_by_id, modified_by_id, name, description, enabled, enforcement,
		scope_type, scope_id, job_types, expression, builder, message, version)
		VALUES (now(), now(), $1, $1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9, $10::jsonb, $11, 1) RETURNING id, created, modified, version`,
		p.CreatedByID, p.Name, p.Description, p.Enabled, p.Enforcement, p.ScopeType, p.ScopeID, string(jt), p.Expression, nullJSON(p.Builder), p.Message).
		Scan(&p.ID, &p.Created, &p.Modified, &p.Version)
}

// Update saves a policy as a new version, if it is still at the version
// it was read at (p.Version); db.IsNoRows(err) when it is not.
func Update(ctx context.Context, q db.Querier, p *Policy) error {
	jt, _ := json.Marshal(p.JobTypes)
	return q.QueryRow(ctx, `UPDATE ascender_policy SET modified = now(), modified_by_id = $2, name = $3, description = $4, enabled = $5, enforcement = $6,
		scope_type = $7, scope_id = $8, job_types = $9::jsonb, expression = $10, builder = $11::jsonb, message = $12, version = version + 1
		WHERE id = $1 AND version = $13 RETURNING modified, version`,
		p.ID, p.ModifiedByID, p.Name, p.Description, p.Enabled, p.Enforcement, p.ScopeType, p.ScopeID, string(jt), p.Expression, nullJSON(p.Builder), p.Message, p.Version).
		Scan(&p.Modified, &p.Version)
}

func nullJSON(b json.RawMessage) any {
	if len(b) == 0 {
		return nil
	}
	return string(b)
}

// Snapshot is the policy as the audit log keeps each version.
func (p *Policy) Snapshot() map[string]any {
	var builder any
	if len(p.Builder) > 0 {
		_ = json.Unmarshal(p.Builder, &builder)
	}
	return map[string]any{
		"name": p.Name, "description": p.Description, "enabled": p.Enabled, "enforcement": p.Enforcement,
		"scope_type": p.ScopeType, "scope_id": p.ScopeID, "job_types": p.JobTypes, "expression": p.Expression,
		"builder": builder, "message": p.Message, "version": p.Version,
	}
}

// AppliesTo reports whether the policy covers the subject: its job type
// is listed (or none are), and the subject belongs to its scope object.
func (p *Policy) AppliesTo(s *Subject) bool {
	if len(p.JobTypes) > 0 {
		found := false
		for _, t := range p.JobTypes {
			if t == s.JobType {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	if p.ScopeType == ScopeGlobal {
		return true
	}
	if p.ScopeID == nil {
		return false
	}
	for _, id := range s.scopeIDs(p.ScopeType) {
		if id == *p.ScopeID {
			return true
		}
	}
	return false
}

// enabledPolicies loads the enabled policies.
func enabledPolicies(ctx context.Context, q db.Querier) ([]*Policy, error) {
	rows, err := q.Query(ctx, `SELECT `+Columns+` FROM ascender_policy p WHERE p.enabled ORDER BY p.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Policy
	for rows.Next() {
		p, err := ScanPolicy(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// OPAPath is an ascender_policy_opa_path row.
type OPAPath struct {
	ID           int64
	Created      time.Time
	Modified     time.Time
	CreatedByID  *int64
	ModifiedByID *int64
	ResourceType string
	ResourceID   int64
	QueryPath    string
}

// OPAPathColumns is the select list ScanOPAPath reads (alias op).
const OPAPathColumns = `op.id, op.created, op.modified, op.created_by_id, op.modified_by_id, op.resource_type, op.resource_id, op.query_path`

// ScanOPAPath reads one row selected with OPAPathColumns.
func ScanOPAPath(row pgx.Row) (*OPAPath, error) {
	o := &OPAPath{}
	err := row.Scan(&o.ID, &o.Created, &o.Modified, &o.CreatedByID, &o.ModifiedByID, &o.ResourceType, &o.ResourceID, &o.QueryPath)
	return o, err
}

// opaPathsFor returns the paths of the subject's objects, labelled by
// scope type, in scope order.
func opaPathsFor(ctx context.Context, q db.Querier, s *Subject) ([]labelledPath, error) {
	rows, err := q.Query(ctx, `SELECT `+OPAPathColumns+` FROM ascender_policy_opa_path op`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byType := map[string][]*OPAPath{}
	for rows.Next() {
		o, err := ScanOPAPath(rows)
		if err != nil {
			return nil, err
		}
		byType[o.ResourceType] = append(byType[o.ResourceType], o)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []labelledPath
	for _, st := range ScopeTypes {
		for _, id := range s.scopeIDs(st) {
			for _, o := range byType[st] {
				if o.ResourceID == id {
					out = append(out, labelledPath{Source: fmt.Sprintf("%s %d", st, id), ScopeType: st, ScopeID: &o.ResourceID, Path: o.QueryPath})
				}
			}
		}
	}
	return out, nil
}

type labelledPath struct {
	Source    string
	ScopeType string
	ScopeID   *int64
	Path      string
}
