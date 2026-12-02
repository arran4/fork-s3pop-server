package backend

/*
    s3pop-server: An AWS S3 backed POP3 server
	Copyright (C) 2018 James W Matheson
	fractal.mango@gmail.com

    This program is free software: you can redistribute it and/or modify
    it under the terms of the GNU Affero General Public License as
    published by the Free Software Foundation, either version 3 of the
    License, or (at your option) any later version.

    This program is distributed in the hope that it will be useful,
    but WITHOUT ANY WARRANTY; without even the implied warranty of
    MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
    GNU Affero General Public License for more details.

    You should have received a copy of the GNU Affero General Public License
    along with this program.  If not, see <https://www.gnu.org/licenses/>.
*/
import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// Config describes one S3-compatible connection. Static credentials, when
// selected, are read from the named environment variables.
type Config struct {
	Endpoint          string `json:"endpoint"`
	CAFile            string `json:"caFile"`
	Region            string `json:"region"`
	PathStyle         bool   `json:"pathStyle"`
	Profile           string `json:"profile"`
	AccessKeyEnv      string `json:"accessKeyEnv"`
	SecretKeyEnv      string `json:"secretKeyEnv"`
	SessionTokenEnv   string `json:"sessionTokenEnv"`
	ConditionalDelete *bool  `json:"conditionalDelete"`
}

func (c Config) Validate() error {
	if c.Endpoint != "" {
		u, err := url.Parse(c.Endpoint)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" ||
			u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery ||
			strings.Contains(c.Endpoint, "#") || u.Opaque != "" {
			return errors.New("endpoint must be an HTTP(S) origin without credentials, path, query or fragment")
		}
		if port := u.Port(); port != "" {
			p, err := strconv.Atoi(port)
			if err != nil || p < 1 || p > 65535 {
				return errors.New("invalid endpoint port")
			}
		}
		if aws.ToBool(c.ConditionalDelete) && strings.HasSuffix(strings.TrimSuffix(strings.ToLower(u.Hostname()), "."), ".r2.cloudflarestorage.com") {
			return errors.New("R2 does not support conditional DeleteObject; use immutable or read-only")
		}
	}
	if (c.AccessKeyEnv == "") != (c.SecretKeyEnv == "") || (c.SessionTokenEnv != "" && c.AccessKeyEnv == "") {
		return errors.New("static credentials require both accessKeyEnv and secretKeyEnv")
	}
	if c.Profile != "" && c.AccessKeyEnv != "" {
		return errors.New("profile cannot be combined with static credential variables")
	}
	if c.CAFile != "" && strings.HasPrefix(c.Endpoint, "http:") {
		return errors.New("caFile requires HTTPS storage")
	}
	return nil
}

// Namespace identifies the service for mailbox identity and locking. A custom
// endpoint must be spelled consistently for all connections to the same service.
func (c Config) Namespace() string {
	if c.Endpoint == "" {
		return "aws:s3"
	}
	u, _ := url.Parse(c.Endpoint)
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	port := u.Port()
	if (port == "80" && u.Scheme == "http") || (port == "443" && u.Scheme == "https") {
		port = ""
	}
	if port == "" && u.Scheme == "https" &&
		(host == "s3.amazonaws.com" || (strings.HasPrefix(host, "s3.") && strings.HasSuffix(host, ".amazonaws.com"))) {
		return "aws:s3"
	}
	return net.JoinHostPort(host, port)
}

func (c Config) CanDeleteConditionally() bool {
	if c.ConditionalDelete != nil {
		return *c.ConditionalDelete
	}
	return c.Namespace() == "aws:s3"
}

// Client deliberately ignores SDK endpoint overrides so that the endpoint used
// for all requests agrees with the configured mailbox identity.
func (c Config) Client(ctx context.Context) (*s3.Client, error) {
	client, err := c.httpClient()
	if err != nil {
		return nil, err
	}
	var options []func(*config.LoadOptions) error
	if c.Region != "" {
		options = append(options, config.WithRegion(c.Region))
	}
	if c.Profile != "" {
		options = append(options, config.WithSharedConfigProfile(c.Profile))
	}
	if c.AccessKeyEnv != "" {
		accessKey, secretKey := os.Getenv(c.AccessKeyEnv), os.Getenv(c.SecretKeyEnv)
		token := os.Getenv(c.SessionTokenEnv)
		if accessKey == "" || secretKey == "" || (c.SessionTokenEnv != "" && token == "") {
			return nil, errors.New("missing values for configured static credential environment variables")
		}
		options = append(options, config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(accessKey, secretKey, token)))
	}
	cfg, err := config.LoadDefaultConfig(ctx, options...)
	if err != nil {
		// The SDK's diagnostics can include the contents of malformed config files.
		return nil, errors.New("could not load SDK configuration; check AWS environment and selected profile")
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	return s3.NewFromConfig(cfg, c.clientOptions(client)), nil
}

// SessionClients builds clients using only the supplied access key pairs.
// It never loads AWS configuration or consults ambient credential providers.
func (c Config) SessionClients() (func(string, string) *s3.Client, error) {
	client, err := c.httpClient()
	if err != nil {
		return nil, err
	}
	apply := c.clientOptions(client)
	region := c.Region
	if region == "" {
		region = "us-east-1"
	}
	return func(accessKey, secret string) *s3.Client {
		return s3.New(s3.Options{
			Region: region, Credentials: credentials.NewStaticCredentialsProvider(accessKey, secret, ""),
		}, apply)
	}, nil
}

var s3HTTPClient = &http.Client{
	Transport: &http.Transport{
		Proxy:             http.ProxyFromEnvironment,
		DialContext:       (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2: true, TLSHandshakeTimeout: 10 * time.Second,
		MaxIdleConns: 100, IdleConnTimeout: 90 * time.Second, DisableCompression: true,
	},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (c Config) httpClient() (*http.Client, error) {
	if c.CAFile == "" {
		return s3HTTPClient, nil
	}
	certs, err := os.ReadFile(c.CAFile)
	if err != nil {
		return nil, errors.New("cannot read storage caFile")
	}
	roots, err := x509.SystemCertPool()
	if err != nil {
		return nil, errors.New("cannot load system root certificates for storage HTTPS")
	}
	if !roots.AppendCertsFromPEM(certs) {
		return nil, errors.New("storage caFile must contain a PEM certificate")
	}
	transport := s3HTTPClient.Transport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	return &http.Client{Transport: transport, CheckRedirect: s3HTTPClient.CheckRedirect}, nil
}

func (c Config) clientOptions(client *http.Client) func(*s3.Options) {
	return func(o *s3.Options) {
		o.BaseEndpoint = nil
		if c.Endpoint != "" {
			o.BaseEndpoint = aws.String(strings.TrimSuffix(c.Endpoint, "/"))
		}
		o.UsePathStyle = c.PathStyle
		o.ClientLogMode = 0
		o.Logger = nil
		o.HTTPClient = client
	}
}

type Object struct {
	Key      string
	ETag     string
	Size     int64
	Modified time.Time
}

type Store struct {
	Client *s3.Client
	Bucket string
}

// VerifyCredentials checks that listing the configured scope works signed
// and that the same operation requires authentication on this endpoint.
func (s Store) VerifyCredentials(ctx context.Context, prefix string) error {
	probe := &s3.ListObjectsV2Input{
		Bucket: aws.String(s.Bucket), Prefix: aws.String(prefix), MaxKeys: aws.Int32(1), EncodingType: types.EncodingTypeUrl,
	}
	page, err := s.Client.ListObjectsV2(ctx, probe)
	if err != nil || page.IsTruncated == nil {
		return errors.New("signed listing did not authenticate")
	}
	options := s.Client.Options()
	options.Credentials = aws.AnonymousCredentials{}
	_, err = s3.New(options).ListObjectsV2(ctx, probe)
	var status interface{ HTTPStatusCode() int }
	if !errors.As(err, &status) || (status.HTTPStatusCode() != http.StatusUnauthorized && status.HTTPStatusCode() != http.StatusForbidden) {
		return errors.New("listing scope did not reject anonymous access")
	}
	return nil
}

func (s Store) List(ctx context.Context, prefix string, accept func(string) bool) ([]Object, error) {
	var objects []Object
	keys := make(map[string]Object)
	tokens := make(map[string]bool)
	input := &s3.ListObjectsV2Input{
		Bucket: aws.String(s.Bucket), Prefix: aws.String(prefix), EncodingType: types.EncodingTypeUrl,
	}
	for {
		page, err := s.Client.ListObjectsV2(ctx, input)
		if err != nil {
			return nil, fmt.Errorf("list objects: %w", err)
		}
		if page.IsTruncated == nil {
			return nil, errors.New("storage listing omitted its pagination status")
		}
		for _, entry := range page.Contents {
			key := aws.ToString(entry.Key)
			if page.EncodingType == types.EncodingTypeUrl {
				key, err = url.QueryUnescape(key)
				if err != nil {
					return nil, errors.New("storage returned an invalid encoded object key")
				}
			}
			if key == "" {
				return nil, errors.New("storage returned an invalid encoded object key")
			}
			if !accept(key) {
				continue
			}
			etag := aws.ToString(entry.ETag)
			if len(etag) < 3 || etag[0] != '"' || etag[len(etag)-1] != '"' ||
				strings.ContainsAny(etag[1:len(etag)-1], "\"\r\n") ||
				entry.LastModified == nil || entry.Size == nil || *entry.Size < 0 {
				return nil, errors.New("storage listing omitted a strong ETag, modification time or size")
			}
			object := Object{Key: key, ETag: etag, Size: *entry.Size, Modified: entry.LastModified.UTC().Truncate(time.Second)}
			if previous, exists := keys[key]; exists {
				if previous != object {
					return nil, errors.New("object changed during pagination")
				}
				continue
			}
			objects = append(objects, object)
			keys[key] = object
		}
		if !aws.ToBool(page.IsTruncated) {
			return objects, nil
		}
		token := aws.ToString(page.NextContinuationToken)
		if token == "" || tokens[token] {
			return nil, errors.New("storage returned a missing or repeated continuation token")
		}
		tokens[token] = true
		input.ContinuationToken = page.NextContinuationToken
	}
}

func sameObject(object Object, etag *string, length *int64, modified *time.Time) bool {
	return aws.ToString(etag) == object.ETag && length != nil && *length == object.Size &&
		modified != nil && object.Modified.Equal(modified.Truncate(time.Second))
}

func (s Store) Open(ctx context.Context, object Object) (io.ReadCloser, error) {
	out, err := s.Client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.Bucket), Key: aws.String(object.Key), IfMatch: aws.String(object.ETag),
	})
	if err != nil {
		return nil, fmt.Errorf("get object: %w", err)
	}
	if !sameObject(object, out.ETag, out.ContentLength, out.LastModified) {
		_ = out.Body.Close()
		return nil, errors.New("object changed after listing")
	}
	return out.Body, nil
}

func (s Store) Delete(ctx context.Context, object Object) error {
	current, err := s.Client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s.Bucket), Key: aws.String(object.Key), IfMatch: aws.String(object.ETag),
	})
	if err != nil {
		return fmt.Errorf("check object before delete: %w", err)
	}
	if !sameObject(object, current.ETag, current.ContentLength, current.LastModified) {
		return errors.New("object changed after listing")
	}
	_, err = s.Client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(s.Bucket), Key: aws.String(object.Key), IfMatch: aws.String(object.ETag),
	})
	if err != nil {
		return fmt.Errorf("delete object: %w", err)
	}
	return nil
}
