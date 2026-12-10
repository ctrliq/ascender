// A Doppler API emulator for developing and testing Ascender's doppler and
// doppler_service_token credential plugins. It is not Doppler: it answers
// the requests a client makes to read secrets and make service tokens, with
// tokens shaped like Doppler's, so the plugins can run against it.
//
//	GET /v3/configs/config/secret?project=&config=&name=    read a secret
//	GET /v3/configs/config/secrets/download?format=json     read a config's secrets
//	POST /v3/configs/config/tokens?project=&config=          make a service token
//	DELETE /v3/configs/config/tokens/token?project=&config=  delete one
//
// A service token may leave project and config out of either, to read its
// own config, as with Doppler.
//
// and, for setting it up, plain-text endpoints of its own, with no login:
//
//	GET    /emulator/                    the tokens and every secret
//	POST   /emulator/secrets             set a secret: {"project", "config", "name", "value"}
//	DELETE /emulator/secrets?project=&config=&name=   remove a secret
//
// It has two tokens: a service token (dp.st.) that reads one config, and a
// personal token (dp.pt.) that reads every config and may make service
// tokens, which last until they expire or are deleted. Its state is kept in
// $STATE_DIR/state.json, made with a project, two configs and a few example
// secrets on the first start. Every value in it is a development value.
package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

type secret struct {
	Value string `json:"value"`
	// Restricted is a secret whose value the API never reveals.
	Restricted bool `json:"restricted,omitempty"`
}

type state struct {
	// ServiceToken reads ServiceProject's ServiceConfig only.
	ServiceToken   string `json:"serviceToken"`
	ServiceProject string `json:"serviceProject"`
	ServiceConfig  string `json:"serviceConfig"`
	PersonalToken  string `json:"personalToken"`
	// Created are the service tokens made through the API, which Doppler
	// deletes when they expire.
	Created []*serviceToken `json:"created,omitempty"`
	// Secrets are by project, then config, then name.
	Secrets map[string]map[string]map[string]*secret `json:"secrets"`
}

// serviceToken is a service token made through the API.
type serviceToken struct {
	Key     string `json:"key"`
	Slug    string `json:"slug"`
	Name    string `json:"name"`
	Project string `json:"project"`
	Config  string `json:"config"`
	// ExpireAt is in Unix seconds; 0 never expires.
	ExpireAt int64 `json:"expireAt,omitempty"`
}

// tokenScope is the one config a service token reads; nil for the personal
// token, which reads every config.
type tokenScope struct{ project, config string }

type server struct {
	mu   sync.Mutex
	path string
	st   state
}

// nameRe is a secret name Doppler accepts: upper-case letters, digits and
// underscores.
var nameRe = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)

func randString(n int) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, n)
	for i := range b {
		k, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			panic(err)
		}
		b[i] = alphabet[k.Int64()]
	}
	return string(b)
}

func (s *server) set(project, config, name string, sec *secret) {
	if s.st.Secrets[project] == nil {
		s.st.Secrets[project] = map[string]map[string]*secret{}
	}
	if s.st.Secrets[project][config] == nil {
		s.st.Secrets[project][config] = map[string]*secret{}
	}
	s.st.Secrets[project][config][name] = sec
}

func (s *server) load() error {
	b, err := os.ReadFile(s.path)
	if err == nil {
		if err := json.Unmarshal(b, &s.st); err != nil {
			return err
		}
		// A state file edited by hand may have lost its secrets.
		if s.st.Secrets == nil {
			s.st.Secrets = map[string]map[string]map[string]*secret{}
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	s.st = state{ServiceToken: "dp.st.dev." + randString(43), ServiceProject: "example", ServiceConfig: "dev",
		PersonalToken: "dp.pt." + randString(43), Secrets: map[string]map[string]map[string]*secret{}}
	s.set("example", "dev", "DB_PASSWORD", &secret{Value: "dev-db-password"})
	s.set("example", "dev", "API_TOKEN", &secret{Value: randString(32)})
	s.set("example", "dev", "MULTI_LINE", &secret{Value: "first line\nsecond line\n"})
	s.set("example", "dev", "RESTRICTED", &secret{Value: "never revealed", Restricted: true})
	s.set("example", "prd", "DB_PASSWORD", &secret{Value: "prd-db-password"})
	return s.save()
}

func (s *server) save() error {
	b, err := json.MarshalIndent(s.st, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// fail is how Doppler answers an error.
func fail(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"messages": []string{msg}, "success": false})
}

// expire deletes the service tokens past their expiry, as Doppler does.
// The caller holds s.mu.
func (s *server) expire() {
	now := time.Now().Unix()
	kept := s.st.Created[:0]
	for _, t := range s.st.Created {
		if t.ExpireAt == 0 || t.ExpireAt > now {
			kept = append(kept, t)
		} else {
			log.Printf("service token %s (%s) expired", t.Slug, t.Name)
		}
	}
	s.st.Created = kept
}

// scope is what the request's token may read; it answers 401 itself for
// any other token. The caller holds s.mu.
func (s *server) scope(w http.ResponseWriter, r *http.Request) (*tokenScope, bool) {
	s.expire()
	token, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	is := func(key string) bool { return found && subtle.ConstantTimeCompare([]byte(token), []byte(key)) == 1 }
	switch {
	case is(s.st.PersonalToken):
		return nil, true
	case is(s.st.ServiceToken):
		return &tokenScope{s.st.ServiceProject, s.st.ServiceConfig}, true
	}
	for _, t := range s.st.Created {
		if is(t.Key) {
			return &tokenScope{t.Project, t.Config}, true
		}
	}
	fail(w, 401, "Invalid Auth token")
	return nil, false
}

// target is the project and config the request names, or the service
// token's own when it names none; it answers the error itself when the
// token may not use them. The caller holds s.mu.
func (s *server) target(w http.ResponseWriter, r *http.Request, scope *tokenScope) (project, config string, ok bool) {
	q := r.URL.Query()
	project, config = q.Get("project"), q.Get("config")
	if project == "" && config == "" && scope != nil {
		project, config = scope.project, scope.config
	}
	if project == "" {
		fail(w, 400, "Missing project")
		return "", "", false
	}
	if config == "" {
		fail(w, 400, "Missing config")
		return "", "", false
	}
	// Doppler answers 400, not 403, for a project or config the token
	// may not read.
	if scope != nil && project != scope.project {
		fail(w, 400, fmt.Sprintf("This token does not have access to requested project '%s'", project))
		return "", "", false
	}
	if scope != nil && config != scope.config {
		fail(w, 400, fmt.Sprintf("This token does not have access to requested config '%s'", config))
		return "", "", false
	}
	if _, ok := s.st.Secrets[project][config]; !ok {
		fail(w, 404, "Could not find requested config")
		return "", "", false
	}
	return project, config, true
}

// config is the secrets of the config the request names, or of the service
// token's own. The caller holds s.mu.
func (s *server) config(w http.ResponseWriter, r *http.Request, scope *tokenScope) (map[string]*secret, bool) {
	project, config, ok := s.target(w, r, scope)
	if !ok {
		return nil, false
	}
	return s.st.Secrets[project][config], true
}

// createToken is POST /v3/configs/config/tokens, as Doppler's CLI sends it
// for `doppler configs tokens create --max-age`: project and config in the
// query, {"name", "expire_at" (Unix seconds), "access"} in the body. Only
// the personal token may make one; the new token reads that config.
func (s *server) createToken(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	scope, ok := s.scope(w, r)
	if !ok {
		return
	}
	if scope != nil {
		fail(w, 403, "A service token cannot create service tokens")
		return
	}
	project, config, ok := s.target(w, r, nil)
	if !ok {
		return
	}
	var body struct {
		Name     string `json:"name"`
		ExpireAt *int64 `json:"expire_at"`
		Access   string `json:"access"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name == "" {
		fail(w, 400, `a JSON object with "name" (and "expire_at" in Unix seconds, "access")`)
		return
	}
	if body.Access == "" {
		body.Access = "read"
	}
	if body.Access != "read" {
		fail(w, 400, "The emulator only makes read service tokens")
		return
	}
	t := &serviceToken{Key: "dp.st." + config + "." + randString(43), Slug: randString(12), Name: body.Name, Project: project, Config: config}
	var expiresAt any
	if body.ExpireAt != nil {
		if *body.ExpireAt <= time.Now().Unix() {
			fail(w, 400, "Expiration must be in the future")
			return
		}
		t.ExpireAt = *body.ExpireAt
		expiresAt = time.Unix(t.ExpireAt, 0).UTC().Format(time.RFC3339)
	}
	s.st.Created = append(s.st.Created, t)
	if err := s.save(); err != nil {
		fail(w, 500, err.Error())
		return
	}
	log.Printf("created service token %s (%s) for %s/%s, expires %v", t.Slug, t.Name, project, config, expiresAt)
	writeJSON(w, 200, map[string]any{"token": map[string]any{"name": t.Name, "slug": t.Slug, "key": t.Key, "project": project, "config": config,
		"environment": config, "access": body.Access, "created_at": time.Now().UTC().Format(time.RFC3339), "expires_at": expiresAt}, "success": true})
}

// deleteToken is DELETE /v3/configs/config/tokens/token: {"slug"} or
// {"token"} in the body.
func (s *server) deleteToken(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	scope, ok := s.scope(w, r)
	if !ok {
		return
	}
	if scope != nil {
		fail(w, 403, "A service token cannot delete service tokens")
		return
	}
	project, config, ok := s.target(w, r, nil)
	if !ok {
		return
	}
	var body struct{ Slug, Token string }
	_ = json.NewDecoder(r.Body).Decode(&body)
	for i, t := range s.st.Created {
		if t.Project == project && t.Config == config && ((body.Slug != "" && t.Slug == body.Slug) || (body.Token != "" && t.Key == body.Token)) {
			s.st.Created = append(s.st.Created[:i], s.st.Created[i+1:]...)
			if err := s.save(); err != nil {
				fail(w, 500, err.Error())
				return
			}
			log.Printf("deleted service token %s (%s)", t.Slug, t.Name)
			writeJSON(w, 200, map[string]any{"success": true})
			return
		}
	}
	fail(w, 404, "Could not find requested service token")
}

func (s *server) getSecret(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	scope, ok := s.scope(w, r)
	if !ok {
		return
	}
	secrets, ok := s.config(w, r, scope)
	if !ok {
		return
	}
	name := r.URL.Query().Get("name")
	sec, ok := secrets[name]
	if !ok {
		// Doppler answers a secret the config does not have with every
		// field null, not an error.
		writeJSON(w, 200, map[string]any{"name": name, "value": map[string]any{"raw": nil, "computed": nil, "note": nil,
			"rawVisibility": nil, "computedVisibility": nil, "rawValueType": nil, "computedValueType": nil}, "success": true})
		return
	}
	value := map[string]any{"raw": sec.Value, "computed": sec.Value, "note": "", "rawVisibility": "unmasked", "computedVisibility": "unmasked",
		"rawValueType": map[string]any{"type": "string"}, "computedValueType": map[string]any{"type": "string"}}
	if sec.Restricted {
		value["raw"], value["computed"], value["rawVisibility"], value["computedVisibility"] = nil, nil, "restricted", "restricted"
	}
	writeJSON(w, 200, map[string]any{"name": name, "value": value, "success": true})
}

func (s *server) download(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	scope, ok := s.scope(w, r)
	if !ok {
		return
	}
	if f := r.URL.Query().Get("format"); f != "" && f != "json" {
		fail(w, 400, "The emulator only answers format=json")
		return
	}
	project, config, ok := s.target(w, r, scope)
	if !ok {
		return
	}
	secrets := s.st.Secrets[project][config]
	var only map[string]bool
	if list := r.URL.Query().Get("secrets"); list != "" {
		only = map[string]bool{}
		for _, n := range strings.Split(list, ",") {
			only[n] = true
		}
	}
	// Doppler adds the config's own names to every download.
	out := map[string]string{"DOPPLER_PROJECT": project, "DOPPLER_CONFIG": config, "DOPPLER_ENVIRONMENT": config}
	for name, sec := range secrets {
		if (only == nil || only[name]) && !sec.Restricted {
			out[name] = sec.Value
		}
	}
	writeJSON(w, 200, out)
}

// info is GET /emulator/: everything needed to configure a credential.
func (s *server) info(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	secrets := []map[string]any{}
	for project, configs := range s.st.Secrets {
		for config, names := range configs {
			for name, sec := range names {
				secrets = append(secrets, map[string]any{"project": project, "config": config, "name": name, "value": sec.Value, "restricted": sec.Restricted})
			}
		}
	}
	sort.Slice(secrets, func(i, j int) bool {
		return fmt.Sprint(secrets[i]["project"], "/", secrets[i]["config"], "/", secrets[i]["name"]) < fmt.Sprint(secrets[j]["project"], "/", secrets[j]["config"], "/", secrets[j]["name"])
	})
	s.expire()
	created := []map[string]any{}
	for _, t := range s.st.Created {
		var exp any
		if t.ExpireAt != 0 {
			exp = time.Unix(t.ExpireAt, 0).UTC().Format(time.RFC3339)
		}
		created = append(created, map[string]any{"name": t.Name, "slug": t.Slug, "project": t.Project, "config": t.Config, "expiresAt": exp})
	}
	writeJSON(w, 200, map[string]any{
		"serviceToken":  map[string]string{"token": s.st.ServiceToken, "project": s.st.ServiceProject, "config": s.st.ServiceConfig},
		"personalToken": s.st.PersonalToken, "createdServiceTokens": created, "secrets": secrets})
}

func (s *server) setSecret(w http.ResponseWriter, r *http.Request) {
	var body struct{ Project, Config, Name, Value string }
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Project == "" || body.Config == "" || !nameRe.MatchString(body.Name) {
		fail(w, 400, `a JSON object with "project", "config", "name" (upper-case letters, digits and underscores) and "value"`)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.set(body.Project, body.Config, body.Name, &secret{Value: body.Value})
	if err := s.save(); err != nil {
		fail(w, 500, err.Error())
		return
	}
	log.Printf("set secret %s/%s/%s", body.Project, body.Config, body.Name)
	writeJSON(w, 200, map[string]any{"success": true})
}

func (s *server) deleteSecret(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	s.mu.Lock()
	defer s.mu.Unlock()
	names := s.st.Secrets[q.Get("project")][q.Get("config")]
	if _, ok := names[q.Get("name")]; !ok {
		fail(w, 404, "Could not find requested secret")
		return
	}
	delete(names, q.Get("name"))
	if err := s.save(); err != nil {
		fail(w, 500, err.Error())
		return
	}
	w.WriteHeader(204)
}

func main() {
	dir := os.Getenv("STATE_DIR")
	if dir == "" {
		dir = "."
	}
	addr := os.Getenv("LISTEN")
	if addr == "" {
		addr = ":8080"
	}
	s := &server{path: filepath.Join(dir, "state.json")}
	if err := s.load(); err != nil {
		log.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v3/configs/config/secret", s.getSecret)
	mux.HandleFunc("GET /v3/configs/config/secrets/download", s.download)
	mux.HandleFunc("POST /v3/configs/config/tokens", s.createToken)
	mux.HandleFunc("DELETE /v3/configs/config/tokens/token", s.deleteToken)
	mux.HandleFunc("GET /emulator/{$}", s.info)
	mux.HandleFunc("POST /emulator/secrets", s.setSecret)
	mux.HandleFunc("DELETE /emulator/secrets", s.deleteSecret)
	logged := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("%s %s", r.Method, r.URL.Path)
		mux.ServeHTTP(w, r)
	})
	fmt.Printf("Doppler API emulator on %s (GET /emulator/ for the tokens)\n", addr)
	log.Fatal(http.ListenAndServe(addr, logged))
}
