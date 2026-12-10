package extlog

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

// tlsServer listens with TLS on 127.0.0.1 and hands each connection to
// serve once its handshake is done.
func tlsServer(t *testing.T, cfg *tls.Config, serve func(*tls.Conn)) (host string, port int64) {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				tc := c.(*tls.Conn)
				_ = tc.SetDeadline(time.Now().Add(10 * time.Second))
				if tc.Handshake() != nil {
					return
				}
				serve(tc)
			}()
		}
	}()
	h, p, _ := net.SplitHostPort(ln.Addr().String())
	n, _ := strconv.ParseInt(p, 10, 64)
	return h, n
}

// lineServer keeps the first line each connection carries.
func lineServer(got chan<- string) func(*tls.Conn) {
	return func(c *tls.Conn) {
		line, err := bufio.NewReader(c).ReadString('\n')
		if err == nil {
			got <- strings.TrimSuffix(line, "\n")
		}
	}
}

// relpServer answers every RELP command with 200 OK and keeps the data
// of syslog commands.
func relpServer(got chan<- string) func(*tls.Conn) {
	return func(c *tls.Conn) {
		r := bufio.NewReader(c)
		for {
			txnr, err1 := readRELPToken(r)
			cmd, err2 := readRELPToken(r)
			if err1 != nil || err2 != nil {
				return
			}
			var lenTok []byte
			for {
				b, err := r.ReadByte()
				if err != nil {
					return
				}
				if b == ' ' || b == '\n' {
					break
				}
				lenTok = append(lenTok, b)
			}
			n, _ := strconv.Atoi(string(lenTok))
			data := make([]byte, n)
			if _, err := io.ReadFull(r, data); err != nil {
				return
			}
			if n > 0 {
				_, _ = r.ReadByte() // the trailing LF
			}
			if cmd == "close" {
				return
			}
			if cmd == "syslog" {
				got <- string(data)
			}
			_, _ = c.Write([]byte(txnr + " rsp 6 200 OK\n"))
		}
	}
}

func serverTLS(t *testing.T, leaf testLeaf) *tls.Config {
	return &tls.Config{Certificates: []tls.Certificate{leaf.TLS(t)}}
}

func recv(t *testing.T, got <-chan string) string {
	t.Helper()
	select {
	case s := <-got:
		return s
	case <-time.After(5 * time.Second):
		t.Fatal("nothing received")
	}
	return ""
}

func tlsConfig(host string, port int64, protocol string, ca string) Config {
	return Config{Protocol: protocol, Host: host, Port: port, Timeout: 5 * time.Second, TLS: true, VerifyCert: true, TLSCACertificate: ca}
}

// TCP and RELP records travel over TLS, verified against the CA bundle
// and the host name.
func TestSendTLS(t *testing.T) {
	ca := newTestCA(t, "zz ca")
	leaf := ca.Issue(t, "aggregator", pkiOptions{IPs: []net.IP{net.ParseIP("127.0.0.1")}, DNS: []string{"localhost"}})
	for _, protocol := range []string{"tcp", "relp"} {
		t.Run(protocol, func(t *testing.T) {
			got := make(chan string, 4)
			serve := lineServer(got)
			if protocol == "relp" {
				serve = relpServer(got)
			}
			host, port := tlsServer(t, serverTLS(t, leaf), serve)
			if err := sendOnce(tlsConfig(host, port, protocol, ca.PEM), `{"a": 1}`); err != nil {
				t.Fatal(err)
			}
			if s := recv(t, got); s != `{"a": 1}` {
				t.Errorf("received %q", s)
			}
			// localhost is in the certificate too.
			if err := sendOnce(tlsConfig("localhost", port, protocol, ca.PEM), `{"b": 2}`); err != nil {
				t.Fatal(err)
			}
			recv(t, got)
		})
	}
}

// With verification on, a certificate from another CA, or one that does
// not name the host, is refused; with it off, both are accepted.
func TestSendTLSVerification(t *testing.T) {
	ca, other := newTestCA(t, "zz ca"), newTestCA(t, "zz other")
	wrongName := ca.Issue(t, "wrongname", pkiOptions{DNS: []string{"wrongname"}})
	untrusted := other.Issue(t, "aggregator", pkiOptions{IPs: []net.IP{net.ParseIP("127.0.0.1")}})
	for _, protocol := range []string{"tcp", "relp"} {
		for name, leaf := range map[string]testLeaf{"wrongname": wrongName, "untrusted": untrusted} {
			t.Run(protocol+"-"+name, func(t *testing.T) {
				got := make(chan string, 4)
				serve := lineServer(got)
				if protocol == "relp" {
					serve = relpServer(got)
				}
				host, port := tlsServer(t, serverTLS(t, leaf), serve)
				cfg := tlsConfig(host, port, protocol, ca.PEM)
				err := sendOnce(cfg, "{}")
				if err == nil || !strings.Contains(err.Error(), "certificate") {
					t.Fatalf("verification on: %v", err)
				}
				cfg.VerifyCert = false
				if err := sendOnce(cfg, `{"c": 3}`); err != nil {
					t.Fatalf("verification off: %v", err)
				}
				recv(t, got)
			})
		}
	}
}

// A blank CA bundle means the system trust store, which does not trust a
// private CA.
func TestSendTLSSystemTrust(t *testing.T) {
	ca := newTestCA(t, "zz ca")
	leaf := ca.Issue(t, "aggregator", pkiOptions{IPs: []net.IP{net.ParseIP("127.0.0.1")}})
	host, port := tlsServer(t, serverTLS(t, leaf), lineServer(make(chan string, 1)))
	if err := sendOnce(tlsConfig(host, port, "tcp", ""), "{}"); err == nil {
		t.Fatal("a private CA was trusted without the bundle")
	}
}

// The client certificate is presented, with the chain; a RELP aggregator
// that requires one refuses a session without it.
func TestSendTLSClientCertificate(t *testing.T) {
	ca, clientCA := newTestCA(t, "zz ca"), newTestCA(t, "zz client ca")
	leaf := ca.Issue(t, "aggregator", pkiOptions{IPs: []net.IP{net.ParseIP("127.0.0.1")}})
	client := clientCA.Issue(t, "ascender", pkiOptions{Client: true})
	pool := x509.NewCertPool()
	pool.AddCert(clientCA.Cert)
	scfg := serverTLS(t, leaf)
	scfg.ClientAuth, scfg.ClientCAs = tls.RequireAndVerifyClientCert, pool
	peers := make(chan string, 4)
	got := make(chan string, 4)
	host, port := tlsServer(t, scfg, func(c *tls.Conn) {
		if pc := c.ConnectionState().PeerCertificates; len(pc) > 0 {
			peers <- pc[0].Subject.CommonName
		}
		relpServer(got)(c)
	})
	cfg := tlsConfig(host, port, "relp", ca.PEM)
	if err := sendOnce(cfg, "{}"); err == nil {
		t.Fatal("sent without the client certificate the aggregator requires")
	}
	cfg.TLSClientCertificate, cfg.TLSClientKey = client.CertPEM, client.KeyPEM
	if err := sendOnce(cfg, `{"d": 4}`); err != nil {
		t.Fatal(err)
	}
	recv(t, got)
	if cn := recv(t, peers); cn != "ascender" {
		t.Errorf("client certificate %q", cn)
	}
}

// A TCP aggregator that refuses the client certificate after a TLS 1.3
// handshake: the record is not counted as sent, and it goes once the
// certificate is presented.
func TestSendTLSTCPClientCertificateRefused(t *testing.T) {
	ca := newTestCA(t, "zz ca")
	leaf := ca.Issue(t, "aggregator", pkiOptions{IPs: []net.IP{net.ParseIP("127.0.0.1")}})
	client := ca.Issue(t, "ascender", pkiOptions{Client: true})
	pool := x509.NewCertPool()
	pool.AddCert(ca.Cert)
	scfg := serverTLS(t, leaf)
	scfg.MinVersion = tls.VersionTLS13
	scfg.ClientAuth, scfg.ClientCAs = tls.RequireAndVerifyClientCert, pool
	got := make(chan string, 4)
	host, port := tlsServer(t, scfg, lineServer(got))
	cfg := tlsConfig(host, port, "tcp", ca.PEM)
	if err := sendOnce(cfg, `{"e": 5}`); err == nil {
		t.Fatal("a record the aggregator refused counted as sent")
	}
	cfg.TLSClientCertificate, cfg.TLSClientKey = client.CertPEM, client.KeyPEM
	if err := sendOnce(cfg, `{"e": 6}`); err != nil {
		t.Fatal(err)
	}
	if s := recv(t, got); s != `{"e": 6}` {
		t.Errorf("received %q", s)
	}
}

// TLS settings that cannot be used stop the output: it never falls back
// to sending in the clear.
func TestSendTLSUnusableSettings(t *testing.T) {
	ca := newTestCA(t, "zz ca")
	a, b := ca.Issue(t, "a", pkiOptions{Client: true}), ca.Issue(t, "b", pkiOptions{Client: true})
	for name, c := range map[string]Config{
		"cert without key": {TLSClientCertificate: a.CertPEM},
		"key mismatch":     {TLSClientCertificate: a.CertPEM, TLSClientKey: b.KeyPEM},
		"bad CA":           {TLSCACertificate: "not a certificate"},
		// Stored past the API: a block pem.Decode alone would skip.
		"unreadable CA block": {TLSCACertificate: "-----BEGIN CERTIFICATE-----\n!!!!\n-----END CERTIFICATE-----\n" + ca.PEM},
		"text after the CA":   {TLSCACertificate: ca.PEM + "junk\n"},
	} {
		c.Protocol, c.Host, c.Port, c.TLS = "tcp", "127.0.0.1", 1, true
		_, err := newSink(Destination{Config: c}.transport(), c, nolog)
		if err == nil {
			t.Errorf("%s: an output was made", name)
			continue
		}
		if strings.Contains(err.Error(), "BEGIN") || strings.Contains(err.Error(), "not a certificate") {
			t.Errorf("%s: the error quotes the value: %v", name, err)
		}
	}
	// udp ignores LOG_AGGREGATOR_TLS.
	c := Config{Protocol: "udp", Host: "127.0.0.1", Port: 1, TLS: true, TLSClientCertificate: a.CertPEM}
	if _, err := newSink(Destination{Config: c}.transport(), c, nolog); err != nil {
		t.Errorf("udp: %v", err)
	}
}

// ProbeTLS opens the output's session and reports why one fails,
// including an aggregator that turns the client away after the handshake.
func TestProbeTLS(t *testing.T) {
	ca := newTestCA(t, "zz ca")
	leaf := ca.Issue(t, "aggregator", pkiOptions{IPs: []net.IP{net.ParseIP("127.0.0.1")}})
	host, port := tlsServer(t, serverTLS(t, leaf), func(c *tls.Conn) { time.Sleep(time.Second) })
	if err := tlsConfig(host, port, "tcp", ca.PEM).ProbeTLS(context.Background(), 5*time.Second); err != nil {
		t.Fatalf("probe: %v", err)
	}
	host, port = tlsServer(t, serverTLS(t, leaf), func(c *tls.Conn) {})
	err := tlsConfig(host, port, "relp", ca.PEM).ProbeTLS(context.Background(), 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "closed the connection right after the handshake") {
		t.Fatalf("closed at once: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca.Cert)
	scfg := serverTLS(t, leaf)
	scfg.ClientAuth, scfg.ClientCAs = tls.RequireAndVerifyClientCert, pool
	host, port = tlsServer(t, scfg, func(c *tls.Conn) { time.Sleep(time.Second) })
	if err := tlsConfig(host, port, "tcp", ca.PEM).ProbeTLS(context.Background(), 5*time.Second); err == nil {
		t.Fatal("a refused client certificate passed the probe")
	}
	// A server that never answers the handshake.
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
		}
	}()
	p, _ := strconv.ParseInt(strings.TrimPrefix(ln.Addr().String(), "127.0.0.1:"), 10, 64)
	err = tlsConfig("127.0.0.1", p, "tcp", ca.PEM).ProbeTLS(context.Background(), 300*time.Millisecond)
	if err == nil || err.Error() != "no answer within 300ms" {
		t.Fatalf("silent server: %v", err)
	}
}
