package main

import (
	"bytes"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FractalJim/s3pop-server/backend"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"golang.org/x/crypto/bcrypt"
)

// Only starts an isolated loopback service and uses a temporary data
// directory. An actual AWS or R2 mailbox cannot be supplied to this test.
func TestLocalMinIO(t *testing.T) {
	bin := os.Getenv("S3POP_TEST_MINIO")
	if bin == "" {
		t.Skip("set S3POP_TEST_MINIO to a local MinIO executable")
	}
	ctx := t.Context()
	temp := t.TempDir()
	certs := filepath.Join(temp, "certs")
	if err := os.Mkdir(certs, 0700); err != nil {
		t.Fatal(err)
	}
	settings, trust := testCertificate(t, certs)
	reservation, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := reservation.Addr().String()
	if err := reservation.Close(); err != nil {
		t.Fatal(err)
	}
	const key, secret = "fixture-minio-key", "fixture-minio-secret"
	cmd := exec.CommandContext(ctx, bin, "server", "--certs-dir", certs, "--address", addr, filepath.Join(temp, "data"))
	cmd.Env = append(os.Environ(), "MINIO_ROOT_USER="+key, "MINIO_ROOT_PASSWORD="+secret, "MINIO_BROWSER=off", "MINIO_UPDATE=off")
	var output syncText
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	endpoint := "https://" + addr
	webTransport := http.DefaultTransport.(*http.Transport).Clone()
	webTransport.TLSClientConfig = trust
	defer webTransport.CloseIdleConnections()
	probe := &http.Client{Transport: webTransport, Timeout: 500 * time.Millisecond}
	deadline := time.Now().Add(15 * time.Second)
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/minio/health/ready", nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := probe.Do(req)
		if err == nil {
			_ = res.Body.Close()
			if res.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("local MinIO never became ready: %v\n%s", err, output.String())
		}
		time.Sleep(50 * time.Millisecond)
	}

	t.Setenv("FIXTURE_MINIO_ID", key)
	t.Setenv("FIXTURE_MINIO_SECRET", secret)
	connection := backend.Config{Endpoint: endpoint, CAFile: settings.CertFile, PathStyle: true}
	admin := connection
	admin.AccessKeyEnv, admin.SecretKeyEnv = "FIXTURE_MINIO_ID", "FIXTURE_MINIO_SECRET"
	client, err := admin.Client(ctx)
	if err != nil {
		t.Fatal(err)
	}
	bucket := aws.String("dedicated-pop3-fixture")
	if _, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: bucket}); err != nil {
		t.Fatal(err)
	}
	object := aws.String("alice/nested/message +%2F")
	body := "Subject: MinIO\n\n.Original"
	if _, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: bucket, Key: object, Body: bytes.NewReader([]byte(body))}); err != nil {
		t.Fatal(err)
	}
	source := backend.Store{Client: client, Bucket: *bucket}
	listed, listErr := source.List(ctx, "alice/", func(string) bool { return true })
	if listErr != nil || len(listed) != 1 || listed[0].Key != *object {
		t.Fatalf("MinIO returned the wrong key after URL decoding: %v (%v)", listed, listErr)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte("test password"), 10)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := parseConfig([]byte(fmt.Sprintf(`{
		"storage": {"minio":{"endpoint":%q,"caFile":%q,"pathStyle":true}},
		"mailboxes": {"mail":{"bucket":%q,"prefix":"alice/","mode":"read-only"}},
		"auth": {"type":"s3-pass-through","accessKeys":{%q:"mail"}}
	}`, endpoint, settings.CertFile, *bucket, key)))
	if err != nil {
		t.Fatal(err)
	}
	cfg.TLS = settings
	start := func() *popClient {
		t.Helper()
		s, err := buildServer(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		address := startPOP(t, s)
		return socketPOP(t, address, trust)
	}
	pass := start()
	pass.expect(t, "USER "+key, "+OK send password")
	pass.expect(t, "PASS wrong-test-secret", "-ERR authentication failed")
	pass.expect(t, "USER "+key, "+OK send password")
	pass.expect(t, "PASS "+secret, "+OK maildrop ready")
	if got := strings.Join(pass.multiline(t, "RETR 1", "+OK message follows"), "|"); got != "Subject: MinIO||..Original" {
		t.Fatalf("unexpected message from MinIO: %s", got)
	}
	pass.expect(t, "STAT", "+OK 1 29")
	pass.expect(t, "DELE 1", "-ERR maildrop is read-only")
	pass.expect(t, "QUIT", "+OK signing off")

	cfg.Auth = authConfig{Users: map[string]accountConfig{"configured": {Mailbox: "mail", PasswordHash: string(hash)}}}
	cfg.Storage["minio"] = admin
	mailbox := cfg.Mailboxes["mail"]
	mailbox.Mode = "immutable"
	cfg.Mailboxes["mail"] = mailbox
	cfg.State = &stateConfig{Path: filepath.Join(temp, "deleted.json")}
	p := start()
	p.login(t, "configured")
	p.expect(t, "DELE 1", "+OK message marked")
	p.expect(t, "QUIT", "+OK signing off")
	restart := start()
	restart.login(t, "configured")
	restart.expect(t, "STAT", "+OK 0 0")
	restart.expect(t, "QUIT", "+OK signing off")
	if _, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: bucket, Key: object}); err != nil {
		t.Fatal("immutable mode should leave the S3 object intact:", err)
	}
}
