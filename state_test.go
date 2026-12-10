package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func TestImmutableViaS3HTTP(t *testing.T) {
	testHome := t.TempDir()
	t.Setenv("HOME", testHome)
	t.Setenv("AWS_CONFIG_FILE", testHome+"/.aws/config")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", testHome+"/.aws/credentials")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_DEFAULT_PROFILE", "")
	t.Setenv("AWS_ACCESS_KEY_ID", "fixture-access")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "fixture-key")
	t.Setenv("AWS_SESSION_TOKEN", "")
	var mu sync.Mutex
	etag, body := `"first"`, "Subject: Original\r\n\r\nHello"
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method != http.MethodGet {
			t.Error("immutable server tried to call a non-GET storage operation")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.URL.Path == "/test-mail" && r.URL.Query().Get("prefix") == "alice/" {
			_, _ = fmt.Fprintf(w, "<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>alice/nested/id</Key><ETag>%s</ETag><Size>%d</Size><LastModified>2025-02-03T04:05:06Z</LastModified></Contents></ListBucketResult>", etag, len(body))
			return
		}
		if r.URL.Path == "/test-mail/alice/nested/id" && r.Header.Get("If-Match") == etag {
			w.Header().Set("ETag", etag)
			w.Header().Set("Last-Modified", "Mon, 03 Feb 2025 04:05:06 GMT")
			w.Header().Set("Content-Length", fmt.Sprint(len(body)))
			_, _ = io.WriteString(w, body)
			return
		}
		http.NotFound(w, r)
	}))
	defer service.Close()
	hash, err := bcrypt.GenerateFromPassword([]byte("test password"), 10)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "deleted.json")
	cfg, err := parseConfig([]byte(fmt.Sprintf(`{
		"storage":{"test":{"endpoint":%q,"pathStyle":true}},
		"mailboxes":{"inbox":{"mode":"immutable","bucket":"test-mail","prefix":"alice/"}},
		"auth":{"users":{"owner":{"mailbox":"inbox","passwordHash":%q}}},
		"state":{"type":"file","path":%q}
	}`, service.URL, string(hash), path)))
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
	if got := strings.Join(first.multiline(t, "RETR 1", "+OK message follows"), "|"); got != "Subject: Original||Hello" {
		t.Fatalf("unexpected message: %s", got)
	}
	first.expect(t, "DELE 1", "+OK message marked")
	first.close()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("disconnect created state: %v", err)
	}

	second := start()
	second.expect(t, "UIDL 1", uid)
	second.expect(t, "DELE 1", "+OK message marked")
	second.expect(t, "RSET", "+OK")
	second.expect(t, "QUIT", "+OK signing off")
	second.close()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("RSET then QUIT created state: %v", err)
	}

	commit := start()
	commit.expect(t, "DELE 1", "+OK message marked")
	commit.expect(t, "QUIT", "+OK signing off")
	commit.close()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var persisted stateFile
	if err := json.Unmarshal(data, &persisted); err != nil || persisted.Version != 1 || len(persisted.Deleted) != 1 {
		t.Fatalf("unexpected state: %v %v", persisted, err)
	}
	id := persisted.Deleted[0]
	if id.Key != "alice/nested/id" || id.Bucket != "test-mail" || id.Namespace == "" ||
		id.ETag != etag || id.Modified.IsZero() || id.Size != int64(len(body)) || strings.Contains(string(data), "Subject") {
		t.Fatal("state must contain only full object identities and schema metadata")
	}
	if entries, err := os.ReadDir(filepath.Dir(path)); err != nil || len(entries) != 1 {
		t.Fatalf("unexpected local state files: %v %v", entries, err)
	}
	if info, err := os.Stat(path); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0600) {
		t.Fatalf("state file permissions: %v %v", info, err)
	}

	restart := start()
	restart.expect(t, "STAT", "+OK 0 0")
	restart.expect(t, "QUIT", "+OK signing off")
	restart.close()
	mu.Lock()
	etag, body = `"replacement"`, "Subject: Changed\r\n\r\nAgain"
	mu.Unlock()
	replacement := start()
	newUID := replacement.send(t, "UIDL 1")
	if !strings.HasPrefix(newUID, "+OK 1 ") || newUID == uid {
		t.Fatalf("changed object did not get a new UIDL: %q", newUID)
	}
	replacement.expect(t, "DELE 1", "+OK message marked")
	if err := os.WriteFile(path, []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	replacement.expect(t, "QUIT", "-ERR one or more marked messages could not be deleted")
	replacement.close()
	if _, err := buildServer(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "state file") {
		t.Fatalf("expected startup to reject corrupted state: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "corrupt" {
		t.Fatal("failed update overwrote the state file")
	}
}

func TestStateConfigurationAndConcurrentWrites(t *testing.T) {
	ctx := t.Context()
	specs := map[string]mailboxSpec{"first": {mode: "immutable"}, "second": {mode: "immutable"}}
	if err := applyState(ctx, specs, nil); err == nil || !strings.Contains(err.Error(), "requires a file state") {
		t.Fatalf("missing state: %v", err)
	}
	path := filepath.Join(t.TempDir(), "deleted.json")
	if err := applyState(ctx, specs, &stateConfig{Type: "redis", Path: path}); err == nil || !strings.Contains(err.Error(), "unsupported state backend") {
		t.Fatalf("unknown backend: %v", err)
	}
	if err := applyState(ctx, map[string]mailboxSpec{"box": {mode: "direct"}}, &stateConfig{Path: path}); err == nil || !strings.Contains(err.Error(), "do not use") {
		t.Fatalf("unexpected stateless config acceptance: %v", err)
	}
	if err := applyState(ctx, specs, &stateConfig{Path: path}); err != nil {
		t.Fatal(err)
	}
	first := objectIdentity{Namespace: "test", Bucket: "first", Key: "nested/one", ETag: `"etag"`, Modified: time.Now().UTC().Truncate(time.Second)}
	second := first
	second.Bucket = "second"
	var wg sync.WaitGroup
	for name, id := range map[string]objectIdentity{"first": first, "second": second} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := specs[name].state.record(ctx, []objectIdentity{id, id}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	reopened, err := openState(ctx, &stateConfig{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	set, err := reopened.deleted(ctx)
	if err != nil || len(set) != 2 {
		t.Fatalf("lost committed state: %v (%v)", set, err)
	}
	for _, id := range []objectIdentity{first, second} {
		if _, exists := set[id]; !exists {
			t.Errorf("state omitted %v", id)
		}
	}
}
