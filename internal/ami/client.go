package ami

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	mrand "math/rand/v2"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Synthetic events published by the client so consumers can react to
// connection state without reaching into the TCP layer: the dialer pauses
// originating new calls while the link is down.
const (
	EventConnected    = "GoivrConnected"
	EventDisconnected = "GoivrDisconnected"
)

// Errors surfaced by the client.
var (
	ErrNotConnected = errors.New("ami: not connected")
	ErrTimeout      = errors.New("ami: action timed out")
)

// Config holds everything needed to reach and authenticate against Asterisk.
type Config struct {
	Host     string
	Port     int
	Username string
	Secret   string

	// ConnectTimeout bounds the TCP dial.
	ConnectTimeout time.Duration
	// ActionTimeout bounds how long Send waits for the matching response.
	ActionTimeout time.Duration
	// BackoffBase/BackoffMax shape the exponential reconnection delay.
	BackoffBase time.Duration
	BackoffMax  time.Duration
	// EventBuffer is the per-subscriber queue length. AMI is a firehose under
	// load; a slow consumer loses events instead of stalling the reader.
	EventBuffer int
	// PingInterval keeps an idle connection alive and detects half-open TCP.
	PingInterval time.Duration
}

// Addr returns the "host:port" to dial.
func (c Config) Addr() string {
	host := c.Host
	if host == "" {
		host = "127.0.0.1"
	}
	port := c.Port
	if port == 0 {
		port = 5038
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

func (c *Config) applyDefaults() {
	if c.ConnectTimeout <= 0 {
		c.ConnectTimeout = 10 * time.Second
	}
	if c.ActionTimeout <= 0 {
		c.ActionTimeout = 10 * time.Second
	}
	if c.BackoffBase <= 0 {
		c.BackoffBase = time.Second
	}
	if c.BackoffMax <= 0 {
		c.BackoffMax = 30 * time.Second
	}
	if c.EventBuffer <= 0 {
		c.EventBuffer = 4096
	}
	if c.PingInterval <= 0 {
		c.PingInterval = 30 * time.Second
	}
}

// Subscription is a consumer of events. Close it when done; events are dropped
// (and counted) if the consumer falls behind.
type Subscription struct {
	client *Client
	id     int64
	ch     chan *Message
	events map[string]struct{}

	closed  atomic.Bool
	dropped atomic.Int64
}

// C exposes the event stream. It is closed when the subscription is closed.
func (s *Subscription) C() <-chan *Message { return s.ch }

// Dropped reports how many events were discarded because the consumer stalled.
func (s *Subscription) Dropped() int64 { return s.dropped.Load() }

// Close unregisters the subscription and closes its channel.
func (s *Subscription) Close() {
	if s.closed.Swap(true) {
		return
	}
	s.client.unsubscribe(s.id)
	close(s.ch)
}

func (s *Subscription) dispatch(m *Message) {
	if s.closed.Load() {
		return
	}
	if len(s.events) > 0 {
		if _, ok := s.events[m.Event()]; !ok {
			return
		}
	}
	select {
	case s.ch <- m:
	default:
		s.dropped.Add(1)
	}
}

// Client is a full-duplex AMI connection with automatic re-login.
//
// One goroutine (Run) owns the connection lifecycle: dial, login, read packets,
// dispatch, detect failure, back off, repeat. Callers interact through Send
// (request/response correlated by ActionID) and Subscribe (event stream), so a
// dropped socket never has to be handled by the dialer.
type Client struct {
	cfg Config
	log *slog.Logger

	writeMu sync.Mutex

	mu       sync.Mutex
	conn     net.Conn
	bw       *bufio.Writer
	online   bool
	onlineCh chan struct{} // closed when the session reaches "online"
	pending  map[string]chan *Message
	subs     map[int64]*Subscription
	subSeq   int64

	actionSeq atomic.Uint64
}

// New creates a client. Nothing is dialed until Run is called.
func New(cfg Config, log *slog.Logger) *Client {
	cfg.applyDefaults()
	if log == nil {
		log = slog.Default()
	}
	return &Client{
		cfg:      cfg,
		log:      log,
		onlineCh: make(chan struct{}),
		pending:  make(map[string]chan *Message),
		subs:     make(map[int64]*Subscription),
	}
}

// Config returns the effective configuration (defaults applied).
func (c *Client) Config() Config { return c.cfg }

// Addr returns the AMI endpoint this client dials.
func (c *Client) Addr() string { return c.cfg.Addr() }

// Connected reports whether the session is logged in right now.
func (c *Client) Connected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.online
}

// WaitConnected blocks until the connection is logged in or ctx is done.
func (c *Client) WaitConnected(ctx context.Context) error {
	for {
		c.mu.Lock()
		online, wait := c.online, c.onlineCh
		c.mu.Unlock()
		if online {
			return nil
		}
		select {
		case <-wait:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Run keeps the AMI session alive until ctx is cancelled. Reconnection uses
// exponential backoff with jitter (base 1s, ceiling 30s by default) and every
// successful reconnect performs a fresh Login before traffic resumes.
func (c *Client) Run(ctx context.Context) error {
	backoff := c.cfg.BackoffBase
	for {
		if ctx.Err() != nil {
			return nil
		}
		started := time.Now()
		err := c.serve(ctx)
		if ctx.Err() != nil {
			return nil
		}
		reason := "connection closed"
		if err != nil {
			reason = err.Error()
		}
		c.broadcast(NewMessage("Event", EventDisconnected, "Reason", reason))
		if time.Since(started) > 10*time.Second {
			// The session was healthy for a while: restart the backoff curve.
			backoff = c.cfg.BackoffBase
		}
		c.log.Warn("ami: disconnected, retrying", "addr", c.Addr(), "err", reason, "retry_in", backoff)
		if !sleepCtx(ctx, jitter(backoff)) {
			return nil
		}
		backoff = nextBackoff(backoff, c.cfg.BackoffMax)
	}
}

// serve runs one connection attempt: dial, login, then read until it breaks.
func (c *Client) serve(ctx context.Context) error {
	dialer := net.Dialer{Timeout: c.cfg.ConnectTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", c.Addr())
	if err != nil {
		return err
	}
	defer conn.Close()

	br := bufio.NewReaderSize(conn, 64*1024)
	bw := bufio.NewWriter(conn)
	if err := c.login(conn, br, bw); err != nil {
		return err
	}

	c.mu.Lock()
	c.conn, c.bw, c.online = conn, bw, true
	onlineCh := c.onlineCh
	c.mu.Unlock()
	close(onlineCh)

	// Debug, not Info: `run` already prints "dialing campaign ... via <addr>",
	// and a reconnect under a flapping link would otherwise repeat this line.
	c.log.Debug("ami: logged in", "addr", c.Addr(), "user", c.cfg.Username)
	c.broadcast(NewMessage("Event", EventConnected, "Addr", c.Addr()))

	pingCtx, stopPing := context.WithCancel(ctx)
	defer stopPing()
	go c.pingLoop(pingCtx)

	err = c.readLoop(ctx, conn, br)
	c.teardown()
	return err
}

// teardown marks the session offline and fails every in-flight action so no
// caller waits for a response that can never arrive.
func (c *Client) teardown() {
	c.mu.Lock()
	c.online = false
	c.conn, c.bw = nil, nil
	c.onlineCh = make(chan struct{})
	pending := c.pending
	c.pending = make(map[string]chan *Message)
	c.mu.Unlock()

	for _, ch := range pending {
		close(ch) // Send treats a closed channel as ErrNotConnected
	}
}

func (c *Client) readLoop(ctx context.Context, conn net.Conn, br *bufio.Reader) error {
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// A read deadline plus client-side Ping is what detects a half-open
		// connection (silent firewall drop, Asterisk kill -9).
		_ = conn.SetReadDeadline(time.Now().Add(c.cfg.PingInterval * 4))
		msg, err := ReadMessage(br)
		if err != nil {
			return err
		}
		c.handle(msg)
	}
}

// handle routes a packet: events go to subscribers, responses wake the caller
// blocked in Send. Note that AMI events such as OriginateResponse also carry a
// "Response" header, therefore the Event header is checked first.
func (c *Client) handle(m *Message) {
	if ev := m.Event(); ev != "" {
		c.broadcast(m)
		return
	}
	if !m.IsResponse() {
		return
	}
	if id := m.Get("ActionID"); id != "" {
		c.mu.Lock()
		ch := c.pending[id]
		c.mu.Unlock()
		if ch != nil {
			select {
			case ch <- m:
			default:
			}
			return
		}
	}
	c.log.Debug("ami: unsolicited response", "action", m.Get("Action"), "id", m.Get("ActionID"),
		"response", m.Get("Response"), "message", m.Get("Message"))
}

// login performs the AMI handshake on a fresh socket.
func (c *Client) login(conn net.Conn, br *bufio.Reader, bw *bufio.Writer) error {
	msg := NewMessage(
		"Action", "Login",
		"Username", c.cfg.Username,
		"Secret", c.cfg.Secret,
		"Events", "on",
	)
	if _, err := bw.WriteString(msg.Encode()); err != nil {
		return fmt.Errorf("ami: login write: %w", err)
	}
	if err := bw.Flush(); err != nil {
		return fmt.Errorf("ami: login flush: %w", err)
	}

	deadline := time.Now().Add(c.cfg.ActionTimeout)
	for {
		_ = conn.SetReadDeadline(deadline)
		resp, err := ReadMessage(br)
		if err != nil {
			return fmt.Errorf("ami: login read: %w", err)
		}
		if !resp.IsResponse() {
			continue // events can arrive before the login response
		}
		if !strings.EqualFold(resp.Get("Response"), "Success") {
			return fmt.Errorf("ami: login rejected: %s", resp.Get("Message"))
		}
		_ = conn.SetReadDeadline(time.Time{})
		return nil
	}
}

// pingLoop keeps the TCP session alive and forces the reader to notice a dead
// peer. Responses are discarded by handle (no waiter registered).
func (c *Client) pingLoop(ctx context.Context) {
	ticker := time.NewTicker(c.cfg.PingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := c.write(NewMessage("Action", "Ping", "ActionID", NextActionID())); err != nil {
				return
			}
		}
	}
}

// Send writes an action and waits for its response. When the action has no
// ActionID, a unique one is generated and injected (the caller may read it back
// with Get("ActionID")). The returned message always belongs to this action.
func (c *Client) Send(ctx context.Context, action *Message) (*Message, error) {
	if action.Get("Action") == "" {
		return nil, errors.New("ami: action missing Action header")
	}
	id := action.Get("ActionID")
	if id == "" {
		id = NextActionID()
		action.Set("ActionID", id)
	}

	ch := make(chan *Message, 1)
	c.mu.Lock()
	if !c.online || c.conn == nil {
		c.mu.Unlock()
		return nil, ErrNotConnected
	}
	c.pending[id] = ch
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		// The reply may already have removed it; deleting twice is harmless.
		if cur, ok := c.pending[id]; ok && cur == ch {
			delete(c.pending, id)
		}
		c.mu.Unlock()
	}()

	if err := c.write(action); err != nil {
		return nil, err
	}

	timer := time.NewTimer(c.cfg.ActionTimeout)
	defer timer.Stop()
	select {
	case resp, ok := <-ch:
		if !ok || resp == nil {
			return nil, ErrNotConnected
		}
		return resp, nil
	case <-timer.C:
		return nil, fmt.Errorf("%w: %s (ActionID %s)", ErrTimeout, action.Get("Action"), id)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// write serialises a packet onto the wire. bufio.Writer is not safe for
// concurrent use, hence writeMu.
func (c *Client) write(m *Message) error {
	c.mu.Lock()
	bw, conn := c.bw, c.conn
	c.mu.Unlock()
	if bw == nil || conn == nil {
		return ErrNotConnected
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if _, err := bw.WriteString(m.Encode()); err != nil {
		return fmt.Errorf("ami: write: %w", err)
	}
	if err := bw.Flush(); err != nil {
		return fmt.Errorf("ami: flush: %w", err)
	}
	return nil
}

// Subscribe registers an event subscriber. With no event names it receives
// every event; otherwise only the listed ones (including the synthetic
// GoivrConnected / GoivrDisconnected events).
func (c *Client) Subscribe(events ...string) *Subscription {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.subSeq++
	sub := &Subscription{
		client: c,
		id:     c.subSeq,
		ch:     make(chan *Message, c.cfg.EventBuffer),
	}
	if len(events) > 0 {
		sub.events = make(map[string]struct{}, len(events))
		for _, e := range events {
			sub.events[e] = struct{}{}
		}
	}
	c.subs[sub.id] = sub
	return sub
}

func (c *Client) unsubscribe(id int64) {
	c.mu.Lock()
	delete(c.subs, id)
	c.mu.Unlock()
}

func (c *Client) broadcast(m *Message) {
	c.mu.Lock()
	subs := make([]*Subscription, 0, len(c.subs))
	for _, s := range c.subs {
		subs = append(subs, s)
	}
	c.mu.Unlock()
	for _, s := range subs {
		s.dispatch(m)
	}
}

// NextActionID returns a unique, collision-free ActionID. It is exported so the
// dialer can register a call in the correlator before the Originate is sent.
func NextActionID() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("goivr-%d-%d", time.Now().UnixNano(), mrand.Uint32())
	}
	return "goivr-" + hex.EncodeToString(buf[:])
}

func jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	// +/-20% so a fleet of restarts does not hammer Asterisk in lockstep.
	spread := int64(float64(d) * 0.2)
	if spread <= 0 {
		return d
	}
	return d + time.Duration(mrand.Int64N(2*spread)-spread)
}

func nextBackoff(cur, max time.Duration) time.Duration {
	next := cur * 2
	if next > max {
		return max
	}
	return next
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
