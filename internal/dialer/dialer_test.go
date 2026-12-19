package dialer

import (
	"bufio"
	"context"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"goivr/internal/ami"
	"goivr/internal/store"
)

// The AMI reply is the only place Asterisk explains why an Originate was
// refused, so the classification has to keep that text reachable.
func TestCheckOriginateResponse(t *testing.T) {
	cases := []struct {
		name    string
		resp    *ami.Message
		wantErr bool
		wantMsg string
	}{
		{
			name: "queued",
			resp: ami.NewMessage("Response", "Success", "Message", "Originate successfully queued"),
		},
		{
			name:    "unknown trunk",
			resp:    ami.NewMessage("Response", "Error", "Message", "Unable to create channel of type 'SIP' (cause 20 - Subscriber absent)"),
			wantErr: true,
			wantMsg: "Unable to create channel of type 'SIP' (cause 20 - Subscriber absent)",
		},
		{
			name:    "missing context",
			resp:    ami.NewMessage("Response", "Error", "Message", "No such context/extension"),
			wantErr: true,
			wantMsg: "No such context/extension",
		},
		{
			name:    "error without message",
			resp:    ami.NewMessage("Response", "Error"),
			wantErr: true,
		},
		{
			name:    "empty response",
			resp:    nil,
			wantErr: true,
			wantMsg: "empty AMI response",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkOriginateResponse(tc.resp, "SIP/trunk/695551234567")
			if !tc.wantErr {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected an error")
			}
			if !errors.Is(err, ErrOriginateRejected) {
				t.Fatalf("error %v does not wrap ErrOriginateRejected", err)
			}
			if tc.wantMsg != "" && !strings.Contains(err.Error(), tc.wantMsg) {
				t.Fatalf("error %q does not carry Asterisk's message %q", err, tc.wantMsg)
			}
		})
	}
}

// rejectServer is a minimal AMI peer that logs the client in and refuses every
// Originate with "Response: Error", which is exactly what Asterisk does when the
// trunk, the context or the peer is wrong: no channel is created and no event is
// ever emitted.
type rejectServer struct {
	ln       net.Listener
	origines chan *ami.Message
}

func newRejectServer(t *testing.T) *rejectServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	rs := &rejectServer{ln: ln, origines: make(chan *ami.Message, 8)}
	t.Cleanup(func() { _ = ln.Close() })
	go rs.serve()
	return rs
}

func (rs *rejectServer) port() int { return rs.ln.Addr().(*net.TCPAddr).Port }

func (rs *rejectServer) serve() {
	conn, err := rs.ln.Accept()
	if err != nil {
		return
	}
	defer conn.Close()
	br := bufio.NewReader(conn)
	for {
		m, err := ami.ReadMessage(br)
		if err != nil {
			return
		}
		switch m.Get("Action") {
		case "Login":
			_, _ = conn.Write([]byte("Response: Success\r\nMessage: Authentication accepted\r\n\r\n"))
		case "Ping":
			_, _ = conn.Write([]byte("Response: Success\r\nActionID: " + m.Get("ActionID") + "\r\n\r\n"))
		default:
			_, _ = conn.Write([]byte("Response: Error\r\nActionID: " + m.Get("ActionID") +
				"\r\nMessage: Unable to create channel of type 'SIP' (cause 20 - Subscriber absent)\r\n\r\n"))
			select {
			case rs.origines <- m:
			default:
			}
		}
	}
}

// A synchronous rejection must not leave the call registered and the channel
// slot taken: that is the bug where --max-channels 1 froze the whole campaign
// with in_flight=1 for the rest of the run.
func TestRunAbortsOnRejectedOriginate(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "dialer.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	camp, err := st.EnsureCampaign(ctx, "reject")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	if _, _, err := st.ImportLeads(ctx, camp.ID, 0, []store.LeadInput{
		{Phone: "5551000001"},
		{Phone: "5551000002"},
		{Phone: "5551000003"},
	}); err != nil {
		t.Fatalf("ImportLeads: %v", err)
	}

	server := newRejectServer(t)
	client := ami.New(ami.Config{
		Host:     "127.0.0.1",
		Port:     server.port(),
		Username: "goivr",
		Secret:   "secret",
		// The read deadline is derived from PingInterval, so a short ping keeps
		// the client from waiting out a long timeout when the test stops it.
		PingInterval: 200 * time.Millisecond,
	}, testLogger())

	connCtx, stopConn := context.WithCancel(ctx)
	connDone := make(chan struct{})
	go func() {
		defer close(connDone)
		_ = client.Run(connCtx)
	}()
	defer func() {
		stopConn()
		<-connDone
	}()

	waitCtx, cancelWait := context.WithTimeout(ctx, 10*time.Second)
	defer cancelWait()
	if err := client.WaitConnected(waitCtx); err != nil {
		t.Fatalf("WaitConnected: %v", err)
	}

	d, err := New(Config{
		CampaignID:   camp.ID,
		Trunk:        "SIP/Concentratrunk3",
		NumberPrefix: "69",
		Context:      "ivr-marca1",
		Exten:        "s",
		MaxChannels:  1,
		BatchSize:    3,
	}, st, client, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	runCtx, cancelRun := context.WithTimeout(ctx, 10*time.Second)
	defer cancelRun()
	runErr := d.Run(runCtx)
	if !errors.Is(runErr, ErrOriginateRejected) {
		t.Fatalf("Run error = %v, want ErrOriginateRejected", runErr)
	}

	// The slot must be free again, otherwise the next run would hang exactly
	// like the one that froze with in_flight=1.
	if got := d.slots.Used(); got != 0 {
		t.Fatalf("channel semaphore holds %d slots, want 0", got)
	}
	originated, _, completed := d.Stats()
	if originated != 0 {
		t.Fatalf("originated = %d, want 0 (a rejected action is not a call)", originated)
	}
	if completed != 0 {
		t.Fatalf("completed = %d, want 0", completed)
	}

	// Every lead is back in the queue: a refused Originate is a configuration
	// error, not a phone outcome, so nothing may be burned.
	rows, err := st.ExportRows(ctx, camp.ID, 0, false)
	if err != nil {
		t.Fatalf("ExportRows: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("got %d leads, want 3", len(rows))
	}
	for _, row := range rows {
		if row.State != store.StatePending {
			t.Fatalf("lead %s state = %s, want PENDING", row.Phone, row.State)
		}
		if row.Attempts != 0 {
			t.Fatalf("lead %s attempts = %d, want 0", row.Phone, row.Attempts)
		}
	}

	// The refusal is still audited, with Asterisk's own message as the cause.
	var outcome, cause string
	if err := st.DB().QueryRowContext(ctx,
		`SELECT outcome, hangup_cause FROM call_logs ORDER BY id LIMIT 1`).Scan(&outcome, &cause); err != nil {
		t.Fatalf("call_logs: %v", err)
	}
	if outcome != outcomeOriginateRejected {
		t.Fatalf("call_logs outcome = %q, want %q", outcome, outcomeOriginateRejected)
	}
	if !strings.Contains(cause, "Subscriber absent") {
		t.Fatalf("call_logs hangup_cause = %q, want Asterisk's message", cause)
	}
}
