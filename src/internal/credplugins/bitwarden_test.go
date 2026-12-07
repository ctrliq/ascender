package credplugins

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The fixtures are Bitwarden's own: the access token, login payload and
// secret that the fake server of github.com/bitwarden/sdk-sm
// (crates/fake-server) answers with, all made by the Rust SDK. A lookup
// that decrypts them derives its keys as the SDK does.
const (
	bwFakeToken   = "0.ec2c1d46-6a4b-4751-a310-af9601317f2d.C2IgxjjLF7qSshsbwe8JGcbM075YXw:X8vbvA0bduihIDe/qrzIQQ=="
	bwFakePayload = "2.E9fE8+M/VWMfhhim1KlCbQ==|eLsHR484S/tJbIkM6spnG/HP65tj9A6Tba7kAAvUp+rYuQmGLixiOCfMsqt5OvBctDfvvr/AesBu7cZimPLyOEhqEAjn52jF0eaI38XZfeOG2VJl0LOf60Wkfh3ryAMvfvLj3G4ZCNYU8sNgoC2+IQ==|lNApuCQ4Pyakfo/wwuuajWNaEX/2MW8/3rjXB/V7n+k="
	bwFakeKey     = "2.WYqmVCB2wZc08tkzNOCmTw==|FAsVol/nJnnDk3/mp7z6QQ==|uPJOCC8iAbMzz4t60c35iZm8KzWKMn0ueCVJZlfmTdY="
	bwFakeValue   = "2.IYOGfBMSOI5qOxfYGHd6Rg==|0PBFivy/Qtp4lg4vv1+yPn/sDeRsNWmRnUYgwmAgPzUqZA9ZojvuggVSp/isPPc2mYO5UQfb/co/81fDhQqopHrwat0l8SRB+sv/uEuomDdMkjaYl+jqblXebIDN42ZCy1wbERZgFmCMm3k1OIj1z5WHdRFGTWDLFlP316SgkAKOwaZF0eNmcQ90Py5Mrq9rKeVozsPWIL3aAXNchID6kJnqxbx717BxKQ9Vj/dMAaBlQoGrl/cYA6hoUBq7wOSMWkZ8PAorLhc3OSDwGT/iamlAfePbkbjVqlTK2WrQ5ZHIo5Qzwpd/cvn6a0rSW5cPQ6DLrrOBdgDU3ELJ3eB+vZ/IWl9jXsCQ3re6Pv4pOToAMYDYEkC7DlwbSiCWLegqbexwPNLRLa2hM9n+V8nVPgNic+LyakfsLqx1ReDFY0A7qRs7pE/EabYyj1O44HwZT3sSFKGYPlTBmQh6S21T7eGJ4+OV+dhnFSpjiJ7IjOhfAzwq8cUiAeIEvKECBD++C+TsGwNAYK57F8Dd2gEwSaDhkiEPssa/c9ZBQnarNWzmZN1gj4udXRmsXqAY6GcrZiLhBIpW2Yap8VVdgbQ9vwN77NzLfFW/FsdlAPB22dvjR1SzszgweG2QstGi9PcKY0Mp1zSvswWdGjdBpbfuExXBD62Fp+DWOmFzWPo2MyqSQLaegvO4G+v8DRlf7VHA34Yvcbzv9Jtq4+H+Z7SkglRcQvKrn9uv7qOlZPvGJs1Ri86BAopXIGsj/5XfQTdtQdhs4c0vviMSrNWtNvIgfg==|Z6BNqVlCknATGieykii0vF9xKu+JT3u2WqtbDhSYvkY="
	bwFakeNote    = "2.S57kOfi1kIHjToxwR6sEuQ==|lTop/7iWWUveCGWXrHbHwg==|YrtUfrlRRN+ff8Re7txi2dTT9Ul0cwmiFWDgVpdWGlc="
	// The organization key the payload carries.
	bwFakeOrgKey = "k/6PcwG7Hm/eZfvvOvP6EqGx1JKgbzYrWwpOIHsxbJHQMpIMg5Ud94AQHduSR+XMMaFiSB+nszbO4JPXj04YwA=="
	bwSecretID   = "2863ced6-eba1-48b4-b5c0-afa30104877a"
)

// encryptForTest makes a type 2 EncString, as the SDK does.
func (k bitwardenKey) encryptForTest(t *testing.T, plain string) string {
	t.Helper()
	iv := make([]byte, aes.BlockSize)
	_, _ = rand.Read(iv)
	n := aes.BlockSize - len(plain)%aes.BlockSize
	data := append([]byte(plain), []byte(strings.Repeat(string(rune(n)), n))...)
	block, _ := aes.NewCipher(k.enc)
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(data, data)
	m := hmac.New(sha256.New, k.mac)
	m.Write(iv)
	m.Write(data)
	b64 := base64.StdEncoding.EncodeToString
	return "2." + b64(iv) + "|" + b64(data) + "|" + b64(m.Sum(nil))
}

func TestBitwardenAccessToken(t *testing.T) {
	tok, err := parseBitwardenAccessToken(bwFakeToken)
	if err != nil {
		t.Fatal(err)
	}
	if tok.id != "ec2c1d46-6a4b-4751-a310-af9601317f2d" || tok.clientSecret != "C2IgxjjLF7qSshsbwe8JGcbM075YXw" {
		t.Errorf("parsed %q, %q", tok.id, tok.clientSecret)
	}
	payload, err := tok.key.decryptEncString(bwFakePayload)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"encryptionKey":"` + bwFakeOrgKey + `"}`; string(payload) != want {
		t.Errorf("payload = %s, want %s", payload, want)
	}
	for _, bad := range []string{
		"",
		"0.ec2c1d46-6a4b-4751-a310-af9601317f2d.secret",                           // no key
		"0.ec2c1d46-6a4b-4751-a310-af9601317f2d:X8vbvA0bduihIDe/qrzIQQ==",         // no secret
		"1.ec2c1d46-6a4b-4751-a310-af9601317f2d.s:X8vbvA0bduihIDe/qrzIQQ==",       // version
		"0.not-a-uuid.s:X8vbvA0bduihIDe/qrzIQQ==",                                 // id
		"0.ec2c1d46-6a4b-4751-a310-af9601317f2d.s:not base64",                     // key encoding
		"0.ec2c1d46-6a4b-4751-a310-af9601317f2d.s:X8vbvA0bduihIDe/qrzIQQX8vbvA==", // key length
	} {
		_, err := parseBitwardenAccessToken(bad)
		wantClass(t, "token "+bad, err, "ValueError")
		if err != nil && strings.Contains(err.Error(), "X8vb") {
			t.Errorf("error quotes the token: %v", err)
		}
	}
}

func TestBitwardenEncString(t *testing.T) {
	kb, _ := base64.StdEncoding.DecodeString(bwFakeOrgKey)
	k, err := bitwardenKeyFrom(kb)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		"2.WYqmVCB2wZc08tkzNOCmTw==|FAsVol/nJnnDk3/mp7z6QQ==|vPJOCC8iAbMzz4t60c35iZm8KzWKMn0ueCVJZlfmTdY=", // MAC
		"2.WYqmVCB2wZc08tkzNOCmTw==|FAsVol/nJnnDk3/mp7z6QQ==",                                              // parts
		"0.WYqmVCB2wZc08tkzNOCmTw==|FAsVol/nJnnDk3/mp7z6QQ==",                                              // unauthenticated type
		"7.abc",   // COSE
		"garbage", // no type
	} {
		_, err := k.decryptEncString(s)
		wantClass(t, "decrypt "+s, err, "ValueError")
	}
	for _, plain := range []string{"", "x", "exactly sixteen!", "πάσσωορδ\nline two"} {
		got, err := k.decryptEncString(k.encryptForTest(t, plain))
		if err != nil || string(got) != plain {
			t.Errorf("round trip %q: got %q, %v", plain, got, err)
		}
	}
}

// bitwardenServer serves the identity and API endpoints a self-hosted
// server has, under /identity and /api, with Bitwarden's fixtures.
func bitwardenServer(t *testing.T, secret map[string]any) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Device-Type") != bitwardenDeviceType {
			writeJSON(w, 400, map[string]any{"error": "no device type"})
			return
		}
		switch {
		case r.Method == "POST" && r.URL.Path == "/identity/connect/token":
			_ = r.ParseForm()
			if r.PostForm.Get("grant_type") != "client_credentials" || r.PostForm.Get("scope") != "api.secrets" ||
				r.PostForm.Get("client_id") != "ec2c1d46-6a4b-4751-a310-af9601317f2d" || r.PostForm.Get("client_secret") != "C2IgxjjLF7qSshsbwe8JGcbM075YXw" {
				writeJSON(w, 400, map[string]any{"error": "invalid_client"})
				return
			}
			writeJSON(w, 200, map[string]any{"access_token": "bearer.jwt.token", "expires_in": 3600, "token_type": "Bearer", "scope": "api.secrets", "encrypted_payload": bwFakePayload})
		case r.URL.Path == "/redirect/identity/connect/token":
			http.Redirect(w, r, "/identity/connect/token", http.StatusTemporaryRedirect)
		case r.Header.Get("Authorization") != "Bearer bearer.jwt.token":
			w.WriteHeader(401)
		case r.Method == "GET" && r.URL.Path == "/api/secrets/"+bwSecretID:
			writeJSON(w, 200, secret)
		default:
			writeJSON(w, 404, map[string]any{"message": "Resource not found."})
		}
	}))
}

func TestBitwardenLookup(t *testing.T) {
	secret := map[string]any{"object": "secret", "id": bwSecretID, "organizationId": "f4e44a7f-1190-432a-9d4a-af96013127cb",
		"key": bwFakeKey, "value": bwFakeValue, "note": bwFakeNote, "creationDate": "2024-01-01T00:00:00Z", "revisionDate": "2024-01-01T00:00:00Z"}
	srv := bitwardenServer(t, secret)
	defer srv.Close()
	env := Env{}
	kw := Kwargs{"server_url": srv.URL + "/", "access_token": bwFakeToken, "secret_id": bwSecretID}

	v, err := lookup(t, "bitwarden_sm", env, kw)
	if s, _ := v.(string); err != nil || len(s) != 581 || !strings.Contains(s, "`/ossssso+/:-        -:/+osssso+-") {
		t.Errorf("value: got %q, %v", v, err)
	}
	v, err = lookup(t, "bitwarden_sm", env, kw.with("secret_field", "key"))
	wantValue(t, "key", v, err, "btw")
	v, err = lookup(t, "bitwarden_sm", env, kw.with("secret_field", "note"))
	wantValue(t, "note", v, err, "")
	// An upper-case ID is the same secret.
	v, err = lookup(t, "bitwarden_sm", env, kw.with("secret_field", "key").with("secret_id", " "+strings.ToUpper(bwSecretID)+" "))
	wantValue(t, "upper-case id", v, err, "btw")
	// The overrides take the place of the server URL's /identity and /api.
	v, err = lookup(t, "bitwarden_sm", env, Kwargs{"server_url": "http://unused.invalid", "identity_url": srv.URL + "/identity", "api_url": srv.URL + "/api/",
		"access_token": bwFakeToken, "secret_id": bwSecretID, "secret_field": "key"})
	wantValue(t, "overrides", v, err, "btw")

	_, err = lookup(t, "bitwarden_sm", env, kw.with("access_token", "0.ec2c1d46-6a4b-4751-a310-af9601317f2d.wrong:X8vbvA0bduihIDe/qrzIQQ=="))
	if he, ok := err.(*HTTPError); !ok || he.StatusCode != 400 {
		t.Errorf("wrong client secret: %v", err)
	}
	// The right id and secret with another key: the payload's MAC fails.
	_, err = lookup(t, "bitwarden_sm", env, kw.with("access_token", "0.ec2c1d46-6a4b-4751-a310-af9601317f2d.C2IgxjjLF7qSshsbwe8JGcbM075YXw:AAAAAAAAAAAAAAAAAAAAAA=="))
	wantClass(t, "wrong key", err, "ValueError")
	_, err = lookup(t, "bitwarden_sm", env, kw.with("secret_id", "00000000-0000-0000-0000-000000000000"))
	if he, ok := err.(*HTTPError); !ok || he.StatusCode != 404 {
		t.Errorf("unknown secret: %v", err)
	}
	// Not a UUID: refused before anything is sent, so no path can be
	// smuggled into the request.
	_, err = lookup(t, "bitwarden_sm", env, kw.with("secret_id", "../organizations"))
	wantClass(t, "bad id", err, "ValueError")
	_, err = lookup(t, "bitwarden_sm", env, kw.with("secret_field", "password"))
	wantClass(t, "bad field", err, "ValueError")
	_, err = lookup(t, "bitwarden_sm", env, Kwargs{"server_url": srv.URL, "secret_id": bwSecretID})
	wantClass(t, "no token", err, "KeyError")
	// A redirect is not followed: the login's body holds the client secret.
	_, err = lookup(t, "bitwarden_sm", env, kw.with("identity_url", srv.URL+"/redirect/identity"))
	if he, ok := err.(*HTTPError); !ok || he.StatusCode != 307 {
		t.Errorf("redirect: %v", err)
	}
	// A secret encrypted with another organization's key.
	other, _ := bitwardenShareableKey(make([]byte, 16), "test", "test")
	secret["value"] = other.encryptForTest(t, "elsewhere")
	_, err = lookup(t, "bitwarden_sm", env, kw)
	wantClass(t, "other organization", err, "ValueError")
}
