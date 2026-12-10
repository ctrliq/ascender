package extlog

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"testing"
	"time"
)

// Certificates for the TLS tests: a CA, and server and client certificates
// it signs, as PEM text.

type testCA struct {
	Cert *x509.Certificate
	key  *ecdsa.PrivateKey
	PEM  string // the CA certificate
}

// testLeaf is an issued certificate and its key.
type testLeaf struct {
	CertPEM, KeyPEM string
	Cert            *x509.Certificate
}

func (l testLeaf) TLS(t testing.TB) tls.Certificate {
	t.Helper()
	c, err := tls.X509KeyPair([]byte(l.CertPEM), []byte(l.KeyPEM))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// pkiOptions shape an issued certificate. Zero times mean valid from an
// hour ago for a day.
type pkiOptions struct {
	DNS                 []string
	IPs                 []net.IP
	Client              bool
	NotBefore, NotAfter time.Time
}

func signTestCert(t testing.TB, tmpl, parent *x509.Certificate, signer *ecdsa.PrivateKey) (*x509.Certificate, *ecdsa.PrivateKey, []byte) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if tmpl.SerialNumber, err = rand.Int(rand.Reader, big.NewInt(1<<62)); err != nil {
		t.Fatal(err)
	}
	if parent == nil {
		parent, signer = tmpl, k
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &k.PublicKey, signer)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return c, k, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// newTestCA is a self-signed CA named cn.
func newTestCA(t testing.TB, cn string) *testCA {
	t.Helper()
	c, k, p := signTestCert(t, &x509.Certificate{Subject: pkix.Name{CommonName: cn}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}, nil, nil)
	return &testCA{Cert: c, key: k, PEM: string(p)}
}

// Issue signs a certificate named cn.
func (ca *testCA) Issue(t testing.TB, cn string, o pkiOptions) testLeaf {
	t.Helper()
	if o.NotBefore.IsZero() {
		o.NotBefore = time.Now().Add(-time.Hour)
	}
	if o.NotAfter.IsZero() {
		o.NotAfter = time.Now().Add(24 * time.Hour)
	}
	usage := x509.ExtKeyUsageServerAuth
	if o.Client {
		usage = x509.ExtKeyUsageClientAuth
	}
	c, k, p := signTestCert(t, &x509.Certificate{Subject: pkix.Name{CommonName: cn}, DNSNames: o.DNS, IPAddresses: o.IPs, NotBefore: o.NotBefore, NotAfter: o.NotAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage}}, ca.Cert, ca.key)
	kder, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return testLeaf{CertPEM: string(p), KeyPEM: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder})), Cert: c}
}
