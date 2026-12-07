package credplugins

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	opVault      = "abcdefghijklmnopqrstuvwxyz"
	opOtherVault = "zyxwvutsrqponmlkjihgfedcba"
	opItem       = "itemaaaaaaaaaaaaaaaaaaaaaa"
	// An item whose title looks like an ID.
	opIDTitled = "itembbbbbbbbbbbbbbbbbbbbbb"
)

// onePasswordServer answers as a Connect server does, for one token that
// reads two vaults.
func onePasswordServer(t *testing.T, requests *atomic.Int32) *httptest.Server {
	t.Helper()
	item := map[string]any{
		"id": opItem, "title": "DB \"prod\"", "vault": map[string]any{"id": opVault},
		"sections": []any{map[string]any{"id": "replica", "label": "Replica"}, map[string]any{"id": "add more"}},
		"fields": []any{
			map[string]any{"id": "username", "label": "username", "purpose": "USERNAME", "value": "admin"},
			map[string]any{"id": "password", "label": "password", "purpose": "PASSWORD", "value": "primary-pw"},
			map[string]any{"id": "rpw0000000000000000000000a", "label": "password", "value": "replica-pw", "section": map[string]any{"id": "replica"}},
			map[string]any{"id": "notesPlain", "label": "notesPlain", "purpose": "NOTES", "value": "line 1\nline 2"},
			map[string]any{"id": "empty", "label": "Empty", "section": map[string]any{"id": "add more"}},
		},
	}
	idTitled := map[string]any{"id": "otherid0000000000000000000", "title": opIDTitled, "vault": map[string]any{"id": opVault},
		"fields": []any{map[string]any{"id": "password", "label": "password", "value": "found-by-title"}}}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests != nil {
			requests.Add(1)
		}
		if r.Header.Get("Authorization") != "Bearer connect-token" {
			writeJSON(w, 401, map[string]any{"status": 401, "message": "Invalid token signature"})
			return
		}
		filter := r.URL.Query().Get("filter")
		switch {
		case r.URL.Path == "/redirect/v1/vaults":
			http.Redirect(w, r, "/v1/vaults", http.StatusFound)
		case r.URL.Path == "/v1/vaults":
			// The plugin matches vault names itself and sends no filter.
			if filter != "" {
				writeJSON(w, 400, map[string]any{"status": 400, "message": "Invalid filter"})
				return
			}
			writeJSON(w, 200, []any{map[string]any{"id": opVault, "name": "Production"}, map[string]any{"id": opOtherVault, "name": "Twice"},
				map[string]any{"id": "twice00000000000000000000b", "name": "Twice"}, map[string]any{"id": "lower0000000000000000000000", "name": "production"}})
		case r.URL.Path == "/v1/vaults/"+opVault+"/items":
			switch filter {
			case `title eq "DB \"prod\""`:
				writeJSON(w, 200, []any{map[string]any{"id": opItem, "title": "DB \"prod\"", "vault": map[string]any{"id": opVault}}})
			case `title eq "` + opIDTitled + `"`:
				writeJSON(w, 200, []any{map[string]any{"id": "otherid0000000000000000000", "vault": map[string]any{"id": opVault}}})
			default:
				writeJSON(w, 200, []any{})
			}
		case r.URL.Path == "/v1/vaults/"+opVault+"/items/"+opItem:
			writeJSON(w, 200, item)
		case r.URL.Path == "/v1/vaults/"+opVault+"/items/otherid0000000000000000000":
			writeJSON(w, 200, idTitled)
		case r.URL.Path == "/v1/vaults/"+opOtherVault+"/items/"+opItem:
			writeJSON(w, 403, map[string]any{"status": 403, "message": "Authorization: Access denied"})
		case strings.HasPrefix(r.URL.Path, "/v1/vaults/"):
			writeJSON(w, 404, map[string]any{"status": 404, "message": "Invalid Item UUID"})
		default:
			writeJSON(w, 404, map[string]any{"status": 404, "message": "Not found"})
		}
	}))
}

func TestOnePasswordConnect(t *testing.T) {
	var requests atomic.Int32
	srv := onePasswordServer(t, &requests)
	defer srv.Close()
	env := Env{}
	kw := Kwargs{"url": srv.URL + "/", "token": "connect-token", "vault": "Production", "item": `DB "prod"`}
	look := func(k Kwargs) (any, error) { return lookup(t, "onepassword_connect", env, k) }

	v, err := look(kw)
	wantValue(t, "default field", v, err, "primary-pw")
	v, err = look(kw.with("field", "USERNAME"))
	wantValue(t, "label in another case", v, err, "admin")
	v, err = look(kw.with("field", "notesPlain"))
	wantValue(t, "notes", v, err, "line 1\nline 2")
	v, err = look(kw.with("field", "rpw0000000000000000000000a"))
	wantValue(t, "field by id", v, err, "replica-pw")
	v, err = look(kw.with("section", "replica"))
	wantValue(t, "section by label", v, err, "replica-pw")
	v, err = look(kw.with("section", "REPLICA"))
	wantValue(t, "section label in another case", v, err, "replica-pw")
	v, err = look(kw.with("section", "add more").with("field", "empty"))
	wantValue(t, "section by id, empty value", v, err, "")
	v, err = look(kw.with("field", "username").with("vault", opVault).with("item", opItem))
	wantValue(t, "vault and item by id", v, err, "admin")
	// By ID, the item is read straight away: no vault or title queries.
	requests.Store(0)
	_, _ = look(kw.with("vault", opVault).with("item", opItem))
	if n := requests.Load(); n != 1 {
		t.Errorf("by id: %d requests, want 1", n)
	}
	v, err = look(kw.with("item", opIDTitled))
	wantValue(t, "title that looks like an id", v, err, "found-by-title")

	// A label two fields have (in any case) names neither: a section must
	// tell them apart.
	item := &onePasswordItem{Fields: []onePasswordField{{ID: "a", Label: "x", Value: "1"}, {ID: "b", Label: "X", Value: "2"}}}
	_, err = item.field("x", "")
	wantClass(t, "ambiguous label", err, "ValueError")

	_, err = look(kw.with("field", "nope"))
	wantClass(t, "missing field", err, "KeyError")
	_, err = look(kw.with("section", "nope"))
	wantClass(t, "missing section", err, "KeyError")
	_, err = look(kw.with("vault", "Nope"))
	wantClass(t, "missing vault", err, "ValueError")
	_, err = look(kw.with("vault", "Twice"))
	wantClass(t, "two vaults", err, "ValueError")
	// Names are matched in their case: "production" is another vault,
	// whose items this server does not have.
	_, err = look(kw.with("vault", "PRODUCTION"))
	wantClass(t, "vault name in another case", err, "ValueError")
	_, err = look(kw.with("item", "Nope"))
	wantClass(t, "missing item", err, "ValueError")
	_, err = look(kw.with("item", " "))
	wantClass(t, "blank item", err, "ValueError")
	// Names, titles and labels are not trimmed: with spaces around them
	// they name nothing here.
	_, err = look(kw.with("vault", " Production "))
	wantClass(t, "vault name with spaces", err, "ValueError")
	_, err = look(kw.with("item", ` DB "prod" `))
	wantClass(t, "item title with spaces", err, "ValueError")
	_, err = look(kw.with("field", " username "))
	wantClass(t, "field label with spaces", err, "KeyError")
	_, err = look(kw.with("section", " Replica "))
	wantClass(t, "section label with spaces", err, "KeyError")
	_, err = look(kw.with("vault", opOtherVault).with("item", opItem))
	if he, ok := err.(*HTTPError); !ok || he.StatusCode != 403 {
		t.Errorf("vault not allowed: %v", err)
	}
	_, err = look(kw.with("token", "wrong"))
	if he, ok := err.(*HTTPError); !ok || he.StatusCode != 401 {
		t.Errorf("wrong token: %v", err)
	}
	// A redirect is not followed: the token goes with every request.
	_, err = look(kw.with("url", srv.URL+"/redirect"))
	if he, ok := err.(*HTTPError); !ok || he.StatusCode != 302 {
		t.Errorf("redirect: %v", err)
	}
	_, err = look(Kwargs{"url": srv.URL, "vault": "Production", "item": "x"})
	wantClass(t, "no token", err, "KeyError")
}
