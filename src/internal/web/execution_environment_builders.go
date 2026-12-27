package web

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/ctrliq/ascender/internal/i18n"
)

// The execution environment builders' screens
// (docs/execution_environment_builder.md). Their list is the Builders tab of
// the Execution Environments screen (eeListTabs), beside the execution
// environments' own list, and a builder's Builds tab lists its builds,
// which open as jobs (/jobs/build/{id}).

func (u *UI) registerExecutionEnvironmentBuilders(mux *http.ServeMux) {
	mux.HandleFunc("/execution_environment_builders", u.protected(u.eebList))
	mux.HandleFunc("/execution_environment_builders/{$}", u.protected(u.eebList))
	mux.HandleFunc("/execution_environment_builders/add", u.protected(u.eebAdd))
	mux.HandleFunc("/execution_environment_builders/{id}", u.protected(toDetails))
	mux.HandleFunc("/execution_environment_builders/{id}/details", u.protected(u.eebTab))
	mux.HandleFunc("/execution_environment_builders/{id}/builds", u.protected(u.eebTab))
	mux.HandleFunc("/execution_environment_builders/{id}/edit", u.protected(u.eebEdit))
}

// eeListTabs are the Execution Environments screen's tabs: the execution
// environments, and their builders.
func eeListTabs() []map[string]string {
	return []map[string]string{
		{"key": "execution_environments", "href": "/execution_environments", "label": "Execution Environments"},
		{"key": "builders", "href": "/execution_environment_builders", "label": "Builders"},
	}
}

var eebSearchKeys = []map[string]string{{"name": "Name", "key": "name__icontains"}, {"name": "Image", "key": "image__icontains"},
	{"name": "Project", "key": "project__name__icontains"}}

var eebFilterLabels = searchLabels(eebSearchKeys)

// eebHelp are the builder's fields' help texts.
var eebHelp = map[string]string{
	"image":                      "The image to tag the built execution environment as and push it to, including the container registry but not the tag. For example: quay.io/my-org/my-ee",
	"tag":                        "The tag to give the built image.",
	"project":                    "The project that holds the ansible-builder definition file.",
	"execution_environment_file": "The ansible-builder definition file to build, a version 3 execution-environment.yml from the project. A source control project lists the files its last sync found.",
	"credential":                 "Credential for the container registry the image is pushed to.",
	"organization":               "The organization whose execution environment admins can manage and run this builder.",
	"instance_groups":            "The Instance Groups this builder's builds run on, in order of precedence. Without any, builds run on the control plane.",
}

func (u *UI) eebList(w http.ResponseWriter, r *http.Request, uc *userContext) {
	p := u.newPage(r, uc, "Execution Environments")
	p.Nav = navigation(uc, "/execution_environments")
	if err := u.listPage(r, p, "execution_environment_builders", "/api/v2/execution_environment_builders/", url.Values{"order_by": {"name"}}, eebFilterLabels); err != nil {
		u.api.Log.ErrorContext(r.Context(), "execution environment builder list", "err", err)
	}
	p.Data["searchKeys"] = eebSearchKeys
	p.Data["canAdd"] = u.optionsAllow(r, "/api/v2/execution_environment_builders/", "POST")
	p.Data["listTabs"] = eeListTabs()
	p.Data["listTab"] = "builders"
	u.render(w, r, "execution_environment_builders_list", p)
}

func (u *UI) loadEEBPage(w http.ResponseWriter, r *http.Request, uc *userContext) (map[string]any, bool) {
	return u.loadObject(w, r, uc, "/api/v2/execution_environment_builders/"+r.PathValue("id")+"/")
}

func (u *UI) eebTab(w http.ResponseWriter, r *http.Request, uc *userContext) {
	b, ok := u.loadEEBPage(w, r, uc)
	if !ok {
		return
	}
	id := str(b["id"])
	tab := strings.TrimPrefix(r.URL.Path, "/execution_environment_builders/"+id+"/")
	title := "Details"
	if tab == "builds" {
		title = "Builds"
	}
	p := u.newPage(r, uc, title)
	p.Nav = navigation(uc, "/execution_environments")
	p.Data["eeb"] = b
	p.Data["tab"] = tab
	p.Data["help"] = eebHelp
	p.Data["tabs"] = []map[string]string{
		{"key": "details", "href": "/execution_environment_builders/" + id + "/details", "label": "Details"},
		{"key": "builds", "href": "/execution_environment_builders/" + id + "/builds", "label": "Builds"},
	}
	if tab == "details" {
		p.Data["instance_groups"] = u.listResults(r, "/api/v2/execution_environment_builders/"+id+"/instance_groups/")
	}
	if tab == "builds" {
		if err := u.listPage(r, p, "job", "/api/v2/execution_environment_builders/"+id+"/builds/", url.Values{"order_by": {"-finished"}}, jobFilterLabels); err != nil {
			u.api.Log.ErrorContext(r.Context(), "execution environment builds", "err", err)
		}
		p.Data["searchKeys"] = eebBuildSearchKeys
	}
	u.render(w, r, "execution_environment_builders_detail", p)
}

// eebBuildSearchKeys are the Builds tab's search columns: the job list's,
// without what a build does not have (a type other than build, labels, a
// limit).
var eebBuildSearchKeys = func() []map[string]string {
	var out []map[string]string
	for _, k := range jobSearchKeys {
		switch k["key"] {
		case "or__type", "labels__name__icontains", "job__limit":
			continue
		}
		out = append(out, k)
	}
	return out
}()

// eebFormPost reads the builder form: the API payload, and the values to
// show again when it is refused.
func eebFormPost(r *http.Request) (map[string]any, map[string]any) {
	f := r.PostForm
	values := map[string]any{
		"name": f.Get("name"), "description": f.Get("description"), "image": f.Get("image"), "tag": f.Get("tag"),
		"execution_environment_file": f.Get("execution_environment_file"),
		"organization":               map[string]any{"id": f.Get("organization"), "name": f.Get("organization_name")},
		"project":                    map[string]any{"id": f.Get("project"), "name": f.Get("project_name")},
		"credential":                 map[string]any{"id": f.Get("credential"), "name": f.Get("credential_name")},
		"instance_groups":            multiRefs(f, "instance_groups"),
	}
	payload := map[string]any{"name": f.Get("name"), "description": f.Get("description"), "image": f.Get("image"), "tag": f.Get("tag"),
		"execution_environment_file": f.Get("execution_environment_file")}
	for _, k := range []string{"organization", "project", "credential"} {
		if v := f.Get(k); v != "" {
			payload[k] = atoiDefault(v, 0)
		} else {
			payload[k] = nil
		}
	}
	return payload, values
}

// saveEEBInstanceGroups replaces the builder's instance groups with the
// form's list, in its order, after the builder is saved.
func (u *UI) saveEEBInstanceGroups(r *http.Request, loc *i18n.Locale, id string, values map[string]any) *apiResult {
	return u.orderRelation(r, loc, "/api/v2/execution_environment_builders/"+id+"/instance_groups/", refIDs(values["instance_groups"].([]map[string]any)))
}

func (u *UI) eebFormPage(r *http.Request, uc *userContext, title string) *page {
	p := u.newPage(r, uc, title)
	p.Nav = navigation(uc, "/execution_environments")
	p.Data["help"] = eebHelp
	return p
}

func (u *UI) eebAdd(w http.ResponseWriter, r *http.Request, uc *userContext) {
	p := u.eebFormPage(r, uc, "Create new execution environment builder")
	if r.Method == http.MethodPost {
		payload, values := eebFormPost(r)
		u.submitForm(w, r, p, "execution_environment_builders_form", "POST", "/api/v2/execution_environment_builders/", payload, values, "/execution_environment_builders/{id}/details", func(b map[string]any) *apiResult {
			return u.saveEEBInstanceGroups(r, p.Loc, str(b["id"]), values)
		})
		return
	}
	values := map[string]any{"tag": "latest", "organization": map[string]any{"id": "", "name": ""}, "credential": map[string]any{"id": "", "name": ""},
		"instance_groups": []map[string]any{}}
	if !uc.User.IsSuperuser {
		// OrganizationLookup autoPopulate for non-superusers
		values["organization"] = u.autoOrganization(r, "execution_environment_admin_role")
	}
	// ProjectLookup autoPopulate on a new builder
	project, _ := u.autoLookup(r, "/api/v2/projects/", "role_level=use_role")
	values["project"] = project
	p.Data["values"] = values
	u.render(w, r, "execution_environment_builders_form", p)
}

func (u *UI) eebEdit(w http.ResponseWriter, r *http.Request, uc *userContext) {
	b, ok := u.loadEEBPage(w, r, uc)
	if !ok {
		return
	}
	id := str(b["id"])
	p := u.eebFormPage(r, uc, "Edit details")
	p.Data["eeb"] = b
	if r.Method == http.MethodPost {
		payload, values := eebFormPost(r)
		u.submitForm(w, r, p, "execution_environment_builders_form", "PATCH", "/api/v2/execution_environment_builders/"+id+"/", payload, values, "/execution_environment_builders/"+id+"/details", func(map[string]any) *apiResult {
			return u.saveEEBInstanceGroups(r, p.Loc, id, values)
		})
		return
	}
	// Saving replaces the instance groups with the form's list, so it must
	// hold every one: a form that could not load them is not shown.
	igs, status, ok := u.listAll(r, "/api/v2/execution_environment_builders/"+id+"/instance_groups/")
	if !ok {
		p.Data["loadError"] = status
		u.render(w, r, "execution_environment_builders_form", p)
		return
	}
	p.Data["values"] = map[string]any{
		"instance_groups": refList(igs),
		"name":            str(b["name"]), "description": str(b["description"]), "image": str(b["image"]), "tag": str(b["tag"]),
		"execution_environment_file": str(b["execution_environment_file"]),
		"organization":               refValue(b, "organization"),
		"project":                    refValue(b, "project"),
		"credential":                 refValue(b, "credential"),
	}
	u.render(w, r, "execution_environment_builders_form", p)
}
