package policy

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/ctrliq/ascender/internal/crypto"
	"github.com/ctrliq/ascender/internal/db"
	"github.com/ctrliq/ascender/internal/pyyaml"
	"github.com/jackc/pgx/v5"
)

// Job types, as the input document's job_type_name and a policy's
// job_types name them.
const (
	TypeJob             = "job"
	TypeProjectUpdate   = "project_update"
	TypeInventoryUpdate = "inventory_update"
	TypeAdHocCommand    = "ad_hoc_command"
	TypeSystemJob       = "system_job"
	TypeWorkflowJob     = "workflow_job"
)

// JobTypes are the job types policies can apply to, in display order.
var JobTypes = []string{TypeJob, TypeWorkflowJob, TypeProjectUpdate, TypeInventoryUpdate, TypeAdHocCommand, TypeSystemJob}

// Subject is what a decision is about: the job, and the objects a policy's
// scope or an OPA path can name, which the input document carries too.
type Subject struct {
	JobID       int64
	JobType     string
	LaunchType  string
	Name        string
	TemplateID  *int64
	CreatedByID *int64
	Username    string
	// Scope ids: the objects the job belongs to.
	OrganizationID      *int64
	InventoryID         *int64
	ProjectID           *int64
	JobTemplateID       *int64
	WorkflowTemplateIDs []int64
	InventorySourceID   *int64
}

// scopeIDs lists the subject's object of each scope type.
func (s *Subject) scopeIDs(scopeType string) []int64 {
	one := func(p *int64) []int64 {
		if p == nil {
			return nil
		}
		return []int64{*p}
	}
	switch scopeType {
	case ScopeOrganization:
		return one(s.OrganizationID)
	case ScopeInventory:
		return one(s.InventoryID)
	case ScopeProject:
		return one(s.ProjectID)
	case ScopeJobTemplate:
		return one(s.JobTemplateID)
	case ScopeWorkflowJobTemplate:
		return s.WorkflowTemplateIDs
	case ScopeInventorySource:
		return one(s.InventorySourceID)
	}
	return nil
}

// polymorphic model names of main_unifiedjob's children.
var modelTypes = map[string]string{
	"job": TypeJob, "projectupdate": TypeProjectUpdate, "inventoryupdate": TypeInventoryUpdate,
	"adhoccommand": TypeAdHocCommand, "systemjob": TypeSystemJob, "workflowjob": TypeWorkflowJob,
}

// BuildInput reads the input document for a unified job. q may be a
// transaction that has just inserted the job. For playbook jobs the
// fields are those of AWX's policy JobSerializer, so a Rego policy written
// for AWX reads the same document; other types carry their own fields
// beside the common ones. Secrets never appear: credential inputs are left
// out, and survey passwords and encrypted values in extra_vars read
// "$encrypted$".
func BuildInput(ctx context.Context, q db.Querier, jobID int64, now time.Time) (map[string]any, *Subject, error) {
	var (
		model, name, launchType, status string
		created                         time.Time
		createdBy, scheduleID, ujtID    *int64
		orgID, eeID, igID               *int64
	)
	err := q.QueryRow(ctx, `SELECT ct.model, uj.name, uj.launch_type, uj.status, uj.created, uj.created_by_id, uj.schedule_id,
		uj.unified_job_template_id, uj.organization_id, uj.execution_environment_id, uj.instance_group_id
		FROM main_unifiedjob uj JOIN django_content_type ct ON ct.id = uj.polymorphic_ctype_id WHERE uj.id = $1`, jobID).
		Scan(&model, &name, &launchType, &status, &created, &createdBy, &scheduleID, &ujtID, &orgID, &eeID, &igID)
	if err != nil {
		return nil, nil, fmt.Errorf("policy input: job %d: %w", jobID, err)
	}
	jt, ok := modelTypes[model]
	if !ok {
		return nil, nil, fmt.Errorf("policy input: job %d is a %s: %w", jobID, model, ErrNotCovered)
	}
	sub := &Subject{JobID: jobID, JobType: jt, LaunchType: launchType, Name: name, TemplateID: ujtID, CreatedByID: createdBy, OrganizationID: orgID}
	b := &inputBuilder{ctx: ctx, q: q}
	in := map[string]any{
		"id":                    jobID,
		"name":                  name,
		"job_type_name":         jt,
		"launch_type":           launchType,
		"status":                status,
		"created":               created.UTC().Format(time.RFC3339Nano),
		"organization":          b.organization(orgID),
		"execution_environment": b.executionEnvironment(eeID),
		"instance_group":        b.instanceGroup(igID),
		"credentials":           b.credentials(jobID, jt),
		"labels":                b.labels(jobID),
		"schedule":              b.named(`SELECT id, name FROM main_schedule WHERE id = $1`, scheduleID),
		"workflow_job":          nil,
		"workflow_job_template": nil,
		"now":                   now.UTC().Format(time.RFC3339Nano),
	}
	user, username := b.user(createdBy)
	in["created_by"] = user
	sub.Username = username
	in["launched_by"] = b.launchedBy(jobID, launchType, createdBy, username, scheduleID)
	if wf := b.workflowParent(jobID); wf != nil {
		in["workflow_job"] = map[string]any{"id": wf.id, "name": wf.name}
		if wf.templateID != nil {
			in["workflow_job_template"] = map[string]any{"id": *wf.templateID, "name": wf.templateName}
		}
		sub.WorkflowTemplateIDs = append(sub.WorkflowTemplateIDs, b.enclosingWorkflowTemplates(jobID)...)
	}
	switch jt {
	case TypeJob:
		err = b.job(in, sub, jobID)
	case TypeProjectUpdate:
		err = b.projectUpdate(in, sub, jobID)
	case TypeInventoryUpdate:
		err = b.inventoryUpdate(in, sub, jobID)
	case TypeAdHocCommand:
		err = b.adHocCommand(in, sub, jobID)
	case TypeSystemJob:
		err = b.systemJob(in, jobID)
	case TypeWorkflowJob:
		err = b.workflowJob(in, sub, jobID)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("policy input: job %d: %w", jobID, err)
	}
	if b.err != nil {
		return nil, nil, fmt.Errorf("policy input: job %d: %w", jobID, b.err)
	}
	return in, sub, nil
}

// inputBuilder reads the related objects; the first error sticks.
type inputBuilder struct {
	ctx context.Context
	q   db.Querier
	err error
}

func (b *inputBuilder) fail(err error) {
	if err != nil && !db.IsNoRows(err) && b.err == nil {
		b.err = err
	}
}

func (b *inputBuilder) named(sql string, id *int64) any {
	if id == nil {
		return nil
	}
	var oid int64
	var name string
	if err := b.q.QueryRow(b.ctx, sql, *id).Scan(&oid, &name); err != nil {
		b.fail(err)
		return nil
	}
	return map[string]any{"id": oid, "name": name}
}

func (b *inputBuilder) organization(id *int64) any {
	return b.named(`SELECT id, name FROM main_organization WHERE id = $1`, id)
}

func (b *inputBuilder) user(id *int64) (any, string) {
	if id == nil {
		return nil, ""
	}
	var uid int64
	var username string
	var super, auditor bool
	err := b.q.QueryRow(b.ctx, `SELECT u.id, u.username, u.is_superuser,
		EXISTS (SELECT 1 FROM main_rbac_roles_members m JOIN main_rbac_roles r ON r.id = m.role_id WHERE m.user_id = u.id AND r.singleton_name = 'system_auditor')
		FROM auth_user u WHERE u.id = $1`, *id).Scan(&uid, &username, &super, &auditor)
	if err != nil {
		b.fail(err)
		return nil, ""
	}
	teams := []any{}
	rows, err := b.q.Query(b.ctx, `SELECT DISTINCT t.id, t.name FROM main_team t
		JOIN main_rbac_role_ancestors a ON a.descendent_id = t.member_role_id
		JOIN main_rbac_roles_members m ON m.role_id = a.ancestor_id
		WHERE m.user_id = $1 ORDER BY t.id`, uid)
	if err != nil {
		b.fail(err)
	} else {
		for rows.Next() {
			var tid int64
			var tname string
			if err := rows.Scan(&tid, &tname); err != nil {
				b.fail(err)
				break
			}
			teams = append(teams, map[string]any{"id": tid, "name": tname})
		}
		rows.Close()
		b.fail(rows.Err())
	}
	return map[string]any{"id": uid, "username": username, "is_superuser": super, "is_system_auditor": auditor, "teams": teams}, username
}

// launchedBy is UnifiedJob.launched_by: who or what started the job.
func (b *inputBuilder) launchedBy(jobID int64, launchType string, createdBy *int64, username string, scheduleID *int64) any {
	switch {
	case launchType == "scheduled" && scheduleID != nil:
		if s, ok := b.named(`SELECT id, name FROM main_schedule WHERE id = $1`, scheduleID).(map[string]any); ok {
			s["type"] = "schedule"
			return s
		}
	case launchType == "workflow":
		if wf := b.workflowParent(jobID); wf != nil {
			return map[string]any{"id": wf.id, "name": wf.name, "type": "workflow_job"}
		}
	case createdBy != nil:
		return map[string]any{"id": *createdBy, "name": username, "type": "user"}
	}
	return nil
}

func (b *inputBuilder) executionEnvironment(id *int64) any {
	if id == nil {
		return nil
	}
	var eid int64
	var name, image, pull string
	if err := b.q.QueryRow(b.ctx, `SELECT id, name, image, pull FROM main_executionenvironment WHERE id = $1`, *id).Scan(&eid, &name, &image, &pull); err != nil {
		b.fail(err)
		return nil
	}
	return map[string]any{"id": eid, "name": name, "image": image, "pull": pull}
}

func (b *inputBuilder) instanceGroup(id *int64) any {
	if id == nil {
		return nil
	}
	var gid int64
	var name string
	var container bool
	var maxJobs, maxForks int64
	if err := b.q.QueryRow(b.ctx, `SELECT id, name, is_container_group, max_concurrent_jobs, max_forks FROM main_instancegroup WHERE id = $1`, *id).
		Scan(&gid, &name, &container, &maxJobs, &maxForks); err != nil {
		b.fail(err)
		return nil
	}
	return map[string]any{"id": gid, "name": name, "is_container_group": container, "max_concurrent_jobs": maxJobs, "max_forks": maxForks}
}

// credentials are the job's credentials, without their inputs. An ad hoc
// command and a project update name theirs in a column of their own.
func (b *inputBuilder) credentials(jobID int64, jt string) []any {
	sql := `SELECT c.id FROM main_unifiedjob_credentials uc JOIN main_credential c ON c.id = uc.credential_id WHERE uc.unifiedjob_id = $1`
	switch jt {
	case TypeAdHocCommand:
		sql = `SELECT credential_id FROM main_adhoccommand WHERE unifiedjob_ptr_id = $1 AND credential_id IS NOT NULL`
	case TypeProjectUpdate:
		sql = `SELECT credential_id FROM main_projectupdate WHERE unifiedjob_ptr_id = $1 AND credential_id IS NOT NULL`
	}
	out := []any{}
	rows, err := b.q.Query(b.ctx, `SELECT c.id, c.name, c.description, c.managed, c.organization_id, o.name, ct.id, ct.kind, ct.name
		FROM main_credential c JOIN main_credentialtype ct ON ct.id = c.credential_type_id LEFT JOIN main_organization o ON o.id = c.organization_id
		WHERE c.id IN (`+sql+`) ORDER BY c.id`, jobID)
	if err != nil {
		b.fail(err)
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id, typeID int64
		var name, desc, kind, typeName string
		var managed bool
		var orgID *int64
		var orgName *string
		if err := rows.Scan(&id, &name, &desc, &managed, &orgID, &orgName, &typeID, &kind, &typeName); err != nil {
			b.fail(err)
			return out
		}
		var org any
		if orgID != nil && orgName != nil {
			org = map[string]any{"id": *orgID, "name": *orgName}
		}
		out = append(out, map[string]any{
			"id": id, "name": name, "description": desc, "organization": org,
			"credential_type": typeID, "credential_type_name": typeName, "managed": managed,
			"kind": credentialKind(kind, typeName), "cloud": kind == "cloud", "kubernetes": kind == "kubernetes",
		})
	}
	b.fail(rows.Err())
	return out
}

// credentialKind is Credential.kind: the managed type's namespace-like
// name for the built-in kinds, as the old serializer reported it.
func credentialKind(kind, typeName string) string {
	switch kind {
	case "ssh":
		return "ssh"
	case "vault":
		return "vault"
	case "scm":
		return "scm"
	case "net":
		return "net"
	case "kubernetes":
		return "kubernetes_bearer_token"
	}
	return strings.ToLower(strings.ReplaceAll(typeName, " ", "_"))
}

func (b *inputBuilder) labels(jobID int64) []any {
	out := []any{}
	rows, err := b.q.Query(b.ctx, `SELECT l.id, l.name, o.id, o.name FROM main_unifiedjob_labels ul JOIN main_label l ON l.id = ul.label_id
		LEFT JOIN main_organization o ON o.id = l.organization_id WHERE ul.unifiedjob_id = $1 ORDER BY l.id`, jobID)
	if err != nil {
		b.fail(err)
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var name string
		var orgID *int64
		var orgName *string
		if err := rows.Scan(&id, &name, &orgID, &orgName); err != nil {
			b.fail(err)
			return out
		}
		var org any
		if orgID != nil && orgName != nil {
			org = map[string]any{"id": *orgID, "name": *orgName}
		}
		out = append(out, map[string]any{"id": id, "name": name, "organization": org})
	}
	b.fail(rows.Err())
	return out
}

type workflowParent struct {
	id           int64
	name         string
	templateID   *int64
	templateName string
}

func (b *inputBuilder) workflowParent(jobID int64) *workflowParent {
	wf := &workflowParent{}
	var tname *string
	err := b.q.QueryRow(b.ctx, `SELECT wj.unifiedjob_ptr_id, uj.name, wj.workflow_job_template_id, t.name
		FROM main_workflowjobnode n JOIN main_workflowjob wj ON wj.unifiedjob_ptr_id = n.workflow_job_id
		JOIN main_unifiedjob uj ON uj.id = wj.unifiedjob_ptr_id
		LEFT JOIN main_unifiedjobtemplate t ON t.id = wj.workflow_job_template_id
		WHERE n.job_id = $1 ORDER BY n.id LIMIT 1`, jobID).Scan(&wf.id, &wf.name, &wf.templateID, &tname)
	if err != nil {
		b.fail(err)
		return nil
	}
	if tname != nil {
		wf.templateName = *tname
	}
	return wf
}

// enclosingWorkflowTemplates are the templates of every workflow the job
// runs inside, the nearest first: a workflow template's scope covers the
// jobs of the workflows it nests too.
func (b *inputBuilder) enclosingWorkflowTemplates(jobID int64) []int64 {
	rows, err := b.q.Query(b.ctx, `WITH RECURSIVE up(job_id, depth) AS (
			SELECT n.workflow_job_id, 1 FROM main_workflowjobnode n WHERE n.job_id = $1
			UNION
			SELECT n.workflow_job_id, up.depth + 1 FROM main_workflowjobnode n JOIN up ON n.job_id = up.job_id WHERE up.depth < 32
		)
		SELECT wj.workflow_job_template_id FROM up JOIN main_workflowjob wj ON wj.unifiedjob_ptr_id = up.job_id
		WHERE wj.workflow_job_template_id IS NOT NULL GROUP BY wj.workflow_job_template_id ORDER BY min(up.depth)`, jobID)
	if err != nil {
		b.fail(err)
		return nil
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		b.fail(err)
		return nil
	}
	return ids
}

func (b *inputBuilder) inventory(id *int64) any {
	if id == nil {
		return nil
	}
	var (
		iid                                   int64
		name, desc, kind                      string
		totalHosts, totalGroups, totalSources int64
		hostsFailing                          int64
		hasSources, hasFailures               bool
	)
	if err := b.q.QueryRow(b.ctx, `SELECT id, name, description, kind, total_hosts, total_groups, has_inventory_sources, total_inventory_sources,
		has_active_failures, hosts_with_active_failures FROM main_inventory WHERE id = $1`, *id).
		Scan(&iid, &name, &desc, &kind, &totalHosts, &totalGroups, &hasSources, &totalSources, &hasFailures, &hostsFailing); err != nil {
		b.fail(err)
		return nil
	}
	sources := []any{}
	rows, err := b.q.Query(b.ctx, `SELECT t.id, t.name, s.source, t.status FROM main_inventorysource s JOIN main_unifiedjobtemplate t ON t.id = s.unifiedjobtemplate_ptr_id
		WHERE s.inventory_id = $1 ORDER BY t.id`, iid)
	if err != nil {
		b.fail(err)
	} else {
		for rows.Next() {
			var sid int64
			var sname, source, status string
			if err := rows.Scan(&sid, &sname, &source, &status); err != nil {
				b.fail(err)
				break
			}
			sources = append(sources, map[string]any{"id": sid, "name": sname, "source": source, "status": status})
		}
		rows.Close()
		b.fail(rows.Err())
	}
	return map[string]any{
		"id": iid, "name": name, "description": desc, "kind": kind,
		"total_hosts": totalHosts, "total_groups": totalGroups, "has_inventory_sources": hasSources,
		"total_inventory_sources": totalSources, "has_active_failures": hasFailures,
		"hosts_with_active_failures": hostsFailing, "inventory_sources": sources,
	}
}

func (b *inputBuilder) project(id *int64) any {
	if id == nil {
		return nil
	}
	var pid int64
	var name, status, scmType, url, branch, refspec string
	var clean, submodules, deleteOnUpdate bool
	if err := b.q.QueryRow(b.ctx, `SELECT t.id, t.name, t.status, p.scm_type, p.scm_url, p.scm_branch, p.scm_refspec, p.scm_clean, p.scm_track_submodules, p.scm_delete_on_update
		FROM main_project p JOIN main_unifiedjobtemplate t ON t.id = p.unifiedjobtemplate_ptr_id WHERE p.unifiedjobtemplate_ptr_id = $1`, *id).
		Scan(&pid, &name, &status, &scmType, &url, &branch, &refspec, &clean, &submodules, &deleteOnUpdate); err != nil {
		b.fail(err)
		return nil
	}
	return map[string]any{
		"id": pid, "name": name, "status": status, "scm_type": scmType, "scm_url": url, "scm_branch": branch,
		"scm_refspec": refspec, "scm_clean": clean, "scm_track_submodules": submodules, "scm_delete_on_update": deleteOnUpdate,
	}
}

func (b *inputBuilder) job(in map[string]any, sub *Subject, id int64) error {
	var (
		jobType, playbook, limit, tags, skipTags, branch, revision, extra string
		forks, verbosity, timeout, sliceCount, sliceNumber                int64
		become, diff                                                      bool
		invID, jtID, projID                                               *int64
		surveyPasswords                                                   []byte
	)
	err := b.q.QueryRow(b.ctx, `SELECT job_type, playbook, "limit", job_tags, skip_tags, scm_branch, scm_revision, extra_vars, forks, verbosity, timeout,
		job_slice_count, job_slice_number, become_enabled, diff_mode, inventory_id, job_template_id, project_id, survey_passwords::text
		FROM main_job WHERE unifiedjob_ptr_id = $1`, id).
		Scan(&jobType, &playbook, &limit, &tags, &skipTags, &branch, &revision, &extra, &forks, &verbosity, &timeout,
			&sliceCount, &sliceNumber, &become, &diff, &invID, &jtID, &projID, &surveyPasswords)
	if err != nil {
		return err
	}
	sub.InventoryID, sub.ProjectID, sub.JobTemplateID = invID, projID, jtID
	in["job_type"] = jobType
	in["playbook"] = playbook
	in["limit"] = limit
	in["job_tags"] = tags
	in["skip_tags"] = skipTags
	in["scm_branch"] = branch
	in["scm_revision"] = revision
	in["forks"] = forks
	in["verbosity"] = verbosity
	in["timeout"] = timeout
	in["job_slice_count"] = sliceCount
	in["job_slice_number"] = sliceNumber
	in["become_enabled"] = become
	in["diff_mode"] = diff
	in["extra_vars"] = redactedVars(extra, surveyPasswords)
	in["inventory"] = b.inventory(invID)
	in["project"] = b.project(projID)
	in["job_template"] = nil
	if jtID != nil {
		var tid int64
		var name, tjt string
		if err := b.q.QueryRow(b.ctx, `SELECT t.id, t.name, jt.job_type FROM main_jobtemplate jt JOIN main_unifiedjobtemplate t ON t.id = jt.unifiedjobtemplate_ptr_id
			WHERE jt.unifiedjobtemplate_ptr_id = $1`, *jtID).Scan(&tid, &name, &tjt); err != nil {
			b.fail(err)
		} else {
			in["job_template"] = map[string]any{"id": tid, "name": name, "job_type": tjt}
		}
	}
	return nil
}

func (b *inputBuilder) projectUpdate(in map[string]any, sub *Subject, id int64) error {
	var jobType, scmType, url, branch, refspec, tags string
	var clean, deleteOnUpdate, submodules bool
	var projID *int64
	err := b.q.QueryRow(b.ctx, `SELECT job_type, scm_type, scm_url, scm_branch, scm_refspec, job_tags, scm_clean, scm_delete_on_update, scm_track_submodules, project_id
		FROM main_projectupdate WHERE unifiedjob_ptr_id = $1`, id).
		Scan(&jobType, &scmType, &url, &branch, &refspec, &tags, &clean, &deleteOnUpdate, &submodules, &projID)
	if err != nil {
		return err
	}
	sub.ProjectID = projID
	in["job_type"] = jobType
	in["scm_type"] = scmType
	in["scm_url"] = url
	in["scm_branch"] = branch
	in["scm_refspec"] = refspec
	in["scm_clean"] = clean
	in["scm_delete_on_update"] = deleteOnUpdate
	in["scm_track_submodules"] = submodules
	in["job_tags"] = tags
	in["project"] = b.project(projID)
	return nil
}

func (b *inputBuilder) inventoryUpdate(in map[string]any, sub *Subject, id int64) error {
	var source, sourcePath, limit, branch string
	var overwrite, overwriteVars bool
	var verbosity int64
	var srcID, invID *int64
	err := b.q.QueryRow(b.ctx, `SELECT source, source_path, "limit", scm_branch, overwrite, overwrite_vars, verbosity, inventory_source_id, inventory_id
		FROM main_inventoryupdate WHERE unifiedjob_ptr_id = $1`, id).
		Scan(&source, &sourcePath, &limit, &branch, &overwrite, &overwriteVars, &verbosity, &srcID, &invID)
	if err != nil {
		return err
	}
	sub.InventorySourceID, sub.InventoryID = srcID, invID
	in["source"] = source
	in["source_path"] = sourcePath
	in["limit"] = limit
	in["scm_branch"] = branch
	in["overwrite"] = overwrite
	in["overwrite_vars"] = overwriteVars
	in["verbosity"] = verbosity
	in["inventory"] = b.inventory(invID)
	in["inventory_source"] = nil
	in["project"] = nil
	if srcID != nil {
		var sid int64
		var name string
		var srcProject *int64
		if err := b.q.QueryRow(b.ctx, `SELECT t.id, t.name, s.source_project_id FROM main_inventorysource s JOIN main_unifiedjobtemplate t ON t.id = s.unifiedjobtemplate_ptr_id
			WHERE s.unifiedjobtemplate_ptr_id = $1`, *srcID).Scan(&sid, &name, &srcProject); err != nil {
			b.fail(err)
		} else {
			in["inventory_source"] = map[string]any{"id": sid, "name": name, "source": source}
			in["project"] = b.project(srcProject)
			sub.ProjectID = srcProject
		}
	}
	return nil
}

func (b *inputBuilder) adHocCommand(in map[string]any, sub *Subject, id int64) error {
	var jobType, limit, module, args, extra string
	var forks, verbosity int64
	var become, diff bool
	var invID *int64
	err := b.q.QueryRow(b.ctx, `SELECT job_type, "limit", module_name, module_args, extra_vars, forks, verbosity, become_enabled, diff_mode, inventory_id
		FROM main_adhoccommand WHERE unifiedjob_ptr_id = $1`, id).
		Scan(&jobType, &limit, &module, &args, &extra, &forks, &verbosity, &become, &diff, &invID)
	if err != nil {
		return err
	}
	sub.InventoryID = invID
	// An ad hoc command keeps no organization of its own (nor did the old
	// application's): it is its inventory's, for the document and for
	// organization scopes.
	if sub.OrganizationID == nil && invID != nil {
		var orgID *int64
		if err := b.q.QueryRow(b.ctx, `SELECT (SELECT organization_id FROM main_inventory WHERE id = $1)`, *invID).Scan(&orgID); err != nil {
			return err
		}
		if orgID != nil {
			sub.OrganizationID = orgID
			in["organization"] = b.organization(orgID)
		}
	}
	in["job_type"] = jobType
	in["limit"] = limit
	in["module_name"] = module
	in["module_args"] = args
	in["extra_vars"] = redactedVars(extra, nil)
	in["forks"] = forks
	in["verbosity"] = verbosity
	in["become_enabled"] = become
	in["diff_mode"] = diff
	in["inventory"] = b.inventory(invID)
	return nil
}

func (b *inputBuilder) systemJob(in map[string]any, id int64) error {
	var jobType, extra string
	var tmplID *int64
	if err := b.q.QueryRow(b.ctx, `SELECT job_type, extra_vars, system_job_template_id FROM main_systemjob WHERE unifiedjob_ptr_id = $1`, id).Scan(&jobType, &extra, &tmplID); err != nil {
		return err
	}
	in["job_type"] = jobType
	in["extra_vars"] = redactedVars(extra, nil)
	in["system_job_template"] = b.named(`SELECT id, name FROM main_unifiedjobtemplate WHERE id = $1`, tmplID)
	return nil
}

func (b *inputBuilder) workflowJob(in map[string]any, sub *Subject, id int64) error {
	var extra string
	var prompts, surveyPasswords []byte
	var tmplID, invID, jtID *int64
	var sliced, bulk bool
	if err := b.q.QueryRow(b.ctx, `SELECT extra_vars, char_prompts::text, survey_passwords::text, workflow_job_template_id, inventory_id, is_sliced_job, is_bulk_job, job_template_id
		FROM main_workflowjob WHERE unifiedjob_ptr_id = $1`, id).Scan(&extra, &prompts, &surveyPasswords, &tmplID, &invID, &sliced, &bulk, &jtID); err != nil {
		return err
	}
	// A sliced or federated job template launch is a workflow job of its
	// job template.
	sub.InventoryID, sub.JobTemplateID = invID, jtID
	in["job_template"] = b.named(`SELECT id, name FROM main_unifiedjobtemplate WHERE id = $1`, jtID)
	if tmplID != nil {
		sub.WorkflowTemplateIDs = append(sub.WorkflowTemplateIDs, *tmplID)
	}
	charPrompts := map[string]any{}
	_ = json.Unmarshal(prompts, &charPrompts)
	str := func(k string) string { s, _ := charPrompts[k].(string); return s }
	in["extra_vars"] = redactedVars(extra, surveyPasswords)
	in["limit"] = str("limit")
	in["scm_branch"] = str("scm_branch")
	in["job_tags"] = str("job_tags")
	in["skip_tags"] = str("skip_tags")
	in["is_sliced_job"] = sliced
	in["is_bulk_job"] = bulk
	in["inventory"] = b.inventory(invID)
	in["workflow_job_template"] = b.named(`SELECT id, name FROM main_unifiedjobtemplate WHERE id = $1`, tmplID)
	return nil
}

// redactedVars parses extra_vars (JSON or YAML) and hides survey
// passwords and encrypted values, as display_extra_vars did. Unparseable
// text reads as an empty object.
func redactedVars(text string, surveyPasswords []byte) map[string]any {
	out := map[string]any{}
	if strings.TrimSpace(text) == "" {
		return out
	}
	var v any
	if err := json.Unmarshal([]byte(text), &v); err != nil {
		y, yerr := pyyaml.Load(text)
		if yerr != nil {
			return out
		}
		v = pyyaml.Plain(y)
	}
	m, ok := v.(map[string]any)
	if !ok {
		return out
	}
	hidden := map[string]any{}
	_ = json.Unmarshal(surveyPasswords, &hidden)
	for k, val := range m {
		if _, ok := hidden[k]; ok {
			out[k] = "$encrypted$"
			continue
		}
		out[k] = redactEncrypted(val)
	}
	return out
}

func redactEncrypted(v any) any {
	switch t := v.(type) {
	case string:
		if crypto.IsEncrypted(t) {
			return "$encrypted$"
		}
	case map[string]any:
		for k, x := range t {
			t[k] = redactEncrypted(x)
		}
	case []any:
		for i, x := range t {
			t[i] = redactEncrypted(x)
		}
	}
	return v
}
