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

// Doppler (https://docs.doppler.com/reference/api). The old application had
// no such plugin. A lookup reads one secret of a project's config with a
// static token as a bearer token:
//
//	GET /v3/configs/config/secret?project=&config=&name=
//
// A service token (dp.st.) is scoped to one config, so it needs no project
// or config: without them Doppler reads the token's own (which its API
// reference does not say, but Doppler does). Every other token (a service
// account's dp.sa., a personal dp.pt., a CLI dp.ct.) reads more than one
// config, and must name the one to read.

const dopplerAPI = "https://api.doppler.com"

// dopplerSecret is the answer to GET /v3/configs/config/secret. computed is
// the value with references to other secrets resolved. Doppler answers a
// secret the config does not have with 200 and every field of the value
// null, visibility included; a secret whose visibility is restricted has a
// null value too, which the API never reveals.
type dopplerSecret struct {
	Name  string `json:"name"`
	Value struct {
		Computed           *string `json:"computed"`
		ComputedVisibility *string `json:"computedVisibility"`
	} `json:"value"`
}

type dopplerClient struct {
	s      *session
	base   string
	header http.Header
}

// newDopplerClient reaches the Doppler API at the credential's url with
// token as a bearer token.
func newDopplerClient(env Env, kw Kwargs, token string) (*dopplerClient, error) {
	// The form fills the default in; a credential made through the API
	// or a collection only has what was sent.
	base := kw.opt("url")
	if base == "" {
		base = dopplerAPI
	}
	// The token goes with every request, so a redirect is never followed.
	s, err := newSession(env, httpOpts{noRedirects: true, connectTimeout: secs(30), readTimeout: secs(30)})
	if err != nil {
		return nil, err
	}
	return &dopplerClient{s: s, base: strings.TrimRight(base, "/"),
		header: http.Header{"Authorization": {"Bearer " + strings.TrimSpace(token)}, "Accept": {"application/json"}}}, nil
}

// dopplerRaiseForStatus is pluginRaiseForStatus, keeping Doppler's reasons
// for turning the request down ({"messages": [...]}): Doppler answers 400
// and 403 for a token that may not do what was asked, and the reason (no
// access to the config, no permission to manage service tokens) is what
// tells the user what to change. As for Vault's login, only that field of
// the answer is shown, and no more than 500 characters of it.
func dopplerRaiseForStatus(resp *response, action string) error {
	err := resp.pluginRaiseForStatus()
	he, ok := err.(*HTTPError)
	if !ok {
		return err
	}
	var body struct {
		Messages []string `json:"messages"`
	}
	if json.Unmarshal(he.body, &body) != nil || len(body.Messages) == 0 {
		return err
	}
	reason := strings.Join(body.Messages, "; ")
	if len(reason) > 500 {
		reason = strings.ToValidUTF8(reason[:500], "") + "..."
	}
	return &HTTPError{StatusCode: he.StatusCode, Msg: fmt.Sprintf("Doppler turned down the request to %s: HTTP %d, %s", action, he.StatusCode, reason), body: he.body, reasoned: true}
}

// dopplerBackend looks a secret up in Doppler.
func dopplerBackend(ctx context.Context, env Env, kw Kwargs) (any, error) {
	for _, k := range []string{"token", "secret"} {
		if _, err := kw.need(k); err != nil {
			return nil, err
		}
	}
	// A null (sent through the API) is no value, not "None".
	token, name := strings.TrimSpace(kw.opt("token")), kw.opt("secret")
	if token == "" {
		return nil, exc("ValueError", "The token must be given")
	}
	// Doppler's secret names are upper-case letters, digits and
	// underscores, so one with spaces names nothing: they are not trimmed.
	if strings.TrimSpace(name) == "" {
		return nil, exc("ValueError", "The secret name must be given")
	}
	project, config := kw.opt("project"), kw.opt("config")
	if (project == "") != (config == "") {
		return nil, exc("ValueError", "The project and the config must be given together")
	}
	if project == "" && !strings.HasPrefix(token, "dp.st.") {
		return nil, exc("ValueError", "The project and the config must be given: only a service token (dp.st.) reads a config of its own")
	}
	c, err := newDopplerClient(env, kw, token)
	if err != nil {
		return nil, err
	}
	q := url.Values{"name": {name}}
	if project != "" {
		q.Set("project", project)
		q.Set("config", config)
	}
	resp, err := c.s.do(ctx, "GET", c.base+"/v3/configs/config/secret?"+q.Encode(), c.header, nil)
	if err != nil {
		return nil, err
	}
	if err := dopplerRaiseForStatus(resp, "read the secret"); err != nil {
		return nil, err
	}
	var sec dopplerSecret
	if err := json.Unmarshal(resp.body, &sec); err != nil {
		return nil, exc("JSONDecodeError", "Expecting value: line 1 column 1 (char 0)")
	}
	if sec.Value.ComputedVisibility == nil {
		return nil, keyError(name)
	}
	if sec.Value.Computed == nil {
		return nil, exc("ValueError", "Doppler does not reveal the value of %s (its visibility is %s)", scimString(name), scimString(*sec.Value.ComputedVisibility))
	}
	return *sec.Value.Computed, nil
}

// Short-lived service tokens. A lookup of the doppler_service_token type
// makes a new read-only service token for one config each time a job's
// credentials are looked up, set to expire, and returns it, for a field of
// another credential (the Doppler type's token, which the job finds in
// DOPPLER_TOKEN). It uses the endpoints Doppler's own CLI uses for
// `doppler configs tokens create --max-age` and `revoke`:
//
//	POST   /v3/configs/config/tokens?project=&config=        {"name", "expire_at" (Unix seconds), "access"}
//	DELETE /v3/configs/config/tokens/token?project=&config=  {"slug"}
//
// Doppler deletes a token when it expires. Nothing revokes it when the job
// ends, so it lives as long as the job may: its timeout, or
// dopplerDefaultTTL for a job without one, unless the lookup's ttl says
// otherwise, plus dopplerExpirySlack: at most dopplerMaxTTL in all.

const (
	dopplerDefaultTTL = 3600
	dopplerMaxTTL     = 30 * 24 * 3600
	// dopplerExpirySlack allows for the time between the lookup and the
	// start of the playbook (pulling the execution environment's image,
	// starting a container group's pod), and for clock drift.
	dopplerExpirySlack = 300
	// dopplerTestTTL is the lifetime of a token a credential test makes:
	// the tested lookup deletes its own straight away, one made for a field
	// of the tested credential expires.
	dopplerTestTTL = 60
)

// dopplerNow is time.Now, replaced by the tests.
var dopplerNow = time.Now

// dopplerServiceTokenBackend makes a short-lived service token.
func dopplerServiceTokenBackend(ctx context.Context, env Env, kw Kwargs) (any, error) {
	for _, k := range []string{"token", "project", "config"} {
		if _, err := kw.need(k); err != nil {
			return nil, err
		}
	}
	// A null (sent through the API) is no value, not "None".
	token, project, config := strings.TrimSpace(kw.opt("token")), kw.opt("project"), kw.opt("config")
	if token == "" {
		return nil, exc("ValueError", "The token must be given")
	}
	if strings.TrimSpace(project) == "" || strings.TrimSpace(config) == "" {
		return nil, exc("ValueError", "The project and the config must be given")
	}
	ttl := int64(dopplerDefaultTTL)
	if env.JobTimeout > 0 {
		ttl = min(env.JobTimeout, dopplerMaxTTL)
	}
	if kw.truthy("ttl") {
		var err error
		if ttl, err = pyInt(kw["ttl"]); err != nil {
			return nil, err
		}
		if ttl <= 0 || ttl > dopplerMaxTTL {
			return nil, exc("ValueError", "The lifetime must be a number of seconds from 1 to %d (30 days)", dopplerMaxTTL)
		}
	}
	// The slack is part of the 30 days, not on top of them.
	name, lifetime := "ascender", min(ttl+dopplerExpirySlack, dopplerMaxTTL)
	if env.JobID != 0 {
		name = fmt.Sprintf("ascender-job-%d", env.JobID)
	}
	if env.Test {
		name, lifetime = "ascender-credential-test", dopplerTestTTL
	}
	c, err := newDopplerClient(env, kw, token)
	if err != nil {
		return nil, err
	}
	q := url.Values{"project": {project}, "config": {config}}.Encode()
	body := map[string]any{"name": name, "expire_at": dopplerNow().Unix() + lifetime, "access": "read"}
	resp, err := c.s.do(ctx, "POST", c.base+"/v3/configs/config/tokens?"+q, c.header, body)
	if err != nil {
		return nil, err
	}
	if err := dopplerRaiseForStatus(resp, "make a service token"); err != nil {
		return nil, err
	}
	var created struct {
		Token struct {
			Key  string `json:"key"`
			Slug string `json:"slug"`
		} `json:"token"`
	}
	if err := json.Unmarshal(resp.body, &created); err != nil {
		return nil, exc("JSONDecodeError", "Expecting value: line 1 column 1 (char 0)")
	}
	if created.Token.Key == "" {
		return nil, exc("ValueError", "Doppler made a service token but did not return it")
	}
	if env.TestDiscard && created.Token.Slug != "" {
		// A test only shows that a token can be made: the one it made is
		// deleted, or expires in a minute when that fails. One made for a
		// field of the tested credential is used by its lookup, and just
		// expires.
		if resp, err := c.s.do(ctx, "DELETE", c.base+"/v3/configs/config/tokens/token?"+q, c.header, map[string]any{"slug": created.Token.Slug}); err == nil {
			_ = resp.pluginRaiseForStatus()
		}
	}
	return created.Token.Key, nil
}
