package api

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// setOAuthLifetime replaces the OAUTH2_PROVIDER setting with one whose
// ACCESS_TOKEN_EXPIRE_SECONDS is secs, restoring the default afterwards
// (cleanSettings removes the row, so the registry default applies again).
func setOAuthLifetime(t *testing.T, d *dbServer, secs int64) {
	t.Helper()
	d.cleanSettings("OAUTH2_PROVIDER")
	val := fmt.Sprintf(`{"ACCESS_TOKEN_EXPIRE_SECONDS": %d, "AUTHORIZATION_CODE_EXPIRE_SECONDS": 600, "REFRESH_TOKEN_EXPIRE_SECONDS": 2628000}`, secs)
	if _, err := d.DB.Pool.Exec(context.Background(),
		`INSERT INTO conf_setting (created, modified, key, value, user_id) VALUES (now(), now(), 'OAUTH2_PROVIDER', $1::jsonb, NULL)`, val); err != nil {
		t.Fatal(err)
	}
	if err := d.Settings.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// tokenResponse is the slice of a created token's JSON the tests check.
type tokenResponse struct {
	ID        int64     `json:"id"`
	Created   time.Time `json:"created"`
	Expires   time.Time `json:"expires"`
	Token     string    `json:"token"`
	Refresh   string    `json:"refresh_token"`
	ExpiresIn int64     `json:"expires_in"`
}

// lifetimeSeconds is expires-created in seconds: Unix seconds, not a
// Duration, which saturates near 292 years (the two timestamps are taken
// a moment apart by the server, so callers allow a small tolerance).
func (tr tokenResponse) lifetimeSeconds() float64 {
	return float64(tr.Expires.Unix() - tr.Created.Unix())
}

// A token created with an expires_in override gets that lifetime; without
// one (or with 0) it gets the global ACCESS_TOKEN_EXPIRE_SECONDS. Regular
// users may only shorten it, superusers may extend it up to the cap;
// anything else is a 400 field error on expires_in.
func TestTokenExpiresIn(t *testing.T) {
	d := newDBServer(t, "zz-token-expiresin")
	setOAuthLifetime(t, d, 3600)
	ctx := context.Background()
	var tokenIDs []int64
	t.Cleanup(func() {
		if err := d.DB.Tx(ctx, func(tx pgx.Tx) error {
			return d.Cascade.Delete(ctx, tx, "main_oauth2accesstoken", "id", tokenIDs)
		}); err != nil {
			t.Errorf("delete tokens: %v", err)
		}
	})
	create := func(body map[string]any) (int, tokenResponse, string) {
		t.Helper()
		st, resp := d.do("POST", fmt.Sprintf("/api/v2/users/%d/personal_tokens/", d.user.ID), body)
		var tr tokenResponse
		if st == http.StatusCreated {
			if err := json.Unmarshal([]byte(resp), &tr); err != nil {
				t.Fatalf("created token: %v %s", err, resp)
			}
			tokenIDs = append(tokenIDs, tr.ID)
		}
		return st, tr, resp
	}
	checkLifetime := func(name string, tr tokenResponse, want int64) {
		t.Helper()
		if got := tr.lifetimeSeconds(); math.Abs(got-float64(want)) > 2 {
			t.Errorf("%s: lifetime %v seconds, want %d", name, got, want)
		}
	}
	fieldErr := func(name, resp string) {
		t.Helper()
		var errs map[string][]string
		if err := json.Unmarshal([]byte(resp), &errs); err != nil || len(errs["expires_in"]) == 0 {
			t.Errorf("%s: want an expires_in field error, got %s", name, resp)
		}
	}

	// A regular user: shorten, keep the default at or below the global.
	d.user.IsSuperuser = false
	for _, tc := range []struct {
		name string
		body map[string]any
		want int64
	}{
		{"omitted", map[string]any{}, 3600},
		{"zero is the default", map[string]any{"expires_in": 0}, 3600},
		{"shorter", map[string]any{"expires_in": 600}, 600},
		{"equal to the global", map[string]any{"expires_in": 3600}, 3600},
		{"numeric string", map[string]any{"expires_in": "600"}, 600},
	} {
		st, tr, resp := create(tc.body)
		if st != http.StatusCreated {
			t.Errorf("regular user %s: got %d %s, want 201", tc.name, st, resp)
			continue
		}
		checkLifetime("regular user "+tc.name, tr, tc.want)
	}
	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"longer than the global", map[string]any{"expires_in": 3601}},
		{"negative", map[string]any{"expires_in": -5}},
		{"non-integer number", map[string]any{"expires_in": 1.5}},
		{"fraction string", map[string]any{"expires_in": "3600.5"}},
		{"duration string", map[string]any{"expires_in": "30d"}},
		{"boolean", map[string]any{"expires_in": true}},
	} {
		st, _, resp := create(tc.body)
		if st != http.StatusBadRequest {
			t.Errorf("regular user %s: got %d %s, want 400", tc.name, st, resp)
			continue
		}
		fieldErr("regular user "+tc.name, resp)
	}

	// A superuser: extend up to the cap, never past it.
	d.user.IsSuperuser = true
	for _, tc := range []struct {
		name string
		body map[string]any
		want int64
	}{
		{"longer than the global", map[string]any{"expires_in": 7200}, 7200},
		{"at the cap", map[string]any{"expires_in": maxTokenLifetime}, maxTokenLifetime},
	} {
		st, tr, resp := create(tc.body)
		if st != http.StatusCreated {
			t.Errorf("superuser %s: got %d %s, want 201", tc.name, st, resp)
			continue
		}
		checkLifetime("superuser "+tc.name, tr, tc.want)
	}
	st, _, resp := create(map[string]any{"expires_in": maxTokenLifetime + 1})
	if st != http.StatusBadRequest {
		t.Errorf("superuser past the cap: got %d %s, want 400", st, resp)
	} else {
		fieldErr("superuser past the cap", resp)
	}
}

// Refreshing an application token through /api/o/token/ carries over the
// lifetime it was issued with, rather than reverting to the global default.
func TestTokenRefreshCarriesLifetime(t *testing.T) {
	d := newDBServer(t, "zz-token-refresh")
	setOAuthLifetime(t, d, 3600)
	ctx := context.Background()

	var orgID int64
	if err := d.DB.Pool.QueryRow(ctx, `SELECT id FROM main_organization ORDER BY id LIMIT 1`).Scan(&orgID); err != nil {
		t.Fatal(err)
	}
	st, resp := d.do("POST", "/api/v2/applications/", map[string]any{
		"name": "zz-expires-refresh-app", "organization": orgID,
		"client_type": "confidential", "authorization_grant_type": "password", "redirect_uris": "",
	})
	d.expect(st, resp, http.StatusCreated, "")
	var app struct {
		ID           int64  `json:"id"`
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	if err := json.Unmarshal([]byte(resp), &app); err != nil {
		t.Fatalf("application: %v %s", err, resp)
	}
	t.Cleanup(func() {
		_, _ = d.do("DELETE", fmt.Sprintf("/api/v2/applications/%d/", app.ID), nil)
	})

	// A token issued with a shortened lifetime, as the superuser.
	st, resp = d.do("POST", fmt.Sprintf("/api/v2/users/%d/tokens/", d.user.ID), map[string]any{
		"application": app.ID, "scope": "write", "expires_in": 600,
	})
	d.expect(st, resp, http.StatusCreated, "")
	var tok tokenResponse
	if err := json.Unmarshal([]byte(resp), &tok); err != nil {
		t.Fatalf("token: %v %s", err, resp)
	}
	if tok.Refresh == "" || tok.Refresh == censorValue {
		t.Fatalf("no refresh token in %s", resp)
	}
	t.Cleanup(func() {
		_ = d.DB.Tx(ctx, func(tx pgx.Tx) error {
			return d.Cascade.Delete(ctx, tx, "main_oauth2accesstoken", "id", []int64{tok.ID})
		})
	})

	// Refresh it: the new access token is issued for the same 600 seconds,
	// not the 3600-second global default.
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok.Refresh}}
	r := httptest.NewRequest("POST", "/api/o/token/", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.SetBasicAuth(app.ClientID, app.ClientSecret)
	w := httptest.NewRecorder()
	d.Routes().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("refresh: got %d %s, want 200", w.Code, w.Body.String())
	}
	var refreshed tokenResponse
	if err := json.Unmarshal(w.Body.Bytes(), &refreshed); err != nil {
		t.Fatalf("refresh response: %v %s", err, w.Body.String())
	}
	if refreshed.ExpiresIn != 600 {
		t.Errorf("refreshed expires_in: got %d, want 600 (the issued lifetime)", refreshed.ExpiresIn)
	}
}
