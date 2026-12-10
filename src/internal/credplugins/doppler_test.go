package credplugins

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// dopplerServer answers as Doppler's API does, for a service token that
// reads the prd config of the backend project, and a personal token that
// reads every config.
func dopplerServer(t *testing.T) *httptest.Server {
	t.Helper()
	configs := map[string]map[string]string{
		"backend/prd": {"DB_PASSWORD": "prd-pw", "MULTI": "line 1\nline 2", "EMPTY": "", "RESTRICTED": "hidden"},
		"backend/dev": {"DB_PASSWORD": "dev-pw"},
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fail := func(status int, msg string) {
			writeJSON(w, status, map[string]any{"messages": []string{msg}, "success": false})
		}
		var allowed func(cfg string) bool
		switch r.Header.Get("Authorization") {
		case "Bearer dp.st.prd.service":
			allowed = func(cfg string) bool { return cfg == "backend/prd" }
		case "Bearer dp.pt.personal", "Bearer dp.sa.account":
			allowed = func(string) bool { return true }
		default:
			fail(401, "Invalid Auth token")
			return
		}
		q := r.URL.Query()
		switch r.URL.Path {
		case "/redirect/v3/configs/config/secret":
			http.Redirect(w, r, "/v3/configs/config/secret?"+r.URL.RawQuery, http.StatusFound)
		case "/v3/configs/config/secret":
			cfg := q.Get("project") + "/" + q.Get("config")
			service := strings.HasPrefix(r.Header.Get("Authorization"), "Bearer dp.st.")
			if cfg == "/" && service {
				// A service token reads its own config.
				cfg = "backend/prd"
			}
			secrets, ok := configs[cfg]
			if !ok {
				fail(404, "Could not find requested config")
				return
			}
			if !allowed(cfg) {
				// Doppler answers 400, not 403.
				fail(400, "This token does not have access to requested config")
				return
			}
			v, ok := secrets[q.Get("name")]
			if !ok {
				// Doppler answers a secret the config does not have
				// with every field null.
				writeJSON(w, 200, map[string]any{"name": q.Get("name"), "value": map[string]any{"raw": nil, "computed": nil, "note": nil,
					"rawVisibility": nil, "computedVisibility": nil, "rawValueType": nil, "computedValueType": nil}, "success": true})
				return
			}
			value := map[string]any{"raw": v, "computed": v, "note": "", "rawVisibility": "unmasked", "computedVisibility": "unmasked"}
			if q.Get("name") == "RESTRICTED" {
				value = map[string]any{"raw": nil, "computed": nil, "note": "", "rawVisibility": "restricted", "computedVisibility": "restricted"}
			}
			writeJSON(w, 200, map[string]any{"name": q.Get("name"), "value": value})
		default:
			fail(404, "Not found")
		}
	}))
}

func TestDoppler(t *testing.T) {
	srv := dopplerServer(t)
	defer srv.Close()
	env := Env{}
	look := func(k Kwargs) (any, error) { return lookup(t, "doppler", env, k) }
	personal := Kwargs{"url": srv.URL + "/", "token": "dp.pt.personal", "project": "backend", "config": "prd", "secret": "DB_PASSWORD"}
	service := Kwargs{"url": srv.URL, "token": " dp.st.prd.service\n", "secret": "DB_PASSWORD"}

	v, err := look(personal)
	wantValue(t, "personal token", v, err, "prd-pw")
	v, err = look(personal.with("config", "dev"))
	wantValue(t, "another config", v, err, "dev-pw")
	v, err = look(personal.with("token", "dp.sa.account").with("secret", "MULTI"))
	wantValue(t, "service account token, multi-line value", v, err, "line 1\nline 2")
	v, err = look(personal.with("secret", "EMPTY"))
	wantValue(t, "empty value", v, err, "")
	v, err = look(service)
	wantValue(t, "service token, its own config", v, err, "prd-pw")
	v, err = look(service.with("project", "backend").with("config", "prd"))
	wantValue(t, "service token naming its config", v, err, "prd-pw")
	v, err = look(service.with("secret", "EMPTY"))
	wantValue(t, "service token, empty value", v, err, "")

	_, err = look(service.with("secret", "NOPE"))
	wantClass(t, "service token, missing secret", err, "KeyError")
	_, err = look(personal.with("secret", "NOPE"))
	wantClass(t, "missing secret", err, "KeyError")
	_, err = look(personal.with("secret", "RESTRICTED"))
	wantClass(t, "restricted secret", err, "ValueError")
	_, err = look(personal.with("secret", " "))
	wantClass(t, "blank secret", err, "ValueError")
	_, err = look(personal.with("config", ""))
	wantClass(t, "project without config", err, "ValueError")
	_, err = look(personal.with("project", "").with("config", ""))
	wantClass(t, "personal token without a config", err, "ValueError")
	_, err = look(Kwargs{"url": srv.URL, "token": "dp.st.x"})
	wantClass(t, "no secret", err, "KeyError")
	_, err = look(personal.with("secret", nil))
	wantClass(t, "null secret", err, "ValueError")
	// A null project and config are none: a service token reads its own.
	v, err = look(service.with("project", nil).with("config", nil))
	wantValue(t, "null project and config", v, err, "prd-pw")
	// A null URL is Doppler's (which the test cannot reach, so only the
	// request is checked).
	if c, err := newDopplerClient(Env{}, Kwargs{"url": nil}, "x"); err != nil || c.base != dopplerAPI {
		t.Errorf("null url: %v, %v", c, err)
	}
	_, err = look(Kwargs{"url": srv.URL, "secret": "X"})
	wantClass(t, "no token", err, "KeyError")

	for name, tc := range map[string]struct {
		kw     Kwargs
		status int
	}{
		"missing config":         {personal.with("config", "stg"), 404},
		"service token, other":   {service.with("project", "backend").with("config", "dev"), 400},
		"wrong token":            {personal.with("token", "dp.pt.wrong"), 401},
		"redirect is not taken":  {personal.with("url", srv.URL+"/redirect"), 302},
		"service token, unknown": {service.with("token", "dp.st.wrong"), 401},
	} {
		_, err := look(tc.kw)
		if he, ok := err.(*HTTPError); !ok || he.StatusCode != tc.status {
			t.Errorf("%s: got %v, want HTTP %d", name, err, tc.status)
		}
	}
}

// dopplerTokenServer answers POST and DELETE /v3/configs/config/tokens as
// Doppler does, for a service account token that may make service tokens
// in the backend project only, and records what it was sent.
type dopplerTokenServer struct {
	*httptest.Server
	created []map[string]any
	deleted []string
}

func newDopplerTokenServer(t *testing.T) *dopplerTokenServer {
	t.Helper()
	d := &dopplerTokenServer{}
	d.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fail := func(status int, msg string) {
			writeJSON(w, status, map[string]any{"messages": []string{msg}, "success": false})
		}
		if r.Header.Get("Authorization") != "Bearer dp.sa.manager" {
			fail(401, "Invalid Auth token")
			return
		}
		q := r.URL.Query()
		if q.Get("project") != "backend" {
			fail(400, "This token does not have access to requested project '"+q.Get("project")+"'")
			return
		}
		var body map[string]any
		dec := json.NewDecoder(r.Body)
		dec.UseNumber()
		_ = dec.Decode(&body)
		switch {
		case r.Method == "POST" && r.URL.Path == "/v3/configs/config/tokens":
			body["config"] = q.Get("config")
			d.created = append(d.created, body)
			slug := fmt.Sprintf("slug-%d", len(d.created))
			writeJSON(w, 200, map[string]any{"token": map[string]any{"name": body["name"], "slug": slug, "key": "dp.st." + q.Get("config") + ".new" + slug,
				"project": "backend", "config": q.Get("config"), "access": body["access"]}, "success": true})
		case r.Method == "DELETE" && r.URL.Path == "/v3/configs/config/tokens/token":
			d.deleted = append(d.deleted, fmt.Sprint(body["slug"]))
			writeJSON(w, 200, map[string]any{"success": true})
		default:
			fail(404, "Not found")
		}
	}))
	return d
}

func TestDopplerServiceToken(t *testing.T) {
	srv := newDopplerTokenServer(t)
	defer srv.Close()
	now := time.Unix(1_800_000_000, 0)
	dopplerNow = func() time.Time { return now }
	defer func() { dopplerNow = time.Now }()
	kw := Kwargs{"url": srv.URL, "token": "dp.sa.manager", "project": "backend", "config": "prd"}
	look := func(env Env, k Kwargs) (any, error) { return lookup(t, "doppler_service_token", env, k) }
	last := func() map[string]any { return srv.created[len(srv.created)-1] }
	expires := func() int64 {
		n, _ := last()["expire_at"].(json.Number).Int64()
		return n - now.Unix()
	}

	// In a job with a timeout, the token lasts the timeout and five
	// minutes.
	v, err := look(Env{JobID: 42, JobTimeout: 600}, kw)
	wantValue(t, "job with a timeout", v, err, "dp.st.prd.newslug-1")
	if got := last(); got["name"] != "ascender-job-42" || got["access"] != "read" || got["config"] != "prd" || expires() != 900 {
		t.Errorf("job with a timeout: sent %v (expires in %d)", got, expires())
	}
	_, _ = look(Env{JobID: 43}, kw)
	if expires() != 3900 {
		t.Errorf("job without a timeout: expires in %d, want an hour and five minutes", expires())
	}
	_, _ = look(Env{JobID: 44, JobTimeout: 600}, kw.with("ttl", "120"))
	if expires() != 420 {
		t.Errorf("ttl: expires in %d", expires())
	}
	_, _ = look(Env{JobID: 45, JobTimeout: 90 * 24 * 3600}, kw)
	if expires() != dopplerMaxTTL {
		t.Errorf("a timeout past the cap: expires in %d", expires())
	}
	_, _ = look(Env{JobID: 46}, kw.with("ttl", "2592000"))
	if expires() != dopplerMaxTTL {
		t.Errorf("ttl at the cap: expires in %d", expires())
	}
	// Outside a job and a test (credentials looked up for something
	// else), the token is made as for a job without a timeout, and kept.
	_, _ = look(Env{}, kw)
	if last()["name"] != "ascender" || expires() != 3900 {
		t.Errorf("no job: sent %v (expires in %d)", last(), expires())
	}
	if len(srv.deleted) != 0 {
		t.Errorf("a token in use was deleted: %v", srv.deleted)
	}
	// A credential test makes a token that lasts a minute, and deletes it.
	v, err = look(Env{Test: true, TestDiscard: true}, kw)
	wantValue(t, "test", v, err, "dp.st.prd.newslug-7")
	if last()["name"] != "ascender-credential-test" || expires() != 60 || len(srv.deleted) != 1 || srv.deleted[0] != "slug-7" {
		t.Errorf("test: sent %v (expires in %d), deleted %v", last(), expires(), srv.deleted)
	}
	// One made for a field of the tested credential lasts a minute too,
	// and is kept for the tested lookup to use.
	_, _ = look(Env{Test: true}, kw)
	if last()["name"] != "ascender-credential-test" || expires() != 60 || len(srv.deleted) != 1 {
		t.Errorf("test input: sent %v (expires in %d), deleted %v", last(), expires(), srv.deleted)
	}

	for name, k := range map[string]Kwargs{"ttl 0": kw.with("ttl", "0"), "ttl -5": kw.with("ttl", "-5"), "ttl past 30 days": kw.with("ttl", "2592001"),
		"blank config": kw.with("config", " "), "null project": kw.with("project", nil), "null token": kw.with("token", nil)} {
		_, err := look(Env{JobID: 1}, k)
		wantClass(t, name, err, "ValueError")
	}
	_, err = look(Env{JobID: 1}, kw.with("ttl", "soon"))
	wantClass(t, "ttl not a number", err, "ValueError")
	_, err = look(Env{JobID: 1}, Kwargs{"url": srv.URL, "token": "dp.sa.manager", "project": "backend"})
	wantClass(t, "no config", err, "KeyError")
	_, err = look(Env{JobID: 1}, kw.with("project", "other"))
	if he, ok := err.(*HTTPError); !ok || he.StatusCode != 400 {
		t.Errorf("other project: %v", err)
	}
	// The test shows Doppler's reason, not only the status.
	if got, want := TestMessage(err, false), "Doppler turned down the request to make a service token: HTTP 400, This token does not have access to requested project 'other'"; got != want {
		t.Errorf("test message: got %q, want %q", got, want)
	}
	_, err = look(Env{JobID: 1}, kw.with("token", "dp.sa.wrong"))
	if he, ok := err.(*HTTPError); !ok || he.StatusCode != 401 {
		t.Errorf("wrong token: %v", err)
	}
}

// Only Doppler's messages are shown, and an answer without them keeps the
// bare status.
func TestDopplerErrorReasons(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("name") {
		case "LONG":
			writeJSON(w, 403, map[string]any{"messages": []string{strings.Repeat("é", 400)}, "success": false, "other": "not shown"})
		case "HTML":
			w.WriteHeader(502)
			_, _ = w.Write([]byte("<html>bad gateway</html>"))
		default:
			writeJSON(w, 403, map[string]any{"messages": []string{"No access", "Ask an admin"}, "success": false, "other": "not shown"})
		}
	}))
	defer srv.Close()
	kw := Kwargs{"url": srv.URL, "token": "dp.st.x", "secret": "X"}
	_, err := lookup(t, "doppler", Env{}, kw)
	if got := TestMessage(err, false); got != "Doppler turned down the request to read the secret: HTTP 403, No access; Ask an admin" {
		t.Errorf("reasons: %q", got)
	}
	_, err = lookup(t, "doppler", Env{}, kw.with("secret", "LONG"))
	if got := TestMessage(err, false); !strings.HasSuffix(got, "...") || len(got) > 600 || !utf8.ValidString(got) {
		t.Errorf("long reasons: %q", got)
	}
	_, err = lookup(t, "doppler", Env{}, kw.with("secret", "HTML"))
	if got := TestMessage(err, false); got != "HTTP 502" {
		t.Errorf("no reasons: %q", got)
	}
}
