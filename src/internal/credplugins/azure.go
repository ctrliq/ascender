package credplugins

import (
	"context"
	"net/http"
	"net/url"
	"strings"
)

// azureAuthorityHosts are the Entra ID hosts of each cloud.
var azureAuthorityHosts = map[string]string{
	"AzureChinaCloud":   "login.chinacloudapi.cn",
	"AzureGermanCloud":  "login.microsoftonline.de",
	"AzureCloud":        "login.microsoftonline.com",
	"AzureUSGovernment": "login.microsoftonline.us",
}

const azureKeyVaultAPIVersion = "2025-07-01"

// azureKeyVaultBackend is azure_keyvault_backend: SecretClient.get_secret
// with a ClientSecretCredential, or with a ManagedIdentityCredential, the
// controller's own Azure identity, when the credential has no client secret
// and an administrator allowed that.
func azureKeyVaultBackend(ctx context.Context, env Env, kw Kwargs) (any, error) {
	if !kw.truthy("secret") {
		// Checked here so that every caller of the backend is covered: a
		// lookup any user can create must not borrow the controller's
		// identity unless an administrator allowed it.
		if !env.AllowAzureManagedIdentity {
			return nil, exc("ManagedIdentityNotAllowed", "Client Secret is empty and AZURE_KEYVAULT_ALLOW_MANAGED_IDENTITY is off, so this lookup may not use "+
				"the controller's Azure identity. Supply a Client ID, Client Secret and Tenant ID, or have a system administrator enable the setting.")
		}
		return azureManagedIdentityLookup(ctx, env, kw)
	}
	var missing []string
	if !kw.truthy("client") {
		missing = append(missing, "Client ID")
	}
	if !kw.truthy("tenant") {
		missing = append(missing, "Tenant ID")
	}
	if len(missing) > 0 {
		return nil, exc("ClientSecretAuthIncomplete", "%s must be set when a Client Secret is provided.", strings.Join(missing, " and "))
	}
	tenant, client, secret := PyStr(kw["tenant"]), PyStr(kw["client"]), PyStr(kw["secret"])
	authority, ok := azureAuthorityHosts[kw.get("cloud_name", "AzureCloud")]
	if !ok {
		authority = azureAuthorityHosts["AzureCloud"]
	}
	if strings.Trim(tenant, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-.") != "" {
		return nil, exc("ValueError", "Invalid tenant ID provided. You can locate your tenant ID by following the instructions here: https://learn.microsoft.com/partner-center/find-ids-and-domain-names")
	}
	token := func(ctx context.Context, s *session, scope, challengeTenant string) (string, error) {
		if challengeTenant != "" && !strings.EqualFold(challengeTenant, tenant) && !strings.HasSuffix(strings.ToLower(challengeTenant), "adfs") && tenant != "adfs" {
			return "", exc("ClientAuthenticationError", "The current credential is not configured to acquire tokens for tenant %s.", challengeTenant)
		}
		form := url.Values{"client_id": {client}, "client_secret": {secret}, "grant_type": {"client_credentials"}, "scope": {scope}}
		return azureToken(ctx, s, "https://"+authority+"/"+tenant, form)
	}
	return azureGetSecret(ctx, env, kw, token)
}

// azureTokenFunc gets a token for the scope a vault's challenge named.
type azureTokenFunc func(ctx context.Context, s *session, scope, challengeTenant string) (string, error)

// azureGetSecret is SecretClient.get_secret: the first request goes without
// a token, for the vault to say which tenant and resource to get one for.
func azureGetSecret(ctx context.Context, env Env, kw Kwargs, token azureTokenFunc) (any, error) {
	vault := strings.TrimRight(kw.get("url", ""), "/")
	if vault == "" {
		return nil, keyError("url")
	}
	name, err := kw.need("secret_field")
	if err != nil {
		return nil, err
	}
	version := kw.get("secret_version", "")
	reqURL := vault + "/secrets/" + quote(name, "") + "/" + quote(version, "") + "?api-version=" + azureKeyVaultAPIVersion
	if u, err := url.Parse(vault); err != nil || u.Scheme != "https" {
		return nil, exc("ServiceRequestError", "Bearer token authentication is not permitted for non-TLS protected (non-https) URLs.")
	}
	s, err := newSession(env, timeouts(300, 300))
	if err != nil {
		return nil, azureTransportError(err)
	}
	h := http.Header{"Accept": {"application/json"}}
	resp, err := s.do(ctx, "GET", reqURL, h, nil)
	if err != nil {
		return nil, azureTransportError(err)
	}
	if resp.status == http.StatusUnauthorized {
		scope, challengeTenant, ok := azureChallenge(resp.header.Get("WWW-Authenticate"))
		if ok {
			su, _ := url.Parse(scope)
			if su == nil || su.Host == "" {
				return nil, exc("ValueError", "The challenge contains invalid scope '%s'.", scope)
			}
			// The token goes to the vault URL, which the user chose: only
			// for a resource the vault's own domain belongs to.
			vu, _ := url.Parse(reqURL)
			if !strings.HasSuffix(strings.ToLower(vu.Host), "."+strings.ToLower(su.Host)) {
				return nil, exc("ValueError", "The challenge resource '%s' does not match the requested domain. Pass `verify_challenge_resource=False` to your client's constructor to disable this verification. See https://aka.ms/azsdk/blog/vault-uri for more information.", su.Host)
			}
			tok, err := token(ctx, s, scope, challengeTenant)
			if err != nil {
				return nil, err
			}
			h.Set("Authorization", "Bearer "+tok)
			if resp, err = s.do(ctx, "GET", reqURL, h, nil); err != nil {
				return nil, azureTransportError(err)
			}
		}
	}
	switch {
	case resp.status >= 200 && resp.status < 300:
	case resp.status == http.StatusUnauthorized:
		return nil, &Exception{Class: "ClientAuthenticationError", Msg: "Operation returned an invalid status '" + resp.reason + "'", azureStatus: resp.status}
	case resp.status == http.StatusNotFound:
		return nil, &Exception{Class: "ResourceNotFoundError", Msg: azureErrorMessage(resp), azureStatus: resp.status}
	case resp.status == http.StatusConflict:
		return nil, &Exception{Class: "ResourceExistsError", Msg: azureErrorMessage(resp), azureStatus: resp.status}
	case resp.status == http.StatusNotModified:
		return nil, &Exception{Class: "ResourceNotModifiedError", Msg: azureErrorMessage(resp), azureStatus: resp.status}
	default:
		return nil, &Exception{Class: "HttpResponseError", Msg: azureErrorMessage(resp), azureStatus: resp.status}
	}
	j, err := resp.json()
	if err != nil {
		return nil, exc("DecodeError", "JSON is invalid")
	}
	if m, ok := j.(map[string]any); ok {
		return m["value"], nil
	}
	return nil, nil
}

func azureErrorMessage(resp *response) string {
	var j map[string]any
	if v, err := decodeJSON(resp.body); err == nil {
		j, _ = v.(map[string]any)
	}
	if e, ok := j["error"].(map[string]any); ok {
		return "(" + PyStr(e["code"]) + ") " + PyStr(e["message"])
	}
	return "Operation returned an invalid status '" + resp.reason + "'"
}

// azureChallenge reads a Bearer challenge: the scope to ask for and the
// tenant in the authorization URI.
func azureChallenge(header string) (scope, tenant string, ok bool) {
	h := strings.TrimSpace(header)
	if !strings.HasPrefix(strings.ToLower(h), "bearer ") {
		return "", "", false
	}
	params := map[string]string{}
	for _, part := range strings.FieldsFunc(h[len("bearer "):], func(r rune) bool { return r == ',' || r == ' ' }) {
		if k, v, found := strings.Cut(part, "="); found {
			params[strings.ToLower(k)] = strings.Trim(v, `"`)
		}
	}
	auth := params["authorization"]
	if auth == "" {
		auth = params["authorization_uri"]
	}
	if auth == "" {
		return "", "", false
	}
	if u, err := url.Parse(auth); err == nil {
		segs := strings.Split(strings.Trim(u.Path, "/"), "/")
		tenant = segs[len(segs)-1]
	}
	scope = params["scope"]
	if scope == "" {
		scope = params["resource"]
		if scope == "" {
			return "", "", false
		}
		scope += "/.default"
	}
	return scope, tenant, true
}

// azureToken is ConfidentialClientApplication.acquire_token_for_client
// through MSAL, with a client secret or a client assertion in form: the
// authority's OpenID configuration names the token endpoint.
func azureToken(ctx context.Context, s *session, base string, form url.Values) (string, error) {
	authErr := func(msg string) error { return exc("ClientAuthenticationError", "%s", msg) }
	resp, err := s.do(ctx, "GET", base+"/v2.0/.well-known/openid-configuration", nil, nil)
	if err != nil {
		return "", azureTransportError(err)
	}
	cfg, err := resp.json()
	if err != nil || resp.status != 200 {
		return "", authErr("Unable to get authority configuration for " + base + ".")
	}
	endpoint, _ := cfg.(map[string]any)["token_endpoint"].(string)
	if endpoint == "" {
		return "", authErr("Unable to get authority configuration for " + base + ".")
	}
	if resp, err = s.do(ctx, "POST", endpoint, nil, form); err != nil {
		return "", azureTransportError(err)
	}
	tok, err := resp.json()
	m, _ := tok.(map[string]any)
	if at, ok := m["access_token"].(string); err == nil && ok && at != "" {
		return at, nil
	}
	msg := "Authentication failed"
	if d, ok := m["error_description"].(string); ok {
		msg = "Authentication failed: " + d
	}
	return "", authErr(msg)
}

// azureTransportError renames a requests exception to azure-core's.
func azureTransportError(err error) error {
	e, ok := err.(*Exception)
	if !ok {
		return err
	}
	switch e.Class {
	case "ConnectionError", "ConnectTimeout", "SSLError", "ProxyError", "InvalidURL", "MissingSchema", "InvalidSchema":
		return &Exception{Class: "ServiceRequestError", Msg: e.Msg}
	case "ReadTimeout", "ChunkedEncodingError":
		return &Exception{Class: "ServiceResponseError", Msg: e.Msg}
	}
	return err
}
