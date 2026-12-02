package main

import (
	"strings"
	"testing"

	"github.com/FractalJim/s3pop-server/backend"
)

func TestConfigurationAndMailboxLayouts(t *testing.T) {
	c, err := parseConfig([]byte(`{"storage":{"a":{}},"mailboxes":{"root":{"bucket":"test-root"},"alice":{"bucket":"test-mail","prefix":"r/","recipient":"alice@example.org",".ignored":true}}}`))
	if err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("unknown setting: %v, %+v", err, c)
	}
	c, err = parseConfig([]byte(`{"storage":{"a":{},"b":{"endpoint":"https://s3.example.org","region":"auto"}},"mailboxes":{"root":{"storage":"a","bucket":"test-root"},"alice":{"storage":"b","mode":"read-only","bucket":"test-mail","prefix":"r/","recipient":"alice@example.org"},"other":{"storage":"a","bucket":"test-mail","prefix":"incoming-","suffix":".eml","nonrecursive":true}}}`))
	if err != nil {
		t.Fatal(err)
	}
	specs, err := resolveMailboxes(c.Storage, c.Mailboxes)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		box, key string
		accept   bool
	}{
		{"root", "nested/message", true}, {"root", "nested/", false},
		{"alice", "r/alice@example.org/nested/message", true},
		{"alice", "r/alice@example.org-malicious/message", false},
		{"alice", "r/alice@example.org/", false},
		{"other", "incoming-a.eml", true}, {"other", "incoming-a", false}, {"other", "incoming-/a.eml", false},
	} {
		if got := specs[test.box].layout.accepts(test.key); got != test.accept {
			t.Errorf("%s selects %q = %t", test.box, test.key, got)
		}
	}
	if a, _ := c.addresses(); len(a) != 1 || a[0] != "127.0.0.1:5110" {
		t.Fatalf("native default address: %q", a)
	}
	if err := c.applyListenOverrides("::1", 1110); err != nil {
		t.Fatal(err)
	}
	if a, _ := c.addresses(); len(a) != 1 || a[0] != "[::1]:1110" {
		t.Fatalf("IPv6 address: %q", a)
	}
}

func TestRejectUnsupportedConfigurations(t *testing.T) {
	if _, err := parseConfig([]byte(`{"s3Bucket":"legacy"}`)); err == nil || !strings.Contains(err.Error(), "legacy") {
		t.Fatalf("legacy config: %v", err)
	}
	t.Setenv("S3POP_S3_BUCKET", "")
	if _, err := loadConfig(""); err == nil || !strings.Contains(err.Error(), "legacy") {
		t.Fatalf("legacy env: %v", err)
	}

	connections := map[string]backend.Config{
		"default": {},
		"alias":   {Endpoint: "https://s3.us-east-1.amazonaws.com"},
		"r2":      {Endpoint: "https://example.r2.cloudflarestorage.com"},
	}
	for _, test := range []struct {
		boxes map[string]mailboxConfig
		want  string
	}{
		{map[string]mailboxConfig{"a": {Storage: "r2", Bucket: "test-bucket"}}, "conditional DeleteObject"},
		{map[string]mailboxConfig{"a": {Storage: "default", Bucket: "test-bucket", Mode: "archive"}}, "unsupported maildrop mode"},
		{map[string]mailboxConfig{"a": {Storage: "default", Bucket: "test-bucket", Recipient: "../other"}}, "safe literal"},
		{map[string]mailboxConfig{"a": {Storage: "default", Bucket: "test-bucket"}, "b": {Storage: "alias", Bucket: "test-bucket", Prefix: "sub/"}}, "overlapping"},
		{map[string]mailboxConfig{"a": {Storage: "default", Bucket: "test-bucket", Prefix: "alice"}, "b": {Storage: "alias", Bucket: "test-bucket", Prefix: "alice-other/"}}, "overlapping"},
		{map[string]mailboxConfig{"a": {Bucket: "test-bucket"}}, "must name"},
	} {
		if _, err := resolveMailboxes(connections, test.boxes); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("wanted error containing %q, got %v", test.want, err)
		}
	}
	if _, err := buildAuthenticator(t.Context(), authConfig{Type: "unimplemented"}, nil); err == nil {
		t.Fatal("accepted unsupported auth")
	}
}
