package credplugins

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// azureManagedIdentityRetries is retry_total=1: the SDK's default of five
// retries with backoff holds an API worker for several seconds per credential
// test on a host with no identity, and one retry still rides out a transient
// error from the identity endpoint.
const azureManagedIdentityRetries = 1

// azureIdentityAttemptTimeout bounds one request to the identity endpoint,
// from connecting to the end of the body: an endpoint that accepts the
// connection and then stalls must not hold a lookup, and an API worker with
// it, for longer. It is a variable for the tests.
var azureIdentityAttemptTimeout = 10 * time.Second

// azureManagedIdentityLookup is _managed_identity_lookup: the lookup as the
// controller's Azure identity, ManagedIdentityCredential. The credential's
// Client ID, when set, selects a user-assigned identity.
//
// Every failure gets a message of Ascender's own: Azure's error text and
// response bodies can describe the controller's identity, and they would end
// up in a job's traceback, which users read. The class names the cause,
// because the credential test shows only that.
func azureManagedIdentityLookup(ctx context.Context, env Env, kw Kwargs) (any, error) {
	clientID := kw.opt("client")
	identity := "the default identity of the environment"
	if clientID != "" {
		identity = "identity " + clientID
	}
	source, err := azureManagedIdentity(env, clientID)
	if err != nil {
		return nil, err
	}
	// The vault URL is the user's, and so is the resource its challenge
	// names: the controller's identity gets a token only for Key Vault,
	// which is all the setting allows, never for another resource whose
	// domain the URL happens to belong to.
	token := func(ctx context.Context, s *session, scope, challengeTenant string) (string, error) {
		if !azureKeyVaultScope(scope) {
			return "", exc("ManagedIdentityLookupError", "Azure Key Vault lookup as %s failed: the vault asked for a token for %s, which is not Azure Key Vault.", identity, scope)
		}
		return source(ctx, s, scope, challengeTenant)
	}
	v, err := azureGetSecret(ctx, env, kw, token)
	if err == nil {
		return v, nil
	}
	e, ok := err.(*Exception)
	if !ok {
		return nil, err
	}
	switch {
	case strings.HasPrefix(e.Class, "ManagedIdentity"):
		return nil, e
	case e.Class == "CredentialUnavailableError":
		return nil, exc("ManagedIdentityUnavailable", "No Workload Identity or Managed Identity is available here. "+
			"Provide a Client ID, Client Secret and Tenant ID, or run with an Azure identity configured.")
	case e.Class == "ClientAuthenticationError":
		return nil, exc("ManagedIdentityAuthenticationFailed", "Could not authenticate to Azure Key Vault as %s.", identity)
	case e.azureStatus == http.StatusForbidden:
		return nil, exc("ManagedIdentityAccessDenied", "Azure Key Vault denied access to %s. Grant it access to the secret, or set the Client ID of an identity that has it.", identity)
	case e.azureStatus != 0:
		return nil, exc("ManagedIdentityLookupError", "Azure Key Vault lookup as %s failed: HTTP %d", identity, e.azureStatus)
	case e.Class == "ServiceRequestError" || e.Class == "ServiceResponseError" || e.Class == "DecodeError":
		return nil, exc("ManagedIdentityLookupError", "Azure Key Vault lookup as %s failed: %s", identity, e.Class)
	}
	// What is not an AzureError (a KeyError for a missing metadata field,
	// the ValueError of a challenge for another domain) carries no Azure
	// text and passes through, as it did.
	return nil, e
}

// azureKeyVaultResources are the Key Vault resources of the clouds in
// azureAuthorityHosts.
var azureKeyVaultResources = map[string]bool{
	"vault.azure.net":         true,
	"vault.azure.cn":          true,
	"vault.usgovcloudapi.net": true,
	"vault.microsoftazure.de": true,
}

// azureKeyVaultScope reports whether scope, from a vault's challenge, is
// Key Vault's own: https://vault.azure.net/.default and its sovereign
// cloud counterparts.
func azureKeyVaultScope(scope string) bool {
	u, err := url.Parse(scope)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	return azureKeyVaultResources[strings.ToLower(u.Host)] && (u.Path == "/.default" || u.Path == "//.default")
}

// azureManagedIdentity picks the identity source as ManagedIdentityCredential
// does, from the environment the lookup runs in: App Service (and Container
// Apps), Workload Identity, or the instance metadata service. Service Fabric,
// Azure Arc, Azure Machine Learning and Cloud Shell identities are not
// supported.
func azureManagedIdentity(env Env, clientID string) (azureTokenFunc, error) {
	unsupported := func(kind string) azureTokenFunc {
		return func(context.Context, *session, string, string) (string, error) {
			return "", exc("ManagedIdentityUnavailable", "This host offers an %s managed identity, which Ascender does not support. Provide a Client ID, Client Secret and Tenant ID instead.", kind)
		}
	}
	unavailable := func(context.Context, *session, string, string) (string, error) {
		return "", exc("CredentialUnavailableError", "No managed identity endpoint found.")
	}
	switch {
	case env.getenv("IDENTITY_ENDPOINT") != "":
		switch {
		case env.getenv("IDENTITY_HEADER") != "" && env.getenv("IDENTITY_SERVER_THUMBPRINT") != "":
			return unsupported("Azure Service Fabric"), nil
		case env.getenv("IDENTITY_HEADER") != "":
			endpoint, header := env.getenv("IDENTITY_ENDPOINT"), http.Header{"X-Identity-Header": {env.getenv("IDENTITY_HEADER")}}
			return func(ctx context.Context, _ *session, scope, _ string) (string, error) {
				return azureIdentityEndpointToken(ctx, endpoint, "2019-08-01", header, scope, clientID)
			}, nil
		case env.getenv("IMDS_ENDPOINT") != "":
			return unsupported("Azure Arc"), nil
		}
		return unavailable, nil
	case env.getenv("MSI_ENDPOINT") != "" && env.getenv("MSI_SECRET") != "":
		return unsupported("Azure Machine Learning"), nil
	case env.getenv("MSI_ENDPOINT") != "":
		return unsupported("Azure Cloud Shell"), nil
	case env.getenv("AZURE_AUTHORITY_HOST") != "" && env.getenv("AZURE_TENANT_ID") != "" && env.getenv("AZURE_FEDERATED_TOKEN_FILE") != "":
		return azureWorkloadIdentity(env, clientID)
	}
	endpoint := strings.Trim(env.getenv("AZURE_POD_IDENTITY_AUTHORITY_HOST"), "/")
	if endpoint == "" {
		endpoint = "http://169.254.169.254"
	}
	endpoint += "/metadata/identity/oauth2/token"
	return func(ctx context.Context, _ *session, scope, _ string) (string, error) {
		return azureIdentityEndpointToken(ctx, endpoint, "2018-02-01", http.Header{"Metadata": {"true"}}, scope, clientID)
	}, nil
}

// azureWorkloadIdentity is WorkloadIdentityCredential: the projected
// service account token the AKS webhook mounts, exchanged at Entra ID for
// one of the identity federated to that service account. Without a Client
// ID it is the one the webhook named in AZURE_CLIENT_ID, from the service
// account's annotation.
func azureWorkloadIdentity(env Env, clientID string) (azureTokenFunc, error) {
	if clientID == "" {
		clientID = env.getenv("AZURE_CLIENT_ID")
	}
	if clientID == "" {
		return nil, exc("ManagedIdentityUnavailable", "Workload Identity is configured but no Client ID is known. Set the Client ID of the identity to use.")
	}
	authority := strings.TrimRight(env.getenv("AZURE_AUTHORITY_HOST"), "/")
	switch {
	case strings.HasPrefix(authority, "http://"):
		return nil, exc("ValueError", "'%s' is an invalid authority. The value must be a TLS protected (https) URL.", authority)
	case !strings.HasPrefix(authority, "https://"):
		authority = "https://" + authority
	}
	tenant, tokenFile := env.getenv("AZURE_TENANT_ID"), env.getenv("AZURE_FEDERATED_TOKEN_FILE")
	return func(ctx context.Context, s *session, scope, challengeTenant string) (string, error) {
		if challengeTenant != "" && !strings.EqualFold(challengeTenant, tenant) && !strings.HasSuffix(strings.ToLower(challengeTenant), "adfs") && tenant != "adfs" {
			return "", exc("ClientAuthenticationError", "The current credential is not configured to acquire tokens for tenant %s.", challengeTenant)
		}
		assertion, err := os.ReadFile(tokenFile)
		if err != nil {
			return "", exc("ManagedIdentityUnavailable", "The Workload Identity token file could not be read.")
		}
		form := url.Values{"client_id": {clientID}, "client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"},
			"client_assertion": {string(assertion)}, "grant_type": {"client_credentials"}, "scope": {scope}}
		return azureToken(ctx, s, authority+"/"+tenant, form)
	}, nil
}

// azureIdentityEndpointToken asks the host's identity endpoint (the
// instance metadata service, or App Service's) for a token for the
// resource of scope, as MSAL's ManagedIdentityClient does. Any failure is
// CredentialUnavailableError, as ImdsCredential and AppServiceCredential
// raise it.
func azureIdentityEndpointToken(ctx context.Context, endpoint, apiVersion string, header http.Header, scope, clientID string) (string, error) {
	unavailable := exc("CredentialUnavailableError", "ManagedIdentityCredential authentication unavailable.")
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return "", unavailable
	}
	q := u.Query()
	q.Set("api-version", apiVersion)
	q.Set("resource", strings.TrimSuffix(scope, "/.default"))
	if clientID != "" {
		q.Set("client_id", clientID)
	}
	u.RawQuery = q.Encode()
	// The endpoint is the controller's own, never a user's: no proxy, past
	// the metadata guard. Nor a redirect: the identity header goes nowhere
	// else.
	s, err := directSession(2, azureIdentityAttemptTimeout.Seconds())
	if err != nil {
		return "", unavailable
	}
	s.hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	var resp *response
	for attempt := 0; ; attempt++ {
		actx, cancel := context.WithTimeout(ctx, azureIdentityAttemptTimeout)
		resp, err = s.do(actx, "GET", u.String(), header, nil)
		cancel()
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		retry := err != nil || resp.status == http.StatusNotFound || resp.status == http.StatusGone || resp.status == http.StatusTooManyRequests || resp.status >= 500
		if !retry || attempt >= azureManagedIdentityRetries {
			break
		}
	}
	if err != nil {
		return "", unavailable
	}
	j, err := resp.json()
	m, _ := j.(map[string]any)
	if at, ok := m["access_token"].(string); err == nil && resp.status == http.StatusOK && ok && at != "" {
		return at, nil
	}
	return "", unavailable
}
