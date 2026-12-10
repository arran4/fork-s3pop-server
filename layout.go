package main

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/FractalJim/s3pop-server/backend"
)

type mailboxConfig struct {
	Storage      string `json:"storage"`
	Bucket       string `json:"bucket"`
	Prefix       string `json:"prefix"`
	Recipient    string `json:"recipient"`
	Suffix       string `json:"suffix"`
	Nonrecursive bool   `json:"nonrecursive"`
	Mode         string `json:"mode"`
}

type mailboxLocation struct {
	Namespace string
	Bucket    string
	Prefix    string
}

type mailboxLayout struct {
	location     mailboxLocation
	suffix       string
	nonrecursive bool
}

func (l mailboxLayout) accepts(key string) bool {
	relative, matches := strings.CutPrefix(key, l.location.Prefix)
	return matches && relative != "" && !strings.HasSuffix(key, "/") &&
		strings.HasSuffix(relative, l.suffix) && (!l.nonrecursive || !strings.Contains(relative, "/"))
}

type mailboxSpec struct {
	layout     mailboxLayout
	connection string
	provider   backend.Config
	mode       string
	state      deletionState
}

var recipientSegment = regexp.MustCompile(`^[A-Za-z0-9_@+.-]+$`)
var bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

func resolveLayout(cfg mailboxConfig, connection backend.Config) (mailboxLayout, error) {
	if !bucketName.MatchString(cfg.Bucket) || strings.Contains(cfg.Bucket, "..") || strings.HasSuffix(cfg.Bucket, "--x-s3") {
		return mailboxLayout{}, errors.New("bucket must name a general-purpose S3-compatible bucket")
	}
	prefix := cfg.Prefix
	if cfg.Recipient != "" {
		if !recipientSegment.MatchString(cfg.Recipient) || cfg.Recipient == "." || cfg.Recipient == ".." {
			return mailboxLayout{}, errors.New("recipient must be a safe literal single key segment")
		}
		if prefix != "" && !strings.HasSuffix(prefix, "/") {
			return mailboxLayout{}, errors.New("recipient base prefix must end in /")
		}
		prefix += cfg.Recipient + "/"
	}
	if len(prefix) >= 1024 || !utf8.ValidString(prefix) || strings.ContainsAny(prefix, "\x00\r\n") {
		return mailboxLayout{}, errors.New("invalid S3 prefix")
	}
	if strings.ContainsAny(cfg.Suffix, "/\x00\r\n") {
		return mailboxLayout{}, errors.New("suffix must be a literal filename suffix")
	}
	return mailboxLayout{
		location: mailboxLocation{Namespace: connection.Namespace(), Bucket: cfg.Bucket, Prefix: prefix},
		suffix:   cfg.Suffix, nonrecursive: cfg.Nonrecursive,
	}, nil
}

func resolveMailboxes(connections map[string]backend.Config, configured map[string]mailboxConfig) (map[string]mailboxSpec, error) {
	if len(connections) == 0 || len(configured) == 0 {
		return nil, errors.New("configure at least one storage connection and one mailbox")
	}
	specs := make(map[string]mailboxSpec, len(configured))
	for name, cfg := range configured {
		if name == "" {
			return nil, errors.New("mailbox name must not be empty")
		}
		if cfg.Storage == "" && len(connections) == 1 {
			for key := range connections {
				cfg.Storage = key
			}
		}
		connection, exists := connections[cfg.Storage]
		if !exists || cfg.Storage == "" {
			return nil, fmt.Errorf("mailbox %q must name a configured storage connection", name)
		}
		layout, err := resolveLayout(cfg, connection)
		if err != nil {
			return nil, fmt.Errorf("mailbox %q: %w", name, err)
		}
		mode := cfg.Mode
		if mode == "" {
			mode = "direct"
		}
		if err := validateMaildropMode(mode, connection); err != nil {
			return nil, fmt.Errorf("mailbox %q: %w", name, err)
		}
		for previousName, previous := range specs {
			a, b := layout.location, previous.layout.location
			if a.Namespace != b.Namespace || a.Bucket != b.Bucket {
				continue
			}
			if layout == previous.layout && mode == previous.mode {
				continue
			}
			if strings.HasPrefix(a.Prefix, b.Prefix) || strings.HasPrefix(b.Prefix, a.Prefix) {
				return nil, fmt.Errorf("mailboxes %q and %q select overlapping objects; map shared accounts to the same mailbox", name, previousName)
			}
		}
		specs[name] = mailboxSpec{layout: layout, connection: cfg.Storage, provider: connection, mode: mode}
	}
	return specs, nil
}
