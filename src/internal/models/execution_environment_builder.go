package models

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ctrliq/ascender/internal/db"
)

// ExecutionEnvironmentBuilder is a main_executionenvironmentbuilder row:
// what to build an execution environment from (a definition file in a
// project) and what to tag and push the result as.
type ExecutionEnvironmentBuilder struct {
	ID                       int64
	Created                  time.Time
	Modified                 time.Time
	Name                     string
	Description              string
	Image                    string
	Tag                      string
	ExecutionEnvironmentFile string
	CreatedByID              *int64
	ModifiedByID             *int64
	CredentialID             *int64
	OrganizationID           int64
	ProjectID                *int64
	AdminRoleID, ReadRoleID  *int64
}

// ExecutionEnvironmentBuilderRoleFields in declaration order.
var ExecutionEnvironmentBuilderRoleFields = []string{"admin_role", "read_role"}

// ExecutionEnvironmentBuilderColumns selects with alias "eb".
const ExecutionEnvironmentBuilderColumns = `eb.id, eb.created, eb.modified, eb.name, eb.description, eb.image, eb.tag, eb.execution_environment_file,
	eb.created_by_id, eb.modified_by_id, eb.credential_id, eb.organization_id, eb.project_id, eb.admin_role_id, eb.read_role_id`

// ScanExecutionEnvironmentBuilder reads a row produced with
// ExecutionEnvironmentBuilderColumns.
func ScanExecutionEnvironmentBuilder(r pgx.Row) (*ExecutionEnvironmentBuilder, error) {
	b := &ExecutionEnvironmentBuilder{}
	err := r.Scan(&b.ID, &b.Created, &b.Modified, &b.Name, &b.Description, &b.Image, &b.Tag, &b.ExecutionEnvironmentFile,
		&b.CreatedByID, &b.ModifiedByID, &b.CredentialID, &b.OrganizationID, &b.ProjectID, &b.AdminRoleID, &b.ReadRoleID)
	if err != nil {
		return nil, err
	}
	return b, nil
}

// GetExecutionEnvironmentBuilder loads one row.
func GetExecutionEnvironmentBuilder(ctx context.Context, q db.Querier, id int64) (*ExecutionEnvironmentBuilder, error) {
	return ScanExecutionEnvironmentBuilder(q.QueryRow(ctx, `SELECT `+ExecutionEnvironmentBuilderColumns+` FROM main_executionenvironmentbuilder eb WHERE eb.id = $1`, id))
}

// ExecutionEnvironmentBuildersByID loads the builders with the given ids
// in one query, keyed by id; an id with no builder is left out.
func ExecutionEnvironmentBuildersByID(ctx context.Context, q db.Querier, ids []int64) (map[int64]*ExecutionEnvironmentBuilder, error) {
	out := map[int64]*ExecutionEnvironmentBuilder{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT `+ExecutionEnvironmentBuilderColumns+` FROM main_executionenvironmentbuilder eb WHERE eb.id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		b, err := ScanExecutionEnvironmentBuilder(rows)
		if err != nil {
			return nil, err
		}
		out[b.ID] = b
	}
	return out, rows.Err()
}

// Roles maps the role fields to their ids.
func (b *ExecutionEnvironmentBuilder) Roles() map[string]int64 {
	out := map[string]int64{}
	if b.AdminRoleID != nil {
		out["admin_role"] = *b.AdminRoleID
	}
	if b.ReadRoleID != nil {
		out["read_role"] = *b.ReadRoleID
	}
	return out
}

// InsertExecutionEnvironmentBuilder inserts b with its implicit roles
// (admin_role under the organization's execution environment admins and
// the system administrator, read_role under its auditors, the system
// auditor and admin_role), setting ID, Created, Modified and the roles.
func InsertExecutionEnvironmentBuilder(ctx context.Context, tx pgx.Tx, cts *ContentTypes, b *ExecutionEnvironmentBuilder) error {
	if err := tx.QueryRow(ctx, `INSERT INTO main_executionenvironmentbuilder (created, modified, description, name, image, tag, execution_environment_file, created_by_id, modified_by_id, credential_id, organization_id, project_id)
		VALUES (now(), now(), $1, $2, $3, $4, $5, $6, $7, $8, $9, $10) RETURNING id, created, modified`,
		b.Description, b.Name, b.Image, b.Tag, b.ExecutionEnvironmentFile, b.CreatedByID, b.ModifiedByID, b.CredentialID, b.OrganizationID, b.ProjectID).Scan(&b.ID, &b.Created, &b.Modified); err != nil {
		return err
	}
	roles, err := RoleFactory{CT: cts}.CreateRoles(ctx, tx, "executionenvironmentbuilder", cts.ID("main.executionenvironmentbuilder"), b.ID, ExecutionEnvironmentBuilderRoleFields, builderOrgLookup(ctx, tx, b.OrganizationID))
	if err != nil {
		return err
	}
	admin, read := roles["admin_role"], roles["read_role"]
	b.AdminRoleID, b.ReadRoleID = &admin, &read
	_, err = tx.Exec(ctx, `UPDATE main_executionenvironmentbuilder SET admin_role_id = $2, read_role_id = $3 WHERE id = $1`, b.ID, admin, read)
	return err
}

// UpdateExecutionEnvironmentBuilder saves the editable fields of b. When
// its organization changed, its roles take the new organization's roles as
// parents in place of the old one's.
func UpdateExecutionEnvironmentBuilder(ctx context.Context, tx pgx.Tx, b *ExecutionEnvironmentBuilder, orgChanged bool) error {
	if err := tx.QueryRow(ctx, `UPDATE main_executionenvironmentbuilder SET modified = now(), description = $2, name = $3, image = $4, tag = $5, execution_environment_file = $6,
		modified_by_id = $7, credential_id = $8, project_id = $9, organization_id = $10 WHERE id = $1 RETURNING modified`,
		b.ID, b.Description, b.Name, b.Image, b.Tag, b.ExecutionEnvironmentFile, b.ModifiedByID, b.CredentialID, b.ProjectID, b.OrganizationID).Scan(&b.Modified); err != nil {
		return err
	}
	if !orgChanged {
		return nil
	}
	return RelinkParentRole(ctx, tx, "executionenvironmentbuilder", b.Roles(), "organization", builderOrgLookup(ctx, tx, b.OrganizationID))
}

// builderOrgLookup resolves a builder's "organization.<role>" parents.
func builderOrgLookup(ctx context.Context, tx pgx.Tx, orgID int64) ParentLookup {
	return func(spec string) *int64 {
		var id *int64
		switch spec {
		case "organization.execution_environment_admin_role", "organization.auditor_role":
			_ = tx.QueryRow(ctx, `SELECT `+strings.TrimPrefix(spec, "organization.")+`_id FROM main_organization WHERE id = $1`, orgID).Scan(&id)
		}
		return id
	}
}

// DeleteExecutionEnvironmentBuilder removes a builder, its roles and its
// builds. The builds' events stay in their partitions, as every deleted
// job's do, until the cleanup drops the partition.
func DeleteExecutionEnvironmentBuilder(ctx context.Context, tx pgx.Tx, id int64, cts *ContentTypes, cascader *Cascader) error {
	if err := DeleteRolesFor(ctx, tx, cts.ID("main.executionenvironmentbuilder"), id); err != nil {
		return err
	}
	return cascader.Delete(ctx, tx, "main_executionenvironmentbuilder", "id", []int64{id})
}

// CreateExecutionEnvironmentBuild is the builder's create_build: a build
// in pending, named after the builder, in its organization, with its
// dependencies still to process (its project's update on launch, run by
// the build's task as a job's is) and the impact of one fork. Its instance
// group is chosen when it is claimed: the control plane's, or one of the
// builder's instance groups.
func CreateExecutionEnvironmentBuild(ctx context.Context, tx pgx.Tx, cts *ContentTypes, b *ExecutionEnvironmentBuilder, userID *int64, launchType string) (int64, error) {
	// The builder's instance groups, in order, are where the build may run;
	// without any (NULL) it runs on the control plane.
	groups, err := ExecutionEnvironmentBuilderInstanceGroups(ctx, tx, b.ID)
	if err != nil {
		return 0, err
	}
	var groupsCache *string
	if len(groups) > 0 {
		raw, _ := json.Marshal(groups)
		v := string(raw)
		groupsCache = &v
	}
	var id int64
	err = tx.QueryRow(ctx, `INSERT INTO main_unifiedjob (created, modified, description, name, old_pk, launch_type, cancel_flag, status, failed, started, finished, elapsed,
		job_args, job_cwd, job_explanation, start_args, result_stdout_text, result_traceback, celery_task_id, created_by_id, modified_by_id, polymorphic_ctype_id, schedule_id,
		unified_job_template_id, execution_node, instance_group_id, emitted_events, controller_node, canceled_on, dependencies_processed, organization_id, execution_environment_id,
		installed_collections, ansible_version, work_unit_id, host_status_counts, preferred_instance_groups_cache, task_impact, job_env)
		VALUES (now(), now(), '', $1, NULL, $2, false, 'pending', false, NULL, NULL, 0, '', '', '', '', '', '', '', $3, $3, $4, NULL,
		NULL, '', NULL, 0, '', NULL, false, $5, NULL, '{}'::jsonb, '', '', NULL, $6::jsonb, 1, '{}'::jsonb) RETURNING id`,
		b.Name, launchType, userID, cts.ID("main.executionenvironmentbuilderbuild"), b.OrganizationID, groupsCache).Scan(&id)
	if err != nil {
		return 0, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO main_executionenvironmentbuilderbuild (unifiedjob_ptr_id, scm_revision, execution_environment_builder_id, source_project_update_id) VALUES ($1, '', $2, NULL)`, id, b.ID)
	return id, err
}

// ExecutionEnvironmentBuilderInstanceGroups are the ids of the instance
// groups a builder's builds run in, in its order.
func ExecutionEnvironmentBuilderInstanceGroups(ctx context.Context, q db.Querier, builderID int64) ([]int64, error) {
	return ScanIDs(ctx, q, `SELECT instancegroup_id FROM main_executionenvironmentbuilderinstancegroupmembership WHERE executionenvironmentbuilder_id = $1 ORDER BY position, id`, builderID)
}

// ExecutionEnvironmentBuild is a build's own columns.
type ExecutionEnvironmentBuild struct {
	ID                    int64
	BuilderID             int64
	SCMRevision           string
	SourceProjectUpdateID *int64
}

// GetExecutionEnvironmentBuild loads a build's own row.
func GetExecutionEnvironmentBuild(ctx context.Context, q db.Querier, id int64) (*ExecutionEnvironmentBuild, error) {
	b := &ExecutionEnvironmentBuild{ID: id}
	err := q.QueryRow(ctx, `SELECT execution_environment_builder_id, scm_revision, source_project_update_id FROM main_executionenvironmentbuilderbuild WHERE unifiedjob_ptr_id = $1`, id).
		Scan(&b.BuilderID, &b.SCMRevision, &b.SourceProjectUpdateID)
	if err != nil {
		return nil, err
	}
	return b, nil
}

// executionEnvironmentDefinitionNames are the names ansible-builder's
// definition files go by in a project.
var executionEnvironmentDefinitionNames = map[string]bool{"execution-environment.yml": true, "execution-environment.yaml": true}

// ExecutionEnvironmentDefinitions is Project.execution_environment_definitions:
// the files named execution-environment.yml or .yaml in a project
// checkout, relative to it, in the directories skip_directory lets
// through, sorted case-insensitively. Links to directories are not
// followed, as os.walk's default did not.
func ExecutionEnvironmentDefinitions(projectPath string) []string {
	out := []string{}
	if projectPath == "" {
		return out
	}
	walkProject(projectPath, false, func(dir string, files []string) bool {
		if skipInventoryDirectory(dir) {
			return true
		}
		for _, name := range files {
			if !executionEnvironmentDefinitionNames[name] {
				continue
			}
			if rel, err := relSlash(projectPath, dir, name); err == nil {
				out = append(out, rel)
			}
		}
		return true
	})
	sortCaseInsensitive(out)
	return out
}

// ProjectExecutionEnvironmentFiles is the definition files a project
// offers a builder (ProjectExecutionEnvironmentFilesSerializer): an SCM
// project's as of its last check update, a manual project's read from its
// directory now.
func ProjectExecutionEnvironmentFiles(ctx context.Context, q db.Querier, projectsRoot string, p *Project) ([]string, error) {
	if p.SCMType == "" {
		return ExecutionEnvironmentDefinitions(ProjectPath(projectsRoot, p.LocalPath)), nil
	}
	var raw []byte
	if err := q.QueryRow(ctx, `SELECT execution_environment_files FROM main_project WHERE unifiedjobtemplate_ptr_id = $1`, p.ID).Scan(&raw); err != nil {
		return nil, err
	}
	out := []string{}
	_ = json.Unmarshal(raw, &out)
	if out == nil {
		out = []string{}
	}
	return out, nil
}

// relSlash is the path of name in dir relative to root, with forward
// slashes.
func relSlash(root, dir, name string) (string, error) {
	rel, err := filepath.Rel(root, filepath.Join(dir, name))
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(rel), nil
}
