package api

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ctrliq/ascender/internal/activity"
	"github.com/ctrliq/ascender/internal/auth"
	"github.com/ctrliq/ascender/internal/db"
	"github.com/ctrliq/ascender/internal/extlog"
	"github.com/ctrliq/ascender/internal/models"
	"github.com/ctrliq/ascender/internal/redact"
)

// Execution environment builders (docs/execution_environment_builder.md):
// a builder names a definition file in a project and the image to tag and
// push what ansible-builder builds from it, and each launch of it is a
// build, a unified job of its own type that runs on the control plane.
// Access follows ExecutionEnvironmentBuilderAccess: the builder's
// organization's execution environment admins manage and run it, its
// auditors read it, and creating or changing one needs use of its project
// and registry credential too.

// eeBuilderFields are a builder's filterable fields under alias eb.
var eeBuilderFields = eeBuilderFieldsAlias("eb")

// eeBuilderFieldsAlias are a builder's filterable fields under alias a,
// its relations' joins under aliases that start with a: a build's
// filters follow its builder with them.
func eeBuilderFieldsAlias(a string) *FieldSet {
	join := func(alias, table, col string) string {
		return "LEFT JOIN " + table + " " + alias + " ON " + alias + ".id = " + a + "." + col
	}
	return &FieldSet{Model: "ExecutionEnvironmentBuilder", Fields: map[string]Field{
		"id": {SQL: a + ".id", Kind: KindInt}, "name": {SQL: a + ".name"}, "description": {SQL: a + ".description"},
		"image": {SQL: a + ".image"}, "tag": {SQL: a + ".tag"}, "execution_environment_file": {SQL: a + ".execution_environment_file"},
		"created": {SQL: a + ".created", Kind: KindDateTime}, "modified": {SQL: a + ".modified", Kind: KindDateTime},
		"organization": {SQL: a + ".organization_id", Kind: KindFK, Rel: &Relation{Alias: a + "o", Join: join(a+"o", "main_organization", "organization_id"), Target: func() *FieldSet { return orgFieldsAlias(a + "o") }}},
		"credential":   {SQL: a + ".credential_id", Kind: KindFK, Rel: &Relation{Alias: a + "c", Join: join(a+"c", "main_credential", "credential_id"), Target: func() *FieldSet { return credentialFieldsAlias(a + "c") }}},
		"project":      {SQL: a + ".project_id", Kind: KindFK, Rel: &Relation{Alias: a + "p", Join: join(a+"p", "main_unifiedjobtemplate", "project_id"), Target: func() *FieldSet { return namedFieldsAlias(a+"p", "project") }}},
		"created_by":   {SQL: a + ".created_by_id", Kind: KindFK, Rel: &Relation{Alias: a + "cb", Join: join(a+"cb", "auth_user", "created_by_id"), Target: func() *FieldSet { return userFieldsAlias(a + "cb") }}},
		"modified_by":  {SQL: a + ".modified_by_id", Kind: KindFK, Rel: &Relation{Alias: a + "mb", Join: join(a+"mb", "auth_user", "modified_by_id"), Target: func() *FieldSet { return userFieldsAlias(a + "mb") }}},
	}, SearchFields: []string{"name", "description"}}
}

// eeBuildBuilderField is a build's builder, its column b's, followed into
// the builder's fields under alias b+"b".
func eeBuildBuilderField(b string) Field {
	return Field{SQL: b + ".execution_environment_builder_id", Kind: KindFK, Rel: &Relation{Alias: b + "b",
		Join:   "LEFT JOIN main_executionenvironmentbuilder " + b + "b ON " + b + "b.id = " + b + ".execution_environment_builder_id",
		Target: func() *FieldSet { return eeBuilderFieldsAlias(b + "b") }}}
}

// eeBuildFieldsAlias are a build's fields under the given aliases.
func eeBuildFieldsAlias(uj, b string) *FieldSet {
	f := unifiedJobFieldsAlias(uj).Fields
	f["scm_revision"] = Field{SQL: b + ".scm_revision"}
	f["execution_environment_builder"] = eeBuildBuilderField(b)
	f["source_project_update"] = Field{SQL: b + ".source_project_update_id", Kind: KindFK}
	return &FieldSet{Model: "ExecutionEnvironmentBuilderBuild", Fields: f, SearchFields: []string{"description", "name"}}
}

func init() {
	resourceRegistrars = append(resourceRegistrars, func(s *Server, mux *http.ServeMux) {
		opts := s.optionsFiltered("execution_environment_builders", s.eeBuilderOptionsAllow)
		s.route(mux, "/api/v2/execution_environment_builders/{$}", methodMap{"GET": s.eeBuilderList, "POST": s.eeBuilderCreate}, opts)
		s.route(mux, "/api/v2/execution_environment_builders/{id}/{$}", methodMap{"GET": s.eeBuilderDetail, "PUT": s.eeBuilderUpdate, "PATCH": s.eeBuilderUpdate, "DELETE": s.eeBuilderDelete}, opts)
		s.route(mux, "/api/v2/execution_environment_builders/{id}/copy/{$}", methodMap{"GET": s.eeBuilderCanCopy, "POST": s.eeBuilderCopy}, s.optionsExact("execution_environment_copy"))
		s.route(mux, "/api/v2/execution_environment_builders/{id}/launch/{$}", methodMap{"GET": s.eeBuilderLaunchView, "POST": s.eeBuilderLaunch}, s.optionsFor("execution_environment_builder_launch"))
		s.route(mux, "/api/v2/execution_environment_builders/{id}/builds/{$}", methodMap{"GET": s.eeBuilderBuilds}, s.optionsFor("builds"))
		s.route(mux, "/api/v2/execution_environment_builders/{id}/instance_groups/{$}", methodMap{"GET": s.eeBuilderInstanceGroups, "POST": s.eeBuilderInstanceGroupsAttach}, s.optionsFor("instance_groups"))
		s.route(mux, "/api/v2/execution_environment_builders/{id}/access_list/{$}", methodMap{"GET": s.accessListRoute("main.executionenvironmentbuilder", eeBuilderObj.parentCheck(s))}, s.optionsFor("users"))
		s.route(mux, "/api/v2/execution_environment_builders/{id}/object_roles/{$}", methodMap{"GET": s.objectRolesRoute("main.executionenvironmentbuilder", eeBuilderObj.parentCheck(s))}, s.optionsFor("roles"))
		s.route(mux, "/api/v2/organizations/{id}/execution_environment_builders/{$}", methodMap{"GET": s.organizationEEBuilders}, s.optionsFor("execution_environment_builders"))
		s.route(mux, "/api/v2/projects/{id}/execution_environment_files/{$}", methodMap{"GET": s.projectExecutionEnvironmentFiles}, nil)

		s.route(mux, "/api/v2/builds/{$}", methodMap{"GET": s.eeBuildList}, s.optionsFor("builds"))
		s.route(mux, "/api/v2/builds/{id}/{$}", methodMap{"GET": s.eeBuildDetail, "DELETE": s.eeBuildDelete}, s.optionsFor("builds"))
		s.route(mux, "/api/v2/builds/{id}/cancel/{$}", methodMap{"GET": s.eeBuildCancelView, "POST": s.eeBuildCancel}, s.optionsFor("builds"))
		s.route(mux, "/api/v2/builds/{id}/relaunch/{$}", methodMap{"GET": s.eeBuildRelaunchView, "POST": s.eeBuildRelaunch}, s.optionsFor("builds"))
		s.route(mux, "/api/v2/builds/{id}/stdout/{$}", methodMap{"GET": s.eeBuildStdout}, nil)
		s.route(mux, "/api/v2/builds/{id}/events/{$}", methodMap{"GET": s.eeBuildEvents}, s.optionsFor("build_events"))
	})
}

// eeBuilderObj is a builder its reader (read_role) may see.
var eeBuilderObj = &pathObject[*models.ExecutionEnvironmentBuilder]{
	model: "ExecutionEnvironmentBuilder",
	get:   models.GetExecutionEnvironmentBuilder,
	readable: func(c *SerCtx, b *models.ExecutionEnvironmentBuilder) bool {
		return c.HasRole(b.ReadRoleID)
	},
}

// eeBuilderAccess: the builders whose read_role the user holds.
func (s *Server) eeBuilderAccess(q *Query, u *auth.User) {
	q.And("eb.id IN (" + accessibleSQL(q, u.ID, s.CT.ID("main.executionenvironmentbuilder"), "read_role") + ")")
}

func (s *Server) eeBuilderList(w http.ResponseWriter, r *http.Request) error {
	return s.eeBuilderListWith(w, r, nil)
}

func (s *Server) organizationEEBuilders(w http.ResponseWriter, r *http.Request) error {
	_, o, err := organizationObj.fromPath(s, r, false)
	if err != nil {
		return err
	}
	return s.eeBuilderListWith(w, r, func(q *Query) { q.And("eb.organization_id = " + q.Arg(o.ID)) })
}

func (s *Server) eeBuilderListWith(w http.ResponseWriter, r *http.Request, extra func(q *Query)) error {
	spec := ListSpec{Model: "ExecutionEnvironmentBuilder", From: "main_executionenvironmentbuilder eb", Columns: models.ExecutionEnvironmentBuilderColumns, PK: "eb.id",
		Fields: eeBuilderFields, DefaultOrder: []string{"id"}, Access: s.eeBuilderAccess}
	builders, count, page, err := runListOf(s, r, spec, extra, models.ScanExecutionEnvironmentBuilder)
	if err != nil {
		return err
	}
	c := s.NewSerCtx(r, false)
	// The page's organizations, projects, credentials and users, each in
	// one query.
	var orgs, projects, creds, users []int64
	for _, b := range builders {
		orgs = append(orgs, b.OrganizationID)
		for _, p := range []struct {
			to *[]int64
			id *int64
		}{{&projects, b.ProjectID}, {&creds, b.CredentialID}, {&users, b.CreatedByID}, {&users, b.ModifiedByID}} {
			if p.id != nil {
				*p.to = append(*p.to, *p.id)
			}
		}
	}
	c.logLoad(c.PreloadOrgs(orgs))
	c.logLoad(c.PreloadProjects(projects))
	c.logLoad(c.PreloadCredentials(creds))
	c.logLoad(c.PreloadUsers(users))
	results := make([]any, 0, len(builders))
	for _, b := range builders {
		results = append(results, s.serializeEEBuilder(c, b))
	}
	WriteJSON(w, 200, Paginate(r, page, count, results))
	return nil
}

func (s *Server) eeBuilderDetail(w http.ResponseWriter, r *http.Request) error {
	_, b, err := eeBuilderObj.fromPath(s, r, false)
	if err != nil {
		return err
	}
	WriteJSON(w, 200, s.serializeEEBuilder(s.NewSerCtx(r, true), b))
	return nil
}

// serializeEEBuilder is ExecutionEnvironmentBuilderSerializer.
func (s *Server) serializeEEBuilder(c *SerCtx, b *models.ExecutionEnvironmentBuilder) *OMap {
	related := NewOMap()
	setURL(related, "created_by", "users", b.CreatedByID)
	setURL(related, "modified_by", "users", b.ModifiedByID)
	for _, sub := range []string{"builds", "launch", "copy", "instance_groups", "access_list", "object_roles", "activity_stream"} {
		related.Set(sub, SubURL("execution_environment_builders", b.ID, sub))
	}
	related.Set("organization", URLFor("organizations", b.OrganizationID))
	setURL(related, "project", "projects", b.ProjectID)
	setURL(related, "credential", "credentials", b.CredentialID)
	summary := NewOMap()
	org := b.OrganizationID
	c.putSummary(summary, "organization", c.OrgSummary, &org)
	c.putSummary(summary, "project", c.ProjectSummary, b.ProjectID)
	c.putSummary(summary, "credential", c.CredentialSummary, b.CredentialID)
	c.putSummary(summary, "created_by", c.UserSummary, b.CreatedByID)
	c.putSummary(summary, "modified_by", c.UserSummary, b.ModifiedByID)
	if c.WantSummary("object_roles") {
		roles := b.Roles()
		summary.Set("object_roles", c.RolesSummary("execution environment builder", models.ExecutionEnvironmentBuilderRoleFields, func(f string) *int64 {
			if id, ok := roles[f]; ok {
				return &id
			}
			return nil
		}))
	}
	if c.WantSummary("user_capabilities") {
		admin := c.User != nil && c.HasRole(b.AdminRoleID)
		write := admin && c.User.CanWrite()
		// The request's roles, held already, answer the copy check.
		copyable := write && eeBuilderCanAdd(c.User, c.HasRoleOn, b.OrganizationID, b.ProjectID, b.CredentialID)
		summary.Set("user_capabilities", Caps("start", admin, "edit", write, "delete", write, "copy", copyable))
	}
	o := Base(NewOMap(), b.ID, "execution_environment_builder", URLFor("execution_environment_builders", b.ID), related, summary, b.Created, b.Modified, b.Name, b.Description)
	o.Set("organization", b.OrganizationID).Set("project", models.NullableID(b.ProjectID)).Set("execution_environment_file", b.ExecutionEnvironmentFile)
	o.Set("image", b.Image).Set("tag", b.Tag).Set("credential", models.NullableID(b.CredentialID))
	return o
}

// eeBuilderCanAddWith is can_add for a builder of the organization with
// the project and credential: an execution environment admin of the
// organization who may use both.
func (s *Server) eeBuilderCanAddWith(ctx context.Context, u *auth.User, orgID int64, projectID, credentialID *int64) bool {
	if u == nil {
		return false
	}
	return eeBuilderCanAdd(u, func(ctKey string, id int64, field string) bool { return s.userHasRoleOn(ctx, u.ID, ctKey, id, field) }, orgID, projectID, credentialID)
}

// eeBuilderCanAdd is eeBuilderCanAddWith with has answering whether the
// user holds a role on an object.
func eeBuilderCanAdd(u *auth.User, has func(ctKey string, id int64, field string) bool, orgID int64, projectID, credentialID *int64) bool {
	if u == nil {
		return false
	}
	if u.IsSuperuser {
		return true
	}
	if !has("main.organization", orgID, "execution_environment_admin_role") {
		return false
	}
	if projectID != nil && !has("main.project", *projectID, "use_role") {
		return false
	}
	return credentialID == nil || has("main.credential", *credentialID, "use_role")
}

func (s *Server) eeBuilderOptionsAllow(r *http.Request, u *auth.User, method string) bool {
	if !u.CanWrite() {
		return false
	}
	if method == "POST" {
		if u.IsSuperuser {
			return true
		}
		q := NewQuery()
		var ok bool
		_ = db.Tolerant(s.Q()).QueryRow(r.Context(), "SELECT EXISTS ("+accessibleSQL(q, u.ID, s.CT.ID("main.organization"), "execution_environment_admin_role")+")", q.Args...).Scan(&ok)
		return ok
	}
	_, b, err := eeBuilderObj.fromPath(s, r, false)
	return err == nil && s.NewSerCtx(r, true).HasRole(b.AdminRoleID)
}

// imageHasTag reports an image name that ends in a tag or a digest: a
// colon in its last path component (one before the first slash is a
// registry's port), or an @.
func imageHasTag(image string) bool {
	return strings.Contains(image, "@") || strings.Contains(image[strings.LastIndex(image, "/")+1:], ":")
}

// imageTagRe is the builder's tag validator.
var imageTagRe = regexp.MustCompile(`^[\w][\w.-]{0,127}$`)

// eeBuilderFromForm validates ExecutionEnvironmentBuilderSerializer's
// fields onto b. It returns whether the organization changed.
func (s *Server) eeBuilderFromForm(r *http.Request, f *Form, b *models.ExecutionEnvironmentBuilder) bool {
	ctx := r.Context()
	b.Name = f.String("name", true, 512, b.Name)
	b.Description = f.String("description", false, 0, b.Description)
	orgChanged := false
	var cur *int64
	if b.OrganizationID != 0 {
		org := b.OrganizationID
		cur = &org
	}
	if id, set := f.ID("organization", cur, true, s.existsIn(ctx, "main_organization")); set && id != nil {
		orgChanged = b.OrganizationID != 0 && *id != b.OrganizationID
		b.OrganizationID = *id
	}
	if id, set := f.ID("project", b.ProjectID, true, s.existsBy(ctx, "main_project", "unifiedjobtemplate_ptr_id")); set {
		b.ProjectID = id
	}
	b.ExecutionEnvironmentFile = f.String("execution_environment_file", true, 1024, b.ExecutionEnvironmentFile)
	image := f.String("image", true, 1024, b.Image)
	if f.Has("image") && !f.Errs.Has("image") && !containerImageRe.MatchString(image) {
		f.Errs.Add("image", fmt.Sprintf("The container image name %s is not valid", image))
	} else if f.Has("image") && !f.Errs.Has("image") && imageHasTag(image) {
		// The build appends the builder's tag to the image.
		f.Errs.Add("image", fmt.Sprintf("The container image name %s includes a tag or digest; set the tag in the tag field.", image))
	} else {
		b.Image = image
	}
	if b.Tag == "" {
		b.Tag = "latest"
	}
	tag := f.String("tag", false, 128, b.Tag)
	if f.Has("tag") && !f.Errs.Has("tag") && !imageTagRe.MatchString(tag) {
		f.Errs.Add("tag", "Enter a valid image tag.")
	} else {
		b.Tag = tag
	}
	if id, set := f.ID("credential", b.CredentialID, false, s.existsIn(ctx, "main_credential")); set {
		if id != nil {
			var kind *string
			_ = db.Tolerant(s.Q()).QueryRow(ctx, `SELECT ct.namespace FROM main_credential c JOIN main_credentialtype ct ON ct.id = c.credential_type_id WHERE c.id = $1`, *id).Scan(&kind)
			if kind == nil || *kind != "registry" {
				f.Errs.Add("credential", "Only Container Registry credentials can be associated with an Execution Environment Builder.")
			}
		}
		b.CredentialID = id
	}
	// The check a job template makes of its playbook: an SCM project lists
	// what its last sync found, a manual one is read from disk.
	if b.ProjectID != nil && b.ExecutionEnvironmentFile != "" && !f.Errs.Has("project") && !f.Errs.Has("execution_environment_file") {
		if p, err := models.GetProject(ctx, s.Q(), *b.ProjectID); err == nil && p != nil {
			files, err := models.ProjectExecutionEnvironmentFiles(ctx, s.Q(), s.Cfg.ProjectsRoot, p)
			if err == nil && !slices.Contains(files, b.ExecutionEnvironmentFile) {
				f.Errs.Add("execution_environment_file", "Execution environment file not found for project.")
			}
		}
	}
	return orgChanged
}

func (s *Server) eeBuilderNameTaken(ctx context.Context, name string, exclude int64) (bool, error) {
	return db.Exists(ctx, s.Q(), `SELECT 1 FROM main_executionenvironmentbuilder WHERE name = $1 AND id <> $2`, name, exclude)
}

// eeBuilderChanges is model_to_dict with the serializer's writable fields.
func (s *Server) eeBuilderChanges(ctx context.Context, q db.Querier, b *models.ExecutionEnvironmentBuilder) map[string]any {
	ref := func(sql string, id *int64) any { return s.nameRefCtx(ctx, q, sql, id) }
	org := b.OrganizationID
	return map[string]any{"name": b.Name, "description": b.Description, "organization": ref(`SELECT name FROM main_organization WHERE id = $1`, &org),
		"project": ref(`SELECT name FROM main_unifiedjobtemplate WHERE id = $1`, b.ProjectID), "execution_environment_file": b.ExecutionEnvironmentFile,
		"image": b.Image, "tag": b.Tag, "credential": ref(`SELECT name FROM main_credential WHERE id = $1`, b.CredentialID), "id": b.ID}
}

// eeBuilderRelatedAllowed is check_related for a write: the user must be
// an execution environment admin of the organization sent, and may use the
// project and credential sent. A related object not in the body (or, for a
// change, the same as before) is not checked.
func (s *Server) eeBuilderRelatedAllowed(ctx context.Context, u *auth.User, body *OMap, current *models.ExecutionEnvironmentBuilder) (bool, error) {
	if u.IsSuperuser {
		return true, nil
	}
	check := func(field, table, pk, model, ctKey, role string, cur *int64, mandatory bool) (bool, error) {
		id, err := s.relatedFromDataBy(ctx, body, field, table, pk, model)
		if err != nil {
			return false, err
		}
		if id == nil {
			if !body.Has(field) && cur != nil {
				return true, nil
			}
			return !mandatory, nil
		}
		if cur != nil && *cur == *id {
			return true, nil
		}
		return s.userHasRoleOn(ctx, u.ID, ctKey, *id, role), nil
	}
	var org, project, cred *int64
	if current != nil {
		o := current.OrganizationID
		org, project, cred = &o, current.ProjectID, current.CredentialID
	}
	for _, c := range []struct {
		field, table, pk, model, ct, role string
		cur                               *int64
		mandatory                         bool
	}{
		{"organization", "main_organization", "id", "Organization", "main.organization", "execution_environment_admin_role", org, true},
		{"project", "main_project", "unifiedjobtemplate_ptr_id", "Project", "main.project", "use_role", project, false},
		{"credential", "main_credential", "id", "Credential", "main.credential", "use_role", cred, false},
	} {
		ok, err := check(c.field, c.table, c.pk, c.model, c.ct, c.role, c.cur, c.mandatory)
		if err != nil || !ok {
			return false, err
		}
	}
	return true, nil
}

func (s *Server) eeBuilderCreate(w http.ResponseWriter, r *http.Request) error {
	u, err := RequireWrite(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	body, err := ReadBody(r)
	if err != nil {
		return err
	}
	if !u.IsSuperuser {
		if body.Len() == 0 {
			if !s.eeBuilderOptionsAllow(r, u, "POST") {
				return ErrForbidden
			}
		} else if ok, err := s.eeBuilderRelatedAllowed(ctx, u, body, nil); err != nil {
			return err
		} else if !ok {
			return ErrForbidden
		}
	}
	b := &models.ExecutionEnvironmentBuilder{CreatedByID: &u.ID, ModifiedByID: &u.ID}
	f := NewForm(body, false)
	s.eeBuilderFromForm(r, f, b)
	if err := f.Err(); err != nil {
		return err
	}
	if taken, err := s.eeBuilderNameTaken(ctx, b.Name, 0); err != nil {
		return err
	} else if taken {
		return FieldErrors{"name": {"Execution environment builder with this Name already exists."}}.Err()
	}
	if err := s.DB.Tx(ctx, func(tx pgx.Tx) error {
		if err := models.InsertExecutionEnvironmentBuilder(ctx, tx, s.CT, b); err != nil {
			return err
		}
		return s.Activity.Record(ctx, tx, activity.Entry{Operation: "create", Object1: "execution_environment_builder", Changes: s.eeBuilderChanges(ctx, tx, b), ActorID: &u.ID,
			Links: map[string]int64{"execution_environment_builder": b.ID}})
	}); err != nil {
		return err
	}
	w.Header().Set("Location", URLFor("execution_environment_builders", b.ID))
	WriteJSON(w, http.StatusCreated, s.serializeEEBuilder(s.NewSerCtx(r, true), b))
	return nil
}

func (s *Server) eeBuilderUpdate(w http.ResponseWriter, r *http.Request) error {
	u, b, err := eeBuilderObj.fromPath(s, r, true)
	if err != nil {
		return err
	}
	ctx := r.Context()
	body, err := ReadBody(r)
	if err != nil {
		return err
	}
	if !s.NewSerCtx(r, true).HasRole(b.AdminRoleID) {
		return ErrForbidden
	}
	if ok, err := s.eeBuilderRelatedAllowed(ctx, u, body, b); err != nil {
		return err
	} else if !ok {
		return ErrForbidden
	}
	before := s.eeBuilderChanges(ctx, s.Q(), b)
	b.ModifiedByID = &u.ID
	f := NewForm(body, r.Method == http.MethodPatch)
	orgChanged := s.eeBuilderFromForm(r, f, b)
	if err := f.Err(); err != nil {
		return err
	}
	if taken, err := s.eeBuilderNameTaken(ctx, b.Name, b.ID); err != nil {
		return err
	} else if taken {
		return FieldErrors{"name": {"Execution environment builder with this Name already exists."}}.Err()
	}
	if err := s.DB.Tx(ctx, func(tx pgx.Tx) error {
		if err := models.UpdateExecutionEnvironmentBuilder(ctx, tx, b, orgChanged); err != nil {
			return err
		}
		changes := diffChanges(before, s.eeBuilderChanges(ctx, tx, b))
		if len(changes) == 0 {
			return nil
		}
		return s.Activity.Record(ctx, tx, activity.Entry{Operation: "update", Object1: "execution_environment_builder", Changes: changes, ActorID: &u.ID,
			Links: map[string]int64{"execution_environment_builder": b.ID}})
	}); err != nil {
		return err
	}
	WriteJSON(w, 200, s.serializeEEBuilder(s.NewSerCtx(r, true), b))
	return nil
}

// eeBuilderJobsCond selects a builder's builds, for the delete check.
const eeBuilderJobsCond = `id IN (SELECT unifiedjob_ptr_id FROM main_executionenvironmentbuilderbuild WHERE execution_environment_builder_id = $1)`

func (s *Server) eeBuilderDelete(w http.ResponseWriter, r *http.Request) error {
	u, b, err := eeBuilderObj.fromPath(s, r, true)
	if err != nil {
		return err
	}
	if !s.NewSerCtx(r, true).HasRole(b.AdminRoleID) {
		return ErrForbidden
	}
	ctx := r.Context()
	// A builder whose build is running keeps it: the build would lose
	// its rows under it.
	if err := s.checkRelatedActiveJobs(ctx, eeBuilderJobsCond, b.ID); err != nil {
		return err
	}
	if err := s.DB.Tx(ctx, func(tx pgx.Tx) error {
		if err := s.Activity.Record(ctx, tx, activity.Entry{Operation: "delete", Object1: "execution_environment_builder", Changes: s.eeBuilderChanges(ctx, tx, b), ActorID: &u.ID}); err != nil {
			return err
		}
		return models.DeleteExecutionEnvironmentBuilder(ctx, tx, b.ID, s.CT, s.Cascade)
	}); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) eeBuilderCanCopy(w http.ResponseWriter, r *http.Request) error {
	u, b, err := eeBuilderObj.fromPath(s, r, false)
	if err != nil {
		return err
	}
	WriteJSON(w, 200, NewOMap().Set("can_copy", u.CanWrite() && s.eeBuilderCanAddWith(r.Context(), u, b.OrganizationID, b.ProjectID, b.CredentialID)))
	return nil
}

func (s *Server) eeBuilderCopy(w http.ResponseWriter, r *http.Request) error {
	u, b, err := eeBuilderObj.fromPath(s, r, true)
	if err != nil {
		return err
	}
	ctx := r.Context()
	if !s.eeBuilderCanAddWith(ctx, u, b.OrganizationID, b.ProjectID, b.CredentialID) {
		return ErrForbidden
	}
	body, err := ReadBody(r)
	if err != nil {
		return err
	}
	name, err := copyName(body, b.Name)
	if err != nil {
		return err
	}
	if taken, err := s.eeBuilderNameTaken(ctx, name, 0); err != nil {
		return err
	} else if taken {
		return FieldErrors{"name": {"Execution environment builder with this Name already exists."}}.Err()
	}
	cp := &models.ExecutionEnvironmentBuilder{Name: name, Description: b.Description, Image: b.Image, Tag: b.Tag, ExecutionEnvironmentFile: b.ExecutionEnvironmentFile,
		CredentialID: b.CredentialID, OrganizationID: b.OrganizationID, ProjectID: b.ProjectID, CreatedByID: &u.ID, ModifiedByID: &u.ID}
	if err := s.DB.Tx(ctx, func(tx pgx.Tx) error {
		if err := models.InsertExecutionEnvironmentBuilder(ctx, tx, s.CT, cp); err != nil {
			return err
		}
		// The copy builds where the original does.
		if _, err := tx.Exec(ctx, `INSERT INTO main_executionenvironmentbuilderinstancegroupmembership (position, instancegroup_id, executionenvironmentbuilder_id)
			SELECT row_number() OVER (ORDER BY position, id) - 1, instancegroup_id, $2 FROM main_executionenvironmentbuilderinstancegroupmembership
			WHERE executionenvironmentbuilder_id = $1 ORDER BY position, id`, b.ID, cp.ID); err != nil {
			return err
		}
		return s.Activity.Record(ctx, tx, activity.Entry{Operation: "create", Object1: "execution_environment_builder", Changes: s.eeBuilderChanges(ctx, tx, cp), ActorID: &u.ID,
			Links: map[string]int64{"execution_environment_builder": cp.ID}})
	}); err != nil {
		return err
	}
	w.Header().Set("Location", URLFor("execution_environment_builders", cp.ID))
	WriteJSON(w, http.StatusCreated, s.serializeEEBuilder(s.NewSerCtx(r, true), cp))
	return nil
}

// eeBuilderInstanceGroups lists the instance groups the builder's builds
// run in, in order; none means the control plane.
func (s *Server) eeBuilderInstanceGroups(w http.ResponseWriter, r *http.Request) error {
	_, b, err := eeBuilderObj.fromPath(s, r, false)
	if err != nil {
		return err
	}
	return s.orderedInstanceGroups(w, r, "main_executionenvironmentbuilderinstancegroupmembership", "executionenvironmentbuilder_id", b.ID, false)
}

// eeBuilderInstanceGroupsAttach adds an instance group to the end of the
// builder's list or removes one, as a job template's: the builder's admin
// who may use the group.
func (s *Server) eeBuilderInstanceGroupsAttach(w http.ResponseWriter, r *http.Request) error {
	u, b, err := eeBuilderObj.fromPath(s, r, true)
	if err != nil {
		return err
	}
	c := s.NewSerCtx(r, true)
	return s.instanceGroupLink(w, r, u, orderedLink{Table: "main_executionenvironmentbuilderinstancegroupmembership", OwnerCol: "executionenvironmentbuilder_id", Owner: b.ID,
		Object1: "execution_environment_builder", Relationship: eeBuilderInstanceGroupRel},
		func(g *instanceGroup) bool {
			return u.IsSuperuser || (c.HasRole(g.UseRoleID) && c.HasRole(b.AdminRoleID))
		})
}

// eeBuilderLaunchView is the launch view's GET: {} for a builder the user
// can read.
func (s *Server) eeBuilderLaunchView(w http.ResponseWriter, r *http.Request) error {
	if _, _, err := eeBuilderObj.fromPath(s, r, false); err != nil {
		return err
	}
	WriteJSON(w, 200, NewOMap())
	return nil
}

// eeBuilderLaunch starts a build of the builder (can_start: its admins).
func (s *Server) eeBuilderLaunch(w http.ResponseWriter, r *http.Request) error {
	u, b, err := eeBuilderObj.fromPath(s, r, true)
	if err != nil {
		return err
	}
	if !s.NewSerCtx(r, true).HasRole(b.AdminRoleID) {
		return ErrForbidden
	}
	return s.startEEBuild(w, r, u, b, "manual", true)
}

// startEEBuild creates a build of b and answers 201 with it, under its id
// first when idFirst (the launch view; the relaunch view puts it last).
func (s *Server) startEEBuild(w http.ResponseWriter, r *http.Request, u *auth.User, b *models.ExecutionEnvironmentBuilder, launchType string, idFirst bool) error {
	ctx := r.Context()
	var id int64
	if err := s.DB.Tx(ctx, func(tx pgx.Tx) error {
		var err error
		id, err = models.CreateExecutionEnvironmentBuild(ctx, tx, s.CT, b, &u.ID, launchType)
		return err
	}); err != nil {
		return err
	}
	org := b.OrganizationID
	extlog.Default().LogLifecycle(ctx, extlog.Lifecycle{Type: "executionenvironmentbuilderbuild", TaskID: id, State: "created", TaskName: b.Name, OrganizationID: &org})
	s.Notify(ctx, fmt.Sprintf(`{"type":"job","id":%d}`, id))
	items, err := s.serializeEEBuilds(s.NewSerCtx(r, true), []int64{id}, eeBuildFull)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return NotFoundFor("ExecutionEnvironmentBuilderBuild")
	}
	o := items[0].(*OMap)
	out := NewOMap()
	if idFirst {
		out.Set("execution_environment_builder_build", id)
	}
	for _, k := range o.Keys() {
		v, _ := o.Get(k)
		out.Set(k, v)
	}
	if !idFirst {
		out.Set("execution_environment_builder_build", id)
	}
	w.Header().Set("Location", URLFor("builds", id))
	WriteJSON(w, http.StatusCreated, out)
	return nil
}

func (s *Server) eeBuilderBuilds(w http.ResponseWriter, r *http.Request) error {
	_, b, err := eeBuilderObj.fromPath(s, r, false)
	if err != nil {
		return err
	}
	id := b.ID
	return s.unifiedJobListFrom(w, r, "main_unifiedjob uj JOIN main_executionenvironmentbuilderbuild eebb ON eebb.unifiedjob_ptr_id = uj.id", eeBuildListFields, func(q *Query) {
		q.And("eebb.execution_environment_builder_id = " + q.Arg(id))
	})
}

// projectExecutionEnvironmentFiles is ProjectExecutionEnvironmentFiles:
// the definition files the project offers a builder.
func (s *Server) projectExecutionEnvironmentFiles(w http.ResponseWriter, r *http.Request) error {
	_, p, err := projectObj.fromPath(s, r, false)
	if err != nil {
		return err
	}
	files, err := models.ProjectExecutionEnvironmentFiles(r.Context(), s.Q(), s.Cfg.ProjectsRoot, p)
	if err != nil {
		return err
	}
	WriteJSON(w, 200, files)
	return nil
}

// --- builds ------------------------------------------------------------------

// eeBuildRow is a build as its views read it.
type eeBuildRow struct {
	*models.UnifiedJob
	build   *models.ExecutionEnvironmentBuild
	builder *models.ExecutionEnvironmentBuilder
}

// eeBuildObj is a build its builder's readers may see.
var eeBuildObj = &pathObject[*eeBuildRow]{
	model: "ExecutionEnvironmentBuilderBuild",
	get: func(ctx context.Context, q db.Querier, id int64) (*eeBuildRow, error) {
		build, err := models.GetExecutionEnvironmentBuild(ctx, q, id)
		if err != nil {
			return nil, err
		}
		uj, err := models.ScanUnifiedJob(q.QueryRow(ctx, `SELECT `+models.UnifiedJobColumns+` FROM main_unifiedjob uj WHERE uj.id = $1`, id))
		if err != nil {
			return nil, err
		}
		builder, err := models.GetExecutionEnvironmentBuilder(ctx, q, build.BuilderID)
		if err != nil {
			return nil, err
		}
		return &eeBuildRow{UnifiedJob: uj, build: build, builder: builder}, nil
	},
	readable: func(c *SerCtx, b *eeBuildRow) bool { return c.HasRole(b.builder.ReadRoleID) },
}

// eeBuildListFields are the build list's filters: a unified job's, and
// the build's own (its builder, revision and source project update).
var eeBuildListFields = func() *FieldSet {
	fs := unifiedJobListFields.With(map[string]Field{
		"execution_environment_builder": eeBuildBuilderField("eebb"),
		"scm_revision":                  {SQL: "eebb.scm_revision"},
		"source_project_update":         {SQL: "eebb.source_project_update_id", Kind: KindFK},
	})
	fs.Model = "ExecutionEnvironmentBuilderBuild"
	return fs
}()

func (s *Server) eeBuildList(w http.ResponseWriter, r *http.Request) error {
	return s.unifiedJobListFrom(w, r, "main_unifiedjob uj JOIN main_executionenvironmentbuilderbuild eebb ON eebb.unifiedjob_ptr_id = uj.id", eeBuildListFields, nil)
}

func (s *Server) eeBuildDetail(w http.ResponseWriter, r *http.Request) error {
	_, b, err := eeBuildObj.fromPath(s, r, false)
	if err != nil {
		return err
	}
	items, err := s.serializeEEBuilds(s.NewSerCtx(r, true), []int64{b.ID}, eeBuildDetailMode)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return NotFoundFor("ExecutionEnvironmentBuilderBuild")
	}
	WriteJSON(w, 200, items[0])
	return nil
}

func (s *Server) eeBuildDelete(w http.ResponseWriter, r *http.Request) error {
	_, b, err := eeBuildObj.fromPath(s, r, true)
	if err != nil {
		return err
	}
	if !s.NewSerCtx(r, true).HasRole(b.builder.AdminRoleID) {
		return ErrForbidden
	}
	ctx := r.Context()
	if err := s.checkUnifiedJobDelete(ctx, b.ID, "main_executionenvironmentbuilderbuildevent", "execution_environment_builder_build_id"); err != nil {
		return err
	}
	if err := s.DB.Tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM main_executionenvironmentbuilderbuildevent WHERE execution_environment_builder_build_id = $1 AND job_created = $2`, b.ID, b.Created); err != nil {
			return err
		}
		return s.Cascade.Delete(ctx, tx, "main_unifiedjob", "id", []int64{b.ID})
	}); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) eeBuildCancelView(w http.ResponseWriter, r *http.Request) error {
	_, b, err := eeBuildObj.fromPath(s, r, false)
	if err != nil {
		return err
	}
	WriteJSON(w, 200, NewOMap().Set("can_cancel", models.ActiveStatuses[b.Status]))
	return nil
}

// eeBuildCancel: who started the build, or its builder's admins.
func (s *Server) eeBuildCancel(w http.ResponseWriter, r *http.Request) error {
	u, b, err := eeBuildObj.fromPath(s, r, true)
	if err != nil {
		return err
	}
	if !(u.IsSuperuser || (b.CreatedByID != nil && *b.CreatedByID == u.ID) || s.NewSerCtx(r, true).HasRole(b.builder.AdminRoleID)) {
		return ErrForbidden
	}
	if !models.ActiveStatuses[b.Status] {
		return MethodNotAllowed(r.Method)
	}
	if err := s.cancelJob(r, b.ID, b.Status, nil); err != nil {
		return err
	}
	w.WriteHeader(http.StatusAccepted)
	return nil
}

func (s *Server) eeBuildRelaunchView(w http.ResponseWriter, r *http.Request) error {
	if _, _, err := eeBuildObj.fromPath(s, r, false); err != nil {
		return err
	}
	WriteJSON(w, 200, NewOMap())
	return nil
}

// eeBuildRelaunch builds what the builder says now, which is all there is
// to a build: it carries no launch-time options of its own.
func (s *Server) eeBuildRelaunch(w http.ResponseWriter, r *http.Request) error {
	u, b, err := eeBuildObj.fromPath(s, r, true)
	if err != nil {
		return err
	}
	if !s.NewSerCtx(r, true).HasRole(b.builder.AdminRoleID) {
		return ErrForbidden
	}
	return s.startEEBuild(w, r, u, b.builder, "relaunch", false)
}

func (s *Server) eeBuildStdout(w http.ResponseWriter, r *http.Request) error {
	_, b, err := eeBuildObj.fromPath(s, r, false)
	if err != nil {
		return err
	}
	return s.unifiedJobStdout(w, r, "main_executionenvironmentbuilderbuildevent", "execution_environment_builder_build_id", b.ID, b.Created, "execution_environment_builder_build")
}

var eeBuildEventFields = &FieldSet{
	Model: "ExecutionEnvironmentBuilderBuildEvent",
	Fields: map[string]Field{
		"id": {SQL: "e.id", Kind: KindInt}, "event": {SQL: "e.event"}, "counter": {SQL: "e.counter", Kind: KindInt}, "stdout": {SQL: "e.stdout"},
		"failed": {SQL: "e.failed", Kind: KindBool}, "changed": {SQL: "e.changed", Kind: KindBool}, "uuid": {SQL: "e.uuid"}, "parent_uuid": {SQL: "e.parent_uuid"}, "playbook": {SQL: "e.playbook"},
		"play": {SQL: "e.play"}, "task": {SQL: "e.task"}, "role": {SQL: "e.role"}, "verbosity": {SQL: "e.verbosity", Kind: KindInt},
		"start_line": {SQL: "e.start_line", Kind: KindInt}, "end_line": {SQL: "e.end_line", Kind: KindInt}, "created": {SQL: "e.created", Kind: KindDateTime},
		"modified": {SQL: "e.modified", Kind: KindDateTime}, "execution_environment_builder_build": {SQL: "e.execution_environment_builder_build_id", Kind: KindFK},
		"event_data": {SQL: "e.event_data", Kind: KindJSON},
	},
	SearchFields: []string{"stdout"},
}

// eeBuildEvents is ExecutionEnvironmentBuilderBuildEventsList.
func (s *Server) eeBuildEvents(w http.ResponseWriter, r *http.Request) error {
	_, b, err := eeBuildObj.fromPath(s, r, false)
	if err != nil {
		return err
	}
	spec := ListSpec{Model: "ExecutionEnvironmentBuilderBuildEvent", From: "main_executionenvironmentbuilderbuildevent e", Columns: eventColumns + ", e.execution_environment_builder_build_id, e.parent_uuid",
		PK: "e.id", Fields: eeBuildEventFields, DefaultOrder: []string{"id"}}
	// ?limit= selects the limit paginator, as for the other event lists.
	if limit := r.URL.Query().Get("limit"); limit != "" {
		n, _ := strconv.Atoi(limit)
		if n <= 0 || n > MaxPageSize {
			n = DefaultPageSize
		}
		q := r.URL.Query()
		q.Set("page_size", strconv.Itoa(n))
		q.Del("limit")
		q.Set("count_disabled", "1")
		r.URL.RawQuery = q.Encode()
	}
	rows, count, page, err := s.RunList(r, spec, func(q *Query) {
		q.And("e.execution_environment_builder_build_id = " + q.Arg(b.ID) + " AND e.job_created = " + q.Arg(b.Created))
	}, func(rows pgx.Rows) (any, error) {
		var jid int64
		var parent string
		e, err := scanEvent(rows, &jid, &parent)
		if e != nil {
			e.ParentUUID = parent
		}
		return e, err
	})
	if err != nil {
		return err
	}
	l := Loc(r)
	results := make([]any, 0, len(rows))
	for _, row := range rows {
		e := row.(*models.JobEvent)
		o := NewOMap().Set("id", e.ID).Set("type", "execution_environment_builder_build_event").Set("url", "")
		o.Set("related", NewOMap().Set("execution_environment_builder_build", URLFor("builds", b.ID)))
		o.Set("summary_fields", NewOMap().Set("role", NewOMap()))
		o.Set("created", models.FormatTime(e.Created)).Set("modified", models.FormatTime(e.Modified))
		o.Set("event", e.Event).Set("counter", e.Counter).Set("event_display", EventDisplayIn(l, e.Event, e.Play, e.Task, e.Role, e.EventData))
		o.Set("event_data", redactURIsOrdered(eventDataOut(e)))
		lvl := 0
		if t, ok := eventTypes[e.Event]; ok {
			lvl = t.Level
		}
		host, _ := e.EventData["host"].(string)
		// The parent, which a project update event has none of, lets the
		// output collapse a play or a task.
		o.Set("event_level", lvl).Set("failed", e.Failed).Set("changed", e.Changed).Set("uuid", e.UUID).Set("parent_uuid", e.ParentUUID)
		o.Set("host_name", host).Set("playbook", e.Playbook).Set("play", e.Play).Set("task", e.Task).Set("role", e.Role)
		o.Set("stdout", redact.URIs(e.Stdout)).Set("start_line", e.StartLine).Set("end_line", e.EndLine).Set("verbosity", e.Verbosity)
		o.Set("execution_environment_builder_build", b.ID)
		results = append(results, o)
	}
	w.Header().Set("X-UI-Max-Events", strconv.FormatInt(s.Settings.Int(r.Context(), "MAX_UI_JOB_EVENTS"), 10))
	WriteJSON(w, 200, Paginate(r, page, count, results))
	return nil
}

// eeBuildMode is which of the build serializers renders it.
type eeBuildMode int

const (
	// eeBuildList is ExecutionEnvironmentBuilderBuildListSerializer.
	eeBuildList eeBuildMode = iota
	// eeBuildFull is ExecutionEnvironmentBuilderBuildSerializer, which the
	// launch and relaunch views answer with.
	eeBuildFull
	// eeBuildDetailMode is ExecutionEnvironmentBuilderBuildDetailSerializer.
	eeBuildDetailMode
)

// serializeEEBuilds renders builds: the unified job fields
// (serializeGenericJobs) without unified_job_template and controller_node,
// with the build's own fields and links.
func (s *Server) serializeEEBuilds(c *SerCtx, ids []int64, mode eeBuildMode) ([]any, error) {
	base, err := s.serializeGenericJobs(c, ids)
	if err != nil {
		return nil, err
	}
	ctx := c.Ctx()
	type extra struct {
		build      models.ExecutionEnvironmentBuild
		args, cwd  string
		env, hosts []byte
		traceback  string
		processed  bool
		createdAt  time.Time
	}
	extras := map[int64]*extra{}
	rows, err := s.Q().Query(ctx, `SELECT b.unifiedjob_ptr_id, b.execution_environment_builder_id, b.scm_revision, b.source_project_update_id, u.job_args, u.job_cwd, u.job_env,
		u.result_traceback, u.status NOT IN ('new','pending','waiting','running'), COALESCE(u.host_status_counts, '{}'::jsonb), u.created
		FROM main_executionenvironmentbuilderbuild b JOIN main_unifiedjob u ON u.id = b.unifiedjob_ptr_id WHERE b.unifiedjob_ptr_id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	builders := map[int64]*models.ExecutionEnvironmentBuilder{}
	for rows.Next() {
		e := &extra{}
		if err := rows.Scan(&e.build.ID, &e.build.BuilderID, &e.build.SCMRevision, &e.build.SourceProjectUpdateID, &e.args, &e.cwd, &e.env, &e.traceback, &e.processed, &e.hosts, &e.createdAt); err != nil {
			rows.Close()
			return nil, err
		}
		extras[e.build.ID] = e
		builders[e.build.BuilderID] = nil
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// The page's builders in one query.
	builderIDs := make([]int64, 0, len(builders))
	for id := range builders {
		builderIDs = append(builderIDs, id)
	}
	loaded, err := models.ExecutionEnvironmentBuildersByID(ctx, s.Q(), builderIDs)
	if err != nil {
		return nil, err
	}
	maps.Copy(builders, loaded)
	out := make([]any, 0, len(base))
	for _, item := range base {
		o, ok := item.(*OMap)
		if !ok {
			continue
		}
		idv, _ := o.Get("id")
		id, _ := idv.(int64)
		e := extras[id]
		if e == nil {
			continue
		}
		builder := builders[e.build.BuilderID]
		out = append(out, s.reshapeEEBuild(c, o, e.build, builder, mode, func(res *OMap, k string) {
			switch k {
			case "elapsed":
				if mode != eeBuildList {
					var env any = NewOMap()
					if len(e.env) > 0 {
						if v, err := decodeOrdered(string(e.env)); err == nil {
							env = v
						}
					}
					res.Set("job_args", e.args).Set("job_cwd", e.cwd).Set("job_env", env)
				}
			case "execution_node":
				if mode != eeBuildList {
					res.Set("result_traceback", e.traceback).Set("event_processing_finished", e.processed)
				}
			}
		}, e.hosts))
	}
	return out, nil
}

// reshapeEEBuild turns the generic rendering of a build into the build's:
// its links and summaries, its capabilities, and its own fields. after is
// called after each generic field is copied, to place the full
// serializer's fields among them.
func (s *Server) reshapeEEBuild(c *SerCtx, o *OMap, build models.ExecutionEnvironmentBuild, builder *models.ExecutionEnvironmentBuilder, mode eeBuildMode, after func(res *OMap, k string), hostCounts []byte) *OMap {
	id := build.ID
	res := NewOMap()
	for _, k := range o.Keys() {
		v, _ := o.Get(k)
		switch k {
		case "unified_job_template", "controller_node":
			continue
		case "related":
			old, _ := v.(*OMap)
			related := NewOMap()
			for _, rk := range []string{"created_by", "modified_by", "schedule"} {
				if rv, ok := old.Get(rk); ok {
					related.Set(rk, rv)
				}
			}
			related.Set("stdout", URLFor("builds", id)+"stdout/")
			if rv, ok := old.Get("execution_environment"); ok {
				related.Set("execution_environment", rv)
			}
			related.Set("execution_environment_builder", URLFor("execution_environment_builders", build.BuilderID))
			related.Set("cancel", URLFor("builds", id)+"cancel/").Set("relaunch", URLFor("builds", id)+"relaunch/").Set("events", URLFor("builds", id)+"events/")
			setURL(related, "source_project_update", "project_updates", build.SourceProjectUpdateID)
			v = related
		case "summary_fields":
			old, _ := v.(*OMap)
			summary := NewOMap()
			for _, sk := range old.Keys() {
				if sk == "user_capabilities" || sk == "unified_job_template" {
					continue
				}
				sv, _ := old.Get(sk)
				summary.Set(sk, sv)
				if sk == "execution_environment" || (sk == "organization" && !old.Has("execution_environment")) {
					s.putBuilderSummary(c, summary, builder, mode)
				}
			}
			if !summary.Has("execution_environment_builder") {
				s.putBuilderSummary(c, summary, builder, mode)
			}
			if mode == eeBuildDetailMode && builder != nil {
				c.putSummary(summary, "project", c.ProjectSummary, builder.ProjectID)
				if builder.CredentialID != nil && c.WantSummary("credential") {
					var name, kind string
					if err := s.Q().QueryRow(c.Ctx(), `SELECT c.name, ct.namespace FROM main_credential c JOIN main_credentialtype ct ON ct.id = c.credential_type_id WHERE c.id = $1`, *builder.CredentialID).Scan(&name, &kind); err == nil {
						summary.Set("credential", NewOMap().Set("id", *builder.CredentialID).Set("name", name).Set("kind", kind))
					}
				}
				if build.SourceProjectUpdateID != nil && c.WantSummary("source_project_update") {
					var name, status string
					var failed bool
					if err := s.Q().QueryRow(c.Ctx(), `SELECT name, status, failed FROM main_unifiedjob WHERE id = $1`, *build.SourceProjectUpdateID).Scan(&name, &status, &failed); err == nil {
						summary.Set("source_project_update", NewOMap().Set("id", *build.SourceProjectUpdateID).Set("name", name).Set("status", status).Set("failed", failed))
					}
				}
			}
			if c.WantSummary("user_capabilities") {
				admin := builder != nil && c.User != nil && c.HasRole(builder.AdminRoleID)
				summary.Set("user_capabilities", Caps("delete", admin && c.User.CanWrite(), "start", admin))
			}
			v = summary
		}
		res.Set(k, v)
		after(res, k)
	}
	res.Set("execution_environment_builder", build.BuilderID).Set("scm_revision", build.SCMRevision).Set("source_project_update", models.NullableID(build.SourceProjectUpdateID))
	if mode == eeBuildDetailMode {
		var counts any = NewOMap()
		if len(hostCounts) > 0 && string(hostCounts) != "null" {
			if v, err := decodeOrdered(string(hostCounts)); err == nil {
				counts = v
			}
		}
		res.Set("host_status_counts", counts)
		var plays, tasks int64
		_ = s.Q().QueryRow(c.Ctx(), `SELECT COUNT(*) FILTER (WHERE event = 'playbook_on_play_start'), COUNT(*) FILTER (WHERE event = 'playbook_on_task_start')
			FROM main_executionenvironmentbuilderbuildevent e JOIN main_unifiedjob u ON u.id = e.execution_environment_builder_build_id
			WHERE e.execution_environment_builder_build_id = $1 AND e.job_created = u.created`, id).Scan(&plays, &tasks)
		res.Set("playbook_counts", NewOMap().Set("play_count", plays).Set("task_count", tasks))
	}
	return res
}

// putBuilderSummary sets summary_fields.execution_environment_builder: the
// builder's id, name, description, image and tag, and in the detail its
// definition file.
func (s *Server) putBuilderSummary(c *SerCtx, summary *OMap, b *models.ExecutionEnvironmentBuilder, mode eeBuildMode) {
	if b == nil || !c.WantSummary("execution_environment_builder") || summary.Has("execution_environment_builder") {
		return
	}
	o := NewOMap().Set("id", b.ID).Set("name", b.Name).Set("description", b.Description).Set("image", b.Image).Set("tag", b.Tag)
	if mode == eeBuildDetailMode {
		o.Set("execution_environment_file", b.ExecutionEnvironmentFile)
	}
	summary.Set("execution_environment_builder", o)
}
