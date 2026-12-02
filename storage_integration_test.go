package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

func TestDirectViaS3HTTP(t *testing.T) {
	testHome := t.TempDir()
	t.Setenv("HOME", testHome)
	t.Setenv("AWS_CONFIG_FILE", testHome+"/.aws/config")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", testHome+"/.aws/credentials")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_DEFAULT_PROFILE", "")
	t.Setenv("AWS_ACCESS_KEY_ID", "configured-test-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "configured-test-secret")
	t.Setenv("AWS_SESSION_TOKEN", "")
	var mu sync.Mutex
	body := "Subject: Test\n\n.Body"
	etag := `"mail-1"`
	deletes := 0
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if !strings.Contains(r.Header.Get("Authorization"), "Credential=configured-test-key/") {
			http.Error(w, "denied", http.StatusForbidden)
			return
		}
		switch {
		case r.URL.Path == "/test-mail" && r.URL.Query().Get("prefix") == "alice/":
			_, _ = io.WriteString(w, "<ListBucketResult><IsTruncated>false</IsTruncated><EncodingType>url</EncodingType>")
			if body != "" {
				_, _ = fmt.Fprintf(w, "<Contents><Key>alice%%2Fnested%%2F%%252F</Key><ETag>%s</ETag><Size>%d</Size><LastModified>2025-02-03T04:05:06Z</LastModified></Contents>", etag, len(body))
			}
			_, _ = io.WriteString(w, "</ListBucketResult>")
		case r.URL.Path == "/test-mail/alice/nested/%2F":
			if body == "" {
				http.NotFound(w, r)
				return
			}
			if r.Header.Get("If-Match") != etag {
				http.Error(w, "changed", http.StatusPreconditionFailed)
				return
			}
			switch r.Method {
			case http.MethodGet, http.MethodHead:
				w.Header().Set("ETag", etag)
				w.Header().Set("Last-Modified", "Mon, 03 Feb 2025 04:05:06 GMT")
				w.Header().Set("Content-Length", fmt.Sprint(len(body)))
				if r.Method == http.MethodGet {
					_, _ = io.WriteString(w, body)
				}
			case http.MethodDelete:
				deletes++
				body = ""
				w.WriteHeader(http.StatusNoContent)
			default:
				t.Error("unexpected S3 mutation")
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer service.Close()

	hash, err := bcrypt.GenerateFromPassword([]byte("test password"), 10)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := parseConfig([]byte(fmt.Sprintf(`{
		"storage":{"test":{"endpoint":%q,"pathStyle":true,"conditionalDelete":true}},
		"mailboxes":{"inbox":{"bucket":"test-mail","prefix":"alice/"}},
		"auth":{"users":{"owner":{"mailbox":"inbox","passwordHash":%q}}}
	}`, service.URL, string(hash))))
	if err != nil {
		t.Fatal(err)
	}
	start := func() *popClient {
		t.Helper()
		s, err := buildServer(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		p := connect(t, s)
		p.login(t, "owner")
		return p
	}

	first := start()
	uid := first.send(t, "UIDL 1")
	if !strings.HasPrefix(uid, "+OK 1 ") {
		t.Fatalf("expected a UIDL: %q", uid)
	}
	if got := strings.Join(first.multiline(t, "RETR 1", "+OK message follows"), "|"); got != "Subject: Test||..Body" {
		t.Fatalf("unexpected message: %s", got)
	}
	first.expect(t, "DELE 1", "+OK message marked")
	mu.Lock()
	body, etag = "Subject: Replacement\n\nNew", `"mail-2"`
	mu.Unlock()
	first.expect(t, "QUIT", "-ERR one or more marked messages could not be deleted")
	first.close()

	restart := start()
	if newUID := restart.send(t, "UIDL 1"); uid == newUID || !strings.HasPrefix(newUID, "+OK 1 ") {
		t.Fatalf("replacement should receive a new UIDL: %q", newUID)
	}
	restart.expect(t, "DELE 1", "+OK message marked")
	restart.expect(t, "QUIT", "+OK signing off")
	restart.close()

	final := start()
	final.expect(t, "STAT", "+OK 0 0")
	final.expect(t, "QUIT", "+OK signing off")
	mu.Lock()
	defer mu.Unlock()
	if deletes != 1 {
		t.Fatalf("expected one actual remote deletion, got %d", deletes)
	}
	if entries, err := os.ReadDir(testHome); err != nil || len(entries) != 0 {
		t.Fatalf("stateless mode wrote home files: %v %v", entries, err)
	}
}
