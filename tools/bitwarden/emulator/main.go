// A Bitwarden Secrets Manager emulator for developing and testing
// Ascender's bitwarden_sm credential plugin. It is not Bitwarden: it answers
// the few requests a Secrets Manager client makes to read secrets, with the
// same access tokens, login payload and encryption as Bitwarden's servers,
// so the plugin can run against it.
//
//	POST /identity/connect/token        log a machine account in
//	GET  /api/secrets/{id}              read a secret
//	POST /api/secrets/get-by-ids        read several secrets
//	GET  /api/organizations/{id}/secrets  list the secrets
//
// and, for setting it up, plain-text endpoints of its own, with no login:
//
//	GET    /emulator/                   the access token and every secret, decrypted
//	POST   /emulator/secrets            add a secret: {"key", "value", "note"}
//	DELETE /emulator/secrets/{id}       remove a secret
//
// Its state (the organization's key, the machine account, the secrets) is
// kept in $STATE_DIR/state.json, made with a few example secrets on the
// first start. Every value in it is a development value.
package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type secret struct {
	ID       string    `json:"id"`
	Key      string    `json:"key"`
	Value    string    `json:"value"`
	Note     string    `json:"note"`
	Created  time.Time `json:"creationDate"`
	Modified time.Time `json:"revisionDate"`
}

type state struct {
	OrganizationID string `json:"organizationId"`
	// OrgKey is the organization's 64-byte key (AES-256 || HMAC-SHA256).
	OrgKey []byte `json:"orgKey"`
	// The machine account's access token is
	// 0.<TokenID>.<ClientSecret>:<base64 Seed>.
	TokenID      string    `json:"tokenId"`
	ClientSecret string    `json:"clientSecret"`
	Seed         []byte    `json:"seed"`
	Secrets      []*secret `json:"secrets"`
}

type server struct {
	mu   sync.Mutex
	path string
	st   state
	// bearer tokens handed out, by token.
	bearers map[string]time.Time
}

func (st *state) accessToken() string {
	return "0." + st.TokenID + "." + st.ClientSecret + ":" + base64.StdEncoding.EncodeToString(st.Seed)
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

func newUUID() string {
	b := randBytes(16)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// encrypt makes a type 2 EncString: AES-256-CBC, then HMAC-SHA256 over
// the IV and the ciphertext.
func encrypt(key []byte, plain []byte) string {
	iv := randBytes(aes.BlockSize)
	n := aes.BlockSize - len(plain)%aes.BlockSize
	data := append(append([]byte{}, plain...), bytes.Repeat([]byte{byte(n)}, n)...)
	block, err := aes.NewCipher(key[:32])
	if err != nil {
		panic(err)
	}
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(data, data)
	m := hmac.New(sha256.New, key[32:])
	m.Write(iv)
	m.Write(data)
	b64 := base64.StdEncoding.EncodeToString
	return "2." + b64(iv) + "|" + b64(data) + "|" + b64(m.Sum(nil))
}

func decrypt(key []byte, s string) (string, error) {
	rest, ok := strings.CutPrefix(s, "2.")
	parts := strings.Split(rest, "|")
	if !ok || len(parts) != 3 {
		return "", errors.New("not a type 2 EncString")
	}
	var raw [3][]byte
	for i, p := range parts {
		b, err := base64.StdEncoding.DecodeString(p)
		if err != nil {
			return "", err
		}
		raw[i] = b
	}
	m := hmac.New(sha256.New, key[32:])
	m.Write(raw[0])
	m.Write(raw[1])
	if !hmac.Equal(m.Sum(nil), raw[2]) || len(raw[1]) == 0 || len(raw[1])%aes.BlockSize != 0 {
		return "", errors.New("bad MAC")
	}
	block, _ := aes.NewCipher(key[:32])
	out := make([]byte, len(raw[1]))
	cipher.NewCBCDecrypter(block, raw[0]).CryptBlocks(out, raw[1])
	n := int(out[len(out)-1])
	if n == 0 || n > aes.BlockSize || n > len(out) {
		return "", errors.New("bad padding")
	}
	return string(out[:len(out)-n]), nil
}

// tokenKey is the key an access token's seed derives (the SDK's
// derive_shareable_key with name "accesstoken" and info "sm-access-token").
func tokenKey(seed []byte) []byte {
	m := hmac.New(sha256.New, []byte("bitwarden-accesstoken"))
	m.Write(seed)
	k, err := hkdf.Expand(sha256.New, m.Sum(nil), "sm-access-token", 64)
	if err != nil {
		panic(err)
	}
	return k
}

func (s *server) addSecret(key, value, note string) *secret {
	now := time.Now().UTC().Truncate(time.Millisecond)
	sec := &secret{ID: newUUID(), Key: encrypt(s.st.OrgKey, []byte(key)), Value: encrypt(s.st.OrgKey, []byte(value)),
		Note: encrypt(s.st.OrgKey, []byte(note)), Created: now, Modified: now}
	s.st.Secrets = append(s.st.Secrets, sec)
	return sec
}

func (s *server) load() error {
	b, err := os.ReadFile(s.path)
	if err == nil {
		return json.Unmarshal(b, &s.st)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	s.st = state{OrganizationID: newUUID(), OrgKey: randBytes(64), TokenID: newUUID(),
		ClientSecret: base64.RawURLEncoding.EncodeToString(randBytes(22))[:30], Seed: randBytes(16)}
	s.addSecret("machine-password", "dev-machine-password", "The password of a development Machine credential")
	s.addSecret("api-token", hex.EncodeToString(randBytes(20)), "")
	s.addSecret("multi-line", "first line\nsecond line\n", "A value of more than one line")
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

// notFound is how Bitwarden answers for a secret that does not exist or
// that the machine account cannot read.
func notFound(w http.ResponseWriter) {
	writeJSON(w, 404, map[string]any{"message": "Resource not found.", "validationErrors": nil, "exceptionMessage": nil, "exceptionStackTrace": nil, "innerExceptionMessage": nil, "object": "error"})
}

func (s *server) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeJSON(w, 400, map[string]any{"error": "invalid_request"})
		return
	}
	f := r.PostForm
	if f.Get("grant_type") != "client_credentials" {
		writeJSON(w, 400, map[string]any{"error": "unsupported_grant_type"})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !strings.EqualFold(f.Get("client_id"), s.st.TokenID) || subtle.ConstantTimeCompare([]byte(f.Get("client_secret")), []byte(s.st.ClientSecret)) != 1 {
		writeJSON(w, 400, map[string]any{"error": "invalid_client"})
		return
	}
	if f.Get("scope") != "api.secrets" {
		writeJSON(w, 400, map[string]any{"error": "invalid_scope"})
		return
	}
	now := time.Now()
	enc := base64.RawURLEncoding.EncodeToString
	header, _ := json.Marshal(map[string]any{"alg": "none", "typ": "at+jwt"})
	claims, _ := json.Marshal(map[string]any{"nbf": now.Unix(), "exp": now.Add(time.Hour).Unix(), "iat": now.Unix(), "iss": "http://bitwarden-emulator",
		"client_id": s.st.TokenID, "sub": s.st.TokenID, "organization": s.st.OrganizationID, "scope": []string{"api.secrets"}, "jti": newUUID()})
	bearer := enc(header) + "." + enc(claims) + "." + enc(randBytes(32))
	s.bearers[bearer] = now.Add(time.Hour)
	payload, _ := json.Marshal(map[string]string{"encryptionKey": base64.StdEncoding.EncodeToString(s.st.OrgKey)})
	writeJSON(w, 200, map[string]any{"access_token": bearer, "expires_in": 3600, "token_type": "Bearer", "scope": "api.secrets",
		"encrypted_payload": encrypt(tokenKey(s.st.Seed), payload)})
}

// authorized checks the bearer token; the caller holds s.mu.
func (s *server) authorized(w http.ResponseWriter, r *http.Request) bool {
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if exp, known := s.bearers[bearer]; !ok || !known || time.Now().After(exp) {
		w.WriteHeader(401)
		return false
	}
	return true
}

func (s *server) find(id string) *secret {
	for _, sec := range s.st.Secrets {
		if strings.EqualFold(sec.ID, id) {
			return sec
		}
	}
	return nil
}

func (s *server) secretModel(sec *secret) map[string]any {
	return map[string]any{"object": "secret", "id": sec.ID, "organizationId": s.st.OrganizationID, "key": sec.Key, "value": sec.Value, "note": sec.Note,
		"creationDate": sec.Created, "revisionDate": sec.Modified, "projects": []any{}, "read": true, "write": false}
}

func (s *server) getSecret(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.authorized(w, r) {
		return
	}
	sec := s.find(r.PathValue("id"))
	if sec == nil {
		notFound(w)
		return
	}
	writeJSON(w, 200, s.secretModel(sec))
}

func (s *server) getByIDs(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.authorized(w, r) {
		return
	}
	var body struct {
		IDs []string `json:"ids"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	data := []any{}
	for _, id := range body.IDs {
		if sec := s.find(id); sec != nil {
			data = append(data, s.secretModel(sec))
		}
	}
	writeJSON(w, 200, map[string]any{"object": "list", "data": data, "continuationToken": nil})
}

func (s *server) listSecrets(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.authorized(w, r) {
		return
	}
	if !strings.EqualFold(r.PathValue("org"), s.st.OrganizationID) {
		notFound(w)
		return
	}
	list := []any{}
	for _, sec := range s.st.Secrets {
		list = append(list, map[string]any{"id": sec.ID, "organizationId": s.st.OrganizationID, "key": sec.Key,
			"creationDate": sec.Created, "revisionDate": sec.Modified, "projects": []any{}, "read": true, "write": false})
	}
	writeJSON(w, 200, map[string]any{"object": "SecretsWithProjectsList", "secrets": list, "projects": []any{}})
}

// info is GET /emulator/: everything needed to configure a credential.
func (s *server) info(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	secrets := []map[string]string{}
	for _, sec := range s.st.Secrets {
		k, _ := decrypt(s.st.OrgKey, sec.Key)
		v, _ := decrypt(s.st.OrgKey, sec.Value)
		n, _ := decrypt(s.st.OrgKey, sec.Note)
		secrets = append(secrets, map[string]string{"id": sec.ID, "key": k, "value": v, "note": n})
	}
	sort.SliceStable(secrets, func(i, j int) bool { return secrets[i]["key"] < secrets[j]["key"] })
	writeJSON(w, 200, map[string]any{"organizationId": s.st.OrganizationID, "accessToken": s.st.accessToken(), "secrets": secrets})
}

func (s *server) createSecret(w http.ResponseWriter, r *http.Request) {
	var body struct{ Key, Value, Note string }
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Key == "" {
		writeJSON(w, 400, map[string]any{"message": `a JSON object with at least "key" (and "value", "note")`})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sec := s.addSecret(body.Key, body.Value, body.Note)
	if err := s.save(); err != nil {
		writeJSON(w, 500, map[string]any{"message": err.Error()})
		return
	}
	log.Printf("added secret %s (%s)", sec.ID, body.Key)
	writeJSON(w, 201, map[string]any{"id": sec.ID, "key": body.Key})
}

func (s *server) deleteSecret(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, sec := range s.st.Secrets {
		if strings.EqualFold(sec.ID, r.PathValue("id")) {
			s.st.Secrets = append(s.st.Secrets[:i], s.st.Secrets[i+1:]...)
			if err := s.save(); err != nil {
				writeJSON(w, 500, map[string]any{"message": err.Error()})
				return
			}
			w.WriteHeader(204)
			return
		}
	}
	notFound(w)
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
	s := &server{path: filepath.Join(dir, "state.json"), bearers: map[string]time.Time{}}
	if err := s.load(); err != nil {
		log.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /identity/connect/token", s.token)
	mux.HandleFunc("GET /api/secrets/{id}", s.getSecret)
	mux.HandleFunc("POST /api/secrets/get-by-ids", s.getByIDs)
	mux.HandleFunc("GET /api/organizations/{org}/secrets", s.listSecrets)
	mux.HandleFunc("GET /emulator/{$}", s.info)
	mux.HandleFunc("POST /emulator/secrets", s.createSecret)
	mux.HandleFunc("DELETE /emulator/secrets/{id}", s.deleteSecret)
	logged := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("%s %s", r.Method, r.URL.Path)
		mux.ServeHTTP(w, r)
	})
	fmt.Printf("Bitwarden Secrets Manager emulator on %s, organization %s, %d secrets (GET /emulator/ for the access token)\n", addr, s.st.OrganizationID, len(s.st.Secrets))
	log.Fatal(http.ListenAndServe(addr, logged))
}
