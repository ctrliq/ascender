package extlog

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

// TLS for the tcp and relp outputs (LOG_AGGREGATOR_TLS). https takes TLS
// from the URL's scheme and udp ignores the setting. Both outputs treat
// the settings alike: with LOG_AGGREGATOR_VERIFY_CERT on, the aggregator's
// certificate must chain to the CA bundle (the system trust store when it
// is blank) and name LOG_AGGREGATOR_HOST in its subjectAltName; with it
// off, nothing is checked. The client certificate is optional for both.

// UsesTLS reports whether records travel over TLS because of
// LOG_AGGREGATOR_TLS.
func (c Config) UsesTLS() bool {
	return c.TLS && (c.Protocol == "tcp" || c.Protocol == "relp")
}

// TLSConfig is the client configuration of the tcp and relp outputs. The
// error never quotes a certificate or the key.
func (c Config) TLSConfig() (*tls.Config, error) {
	return clientTLSConfig(c.Host, c.VerifyCert, c.TLSCACertificate, c.TLSClientCertificate, c.TLSClientKey)
}

func (t transport) tlsConfig() (*tls.Config, error) {
	return clientTLSConfig(t.Host, t.VerifyCert, t.TLSCACertificate, t.TLSClientCertificate, t.TLSClientKey)
}

func (t transport) usesTLS() bool {
	return t.TLS && (t.Protocol == "tcp" || t.Protocol == "relp")
}

func clientTLSConfig(host string, verify bool, ca, certificate, key string) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, InsecureSkipVerify: !verify}
	if strings.TrimSpace(ca) != "" {
		certs, err := ParseCertificates(ca)
		if err != nil {
			return nil, fmt.Errorf("LOG_AGGREGATOR_TLS_CA_CERTIFICATE cannot be loaded: %w", err)
		}
		pool := x509.NewCertPool()
		for _, c := range certs {
			pool.AddCert(c)
		}
		cfg.RootCAs = pool
	}
	hasCert, hasKey := strings.TrimSpace(certificate) != "", strings.TrimSpace(key) != ""
	if hasCert != hasKey {
		return nil, errors.New("LOG_AGGREGATOR_TLS_CLIENT_CERTIFICATE and LOG_AGGREGATOR_TLS_CLIENT_KEY must be set together")
	}
	if hasCert {
		pair, err := ClientCertificate(certificate, key)
		if err != nil {
			return nil, err
		}
		cfg.Certificates = []tls.Certificate{pair}
	}
	return cfg, nil
}

// ParseCertificates reads one or more PEM certificates. Text without
// BEGIN/END lines is read as one base64 certificate, the leniency
// validate_certificate has. Every block must be a certificate that parses,
// and nothing else may be there: pem.Decode on its own skips a block it
// cannot read, which would drop that certificate without a word.
func ParseCertificates(text string) ([]*x509.Certificate, error) {
	text = strings.TrimSpace(text)
	if !strings.Contains(text, "BEGIN ") {
		text = "-----BEGIN CERTIFICATE-----\n" + text
	}
	if !strings.Contains(text, "END ") {
		text += "\n-----END CERTIFICATE-----"
	}
	var out []*x509.Certificate
	rest := []byte(text)
	for {
		rest = bytes.TrimLeft(rest, " \t\r\n")
		if len(rest) == 0 {
			break
		}
		n := len(out) + 1
		if !bytes.HasPrefix(rest, []byte("-----BEGIN ")) {
			return nil, fmt.Errorf("block %d: not PEM", n)
		}
		// Decode only this block, up to the end of its END line.
		end := bytes.Index(rest, []byte("-----END "))
		if end < 0 {
			return nil, fmt.Errorf("block %d: no END line", n)
		}
		if nl := bytes.IndexByte(rest[end:], '\n'); nl >= 0 {
			end += nl + 1
		} else {
			end = len(rest)
		}
		b, left := pem.Decode(rest[:end])
		if b == nil || len(bytes.TrimSpace(left)) > 0 {
			return nil, fmt.Errorf("block %d cannot be read", n)
		}
		if b.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("block %d is not a certificate", n)
		}
		c, err := x509.ParseCertificate(b.Bytes)
		if err != nil {
			return nil, fmt.Errorf("certificate %d: %w", n, err)
		}
		out = append(out, c)
		rest = rest[end:]
	}
	if len(out) == 0 {
		return nil, errors.New("no certificate")
	}
	return out, nil
}

// ClientCertificate is the client certificate chain and its key. The key
// must match the chain's first certificate.
func ClientCertificate(certificate, key string) (tls.Certificate, error) {
	unloadable := errors.New("LOG_AGGREGATOR_TLS_CLIENT_CERTIFICATE or LOG_AGGREGATOR_TLS_CLIENT_KEY cannot be loaded")
	certs, err := ParseCertificates(certificate)
	if err != nil {
		return tls.Certificate{}, unloadable
	}
	var chain []byte
	for _, c := range certs {
		chain = append(chain, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})...)
	}
	pair, err := tls.X509KeyPair(chain, []byte(strings.TrimSpace(key)+"\n"))
	if err != nil {
		if strings.Contains(err.Error(), "does not match") {
			return tls.Certificate{}, errors.New("LOG_AGGREGATOR_TLS_CLIENT_KEY does not match LOG_AGGREGATOR_TLS_CLIENT_CERTIFICATE")
		}
		return tls.Certificate{}, unloadable
	}
	return pair, nil
}

// handshake wraps conn in a TLS client session and completes the
// handshake within timeout.
func handshake(ctx context.Context, conn net.Conn, cfg *tls.Config, timeout time.Duration) (*tls.Conn, error) {
	tc := tls.Client(conn, cfg)
	hctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := tc.HandshakeContext(hctx); err != nil {
		conn.Close()
		return nil, err
	}
	return tc, nil
}

// refusalWait is how long a new session waits for the aggregator to turn
// the client away after the handshake.
const refusalWait = 500 * time.Millisecond

// afterHandshake waits up to wait for the aggregator to turn the client
// away once the handshake is done, and returns nil when nothing arrives in
// time. With TLS 1.3 the client's handshake completes before the server
// has checked the client certificate: a refusal arrives only as an alert
// afterwards, and the client's first writes still succeed, so records
// written meanwhile would count as sent and be lost.
func afterHandshake(tc *tls.Conn, wait time.Duration) error {
	_ = tc.SetReadDeadline(time.Now().Add(wait))
	defer tc.SetReadDeadline(time.Time{})
	var b [1]byte
	_, err := tc.Read(b[:])
	var ne net.Error
	switch {
	case err == nil, errors.As(err, &ne) && ne.Timeout():
		return nil
	case errors.Is(err, io.EOF):
		return errors.New("the aggregator closed the connection right after the handshake")
	}
	return err
}

// ProbeTLS opens the session the output would, with the same CA, client
// certificate and checks, and reports why it failed (nil when it worked).
// A short read after the handshake catches a TLS 1.3 server that refuses
// the client certificate only then, or closes the session at once. The
// whole probe, name lookup included, ends within deadline.
func (c Config) ProbeTLS(ctx context.Context, deadline time.Duration) error {
	cfg, err := c.TLSConfig()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(c.Host, strconv.FormatInt(c.Port, 10)))
	if err != nil {
		return probeError(ctx, deadline, err)
	}
	tc := tls.Client(conn, cfg)
	defer tc.Close()
	if err := tc.HandshakeContext(ctx); err != nil {
		return probeError(ctx, deadline, err)
	}
	wait := refusalWait
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) < wait {
		wait = time.Until(dl)
	}
	return afterHandshake(tc, wait)
}

func probeError(ctx context.Context, deadline time.Duration, err error) error {
	if ctx.Err() == context.DeadlineExceeded {
		return fmt.Errorf("no answer within %v", deadline)
	}
	return err
}
