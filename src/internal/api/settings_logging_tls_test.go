package api

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

func TestValidateTLSCertificates(t *testing.T) {
	ca := newTestCA(t, "zz ca")
	leaf := ca.Issue(t, "a", pkiOptions{Client: true})
	bare := strings.Join(strings.Split(strings.TrimSpace(ca.PEM), "\n")[1:len(strings.Split(strings.TrimSpace(ca.PEM), "\n"))-1], "\n")
	for _, ok := range []string{ca.PEM, ca.PEM + leaf.CertPEM, bare} {
		if msg := validateTLSCertificates(ok, true); msg != "" {
			t.Errorf("%q: %s", ok[:20], msg)
		}
	}
	// A block pem.Decode would skip (four dashes pass the PEM framing
	// check) must not drop a certificate silently.
	skipped := ca.PEM + "----BEGIN CERTIFICATE----\nAAAA\n----END CERTIFICATE----\n"
	for _, bad := range []string{"zz", ca.PEM + leaf.KeyPEM, "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n", skipped} {
		if msg := validateTLSCertificates(bad, false); msg != "Must be one or more PEM-encoded X.509 certificates." {
			t.Errorf("%q: %q", bad, msg)
		}
		if msg := validateTLSCertificates(bad, true); msg != "Must be one or more PEM-encoded X.509 certificates whose public keys can be loaded." {
			t.Errorf("%q: %q", bad, msg)
		}
	}
}

func TestValidateUnencryptedPrivateKey(t *testing.T) {
	leaf := newTestCA(t, "zz ca").Issue(t, "a", pkiOptions{Client: true})
	if msg := validateUnencryptedPrivateKey(leaf.KeyPEM); msg != "" {
		t.Error(msg)
	}
	encrypted := "-----BEGIN ENCRYPTED PRIVATE KEY-----\nMIIBvTBXBgkqhkiG9w0BBQ0wSjApBgkqhkiG9w0BBQwwHAQI\n-----END ENCRYPTED PRIVATE KEY-----\n"
	if msg := validateUnencryptedPrivateKey(encrypted); msg != "The private key must not be encrypted with a passphrase." {
		t.Error(msg)
	}
	// validate_pem's errors would quote the start of the value: the secret.
	for _, bad := range []string{"secret-ish text", leaf.CertPEM, leaf.KeyPEM + leaf.KeyPEM} {
		if msg := validateUnencryptedPrivateKey(bad); msg != "Must be one PEM-encoded private key." {
			t.Errorf("%q", msg)
		}
	}
}

func TestLoggingTLSErrors(t *testing.T) {
	ca := newTestCA(t, "zz ca")
	a, b := ca.Issue(t, "a", pkiOptions{Client: true}), ca.Issue(t, "b", pkiOptions{Client: true})
	expired := ca.Issue(t, "old", pkiOptions{Client: true, NotBefore: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), NotAfter: time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)})
	base := map[string]any{"LOG_AGGREGATOR_ENABLED": true, "LOG_AGGREGATOR_TLS": true, "LOG_AGGREGATOR_PROTOCOL": "relp", "LOG_AGGREGATOR_VERIFY_CERT": true}
	check := func(name string, over map[string]any, dates bool, want ...string) {
		t.Helper()
		v := map[string]any{}
		for k, x := range base {
			v[k] = x
		}
		for k, x := range over {
			v[k] = x
		}
		got := loggingTLSErrors(func(k string) any { return v[k] }, dates, time.Now())
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("%s: got %q, want %q", name, got, want)
		}
	}
	check("nothing set", nil, true)
	// RELP over TLS needs no client certificate in this implementation.
	check("relp without client certificate", map[string]any{"LOG_AGGREGATOR_TLS_CA_CERTIFICATE": ca.PEM}, true)
	check("cert without key", map[string]any{"LOG_AGGREGATOR_TLS_CLIENT_CERTIFICATE": a.CertPEM}, true,
		"LOG_AGGREGATOR_TLS_CLIENT_CERTIFICATE and LOG_AGGREGATOR_TLS_CLIENT_KEY must be set together.")
	check("key without cert", map[string]any{"LOG_AGGREGATOR_TLS_CLIENT_KEY": a.KeyPEM}, false,
		"LOG_AGGREGATOR_TLS_CLIENT_CERTIFICATE and LOG_AGGREGATOR_TLS_CLIENT_KEY must be set together.")
	check("matching pair", map[string]any{"LOG_AGGREGATOR_TLS_CLIENT_CERTIFICATE": a.CertPEM, "LOG_AGGREGATOR_TLS_CLIENT_KEY": a.KeyPEM}, true)
	check("mismatch", map[string]any{"LOG_AGGREGATOR_TLS_CLIENT_CERTIFICATE": a.CertPEM, "LOG_AGGREGATOR_TLS_CLIENT_KEY": b.KeyPEM}, false,
		"LOG_AGGREGATOR_TLS_CLIENT_KEY does not match LOG_AGGREGATOR_TLS_CLIENT_CERTIFICATE.")
	old := "LOG_AGGREGATOR_TLS_CLIENT_CERTIFICATE: the certificate CN=old is not valid now: it is valid from 2020-01-01 00:00:00+00:00 to 2021-01-01 00:00:00+00:00."
	pair := map[string]any{"LOG_AGGREGATOR_TLS_CLIENT_CERTIFICATE": expired.CertPEM, "LOG_AGGREGATOR_TLS_CLIENT_KEY": expired.KeyPEM}
	check("expired, dates checked", pair, true, old)
	check("expired, dates not checked", pair, false)
	pair["LOG_AGGREGATOR_TLS"] = false
	check("expired, TLS off", pair, true)
	// With verification off, the CA is never read, so its dates do not
	// matter; the client certificate's still do.
	expiredCA := ca.Issue(t, "oldca", pkiOptions{NotBefore: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), NotAfter: time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)})
	check("expired CA, verify on", map[string]any{"LOG_AGGREGATOR_TLS_CA_CERTIFICATE": expiredCA.CertPEM}, true,
		"LOG_AGGREGATOR_TLS_CA_CERTIFICATE: the certificate CN=oldca is not valid now: it is valid from 2020-01-01 00:00:00+00:00 to 2021-01-01 00:00:00+00:00.")
	check("expired CA, verify off", map[string]any{"LOG_AGGREGATOR_TLS_CA_CERTIFICATE": expiredCA.CertPEM, "LOG_AGGREGATOR_VERIFY_CERT": false}, true)
}

// keepSettings puts back, when the test ends, the system-wide values the
// database held for keys before it (cleanSettings removes them).
func (d *dbServer) keepSettings(keys ...string) {
	ctx := context.Background()
	kept := map[string]any{}
	for _, k := range keys {
		if d.Settings.IsOverridden(ctx, k) {
			v, _ := d.Settings.Get(ctx, k)
			kept[k] = v
		}
	}
	d.t.Cleanup(func() {
		for k, v := range kept {
			if err := d.Settings.Set(ctx, k, v); err != nil {
				d.t.Errorf("restore %s: %v", k, err)
			}
		}
	})
}

var loggingTLSKeys = append([]string{"LOG_AGGREGATOR_TLS", "LOG_AGGREGATOR_TLS_CA_CERTIFICATE", "LOG_AGGREGATOR_TLS_CLIENT_CERTIFICATE", "LOG_AGGREGATOR_TLS_CLIENT_KEY",
	"LOG_AGGREGATOR_VERIFY_CERT", "AUTH_LDAP_USER_SEARCH"}, loggingKeys...)

// Saving the TLS settings: the key is stored encrypted and shown as
// $encrypted$, an unchanged key still counts for the pair check, and the
// checks also run through /settings/changed/ and /settings/all/, where a
// save that changes no logging setting is never refused for the stored
// ones.
func TestSettingsLoggingTLSSave(t *testing.T) {
	d := newDBServer(t, "zz-settings-logtls")
	d.keepSettings(loggingTLSKeys...)
	d.cleanSettings(loggingTLSKeys...)
	ca := newTestCA(t, "zz ca")
	a, b := ca.Issue(t, "a", pkiOptions{Client: true}), ca.Issue(t, "b", pkiOptions{Client: true})
	status, body := d.do("PATCH", "/api/v2/settings/logging/", map[string]any{"LOG_AGGREGATOR_TLS": true, "LOG_AGGREGATOR_TLS_CA_CERTIFICATE": ca.PEM,
		"LOG_AGGREGATOR_TLS_CLIENT_CERTIFICATE": a.CertPEM, "LOG_AGGREGATOR_TLS_CLIENT_KEY": a.KeyPEM})
	d.expect(status, body, 200, "")
	var got map[string]any
	_ = json.Unmarshal([]byte(body), &got)
	if got["LOG_AGGREGATOR_TLS_CLIENT_KEY"] != "$encrypted$" || got["LOG_AGGREGATOR_TLS"] != true {
		t.Errorf("after save: %v %v", got["LOG_AGGREGATOR_TLS_CLIENT_KEY"], got["LOG_AGGREGATOR_TLS"])
	}
	var raw string
	if err := d.DB.Pool.QueryRow(context.Background(), `SELECT value FROM conf_setting WHERE key = 'LOG_AGGREGATOR_TLS_CLIENT_KEY' AND user_id IS NULL`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(raw, "$encrypted$") || strings.Contains(raw, "PRIVATE KEY") {
		t.Errorf("stored key %.40s", raw)
	}
	if d.Settings.String(context.Background(), "LOG_AGGREGATOR_TLS_CLIENT_KEY") != strings.TrimSpace(a.KeyPEM) {
		t.Error("the key does not decrypt to what was saved")
	}
	// The key comes back as $encrypted$; the stored one is compared with
	// the new certificate.
	status, body = d.do("PATCH", "/api/v2/settings/logging/", map[string]any{"LOG_AGGREGATOR_TLS_CLIENT_CERTIFICATE": b.CertPEM, "LOG_AGGREGATOR_TLS_CLIENT_KEY": "$encrypted$"})
	d.expect(status, body, 400, `{"__all__":["LOG_AGGREGATOR_TLS_CLIENT_KEY does not match LOG_AGGREGATOR_TLS_CLIENT_CERTIFICATE."]}`)
	status, body = d.do("PATCH", "/api/v2/settings/logging/", map[string]any{"LOG_AGGREGATOR_TLS_CLIENT_KEY": ""})
	d.expect(status, body, 400, `{"__all__":["LOG_AGGREGATOR_TLS_CLIENT_CERTIFICATE and LOG_AGGREGATOR_TLS_CLIENT_KEY must be set together."]}`)
	status, body = d.do("PATCH", "/api/v2/settings/logging/", map[string]any{"LOG_AGGREGATOR_TLS_CLIENT_KEY": "zz secret"})
	d.expect(status, body, 400, `{"LOG_AGGREGATOR_TLS_CLIENT_KEY":["Must be one PEM-encoded private key."]}`)
	status, body = d.do("PATCH", "/api/v2/settings/logging/", map[string]any{"LOG_AGGREGATOR_TLS_CA_CERTIFICATE": "zz"})
	d.expect(status, body, 400, `{"LOG_AGGREGATOR_TLS_CA_CERTIFICATE":["Must be one or more PEM-encoded X.509 certificates."]}`)
	status, body = d.do("PATCH", "/api/v2/settings/changed/", map[string]any{"LOG_AGGREGATOR_TLS_CLIENT_CERTIFICATE": b.CertPEM})
	d.expect(status, body, 400, `{"__all__":["LOG_AGGREGATOR_TLS_CLIENT_KEY does not match LOG_AGGREGATOR_TLS_CLIENT_CERTIFICATE."]}`)

	// An expired client certificate in use, stored another way: a save of
	// another category's setting through /settings/all/ still goes.
	expired := ca.Issue(t, "old", pkiOptions{Client: true, NotBefore: time.Now().Add(-48 * time.Hour), NotAfter: time.Now().Add(-24 * time.Hour)})
	ctx := context.Background()
	for k, v := range map[string]any{"LOG_AGGREGATOR_TLS_CLIENT_CERTIFICATE": expired.CertPEM, "LOG_AGGREGATOR_TLS_CLIENT_KEY": expired.KeyPEM, "LOG_AGGREGATOR_HOST": "127.0.0.1",
		"LOG_AGGREGATOR_PORT": 1, "LOG_AGGREGATOR_PROTOCOL": "tcp", "LOG_AGGREGATOR_TYPE": "other", "LOG_AGGREGATOR_ENABLED": true} {
		if err := d.Settings.Set(ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}
	status, body = d.do("PATCH", "/api/v2/settings/all/", map[string]any{"AUTH_LDAP_USER_SEARCH": []any{}})
	d.expect(status, body, 200, "")
	// One that changes how TLS is used checks the dates.
	status, body = d.do("PATCH", "/api/v2/settings/logging/", map[string]any{"LOG_AGGREGATOR_PROTOCOL": "relp"})
	if status != 400 || !strings.Contains(body, "LOG_AGGREGATOR_TLS_CLIENT_CERTIFICATE: the certificate CN=old is not valid now") {
		t.Fatalf("expired certificate: %d %s", status, body)
	}
	// Turning external logging off is not blocked by it.
	status, body = d.do("PATCH", "/api/v2/settings/logging/", map[string]any{"LOG_AGGREGATOR_ENABLED": false})
	d.expect(status, body, 200, "")
}

// With TLS on, the logging test opens a TLS session as the output would,
// and reports stored TLS settings the output cannot use.
func TestSettingsLoggingTestTLS(t *testing.T) {
	d := newDBServer(t, "zz-settings-logtest-tls")
	d.keepSettings(loggingTLSKeys...)
	d.cleanSettings(loggingTLSKeys...)
	spool := t.TempDir() // removed after the shipper closes
	useShipper(t)
	ca := newTestCA(t, "zz ca")
	leaf := ca.Issue(t, "aggregator", pkiOptions{IPs: []net.IP{net.ParseIP("127.0.0.1")}})
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{leaf.TLS(t)}})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_ = c.(*tls.Conn).Handshake()
				time.Sleep(time.Second)
			}()
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	status, body := d.do("PATCH", "/api/v2/settings/logging/", map[string]any{"LOG_AGGREGATOR_MAX_DISK_USAGE_PATH": spool, "LOG_AGGREGATOR_HOST": "127.0.0.1",
		"LOG_AGGREGATOR_PORT": port, "LOG_AGGREGATOR_PROTOCOL": "tcp", "LOG_AGGREGATOR_TYPE": "other", "LOG_AGGREGATOR_ENABLED": true,
		"LOG_AGGREGATOR_TLS": true, "LOG_AGGREGATOR_TLS_CA_CERTIFICATE": ca.PEM})
	d.expect(status, body, 200, "")
	status, body = d.do("POST", "/api/v2/settings/logging/test/", map[string]any{})
	d.expect(status, body, 202, "")

	other := newTestCA(t, "zz other")
	status, body = d.do("PATCH", "/api/v2/settings/logging/", map[string]any{"LOG_AGGREGATOR_TLS_CA_CERTIFICATE": other.PEM})
	d.expect(status, body, 200, "")
	status, body = d.do("POST", "/api/v2/settings/logging/test/", map[string]any{})
	if prefix := fmt.Sprintf(`{"error":"TLS handshake with 127.0.0.1 %d failed: `, port); status != 400 || !strings.HasPrefix(body, prefix) {
		t.Fatalf("untrusted: %d %s", status, body)
	}
	// Verification off accepts it.
	status, body = d.do("PATCH", "/api/v2/settings/logging/", map[string]any{"LOG_AGGREGATOR_VERIFY_CERT": false})
	d.expect(status, body, 200, "")
	status, body = d.do("POST", "/api/v2/settings/logging/test/", map[string]any{})
	d.expect(status, body, 202, "")

	// A client certificate without its key, stored past the API.
	client := ca.Issue(t, "ascender", pkiOptions{Client: true})
	if err := d.Settings.Set(context.Background(), "LOG_AGGREGATOR_TLS_CLIENT_CERTIFICATE", client.CertPEM); err != nil {
		t.Fatal(err)
	}
	status, body = d.do("POST", "/api/v2/settings/logging/test/", map[string]any{})
	d.expect(status, body, 400, `{"error":"External logging is stopped: LOG_AGGREGATOR_TLS_CLIENT_CERTIFICATE and LOG_AGGREGATOR_TLS_CLIENT_KEY must be set together"}`)
}
