package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const maxCommandLength = 255

type popServer struct {
	auth             authenticator
	idleTimeout      time.Duration
	operationTimeout time.Duration
	transport        popTransport
	locks            sync.Map
	sessionID        atomic.Uint64
}

type pop3Session struct {
	server    *popServer
	conn      net.Conn
	reader    *bufio.Reader
	writer    *bufio.Writer
	id        uint64
	pending   string
	drop      maildropSnapshot
	release   func()
	deleted   []bool
	sizes     []messageSize
	encrypted bool
}

type messageSize struct {
	octets int64
	known  bool
}

func (s *popServer) handleClient(ctx context.Context, conn net.Conn) {
	session := &pop3Session{
		server: s, conn: conn, id: s.sessionID.Add(1),
		reader: bufio.NewReader(conn), writer: bufio.NewWriter(conn),
	}
	defer func() {
		_ = conn.Close()
		if session.release != nil {
			session.release()
		}
	}()
	if s.transport.mode == "implicit" {
		op, cancel := context.WithTimeout(ctx, s.operationTimeout)
		err := session.upgradeTLS(op)
		cancel()
		if err != nil {
			return
		}
	}
	if err := session.conn.SetWriteDeadline(time.Now().Add(s.operationTimeout)); err != nil {
		return
	}
	if session.line("+OK S3 POP3 ready") != nil || session.writer.Flush() != nil {
		return
	}
	for {
		if err := session.conn.SetReadDeadline(time.Now().Add(s.idleTimeout)); err != nil {
			return
		}
		raw, err := session.reader.ReadSlice('\n')
		if err != nil && err != bufio.ErrBufferFull {
			return
		}
		deadline := time.Now().Add(s.operationTimeout)
		if err := session.conn.SetWriteDeadline(deadline); err != nil {
			return
		}
		if len(raw) > maxCommandLength || !strings.HasSuffix(string(raw), eol) {
			if session.line("-ERR invalid command line") == nil {
				_ = session.writer.Flush()
			}
			return
		}
		op, cancel := context.WithDeadline(ctx, deadline)
		quit, err := session.command(op, string(raw[:len(raw)-len(eol)]))
		cancel()
		if err != nil || session.writer.Flush() != nil {
			return
		}
		if quit {
			if session.encrypted {
				_ = session.conn.Close()
			}
			return
		}
	}
}

func (s *pop3Session) line(format string, args ...any) error {
	_, err := fmt.Fprintf(s.writer, format+eol, args...)
	return err
}

func (s *pop3Session) command(ctx context.Context, line string) (bool, error) {
	word, rest, _ := strings.Cut(line, " ")
	command := strings.ToUpper(word)
	username := s.pending
	s.pending = ""
	if strings.ContainsAny(line, "\x00\r\n") {
		return false, s.line("-ERR invalid command")
	}
	args := strings.Fields(rest)
	switch command {
	case "CAPA":
		if len(args) != 0 {
			return false, s.line("-ERR invalid arguments")
		}
		return false, s.capa()
	case "STLS":
		if len(args) != 0 {
			return false, s.line("-ERR invalid arguments")
		}
		return s.stls(ctx)
	case "QUIT":
		if len(args) != 0 {
			return false, s.line("-ERR invalid arguments")
		}
		return true, s.quit(ctx)
	case "USER":
		if !s.authAllowed() {
			return false, s.line("-ERR TLS required")
		}
		if s.drop != nil {
			return false, s.line("-ERR command not valid in TRANSACTION")
		}
		if len(args) != 1 || !validUsername(args[0]) {
			return false, s.line("-ERR invalid username")
		}
		s.pending = args[0]
		return false, s.line("+OK send password")
	case "PASS":
		if !s.authAllowed() {
			return false, s.line("-ERR TLS required")
		}
		if s.drop != nil || username == "" {
			return false, s.line("-ERR send USER before PASS")
		}
		return false, s.login(ctx, username, rest)
	}
	if s.drop == nil {
		return false, s.line("-ERR authenticate first")
	}
	return false, s.transaction(ctx, command, args)
}

func (s *pop3Session) login(ctx context.Context, user, password string) error {
	drop, err := s.server.auth.authenticate(ctx, user, password)
	if err != nil {
		return s.line("-ERR authentication failed")
	}
	key := drop.lockKey()
	if _, busy := s.server.locks.LoadOrStore(key, struct{}{}); busy {
		return s.line("-ERR maildrop locked")
	}
	snapshot, err := drop.open(ctx)
	if err != nil {
		s.server.locks.Delete(key)
		log.Printf("session %d: could not open maildrop", s.id)
		return s.line("-ERR unable to open maildrop")
	}
	s.release = func() { s.server.locks.Delete(key) }
	s.drop = snapshot
	s.deleted = make([]bool, len(snapshot.UIDLs()))
	s.sizes = make([]messageSize, len(s.deleted))
	return s.line("+OK maildrop ready")
}

func (s *pop3Session) quit(ctx context.Context) error {
	if s.drop != nil {
		var marks []int
		for i, deleted := range s.deleted {
			if deleted {
				marks = append(marks, i)
			}
		}
		if len(marks) > 0 {
			if err := s.drop.commit(ctx, marks); err != nil {
				log.Printf("session %d: maildrop update failed", s.id)
				return s.line("-ERR one or more marked messages could not be deleted")
			}
		}
	}
	return s.line("+OK signing off")
}

func (s *pop3Session) transaction(ctx context.Context, command string, args []string) error {
	switch command {
	case "STAT", "RSET", "NOOP":
		if len(args) != 0 {
			return s.line("-ERR invalid arguments")
		}
		switch command {
		case "STAT":
			return s.stat(ctx)
		case "RSET":
			clear(s.deleted)
		}
		return s.line("+OK")
	case "LIST", "UIDL":
		if len(args) == 0 {
			return s.scan(ctx, command)
		}
		if len(args) != 1 {
			return s.line("-ERR invalid arguments")
		}
		index, ok := s.messageIndex(args[0])
		if !ok {
			return s.line("-ERR no such message")
		}
		if command == "UIDL" {
			return s.line("+OK %d %s", index+1, s.drop.UIDLs()[index])
		}
		size, err := s.size(ctx, index)
		if err != nil {
			return s.line("-ERR unable to read message")
		}
		return s.line("+OK %d %d", index+1, size)
	case "DELE", "RETR", "TOP":
		expected := 1
		if command == "TOP" {
			expected = 2
		}
		if len(args) != expected {
			return s.line("-ERR invalid arguments")
		}
		index, ok := s.messageIndex(args[0])
		if !ok {
			return s.line("-ERR no such message")
		}
		switch command {
		case "DELE":
			if !s.drop.canDelete() {
				return s.line("-ERR maildrop is read-only")
			}
			s.deleted[index] = true
			return s.line("+OK message marked")
		case "TOP":
			lines, ok := decimal(args[1])
			if !ok {
				return s.line("-ERR invalid line count")
			}
			return s.sendMessage(ctx, index, lines)
		default:
			return s.sendMessage(ctx, index, -1)
		}
	default:
		return s.line("-ERR unknown command")
	}
}

func decimal(token string) (int, bool) {
	for _, ch := range token {
		if ch < '0' || ch > '9' {
			return 0, false
		}
	}
	number, err := strconv.Atoi(token)
	return number, err == nil
}

func (s *pop3Session) messageIndex(token string) (int, bool) {
	number, ok := decimal(token)
	index := number - 1
	return index, ok && index >= 0 && index < len(s.deleted) && !s.deleted[index]
}

func (s *pop3Session) size(ctx context.Context, index int) (int64, error) {
	if s.sizes[index].known {
		return s.sizes[index].octets, nil
	}
	reader, err := s.drop.retrieve(ctx, index)
	if err != nil {
		return 0, err
	}
	defer func() { _ = reader.Close() }()
	size, err := streamMessage(io.Discard, reader, -1, false)
	if err == nil {
		s.sizes[index] = messageSize{octets: size, known: true}
	}
	return size, err
}

func (s *pop3Session) totals(ctx context.Context) (int, int64, error) {
	var count int
	var total int64
	for index, deleted := range s.deleted {
		if deleted {
			continue
		}
		size, err := s.size(ctx, index)
		if err != nil {
			return 0, 0, err
		}
		count++
		total += size
	}
	return count, total, nil
}

func (s *pop3Session) stat(ctx context.Context) error {
	count, size, err := s.totals(ctx)
	if err != nil {
		return s.line("-ERR unable to read maildrop")
	}
	return s.line("+OK %d %d", count, size)
}

func (s *pop3Session) scan(ctx context.Context, command string) error {
	if command == "LIST" {
		count, size, err := s.totals(ctx)
		if err != nil {
			return s.line("-ERR unable to read maildrop")
		}
		if err := s.line("+OK %d messages (%d octets)", count, size); err != nil {
			return err
		}
	} else if err := s.line("+OK unique-ID listing follows"); err != nil {
		return err
	}
	for index, deleted := range s.deleted {
		if deleted {
			continue
		}
		var err error
		if command == "LIST" {
			err = s.line("%d %d", index+1, s.sizes[index].octets)
		} else {
			err = s.line("%d %s", index+1, s.drop.UIDLs()[index])
		}
		if err != nil {
			return err
		}
	}
	return s.line(".")
}

func (s *pop3Session) sendMessage(ctx context.Context, index, bodyLimit int) error {
	reader, err := s.drop.retrieve(ctx, index)
	if err != nil {
		return s.line("-ERR unable to read message")
	}
	defer func() { _ = reader.Close() }()
	if err := s.line("+OK message follows"); err != nil {
		return err
	}
	size, err := streamMessage(s.writer, reader, bodyLimit, true)
	if err != nil {
		// Once a multiline response has begun, closing signals an incomplete
		// message. A terminator would falsely report successful delivery.
		log.Printf("session %d: message transfer incomplete", s.id)
		return err
	}
	if bodyLimit < 0 {
		s.sizes[index] = messageSize{octets: size, known: true}
	}
	return s.line(".")
}
