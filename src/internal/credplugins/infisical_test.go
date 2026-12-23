package credplugins

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

const infisicalProject = "38f7ba99-b314-4870-8e2f-9afc2202501d"

// infisicalServer answers as Infisical does (the answers are the ones a
// self-hosted Infisical gave in December 2026), for one machine identity
// that reads one project.
type infisicalServer struct {
	*httptest.Server
	mu sync.Mutex
	// noV4 makes it a server from before the v4 secrets API.
	noV4 bool
	// calls are the requests it answered, as "METHOD path".
	calls []string
	// logins are the login bodies it was sent, and revoked the access
	// tokens it was asked to revoke.
	logins  []map[string]any
	revoked []string
	// bearer are the logins and revocations that came with an access
	// token, which neither needs.
	bearer []string
	// query is the query of the last secret read.
	query string
	// cancel is called by the read of the secret CANCELLED, which then
	// waits for the lookup to give up.
	cancel func()
}

// firstLogin is the body of the first login since the last reset.
func (s *infisicalServer) firstLogin() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.logins) == 0 {
		return nil
	}
	return s.logins[0]
}

func (s *infisicalServer) count(call string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.calls {
		if c == call {
			n++
		}
	}
	return n
}

func (s *infisicalServer) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls, s.logins, s.revoked, s.bearer, s.query = nil, nil, nil, nil, ""
}

func infisicalFail(w http.ResponseWriter, status int, name string, message any) {
	writeJSON(w, status, map[string]any{"reqId": "req-AbCdEfGhIjKlMn", "statusCode": status, "message": message, "error": name})
}

func newInfisicalServer(t *testing.T) *infisicalServer {
	t.Helper()
	s := &infisicalServer{}
	secrets := map[string]string{
		"dev|/|DB_PASSWORD":         "dev-pw",
		"dev|/app/nested|API_TOKEN": "nested-token",
		"dev|/|MULTILINE":           "-----BEGIN KEY-----\nabc\n-----END KEY-----\n",
		"dev|/|UNICODE":             "pässwörd ✓ \"quoted\" \\ back",
		"dev|/|EMPTY":               "",
		"dev|/|odd name%?":          "odd",
		"dev|/|HIDDEN":              "<hidden-by-infisical>",
	}
	noRoute := func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 404, map[string]any{"reqId": "req-AbCdEfGhIjKlMn", "statusCode": 404, "message": "Route " + r.Method + ":" + r.URL.RequestURI() + " not found",
			"error": "Not Found", "documentationUrl": "https://infisical.com/docs/api-reference"})
	}
	read := func(w http.ResponseWriter, r *http.Request, name, project string) {
		q := r.URL.Query()
		s.mu.Lock()
		s.query = r.URL.RawQuery
		s.mu.Unlock()
		switch r.Header.Get("Authorization") {
		case "Bearer token-1", "Bearer token-kept":
		case "Bearer token-outsider":
			infisicalFail(w, 403, "ProjectMembershipNotFound", "You are not a member of this project with ID "+project+". Please assign this identity to the project with the appropriate permissions, then try again.")
			return
		case "":
			infisicalFail(w, 401, "UnauthorizedError", "Token missing")
			return
		default:
			infisicalFail(w, 403, "TokenError", "The provided access token is malformed. Please use a valid token or generate a new one and try again.")
			return
		}
		env, path := q.Get("environment"), q.Get("secretPath")
		if path == "" {
			path = "/"
		}
		switch {
		case env == "":
			infisicalFail(w, 400, "BadRequest", "Missing environment")
		case q.Get("version") == "x":
			infisicalFail(w, 422, "ValidationFailure", []any{map[string]any{"code": "invalid_type", "expected": "number", "received": "nan", "path": []any{"version"}, "message": "Expected number, received nan"}})
		case name == "THROTTLED":
			infisicalFail(w, 429, "RateLimitExceeded", "Rate limit exceeded. Please try again in 1 minute")
		case name == "CANCELLED":
			s.cancel()
			select {
			case <-r.Context().Done():
			case <-time.After(10 * time.Second):
			}
		case name == "NOT_A_STRING":
			writeJSON(w, 200, map[string]any{"secret": map[string]any{"secretKey": name, "secretValue": 5}})
		case name == "NO_VALUE":
			writeJSON(w, 200, map[string]any{"secret": map[string]any{"secretKey": name}})
		default:
			v, ok := secrets[env+"|"+path+"|"+name]
			if !ok || (q.Get("version") != "" && q.Get("version") != "1") {
				infisicalFail(w, 404, "NotFound", "Secret with name '"+name+"' not found")
				return
			}
			writeJSON(w, 200, map[string]any{"secret": map[string]any{"id": "3a1015c8-8127-462b-a143-4c7e4ebb0a84", "workspace": project, "environment": env,
				"version": 1, "type": "shared", "secretKey": name, "secretValue": v, "secretValueHidden": name == "HIDDEN", "secretPath": path}})
		}
	}
	login := func(w http.ResponseWriter, r *http.Request) (map[string]any, bool) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		s.mu.Lock()
		s.logins = append(s.logins, b)
		s.mu.Unlock()
		if slug, ok := b["organizationSlug"]; ok && slug != "team-a" {
			infisicalFail(w, 404, "NotFound", "Sub organization with name "+PyStr(slug)+" not found")
			return nil, false
		}
		return b, true
	}
	token := func(w http.ResponseWriter, t string) {
		writeJSON(w, 200, map[string]any{"accessToken": t, "expiresIn": 2592000, "accessTokenMaxTTL": 2592000, "tokenType": "Bearer"})
	}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.calls = append(s.calls, r.Method+" "+r.URL.Path)
		if strings.Contains(r.URL.Path, "/auth/") && r.Header.Get("Authorization") != "" {
			s.bearer = append(s.bearer, r.URL.Path)
		}
		s.mu.Unlock()
		switch {
		case r.URL.Path == "/moved/api/v1/auth/universal-auth/login":
			http.Redirect(w, r, "/api/v1/auth/universal-auth/login", http.StatusMovedPermanently)
		case !strings.HasPrefix(r.URL.Path, "/api/"):
			// Anything outside the API is the web app, for a GET.
			if r.Method != "GET" {
				noRoute(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<!doctype html>\n<html lang=\"en\"></html>"))
		case r.Method == "POST" && r.URL.Path == "/api/v1/auth/universal-auth/login":
			b, ok := login(w, r)
			if !ok {
				return
			}
			switch {
			case b["clientId"] == "throttled":
				infisicalFail(w, 429, "RateLimitExceeded", "Rate limit exceeded. Please try again in 1 minute")
			case b["clientId"] == "outsider" && b["clientSecret"] == "client-secret":
				token(w, "token-outsider")
			case b["clientId"] == "kept" && b["clientSecret"] == "client-secret":
				token(w, "token-kept")
			case b["clientId"] == "web-page" && b["clientSecret"] == "client-secret":
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write([]byte("<!doctype html>"))
			case b["clientId"] == "no-token" && b["clientSecret"] == "client-secret":
				writeJSON(w, 200, map[string]any{"ok": true})
			case b["clientId"] == "client-id" && b["clientSecret"] == "client-secret":
				token(w, "token-1")
			default:
				infisicalFail(w, 401, "UnauthorizedError", "Invalid credentials")
			}
		case r.Method == "POST" && r.URL.Path == "/api/v1/auth/jwt-auth/login":
			b, ok := login(w, r)
			if !ok {
				return
			}
			switch {
			case b["jwt"] == "wrong-audience":
				infisicalFail(w, 401, "UnauthorizedError", "Access denied: token audience not allowed")
			case b["jwt"] == "job-jwt":
				token(w, "token-1")
			default:
				infisicalFail(w, 401, "UnauthorizedError", "Invalid JWT")
			}
		case r.Method == "POST" && r.URL.Path == "/api/v1/auth/token/revoke":
			var b map[string]string
			_ = json.NewDecoder(r.Body).Decode(&b)
			s.mu.Lock()
			s.revoked = append(s.revoked, b["accessToken"])
			s.mu.Unlock()
			if b["accessToken"] == "token-outsider" || b["accessToken"] == "token-kept" {
				infisicalFail(w, 500, "InternalServerError", "Something went wrong")
				return
			}
			writeJSON(w, 200, map[string]any{"message": "Successfully revoked access token"})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/api/v4/secrets/") && !s.noV4:
			read(w, r, strings.TrimPrefix(r.URL.Path, "/api/v4/secrets/"), r.URL.Query().Get("projectId"))
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/api/v3/secrets/raw/"):
			q := r.URL.Query()
			if q.Get("expandSecretReferences") != "true" || q.Get("include_imports") != "true" {
				// v3 resolves neither unless asked to.
				infisicalFail(w, 404, "NotFound", "unresolved")
				return
			}
			read(w, r, strings.TrimPrefix(r.URL.Path, "/api/v3/secrets/raw/"), q.Get("workspaceId"))
		default:
			noRoute(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

// wantReason checks a failure the credential test shows in full: its
// class, and that the test message holds every part.
func wantReason(t *testing.T, name string, err error, class string, parts ...string) {
	t.Helper()
	wantClass(t, name, err, class)
	if err == nil {
		return
	}
	msg := TestMessage(err, false)
	for _, p := range parts {
		if !strings.Contains(msg, p) {
			t.Errorf("%s: test message %q does not hold %q", name, msg, p)
		}
	}
	// Only Infisical's message is shown, not the rest of its answer.
	if strings.Contains(msg, "req-AbCdEfGhIjKlMn") {
		t.Errorf("%s: test message %q holds more of the answer than its message", name, msg)
	}
	if tb := Traceback(err); !strings.Contains(tb, msg) {
		t.Errorf("%s: traceback %q does not hold the test message %q", name, tb, msg)
	}
}

func TestInfisical(t *testing.T) {
	srv := newInfisicalServer(t)
	env := Env{}
	kw := Kwargs{"url": srv.URL, "client_id": "client-id", "client_secret": "client-secret",
		"project_id": infisicalProject, "environment": "dev", "secret_name": "DB_PASSWORD"}
	look := func(k Kwargs) (any, error) { return lookup(t, "infisical", env, k) }

	v, err := look(kw)
	wantValue(t, "value", v, err, "dev-pw")
	// One login, one read, and the access token handed back.
	if n := srv.count("POST /api/v1/auth/universal-auth/login"); n != 1 {
		t.Errorf("logins: %d, want 1", n)
	}
	if n := srv.count("GET /api/v4/secrets/DB_PASSWORD"); n != 1 || srv.count("GET /api/v3/secrets/raw/DB_PASSWORD") != 0 {
		t.Errorf("reads: %v", srv.calls)
	}
	if len(srv.revoked) != 1 || srv.revoked[0] != "token-1" {
		t.Errorf("revoked: %v", srv.revoked)
	}
	if len(srv.bearer) != 0 {
		t.Errorf("access token sent with %v", srv.bearer)
	}
	// Only what the credential holds is sent: no organization, and no
	// path or version, which Infisical defaults.
	if _, ok := srv.firstLogin()["organizationSlug"]; ok || len(srv.firstLogin()) != 2 {
		t.Errorf("login body: %v", srv.firstLogin())
	}
	if srv.query != "environment=dev&projectId="+infisicalProject {
		t.Errorf("read query: %s", srv.query)
	}

	v, err = look(kw.with("secret_path", "/app/nested").with("secret_name", "API_TOKEN"))
	wantValue(t, "nested path", v, err, "nested-token")
	v, err = look(kw.with("secret_path", "/"))
	wantValue(t, "root path", v, err, "dev-pw")
	v, err = look(kw.with("secret_version", 1.0))
	wantValue(t, "version as a number", v, err, "dev-pw")
	if !strings.Contains(srv.query, "version=1") {
		t.Errorf("version query: %s", srv.query)
	}
	// A null (sent through the API) is no value, not "None".
	srv.reset()
	v, err = look(kw.with("secret_path", nil).with("secret_version", nil).with("organization_slug", nil).with("cacert", nil))
	wantValue(t, "null optional keywords", v, err, "dev-pw")
	if strings.Contains(srv.query, "None") || len(srv.firstLogin()) != 2 {
		t.Errorf("null keywords were sent: %s %v", srv.query, srv.firstLogin())
	}
	// The value comes back byte for byte.
	v, err = look(kw.with("secret_name", "MULTILINE"))
	wantValue(t, "multi-line", v, err, "-----BEGIN KEY-----\nabc\n-----END KEY-----\n")
	v, err = look(kw.with("secret_name", "UNICODE"))
	wantValue(t, "unicode", v, err, "pässwörd ✓ \"quoted\" \\ back")
	v, err = look(kw.with("secret_name", "EMPTY"))
	wantValue(t, "empty value", v, err, "")
	v, err = look(kw.with("secret_name", "odd name%?"))
	wantValue(t, "name that needs escaping", v, err, "odd")

	// The URL as people paste it: with a slash, or as the API's own.
	for _, u := range []string{srv.URL + "/", srv.URL + "/api", srv.URL + "/api/"} {
		v, err = look(kw.with("url", u))
		wantValue(t, "url "+u, v, err, "dev-pw")
	}
	// The client ID and secret lose the spaces a paste brought along.
	v, err = look(kw.with("client_id", " client-id\n").with("client_secret", "\tclient-secret "))
	wantValue(t, "pasted credentials", v, err, "dev-pw")

	// A sub-organization (Infisical Enterprise) is named in the login.
	srv.reset()
	v, err = look(kw.with("organization_slug", "team-a"))
	wantValue(t, "organization slug", v, err, "dev-pw")
	if srv.firstLogin()["organizationSlug"] != "team-a" {
		t.Errorf("login body: %v", srv.firstLogin())
	}
	_, err = look(kw.with("organization_slug", "nope"))
	wantReason(t, "unknown organization", err, "HTTPError", "log in", "HTTP 404", "Sub organization with name nope not found")

	// A login that fails is not tried again (three failures lock the
	// identity), and Infisical's reason is what the test shows.
	srv.reset()
	_, err = look(kw.with("client_secret", "wrong"))
	wantReason(t, "wrong client secret", err, "HTTPError", "log in", "HTTP 401", "Invalid credentials")
	if n := srv.count("POST /api/v1/auth/universal-auth/login"); n != 1 || len(srv.calls) != 1 {
		t.Errorf("after a failed login: %v", srv.calls)
	}

	// What Infisical says about a read it turns down.
	srv.reset()
	_, err = look(kw.with("secret_name", "NOPE"))
	wantReason(t, "missing secret", err, "HTTPError", "read the secret", "HTTP 404", "Secret with name 'NOPE' not found")
	// A missing secret is not a missing route: v3 is not asked, and the
	// token is revoked after a read that failed too.
	if srv.count("GET /api/v3/secrets/raw/NOPE") != 0 || len(srv.revoked) != 1 {
		t.Errorf("after a missing secret: %v, revoked %v", srv.calls, srv.revoked)
	}
	_, err = look(kw.with("secret_version", "x"))
	wantReason(t, "validation failure", err, "HTTPError", "HTTP 422", "version: Expected number, received nan")
	srv.reset()
	_, err = look(kw.with("client_id", "outsider"))
	wantReason(t, "not a member", err, "HTTPError", "HTTP 403", "You are not a member of this project")
	if len(srv.revoked) != 1 {
		t.Errorf("revoke after a refused read: %v", srv.revoked)
	}
	// A request refused for the rate is not sent again, the login least
	// of all.
	srv.reset()
	_, err = look(kw.with("client_id", "throttled"))
	wantReason(t, "login over the rate", err, "HTTPError", "log in", "HTTP 429", "Rate limit exceeded")
	if len(srv.calls) != 1 {
		t.Errorf("after a login over the rate: %v", srv.calls)
	}
	srv.reset()
	_, err = look(kw.with("secret_name", "THROTTLED"))
	wantReason(t, "read over the rate", err, "HTTPError", "read the secret", "HTTP 429", "Rate limit exceeded")
	if len(srv.calls) != 3 || srv.count("GET /api/v4/secrets/THROTTLED") != 1 || len(srv.revoked) != 1 {
		t.Errorf("after a read over the rate: %v, revoked %v", srv.calls, srv.revoked)
	}
	// A lookup given up on (a cancelled job) still hands its token back.
	srv.reset()
	ctx, cancel := context.WithCancel(context.Background())
	srv.cancel = cancel
	if _, err = Lookup(ctx, "infisical", env, kw.with("secret_name", "CANCELLED")); err == nil {
		t.Error("cancelled lookup: no error")
	}
	cancel()
	if len(srv.revoked) != 1 || srv.revoked[0] != "token-1" {
		t.Errorf("revoked after a cancelled lookup: %v", srv.revoked)
	}
	// A revocation that fails does not fail the lookup.
	srv.reset()
	v, err = look(kw.with("client_id", "kept"))
	wantValue(t, "failed revocation", v, err, "dev-pw")
	if len(srv.revoked) != 1 || srv.revoked[0] != "token-kept" {
		t.Errorf("revoked: %v", srv.revoked)
	}
	// Infisical's reason is cut at 500 bytes, and not inside a character.
	if he := infisicalRaiseForStatus(&response{status: 400, reason: "Bad Request", url: srv.URL,
		body: []byte(`{"message": "` + strings.Repeat("€", 400) + `"}`)}, "read the secret").(*HTTPError); strings.Count(he.Msg, "€") != 166 || !utf8.ValidString(he.Msg) || !strings.HasSuffix(he.Msg, "€...") {
		t.Errorf("long reason: %q", he.Msg)
	}
	// An answer without a reason keeps the bare status.
	if he := infisicalRaiseForStatus(&response{status: 502, reason: "Bad Gateway", url: srv.URL, body: []byte("<html>")}, "log in").(*HTTPError); he.reasoned || he.StatusCode != 502 {
		t.Errorf("no reason: %#v", he)
	}

	// Never a value that is not the secret's.
	_, err = look(kw.with("secret_name", "HIDDEN"))
	wantReason(t, "hidden value", err, "ValueError", "HIDDEN", "may not read")
	_, err = look(kw.with("secret_name", "NOT_A_STRING"))
	wantReason(t, "value that is not a string", err, "ValueError", "Infisical")
	_, err = look(kw.with("secret_name", "NO_VALUE"))
	wantReason(t, "no value", err, "ValueError", "Infisical")

	// A URL that is not Infisical's API.
	_, err = look(kw.with("client_id", "web-page"))
	wantReason(t, "web page for a login", err, "ValueError", "Infisical", srv.URL)
	_, err = look(kw.with("client_id", "no-token"))
	wantReason(t, "login without a token", err, "ValueError", "Infisical", srv.URL)
	_, err = look(kw.with("url", srv.URL+"/somewhere"))
	wantReason(t, "url with a path", err, "HTTPError", "HTTP 404", "Route POST:/somewhere/api/v1/auth/universal-auth/login not found")
	// No redirect is followed: the client secret goes with the login.
	srv.reset()
	_, err = look(kw.with("url", srv.URL+"/moved"))
	wantReason(t, "redirect", err, "HTTPError", "HTTP 301", "redirect")
	if len(srv.calls) != 1 {
		t.Errorf("redirect followed: %v", srv.calls)
	}

	// What is missing is found before anything is sent.
	srv.reset()
	// The URL is among it: nothing is sent to an Infisical the credential
	// does not name. A field linked to another credential arrives as an
	// object in a test of the credential form.
	for _, k := range []string{"url", "client_id", "client_secret", "project_id", "environment", "secret_name"} {
		without := kw.with("x", nil)
		delete(without, k)
		_, err = look(without)
		wantClass(t, "no "+k, err, "KeyError")
		for name, v := range map[string]any{"blank": " ", "null": nil, "linked": map[string]any{"credential": map[string]any{"id": 5}}} {
			_, err = look(kw.with(k, v))
			wantReason(t, name+" "+k, err, "ValueError", "The "+infisicalLabels[k]+" must be given")
		}
	}
	// So is a sub-organization that is not text, and a secret name that
	// is a step in a path and not a name.
	for name, v := range map[string]any{"linked": map[string]any{"credential": map[string]any{"id": 5}}, "false": false} {
		_, err = look(kw.with("organization_slug", v))
		wantReason(t, name+" organization_slug", err, "ValueError", "sub-organization slug must be text")
	}
	for _, name := range []string{".", ".."} {
		_, err = look(kw.with("secret_name", name))
		wantReason(t, "secret name "+name, err, "ValueError", "is not the name of a secret")
	}
	// The URL is Infisical's address and no more.
	for _, u := range []string{srv.URL + "?next=", srv.URL + "/#", "https://user:password@infisical.example.com"} {
		_, err = look(kw.with("url", u))
		wantReason(t, "url "+u, err, "ValueError", "address alone")
	}
	// A URL that is none fails as any plugin's does.
	for _, u := range []string{"infisical.example.com", "/", "/api"} {
		_, err = look(kw.with("url", u))
		wantClass(t, "url "+u, err, "MissingSchema")
	}
	if len(srv.calls) != 0 {
		t.Errorf("requests before validation: %v", srv.calls)
	}
	// Only a path of /api is taken for the API's: a host may be called api.
	testDial = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	defer func() { testDial = nil }()
	for _, u := range []string{"http://api", "http://api/api/"} {
		v, err = look(kw.with("url", u))
		wantValue(t, "url "+u, v, err, "dev-pw")
	}
	_, err = look(kw.with("cacert", "not a certificate"))
	wantClass(t, "bad CA certificate", err, "SSLError")
}

// A server from before the v4 secrets API (September 2025) is read with v3,
// asked to resolve what v4 resolves by default.
func TestInfisicalV3Fallback(t *testing.T) {
	srv := newInfisicalServer(t)
	srv.noV4 = true
	kw := Kwargs{"url": srv.URL, "client_id": "client-id", "client_secret": "client-secret",
		"project_id": infisicalProject, "environment": "dev", "secret_name": "API_TOKEN", "secret_path": "/app/nested", "secret_version": "1"}
	v, err := lookup(t, "infisical", Env{}, kw)
	wantValue(t, "v3", v, err, "nested-token")
	if srv.count("GET /api/v4/secrets/API_TOKEN") != 1 || srv.count("GET /api/v3/secrets/raw/API_TOKEN") != 1 {
		t.Errorf("reads: %v", srv.calls)
	}
	for _, p := range []string{"workspaceId=" + infisicalProject, "environment=dev", "secretPath=%2Fapp%2Fnested", "version=1", "expandSecretReferences=true", "include_imports=true"} {
		if !strings.Contains(srv.query, p) {
			t.Errorf("v3 query %s lacks %s", srv.query, p)
		}
	}
	if strings.Contains(srv.query, "projectId") {
		t.Errorf("v3 query names projectId: %s", srv.query)
	}
	_, err = lookup(t, "infisical", Env{}, kw.with("secret_name", "NOPE"))
	wantReason(t, "v3 missing secret", err, "HTTPError", "Secret with name 'NOPE' not found")
	if len(srv.revoked) != 2 {
		t.Errorf("revoked: %v", srv.revoked)
	}
}

func TestInfisicalOIDC(t *testing.T) {
	srv := newInfisicalServer(t)
	kw := Kwargs{"url": srv.URL, "identity_id": "identity-1", TokenField: "job-jwt",
		"project_id": infisicalProject, "environment": "dev", "secret_name": "DB_PASSWORD"}
	look := func(k Kwargs) (any, error) { return lookup(t, "infisical_oidc", Env{}, k) }

	v, err := look(kw)
	wantValue(t, "value", v, err, "dev-pw")
	if srv.count("POST /api/v1/auth/jwt-auth/login") != 1 || srv.count("POST /api/v1/auth/universal-auth/login") != 0 {
		t.Errorf("logins: %v", srv.calls)
	}
	if b := srv.firstLogin(); b["identityId"] != "identity-1" || b["jwt"] != "job-jwt" || len(b) != 2 {
		t.Errorf("login body: %v", b)
	}
	if len(srv.revoked) != 1 || srv.revoked[0] != "token-1" {
		t.Errorf("revoked: %v", srv.revoked)
	}
	srv.reset()
	v, err = look(kw.with("organization_slug", "team-a").with("identity_id", " identity-1 "))
	wantValue(t, "organization slug", v, err, "dev-pw")
	if srv.firstLogin()["organizationSlug"] != "team-a" {
		t.Errorf("login body: %v", srv.firstLogin())
	}

	// Infisical says why it turned the job down.
	_, err = look(kw.with(TokenField, "wrong-audience"))
	wantReason(t, "wrong audience", err, "HTTPError", "log in", "HTTP 401", "token audience not allowed")

	srv.reset()
	without := kw.with("x", nil)
	delete(without, TokenField)
	_, err = look(without)
	wantClass(t, "no token", err, "ValueError")
	delete(without, "identity_id")
	_, err = look(without.with(TokenField, "job-jwt"))
	wantClass(t, "no identity", err, "KeyError")
	_, err = look(kw.with("identity_id", " "))
	wantReason(t, "blank identity", err, "ValueError", "must be given")
	// The URL is the audience the token was signed for: never a default.
	delete(without, "url")
	_, err = look(without.with("identity_id", "identity-1").with(TokenField, "job-jwt"))
	wantClass(t, "no url", err, "KeyError")
	_, err = look(kw.with("secret_name", ""))
	wantReason(t, "blank secret name", err, "ValueError", "must be given")
	if len(srv.calls) != 0 {
		t.Errorf("requests before validation: %v", srv.calls)
	}
}
