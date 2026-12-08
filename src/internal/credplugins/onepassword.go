package credplugins

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// 1Password Connect Server. The old application had no such plugin. A
// Connect server, which an organization runs itself, serves the items of
// the vaults its access token may read, decrypted, over a REST API
// (https://developer.1password.com/docs/connect/connect-api-reference/):
//
//	GET /v1/vaults                                         the vaults, to find one by name
//	GET /v1/vaults/<vault id>/items?filter=title eq "<title>"  an item by title
//	GET /v1/vaults/<vault id>/items/<item id>              the item and its fields
//
// A vault or item is named by its ID (26 lower-case letters and digits) or
// its name, as 1Password's own Connect clients (connect-sdk-go, the
// onepassword.connect Ansible collection) take them.

// onePasswordIDRe is an ID 1Password gives a vault, item, section or field
// of its own (connect-sdk-go's isValidUUID).
var onePasswordIDRe = regexp.MustCompile(`^[a-z0-9]{26}$`)

// scimString quotes s for a filter: Connect's filters are SCIM's
// (RFC 7644), whose strings are JSON strings.
func scimString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

type onePasswordSession struct {
	s      *session
	base   string
	header http.Header
}

func (c *onePasswordSession) get(ctx context.Context, path string, out any) (int, error) {
	resp, err := c.s.do(ctx, "GET", c.base+path, c.header, nil)
	if err != nil {
		return 0, err
	}
	if err := resp.pluginRaiseForStatus(); err != nil {
		return resp.status, err
	}
	if err := json.Unmarshal(resp.body, out); err != nil {
		return resp.status, exc("JSONDecodeError", "Expecting value: line 1 column 1 (char 0)")
	}
	return resp.status, nil
}

type onePasswordRef struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Name  string `json:"name"`
	Vault struct {
		ID string `json:"id"`
	} `json:"vault"`
}

// vaultID is the ID of the vault named by query, an ID or a name.
func (c *onePasswordSession) vaultID(ctx context.Context, query string) (string, error) {
	if onePasswordIDRe.MatchString(query) {
		return query, nil
	}
	// Every vault the token may read, matched by name here, as the
	// onepassword.connect Ansible collection does: 1Password's clients
	// disagree on the vault filter (the API reference documents name eq,
	// connect-sdk-go sends title eq and checks the names it gets back), and
	// a token reads few vaults.
	var vaults []onePasswordRef
	if _, err := c.get(ctx, "/v1/vaults", &vaults); err != nil {
		return "", err
	}
	var ids []string
	for _, v := range vaults {
		if v.Name == query {
			ids = append(ids, v.ID)
		}
	}
	if len(ids) != 1 {
		return "", exc("ValueError", "Found %d vaults named %s; the access token may not be allowed to read it", len(ids), scimString(query))
	}
	return ids[0], nil
}

type onePasswordSection struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type onePasswordField struct {
	ID      string              `json:"id"`
	Label   string              `json:"label"`
	Value   string              `json:"value"`
	Section *onePasswordSection `json:"section"`
}

type onePasswordItem struct {
	ID       string               `json:"id"`
	Title    string               `json:"title"`
	Sections []onePasswordSection `json:"sections"`
	Fields   []onePasswordField   `json:"fields"`
}

// item reads the item named by query, an ID or a title, in the vault.
func (c *onePasswordSession) item(ctx context.Context, vaultID, query string) (*onePasswordItem, error) {
	itemsPath := "/v1/vaults/" + url.PathEscape(vaultID) + "/items"
	var it onePasswordItem
	if onePasswordIDRe.MatchString(query) {
		// Like connect-sdk-go's GetItem: an item whose title looks like an
		// ID is still found by its title.
		status, err := c.get(ctx, itemsPath+"/"+query, &it)
		if err == nil {
			return &it, nil
		}
		if status != http.StatusNotFound {
			return nil, err
		}
	}
	var items []onePasswordRef
	if _, err := c.get(ctx, itemsPath+"?filter="+url.QueryEscape("title eq "+scimString(query)), &items); err != nil {
		return nil, err
	}
	if len(items) != 1 {
		return nil, exc("ValueError", "Found %d items titled %s in the vault", len(items), scimString(query))
	}
	if _, err := c.get(ctx, itemsPath+"/"+url.PathEscape(items[0].ID), &it); err != nil {
		return nil, err
	}
	return &it, nil
}

// field is the value of the item's field named by query (its ID, or its
// label in any case), in the section named by section (its ID or label)
// when one is given. A label more than one field has must be narrowed by
// a section.
func (it *onePasswordItem) field(query, section string) (string, error) {
	sectionLabel := map[string]string{}
	for _, s := range it.Sections {
		sectionLabel[s.ID] = s.Label
	}
	var found []string
	for _, f := range it.Fields {
		if section != "" {
			if f.Section == nil {
				continue
			}
			label := f.Section.Label
			if label == "" {
				label = sectionLabel[f.Section.ID]
			}
			if f.Section.ID != section && !strings.EqualFold(label, section) {
				continue
			}
		}
		if f.ID == query {
			return f.Value, nil
		}
		if strings.EqualFold(f.Label, query) {
			found = append(found, f.Value)
		}
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		if section != "" {
			return "", exc("KeyError", "%s", pyRepr(section+"."+query))
		}
		return "", exc("KeyError", "%s", pyRepr(query))
	}
	return "", exc("ValueError", "%d fields of the item are labelled %s: give the section of the one to look up", len(found), scimString(query))
}

// onePasswordConnectBackend looks up a field of an item through a
// 1Password Connect server.
func onePasswordConnectBackend(ctx context.Context, env Env, kw Kwargs) (any, error) {
	base, err := kw.need("url")
	if err != nil {
		return nil, err
	}
	token, err := kw.need("token")
	if err != nil {
		return nil, err
	}
	vault, err := kw.need("vault")
	if err != nil {
		return nil, err
	}
	itemQuery, err := kw.need("item")
	if err != nil {
		return nil, err
	}
	// Names, titles and labels are matched as given: trimmed, one could
	// name another vault, item or field than the one asked for.
	if strings.TrimSpace(vault) == "" || strings.TrimSpace(itemQuery) == "" {
		return nil, exc("ValueError", "The vault and the item must be given")
	}
	fieldQuery := kw.get("field", "")
	if fieldQuery == "" {
		fieldQuery = "password"
	}
	// The token goes with every request, so a redirect is never followed.
	s, err := newSession(env, httpOpts{cacert: kw.opt("cacert"), noRedirects: true, connectTimeout: secs(30), readTimeout: secs(30)})
	if err != nil {
		return nil, err
	}
	c := &onePasswordSession{s: s, base: strings.TrimRight(base, "/"),
		header: http.Header{"Authorization": {"Bearer " + strings.TrimSpace(token)}, "Accept": {"application/json"}}}
	vaultID, err := c.vaultID(ctx, vault)
	if err != nil {
		return nil, err
	}
	it, err := c.item(ctx, vaultID, itemQuery)
	if err != nil {
		return nil, err
	}
	return it.field(fieldQuery, kw.get("section", ""))
}
