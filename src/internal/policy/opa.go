package policy

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// opaResult is what an OPA rule must return.
type opaResult struct {
	Allowed    bool
	Violations []string
}

// opaClient is an HTTP client for one configuration.
type opaClient struct {
	cfg  OPAConfig
	http *http.Client
	base string
}

func newOPAClient(cfg OPAConfig) (*opaClient, error) {
	if cfg.Host == "" {
		return nil, errors.New("OPA_HOST is not set.")
	}
	if cfg.AuthType == "Certificate" {
		if !cfg.SSL {
			return nil, errors.New("OPA_AUTH_TYPE=Certificate requires OPA_SSL to be enabled.")
		}
		var missing []string
		if cfg.ClientCert == "" {
			missing = append(missing, "OPA_AUTH_CLIENT_CERT")
		}
		if cfg.ClientKey == "" {
			missing = append(missing, "OPA_AUTH_CLIENT_KEY")
		}
		if len(missing) > 0 {
			return nil, fmt.Errorf("Certificate authentication needs %s.", strings.Join(missing, " and "))
		}
	}
	if cfg.AuthType == "Token" && cfg.Token == "" {
		return nil, errors.New("Token authentication needs OPA_AUTH_TOKEN.")
	}
	timeout := time.Duration(cfg.Timeout * float64(time.Second))
	if timeout <= 0 {
		timeout = 1500 * time.Millisecond
	}
	tr := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: timeout}).DialContext,
		TLSHandshakeTimeout: timeout,
	}
	scheme := "http"
	if cfg.SSL {
		scheme = "https"
		tc := &tls.Config{MinVersion: tls.VersionTLS12}
		if cfg.CACert != "" {
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM([]byte(cfg.CACert)) {
				return nil, errors.New("OPA_AUTH_CA_CERT holds no PEM certificate.")
			}
			tc.RootCAs = pool
		}
		if cfg.AuthType == "Certificate" {
			pair, err := tls.X509KeyPair([]byte(cfg.ClientCert), []byte(cfg.ClientKey))
			if err != nil {
				return nil, fmt.Errorf("The client certificate and key do not load: %v", err)
			}
			tc.Certificates = []tls.Certificate{pair}
		}
		tr.TLSClientConfig = tc
	}
	port := cfg.Port
	if port == 0 {
		port = 8181
	}
	return &opaClient{
		cfg:  cfg,
		http: &http.Client{Transport: tr, Timeout: timeout},
		base: scheme + "://" + net.JoinHostPort(cfg.Host, strconv.FormatInt(port, 10)) + "/v1/data/",
	}, nil
}

func (c *opaClient) close() { c.http.CloseIdleConnections() }

// query asks OPA for the rule at path (package/rule; dots read as
// slashes), retrying connection failures and timeouts.
func (c *opaClient) query(ctx context.Context, path string, input map[string]any) (*opaResult, error) {
	body, err := json.Marshal(map[string]any{"input": input})
	if err != nil {
		return nil, err
	}
	url := c.base + strings.ReplaceAll(strings.Trim(path, "/"), ".", "/")
	var lastErr error
	for attempt := int64(0); attempt <= c.cfg.Retries; attempt++ {
		res, retry, err := c.once(ctx, url, body)
		if err == nil {
			return res, nil
		}
		lastErr = err
		if !retry || ctx.Err() != nil {
			break
		}
	}
	return nil, lastErr
}

func (c *opaClient) once(ctx context.Context, url string, body []byte) (*opaResult, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range c.cfg.Headers {
		req.Header.Set(k, v)
	}
	if c.cfg.AuthType == "Token" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.Token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, true, fmt.Errorf("Call to OPA failed: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, true, fmt.Errorf("Call to OPA failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		var e struct{ Code, Message string }
		if json.Unmarshal(raw, &e) == nil && (e.Code != "" || e.Message != "") {
			return nil, resp.StatusCode >= 500, fmt.Errorf("Call to OPA failed. Code: %s, Message: %s", e.Code, e.Message)
		}
		return nil, resp.StatusCode >= 500, fmt.Errorf("Call to OPA failed: HTTP %d", resp.StatusCode)
	}
	var doc struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, false, fmt.Errorf("OPA returned invalid JSON: %v", err)
	}
	if len(doc.Result) == 0 || string(doc.Result) == "null" {
		return nil, false, errors.New(`Call to OPA did not return a "result" property. The path refers to an undefined document.`)
	}
	var r struct {
		Allowed    *bool  `json:"allowed"`
		Violations *[]any `json:"violations"`
	}
	if err := json.Unmarshal(doc.Result, &r); err != nil || r.Allowed == nil || r.Violations == nil {
		return nil, false, errors.New(`OPA policy returned invalid result: it must be an object with "allowed" (true or false) and "violations" (a list of strings).`)
	}
	out := &opaResult{Allowed: *r.Allowed}
	for _, v := range *r.Violations {
		s, ok := v.(string)
		if !ok {
			return nil, false, errors.New(`OPA policy returned invalid result: "violations" must be a list of strings.`)
		}
		out.Violations = append(out.Violations, s)
	}
	return out, false, nil
}

// TestOPA checks the connection: OPA's health endpoint, then, when a path
// is given, a query of it with an empty input.
func TestOPA(ctx context.Context, cfg OPAConfig, path string) error {
	c, err := newOPAClient(cfg)
	if err != nil {
		return err
	}
	defer c.close()
	health := strings.TrimSuffix(c.base, "v1/data/") + "health"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, health, nil)
	if err != nil {
		return err
	}
	for k, v := range cfg.Headers {
		req.Header.Set(k, v)
	}
	if cfg.AuthType == "Token" {
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("Could not reach the OPA server: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("The OPA server's health check answered HTTP %d.", resp.StatusCode)
	}
	if path == "" {
		return nil
	}
	_, err = c.query(ctx, path, map[string]any{})
	return err
}
