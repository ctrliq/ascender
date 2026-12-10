package api

import (
	"context"
	"crypto/x509"
	"fmt"
	"strings"
	"time"

	"github.com/ctrliq/ascender/internal/extlog"
)

// Validation of the external logging TLS settings (LOG_AGGREGATOR_TLS, its
// CA bundle, client certificate and client key). No message quotes a
// certificate or the key.

// validateTLSCertificates is validate_tls_certificates: one or more PEM
// X.509 certificates, each of which parses. With loadableKeys
// (validate_tls_client_certificates) every certificate's public key must
// also use an algorithm the TLS library can load, as a client chain's
// must.
func validateTLSCertificates(value string, loadableKeys bool) string {
	msg := "Must be one or more PEM-encoded X.509 certificates."
	if loadableKeys {
		msg = "Must be one or more PEM-encoded X.509 certificates whose public keys can be loaded."
	}
	if validateCertificateSetting(value) != "" {
		return msg
	}
	certs, err := extlog.ParseCertificates(value)
	if err != nil {
		return msg
	}
	if loadableKeys {
		for _, c := range certs {
			if c.PublicKeyAlgorithm == x509.UnknownPublicKeyAlgorithm {
				return msg
			}
		}
	}
	return ""
}

// validateUnencryptedPrivateKey is validate_unencrypted_private_key: one
// PEM private key without a passphrase. validate_pem's own errors quote
// the start of the value, which here is the secret, so they are replaced.
func validateUnencryptedPrivateKey(value string) string {
	objs, err := validatePEM(value, 1, 1)
	if err != nil {
		return "Must be one PEM-encoded private key."
	}
	for _, o := range objs {
		if o.typ == "CERTIFICATE" {
			return "Must be one PEM-encoded private key."
		}
	}
	for _, o := range objs {
		if o.keyEnc {
			return "The private key must not be encrypted with a passphrase."
		}
	}
	return ""
}

// tlsDateCheckKeys are the settings a save of which can put a certificate
// into use, so only such a save checks the certificates' dates.
var tlsDateCheckKeys = map[string]bool{
	"LOG_AGGREGATOR_ENABLED": true, "LOG_AGGREGATOR_PROTOCOL": true, "LOG_AGGREGATOR_TLS": true, "LOG_AGGREGATOR_VERIFY_CERT": true,
	"LOG_AGGREGATOR_TLS_CA_CERTIFICATE": true, "LOG_AGGREGATOR_TLS_CLIENT_CERTIFICATE": true, "LOG_AGGREGATOR_TLS_CLIENT_KEY": true,
}

// loggingTLSSaveErrors checks the TLS settings a save would leave in
// place, when it changes any LOG_AGGREGATOR_* value. A save that changes
// none (an LDAP screen saved through /settings/all/, or a PUT re-sending
// the stored values) is never refused for the stored state, and the
// certificates' dates are checked only when the save changes one of
// tlsDateCheckKeys. A key left unchanged arrives as $encrypted$ and is
// not in attrs, so the stored (decrypted) key stands in.
func (s *Server) loggingTLSSaveErrors(ctx context.Context, attrs map[string]any) []string {
	stored := func(k string) any { v, _ := s.Settings.Get(ctx, k); return v }
	changed, dates := false, false
	for k, v := range attrs {
		if strings.HasPrefix(k, "LOG_AGGREGATOR_") && !settingEqual(v, stored(k)) {
			changed = true
			dates = dates || tlsDateCheckKeys[k]
		}
	}
	if !changed {
		return nil
	}
	return loggingTLSErrors(func(k string) any {
		if v, ok := attrs[k]; ok {
			return v
		}
		return stored(k)
	}, dates, time.Now())
}

// loggingTLSErrors is what is wrong with the TLS settings get returns.
// checkDates adds the certificates' validity at now, while TLS is in use
// (logging enabled, TLS on, tcp or relp).
func loggingTLSErrors(get func(string) any, checkDates bool, now time.Time) []string {
	str := func(k string) string { v, _ := get(k).(string); return v }
	protocol := str("LOG_AGGREGATOR_PROTOCOL")
	inUse := pyTruthy(get("LOG_AGGREGATOR_ENABLED")) && pyTruthy(get("LOG_AGGREGATOR_TLS")) && (protocol == "tcp" || protocol == "relp")
	certificate, key := str("LOG_AGGREGATOR_TLS_CLIENT_CERTIFICATE"), str("LOG_AGGREGATOR_TLS_CLIENT_KEY")
	if (certificate != "") != (key != "") {
		return []string{"LOG_AGGREGATOR_TLS_CLIENT_CERTIFICATE and LOG_AGGREGATOR_TLS_CLIENT_KEY must be set together."}
	}
	var errs []string
	if certificate != "" {
		if _, err := extlog.ClientCertificate(certificate, key); err != nil {
			errs = append(errs, err.Error()+".")
			if strings.Contains(err.Error(), "cannot be loaded") {
				return errs
			}
		}
	}
	if !checkDates || !inUse {
		return errs
	}
	names := []string{"LOG_AGGREGATOR_TLS_CA_CERTIFICATE", "LOG_AGGREGATOR_TLS_CLIENT_CERTIFICATE"}
	if !pyTruthy(get("LOG_AGGREGATOR_VERIFY_CERT")) {
		names = names[1:] // with verification off the CA is never read
	}
	for _, name := range names {
		text := str(name)
		if text == "" {
			continue
		}
		certs, err := extlog.ParseCertificates(text)
		if err != nil {
			errs = append(errs, name+" cannot be loaded.")
			continue
		}
		for _, c := range certs {
			if now.Before(c.NotBefore) || now.After(c.NotAfter) {
				errs = append(errs, fmt.Sprintf("%s: the certificate %s is not valid now: it is valid from %s to %s.",
					name, c.Subject.String(), pyUTCTime(c.NotBefore), pyUTCTime(c.NotAfter)))
			}
		}
	}
	return errs
}

// pyUTCTime is str() of an aware UTC datetime.
func pyUTCTime(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05+00:00") }
