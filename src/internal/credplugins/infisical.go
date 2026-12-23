package credplugins

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Infisical (https://infisical.com/docs/api-reference). The old application
// had no such plugin. A lookup logs a machine identity in, reads one secret
// of a project's environment with the access token that comes back, and
// revokes that token:
//
//	POST /api/v1/auth/universal-auth/login   {clientId, clientSecret}, or
//	POST /api/v1/auth/jwt-auth/login         {identityId, jwt} to log in as the job
//	GET  /api/v4/secrets/<name>?projectId=&environment=&secretPath=&version=
//	POST /api/v1/auth/token/revoke           {accessToken}
//
// The same requests serve Infisical Cloud, a self-hosted Infisical and a
// licensed one; a sub-organization, which only a licensed one has, is named
// in the login (organizationSlug).
//
// Infisical locks a machine identity's Universal Auth after a few failed
// logins, for everything that logs in as it, so a login is never tried
// twice, and what a lookup cannot do without is checked before it.

// infisicalLabels name the keywords a lookup cannot do without as the
// credential forms label them.
var infisicalLabels = map[string]string{
	"url": "Infisical URL", "client_id": "client ID", "client_secret": "client secret", "identity_id": "identity ID",
	"project_id": "project ID", "environment": "environment", "secret_name": "secret name",
}

// infisicalError is a failure the credential test shows in full, as it
// does Infisical's own reasons. What is written here never quotes a secret.
func infisicalError(format string, a ...any) *Exception {
	msg := fmt.Sprintf(format, a...)
	return &Exception{Class: "ValueError", Msg: msg, Reason: msg}
}

// infisicalNeed checks the keywords a lookup cannot do without: a missing
// one is the KeyError kwargs[name] raised, and one that is empty, null or
// not text (as a field linked to another credential is, in a test of the
// credential form) is named.
func infisicalNeed(kw Kwargs, names ...string) error {
	for _, name := range names {
		v, ok := kw[name]
		if !ok {
			return keyError(name)
		}
		if text, _ := v.(string); strings.TrimSpace(text) == "" {
			return infisicalError("The %s must be given", infisicalLabels[name])
		}
	}
	return nil
}

// infisicalReason is the reason in an answer Infisical turned a request
// down with, {"message": ...}: a string, or for a request that failed
// validation a list of what is wrong with which parameter.
func infisicalReason(body []byte) string {
	var answer struct {
		Message any `json:"message"`
	}
	if json.Unmarshal(body, &answer) != nil {
		return ""
	}
	switch m := answer.Message.(type) {
	case string:
		return m
	case []any:
		var parts []string
		for _, it := range m {
			issue, _ := it.(map[string]any)
			text, _ := issue["message"].(string)
			if text == "" {
				continue
			}
			if path, _ := issue["path"].([]any); len(path) > 0 {
				names := make([]string, len(path))
				for i, p := range path {
					names[i] = PyStr(p)
				}
				text = strings.Join(names, ".") + ": " + text
			}
			parts = append(parts, text)
		}
		return strings.Join(parts, "; ")
	}
	return ""
}

// infisicalRaiseForStatus is pluginRaiseForStatus, keeping Infisical's
// reason for turning the request down: which of the secret, its folder, its
// environment and its project does not exist, what the identity may not do,
// that its login is locked. As for Doppler, only that field of the answer
// is shown, and no more than 500 bytes of it. A redirect, which is not
// followed, is named as one.
func infisicalRaiseForStatus(resp *response, action string) error {
	err := resp.pluginRaiseForStatus()
	he, ok := err.(*HTTPError)
	if !ok {
		return err
	}
	if resp.status < 400 {
		return &HTTPError{StatusCode: he.StatusCode, body: he.body, reasoned: true, Msg: fmt.Sprintf(
			"The request to %s was answered with a redirect (HTTP %d), which is not followed: give the URL Infisical itself answers at", action, he.StatusCode)}
	}
	reason := infisicalReason(he.body)
	if reason == "" {
		return err
	}
	if len(reason) > 500 {
		reason = strings.ToValidUTF8(reason[:500], "") + "..."
	}
	return &HTTPError{StatusCode: he.StatusCode, Msg: fmt.Sprintf("Infisical turned down the request to %s: HTTP %d, %s", action, he.StatusCode, reason), body: he.body, reasoned: true}
}

// infisicalNoRoute reports the 404 of a server that has no such route
// ("Route GET:/api/v4/... not found"), which is not the 404 of a secret,
// folder or project that does not exist.
func infisicalNoRoute(err error) bool {
	he, ok := err.(*HTTPError)
	return ok && he.StatusCode == http.StatusNotFound && strings.HasPrefix(infisicalReason(he.body), "Route GET:")
}

type infisicalClient struct {
	s    *session
	base string
}

// newInfisicalClient reaches the Infisical at the credential's url, where
// its API is under /api. The API's own URL will do as well.
func newInfisicalClient(env Env, kw Kwargs) (*infisicalClient, error) {
	base := strings.TrimRight(strings.TrimSpace(kw.opt("url")), "/")
	// A query or a fragment would take the path of every request with
	// it, and a user name and password have no place in a URL that the
	// errors quote.
	if strings.ContainsAny(base, "?#@") {
		return nil, infisicalError("The Infisical URL must be its address alone, such as https://app.infisical.com")
	}
	if u, err := url.Parse(base); err == nil && strings.HasSuffix(u.Path, "/api") {
		base = strings.TrimSuffix(base, "/api")
	}
	// The client secret and the access token go with the requests, so a
	// redirect is never followed.
	s, err := newSession(env, httpOpts{cacert: kw.opt("cacert"), noRedirects: true, connectTimeout: secs(30), readTimeout: secs(30)})
	if err != nil {
		return nil, err
	}
	return &infisicalClient{s: s, base: base}, nil
}

// call sends one request and decodes Infisical's answer to it into out.
func (c *infisicalClient) call(ctx context.Context, method, path, token string, body any, action string, out any) error {
	header := http.Header{"Accept": {"application/json"}}
	if token != "" {
		header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.s.do(ctx, method, c.base+path, header, body)
	if err != nil {
		return err
	}
	if err := infisicalRaiseForStatus(resp, action); err != nil {
		return err
	}
	if json.Unmarshal(resp.body, out) != nil {
		return c.notInfisical()
	}
	return nil
}

// notInfisical is an answer that is not the API's: outside /api, Infisical
// answers with its web application, and so may whatever else is at the URL.
func (c *infisicalClient) notInfisical() error {
	return infisicalError("%s did not answer as the Infisical API does: check the URL", c.base)
}

// login logs a machine identity in and returns its access token.
func (c *infisicalClient) login(ctx context.Context, path string, credentials map[string]any) (string, error) {
	var answer struct {
		AccessToken string `json:"accessToken"`
	}
	if err := c.call(ctx, "POST", path, "", credentials, "log in", &answer); err != nil {
		return "", err
	}
	if answer.AccessToken == "" {
		return "", c.notInfisical()
	}
	return answer.AccessToken, nil
}

// revoke gives the access token back as soon as the lookup is done with
// it, as the Vault lookups do theirs: left alone it lasts as long as the
// identity's tokens do, 30 days by default. Best effort, and not bound to
// the lookup's context, which may be over.
func (c *infisicalClient) revoke(token string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, _ = c.s.do(ctx, "POST", c.base+"/api/v1/auth/token/revoke", nil, map[string]any{"accessToken": token})
}

// secret reads the value of the secret the keywords name.
func (c *infisicalClient) secret(ctx context.Context, token string, kw Kwargs) (string, error) {
	// Names are sent as given: Infisical's are case-sensitive, and the
	// path may be given with or without its slashes.
	name := kw.opt("secret_name")
	q := url.Values{"projectId": {kw.opt("project_id")}, "environment": {kw.opt("environment")}}
	if path := kw.opt("secret_path"); path != "" {
		q.Set("secretPath", path)
	}
	if version := kw.opt("secret_version"); version != "" {
		q.Set("version", version)
	}
	var answer struct {
		Secret struct {
			Value  *string `json:"secretValue"`
			Hidden bool    `json:"secretValueHidden"`
		} `json:"secret"`
	}
	err := c.call(ctx, "GET", "/api/v4/secrets/"+url.PathEscape(name)+"?"+q.Encode(), token, nil, "read the secret", &answer)
	if infisicalNoRoute(err) {
		// An Infisical from before September 2025 has no v4. Its v3
		// names the project a workspace, and resolves references to
		// other secrets and imported folders only when asked to, which
		// v4 does unasked.
		q.Del("projectId")
		q.Set("workspaceId", kw.opt("project_id"))
		q.Set("expandSecretReferences", "true")
		q.Set("include_imports", "true")
		err = c.call(ctx, "GET", "/api/v3/secrets/raw/"+url.PathEscape(name)+"?"+q.Encode(), token, nil, "read the secret", &answer)
	}
	if err != nil {
		return "", err
	}
	// Infisical marks a value it left out, with a placeholder in its
	// place, which is not the secret.
	if answer.Secret.Hidden {
		return "", infisicalError("Infisical hid the value of %s: the identity may not read the values of the secrets there", scimString(name))
	}
	if answer.Secret.Value == nil {
		return "", c.notInfisical()
	}
	return *answer.Secret.Value, nil
}

// infisicalLookup logs in at loginPath with the credentials and looks the
// secret up. What it cannot do without is checked before the login, and
// the url has no default.
func infisicalLookup(ctx context.Context, env Env, kw Kwargs, loginPath string, credentials map[string]any) (any, error) {
	if err := infisicalNeed(kw, "url", "project_id", "environment", "secret_name"); err != nil {
		return nil, err
	}
	// "." and ".." would be steps in the path of the read, not a name.
	if name := kw.opt("secret_name"); name == "." || name == ".." {
		return nil, infisicalError("%s is not the name of a secret", name)
	}
	slug, text := kw["organization_slug"].(string)
	if !text && kw["organization_slug"] != nil {
		return nil, infisicalError("The sub-organization slug must be text")
	}
	if slug = strings.TrimSpace(slug); slug != "" {
		credentials["organizationSlug"] = slug
	}
	c, err := newInfisicalClient(env, kw)
	if err != nil {
		return nil, err
	}
	token, err := c.login(ctx, loginPath, credentials)
	if err != nil {
		return nil, err
	}
	defer c.revoke(token)
	return c.secret(ctx, token, kw)
}

// infisicalBackend looks a secret up in Infisical as a machine identity,
// by its Universal Auth client ID and client secret.
func infisicalBackend(ctx context.Context, env Env, kw Kwargs) (any, error) {
	if err := infisicalNeed(kw, "client_id", "client_secret"); err != nil {
		return nil, err
	}
	return infisicalLookup(ctx, env, kw, "/api/v1/auth/universal-auth/login",
		map[string]any{"clientId": strings.TrimSpace(kw.opt("client_id")), "clientSecret": strings.TrimSpace(kw.opt("client_secret"))})
}

// infisicalOIDCBackend looks a secret up in Infisical as the job: it logs
// in to the machine identity's JWT Auth with the token the platform signed
// for the job, so the credential stores no secret.
func infisicalOIDCBackend(ctx context.Context, env Env, kw Kwargs) (any, error) {
	if !kw.truthy(TokenField) {
		return nil, exc("ValueError", "No workload identity token was issued for this lookup")
	}
	if err := infisicalNeed(kw, "identity_id"); err != nil {
		return nil, err
	}
	return infisicalLookup(ctx, env, kw, "/api/v1/auth/jwt-auth/login",
		map[string]any{"identityId": strings.TrimSpace(kw.opt("identity_id")), "jwt": kw[TokenField]})
}
