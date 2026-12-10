package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/FractalJim/s3pop-server/backend"
)

const defaultPort = 5110

type serverConfig struct {
	Listen           string                    `json:"listen"`
	Port             int                       `json:"port"`
	ShutdownTimeout  int                       `json:"shutdownTimeout"`
	IdleTimeout      int                       `json:"idleTimeout"`
	OperationTimeout int                       `json:"operationTimeout"`
	Storage          map[string]backend.Config `json:"storage"`
	Mailboxes        map[string]mailboxConfig  `json:"mailboxes"`
	Auth             authConfig                `json:"auth"`
	State            *stateConfig              `json:"state"`
	TLS              *tlsSettings              `json:"tls"`
	AllowCleartext   bool                      `json:"allowCleartext"`
	Listeners        []listenerConfig          `json:"listeners"`
}

type listenerConfig struct {
	Host string `json:"host"`
	Port int    `json:"port"`
}

func parseConfig(data []byte) (serverConfig, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return serverConfig{}, errors.New("configuration must be a JSON object")
	}
	var single, multiple bool
	for name := range fields {
		switch strings.ToLower(name) {
		case "s3bucket", "s3endpoint", "s3forcepathstyle", "usermode", "keydivider", "basepath":
			return serverConfig{}, legacyConfigError()
		case "listen", "port":
			single = true
		case "listeners":
			multiple = true
		}
	}
	if single && multiple {
		return serverConfig{}, errors.New("listeners cannot be combined with top-level listen or port")
	}
	cfg := serverConfig{
		Listen: "127.0.0.1", Port: defaultPort, ShutdownTimeout: 30,
		IdleTimeout: 600, OperationTimeout: 300,
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		if strings.HasPrefix(err.Error(), "json: unknown field") {
			return serverConfig{}, err
		}
		return serverConfig{}, errors.New("configuration contains a value of the wrong type")
	}
	if multiple && len(cfg.Listeners) == 0 {
		return serverConfig{}, errors.New("listeners must contain at least one entry")
	}
	return cfg, nil
}

func legacyConfigError() error {
	return errors.New("legacy S3 configuration detected; use the new example, choose read-only or immutable to preserve source objects, and configure account-to-mailbox mappings")
}

func loadConfig(path string) (serverConfig, error) {
	for _, name := range []string{"S3POP_S3_BUCKET", "S3POP_S3_ENDPOINT", "S3POP_S3_FORCE_PATH_STYLE"} {
		if _, set := os.LookupEnv(name); set {
			return serverConfig{}, legacyConfigError()
		}
	}
	if path == "" {
		path = os.Getenv("S3POP_CONFIG")
	}
	if path == "" {
		path = "server-config.json"
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return serverConfig{}, fmt.Errorf("read configuration: %w", err)
	}
	return parseConfig(data)
}

func (cfg *serverConfig) applyListenOverrides(address string, port int) error {
	if len(cfg.Listeners) > 0 {
		if address != "" || port != 0 || os.Getenv("S3POP_LISTEN") != "" || os.Getenv("S3POP_PORT") != "" {
			return errors.New("listeners cannot be combined with listen or port overrides")
		}
		return nil
	}
	if address == "" {
		address = os.Getenv("S3POP_LISTEN")
	}
	if address != "" {
		cfg.Listen = address
	}
	if port == 0 {
		if value := os.Getenv("S3POP_PORT"); value != "" {
			var err error
			port, err = strconv.Atoi(value)
			if err != nil || port == 0 {
				return errors.New("S3POP_PORT must be a valid port number")
			}
		}
	}
	if port != 0 {
		cfg.Port = port
	}
	return nil
}

func (l listenerConfig) address() (string, error) {
	if l.Port < 1 || l.Port > 65535 {
		return "", errors.New("port must be between 1 and 65535")
	}
	if l.Host == "" || (net.ParseIP(l.Host) == nil && strings.ContainsAny(l.Host, "[]:/ \t\r\n")) {
		return "", errors.New("listen must be a hostname or unbracketed IP address")
	}
	return net.JoinHostPort(l.Host, strconv.Itoa(l.Port)), nil
}

func (cfg serverConfig) listenerConfigs() []listenerConfig {
	if len(cfg.Listeners) > 0 {
		return cfg.Listeners
	}
	return []listenerConfig{{Host: cfg.Listen, Port: cfg.Port}}
}

func (cfg serverConfig) addresses() ([]string, error) {
	var addresses []string
	seen := make(map[string]bool)
	for _, l := range cfg.listenerConfigs() {
		address, err := l.address()
		if err != nil {
			return nil, err
		}
		if seen[address] {
			return nil, errors.New("duplicate listener address")
		}
		seen[address] = true
		addresses = append(addresses, address)
	}
	return addresses, nil
}

func (cfg serverConfig) validateTimeouts() error {
	if cfg.IdleTimeout < 600 || cfg.IdleTimeout > 86400 {
		return errors.New("idleTimeout must be between 600 and 86400 seconds")
	}
	if cfg.OperationTimeout < 1 || cfg.OperationTimeout > 86400 || cfg.ShutdownTimeout < 1 || cfg.ShutdownTimeout > 86400 {
		return errors.New("operationTimeout and shutdownTimeout must be between 1 and 86400 seconds")
	}
	return nil
}

func buildServer(ctx context.Context, cfg serverConfig) (*popServer, error) {
	if _, err := cfg.addresses(); err != nil {
		return nil, err
	}
	if err := cfg.validateTimeouts(); err != nil {
		return nil, err
	}
	transport, err := cfg.transport()
	if err != nil {
		return nil, err
	}
	for name, connection := range cfg.Storage {
		if err := connection.Validate(); err != nil {
			return nil, fmt.Errorf("storage %q: %w", name, err)
		}
	}
	specs, err := resolveMailboxes(cfg.Storage, cfg.Mailboxes)
	if err != nil {
		return nil, err
	}
	if err := applyState(ctx, specs, cfg.State); err != nil {
		return nil, err
	}
	auth, err := buildAuthenticator(ctx, cfg.Auth, specs)
	if err != nil {
		return nil, err
	}
	return &popServer{
		auth: auth, idleTimeout: time.Duration(cfg.IdleTimeout) * time.Second,
		operationTimeout: time.Duration(cfg.OperationTimeout) * time.Second,
		transport:        transport,
	}, nil
}

func applyState(ctx context.Context, specs map[string]mailboxSpec, cfg *stateConfig) error {
	var state deletionState
	for name, spec := range specs {
		if !maildropModes[spec.mode].needsState {
			continue
		}
		if state == nil {
			var err error
			state, err = openState(ctx, cfg)
			if err != nil {
				return fmt.Errorf("mailbox %q: %w", name, err)
			}
		}
		spec.state = state
		specs[name] = spec
	}
	if cfg != nil && state == nil {
		return errors.New("the configured maildrop modes do not use a state backend; remove state")
	}
	return nil
}

// hashPassword reads from stdin to keep the password out of process arguments.
func hashPassword(input io.Reader, output io.Writer) error {
	data, err := io.ReadAll(io.LimitReader(input, 75))
	if err != nil {
		return errors.New("could not read password")
	}
	data = bytes.TrimSuffix(data, []byte("\n"))
	data = bytes.TrimSuffix(data, []byte("\r"))
	hash, err := configuredPasswordHash(data)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(output, hash)
	return err
}
