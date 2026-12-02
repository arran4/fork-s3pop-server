package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FractalJim/s3pop-server/backend"
	"golang.org/x/crypto/bcrypt"
)

type fakeSource struct {
	mu        sync.Mutex
	objects   map[string]string
	deletes   []string
	fail      string
	failList  bool
	retrieved int
}

func (f *fakeSource) List(_ context.Context, _ string, accept func(string) bool) ([]backend.Object, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failList {
		return nil, errors.New("listing failed")
	}
	var objects []backend.Object
	for key, message := range f.objects {
		if accept(key) {
			objects = append(objects, backend.Object{Key: key, ETag: message, Size: int64(len(message))})
		}
	}
	return objects, nil
}

func (f *fakeSource) Open(_ context.Context, o backend.Object) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retrieved++
	message, ok := f.objects[o.Key]
	if !ok || message != o.ETag {
		return nil, errors.New("object changed")
	}
	return io.NopCloser(strings.NewReader(message)), nil
}

func (f *fakeSource) erase(_ context.Context, o backend.Object) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletes = append(f.deletes, o.Key)
	if o.Key == f.fail || f.objects[o.Key] != o.ETag {
		return errors.New("delete failed")
	}
	delete(f.objects, o.Key)
	return nil
}

type testAuth map[string]maildrop

func (a testAuth) authenticate(_ context.Context, user, password string) (maildrop, error) {
	if a[user] == nil || password != "test password" {
		return nil, errAuthentication
	}
	return a[user], nil
}

type popClient struct {
	conn net.Conn
	r    *bufio.Reader
	done chan struct{}
}

func connect(t *testing.T, s *popServer) *popClient {
	t.Helper()
	server, client := net.Pipe()
	c := &popClient{conn: client, r: bufio.NewReader(client), done: make(chan struct{})}
	go func() {
		defer close(c.done)
		s.handleClient(context.Background(), server)
	}()
	t.Cleanup(c.close)
	if err := client.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	c.expect(t, "", "+OK S3 POP3 ready")
	return c
}

func (c *popClient) close() {
	_ = c.conn.Close()
	<-c.done
}

func (c *popClient) read(t *testing.T) string {
	t.Helper()
	response, err := c.r.ReadString('\n')
	if err != nil {
		t.Fatalf("read POP3 response: %v", err)
	}
	if !strings.HasSuffix(response, eol) {
		t.Fatalf("response lacks CRLF: %q", response)
	}
	return strings.TrimSuffix(response, eol)
}

func (c *popClient) send(t *testing.T, command string) string {
	t.Helper()
	if _, err := io.WriteString(c.conn, command+eol); err != nil {
		t.Fatal(err)
	}
	return c.read(t)
}

func (c *popClient) expect(t *testing.T, command, want string) {
	t.Helper()
	var got string
	if command == "" {
		got = c.read(t)
	} else {
		got = c.send(t, command)
	}
	if got != want {
		t.Fatalf("%s: got %q, want %q", strings.Split(command, " ")[0], got, want)
	}
}

func (c *popClient) login(t *testing.T, user string) {
	t.Helper()
	c.expect(t, "USER "+user, "+OK send password")
	c.expect(t, "PASS test password", "+OK maildrop ready")
}

func (c *popClient) multiline(t *testing.T, command, status string) []string {
	t.Helper()
	c.expect(t, command, status)
	var lines []string
	for line := c.read(t); line != "."; line = c.read(t) {
		lines = append(lines, line)
	}
	return lines
}

func newTestServer(source *fakeSource) *popServer {
	layout := mailboxLayout{location: mailboxLocation{Bucket: "test-mail", Prefix: "mail/"}}
	drop := &objectMaildrop{source: source, layout: layout, erase: source.erase}
	alias := &objectMaildrop{source: source, layout: layout, erase: source.erase}
	independent := &objectMaildrop{source: source, layout: mailboxLayout{location: mailboxLocation{Bucket: "test-mail", Prefix: "other/"}}}
	return &popServer{
		auth:        testAuth{"user": drop, "alias": alias, "other": independent},
		idleTimeout: time.Second, operationTimeout: time.Second,
	}
}

func TestSessionTransactions(t *testing.T) {
	source := &fakeSource{objects: map[string]string{"mail/a/test.eml": "first\n", "mail/b/test.eml": "second\n", "other/one": "other"}}
	s := newTestServer(source)
	first, second, third := connect(t, s), connect(t, s), connect(t, s)
	first.expect(t, "STAT", "-ERR authenticate first")
	first.expect(t, "PASS test password", "-ERR send USER before PASS")
	first.expect(t, "USER user", "+OK send password")
	first.expect(t, "PASS wrong password", "-ERR authentication failed")
	first.login(t, "user")
	second.expect(t, "USER alias", "+OK send password")
	second.expect(t, "PASS test password", "-ERR maildrop locked")
	third.login(t, "other")
	third.expect(t, "DELE 1", "-ERR maildrop is read-only")
	third.expect(t, "QUIT", "+OK signing off")

	uids := first.multiline(t, "UIDL", "+OK unique-ID listing follows")
	if len(uids) != 2 || len(uids[0]) != 66 || len(uids[1]) != 66 || uids[0][2:] == uids[1][2:] {
		t.Fatalf("UIDLs must be distinct even with identical basenames: %v", uids)
	}
	source.mu.Lock()
	source.objects["mail/a-new"] = "new delivery"
	if source.retrieved != 0 {
		t.Error("login and UIDL should not retrieve bodies")
	}
	source.mu.Unlock()
	first.expect(t, "STAT", "+OK 2 15")
	first.expect(t, "DELE 1", "+OK message marked")
	first.expect(t, "DELE 1", "-ERR no such message")
	first.expect(t, "LIST 1", "-ERR no such message")
	first.expect(t, "UIDL 2", "+OK "+uids[1])
	first.expect(t, "RSET", "+OK")
	first.expect(t, "STAT", "+OK 2 15")
	first.expect(t, "DELE 2", "+OK message marked")
	first.close()

	second.login(t, "alias")
	next := second.multiline(t, "UIDL", "+OK unique-ID listing follows")
	if len(next) != 3 || next[1][2:] != uids[0][2:] || next[2][2:] != uids[1][2:] {
		t.Fatalf("reconnect must see new deliveries and preserve prior UIDLs: %v", next)
	}
	second.expect(t, "DELE 2", "+OK message marked")
	second.expect(t, "RSET", "+OK")
	second.expect(t, "DELE 3", "+OK message marked")
	second.expect(t, "QUIT", "+OK signing off")
	second.close()

	restart := connect(t, newTestServer(source))
	restart.login(t, "user")
	after := restart.multiline(t, "UIDL", "+OK unique-ID listing follows")
	if len(after) != 2 || after[1][2:] != uids[0][2:] {
		t.Fatalf("restart did not preserve UIDLs or committed deletion: %v", after)
	}
	if got := strings.Join(source.deletes, ","); got != "mail/b/test.eml" {
		t.Fatalf("unexpected deletes: %q", got)
	}
}

func TestPartialUpdateAndLockOnErrors(t *testing.T) {
	source := &fakeSource{objects: map[string]string{"mail/a": "a", "mail/b": "b"}, fail: "mail/b", failList: true}
	s := newTestServer(source)
	c := connect(t, s)
	c.expect(t, "USER user", "+OK send password")
	c.expect(t, "PASS test password", "-ERR unable to open maildrop")
	source.mu.Lock()
	source.failList = false
	source.mu.Unlock()
	c.login(t, "user")
	c.expect(t, "DELE 1", "+OK message marked")
	c.expect(t, "DELE 2", "+OK message marked")
	c.expect(t, "QUIT", "-ERR one or more marked messages could not be deleted")
	c.close()

	check := connect(t, s)
	check.login(t, "alias")
	check.expect(t, "STAT", "+OK 1 3")
	check.expect(t, "RETR 1", "+OK message follows")
	check.expect(t, "", "b")
	check.expect(t, "", ".")
}

func TestTimeoutReleasesLockWithoutCommit(t *testing.T) {
	source := &fakeSource{objects: map[string]string{"mail/a": "a"}}
	s := newTestServer(source)
	s.idleTimeout = 80 * time.Millisecond
	a := connect(t, s)
	a.login(t, "user")
	a.expect(t, "DELE 1", "+OK message marked")
	select {
	case <-a.done:
	case <-time.After(3 * time.Second):
		t.Fatal("idle connection did not close")
	}
	b := connect(t, s)
	b.login(t, "alias")
	b.expect(t, "STAT", "+OK 1 3")
	if len(source.deletes) != 0 {
		t.Fatal("timeout committed a deletion")
	}
}

func TestPOPWire(t *testing.T) {
	long := strings.Repeat("M", 70000)
	source := &fakeSource{objects: map[string]string{
		"mail/msg": "Subject: MIME\r\nContent-Transfer-Encoding: base64\n\n.\r\n..abc\n" + long + "\r\nend\r",
	}}
	c := connect(t, newTestServer(source))
	if caps := strings.Join(c.multiline(t, "CAPA", "+OK Capability list follows"), " "); caps != "TOP UIDL USER" {
		t.Fatalf("unexpected capabilities: %s", caps)
	}
	for _, command := range []string{"LIST", "UIDL", "RSET", "NOOP", "RETR 1", "TOP 1 1", "DELE 1"} {
		c.expect(t, command, "-ERR authenticate first")
	}
	c.login(t, "user")
	c.expect(t, "NOOP", "+OK")
	c.expect(t, "STAT 1", "-ERR invalid arguments")
	c.expect(t, "TOP 1 -1", "-ERR invalid line count")
	c.expect(t, "LIST +1", "-ERR no such message")
	header := "Subject: MIME\r\nContent-Transfer-Encoding: base64\r\n\r\n"
	top := strings.Join(c.multiline(t, "TOP 1 0", "+OK message follows"), eol) + eol
	if top != header {
		t.Fatalf("TOP 0 included body or lost headers: %q", top)
	}
	top = strings.Join(c.multiline(t, "TOP 1 1", "+OK message follows"), eol) + eol
	if top != header+"..\r\n" {
		t.Fatalf("TOP included wrong body lines: %q", top)
	}
	want := header + "..\r\n...abc\r\n" + long + "\r\nend\r\r\n"
	if got := strings.Join(c.multiline(t, "RETR 1", "+OK message follows"), eol) + eol; got != want {
		t.Fatalf("RETR did not preserve and dot-stuff message (got %d bytes, want %d)", len(got), len(want))
	}
	octets := strconv.Itoa(len(want) - 2)
	c.expect(t, "STAT", "+OK 1 "+octets)
	c.expect(t, "LIST 1", "+OK 1 "+octets)
	if lines := c.multiline(t, "LIST", "+OK 1 messages ("+octets+" octets)"); len(lines) != 1 || lines[0] != "1 "+octets {
		t.Fatalf("unexpected LIST: %v", lines)
	}
}

func TestStreamMessageChunkBoundaries(t *testing.T) {
	cases := map[string]string{
		"":                                   "",
		strings.Repeat("x", 4095) + "\r\n":   strings.Repeat("x", 4095) + eol,
		strings.Repeat("x", 4095) + "\r":     strings.Repeat("x", 4095) + "\r" + eol,
		strings.Repeat("x", 4095) + "\r\r\n": strings.Repeat("x", 4095) + "\r" + eol,
	}
	for input, want := range cases {
		var output bytes.Buffer
		octets, err := streamMessage(&output, strings.NewReader(input), -1, false)
		if err != nil || octets != int64(len(want)) || output.String() != want {
			t.Fatalf("stream error for %d source bytes: sent %d bytes (%v)", len(input), octets, err)
		}
	}
}

func TestAuthorizationAndSecretRedaction(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("test password"), 10)
	if err != nil {
		t.Fatal(err)
	}
	cfg := authConfig{Users: map[string]accountConfig{"owner": {PasswordHash: string(hash), Mailbox: "a"}}}
	if _, err := buildAuthenticator(t.Context(), cfg, nil); err == nil {
		t.Fatal("accepted unknown mailbox")
	}
	drop := &objectMaildrop{}
	a := &configuredAuth{
		users:   map[string]configuredAccount{"owner": {hash: hash, drop: drop}},
		unknown: hash,
	}
	if got, err := a.authenticate(t.Context(), "owner", "test password"); err != nil || got != drop {
		t.Fatal("authorized account was not mapped to its mailbox")
	}
	for _, name := range []string{"other", "owner"} {
		if _, err := a.authenticate(t.Context(), name, "bad password"); !errors.Is(err, errAuthentication) {
			t.Fatal("invalid credentials accepted")
		}
	}
	var out bytes.Buffer
	logger := log.Writer()
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(logger) })
	p := connect(t, newTestServer(&fakeSource{}))
	p.expect(t, "USER SECRET_ACCESS_ID", "+OK send password")
	p.expect(t, "PASS SECRET_STORAGE_TOKEN", "-ERR authentication failed")
	p.expect(t, "QUIT", "+OK signing off")
	p.close()
	for _, secret := range []string{"SECRET_ACCESS_ID", "SECRET_STORAGE_TOKEN"} {
		if strings.Contains(out.String(), secret) {
			t.Fatal("log contains a credential")
		}
	}
}

func TestCommandBounds(t *testing.T) {
	for _, raw := range []string{strings.Repeat("A", 6000) + eol, "QUIT\n"} {
		t.Run(fmt.Sprint(len(raw)), func(t *testing.T) {
			c := connect(t, newTestServer(&fakeSource{}))
			go func() { _, _ = io.WriteString(c.conn, raw) }()
			c.expect(t, "", "-ERR invalid command line")
			if _, err := c.r.ReadByte(); !errors.Is(err, io.EOF) {
				t.Fatalf("expected closed connection, got %v", err)
			}
		})
	}
}
