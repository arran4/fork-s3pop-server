package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/FractalJim/s3pop-server/backend"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"golang.org/x/crypto/bcrypt"
)

type authenticator interface {
	authenticate(context.Context, string, string) (maildrop, error)
}

type authConfig struct {
	Type       string                   `json:"type"`
	Users      map[string]accountConfig `json:"users"`
	AccessKeys map[string]string        `json:"accessKeys"`
}

type accountConfig struct {
	PasswordHash string `json:"passwordHash"`
	Mailbox      string `json:"mailbox"`
}

type configuredAccount struct {
	hash []byte
	drop maildrop
}

type configuredAuth struct {
	users   map[string]configuredAccount
	unknown []byte
}

var errAuthentication = errors.New("authentication failed")

var authFactories = map[string]func(context.Context, authConfig, map[string]mailboxSpec) (authenticator, error){
	"configured":      newConfiguredAuth,
	"s3-pass-through": newPassThroughAuth,
}

func buildAuthenticator(ctx context.Context, cfg authConfig, specs map[string]mailboxSpec) (authenticator, error) {
	if cfg.Type == "" {
		cfg.Type = "configured"
	}
	build, ok := authFactories[cfg.Type]
	if !ok {
		return nil, errors.New("unsupported auth type")
	}
	return build(ctx, cfg, specs)
}

func configuredPasswordHash(password []byte) (string, error) {
	if len(password) == 0 || len(password) > 72 || strings.ContainsAny(string(password), "\x00\r\n") {
		return "", errors.New("password must contain 1–72 bytes without NUL, CR or LF")
	}
	hash, err := bcrypt.GenerateFromPassword(password, 12)
	return string(hash), err
}

func newConfiguredAuth(ctx context.Context, cfg authConfig, specs map[string]mailboxSpec) (authenticator, error) {
	if cfg.AccessKeys != nil {
		return nil, errors.New("accessKeys is only supported with s3-pass-through authentication")
	}
	if len(cfg.Users) == 0 {
		return nil, errors.New("configured authentication requires at least one user with a bcrypt password hash and mailbox")
	}
	auth := &configuredAuth{users: make(map[string]configuredAccount, len(cfg.Users))}
	clients := make(map[string]*s3.Client)
	for username, user := range cfg.Users {
		if !validUsername(username) {
			return nil, errors.New("configured username must be a nonempty printable ASCII token")
		}
		if !validPasswordHash(user.PasswordHash) {
			return nil, errors.New("invalid bcrypt password hash; generate a hash using -hash-password (cost 10–16)")
		}
		spec, ok := specs[user.Mailbox]
		if !ok {
			return nil, fmt.Errorf("configured user references unknown mailbox %q", user.Mailbox)
		}
		client := clients[spec.connection]
		if client == nil {
			var err error
			client, err = spec.provider.Client(ctx)
			if err != nil {
				return nil, fmt.Errorf("storage %q: %w", spec.connection, err)
			}
			clients[spec.connection] = client
		}
		source := backend.Store{Client: client, Bucket: spec.layout.location.Bucket}
		hash := []byte(user.PasswordHash)
		auth.users[username] = configuredAccount{hash: hash, drop: buildMaildrop(spec, source)}
		if auth.unknown == nil {
			auth.unknown = hash
		}
	}
	return auth, nil
}

func validPasswordHash(hash string) bool {
	if len(hash) != 60 || (hash[:4] != "$2a$" && hash[:4] != "$2b$" && hash[:4] != "$2y$") || hash[6] != '$' {
		return false
	}
	for _, b := range hash[7:] {
		if !strings.ContainsRune("./ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789", b) {
			return false
		}
	}
	cost, err := bcrypt.Cost([]byte(hash))
	return err == nil && cost >= 10 && cost <= 16
}

func (a *configuredAuth) authenticate(ctx context.Context, user, password string) (maildrop, error) {
	if err := ctx.Err(); err != nil {
		return nil, errAuthentication
	}
	if len(password) == 0 || len(password) > 72 {
		return nil, errAuthentication
	}
	account, ok := a.users[user]
	if !ok {
		_ = bcrypt.CompareHashAndPassword(a.unknown, []byte(password))
		return nil, errAuthentication
	}
	if err := bcrypt.CompareHashAndPassword(account.hash, []byte(password)); err != nil || ctx.Err() != nil {
		return nil, errAuthentication
	}
	return account.drop, nil
}

func validUsername(username string) bool {
	if len(username) == 0 || len(username) > 248 {
		return false
	}
	for _, b := range []byte(username) {
		if b < '!' || b > '~' {
			return false
		}
	}
	return true
}
