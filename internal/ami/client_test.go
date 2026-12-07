package ami

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"
)

// fakeServer is a minimal AMI peer: it answers Login, answers any other action
// with a Success response echoing the ActionID, and lets the test push events.
type fakeServer struct {
	ln   net.Listener
	conn net.Conn
	// events are written as soon as a client logs in.
	events []string
	// actions receives every non-login action read from the client.
	actions chan *Message
	// responseFn overrides the canned response (nil keeps the default).
	responseFn func(action *Message) string
}

func newFakeServer(t *testing.T) *fakeServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	fs := &fakeServer{ln: ln, actions: make(chan *Message, 32)}
	t.Cleanup(func() {
		if fs.conn != nil {
			_ = fs.conn.Close()
		}
		_ = ln.Close()
	})
	go fs.serve()
	return fs
}

func (fs *fakeServer) port() int { return fs.ln.Addr().(*net.TCPAddr).Port }

func (fs *fakeServer) serve() {
	conn, err := fs.ln.Accept()
	if err != nil {
		return
	}
	fs.conn = conn
	br := bufio.NewReader(conn)
	for {
		m, err := ReadMessage(br)
		if err != nil {
			return
		}
		switch action := m.Get("Action"); action {
		case "Login":
			_, _ = conn.Write([]byte("Response: Success\r\nMessage: Authentication accepted\r\n\r\n"))
			for _, ev := range fs.events {
				_, _ = conn.Write([]byte(ev))
			}
			fs.events = nil
		case "Ping":
			_, _ = conn.Write([]byte("Response: Success\r\nActionID: " + m.Get("ActionID") + "\r\n\r\n"))
		default:
			var wire string
			if fs.responseFn != nil {
				wire = fs.responseFn(m)
			} else {
				wire = "Response: Success\r\nActionID: " + m.Get("ActionID") + "\r\nMessage: Originate successfully queued\r\n\r\n"
			}
			_, _ = conn.Write([]byte(wire))
			fs.actions <- m
		}
	}
}

// push writes a raw event to the connected client.
func (fs *fakeServer) push(t *testing.T, wire string) {
	t.Helper()
	if fs.conn == nil {
		t.Fatal("no client connected")
	}
	if _, err := fs.conn.Write([]byte(wire)); err != nil {
		t.Fatalf("push event: %v", err)
	}
}

func newTestClient(t *testing.T, fs *fakeServer) (*Client, context.CancelFunc) {
	t.Helper()
	cfg := Config{
		Host:          "127.0.0.1",
		Port:          fs.port(),
		Username:      "goivr",
		Secret:        "secret",
		ActionTimeout: 2 * time.Second,
		BackoffBase:   20 * time.Millisecond,
		BackoffMax:    50 * time.Millisecond,
		PingInterval:  time.Hour, // keep Ping out of the way
	}
	c := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = c.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Log("ami client did not stop in time")
		}
	})

	waitCtx, waitCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer waitCancel()
	if err := c.WaitConnected(waitCtx); err != nil {
		t.Fatalf("WaitConnected: %v", err)
	}
	return c, cancel
}

func TestClientLoginAndSend(t *testing.T) {
	fs := newFakeServer(t)
	c, _ := newTestClient(t, fs)

	if !c.Connected() {
		t.Fatal("client must report connected after login")
	}

	resp, err := c.Send(context.Background(), NewMessage(
		"Action", "Originate",
		"Channel", "PJSIP/5551000001",
		"Context", "ivr-marca1",
		"Exten", "s",
		"Priority", "1",
		"Async", "true",
	))
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if got := resp.Get("Response"); got != "Success" {
		t.Fatalf("Response = %q, want Success", got)
	}
	if got := resp.Get("ActionID"); got == "" {
		t.Fatal("response must echo the ActionID")
	}

	select {
	case action := <-fs.actions:
		if got := action.Get("Channel"); got != "PJSIP/5551000001" {
			t.Errorf("Channel = %q", got)
		}
		if got := action.Get("Async"); got != "true" {
			t.Errorf("Async = %q, want true", got)
		}
		if got := action.Get("ActionID"); got == "" {
			t.Error("client must inject an ActionID")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server never received the action")
	}
}

func TestClientDeliversEventsToSubscribers(t *testing.T) {
	fs := newFakeServer(t)
	c, _ := newTestClient(t, fs)

	all := c.Subscribe()
	defer all.Close()
	dtmf := c.Subscribe("DTMFEnd")
	defer dtmf.Close()

	fs.push(t, "Event: Newchannel\r\nChannel: PJSIP/555\r\nUniqueid: 1.1\r\n\r\n")
	fs.push(t, "Event: DTMFEnd\r\nDigit: 1\r\nUniqueid: 1.1\r\n\r\n")

	select {
	case m := <-all.C():
		if m.Event() != "Newchannel" {
			t.Fatalf("first event = %s, want Newchannel", m.Event())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no event delivered to the catch-all subscription")
	}
	select {
	case m := <-dtmf.C():
		if m.Get("Digit") != "1" {
			t.Fatalf("Digit = %q, want 1", m.Get("Digit"))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("filtered subscription did not receive DTMFEnd")
	}
	// The filtered subscription must not receive unrelated events.
	select {
	case m := <-dtmf.C():
		t.Fatalf("filtered subscription received %s", m.Event())
	case <-time.After(100 * time.Millisecond):
	}
}

func TestClientSendWithoutConnection(t *testing.T) {
	// No server at all: the client stays offline and Send must fail fast
	// instead of blocking for the action timeout.
	cfg := Config{Host: "127.0.0.1", Port: 1, ActionTimeout: time.Second, BackoffBase: 10 * time.Millisecond}
	c := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = c.Run(ctx) }()

	if _, err := c.Send(context.Background(), NewMessage("Action", "Ping")); err == nil {
		t.Fatal("Send must fail while offline")
	}
}

func TestClientLoginRejected(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		br := bufio.NewReader(conn)
		if _, err := ReadMessage(br); err != nil {
			return
		}
		_, _ = conn.Write([]byte("Response: Error\r\nMessage: Authentication failed\r\n\r\n"))
	}()

	c := New(Config{
		Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port,
		Username: "goivr", Secret: "wrong",
		ActionTimeout: time.Second, BackoffBase: 10 * time.Millisecond, BackoffMax: 20 * time.Millisecond,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	go func() { _ = c.Run(ctx) }()
	<-ctx.Done()
	if c.Connected() {
		t.Fatal("a rejected login must leave the client offline")
	}
}

func TestEncodeLoginMessageHasFields(t *testing.T) {
	m := NewMessage("Action", "Login", "Username", "goivr", "Secret", "s3cr3t", "Events", "on")
	wire := m.Encode()
	for _, want := range []string{"Action: Login", "Username: goivr", "Events: on"} {
		if !strings.Contains(wire, want) {
			t.Errorf("login packet missing %q: %q", want, wire)
		}
	}
	if !strings.HasSuffix(wire, "\r\n\r\n") {
		t.Errorf("login packet must end with a blank line: %q", wire)
	}
}
