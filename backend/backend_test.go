package backend

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

func setupSDKEnvironment(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(home, ".aws", "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(home, ".aws", "credentials"))
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_DEFAULT_PROFILE", "")
	t.Setenv("AWS_ACCESS_KEY_ID", "fixture-access")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "fixture-key")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_ENDPOINT_URL_S3", "http://127.0.0.1:1")
}

func TestPaginatedListingWithoutAWSFiles(t *testing.T) {
	setupSDKEnvironment(t)
	var requestMu sync.Mutex
	var requested []string
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		token := q.Get("continuation-token")
		requestMu.Lock()
		requested = append(requested, token)
		requestMu.Unlock()
		if r.URL.Path != "/test-bucket" || q.Get("prefix") != "a/" || q.Get("list-type") != "2" ||
			!strings.Contains(r.Header.Get("Authorization"), "Credential=fixture-access/") {
			t.Error("list must be signed and scoped to the configured bucket and prefix")
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, "<ListBucketResult><EncodingType>url</EncodingType>")
		switch token {
		case "":
			_, _ = io.WriteString(w, "<IsTruncated>true</IsTruncated><NextContinuationToken>a+/=</NextContinuationToken>")
			for i := range 1000 {
				writeListEntry(w, fmt.Sprintf("a%%2F%05d", i))
			}
		case "a+/=":
			_, _ = io.WriteString(w, "<IsTruncated>true</IsTruncated><NextContinuationToken>last</NextContinuationToken>")
		case "last":
			_, _ = io.WriteString(w, "<IsTruncated>false</IsTruncated>")
			writeListEntry(w, "a%2F00000")
			writeListEntry(w, "a%2Fnested%2Fsame%20%2B%252F.eml")
			writeListEntry(w, "a%2Fnested%2Fspace+plus%2B.eml")
			writeListEntry(w, "outside%2Fsecret")
		default:
			t.Error("unexpected continuation token")
		}
		_, _ = io.WriteString(w, "</ListBucketResult>")
	}))
	defer service.Close()
	c := Config{Endpoint: service.URL, PathStyle: true, Region: "auto"}
	client, err := c.Client(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	s := Store{Client: client, Bucket: "test-bucket"}
	result, err := s.List(t.Context(), "a/", func(key string) bool { return strings.HasPrefix(key, "a/") })
	if err != nil {
		t.Fatal(err)
	}
	if len(result) != 1002 || result[0].Key != "a/00000" || result[1000].Key != "a/nested/same +%2F.eml" || result[1001].Key != "a/nested/space plus+.eml" {
		t.Fatalf("incorrect results from all pages (got %d objects)", len(result))
	}
	requestMu.Lock()
	defer requestMu.Unlock()
	if !slices.Equal(requested, []string{"", "a+/=", "last"}) {
		t.Fatalf("pagination requests: %v", requested)
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("HOME"), ".aws")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("SDK created an AWS config directory")
	}
}

func writeListEntry(w io.Writer, key string) {
	_, _ = io.WriteString(w, "<Contents><Key>")
	_ = xml.EscapeText(w, []byte(key))
	_, _ = io.WriteString(w, "</Key><LastModified>2025-02-03T04:05:06Z</LastModified><ETag>\"etag\"</ETag><Size>1</Size></Contents>")
}

func TestListingFailures(t *testing.T) {
	setupSDKEnvironment(t)
	for _, name := range []string{"repeat", "missing", "API error", "cancel"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("continuation-token") != "" {
					switch name {
					case "API error":
						http.Error(w, "denied", http.StatusForbidden)
						return
					case "cancel":
						cancel()
						return
					}
				}
				_, _ = io.WriteString(w, "<ListBucketResult><IsTruncated>true</IsTruncated>")
				if name != "missing" {
					_, _ = io.WriteString(w, "<NextContinuationToken>next</NextContinuationToken>")
				}
				writeListEntry(w, "a")
				_, _ = io.WriteString(w, "</ListBucketResult>")
			}))
			defer service.Close()
			c, err := (Config{Endpoint: service.URL, PathStyle: true}).Client(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			result, err := (Store{Client: c, Bucket: "test-bucket"}).List(ctx, "", func(string) bool { return true })
			if err == nil || result != nil || (name == "cancel" && !errors.Is(err, context.Canceled)) {
				t.Fatalf("returned partial/successful result %v, err %v", result, err)
			}
		})
	}
}

func TestOptionalProfilesAndIndependentStaticCredentials(t *testing.T) {
	setupSDKEnvironment(t)
	if err := os.WriteFile(os.Getenv("AWS_CONFIG_FILE"), []byte(""), 0600); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("expected clean HOME fixture")
	}
	conf := filepath.Join(t.TempDir(), "test-config")
	if err := os.WriteFile(conf, []byte("[profile selected]\nregion=eu-west-2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", conf)
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "")
	profile, err := (Config{Profile: "selected"}).Client(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if region := profile.Options().Region; region != "eu-west-2" {
		t.Fatalf("profile region: %s", region)
	}
	for i := range 2 {
		key, secret, token := fmt.Sprintf("FIXTURE_ACCESS_%d", i), fmt.Sprintf("FIXTURE_SECRET_%d", i), fmt.Sprintf("FIXTURE_TOKEN_%d", i)
		t.Setenv(key, key)
		t.Setenv(secret, secret)
		t.Setenv(token, token)
		c, err := (Config{AccessKeyEnv: key, SecretKeyEnv: secret, SessionTokenEnv: token}).Client(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		creds, err := c.Options().Credentials.Retrieve(t.Context())
		if err != nil || creds.AccessKeyID != key || creds.SecretAccessKey != secret || creds.SessionToken != token {
			t.Fatal("expected per-connection static credential values")
		}
	}
}

func TestRejectInvalidStorage(t *testing.T) {
	for _, c := range []Config{
		{Endpoint: "https://secret@example.test/"}, {Endpoint: "https://example.test/bucket"},
		{Endpoint: "https://example.test/?token=secret"}, {Endpoint: "https://example.test:70000"},
		{AccessKeyEnv: "TEST"}, {SessionTokenEnv: "TEST"},
		{AccessKeyEnv: "TEST", SecretKeyEnv: "TEST_TWO", Profile: "selected"},
	} {
		if err := c.Validate(); err == nil || strings.Contains(err.Error(), "secret@") || strings.Contains(err.Error(), "token=secret") {
			t.Errorf("expected sanitized error, got %v", err)
		}
	}
}
