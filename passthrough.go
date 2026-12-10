package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"

	"github.com/FractalJim/s3pop-server/backend"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type sessionClientFactory func(string, string) *s3.Client

type credentialScope struct {
	spec   mailboxSpec
	client sessionClientFactory
}

type passThroughAuth struct {
	scopes map[string]credentialScope
}

var accessKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func newPassThroughAuth(_ context.Context, cfg authConfig, specs map[string]mailboxSpec) (authenticator, error) {
	if cfg.Users != nil || len(cfg.AccessKeys) == 0 {
		return nil, errors.New("s3-pass-through requires accessKeys mappings and cannot use configured users")
	}
	a := &passThroughAuth{scopes: make(map[string]credentialScope, len(cfg.AccessKeys))}
	factories := make(map[string]sessionClientFactory)
	for accessKey, mailbox := range cfg.AccessKeys {
		if !validUsername(accessKey) || !accessKeyPattern.MatchString(accessKey) {
			return nil, errors.New("invalid S3 access key identifier in accessKeys")
		}
		spec, exists := specs[mailbox]
		if !exists {
			return nil, fmt.Errorf("accessKeys references unknown mailbox %q", mailbox)
		}
		cfg := spec.provider
		if cfg.Profile != "" || cfg.AccessKeyEnv != "" || cfg.SecretKeyEnv != "" || cfg.SessionTokenEnv != "" {
			return nil, fmt.Errorf("mailbox %q: s3-pass-through cannot use a storage profile or server credential variables", mailbox)
		}
		if cfg.Endpoint != "" {
			endpoint, err := url.Parse(cfg.Endpoint)
			if err != nil || endpoint.Scheme != "https" {
				return nil, fmt.Errorf("mailbox %q: s3-pass-through requires an HTTPS storage endpoint", mailbox)
			}
		}
		factory := factories[spec.connection]
		if factory == nil {
			var err error
			factory, err = cfg.SessionClients()
			if err != nil {
				return nil, fmt.Errorf("mailbox %q: %w", mailbox, err)
			}
			factories[spec.connection] = factory
		}
		a.scopes[accessKey] = credentialScope{spec: spec, client: factory}
	}
	return a, nil
}

func (a *passThroughAuth) authenticate(ctx context.Context, user, secret string) (maildrop, error) {
	scope, ok := a.scopes[user]
	if !ok || secret == "" {
		return nil, errAuthentication
	}
	loc := scope.spec.layout.location
	source := backend.Store{Client: scope.client(user, secret), Bucket: loc.Bucket}
	if err := source.VerifyCredentials(ctx, loc.Prefix); err != nil {
		return nil, errAuthentication
	}
	return buildMaildrop(scope.spec, source), nil
}
