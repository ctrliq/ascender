package policy

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func opaServer(t *testing.T, h http.HandlerFunc) OPAConfig {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	host, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	p, _ := strconv.ParseInt(port, 10, 64)
	return OPAConfig{Host: host, Port: p, Timeout: 2, Retries: 1, AuthType: "Token", Token: "tok", Headers: map[string]string{"X-Extra": "1"}}
}

func TestOPAQuery(t *testing.T) {
	cfg := opaServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("X-Extra") != "1" {
			t.Errorf("headers: %v", r.Header)
		}
		var body struct{ Input map[string]any }
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch r.URL.Path {
		case "/v1/data/aap/allow/response":
			if body.Input["name"] != "deploy" {
				t.Errorf("input: %v", body.Input)
			}
			_, _ = w.Write([]byte(`{"result":{"allowed":false,"violations":["no limit"]}}`))
		case "/v1/data/aap/ok":
			_, _ = w.Write([]byte(`{"result":{"allowed":true,"violations":[]}}`))
		case "/v1/data/aap/bad":
			_, _ = w.Write([]byte(`{"result":{"violations":[]}}`))
		case "/v1/data/aap/noviolations":
			_, _ = w.Write([]byte(`{"result":{"allowed":true}}`))
		case "/v1/data/aap/nullviolations":
			_, _ = w.Write([]byte(`{"result":{"allowed":true,"violations":null}}`))
		case "/v1/data/aap/missing":
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":"invalid_parameter","message":"bad path"}`))
		}
	})
	c, err := newOPAClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	in := map[string]any{"name": "deploy"}
	res, err := c.query(ctx, "aap.allow/response", in)
	if err != nil || res.Allowed || len(res.Violations) != 1 || res.Violations[0] != "no limit" {
		t.Fatalf("denied: %+v %v", res, err)
	}
	if res, err := c.query(ctx, "aap/ok", in); err != nil || !res.Allowed {
		t.Fatalf("allowed: %+v %v", res, err)
	}
	if _, err := c.query(ctx, "aap/bad", in); err == nil || !strings.Contains(err.Error(), "invalid result") {
		t.Fatalf("bad result: %v", err)
	}
	for _, p := range []string{"aap/noviolations", "aap/nullviolations"} {
		if _, err := c.query(ctx, p, in); err == nil || !strings.Contains(err.Error(), "invalid result") {
			t.Fatalf("%s: %v", p, err)
		}
	}
	if _, err := c.query(ctx, "aap/missing", in); err == nil || !strings.Contains(err.Error(), "undefined document") {
		t.Fatalf("missing result: %v", err)
	}
	if _, err := c.query(ctx, "other", in); err == nil || !strings.Contains(err.Error(), "bad path") {
		t.Fatalf("error body: %v", err)
	}
}

// A server error is retried whether or not it carries OPA's error body.
func TestOPARetriesServerErrors(t *testing.T) {
	calls := 0
	cfg := opaServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"code":"internal_error","message":"busy"}`))
			return
		}
		_, _ = w.Write([]byte(`{"result":{"allowed":true,"violations":[]}}`))
	})
	c, err := newOPAClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if res, err := c.query(context.Background(), "aap/ok", map[string]any{}); err != nil || !res.Allowed || calls != 2 {
		t.Fatalf("got %+v %v after %d calls", res, err, calls)
	}
}

func TestOPAConfigChecks(t *testing.T) {
	for _, cfg := range []OPAConfig{
		{},
		{Host: "opa", AuthType: "Certificate"},
		{Host: "opa", AuthType: "Certificate", SSL: true},
		{Host: "opa", AuthType: "Token"},
		{Host: "opa", SSL: true, CACert: "not pem"},
	} {
		if _, err := newOPAClient(cfg); err == nil {
			t.Errorf("%+v accepted", cfg)
		}
	}
}

func TestOPAUnreachable(t *testing.T) {
	c, err := newOPAClient(OPAConfig{Host: "127.0.0.1", Port: 1, Timeout: 0.5, Retries: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.query(context.Background(), "x/y", map[string]any{}); err == nil || !strings.Contains(err.Error(), "Call to OPA failed") {
		t.Fatalf("unreachable: %v", err)
	}
}

func TestValidateSetting(t *testing.T) {
	if _, err := ValidateSetting("POLICY_MODE", "sometimes"); err == nil {
		t.Error("bad choice accepted")
	}
	if v, err := ValidateSetting("OPA_PORT", float64(8282)); err != nil || v != int64(8282) {
		t.Errorf("port: %v %v", v, err)
	}
	if _, err := ValidateSetting("OPA_PORT", 1.5); err == nil {
		t.Error("fractional port accepted")
	}
	if _, err := ValidateSetting("OPA_HOST", "https://opa"); err == nil {
		t.Error("scheme accepted")
	}
	if _, err := ValidateSetting("OPA_DEFAULT_QUERY_PATH", "/aap/x"); err == nil {
		t.Error("leading slash accepted")
	}
	if _, err := ValidateSetting("OPA_AUTH_CUSTOM_HEADERS", map[string]any{"a": 1.0}); err == nil {
		t.Error("non-string header accepted")
	}
}
