// A 1Password Connect server emulator for developing and testing Ascender's
// onepassword_connect credential plugin. It is not 1Password: it answers
// the requests a Connect client makes to read items, in the shapes of the
// Connect API (https://developer.1password.com/docs/connect/connect-api-reference/):
//
//	GET /heartbeat, /health
//	GET /v1/vaults[?filter=name eq "<name>"]
//	GET /v1/vaults/{vault}
//	GET /v1/vaults/{vault}/items[?filter=title eq "<title>"]
//	GET /v1/vaults/{vault}/items/{item}
//
// and, for setting it up, plain-text endpoints of its own, with no login:
//
//	GET    /emulator/              the access token, and every vault and item
//	POST   /emulator/items         add an item: {"vault", "title", "username", "password", "notes", "fields": [{"label", "value", "section"}]}
//	DELETE /emulator/items/{id}    remove an item
//
// Its state (the token, the vaults and items) is kept in
// $STATE_DIR/state.json, made with example items on the first start. Every
// value in it is a development value.
package main

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type section struct {
	ID    string `json:"id"`
	Label string `json:"label,omitempty"`
}

type field struct {
	ID      string   `json:"id"`
	Type    string   `json:"type"`
	Purpose string   `json:"purpose,omitempty"`
	Label   string   `json:"label"`
	Value   string   `json:"value,omitempty"`
	Section *section `json:"section,omitempty"`
}

type item struct {
	ID       string    `json:"id"`
	Title    string    `json:"title"`
	Version  int       `json:"version"`
	VaultID  string    `json:"vaultId"`
	Category string    `json:"category"`
	Sections []section `json:"sections,omitempty"`
	Fields   []field   `json:"fields"`
	Created  time.Time `json:"createdAt"`
	Updated  time.Time `json:"updatedAt"`
}

type vault struct {
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	Created time.Time `json:"createdAt"`
}

type state struct {
	Token  string   `json:"token"`
	Vaults []*vault `json:"vaults"`
	Items  []*item  `json:"items"`
}

type server struct {
	mu   sync.Mutex
	path string
	st   state
}

const idAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

// newID is an ID in 1Password's shape: 26 lower-case letters and digits.
func newID() string {
	b := make([]byte, 26)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	for i := range b {
		b[i] = idAlphabet[int(b[i])%len(idAlphabet)]
	}
	return string(b)
}

func (s *server) vaultNamed(name string) *vault {
	for _, v := range s.st.Vaults {
		if v.Name == name || v.ID == name {
			return v
		}
	}
	now := time.Now().UTC().Truncate(time.Second)
	v := &vault{ID: newID(), Name: name, Created: now}
	s.st.Vaults = append(s.st.Vaults, v)
	return v
}

type newField struct{ Label, Value, Section string }

type newItem struct {
	Vault, Title, Username, Password, Notes string
	Fields                                  []newField
}

func (s *server) addItem(n newItem) *item {
	now := time.Now().UTC().Truncate(time.Second)
	it := &item{ID: newID(), Title: n.Title, Version: 1, VaultID: s.vaultNamed(n.Vault).ID, Category: "LOGIN", Created: now, Updated: now,
		Fields: []field{
			{ID: "username", Type: "STRING", Purpose: "USERNAME", Label: "username", Value: n.Username},
			{ID: "password", Type: "CONCEALED", Purpose: "PASSWORD", Label: "password", Value: n.Password},
			{ID: "notesPlain", Type: "STRING", Purpose: "NOTES", Label: "notesPlain", Value: n.Notes},
		}}
	sections := map[string]*section{}
	for _, f := range n.Fields {
		nf := field{ID: newID(), Type: "CONCEALED", Label: f.Label, Value: f.Value}
		if f.Section != "" {
			sec, ok := sections[f.Section]
			if !ok {
				sec = &section{ID: newID(), Label: f.Section}
				sections[f.Section] = sec
				it.Sections = append(it.Sections, *sec)
			}
			nf.Section = &section{ID: sec.ID}
		}
		it.Fields = append(it.Fields, nf)
	}
	s.st.Items = append(s.st.Items, it)
	return it
}

func (s *server) load() error {
	b, err := os.ReadFile(s.path)
	if err == nil {
		return json.Unmarshal(b, &s.st)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tok := make([]byte, 32)
	if _, err := rand.Read(tok); err != nil {
		return err
	}
	s.st = state{Token: "dev-connect-" + base64.RawURLEncoding.EncodeToString(tok)}
	s.addItem(newItem{Vault: "Ascender Dev", Title: "Machine credential", Username: "dev", Password: "dev-machine-password",
		Notes: "The login of a development Machine credential"})
	s.addItem(newItem{Vault: "Ascender Dev", Title: "Database", Username: "postgres", Password: "primary-password",
		Fields: []newField{{Label: "password", Value: "replica-password", Section: "Replica"}, {Label: "port", Value: "5432", Section: "Replica"}}})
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
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func apiError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"status": status, "message": msg})
}

// eqFilter reads the only filter the emulator knows, <attr> eq "<s>" (a
// SCIM filter, whose strings are JSON strings): name for vaults and title
// for items, as the API reference documents them. ok is false for any
// other filter.
func eqFilter(r *http.Request, attr string) (value string, present, ok bool) {
	f := r.URL.Query().Get("filter")
	if f == "" {
		return "", false, true
	}
	rest, found := strings.CutPrefix(f, attr+" eq ")
	if !found || json.Unmarshal([]byte(rest), &value) != nil {
		return "", true, false
	}
	return value, true, true
}

// authorized checks the bearer token; the caller holds s.mu.
func (s *server) authorized(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Authorization") != "Bearer "+s.st.Token {
		apiError(w, 401, "Invalid token signature")
		return false
	}
	return true
}

func (s *server) findVault(id string) *vault {
	for _, v := range s.st.Vaults {
		if v.ID == id {
			return v
		}
	}
	return nil
}

func (s *server) vaultModel(v *vault) map[string]any {
	n := 0
	for _, it := range s.st.Items {
		if it.VaultID == v.ID {
			n++
		}
	}
	return map[string]any{"id": v.ID, "name": v.Name, "attributeVersion": 1, "contentVersion": n + 1, "items": n, "type": "USER_CREATED", "createdAt": v.Created, "updatedAt": v.Created}
}

func (s *server) itemModel(it *item, full bool) map[string]any {
	m := map[string]any{"id": it.ID, "title": it.Title, "version": it.Version, "vault": map[string]any{"id": it.VaultID}, "category": it.Category,
		"createdAt": it.Created, "updatedAt": it.Updated, "lastEditedBy": "EMULATORUSERAAAAAAAAAAAAAA"}
	if full {
		m["fields"] = it.Fields
		if len(it.Sections) > 0 {
			m["sections"] = it.Sections
		}
	}
	return m
}

func (s *server) listVaults(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.authorized(w, r) {
		return
	}
	name, present, ok := eqFilter(r, "name")
	if !ok {
		apiError(w, 400, "Invalid filter: the emulator knows only name eq \"...\" for vaults")
		return
	}
	out := []any{}
	for _, v := range s.st.Vaults {
		if !present || v.Name == name {
			out = append(out, s.vaultModel(v))
		}
	}
	writeJSON(w, 200, out)
}

func (s *server) getVault(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.authorized(w, r) {
		return
	}
	v := s.findVault(r.PathValue("vault"))
	if v == nil {
		apiError(w, 404, "Invalid Vault UUID")
		return
	}
	writeJSON(w, 200, s.vaultModel(v))
}

func (s *server) listItems(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.authorized(w, r) {
		return
	}
	v := s.findVault(r.PathValue("vault"))
	if v == nil {
		apiError(w, 404, "Invalid Vault UUID")
		return
	}
	title, present, ok := eqFilter(r, "title")
	if !ok {
		apiError(w, 400, "Invalid filter: the emulator knows only title eq \"...\" for items")
		return
	}
	out := []any{}
	for _, it := range s.st.Items {
		if it.VaultID == v.ID && (!present || it.Title == title) {
			out = append(out, s.itemModel(it, false))
		}
	}
	writeJSON(w, 200, out)
}

func (s *server) getItem(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.authorized(w, r) {
		return
	}
	if s.findVault(r.PathValue("vault")) == nil {
		apiError(w, 404, "Invalid Vault UUID")
		return
	}
	for _, it := range s.st.Items {
		if it.ID == r.PathValue("item") && it.VaultID == r.PathValue("vault") {
			writeJSON(w, 200, s.itemModel(it, true))
			return
		}
	}
	apiError(w, 404, "Invalid Item UUID")
}

// info is GET /emulator/: everything needed to configure a credential.
func (s *server) info(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	vaults := []any{}
	for _, v := range s.st.Vaults {
		items := []any{}
		for _, it := range s.st.Items {
			if it.VaultID != v.ID {
				continue
			}
			label := map[string]string{}
			for _, sec := range it.Sections {
				label[sec.ID] = sec.Label
			}
			fields := []map[string]string{}
			for _, f := range it.Fields {
				m := map[string]string{"id": f.ID, "label": f.Label, "value": f.Value}
				if f.Section != nil {
					m["section"] = label[f.Section.ID]
				}
				fields = append(fields, m)
			}
			items = append(items, map[string]any{"id": it.ID, "title": it.Title, "fields": fields})
		}
		vaults = append(vaults, map[string]any{"id": v.ID, "name": v.Name, "items": items})
	}
	writeJSON(w, 200, map[string]any{"token": s.st.Token, "vaults": vaults})
}

func (s *server) createItem(w http.ResponseWriter, r *http.Request) {
	var n newItem
	if err := json.NewDecoder(r.Body).Decode(&n); err != nil || n.Title == "" {
		apiError(w, 400, `a JSON object with at least "title" (and "vault", "username", "password", "notes", "fields")`)
		return
	}
	if n.Vault == "" {
		n.Vault = "Ascender Dev"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	it := s.addItem(n)
	if err := s.save(); err != nil {
		apiError(w, 500, err.Error())
		return
	}
	log.Printf("added item %s (%s)", it.ID, n.Title)
	writeJSON(w, 201, map[string]any{"id": it.ID, "title": it.Title, "vault": map[string]any{"id": it.VaultID, "name": n.Vault}})
}

func (s *server) deleteItem(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, it := range s.st.Items {
		if it.ID == r.PathValue("id") {
			s.st.Items = append(s.st.Items[:i], s.st.Items[i+1:]...)
			if err := s.save(); err != nil {
				apiError(w, 500, err.Error())
				return
			}
			w.WriteHeader(204)
			return
		}
	}
	apiError(w, 404, "Invalid Item UUID")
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
	mux.HandleFunc("GET /heartbeat", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(".")) })
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"name": "1Password Connect API (emulator)", "version": "1.8.0", "dependencies": []any{}})
	})
	mux.HandleFunc("GET /v1/vaults", s.listVaults)
	mux.HandleFunc("GET /v1/vaults/{vault}", s.getVault)
	mux.HandleFunc("GET /v1/vaults/{vault}/items", s.listItems)
	mux.HandleFunc("GET /v1/vaults/{vault}/items/{item}", s.getItem)
	mux.HandleFunc("GET /emulator/{$}", s.info)
	mux.HandleFunc("POST /emulator/items", s.createItem)
	mux.HandleFunc("DELETE /emulator/items/{id}", s.deleteItem)
	logged := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("%s %s", r.Method, r.URL.RequestURI())
		mux.ServeHTTP(w, r)
	})
	fmt.Printf("1Password Connect emulator on %s, %d vaults, %d items (GET /emulator/ for the access token)\n", addr, len(s.st.Vaults), len(s.st.Items))
	log.Fatal(http.ListenAndServe(addr, logged))
}
