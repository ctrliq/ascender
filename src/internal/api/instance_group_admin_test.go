package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

// An admin of a container group who is not a superuser cannot point its
// pods at another cluster or shape them: setting a credential takes use of
// it (one the user may not use reads as one that does not exist, so ids
// cannot be probed), and pod_spec_override is the superuser's. A
// credential already on the group stays through other changes and can be
// removed.
func TestInstanceGroupAdminCredentialAndPodSpec(t *testing.T) {
	d := newDBServer(t, "zz-ig-admin")
	ctx := context.Background()
	t.Cleanup(func() {
		if _, err := d.Q().Exec(ctx, `DELETE FROM main_rbac_roles_members WHERE user_id = $1`, d.user.ID); err != nil {
			t.Errorf("remove role memberships: %v", err)
		}
	})
	var org, kube int64
	if err := d.Q().QueryRow(ctx, `SELECT id FROM main_organization ORDER BY id LIMIT 1`).Scan(&org); err != nil {
		t.Skip("no organization")
	}
	if err := d.Q().QueryRow(ctx, `SELECT id FROM main_credentialtype WHERE namespace = 'kubernetes_bearer_token' AND managed`).Scan(&kube); err != nil {
		t.Skip("no Kubernetes bearer token credential type")
	}
	newCred := func(name string) int64 {
		st, resp := d.do("POST", "/api/v2/credentials/", map[string]any{"name": name, "credential_type": kube, "organization": org,
			"inputs": map[string]any{"host": "https://kubernetes.invalid", "bearer_token": "zz-" + name}})
		d.expect(st, resp, http.StatusCreated, "")
		id := d.id(resp)
		t.Cleanup(func() {
			d.user.IsSuperuser = true
			if st, resp := d.do("DELETE", fmt.Sprintf("/api/v2/credentials/%d/", id), nil); st != http.StatusNoContent {
				t.Errorf("delete credential: %d %s", st, resp)
			}
		})
		return id
	}
	mine, theirs := newCred("zz-ig-admin-mine"), newCred("zz-ig-admin-theirs")
	const podSpec = "metadata:\n  namespace: zz-ig-admin\n"
	st, resp := d.do("POST", "/api/v2/instance_groups/", map[string]any{"name": "zz-ig-admin", "is_container_group": true, "pod_spec_override": podSpec})
	d.expect(st, resp, http.StatusCreated, "")
	ig := d.id(resp)
	path := fmt.Sprintf("/api/v2/instance_groups/%d/", ig)
	t.Cleanup(func() {
		d.user.IsSuperuser = true
		if st, resp := d.do("DELETE", path, nil); st != http.StatusNoContent {
			t.Errorf("delete instance group: %d %s", st, resp)
		}
	})
	roleOf := func(sql string, id int64) int64 {
		var role int64
		if err := d.Q().QueryRow(ctx, sql, id).Scan(&role); err != nil {
			t.Fatal(err)
		}
		return role
	}
	for _, role := range []int64{
		roleOf(`SELECT admin_role_id FROM main_instancegroup WHERE id = $1`, ig),
		roleOf(`SELECT member_role_id FROM main_organization WHERE id = $1`, org),
		roleOf(`SELECT use_role_id FROM main_credential WHERE id = $1`, mine),
	} {
		st, resp := d.do("POST", fmt.Sprintf("/api/v2/users/%d/roles/", d.user.ID), map[string]any{"id": role})
		d.expect(st, resp, http.StatusNoContent, "")
	}
	group := func() (cred any, spec string) {
		t.Helper()
		st, resp := d.do("GET", path, nil)
		d.expect(st, resp, http.StatusOK, "")
		var v struct {
			Credential      any    `json:"credential"`
			PodSpecOverride string `json:"pod_spec_override"`
		}
		if err := json.Unmarshal([]byte(resp), &v); err != nil {
			t.Fatal(err)
		}
		return v.Credential, v.PodSpecOverride
	}

	d.user.IsSuperuser = false
	st, resp = d.do("POST", "/api/v2/instance_groups/", map[string]any{"name": "zz-ig-admin-new", "is_container_group": true})
	if st != http.StatusForbidden {
		t.Errorf("create as a group admin: got %d %s, want 403", st, resp)
	}
	notFound := fmt.Sprintf(`{"credential":["Invalid pk \"%d\" - object does not exist."]}`, theirs)
	st, resp = d.do("PATCH", path, map[string]any{"credential": theirs, "is_container_group": true})
	d.expect(st, resp, http.StatusBadRequest, notFound)
	st, resp = d.do("PATCH", path, map[string]any{"credential": mine, "is_container_group": true})
	d.expect(st, resp, http.StatusOK, "")
	st, resp = d.do("PATCH", path, map[string]any{"credential": theirs, "is_container_group": true})
	d.expect(st, resp, http.StatusBadRequest, notFound)
	if cred, _ := group(); cred != float64(mine) {
		t.Fatalf("credential %v after a refused change, want %d", cred, mine)
	}

	// The pod spec is the superuser's, alone or with other changes.
	for _, body := range []map[string]any{
		{"pod_spec_override": "metadata:\n  namespace: zz-elsewhere\n"},
		{"pod_spec_override": ""},
		{"max_forks": 5, "pod_spec_override": "spec:\n  serviceAccountName: zz-other\n"},
	} {
		st, resp = d.do("PATCH", path, body)
		d.expect(st, resp, http.StatusForbidden, `{"detail":"Only a system administrator can change pod_spec_override."}`)
	}
	if _, spec := group(); spec != podSpec {
		t.Fatalf("pod_spec_override %q after refused changes, want %q", spec, podSpec)
	}
	// Sending it unchanged is not a change.
	st, resp = d.do("PATCH", path, map[string]any{"pod_spec_override": podSpec, "max_forks": 5})
	d.expect(st, resp, http.StatusOK, "")

	// Set by a superuser, a credential the admin may not use stays through
	// other changes, and the admin may remove it.
	d.user.IsSuperuser = true
	st, resp = d.do("PATCH", path, map[string]any{"credential": theirs, "is_container_group": true})
	d.expect(st, resp, http.StatusOK, "")
	d.user.IsSuperuser = false
	st, resp = d.do("PATCH", path, map[string]any{"max_concurrent_jobs": 3})
	d.expect(st, resp, http.StatusOK, "")
	if cred, _ := group(); cred != float64(theirs) {
		t.Fatalf("credential %v after an edit, want %d", cred, theirs)
	}
	st, resp = d.do("PATCH", path, map[string]any{"credential": nil})
	d.expect(st, resp, http.StatusOK, "")
	if cred, _ := group(); cred != nil {
		t.Errorf("credential %v after removing it, want none", cred)
	}
}
