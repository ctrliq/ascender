package credplugins

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// Bitwarden Secrets Manager. The old application had no such plugin; this
// one speaks the protocol of Bitwarden's Secrets Manager SDK
// (github.com/bitwarden/sdk-sm, the client sdk-go and the
// bitwarden.secrets Ansible collection wrap) natively, so no SDK library is
// linked in:
//
//  1. The access token, "0.<access token id>.<client secret>:<key seed>",
//     names a machine account's client credentials and carries a 16-byte
//     seed the token's own key is derived from (derive_shareable_key:
//     HMAC-SHA256 keyed "bitwarden-accesstoken" over the seed, expanded
//     with HKDF-SHA256, info "sm-access-token", to an AES-256 key and an
//     HMAC-SHA256 key).
//  2. POST <identity>/connect/token logs the machine account in
//     (client_credentials, scope api.secrets). Beside the bearer token the
//     answer holds encrypted_payload: the organization's key, encrypted
//     with the token's key.
//  3. GET <api>/secrets/<id> reads the secret, whose key, value and note
//     are each encrypted with the organization's key.
//
// Everything is decrypted in memory and only the field asked for is
// returned.

const bitwardenCloud = "https://vault.bitwarden.com"

// bitwardenDeviceType is the SDK's DeviceType::SDK, which every request of
// the SDK names in its Device-Type header.
const bitwardenDeviceType = "21"

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// bitwardenKey is an AES-256-CBC key with its HMAC-SHA256 key: Bitwarden's
// Aes256CbcHmacKey, stored as enc || mac.
type bitwardenKey struct{ enc, mac []byte }

func bitwardenKeyFrom(b []byte) (bitwardenKey, error) {
	// A 64-byte key is enc || mac. Bitwarden's other key shapes (a bare
	// 32-byte AES key, which only ever came with unauthenticated type 0
	// ciphers, and the COSE-encoded XChaCha20 keys) are not supported.
	if len(b) != 64 {
		return bitwardenKey{}, exc("ValueError", "Unsupported Bitwarden organization key (%d bytes)", len(b))
	}
	return bitwardenKey{enc: b[:32], mac: b[32:]}, nil
}

// bitwardenAccessToken is a parsed Secrets Manager access token.
type bitwardenAccessToken struct {
	id, clientSecret string
	key              bitwardenKey
}

// parseBitwardenAccessToken is AccessToken::parse for a Secrets Manager
// token. Its errors never quote the token.
func parseBitwardenAccessToken(token string) (*bitwardenAccessToken, error) {
	token = strings.TrimSpace(token)
	prefix, seedB64, ok := strings.Cut(token, ":")
	if !ok {
		return nil, exc("ValueError", "Invalid Bitwarden access token: it has the wrong number of parts")
	}
	parts := strings.Split(prefix, ".")
	if len(parts) != 3 {
		return nil, exc("ValueError", "Invalid Bitwarden access token: it has the wrong number of parts")
	}
	if parts[0] != "0" {
		return nil, exc("ValueError", "Invalid Bitwarden access token: it is the wrong version")
	}
	if !uuidRe.MatchString(parts[1]) {
		return nil, exc("ValueError", "Invalid Bitwarden access token: it has an invalid identifier")
	}
	seed, err := base64.StdEncoding.DecodeString(seedB64)
	if err != nil {
		return nil, exc("ValueError", "Invalid Bitwarden access token: its key is not valid base64")
	}
	if len(seed) != 16 {
		return nil, exc("ValueError", "Invalid Bitwarden access token: its key is %d bytes, not 16", len(seed))
	}
	key, err := bitwardenShareableKey(seed, "accesstoken", "sm-access-token")
	if err != nil {
		return nil, err
	}
	return &bitwardenAccessToken{id: strings.ToLower(parts[1]), clientSecret: parts[2], key: key}, nil
}

// bitwardenShareableKey is derive_shareable_key.
func bitwardenShareableKey(seed []byte, name, info string) (bitwardenKey, error) {
	m := hmac.New(sha256.New, []byte("bitwarden-"+name))
	m.Write(seed)
	out, err := hkdf.Expand(sha256.New, m.Sum(nil), info, 64)
	if err != nil {
		return bitwardenKey{}, exc("ValueError", "%v", err)
	}
	return bitwardenKeyFrom(out)
}

// decryptEncString decrypts an EncString of type 2
// ("2.<iv>|<ciphertext>|<mac>", AES-256-CBC with an HMAC-SHA256 over the
// IV and the ciphertext), the type Secrets Manager encrypts with.
func (k bitwardenKey) decryptEncString(s string) ([]byte, error) {
	typ, rest, ok := strings.Cut(s, ".")
	if !ok {
		return nil, exc("ValueError", "Invalid Bitwarden encrypted value")
	}
	if typ != "2" {
		return nil, exc("ValueError", "Unsupported Bitwarden encryption type %s", typ)
	}
	parts := strings.Split(rest, "|")
	if len(parts) != 3 {
		return nil, exc("ValueError", "Invalid Bitwarden encrypted value")
	}
	var raw [3][]byte
	for i, p := range parts {
		b, err := base64.StdEncoding.DecodeString(p)
		if err != nil {
			return nil, exc("ValueError", "Invalid Bitwarden encrypted value")
		}
		raw[i] = b
	}
	iv, data, tag := raw[0], raw[1], raw[2]
	m := hmac.New(sha256.New, k.mac)
	m.Write(iv)
	m.Write(data)
	if !hmac.Equal(m.Sum(nil), tag) {
		return nil, exc("ValueError", "Bitwarden encrypted value failed its integrity check: the access token does not match the organization")
	}
	if len(iv) != aes.BlockSize || len(data) == 0 || len(data)%aes.BlockSize != 0 {
		return nil, exc("ValueError", "Invalid Bitwarden encrypted value")
	}
	block, err := aes.NewCipher(k.enc)
	if err != nil {
		return nil, exc("ValueError", "%v", err)
	}
	out := make([]byte, len(data))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(out, data)
	// PKCS#7 padding.
	n := int(out[len(out)-1])
	if n == 0 || n > aes.BlockSize || !bytes.Equal(out[len(out)-n:], bytes.Repeat([]byte{byte(n)}, n)) {
		return nil, exc("ValueError", "Invalid Bitwarden encrypted value")
	}
	return out[:len(out)-n], nil
}

// bitwardenURLs are the identity and API base URLs: the overrides when
// given, else the server URL's /identity and /api, which is how a
// self-hosted server and the cloud's vault.bitwarden.com both serve them.
func bitwardenURLs(kw Kwargs) (identity, api string) {
	server := strings.TrimRight(kw.opt("server_url"), "/")
	if server == "" {
		server = bitwardenCloud
	}
	identity = strings.TrimRight(kw.opt("identity_url"), "/")
	if identity == "" {
		identity = server + "/identity"
	}
	api = strings.TrimRight(kw.opt("api_url"), "/")
	if api == "" {
		api = server + "/api"
	}
	return identity, api
}

// bitwardenSecretsManagerBackend looks a secret up in Bitwarden Secrets
// Manager and returns its value, or its key or note when secret_field asks
// for one.
func bitwardenSecretsManagerBackend(ctx context.Context, env Env, kw Kwargs) (any, error) {
	tokenText, err := kw.need("access_token")
	if err != nil {
		return nil, err
	}
	secretID, err := kw.need("secret_id")
	if err != nil {
		return nil, err
	}
	secretID = strings.TrimSpace(secretID)
	if !uuidRe.MatchString(secretID) {
		return nil, exc("ValueError", "The secret ID must be a UUID, for example 2863ced6-eba1-48b4-b5c0-afa30104877a")
	}
	field := kw.get("secret_field", "value")
	switch field {
	case "", "value":
		field = "value"
	case "key", "note":
	default:
		return nil, exc("ValueError", "Secret Field must be one of value, key or note, not %s", field)
	}
	token, err := parseBitwardenAccessToken(tokenText)
	if err != nil {
		return nil, err
	}
	identityURL, apiURL := bitwardenURLs(kw)
	// The access token goes in the login's body and the bearer token in
	// every request after it, so a redirect is never followed.
	s, err := newSession(env, httpOpts{cacert: kw.opt("cacert"), noRedirects: true, connectTimeout: secs(30), readTimeout: secs(30)})
	if err != nil {
		return nil, err
	}
	header := http.Header{"Device-Type": {bitwardenDeviceType}, "Accept": {"application/json"}}

	// Log in.
	form := url.Values{"scope": {"api.secrets"}, "client_id": {token.id}, "client_secret": {token.clientSecret}, "grant_type": {"client_credentials"}}
	resp, err := s.do(ctx, "POST", identityURL+"/connect/token", header, form)
	if err != nil {
		return nil, err
	}
	if err := resp.pluginRaiseForStatus(); err != nil {
		return nil, err
	}
	var login struct {
		AccessToken      string `json:"access_token"`
		EncryptedPayload string `json:"encrypted_payload"`
	}
	if err := json.Unmarshal(resp.body, &login); err != nil {
		return nil, exc("JSONDecodeError", "Expecting value: line 1 column 1 (char 0)")
	}
	if login.AccessToken == "" || login.EncryptedPayload == "" {
		return nil, exc("RuntimeError", "The Bitwarden identity server at %s did not answer with a Secrets Manager login", identityURL)
	}
	payload, err := token.key.decryptEncString(login.EncryptedPayload)
	if err != nil {
		return nil, err
	}
	var orgPayload struct {
		EncryptionKey string `json:"encryptionKey"`
	}
	if err := json.Unmarshal(payload, &orgPayload); err != nil {
		return nil, exc("ValueError", "Invalid Bitwarden login payload")
	}
	orgKeyBytes, err := base64.StdEncoding.DecodeString(orgPayload.EncryptionKey)
	if err != nil {
		return nil, exc("ValueError", "Invalid Bitwarden login payload")
	}
	orgKey, err := bitwardenKeyFrom(orgKeyBytes)
	if err != nil {
		return nil, err
	}

	// Read the secret.
	header.Set("Authorization", "Bearer "+login.AccessToken)
	if resp, err = s.do(ctx, "GET", apiURL+"/secrets/"+strings.ToLower(secretID), header, nil); err != nil {
		return nil, err
	}
	if err := resp.pluginRaiseForStatus(); err != nil {
		return nil, err
	}
	var secret map[string]any
	if err := json.Unmarshal(resp.body, &secret); err != nil {
		return nil, exc("JSONDecodeError", "Expecting value: line 1 column 1 (char 0)")
	}
	enc, ok := secret[field].(string)
	if !ok || enc == "" {
		return nil, exc("KeyError", "%s", pyRepr(field))
	}
	plain, err := orgKey.decryptEncString(enc)
	if err != nil {
		return nil, err
	}
	return string(plain), nil
}
