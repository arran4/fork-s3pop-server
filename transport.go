package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"time"
)

type tlsSettings struct {
	Mode     string `json:"mode"`
	CertFile string `json:"certFile"`
	KeyFile  string `json:"keyFile"`
}

type popTransport struct {
	mode   string
	config *tls.Config
}

func (cfg serverConfig) transport() (popTransport, error) {
	if cfg.TLS == nil {
		if cfg.Auth.Type == "s3-pass-through" {
			return popTransport{}, errors.New("s3-pass-through requires implicit TLS or STLS")
		}
		if !cfg.AllowCleartext {
			for _, l := range cfg.listenerConfigs() {
				ip := net.ParseIP(l.Host)
				if ip == nil || !ip.IsLoopback() {
					return popTransport{}, errors.New("non-loopback or hostname listeners require TLS or explicit allowCleartext")
				}
			}
		}
		return popTransport{}, nil
	}
	if cfg.AllowCleartext {
		return popTransport{}, errors.New("allowCleartext cannot be set on a TLS listener")
	}
	mode := cfg.TLS.Mode
	if mode == "" {
		mode = "implicit"
	}
	if mode != "implicit" && mode != "stls" {
		return popTransport{}, errors.New("unsupported TLS mode; use implicit or stls")
	}
	if cfg.TLS.CertFile == "" || cfg.TLS.KeyFile == "" {
		return popTransport{}, errors.New("TLS requires both certFile and keyFile")
	}
	cert, err := tls.LoadX509KeyPair(cfg.TLS.CertFile, cfg.TLS.KeyFile)
	if err != nil {
		return popTransport{}, errors.New("cannot load TLS PEM certificate and key; check their contents, paths and permissions")
	}
	return popTransport{mode: mode, config: &tls.Config{
		MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert},
	}}, nil
}

func (s *pop3Session) upgradeTLS(ctx context.Context) error {
	conn := tls.Server(s.conn, s.server.transport.config)
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	if err := conn.HandshakeContext(ctx); err != nil {
		return err
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return err
	}
	s.conn = conn
	s.reader = bufio.NewReader(conn)
	s.writer = bufio.NewWriter(conn)
	s.encrypted = true
	return nil
}

func (s *pop3Session) authAllowed() bool {
	return s.encrypted || s.server.transport.mode == ""
}

func (s *pop3Session) advertiseSTLS() bool {
	return s.server.transport.mode == "stls" && s.drop == nil && !s.encrypted
}

func (s *pop3Session) capa() error {
	if err := s.line("+OK Capability list follows\r\nTOP\r\nUIDL"); err != nil {
		return err
	}
	if s.authAllowed() {
		if err := s.line("USER"); err != nil {
			return err
		}
	}
	if s.advertiseSTLS() {
		if err := s.line("STLS"); err != nil {
			return err
		}
	}
	return s.line(".")
}

func (s *pop3Session) stls(ctx context.Context) (bool, error) {
	if !s.advertiseSTLS() {
		return false, s.line("-ERR STLS unavailable")
	}
	if s.reader.Buffered() > 0 {
		return true, s.line("-ERR STLS must not be pipelined")
	}
	if err := s.line("+OK begin TLS"); err != nil {
		return true, err
	}
	if err := s.writer.Flush(); err != nil {
		return true, err
	}
	return false, s.upgradeTLS(ctx)
}
