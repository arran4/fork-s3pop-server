package main

import (
	"crypto/hmac"
	"crypto/tls"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FractalJim/s3pop-server/backend"
	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

func signatureMatches(r *http.Request, accessKey, secret string) bool {
	header := r.Header.Get("Authorization")
	_, part, ok := strings.Cut(header, "SignedHeaders=")
	if !ok {
		return false
	}
	signedHeaders, _, _ := strings.Cut(part, ",")
	date, err := time.Parse("20060102T150405Z", r.Header.Get("X-Amz-Date"))
	if err != nil {
		return false
	}
	req := r.Clone(r.Context())
	req.URL.Scheme, req.URL.Host = "https", r.Host
	req.Header = make(http.Header)
	for _, name := range strings.Split(signedHeaders, ";") {
		req.Header[http.CanonicalHeaderKey(name)] = r.Header.Values(name)
	}
	if err := v4.NewSigner().SignHTTP(r.Context(), aws.Credentials{
		AccessKeyID: accessKey, SecretAccessKey: secret,
	}, req, r.Header.Get("X-Amz-Content-Sha256"), "s3", "auto", date,
		func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true }); err != nil {
		return false
	}
	return hmac.Equal([]byte(header), []byte(req.Header.Get("Authorization")))
}

func TestPassThroughVerifiesScopedSessionCredentials(t *testing.T) {
	// Ambient credentials and an invalid AWS profile expose accidental use
	// of the SDK default chain: either would make this flow fail.
	t.Setenv("AWS_PROFILE", "missing-profile")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "missing"))
	t.Setenv("AWS_ACCESS_KEY_ID", "privileged-fixture-id")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "privileged-fixture-secret")
	t.Setenv("AWS_SESSION_TOKEN", "privileged-fixture-token")

	const aliceSecret, bobSecret = "alice-fixture-secret", "bob-fixture-secret"
	var mu sync.Mutex
	var stored []string
	var unexpected bool
	service := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		prefix := r.URL.Query().Get("prefix")
		accessKey, secret := "", ""
		switch {
		case prefix == "alice/" || r.URL.Path == "/test-mail/alice/message":
			accessKey, secret = "ALICE", aliceSecret
		case prefix == "bob/" || r.URL.Path == "/test-mail/bob/message":
			accessKey, secret = "BOB", bobSecret
		case prefix == "public/":
			accessKey, secret = "PUBLIC", bobSecret
		}
		mu.Lock()
		stored = append(stored, r.Method+" "+r.URL.Path+" "+prefix)
		unexpected = unexpected || r.Header.Get("X-Amz-Security-Token") != "" ||
			strings.Contains(r.Header.Get("Authorization"), "privileged-fixture-id")
		mu.Unlock()

		// The fixture enforces SigV4 for the two private mailboxes. The
		// public prefix admits unsigned calls and must be rejected.
		if accessKey == "" || (!signatureMatches(r, accessKey, secret) && (prefix != "public/" || r.Header.Get("Authorization") != "")) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "<Error><Code>AccessDenied</Code></Error>")
			return
		}
		body := "Subject: " + accessKey + "\r\n\r\nprivate"
		if r.URL.Query().Get("list-type") == "2" {
			_, _ = fmt.Fprintf(w, "<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>%smessage</Key><ETag>\"fixture-etag\"</ETag><Size>%d</Size><LastModified>2025-02-03T04:05:06Z</LastModified></Contents></ListBucketResult>", prefix, len(body))
			return
		}
		w.Header().Set("ETag", `"fixture-etag"`)
		w.Header().Set("Last-Modified", "Mon, 03 Feb 2025 04:05:06 GMT")
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		_, _ = io.WriteString(w, body)
	}))
	defer service.Close()
	caFile := filepath.Join(t.TempDir(), "backend-ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: service.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := parseConfig([]byte(fmt.Sprintf(`{
		"storage":{"test":{"endpoint":%q,"caFile":%q,"pathStyle":true,"region":"auto"}},
		"mailboxes":{
			"alice":{"bucket":"test-mail","prefix":"alice/","mode":"read-only"},
			"bob":{"bucket":"test-mail","prefix":"bob/","mode":"read-only"},
			"public":{"bucket":"test-mail","prefix":"public/","mode":"read-only"}
		},
		"auth":{"type":"s3-pass-through","accessKeys":{"ALICE":"alice","BOB":"bob","WRONG_SCOPE":"bob","PUBLIC":"public"}}
	}`, service.URL, caFile)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := buildServer(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "requires implicit TLS") {
		t.Fatalf("unencrypted pass-through combination accepted: %v", err)
	}
	settings, trust := testCertificate(t, t.TempDir())
	settings.Mode = "stls"
	cfg.TLS = settings
	s, err := buildServer(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	var messages syncText
	previousLog := log.Writer()
	log.SetOutput(&messages)
	t.Cleanup(func() { log.SetOutput(previousLog) })
	address := startPOP(t, s)
	secure := func() *popClient {
		t.Helper()
		p := socketPOP(t, address, nil)
		p.expect(t, "STLS", "+OK begin TLS")
		wrapPOPClient(t, p, trust)
		return p
	}
	plain := socketPOP(t, address, nil)
	plain.expect(t, "USER ALICE", "-ERR TLS required")
	plain.expect(t, "PASS "+aliceSecret, "-ERR TLS required")
	mu.Lock()
	requestCount := len(stored)
	mu.Unlock()
	if requestCount != 0 {
		t.Fatal("plaintext login reached storage")
	}
	plain.expect(t, "QUIT", "+OK signing off")

	a, b := secure(), secure()
	a.expect(t, "USER UNKNOWN", "+OK send password")
	a.expect(t, "PASS unregistered-fixture-secret", "-ERR authentication failed")
	mu.Lock()
	requestCount = len(stored)
	mu.Unlock()
	if requestCount != 0 {
		t.Fatal("unmapped key reached storage")
	}
	for _, attempt := range [][2]string{{"ALICE", "wrong-fixture-secret"}, {"WRONG_SCOPE", bobSecret}, {"PUBLIC", bobSecret}} {
		a.expect(t, "USER "+attempt[0], "+OK send password")
		a.expect(t, "PASS "+attempt[1], "-ERR authentication failed")
	}
	a.expect(t, "USER ALICE", "+OK send password")
	a.expect(t, "PASS "+aliceSecret, "+OK maildrop ready")
	b.expect(t, "USER BOB", "+OK send password")
	b.expect(t, "PASS "+bobSecret, "+OK maildrop ready")
	for _, session := range []struct {
		p    *popClient
		want string
	}{{a, "ALICE"}, {b, "BOB"}, {a, "ALICE"}} {
		got := session.p.multiline(t, "RETR 1", "+OK message follows")
		if len(got) != 3 || got[0] != "Subject: "+session.want {
			t.Fatalf("session fetched a message from the wrong scope: %v", got)
		}
	}
	a.expect(t, "QUIT", "+OK signing off")
	b.expect(t, "QUIT", "+OK signing off")
	mu.Lock()
	defer mu.Unlock()
	if unexpected {
		t.Fatal("used ambient storage credentials")
	}
	for _, secret := range []string{aliceSecret, bobSecret, "wrong-fixture-secret", "privileged-fixture-token", "Authorization", "AWS4-HMAC-SHA256"} {
		if strings.Contains(messages.String(), secret) {
			t.Fatal("logs contain credentials or authorization material")
		}
	}
}

type syncText struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncText) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncText) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestPassThroughRejectsInvalidCombinations(t *testing.T) {
	ctx := t.Context()
	for _, test := range []struct {
		provider backend.Config
		message  string
	}{
		{backend.Config{Endpoint: "http://s3.example.net"}, "HTTPS"},
		{backend.Config{Profile: "server"}, "server credential"},
		{backend.Config{AccessKeyEnv: "SERVER_ID", SecretKeyEnv: "SERVER_SECRET"}, "server credential"},
		{backend.Config{Endpoint: "https://s3.example.net", CAFile: "missing.pem"}, "cannot read storage caFile"},
	} {
		if _, err := newPassThroughAuth(ctx, authConfig{AccessKeys: map[string]string{"VALID": "drop"}}, map[string]mailboxSpec{"drop": {provider: test.provider}}); err == nil || !strings.Contains(err.Error(), test.message) {
			t.Errorf("expected %q, got %v", test.message, err)
		}
	}
	if _, err := newPassThroughAuth(ctx, authConfig{AccessKeys: map[string]string{"VALID": "unmapped"}}, nil); err == nil {
		t.Fatal("accepted unmapped mailbox")
	}
}

func wrapPOPClient(t *testing.T, p *popClient, trust *tls.Config) {
	t.Helper()
	clientTrust := trust.Clone()
	clientTrust.ServerName = "127.0.0.1"
	wrapped := tls.Client(p.conn, clientTrust)
	if err := wrapped.HandshakeContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	p.conn = wrapped
	p.r.Reset(wrapped)
}
