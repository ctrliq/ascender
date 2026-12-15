package api

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ctrliq/ascender/internal/auth"
	ascrypto "github.com/ctrliq/ascender/internal/crypto"
	"github.com/ctrliq/ascender/internal/sso"
)

// fakeFederated plays Ascender Federated: the authenticate API and an
// OpenID Connect provider signing RS256 ID tokens with a test key.
type fakeFederated struct {
	t      *testing.T
	srv    *httptest.Server
	key    *rsa.PrivateKey
	id     string
	secret string

	mu sync.Mutex
	// users are the password accounts: username -> password and claims.
	users map[string]fakeFedUser
	// sent counts the authenticate calls per username.
	sent map[string]int
	// status, when set, is what the authenticate API answers instead.
	status int
	// sso is the claims the next OIDC login gets; nonce what it was asked.
	sso   map[string]any
	nonce string
	// redirectURI is the one the authorize request named.
	redirectURI string
}

type fakeFedUser struct {
	password string
	claims   map[string]any
}

func newFakeFederated(t *testing.T) *fakeFederated {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeFederated{t: t, key: k, id: "zz-client", secret: "zz-secret", users: map[string]fakeFedUser{}, sent: map[string]int{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/federation/v1/authenticate", f.authenticate)
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, 200, map[string]any{
			"issuer": f.srv.URL, "authorization_endpoint": f.srv.URL + "/oauth/authorize", "token_endpoint": f.srv.URL + "/oauth/token",
			"userinfo_endpoint": f.srv.URL + "/oauth/userinfo", "jwks_uri": f.srv.URL + "/oauth/jwks",
			"token_endpoint_auth_methods_supported": []string{"client_secret_basic", "client_secret_post"},
		})
	})
	mux.HandleFunc("GET /oauth/jwks", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, 200, map[string]any{"keys": []any{map[string]any{"kty": "RSA", "kid": "k1", "alg": "RS256", "use": "sig",
			"n": base64.RawURLEncoding.EncodeToString(f.key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(f.key.E)).Bytes())}}})
	})
	mux.HandleFunc("POST /oauth/token", f.token)
	mux.HandleFunc("GET /oauth/userinfo", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer zz-access" {
			writeTestJSON(w, 401, map[string]any{"error": "invalid_token"})
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		writeTestJSON(w, 200, f.sso)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func writeTestJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeFederated) authenticate(w http.ResponseWriter, r *http.Request) {
	id, secret, ok := r.BasicAuth()
	var body struct{ Username, Password string }
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent[body.Username]++
	switch {
	case f.status != 0:
		writeTestJSON(w, f.status, map[string]any{"error": "server_error"})
	case !ok || id != f.id || secret != f.secret:
		writeTestJSON(w, 401, map[string]any{"error": "invalid_client"})
	case f.users[body.Username].password == "" || f.users[body.Username].password != body.Password:
		writeTestJSON(w, 401, map[string]any{"error": "invalid_credentials"})
	default:
		writeTestJSON(w, 200, f.users[body.Username].claims)
	}
}

func (f *fakeFederated) token(w http.ResponseWriter, r *http.Request) {
	id, secret, ok := r.BasicAuth()
	_ = r.ParseForm()
	f.mu.Lock()
	defer f.mu.Unlock()
	if !ok || id != f.id || secret != f.secret || r.PostForm.Get("code") != "zz-code" || r.PostForm.Get("redirect_uri") != f.redirectURI {
		writeTestJSON(w, 400, map[string]any{"error": "invalid_grant"})
		return
	}
	now := time.Now().Unix()
	claims := map[string]any{"iss": f.srv.URL, "aud": f.id, "iat": now, "exp": now + 300, "auth_time": now, "nonce": f.nonce}
	for k, v := range f.sso {
		claims[k] = v
	}
	writeTestJSON(w, 200, map[string]any{"access_token": "zz-access", "token_type": "Bearer", "expires_in": 3600, "id_token": f.sign(claims)})
}

func (f *fakeFederated) sign(claims map[string]any) string {
	h, _ := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT", "kid": "k1"})
	p, _ := json.Marshal(claims)
	in := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(p)
	d := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, f.key, crypto.SHA256, d[:])
	if err != nil {
		f.t.Fatal(err)
	}
	return in + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func (f *fakeFederated) setUser(username, password string, claims map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.users[username] = fakeFedUser{password, claims}
}

func (f *fakeFederated) calls(username string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sent[username]
}

func (f *fakeFederated) settings(extra map[string]any) map[string]any {
	m := map[string]any{"FEDERATED_AUTH_URL": f.srv.URL + "/", "FEDERATED_AUTH_CLIENT_ID": f.id, "FEDERATED_AUTH_CLIENT_SECRET": f.secret}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

// fedLoad gives the test server's settings file these values: the
// FEDERATED_AUTH_ settings an earlier load gave are the database's again
// first, so they can be given anew.
func fedLoad(t *testing.T, d *dbServer, values map[string]any) {
	t.Helper()
	for _, f := range d.Settings.Registry.Fields {
		if strings.HasPrefix(f.Key, "FEDERATED_AUTH_") {
			d.Settings.DropFile(f.Key)
		}
	}
	loadTestSettingsFile(t, d, values)
}

func fedClaims(sub, username string, asc map[string]any) map[string]any {
	c := map[string]any{"sub": sub, "preferred_username": username, "email": username + "@Example.COM", "email_verified": true,
		"given_name": "Zz", "family_name": "Fed " + username, "name": "Zz Fed", "auth_source": "ldap:Corp", "groups": []any{"ops"}}
	if asc != nil {
		c["ascender"] = asc
	}
	return c
}

// fedRoles are the roles u holds directly: "org/admin_role", "team:org/name".
func fedRoles(t *testing.T, d *dbServer, uid int64) map[string]bool {
	t.Helper()
	rows, err := d.Q().Query(context.Background(), `SELECT o.name || '/' || CASE rm.role_id WHEN o.admin_role_id THEN 'admin_role' WHEN o.auditor_role_id THEN 'auditor_role' ELSE 'member_role' END
		FROM main_rbac_roles_members rm JOIN main_organization o ON rm.role_id IN (o.admin_role_id, o.auditor_role_id, o.member_role_id) WHERE rm.user_id = $1
		UNION SELECT 'team:' || o.name || '/' || t.name FROM main_rbac_roles_members rm JOIN main_team t ON t.member_role_id = rm.role_id
		JOIN main_organization o ON o.id = t.organization_id WHERE rm.user_id = $1`, uid)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out[s] = true
	}
	return out
}

func fedMakeUser(t *testing.T, d *dbServer, username, password string) int64 {
	t.Helper()
	hash := "!zz"
	if password != "" {
		h, err := ascrypto.MakePassword(password)
		if err != nil {
			t.Fatal(err)
		}
		hash = h
	}
	var id int64
	if err := d.Q().QueryRow(context.Background(), `INSERT INTO auth_user (password, is_superuser, username, first_name, last_name, email, is_staff, is_active, date_joined)
		VALUES ($1, false, $2, '', '', '', false, true, now()) RETURNING id`, hash, username).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// Password logins go to Ascender Federated first: an accepted password
// signs the user in with the claims' grants, a refused one or a Federated
// that cannot answer passes the login on, and a local account is never
// sent.
func TestFederatedAuthPasswordLogin(t *testing.T) {
	d, _ := newScratchServer(t, "zz-fed-password")
	ctx := context.Background()
	f := newFakeFederated(t)
	fedLoad(t, d, f.settings(map[string]any{"FEDERATED_AUTH_PASSWORD_LOGIN": true}))

	grants := map[string]any{"is_superuser": false, "is_system_auditor": true,
		"organizations": []any{map[string]any{"name": "FedOrg", "roles": []any{"member", "admin"}}},
		"teams":         []any{map[string]any{"name": "FedTeam", "organization": "FedOrg"}}}
	f.setUser("jdoe", "pw-jdoe", fedClaims("sub-jdoe", "jdoe", grants))

	// Accepted: a new external account with the claims' grants.
	u, backend := d.authenticatePassword(ctx, "jdoe", "pw-jdoe")
	if u == nil || backend != federatedPasswordBackendPath {
		t.Fatalf("accepted: %v %s", u, backend)
	}
	if u.Username != "jdoe" || u.Email != "jdoe@example.com" || u.FirstName != "Zz" || u.LastName != "Fed jdoe" || u.IsSuperuser || !u.IsSystemAuditor {
		t.Errorf("user %+v", u)
	}
	if ascrypto.IsUsablePassword(u.PasswordHash()) {
		t.Error("the Federated account has a usable password")
	}
	if kind, _ := d.externalAccount(ctx, d.Q(), u.ID); kind != "social" {
		t.Errorf("external_account %q", kind)
	}
	if row, _ := d.socialByUID(ctx, d.Q(), sso.Federated, "sub-jdoe"); row == nil || row.UserID != u.ID || row.ExtraData["auth_source"] != "ldap:Corp" {
		t.Errorf("social row %+v", row)
	}
	if got := fedRoles(t, d, u.ID); len(got) != 3 || !got["FedOrg/admin_role"] || !got["FedOrg/member_role"] || !got["team:FedOrg/FedTeam"] {
		t.Errorf("roles %v", got)
	}
	found := false
	for _, b := range d.authenticationBackends(ctx) {
		found = found || b == federatedPasswordBackendPath
	}
	if !found || !d.sessionBackendOK(ctx, &auth.Session{Data: map[string]any{"_auth_user_backend": federatedPasswordBackendPath}}) {
		t.Error("the password backend is not listed or its sessions are refused")
	}

	// Refused: nothing else accepts it either.
	if u, _ := d.authenticatePassword(ctx, "jdoe", "wrong"); u != nil {
		t.Errorf("wrong password signed in %s", u.Username)
	}

	// A local account is never sent, in any spelling, whatever the
	// password, and still signs in locally.
	fedMakeUser(t, d, "zzlocal", "pw-local")
	f.setUser("zzlocal", "pw-fed", fedClaims("sub-zzlocal", "zzlocal", nil))
	for _, name := range []string{"zzlocal", "ZZLocal", " zzlocal "} {
		if u, _ := d.authenticatePassword(ctx, name, "pw-fed"); u != nil {
			t.Errorf("%q signed in with the Federated password", name)
		}
		if n := f.calls(name); n != 0 {
			t.Errorf("%q was sent to Federated %d times", name, n)
		}
	}
	if u, backend := d.authenticatePassword(ctx, "zzlocal", "pw-local"); u == nil || backend != localBackendPath {
		t.Errorf("local login: %v %s", u, backend)
	}

	// An account with a password and an external login is not local: it is
	// sent, and when Federated refuses or cannot answer, the login falls
	// through to the local password.
	mixed := fedMakeUser(t, d, "zzmixed", "pw-mixed")
	if _, err := d.Q().Exec(ctx, `INSERT INTO social_auth_usersocialauth (provider, uid, extra_data, user_id, created, modified) VALUES ('google-oauth2', 'zzmixed', '{}', $1, now(), now())`, mixed); err != nil {
		t.Fatal(err)
	}
	check := func(what string) {
		t.Helper()
		before := f.calls("zzmixed")
		if u, backend := d.authenticatePassword(ctx, "zzmixed", "pw-mixed"); u == nil || u.ID != mixed || backend != localBackendPath {
			t.Errorf("%s: %v %s", what, u, backend)
		}
		if f.calls("zzmixed") != before+1 && what != "unreachable" {
			t.Errorf("%s: not sent to Federated", what)
		}
	}
	check("refused")
	f.mu.Lock()
	f.status = http.StatusServiceUnavailable
	f.mu.Unlock()
	check("server error")
	f.mu.Lock()
	f.status = 0
	f.secret = "rotated"
	f.mu.Unlock()
	check("invalid client")
	f.mu.Lock()
	f.secret = "zz-secret"
	f.mu.Unlock()
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	fedLoad(t, d, f.settings(map[string]any{"FEDERATED_AUTH_PASSWORD_LOGIN": true, "FEDERATED_AUTH_URL": down.URL}))
	start := time.Now()
	check("unreachable")
	if time.Since(start) > 5*time.Second {
		t.Errorf("an unreachable Federated held the login for %s", time.Since(start))
	}

	// Switched off: nothing is sent.
	fedLoad(t, d, f.settings(nil))
	before := f.calls("jdoe")
	if u, _ := d.authenticatePassword(ctx, "jdoe", "pw-jdoe"); u != nil || f.calls("jdoe") != before {
		t.Errorf("sent with password logins off: %v", u)
	}
	if d.sessionBackendOK(ctx, &auth.Session{Data: map[string]any{"_auth_user_backend": federatedPasswordBackendPath}}) {
		t.Error("its sessions survive password logins being turned off")
	}
}

// The claims' grants: granted at each login, removed only with the
// FEDERATED_AUTH_REMOVE_ settings; organizations and teams created only
// with FEDERATED_AUTH_AUTO_CREATE_OBJECTS; accounts matched by sub, then by
// username when they have no usable password.
func TestFederatedAuthClaimMapping(t *testing.T) {
	d, _ := newScratchServer(t, "zz-fed-claims")
	ctx := context.Background()
	f := newFakeFederated(t)
	base := map[string]any{"FEDERATED_AUTH_PASSWORD_LOGIN": true}
	fedLoad(t, d, f.settings(base))

	// An organization role given in Ascender.
	if _, err := d.ssoCreateOrg(ctx, "LocalOrg"); err != nil {
		t.Fatal(err)
	}
	full := map[string]any{"is_superuser": true, "is_system_auditor": true,
		"organizations": []any{map[string]any{"name": "OrgA", "roles": []any{"admin", "auditor", "bogus"}}, map[string]any{"name": "OrgB", "roles": []any{"member"}}},
		"teams":         []any{map[string]any{"name": "T1", "organization": "OrgA"}, map[string]any{"name": "T2", "organization": "OrgB"}}}
	f.setUser("ann", "pw", fedClaims("sub-ann", "ann", full))
	u, _ := d.authenticatePassword(ctx, "ann", "pw")
	if u == nil || !u.IsSuperuser || !u.IsSystemAuditor {
		t.Fatalf("first login: %+v", u)
	}
	t.Cleanup(func() { _, _ = d.Q().Exec(ctx, `DELETE FROM main_rbac_roles_members WHERE user_id = $1`, u.ID) })
	localOrg := colOf[int64](ctx, d.Q(), "main_organization", "member_role_id", d.orgID(t, "LocalOrg"))
	if _, err := d.Q().Exec(ctx, `INSERT INTO main_rbac_roles_members (role_id, user_id) VALUES ($1, $2)`, localOrg, u.ID); err != nil {
		t.Fatal(err)
	}
	want := "LocalOrg/member_role OrgA/admin_role OrgA/auditor_role OrgB/member_role team:OrgA/T1 team:OrgB/T2"
	if got := sortedKeysOf(fedRoles(t, d, u.ID)); got != want {
		t.Errorf("first login roles %s", got)
	}

	// Fewer grants, removal off: nothing is taken away.
	less := map[string]any{"organizations": []any{map[string]any{"name": "OrgA", "roles": []any{"admin"}}}, "teams": []any{}}
	f.setUser("ann", "pw", fedClaims("sub-ann", "ann", less))
	if u, _ = d.authenticatePassword(ctx, "ann", "pw"); u == nil || !u.IsSuperuser || !u.IsSystemAuditor {
		t.Fatalf("removal off: %+v", u)
	}
	if got := sortedKeysOf(fedRoles(t, d, u.ID)); got != want {
		t.Errorf("removal off roles %s", got)
	}

	// No ascender claim: the grants are left alone even with removal on.
	on := map[string]any{"FEDERATED_AUTH_PASSWORD_LOGIN": true, "FEDERATED_AUTH_REMOVE_SUPERUSERS": true, "FEDERATED_AUTH_REMOVE_SYSTEM_AUDITORS": true,
		"FEDERATED_AUTH_REMOVE_ORGANIZATIONS": true, "FEDERATED_AUTH_REMOVE_TEAMS": true}
	fedLoad(t, d, f.settings(on))
	f.setUser("ann", "pw", fedClaims("sub-ann", "ann", nil))
	if u, _ = d.authenticatePassword(ctx, "ann", "pw"); u == nil || !u.IsSuperuser {
		t.Fatalf("no claim: %+v", u)
	}
	if got := sortedKeysOf(fedRoles(t, d, u.ID)); got != want {
		t.Errorf("no claim roles %s", got)
	}

	// Removal on: only what the claims grant is left.
	f.setUser("ann", "pw", fedClaims("sub-ann", "ann", less))
	if u, _ = d.authenticatePassword(ctx, "ann", "pw"); u == nil || u.IsSuperuser || u.IsSystemAuditor {
		t.Fatalf("removal on: %+v", u)
	}
	if got := sortedKeysOf(fedRoles(t, d, u.ID)); got != "OrgA/admin_role" {
		t.Errorf("removal on roles %s", got)
	}

	// Auto creation off: grants in organizations that do not exist are
	// ignored, the others still apply.
	fedLoad(t, d, f.settings(map[string]any{"FEDERATED_AUTH_PASSWORD_LOGIN": true, "FEDERATED_AUTH_AUTO_CREATE_OBJECTS": false}))
	f.setUser("ann", "pw", fedClaims("sub-ann", "ann", map[string]any{"organizations": []any{map[string]any{"name": "NoSuchOrg", "roles": []any{"member"}},
		map[string]any{"name": "OrgB", "roles": []any{"member"}}}, "teams": []any{map[string]any{"name": "NoSuchTeam", "organization": "OrgB"}}}))
	if u, _ = d.authenticatePassword(ctx, "ann", "pw"); u == nil {
		t.Fatal("auto create off: refused")
	}
	if ok, _ := dbExistsQ(d.Q(), `SELECT 1 FROM main_organization WHERE name = 'NoSuchOrg' UNION SELECT 1 FROM main_team WHERE name = 'NoSuchTeam'`); ok {
		t.Error("created an organization or team with auto creation off")
	}
	if got := fedRoles(t, d, u.ID); !got["OrgB/member_role"] {
		t.Errorf("auto create off roles %v", got)
	}

	// Matched by sub: a new username at Federated keeps the account.
	f.setUser("ann.renamed", "pw", fedClaims("sub-ann", "ann.renamed", nil))
	if u2, _ := d.authenticatePassword(ctx, "ann.renamed", "pw"); u2 == nil || u2.ID != u.ID || u2.Username != "ann" {
		t.Errorf("renamed: %+v", u2)
	}

	// Matched by username: an account without a password is linked.
	placeholder := fedMakeUser(t, d, "Bob", "")
	f.setUser("bob", "pw", fedClaims("sub-bob", "bob", nil))
	if u2, _ := d.authenticatePassword(ctx, "bob", "pw"); u2 == nil || u2.ID != placeholder {
		t.Errorf("placeholder: %+v", u2)
	}
	// A local account the claims' username names is never taken over, and
	// no second account is made beside it.
	fedMakeUser(t, d, "carol", "pw-carol")
	f.setUser("carol.f", "pw", fedClaims("sub-carol", "Carol", nil))
	if u2, _ := d.authenticatePassword(ctx, "carol.f", "pw"); u2 != nil {
		t.Errorf("took over a local account: %+v", u2)
	}
	if ok, _ := dbExistsQ(d.Q(), `SELECT 1 FROM social_auth_usersocialauth WHERE uid = 'sub-carol'`); ok {
		t.Error("the local account was linked")
	}
	// Nor is an account already linked to another Federated identity.
	f.setUser("bob2", "pw", fedClaims("sub-bob-2", "bob", nil))
	if u2, _ := d.authenticatePassword(ctx, "bob2", "pw"); u2 != nil {
		t.Errorf("a second Federated identity took over bob: %+v", u2)
	}
}

func (d *dbServer) orgID(t *testing.T, name string) int64 {
	t.Helper()
	var id int64
	if err := d.Q().QueryRow(context.Background(), `SELECT id FROM main_organization WHERE name = $1`, name).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func sortedKeysOf(m map[string]bool) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return strings.Join(keys, " ")
}

// The single sign-on round trip: the button, /sso/login/federated/ to the
// authorization endpoint with the scopes and a nonce, and the callback
// validating the ID token and signing the user in with the claims' grants.
func TestFederatedAuthSSO(t *testing.T) {
	d, _ := newScratchServer(t, "zz-fed-sso")
	ctx := context.Background()
	f := newFakeFederated(t)
	fedLoad(t, d, f.settings(nil))
	h := d.SSORoutes()

	st, body := d.do("GET", "/api/v2/auth/", nil)
	if st != 200 || !strings.Contains(body, `"federated":{"login_url":"/sso/login/federated/","complete_url":"http://example.com/sso/complete/federated/"}`) {
		t.Fatalf("auth list: %d %s", st, body)
	}
	if st, body := d.do("GET", "/api/v2/settings/federated/", nil); st != 200 || !strings.Contains(body, `"FEDERATED_AUTH_CLIENT_SECRET":"$encrypted$"`) ||
		!strings.Contains(body, `"FEDERATED_AUTH_CALLBACK_URL":`) {
		t.Errorf("settings: %d %s", st, body)
	}

	login := func(claims map[string]any) (*http.Response, *auth.Session) {
		t.Helper()
		csrf := auth.NewCSRFToken()
		form := url.Values{auth.CSRFFormField: {csrf}}
		r := httptest.NewRequest("POST", "/sso/login/federated/", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.AddCookie(&http.Cookie{Name: auth.CSRFCookieName, Value: csrf})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusFound {
			t.Fatalf("login: %d %s", w.Code, w.Body.String())
		}
		loc, err := url.Parse(w.Header().Get("Location"))
		if err != nil || !strings.HasPrefix(loc.String(), f.srv.URL+"/oauth/authorize?") {
			t.Fatalf("authorize URL %s", loc)
		}
		q := loc.Query()
		if q.Get("scope") != "openid profile email groups ascender" || q.Get("client_id") != f.id || q.Get("response_type") != "code" || q.Get("nonce") == "" ||
			q.Get("redirect_uri") != "http://example.com/sso/complete/federated/" {
			t.Errorf("authorize query %v", q)
		}
		var sessCookie *http.Cookie
		for _, c := range w.Result().Cookies() {
			if c.Name == d.Cfg.SessionCookieName {
				sessCookie = c
			}
		}
		if sessCookie == nil {
			t.Fatal("no session cookie")
		}
		t.Cleanup(func() { _ = auth.DeleteSession(ctx, d.Q(), sessCookie.Value) })
		f.mu.Lock()
		f.sso, f.nonce, f.redirectURI = claims, q.Get("nonce"), q.Get("redirect_uri")
		f.mu.Unlock()
		r = httptest.NewRequest("GET", "/sso/complete/federated/?code=zz-code&state="+url.QueryEscape(q.Get("state")), nil)
		r.AddCookie(sessCookie)
		w = httptest.NewRecorder()
		h.ServeHTTP(w, r)
		res := w.Result()
		for _, c := range res.Cookies() {
			if c.Name == d.Cfg.SessionCookieName && c.Value != "" && c.Value != sessCookie.Value {
				t.Cleanup(func() { _ = auth.DeleteSession(ctx, d.Q(), c.Value) })
				s, err := auth.GetSession(ctx, d.Q(), c.Value)
				if err != nil {
					t.Fatal(err)
				}
				return res, s
			}
		}
		s, _ := auth.GetSession(ctx, d.Q(), sessCookie.Value)
		return res, s
	}

	grants := map[string]any{"is_superuser": false, "is_system_auditor": false,
		"organizations": []any{map[string]any{"name": "SSOOrg", "roles": []any{"member"}}},
		"teams":         []any{map[string]any{"name": "SSOTeam", "organization": "SSOOrg"}}}
	res, sess := login(fedClaims("sub-sso", "sso.user", grants))
	if res.StatusCode != http.StatusFound || sess == nil || sess.UserID == 0 || sess.Data["_auth_user_backend"] != "ascender.sso.federated.FederatedOIDC" {
		t.Fatalf("complete: %d %v %+v", res.StatusCode, res.Header, sess)
	}
	u, err := auth.UserByID(ctx, d.Q(), sess.UserID)
	if err != nil || u.Username != "sso.user" || u.Email != "sso.user@example.com" {
		t.Fatalf("user %+v %v", u, err)
	}
	t.Cleanup(func() { _, _ = d.Q().Exec(ctx, `DELETE FROM main_rbac_roles_members WHERE user_id = $1`, u.ID) })
	if got := sortedKeysOf(fedRoles(t, d, u.ID)); got != "SSOOrg/member_role team:SSOOrg/SSOTeam" {
		t.Errorf("roles %s", got)
	}
	if row, _ := d.socialByUID(ctx, d.Q(), sso.Federated, "sub-sso"); row == nil || row.UserID != u.ID || row.ExtraData["id_token"] == nil {
		t.Errorf("social row %+v", row)
	}

	// A second login is the same account, its grants updated.
	grants["is_superuser"] = true
	res, sess = login(fedClaims("sub-sso", "sso.user", grants))
	if sess == nil || sess.UserID != u.ID {
		t.Fatalf("second login: %d %+v", res.StatusCode, sess)
	}
	if u, _ = auth.UserByID(ctx, d.Q(), u.ID); !u.IsSuperuser {
		t.Error("superuser not granted")
	}

	// An ID token from another issuer is refused, and nobody is signed in.
	bad := fedClaims("sub-evil", "evil", nil)
	bad["iss"] = "https://evil.example.com"
	res, sess = login(bad)
	if sess != nil && sess.UserID != 0 {
		t.Errorf("a token from another issuer signed in user %d", sess.UserID)
	}
	if loc := res.Header.Get("Location"); loc != "/sso/error/" {
		t.Errorf("refused login went to %s", loc)
	}

	// Turned off: no button, no login.
	fedLoad(t, d, f.settings(map[string]any{"FEDERATED_AUTH_SSO": false}))
	if st, body := d.do("GET", "/api/v2/auth/", nil); st != 200 || strings.Contains(body, "federated") {
		t.Errorf("auth list with SSO off: %s", body)
	}
}

// FEDERATED_AUTH_URL takes any http(s) base URL, single label host names
// included, and nothing else.
func TestFederatedAuthURLValidator(t *testing.T) {
	for v, ok := range map[string]bool{
		"": true, "https://federated.example.com": true, "http://federated:8080/": true, "http://127.0.0.1:9": true, "https://sso.example.com/federated": true,
		"federated.example.com": false, "ftp://federated.example.com": false, "https://": false, "https://u:p@federated.example.com": false,
		"https://federated.example.com/?x=1": false, "https://federated.example.com/#x": false, "https://federated example.com": false,
	} {
		if got := settingValidator("validate_federated_url", v) == ""; got != ok {
			t.Errorf("%q: valid %v, want %v", v, got, ok)
		}
	}
}
