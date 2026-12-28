package credplugins

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ctrliq/ascender/internal/netguard"
)

// Expected values were produced by Python's urllib.parse.
func TestURLJoin(t *testing.T) {
	for _, c := range [][3]string{
		{"http://h:8200", "v1", "http://h:8200/v1"},
		{"http://h:8200/", "v1", "http://h:8200/v1"},
		{"http://h:8200/vault", "v1", "http://h:8200/v1"},
		{"http://h:8200/vault/", "v1", "http://h:8200/vault/v1"},
		{"http://h:8200", "v1/secret//zz", "http://h:8200/v1/secret/zz"},
		{"http://h:8200/", "v1/secret/data/a/b", "http://h:8200/v1/secret/data/a/b"},
		{"https://h/x/y/", "v1/kv/../z", "https://h/x/y/v1/z"},
		{"http://h:8200/", "v1/secret/", "http://h:8200/v1/secret/"},
		{"https://ccp/", "AIMWebService/api/Accounts", "https://ccp/AIMWebService/api/Accounts"},
		{"https://ccp", "/Redrock/query", "https://ccp/Redrock/query"},
		{"https://ccp/a/b", "/oauth2/token/awx", "https://ccp/oauth2/token/awx"},
		{"http://h", "v1/./x/.", "http://h/v1/x/"},
		{"http://h/a?q=1", "", "http://h/a?q=1"},
		{"http://h/a?q=1", "b", "http://h/b"},
		{"http://h", "//other/x", "http://other/x"},
		{"http://h", "https://o/p", "https://o/p"},
		{"vault:8200", "v1", "v1"},
		{"http://h/a/", "authn/acc%2F/u/authenticate", "http://h/a/authn/acc%2F/u/authenticate"},
		{"http://h", "v1/a b", "http://h/v1/a b"},
		{"http://h", "v1/x?y=1#f", "http://h/v1/x?y=1#f"},
	} {
		if got := urljoin(c[0], c[1]); got != c[2] {
			t.Errorf("urljoin(%q, %q) = %q, want %q", c[0], c[1], got, c[2])
		}
	}
	for _, c := range [][3]string{{"a b/c", "", "a%20b%2Fc"}, {"a b/c", "/", "a%20b/c"}, {"é~_.-", "", "%C3%A9~_.-"}, {"x=1&y", "", "x%3D1%26y"}} {
		if got := quote(c[0], c[1]); got != c[2] {
			t.Errorf("quote(%q, %q) = %q, want %q", c[0], c[1], got, c[2])
		}
	}
	for _, c := range [][2]string{{"http://h/a b", "http://h/a%20b"}, {"http://h/a%2Fb", "http://h/a%2Fb"}, {"http://h/%7Euser", "http://h/~user"},
		{"http://h/%zz", "http://h/%25zz"}, {"http://h/é", "http://h/%C3%A9"}} {
		if got := requoteURI(c[0]); got != c[1] {
			t.Errorf("requoteURI(%q) = %q, want %q", c[0], got, c[1])
		}
	}
}

func TestPrepareURL(t *testing.T) {
	for raw, class := range map[string]string{"vault.example.com": "MissingSchema", "vault:8200": "InvalidSchema", "http://": "InvalidURL", "ftp://h/x": "InvalidSchema"} {
		if _, err := prepareURL(raw); classOf(err) != class {
			t.Errorf("prepareURL(%q) = %v, want %s", raw, err, class)
		}
	}
}

func lookup(t *testing.T, ns string, env Env, kw Kwargs) (any, error) {
	t.Helper()
	return Lookup(context.Background(), ns, env, kw)
}

func wantValue(t *testing.T, name string, got any, err error, want any) {
	t.Helper()
	if err != nil || got != want {
		t.Errorf("%s: got %#v, %v; want %#v", name, got, err, want)
	}
}

func wantClass(t *testing.T, name string, err error, class string) {
	t.Helper()
	if classOf(err) != class {
		t.Errorf("%s: got %v (%s), want %s", name, err, classOf(err), class)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func TestHashivault(t *testing.T) {
	var revoked, preconditions atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := r.Header.Get("X-Vault-Token")
		switch {
		case r.URL.Path == "/v1/auth/approle/login":
			var b map[string]string
			_ = json.NewDecoder(r.Body).Decode(&b)
			if b["role_id"] != "rid" || b["secret_id"] != "sid" {
				writeJSON(w, 400, map[string]any{"errors": []string{"invalid role or secret ID"}})
				return
			}
			writeJSON(w, 200, map[string]any{"auth": map[string]any{"client_token": "approle-token"}})
		case r.URL.Path == "/v1/auth/userpass/login/bob":
			writeJSON(w, 200, map[string]any{"auth": map[string]any{"client_token": "userpass-token"}})
		case r.URL.Path == "/v1/auth/jwt/login":
			var b map[string]string
			_ = json.NewDecoder(r.Body).Decode(&b)
			if b["role"] != "ascender" || b["jwt"] != "signed.jwt.token" {
				writeJSON(w, 400, map[string]any{"errors": []string{`error validating claims: claim "ascender_job_template_id" does not match any associated bound claim values`}})
				return
			}
			writeJSON(w, 200, map[string]any{"auth": map[string]any{"client_token": "jwt-token"}})
		case r.URL.Path == "/v1/auth/token/revoke-self":
			revoked.Add(1)
			w.WriteHeader(204)
		case tok == "":
			writeJSON(w, 403, map[string]any{"errors": []string{"permission denied"}})
		case r.URL.Path == "/v1/secret/data/team/app" && r.Method == "GET":
			if r.URL.Query().Get("version") != "" && r.URL.Query().Get("version") != "2" {
				writeJSON(w, 404, map[string]any{})
				return
			}
			writeJSON(w, 200, map[string]any{"data": map[string]any{"data": map[string]any{"password": "s3cret", "port": 5432}, "metadata": map[string]any{}}})
		case r.URL.Path == "/v1/kv1/legacy":
			writeJSON(w, 200, map[string]any{"data": map[string]any{"password": "old"}})
		case r.URL.Path == "/v1/kv1/flaky":
			if preconditions.Add(1) == 1 {
				w.WriteHeader(412)
				return
			}
			writeJSON(w, 200, map[string]any{"data": map[string]any{"password": "eventually"}})
		case r.URL.Path == "/v1/ssh-client-signer/sign/admins" && r.Method == "POST":
			var b map[string]string
			_ = json.NewDecoder(r.Body).Decode(&b)
			writeJSON(w, 200, map[string]any{"data": map[string]any{"signed_key": "ssh-rsa-cert-v01 " + b["public_key"] + " " + b["valid_principals"]}})
		default:
			writeJSON(w, 404, map[string]any{"errors": []string{}})
		}
	}))
	defer srv.Close()
	env := Env{}
	kv := Kwargs{"url": srv.URL, "token": "root", "api_version": "v2", "secret_backend": "secret", "secret_path": "team/app", "secret_key": "password"}
	v, err := lookup(t, "hashivault_kv", env, kv)
	wantValue(t, "kv v2", v, err, "s3cret")
	v, err = lookup(t, "hashivault_kv", env, kv.with("secret_backend", "").with("secret_path", "/secret/team/app").with("secret_key", "port").with("secret_version", "2"))
	if err != nil || PyStr(v) != "5432" {
		t.Errorf("kv v2 from the path with a version: %#v, %v", v, err)
	}
	_, err = lookup(t, "hashivault_kv", env, kv.with("secret_key", "nope"))
	wantClass(t, "missing key", err, "RuntimeError")
	_, err = lookup(t, "hashivault_kv", env, kv.with("token", "").with("role_id", "rid").with("secret_id", "bad").with("default_auth_path", "approle"))
	if he, ok := err.(*HTTPError); !ok || he.StatusCode != 400 || TestMessage(err, false) != "HTTP 400" {
		t.Errorf("approle refused: %v", err)
	}
	v, err = lookup(t, "hashivault_kv", env, kv.with("token", "").with("role_id", "rid").with("secret_id", "sid").with("default_auth_path", "approle"))
	wantValue(t, "approle", v, err, "s3cret")
	_, err = lookup(t, "hashivault_kv", env, kv.with("token", "").with("username", "bob").with("password", "pw"))
	wantClass(t, "userpass without default_auth_path", err, "KeyError")
	v, err = lookup(t, "hashivault_kv", env, kv.with("token", "").with("username", "bob").with("password", "pw").with("auth_path", "userpass"))
	wantValue(t, "userpass", v, err, "s3cret")
	_, err = lookup(t, "hashivault_kv", env, kv.with("token", ""))
	wantClass(t, "no auth", err, "Exception")
	v, err = lookup(t, "hashivault_kv", env, Kwargs{"url": srv.URL + "/", "token": "t", "api_version": "v1", "secret_backend": "kv1", "secret_path": "legacy", "secret_key": "password"})
	wantValue(t, "kv v1", v, err, "old")
	v, err = lookup(t, "hashivault_kv", env, Kwargs{"url": srv.URL, "token": "t", "api_version": "v1", "secret_path": "kv1/flaky", "secret_key": "password"})
	wantValue(t, "412 retried", v, err, "eventually")
	_, err = lookup(t, "hashivault_kv", env, Kwargs{"url": srv.URL, "api_version": "v1", "secret_path": "kv1/legacy", "secret_key": "password", "token": "t", "cacert": "not a pem"})
	wantClass(t, "bad cacert", err, "SSLError")
	v, err = lookup(t, "hashivault_ssh", env, Kwargs{"url": srv.URL, "token": "t", "secret_path": "ssh-client-signer", "role": "admins", "public_key": "AAAA", "valid_principals": "root"})
	wantValue(t, "ssh", v, err, "ssh-rsa-cert-v01 AAAA root")

	oidc := Kwargs{"url": srv.URL, "api_version": "v2", "jwt_role": "ascender", TokenField: "signed.jwt.token", "secret_backend": "secret", "secret_path": "team/app", "secret_key": "password"}
	v, err = lookup(t, "hashivault_kv_oidc", env, oidc)
	wantValue(t, "oidc", v, err, "s3cret")
	if revoked.Load() != 1 {
		t.Errorf("oidc token revoked %d times", revoked.Load())
	}
	_, err = lookup(t, "hashivault_kv_oidc", env, oidc.with(TokenField, "other"))
	if msg := TestMessage(err, true); msg != `Vault turned down the workload identity login with role ascender: HTTP 400, error validating claims: claim "ascender_job_template_id" does not match any associated bound claim values` {
		t.Errorf("oidc refusal message: %q", msg)
	}
	_, err = lookup(t, "hashivault_kv_oidc", env, oidc.with(TokenField, ""))
	wantClass(t, "oidc without a token", err, "ValueError")

	_, err = lookup(t, "hashivault_kv", env, kv.with("url", "http://127.0.0.1:1"))
	wantClass(t, "refused", err, "ConnectionError")
	_, err = lookup(t, "hashivault_kv", env, kv.with("url", "http://127.0.0.1:1").with("token", "").with("role_id", "r").with("secret_id", "s").with("default_auth_path", "approle"))
	wantClass(t, "connection refused", err, "ConnectionError")
	_, err = lookup(t, "hashivault_kv", env, kv.with("url", "vault.example.com"))
	wantClass(t, "missing schema", err, "MissingSchema")
}

func TestCyberArkAndCentrify(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/AIMWebService/api/Accounts":
			q := r.URL.Query()
			if q.Get("AppId") != "app 1" || q.Get("Query") != "Safe=s;Object=o" || q.Get("QueryFormat") != "Exact" {
				writeJSON(w, 403, map[string]any{"ErrorMsg": "denied"})
				return
			}
			writeJSON(w, 200, map[string]any{"Content": "ccp-pass", "UserName": "ccp-user", "Address": "10.0.0.1"})
		case "/authn/acct/host%2Fapp/authenticate":
			w.WriteHeader(404)
		case "/api/authn/acct/host%2Fapp/authenticate":
			b, _ := io.ReadAll(r.Body)
			if string(b) != "the-key" {
				w.WriteHeader(401)
				return
			}
			_, _ = w.Write([]byte(`{"protected":"x"}`))
		case "/secrets/acct/variable/prod%2Fdb%2Fpassword", "/api/secrets/acct/variable/prod%2Fdb%2Fpassword":
			want := `Token token="` + base64.StdEncoding.EncodeToString([]byte(`{"protected":"x"}`)) + `"`
			if r.Header.Get("Authorization") != want {
				w.WriteHeader(401)
				return
			}
			if strings.HasPrefix(r.URL.EscapedPath(), "/secrets/") {
				w.WriteHeader(404)
				return
			}
			_, _ = w.Write([]byte("conjur-secret"))
		case "/oauth2/token/awx":
			id, pw, _ := r.BasicAuth()
			if id != "cid" || pw != "cpw" || r.FormValue("scope") != "awx" {
				w.WriteHeader(401)
				return
			}
			writeJSON(w, 200, map[string]any{"access_token": "pas-token"})
		case "/Redrock/query":
			var b map[string]string
			_ = json.NewDecoder(r.Body).Decode(&b)
			if b["Script"] != "Select ID from VaultAccount where  Name='sys1' and User='acct1'" {
				writeJSON(w, 200, map[string]any{"Result": map[string]any{"Results": []any{}}})
				return
			}
			writeJSON(w, 200, map[string]any{"Result": map[string]any{"Results": []any{map[string]any{"Row": map[string]any{"ID": "acc-42"}}}}})
		case "/ServerManage/CheckoutPassword":
			writeJSON(w, 200, map[string]any{"Result": map[string]any{"Password": "pas-secret"}})
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	env := Env{}
	aim := Kwargs{"url": srv.URL, "app_id": "app 1", "object_query": "Safe=s;Object=o", "object_query_format": "Exact", "verify": true}
	v, err := lookup(t, "aim", env, aim)
	wantValue(t, "aim content", v, err, "ccp-pass")
	v, err = lookup(t, "aim", env, aim.with("object_property", "username"))
	wantValue(t, "aim username", v, err, "ccp-user")
	_, err = lookup(t, "aim", env, aim.with("object_property", "other"))
	wantClass(t, "aim other property", err, "KeyError")
	_, err = lookup(t, "aim", env, aim.with("app_id", "x"))
	if TestMessage(err, false) != "HTTP 403" {
		t.Errorf("aim refused: %v", err)
	}
	v, err = lookup(t, "conjur", env, Kwargs{"url": srv.URL, "api_key": "the-key", "account": "acct", "username": "host/app", "secret_path": "prod/db/password"})
	wantValue(t, "conjur cloud", v, err, "conjur-secret")
	v, err = lookup(t, "centrify_vault_kv", env, Kwargs{"url": srv.URL, "client_id": "cid", "client_password": "cpw", "account-name": "acct1", "system-name": "sys1"})
	wantValue(t, "centrify", v, err, "pas-secret")
	_, err = lookup(t, "centrify_vault_kv", env, Kwargs{"url": srv.URL, "client_id": "cid", "client_password": "cpw", "account-name": "x", "system-name": "y"})
	wantClass(t, "centrify no account", err, "RuntimeError")
}

func TestDelinea(t *testing.T) {
	platform := false
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/token":
			var b map[string]string
			_ = json.NewDecoder(r.Body).Decode(&b)
			if b["client_secret"] != "dsv-secret" {
				writeJSON(w, 401, map[string]any{"message": "unable to authenticate"})
				return
			}
			writeJSON(w, 200, map[string]any{"accessToken": "dsv-token", "expiresIn": 3600})
		case "/v1/secrets/apps/db":
			writeJSON(w, 200, map[string]any{"data": map[string]any{"password": "dsv-pass", "file": base64.StdEncoding.EncodeToString([]byte("decoded!"))}})
		case "/api/v1/healthcheck":
			if platform {
				w.WriteHeader(404)
				return
			}
			writeJSON(w, 200, map[string]any{"Healthy": true})
		case "/health":
			_, _ = w.Write([]byte("healthy"))
		case "/oauth2/token":
			if r.FormValue("grant_type") != "password" || r.FormValue("username") != "u" || r.FormValue("domain") != "CORP" {
				writeJSON(w, 400, map[string]any{"error": "invalid_grant"})
				return
			}
			writeJSON(w, 200, map[string]any{"access_token": "tss-token", "expires_in": 1200})
		case "/identity/api/oauth2/token/xpmplatform":
			if r.FormValue("scope") != "xpmheadless" || r.FormValue("client_id") != "u" {
				writeJSON(w, 400, map[string]any{"error": "invalid_client"})
				return
			}
			writeJSON(w, 200, map[string]any{"access_token": "platform-token", "expires_in": 1200})
		case "/vaultbroker/api/vaults":
			writeJSON(w, 200, map[string]any{"vaults": []any{map[string]any{"isDefault": true, "isActive": true, "connection": map[string]any{"url": srvURL + "/ss/"}}}})
		case "/api/v1/secrets/7", "/ss/api/v1/secrets/7":
			writeJSON(w, 200, map[string]any{"id": 7, "lastHeartBeatCheck": "2024-01-02T03:04:05.123", "items": []any{
				map[string]any{"slug": "password", "itemValue": "tss-pass", "fileAttachmentId": nil},
				map[string]any{"slug": "key", "itemValue": "*** Not Valid For Display ***", "fileAttachmentId": 9},
			}})
		case "/api/v1/secrets/7/fields/key", "/ss/api/v1/secrets/7/fields/key":
			_, _ = w.Write([]byte("-----BEGIN KEY-----"))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL
	env := Env{}
	// https://{tenant}.secretsvaultcloud.{tld}, pointed at the test server.
	dsv := Kwargs{"tenant": "", "tld": "", "url_template": "http://{}" + strings.TrimPrefix(srv.URL, "http://") + "{}", "client_id": "c", "client_secret": "dsv-secret",
		"path": "/apps/db", "secret_field": "password"}
	v, err := lookup(t, "thycotic_dsv", env, dsv)
	wantValue(t, "dsv", v, err, "dsv-pass")
	v, err = lookup(t, "thycotic_dsv", env, dsv.with("secret_field", "file").with("secret_decoding", "Decode Base64"))
	wantValue(t, "dsv base64", v, err, "decoded!")
	_, err = lookup(t, "thycotic_dsv", env, dsv.with("client_secret", "bad"))
	wantClass(t, "dsv refused", err, "SecretsVaultAccessError")

	tss := Kwargs{"server_url": srv.URL + "/", "username": "u", "password": "p", "domain": "CORP", "secret_id": "7", "secret_field": "password"}
	v, err = lookup(t, "thycotic_tss", env, tss)
	wantValue(t, "tss", v, err, "tss-pass")
	v, err = lookup(t, "thycotic_tss", env, tss.with("secret_field", "key"))
	wantValue(t, "tss attachment", v, err, "-----BEGIN KEY-----")
	_, err = lookup(t, "thycotic_tss", env, tss.with("domain", ""))
	wantClass(t, "tss refused", err, "SecretServerClientError")
	platform = true
	v, err = lookup(t, "thycotic_tss", env, tss)
	wantValue(t, "tss platform", v, err, "tss-pass")
}

func TestGitHubApp(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		parts := strings.Split(auth, ".")
		if len(parts) != 3 {
			w.WriteHeader(401)
			return
		}
		body, _ := base64.RawURLEncoding.DecodeString(parts[1])
		var claims map[string]any
		_ = json.Unmarshal(body, &claims)
		if claims["iss"] != "1121547" || r.URL.Path != "/api/v3/app/installations/59980338/access_tokens" {
			writeJSON(w, 404, map[string]any{"message": "Not Found", "documentation_url": "https://docs.github.com/rest"})
			return
		}
		writeJSON(w, 201, map[string]any{"token": "ghs_installation", "expires_at": "2030-01-01T00:00:00Z"})
	}))
	defer srv.Close()
	kw := Kwargs{"github_api_url": srv.URL + "/api/v3", "app_or_client_id": "1121547", "install_id": "59980338", "private_rsa_key": pemKey}
	v, err := lookup(t, "github_app_lookup", Env{}, kw)
	wantValue(t, "github", v, err, "ghs_installation")
	_, err = lookup(t, "github_app_lookup", Env{}, kw.with("install_id", "1"))
	wantClass(t, "github not installed", err, "ValueError")
	// Only GitHub's message comes back, not the rest of the body.
	if err != nil && (!strings.Contains(err.Error(), `404 {"message": "Not Found"}`) || strings.Contains(err.Error(), "documentation_url")) {
		t.Errorf("github 404 detail: %v", err)
	}
	_, err = lookup(t, "github_app_lookup", Env{}, kw.with("install_id", "abc"))
	wantClass(t, "github bad install id", err, "ValueError")
}

func TestAWSSecretsManager(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Amz-Target") != "secretsmanager.GetSecretValue" || !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=AKIDZZ/") ||
			!strings.Contains(r.Header.Get("Authorization"), "/us-east-1/secretsmanager/aws4_request, SignedHeaders=content-type;host;x-amz-date;x-amz-target, Signature=") {
			writeJSON(w, 403, map[string]any{"__type": "InvalidSignatureException", "message": "bad"})
			return
		}
		var b map[string]string
		_ = json.NewDecoder(r.Body).Decode(&b)
		switch b["SecretId"] {
		case "zz/db":
			writeJSON(w, 200, map[string]any{"Name": "zz/db", "SecretString": `{"password":"aws-pass"}`})
		case "zz/bin":
			writeJSON(w, 200, map[string]any{"Name": "zz/bin", "SecretBinary": base64.StdEncoding.EncodeToString([]byte("raw"))})
		default:
			writeJSON(w, 400, map[string]any{"__type": "com.amazonaws.secretsmanager#ResourceNotFoundException", "Message": "Secrets Manager can't find the specified secret."})
		}
	}))
	defer srv.Close()
	env := Env{TaskEnv: map[string]string{"AWS_ENDPOINT_URL": srv.URL, "AWS_ACCESS_KEY_ID": "AKIDZZ", "AWS_SECRET_ACCESS_KEY": "envsecret"}}
	kw := Kwargs{"aws_access_key": "AKIDZZ", "aws_secret_key": "sk", "region_name": "us-east-1", "secret_name": "zz/db"}
	v, err := lookup(t, "aws_secretsmanager_credential", env, kw)
	wantValue(t, "aws", v, err, `{"password":"aws-pass"}`)
	v, err = lookup(t, "aws_secretsmanager_credential", env, kw.with("secret_name", "zz/bin"))
	wantValue(t, "aws binary", v, err, "raw")
	_, err = lookup(t, "aws_secretsmanager_credential", env, kw.with("secret_name", "nope"))
	wantClass(t, "aws not found", err, "ClientError")
	_, err = lookup(t, "aws_secretsmanager_credential", env, kw.with("aws_secret_key", ""))
	wantClass(t, "aws partial", err, "PartialCredentialsError")
	_, err = lookup(t, "aws_secretsmanager_credential", env, kw.with("aws_secret_key", "").with("aws_access_key", ""))
	wantClass(t, "aws default refused", err, "DefaultCredentialsNotAllowed")
	env.AllowAWSDefaultCredentials = true
	v, err = lookup(t, "aws_secretsmanager_credential", env, kw.with("aws_secret_key", "").with("aws_access_key", ""))
	wantValue(t, "aws default from env", v, err, `{"password":"aws-pass"}`)
	_, err = lookup(t, "aws_secretsmanager_credential", env, kw.with("aws_secret_key", "").with("aws_access_key", "").with("secret_name", "nope"))
	if err == nil || err.Error() != "DefaultCredentialsLookupError: AWS Secrets Manager lookup with the controller's AWS identity failed: ResourceNotFoundException from GetSecretValue" {
		t.Errorf("aws default failure: %v", err)
	}
	_, err = lookup(t, "aws_secretsmanager_credential", env, kw.with("region_name", "us east"))
	wantClass(t, "aws region", err, "InvalidRegionError")
}

func TestAzureKeyVault(t *testing.T) {
	var tokens atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Host == "login.microsoftonline.com" && r.URL.Path == "/tid-1/v2.0/.well-known/openid-configuration":
			writeJSON(w, 200, map[string]any{"token_endpoint": "https://login.microsoftonline.com/tid-1/oauth2/v2.0/token"})
		case r.Host == "login.microsoftonline.com" && r.URL.Path == "/tid-1/oauth2/v2.0/token":
			if r.FormValue("client_secret") != "app-secret" || r.FormValue("scope") != "https://vault.azure.net/.default" {
				writeJSON(w, 401, map[string]any{"error": "invalid_client", "error_description": "AADSTS7000215: Invalid client secret provided."})
				return
			}
			tokens.Add(1)
			writeJSON(w, 200, map[string]any{"access_token": "kv-token", "token_type": "Bearer", "expires_in": 3600})
		case r.Host == "zz.vault.azure.net":
			if r.URL.Query().Get("api-version") != azureKeyVaultAPIVersion {
				writeJSON(w, 400, map[string]any{})
				return
			}
			if r.Header.Get("Authorization") != "Bearer kv-token" {
				w.Header().Set("WWW-Authenticate", `Bearer authorization="https://login.microsoftonline.com/tid-1", resource="https://vault.azure.net"`)
				w.WriteHeader(401)
				return
			}
			if r.URL.EscapedPath() != "/secrets/db-password/" {
				writeJSON(w, 404, map[string]any{"error": map[string]any{"code": "SecretNotFound", "message": "A secret with (name/id) x was not found in this key vault."}})
				return
			}
			writeJSON(w, 200, map[string]any{"value": "kv-secret", "id": "https://zz.vault.azure.net/secrets/db-password/abc"})
		default:
			w.WriteHeader(418)
		}
	}))
	cert, pool := testCertificate(t, "zz.vault.azure.net", "login.microsoftonline.com")
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	defer srv.Close()
	addr := srv.Listener.Addr().String()
	testDial = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	testRootCAs = pool
	defer func() { testDial, testRootCAs = nil, nil }()
	kw := Kwargs{"url": "https://zz.vault.azure.net/", "client": "cid", "secret": "app-secret", "tenant": "tid-1", "secret_field": "db-password"}
	v, err := lookup(t, "azure_kv", Env{}, kw)
	wantValue(t, "azure", v, err, "kv-secret")
	_, err = lookup(t, "azure_kv", Env{}, kw.with("secret_field", "other"))
	wantClass(t, "azure not found", err, "ResourceNotFoundError")
	_, err = lookup(t, "azure_kv", Env{}, kw.with("secret", "wrong"))
	wantClass(t, "azure bad secret", err, "ClientAuthenticationError")
	_, err = lookup(t, "azure_kv", Env{}, kw.with("tenant", "bad tenant!"))
	wantClass(t, "azure bad tenant", err, "ValueError")
	_, err = lookup(t, "azure_kv", Env{}, kw.with("url", "http://zz.vault.azure.net"))
	wantClass(t, "azure http", err, "ServiceRequestError")
	// A token per lookup: each makes its own credential.
	if tokens.Load() != 2 {
		t.Errorf("azure tokens issued: %d", tokens.Load())
	}
}

func TestAzureKeyVaultManagedIdentity(t *testing.T) {
	// The identity endpoint (IMDS or App Service's) over http, and the
	// vault and Entra ID over https.
	var imdsRequests atomic.Int32
	imds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		imdsRequests.Add(1)
		q := r.URL.Query()
		var token string
		switch {
		case r.URL.Path == "/metadata/identity/oauth2/token" && r.Header.Get("Metadata") == "true" && q.Get("api-version") == "2018-02-01":
		case r.URL.Path == "/msi/token" && r.Header.Get("X-Identity-Header") == "app-header" && q.Get("api-version") == "2019-08-01":
		default:
			writeJSON(w, 400, map[string]any{"error": "invalid_request"})
			return
		}
		if q.Get("resource") != "https://vault.azure.net" {
			writeJSON(w, 400, map[string]any{"error": "invalid_resource"})
			return
		}
		switch q.Get("client_id") {
		case "":
			token = "mi-token"
		case "uami":
			token = "uami-token"
		case "flaky":
			w.WriteHeader(503)
			return
		case "stalled":
			<-r.Context().Done()
			return
		case "trickle":
			// Headers at once, then a body that never ends.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"access_token": "`))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		default:
			writeJSON(w, 400, map[string]any{"error": "invalid_request", "error_description": "Identity not found"})
			return
		}
		writeJSON(w, 200, map[string]any{"access_token": token, "expires_in": "3599", "token_type": "Bearer"})
	}))
	defer imds.Close()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Host == "login.microsoftonline.com" && r.URL.Path == "/tid-1/v2.0/.well-known/openid-configuration":
			writeJSON(w, 200, map[string]any{"token_endpoint": "https://login.microsoftonline.com/tid-1/oauth2/v2.0/token"})
		case r.Host == "login.microsoftonline.com" && r.URL.Path == "/tid-1/oauth2/v2.0/token":
			if r.FormValue("client_assertion") != "sa-jwt" || r.FormValue("client_assertion_type") != "urn:ietf:params:oauth:client-assertion-type:jwt-bearer" ||
				r.FormValue("client_id") != "wi-default" || r.FormValue("scope") != "https://vault.azure.net/.default" {
				writeJSON(w, 401, map[string]any{"error": "invalid_client", "error_description": "AADSTS70021: No matching federated identity record found."})
				return
			}
			writeJSON(w, 200, map[string]any{"access_token": "wi-token", "token_type": "Bearer", "expires_in": 3600})
		case r.Host == "lookup.example.com":
			w.Header().Set("WWW-Authenticate", `Bearer authorization="https://login.microsoftonline.com/tid-1", resource="https://example.com"`)
			w.WriteHeader(401)
		case r.Host == "zz.vault.azure.net":
			auth := r.Header.Get("Authorization")
			if auth != "Bearer mi-token" && auth != "Bearer uami-token" && auth != "Bearer wi-token" {
				w.Header().Set("WWW-Authenticate", `Bearer authorization="https://login.microsoftonline.com/tid-1", resource="https://vault.azure.net"`)
				w.WriteHeader(401)
				return
			}
			switch r.URL.EscapedPath() {
			case "/secrets/db-password/":
				writeJSON(w, 200, map[string]any{"value": "kv-secret"})
			case "/secrets/locked/":
				writeJSON(w, 403, map[string]any{"error": map[string]any{"code": "Forbidden", "message": "Caller oid=0000-secret-object-id is not authorized"}})
			default:
				writeJSON(w, 404, map[string]any{"error": map[string]any{"code": "SecretNotFound", "message": "oid=0000-secret-object-id"}})
			}
		default:
			w.WriteHeader(418)
		}
	}))
	cert, pool := testCertificate(t, "zz.vault.azure.net", "login.microsoftonline.com", "lookup.example.com")
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	defer srv.Close()
	tlsAddr, imdsAddr := srv.Listener.Addr().String(), imds.Listener.Addr().String()
	testDial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		switch {
		case strings.HasPrefix(addr, "imds.test:"):
			addr = imdsAddr
		case strings.HasPrefix(addr, "127.0.0.1:"):
		default:
			addr = tlsAddr
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	testRootCAs = pool
	defer func() { testDial, testRootCAs = nil, nil }()

	kw := Kwargs{"url": "https://zz.vault.azure.net/", "client": "", "secret": "", "tenant": "", "secret_field": "db-password"}
	imdsEnv := Env{AllowAzureManagedIdentity: true, TaskEnv: map[string]string{"AZURE_POD_IDENTITY_AUTHORITY_HOST": "http://imds.test/"}}

	_, err := lookup(t, "azure_kv", Env{TaskEnv: imdsEnv.TaskEnv}, kw)
	wantClass(t, "azure mi refused", err, "ManagedIdentityNotAllowed")
	if imdsRequests.Load() != 0 {
		t.Errorf("a refused lookup reached the identity endpoint")
	}
	_, err = lookup(t, "azure_kv", imdsEnv, kw.with("secret", "app-secret"))
	if err == nil || err.Error() != "ClientSecretAuthIncomplete: Client ID and Tenant ID must be set when a Client Secret is provided." {
		t.Errorf("azure secret without client and tenant: %v", err)
	}
	_, err = lookup(t, "azure_kv", imdsEnv, Kwargs{"url": "https://zz.vault.azure.net/", "secret": "app-secret", "client": "cid", "secret_field": "db-password"})
	wantClass(t, "azure secret without tenant", err, "ClientSecretAuthIncomplete")

	// The instance metadata service: the system-assigned identity, or the
	// user-assigned one the Client ID names.
	v, err := lookup(t, "azure_kv", imdsEnv, kw)
	wantValue(t, "azure imds", v, err, "kv-secret")
	v, err = lookup(t, "azure_kv", imdsEnv, kw.with("client", "uami"))
	wantValue(t, "azure imds uami", v, err, "kv-secret")
	_, err = lookup(t, "azure_kv", imdsEnv, kw.with("client", "nobody"))
	wantClass(t, "azure imds unknown identity", err, "ManagedIdentityUnavailable")
	_, err = lookup(t, "azure_kv", imdsEnv, kw.with("client", "uami").with("secret_field", "locked"))
	if err == nil || err.Error() != "ManagedIdentityAccessDenied: Azure Key Vault denied access to identity uami. Grant it access to the secret, or set the Client ID of an identity that has it." {
		t.Errorf("azure imds denied: %v", err)
	}
	_, err = lookup(t, "azure_kv", imdsEnv, kw.with("secret_field", "other"))
	if err == nil || err.Error() != "ManagedIdentityLookupError: Azure Key Vault lookup as the default identity of the environment failed: HTTP 404" {
		t.Errorf("azure imds not found: %v", err)
	}
	_, err = lookup(t, "azure_kv", imdsEnv, kw.with("url", "http://zz.vault.azure.net"))
	if err == nil || err.Error() != "ManagedIdentityLookupError: Azure Key Vault lookup as the default identity of the environment failed: ServiceRequestError" {
		t.Errorf("azure imds http vault: %v", err)
	}
	_, err = lookup(t, "azure_kv", imdsEnv, Kwargs{"url": "https://zz.vault.azure.net/"})
	wantClass(t, "azure imds no secret_field", err, "KeyError")
	// A vault URL whose challenge names another resource, under whose
	// domain the URL is: no token is asked for.
	imdsRequests.Store(0)
	_, err = lookup(t, "azure_kv", imdsEnv, kw.with("url", "https://lookup.example.com/"))
	if err == nil || err.Error() != "ManagedIdentityLookupError: Azure Key Vault lookup as the default identity of the environment failed: the vault asked for a token for https://example.com/.default, which is not Azure Key Vault." {
		t.Errorf("azure imds other resource: %v", err)
	}
	if n := imdsRequests.Load(); n != 0 {
		t.Errorf("azure imds asked for a token for another resource: %d requests", n)
	}
	for scope, want := range map[string]bool{"https://vault.azure.net/.default": true, "https://VAULT.usgovcloudapi.net/.default": true, "https://vault.azure.net//.default": true,
		"https://vault.azure.net:8443/.default": false, "https://vault.azure.net/x/.default": false, "http://vault.azure.net/.default": false,
		"https://management.azure.com/.default": false, "https://vault.azure.net.example.com/.default": false} {
		if azureKeyVaultScope(scope) != want {
			t.Errorf("azureKeyVaultScope(%q) = %v", scope, !want)
		}
	}
	// One retry, no more.
	imdsRequests.Store(0)
	_, err = lookup(t, "azure_kv", imdsEnv, kw.with("client", "flaky"))
	wantClass(t, "azure imds flaky", err, "ManagedIdentityUnavailable")
	if n := imdsRequests.Load(); n != 2 {
		t.Errorf("azure imds requests for a failing endpoint: %d, want 2", n)
	}
	// An endpoint that stalls, before its headers or in its body, costs
	// each attempt its timeout and no more.
	defer func(d time.Duration) { azureIdentityAttemptTimeout = d }(azureIdentityAttemptTimeout)
	azureIdentityAttemptTimeout = 300 * time.Millisecond
	for _, c := range []string{"stalled", "trickle"} {
		imdsRequests.Store(0)
		start := time.Now()
		_, err = lookup(t, "azure_kv", imdsEnv, kw.with("client", c))
		wantClass(t, "azure imds "+c, err, "ManagedIdentityUnavailable")
		if n, d := imdsRequests.Load(), time.Since(start); n != 2 || d > 3*time.Second {
			t.Errorf("azure imds %s: %d requests in %v, want 2 bounded by the attempt timeout", c, n, d)
		}
	}
	// No identity endpoint at all, as on a host outside Azure.
	_, err = lookup(t, "azure_kv", Env{AllowAzureManagedIdentity: true, TaskEnv: map[string]string{"AZURE_POD_IDENTITY_AUTHORITY_HOST": "http://127.0.0.1:1"}}, kw)
	wantClass(t, "azure imds unreachable", err, "ManagedIdentityUnavailable")

	// App Service and Container Apps.
	appEnv := Env{AllowAzureManagedIdentity: true, TaskEnv: map[string]string{"IDENTITY_ENDPOINT": "http://imds.test/msi/token", "IDENTITY_HEADER": "app-header"}}
	v, err = lookup(t, "azure_kv", appEnv, kw)
	wantValue(t, "azure app service", v, err, "kv-secret")
	appEnv.TaskEnv["IDENTITY_HEADER"] = "wrong"
	_, err = lookup(t, "azure_kv", appEnv, kw)
	wantClass(t, "azure app service bad header", err, "ManagedIdentityUnavailable")
	// Sources that are not supported say so.
	_, err = lookup(t, "azure_kv", Env{AllowAzureManagedIdentity: true, TaskEnv: map[string]string{"IDENTITY_ENDPOINT": "http://imds.test/", "IMDS_ENDPOINT": "http://imds.test/"}}, kw)
	if err == nil || !strings.Contains(err.Error(), "Azure Arc managed identity, which Ascender does not support") {
		t.Errorf("azure arc: %v", err)
	}

	// Workload Identity: the projected service account token, exchanged
	// for the identity AZURE_CLIENT_ID or the Client ID names.
	tokenFile := t.TempDir() + "/token"
	if err := os.WriteFile(tokenFile, []byte("sa-jwt"), 0o600); err != nil {
		t.Fatal(err)
	}
	wi := map[string]string{"AZURE_AUTHORITY_HOST": "https://login.microsoftonline.com/", "AZURE_TENANT_ID": "tid-1", "AZURE_FEDERATED_TOKEN_FILE": tokenFile, "AZURE_CLIENT_ID": "wi-default"}
	wiEnv := func(over ...string) Env {
		e := Env{AllowAzureManagedIdentity: true, TaskEnv: map[string]string{}}
		for k, v := range wi {
			e.TaskEnv[k] = v
		}
		for i := 0; i < len(over); i += 2 {
			e.TaskEnv[over[i]] = over[i+1]
		}
		return e
	}
	v, err = lookup(t, "azure_kv", wiEnv(), kw)
	wantValue(t, "azure workload identity", v, err, "kv-secret")
	_, err = lookup(t, "azure_kv", wiEnv(), kw.with("client", "wi-other"))
	if err == nil || err.Error() != "ManagedIdentityAuthenticationFailed: Could not authenticate to Azure Key Vault as identity wi-other." {
		t.Errorf("azure workload identity unfederated: %v", err)
	}
	_, err = lookup(t, "azure_kv", wiEnv("AZURE_CLIENT_ID", ""), kw)
	wantClass(t, "azure workload identity without client id", err, "ManagedIdentityUnavailable")
	_, err = lookup(t, "azure_kv", wiEnv("AZURE_TENANT_ID", "tid-2"), kw)
	wantClass(t, "azure workload identity other tenant", err, "ManagedIdentityAuthenticationFailed")
	_, err = lookup(t, "azure_kv", wiEnv("AZURE_FEDERATED_TOKEN_FILE", tokenFile+".missing"), kw)
	wantClass(t, "azure workload identity no token file", err, "ManagedIdentityUnavailable")
	_, err = lookup(t, "azure_kv", wiEnv("AZURE_AUTHORITY_HOST", "http://login.microsoftonline.com"), kw)
	wantClass(t, "azure workload identity http authority", err, "ValueError")
}

// testCertificate is a self-signed certificate for names.
func testCertificate(t *testing.T, names ...string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: names[0]}, DNSNames: names,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true, IsCA: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(parsed)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

func TestTestMessage(t *testing.T) {
	timeout := &Exception{Class: "ConnectTimeout", Msg: "x", Reason: "Connection to 10.0.0.1 timed out. (connect timeout=30)"}
	for _, c := range []struct {
		err  error
		oidc bool
		want string
	}{
		{&HTTPError{StatusCode: 403, Msg: "403 Client Error: Forbidden for url: http://v/x"}, false, "HTTP 403"},
		{&HTTPError{StatusCode: 403, Msg: "403 Client Error: Forbidden for url: http://v/x"}, true, "403 Client Error: Forbidden for url: http://v/x"},
		{exc("KeyError", "'url'"), false, "KeyError"},
		{timeout, false, timeout.Reason},
		{fmt.Errorf("other"), false, "Exception"},
	} {
		if got := TestMessage(c.err, c.oidc); got != c.want {
			t.Errorf("TestMessage(%v) = %q, want %q", c.err, got, c.want)
		}
	}
}

// A lookup never connects to link-local addresses (the cloud metadata
// services), and a redirect to another host drops the lookup's headers.
func TestLookupSSRFGuards(t *testing.T) {
	if err := netguard.Control("tcp4", "169.254.169.254:80", nil); err == nil {
		t.Error("metadata address dialed")
	}
	if err := netguard.Control("tcp6", "[fd00:ec2::254]:80", nil); err == nil {
		t.Error("IPv6 metadata address dialed")
	}
	if err := netguard.Control("tcp4", "10.0.0.5:8200", nil); err != nil {
		t.Errorf("private address refused: %v", err)
	}
	got := make(chan string, 1)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Get("X-Vault-Token")
		writeJSON(w, 200, map[string]any{})
	}))
	defer other.Close()
	// Same host, other port: a different Host for the redirect check.
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/x", http.StatusFound)
	}))
	defer first.Close()
	s, err := newSession(Env{}, httpOpts{connectTimeout: 5 * time.Second, readTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.do(context.Background(), "GET", first.URL+"/v1/secret", http.Header{"X-Vault-Token": {"hvs.secret"}}, nil); err != nil {
		t.Fatal(err)
	}
	if tok := <-got; tok != "" {
		t.Errorf("token followed the redirect: %q", tok)
	}
}

// A 307 or 308 to another host would resend the body (a Vault login, a
// Conjur API key): that redirect is not followed. On the same host it is.
func TestLookupCrossHostRedirectKeepsBody(t *testing.T) {
	var reached atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
		writeJSON(w, 200, map[string]any{})
	}))
	defer other.Close()
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/same" {
			writeJSON(w, 200, map[string]any{})
			return
		}
		target := other.URL + "/x"
		if r.URL.Path == "/to-same" {
			target = "/same"
		}
		http.Redirect(w, r, target, http.StatusTemporaryRedirect)
	}))
	defer first.Close()
	s, err := newSession(Env{}, httpOpts{connectTimeout: 5 * time.Second, readTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := s.do(context.Background(), "POST", first.URL+"/v1/auth/login", nil, map[string]any{"password": "s3cret"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.status != http.StatusTemporaryRedirect || reached.Load() != 0 {
		t.Errorf("cross-host 307 followed: status %d, reached %d", resp.status, reached.Load())
	}
	resp, err = s.do(context.Background(), "POST", first.URL+"/to-same", nil, map[string]any{"password": "s3cret"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.status != 200 {
		t.Errorf("same-host 307: status %d", resp.status)
	}
}

// Through a proxy the target address is checked before the request goes.
func TestLookupProxyChecksTarget(t *testing.T) {
	var proxied atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied.Add(1)
		writeJSON(w, 200, map[string]any{})
	}))
	defer proxy.Close()
	env := Env{TaskEnv: map[string]string{"http_proxy": proxy.URL, "no_proxy": ""}}
	s, err := newSession(env, httpOpts{connectTimeout: 5 * time.Second, readTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.do(context.Background(), "GET", "http://169.254.169.254/latest/meta-data/", nil, nil); err == nil || proxied.Load() != 0 {
		t.Errorf("metadata target through proxy: err %v, proxied %d", err, proxied.Load())
	}
	if _, err := s.do(context.Background(), "GET", "http://10.0.0.5:8200/v1/x", nil, nil); err != nil || proxied.Load() != 1 {
		t.Errorf("private target through proxy: err %v, proxied %d", err, proxied.Load())
	}
}

func TestGitHubAppTokenReuse(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	// A cache of its own, so that runs and other tests leave nothing in it.
	saved := githubTokens
	githubTokens = &githubTokenCache{entries: map[string]*githubTokenEntry{}}
	defer func() { githubTokens = saved }()
	now := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
	var clock sync.Mutex
	githubNow = func() time.Time { clock.Lock(); defer clock.Unlock(); return now }
	defer func() { githubNow = time.Now }()
	advance := func(d time.Duration) { clock.Lock(); now = now.Add(d); clock.Unlock() }
	var minted atomic.Int32
	var noExpiry, fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			writeJSON(w, 404, map[string]any{"message": "Not Found"})
			return
		}
		n := minted.Add(1)
		body := map[string]any{"token": fmt.Sprintf("ghs_%d", n)}
		if !noExpiry.Load() {
			// GitHub's clock is two hours ahead: the token is still
			// trusted for no more than an hour.
			body["expires_at"] = githubNow().Add(3 * time.Hour).Format(time.RFC3339)
		}
		writeJSON(w, 201, body)
	}))
	defer srv.Close()
	kw := Kwargs{"github_api_url": srv.URL + "/", "app_or_client_id": "1", "install_id": "7", "private_rsa_key": pemKey}
	get := func(name string, env Env, kw Kwargs, want string) {
		t.Helper()
		v, err := lookup(t, "github_app_lookup", env, kw)
		wantValue(t, name, v, err, want)
	}

	get("first", Env{}, kw, "ghs_1")
	get("reused", Env{}, kw, "ghs_1")
	// The same installation through the URL without its slash.
	get("same url", Env{}, kw.with("github_api_url", srv.URL), "ghs_1")
	// Any input that differs makes a token of its own.
	get("other install", Env{}, kw.with("install_id", "8"), "ghs_2")
	get("other app", Env{}, kw.with("app_or_client_id", "2"), "ghs_3")
	key2, _ := rsa.GenerateKey(rand.Reader, 2048)
	get("other key", Env{}, kw.with("private_rsa_key", string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key2)}))), "ghs_4")
	get("still reused", Env{}, kw, "ghs_1")
	// A test always asks GitHub and keeps nothing.
	get("test", Env{Test: true}, kw, "ghs_5")
	get("after test", Env{}, kw, "ghs_1")

	// 31 minutes left: a job with a long timeout needs 55.
	advance(29 * time.Minute)
	get("job with a long timeout", Env{JobTimeout: 7200}, kw, "ghs_6")
	// 29 minutes left: a short job needs 10, a 20-minute one 25, and a
	// job without a timeout 30.
	advance(31 * time.Minute)
	get("short job", Env{JobTimeout: 60}, kw, "ghs_6")
	get("20-minute job", Env{JobTimeout: 1200}, kw, "ghs_6")
	get("no timeout", Env{}, kw, "ghs_7")

	// A failed mint drops the old token, which a short job could have
	// used.
	advance(31 * time.Minute)
	fail.Store(true)
	_, err := lookup(t, "github_app_lookup", Env{}, kw)
	wantClass(t, "not installed", err, "ValueError")
	fail.Store(false)
	get("after a failure", Env{JobTimeout: 60}, kw, "ghs_8")
	// No expires_at: nothing is kept.
	noExpiry.Store(true)
	kwNoExp := kw.with("install_id", "9")
	get("no expiry", Env{}, kwNoExp, "ghs_9")
	get("no expiry again", Env{}, kwNoExp, "ghs_10")
	noExpiry.Store(false)

	// Lookups that start together make one token between them.
	advance(2 * time.Hour)
	before := minted.Load()
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = lookup(t, "github_app_lookup", Env{}, kw) }()
	}
	wg.Wait()
	if n := minted.Load() - before; n != 1 {
		t.Errorf("concurrent lookups minted %d tokens, want 1", n)
	}
	// Expired entries are dropped.
	githubTokens.mu.Lock()
	n := len(githubTokens.entries)
	githubTokens.mu.Unlock()
	if n != 1 {
		t.Errorf("%d entries kept, want only the live one", n)
	}
}

func TestGitHubTokenCacheWait(t *testing.T) {
	c := &githubTokenCache{entries: map[string]*githubTokenEntry{}}
	started, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := c.get(context.Background(), "k", time.Minute, func() (any, time.Time, error) {
			close(started)
			<-release
			return "tok", time.Now().Add(time.Hour), nil
		})
		done <- err
	}()
	<-started
	// A lookup waiting for a hung mint stops when its context ends.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := c.get(ctx, "k", time.Minute, func() (any, time.Time, error) {
		t.Error("second mint while the first runs")
		return nil, time.Time{}, nil
	}); err != context.DeadlineExceeded {
		t.Errorf("waiter: got %v, want %v", err, context.DeadlineExceeded)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if v, err := c.get(context.Background(), "k", time.Minute, func() (any, time.Time, error) {
		return nil, time.Time{}, fmt.Errorf("minted again")
	}); v != "tok" || err != nil {
		t.Errorf("after the wait: got %v, %v", v, err)
	}
	if n := c.entries["k"].users; n != 0 {
		t.Errorf("%d users left", n)
	}

	// While a lookup that needs more makes a new token, one the kept
	// token is good enough for takes it without waiting.
	started, release = make(chan struct{}), make(chan struct{})
	go func() {
		_, err := c.get(context.Background(), "k", 2*time.Hour, func() (any, time.Time, error) {
			close(started)
			<-release
			return "tok2", time.Now().Add(time.Hour), nil
		})
		done <- err
	}()
	<-started
	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	if v, err := c.get(ctx2, "k", time.Minute, func() (any, time.Time, error) {
		return nil, time.Time{}, fmt.Errorf("minted while a token was kept")
	}); v != "tok" || err != nil {
		t.Errorf("during a refresh: got %v, %v; want the kept token", v, err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestGitHubTokenNeed(t *testing.T) {
	for _, tc := range []struct {
		timeout int64
		want    time.Duration
	}{
		{0, 30 * time.Minute}, {-1, 30 * time.Minute}, {1, 10 * time.Minute}, {1200, 25 * time.Minute},
		{3000, 55 * time.Minute}, {3300, 55 * time.Minute}, {1 << 62, 55 * time.Minute},
	} {
		if got := githubTokenNeed(Env{JobTimeout: tc.timeout}); got != tc.want {
			t.Errorf("timeout %d: got %v, want %v", tc.timeout, got, tc.want)
		}
	}
}

func TestGitHubAppTokenExpiresAt(t *testing.T) {
	saved := githubTokens
	githubTokens = &githubTokenCache{entries: map[string]*githubTokenEntry{}}
	defer func() { githubTokens = saved }()
	now := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
	githubNow = func() time.Time { return now }
	defer func() { githubNow = time.Now }()
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	var minted atomic.Int32
	// expiresAt is what GitHub answers for expires_at, given when it is
	// asked; nil leaves it out.
	var expiresAt atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := map[string]any{"token": fmt.Sprintf("ghs_%d", minted.Add(1))}
		if f, ok := expiresAt.Load().(func() any); ok {
			body["expires_at"] = f()
		}
		writeJSON(w, 201, body)
	}))
	defer srv.Close()
	kw := Kwargs{"github_api_url": srv.URL, "app_or_client_id": "1", "install_id": "7", "private_rsa_key": pemKey}
	short, noTimeout := Env{JobTimeout: 60}, Env{}
	get := func(name string, env Env, kw Kwargs, want string) {
		t.Helper()
		v, err := lookup(t, "github_app_lookup", env, kw)
		wantValue(t, name, v, err, want)
	}

	// An expires_at earlier than the hour is the one kept: 20 minutes is
	// enough for a short job (10) and not for one without a timeout (30).
	expiresAt.Store(func() any { return now.Add(20 * time.Minute).Format(time.RFC3339) })
	get("earlier expiry", short, kw, "ghs_1")
	get("earlier expiry, reused", short, kw, "ghs_1")
	get("earlier expiry, too short", noTimeout, kw, "ghs_2")
	// The new token also expires in 20 minutes. Reused while exactly 10
	// are left, and not a second later.
	now = now.Add(10 * time.Minute)
	get("at the boundary", short, kw, "ghs_2")
	now = now.Add(time.Second)
	get("past the boundary", short, kw, "ghs_3")

	// An expires_at that does not parse, or is not a string, keeps nothing.
	for i, v := range []any{"2030-13-45T25:00:00Z", "soon", float64(now.Add(time.Hour).Unix())} {
		expiresAt.Store(func() any { return v })
		kwBad := kw.with("install_id", strconv.Itoa(100+i))
		first, _ := lookup(t, "github_app_lookup", short, kwBad)
		second, _ := lookup(t, "github_app_lookup", short, kwBad)
		if first == nil || first == second {
			t.Errorf("expires_at %#v: got %v then %v, want two new tokens", v, first, second)
		}
	}
}
