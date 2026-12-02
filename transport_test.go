package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testCertificate(t *testing.T, dir string) (*tlsSettings, *tls.Config) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "POP3 test server"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, BasicConstraintsValid: true,
		IsCA: true, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	cert, err := x509.CreateCertificate(rand.Reader, template, template, public, private)
	if err != nil {
		t.Fatal(err)
	}
	key, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	certFile, keyFile := filepath.Join(dir, "public.crt"), filepath.Join(dir, "private.key")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert})
	if err := os.WriteFile(certFile, certPEM, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0600); err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(certPEM) {
		t.Fatal("could not load test certificate")
	}
	return &tlsSettings{Mode: "implicit", CertFile: certFile, KeyFile: keyFile}, &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
}

func startPOPListeners(t *testing.T, server *popServer, listeners []net.Listener) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := serve(ctx, listeners, server, 200*time.Millisecond); err != nil {
			t.Error(err)
		}
	}()
	stop = func() {
		cancel()
		<-done
	}
	t.Cleanup(stop)
	return stop
}

func startPOP(t *testing.T, server *popServer) string {
	t.Helper()
	listeners, err := bindListeners(t.Context(), []string{"127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	startPOPListeners(t, server, listeners)
	return listeners[0].Addr().String()
}

func socketPOP(t *testing.T, address string, config *tls.Config) *popClient {
	t.Helper()
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	var conn net.Conn
	var err error
	if config == nil {
		conn, err = dialer.Dial("tcp", address)
	} else {
		conn, err = tls.DialWithDialer(dialer, "tcp", address, config)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	p := &popClient{conn: conn, r: bufio.NewReader(conn)}
	p.expect(t, "", "+OK S3 POP3 ready")
	return p
}

func TestImplicitTLS(t *testing.T) {
	settings, trust := testCertificate(t, t.TempDir())
	transport, err := (serverConfig{TLS: settings}).transport()
	if err != nil {
		t.Fatal(err)
	}
	source := &fakeSource{objects: map[string]string{"mail/one": "Subject: TLS\r\n\r\ncontent"}}
	s := newTestServer(source)
	s.transport = transport
	address := startPOP(t, s)

	raw, err := net.DialTimeout("tcp", address, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if err := raw.SetDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var one [1]byte
	if _, err := raw.Read(one[:]); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("expected no POP3 greeting before the TLS handshake, got %v", err)
	}
	_ = raw.Close()

	p := socketPOP(t, address, trust)
	if got := p.conn.(*tls.Conn).ConnectionState().Version; got < tls.VersionTLS12 {
		t.Errorf("unexpected TLS version %d", got)
	}
	p.login(t, "user")
	p.expect(t, "STAT", "+OK 1 25")
	p.expect(t, "STLS", "-ERR STLS unavailable")
	p.expect(t, "QUIT", "+OK signing off")
}

func TestSTLSRequiresEncryptionAndClearsState(t *testing.T) {
	settings, trust := testCertificate(t, t.TempDir())
	settings.Mode = "stls"
	transport, err := (serverConfig{TLS: settings}).transport()
	if err != nil {
		t.Fatal(err)
	}
	s := newTestServer(&fakeSource{})
	s.transport = transport
	address := startPOP(t, s)

	pipelined := socketPOP(t, address, nil)
	if _, err := io.WriteString(pipelined.conn, "STLS\r\nUSER plaintext\r\n"); err != nil {
		t.Fatal(err)
	}
	pipelined.expect(t, "", "-ERR STLS must not be pipelined")
	if _, err := pipelined.r.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("STLS with plaintext pipeline did not close: %v", err)
	}

	p := socketPOP(t, address, nil)
	if got := strings.Join(p.multiline(t, "CAPA", "+OK Capability list follows"), " "); got != "TOP UIDL STLS" {
		t.Fatalf("cleartext CAPA advertised unexpected commands: %q", got)
	}
	p.expect(t, "USER user", "-ERR TLS required")
	p.expect(t, "PASS test password", "-ERR TLS required")
	p.expect(t, "STLS", "+OK begin TLS")
	clientTrust := trust.Clone()
	clientTrust.ServerName = "127.0.0.1"
	wrapped := tls.Client(p.conn, clientTrust)
	if err := wrapped.HandshakeContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	p.conn, p.r = wrapped, bufio.NewReader(wrapped)
	if got := strings.Join(p.multiline(t, "CAPA", "+OK Capability list follows"), " "); got != "TOP UIDL USER" {
		t.Fatalf("encrypted CAPA advertised unexpected commands: %q", got)
	}
	p.expect(t, "PASS test password", "-ERR send USER before PASS")
	p.login(t, "user")
	p.expect(t, "STLS", "-ERR STLS unavailable")
	p.expect(t, "QUIT", "+OK signing off")
}

func TestListenerPolicy(t *testing.T) {
	t.Setenv("S3POP_LISTEN", "")
	t.Setenv("S3POP_PORT", "")
	for _, tc := range []struct {
		in   string
		want string
	}{
		{`{"listen":"0.0.0.0"}`, "non-loopback"},
		{`{"listen":"localhost"}`, "hostname"},
		{`{"auth":{"type":"s3-pass-through"},"allowCleartext":true}`, "requires implicit TLS"},
		{`{"tls":{"mode":"disabled"}}`, "unsupported TLS"},
		{`{"tls":{"mode":"stls","certFile":"missing.pem"}}`, "both certFile and keyFile"},
		{`{"tls":{"certFile":"missing.pem","keyFile":"missing.key"}}`, "cannot load TLS PEM"},
		{`{"tls":{},"allowCleartext":true}`, "cannot be set"},
		{`{"listeners":[]}`, "at least one"},
		{`{"port":5110,"listeners":[{"host":"::1","port":5111}]}`, "cannot be combined"},
	} {
		cfg, err := parseConfig([]byte(tc.in))
		if err == nil {
			_, err = cfg.transport()
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("wanted %q, got %v", tc.want, err)
		}
	}
	cfg, err := parseConfig([]byte(`{"listeners":[{"host":"127.0.0.1","port":5110},{"host":"::1","port":5111}]}`))
	if err != nil {
		t.Fatal(err)
	}
	addresses, err := cfg.addresses()
	if err != nil || strings.Join(addresses, ",") != "127.0.0.1:5110,[::1]:5111" {
		t.Fatalf("unexpected listeners: %v %v", addresses, err)
	}
	if err := cfg.applyListenOverrides("", 1110); err == nil {
		t.Fatal("allowed conflicting port flag")
	}
	if _, err := cfg.transport(); err != nil {
		t.Fatal("numeric loopback addresses should allow configured authentication without TLS:", err)
	}
	if _, err := (serverConfig{Listen: "0.0.0.0", AllowCleartext: true}).transport(); err != nil {
		t.Fatal("explicit cleartext was not honored:", err)
	}
}

func TestConcurrentIPv4IPv6ListenersAndShutdown(t *testing.T) {
	listeners, err := bindListeners(t.Context(), []string{"127.0.0.1:0", "[::1]:0"})
	if err != nil {
		t.Skip("IPv4 and IPv6 loopback sockets unavailable:", err)
	}
	source := &fakeSource{objects: map[string]string{"mail/one": "Subject: Shutdown"}}
	stop := startPOPListeners(t, newTestServer(source), listeners)
	a := socketPOP(t, listeners[0].Addr().String(), nil)
	b := socketPOP(t, listeners[1].Addr().String(), nil)
	a.login(t, "user")
	b.expect(t, "USER alias", "+OK send password")
	b.expect(t, "PASS test password", "-ERR maildrop locked")
	a.expect(t, "DELE 1", "+OK message marked")
	stop()
	if _, err := a.r.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("shutdown did not close client connection: %v", err)
	}
	source.mu.Lock()
	defer source.mu.Unlock()
	if len(source.deletes) != 0 {
		t.Fatal("server shutdown committed pending deletion")
	}
}
