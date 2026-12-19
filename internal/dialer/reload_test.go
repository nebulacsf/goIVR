package dialer

import (
	"bufio"
	"context"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"goivr/internal/ami"
	"goivr/internal/store"
)

// recordingServer is a minimal AMI peer that accepts every Originate with
// "Response: Success" and reports the Channel header of each one on a channel.
// No events are emitted, so the calls stay in flight in the correlator: that is
// what makes it usable to watch which channel string a dialer builds over time.
type recordingServer struct {
	ln       net.Listener
	channels chan string
}

func newRecordingServer(t *testing.T) *recordingServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	rs := &recordingServer{ln: ln, channels: make(chan string, 16)}
	t.Cleanup(func() { _ = ln.Close() })
	go rs.serve()
	return rs
}

func (rs *recordingServer) port() int { return rs.ln.Addr().(*net.TCPAddr).Port }

func (rs *recordingServer) serve() {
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
		case "Originate":
			_, _ = conn.Write([]byte("Response: Success\r\nActionID: " + m.Get("ActionID") +
				"\r\nMessage: Originate successfully queued\r\n\r\n"))
			select {
			case rs.channels <- m.Get("Channel"):
			default:
			}
		default:
			_, _ = conn.Write([]byte("Response: Success\r\nActionID: " + m.Get("ActionID") + "\r\n\r\n"))
		}
	}
}

// stampConfiguredAt backdates configured_at so a later `setup` is strictly newer
// than it. configured_at has one-second resolution, so without this a test that
// saves twice in the same second could not tell the two versions apart.
func stampConfiguredAt(t *testing.T, st *store.Store, campaignID int64, at time.Time) {
	t.Helper()
	if _, err := st.DB().Exec(
		`UPDATE campaigns SET configured_at = ? WHERE id = ?`,
		at.UTC().Format("2006-01-02T15:04:05Z"), campaignID); err != nil {
		t.Fatalf("stamp configured_at: %v", err)
	}
}

// ApplyConfig must move every reloadable field, resize the semaphore and the CPS
// limiter, and report what changed so the run can log it.
func TestApplyConfigReloadsDialingFields(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "reload.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "reload")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}

	d, err := New(Config{
		CampaignID:        camp.ID,
		Trunk:             "SIP/old",
		NumberPrefix:      "69",
		Context:           "ivr-marca1",
		Exten:             "s",
		CPS:               2,
		MaxChannels:       2,
		HeartbeatInterval: 10 * time.Millisecond,
	}, st, idleClient(), testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	changes := d.ApplyConfig(&store.Campaign{
		Trunk:        "SIP/new",
		Context:      "ivr-marca1",
		Exten:        "s",
		CPS:          10,
		MaxChannels:  5,
		BatchSize:    7,
		Originator:   "5551234567",
		WebhookURL:   "https://example.invalid/hook",
		CallTimeout:  30 * time.Second,
		DrainTimeout: 20 * time.Second,
	})
	if len(changes) == 0 {
		t.Fatal("ApplyConfig reported no changes")
	}
	got := d.current()
	if got.Trunk != "SIP/new" || got.MaxChannels != 5 || got.CPS != 10 || got.BatchSize != 7 ||
		got.Originator != "5551234567" || got.CallTimeout != 30*time.Second || got.DrainTimeout != 20*time.Second {
		t.Fatalf("snapshot not reloaded: %+v", got)
	}
	// The two objects sized at construction have to follow the new values.
	if limit := d.slots.Limit(); limit != 5 {
		t.Errorf("semaphore limit = %d, want 5", limit)
	}
	if interval := d.limiter.Interval(); interval != 100*time.Millisecond {
		t.Errorf("cps interval = %s, want the 100ms of 10 cps", interval)
	}
	// Unchanged fields stay, and a second identical diff is a no-op.
	if again := d.ApplyConfig(&store.Campaign{
		Trunk: "SIP/new", Context: "ivr-marca1", Exten: "s", CPS: 10,
		MaxChannels: 5, BatchSize: 7, Originator: "5551234567",
		WebhookURL:  "https://example.invalid/hook",
		CallTimeout: 30 * time.Second, DrainTimeout: 20 * time.Second,
	}); len(again) != 0 {
		t.Errorf("second ApplyConfig reported %v, want no changes", again)
	}
}

// The version gate: a row `setup` did not touch must not be reloaded, and a
// newer configured_at must be.
func TestReloadConfigOnlyAppliesNewerSetups(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "version.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "version")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	base := &store.Campaign{
		Name: camp.Name, Trunk: "SIP/old", Context: "ivr-marca1", Exten: "s",
		CPS: 5, MaxChannels: 4, DrainTimeout: time.Minute, CallTimeout: 2 * time.Minute,
	}
	if _, err := st.UpsertCampaignConfig(ctx, base); err != nil {
		t.Fatalf("UpsertCampaignConfig: %v", err)
	}
	// Pretend this version was applied a minute ago, so the next setup is newer.
	stampConfiguredAt(t, st, camp.ID, time.Now().UTC().Add(-time.Minute))

	d, err := New(Config{
		CampaignID: camp.ID, Trunk: "SIP/old", Context: "ivr-marca1", Exten: "s",
		CPS: 5, MaxChannels: 4, HeartbeatInterval: 10 * time.Millisecond,
	}, st, idleClient(), testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	row, err := st.CampaignByID(ctx, camp.ID)
	if err != nil {
		t.Fatalf("CampaignByID: %v", err)
	}
	applied := *row.ConfiguredAt
	d.appliedConfig.Store(&applied)

	// No new setup: nothing changes even though the row exists.
	d.reloadConfig(ctx)
	if got := d.current().Trunk; got != "SIP/old" {
		t.Fatalf("trunk = %q after a no-op reload, want SIP/old", got)
	}

	base.Trunk = "SIP/after-setup"
	if _, err := st.UpsertCampaignConfig(ctx, base); err != nil {
		t.Fatalf("second UpsertCampaignConfig: %v", err)
	}
	d.reloadConfig(ctx)
	if got := d.current().Trunk; got != "SIP/after-setup" {
		t.Fatalf("trunk = %q after reload, want SIP/after-setup", got)
	}
	if !d.ConfigVersion().After(applied) {
		t.Errorf("applied version = %s, want it after %s", d.ConfigVersion(), applied)
	}
}

// End to end: a `goivr setup --trunk` written while the dialer is originating
// has to show up in the next Originate, without restarting the process.
func TestRunPicksUpSetupWrittenWhileDialing(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "hotreload.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	camp, err := st.EnsureCampaign(ctx, "hot")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	if _, _, err := st.ImportLeads(ctx, camp.ID, 0, []store.LeadInput{
		{Phone: "5551000001"},
		{Phone: "5551000002"},
	}); err != nil {
		t.Fatalf("ImportLeads: %v", err)
	}
	// The durations live in SQLite as whole seconds, so the test uses one
	// second: a sub-second value would be stored as 0 and reloaded as the
	// 60 s default, which is what a reload does with any zeroed field.
	row := &store.Campaign{
		Name: camp.Name, Trunk: "SIP/old", Context: "ivr-marca1", Exten: "s",
		CPS: 5, MaxChannels: 2, BatchSize: 1,
		DrainTimeout: time.Second, CallTimeout: 5 * time.Second,
	}
	if _, err := st.UpsertCampaignConfig(ctx, row); err != nil {
		t.Fatalf("UpsertCampaignConfig: %v", err)
	}
	stampConfiguredAt(t, st, camp.ID, time.Now().UTC().Add(-time.Minute))

	server := newRecordingServer(t)
	client := ami.New(ami.Config{
		Host: "127.0.0.1", Port: server.port(), Username: "goivr", Secret: "secret",
		PingInterval: 200 * time.Millisecond,
	}, testLogger())

	connCtx, stopConn := context.WithCancel(ctx)
	connDone := make(chan struct{})
	go func() { defer close(connDone); _ = client.Run(connCtx) }()
	defer func() { stopConn(); <-connDone }()
	waitCtx, cancelWait := context.WithTimeout(ctx, 10*time.Second)
	defer cancelWait()
	if err := client.WaitConnected(waitCtx); err != nil {
		t.Fatalf("WaitConnected: %v", err)
	}

	d, err := New(Config{
		CampaignID: camp.ID, Trunk: "SIP/old", Context: "ivr-marca1", Exten: "s",
		CPS: 5, MaxChannels: 2, BatchSize: 1,
		DrainTimeout:      time.Second,
		CallTimeout:       5 * time.Second,
		HeartbeatInterval: 20 * time.Millisecond,
	}, st, client, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- d.Run(runCtx) }()

	first := waitChannel(t, server.channels, 5*time.Second)
	if !strings.HasPrefix(first, "SIP/old/") {
		t.Fatalf("first channel = %q, want the stored trunk SIP/old", first)
	}

	// The operator runs `goivr setup --trunk SIP/new` while the campaign dials.
	row.Trunk = "SIP/new"
	if _, err := st.UpsertCampaignConfig(ctx, row); err != nil {
		t.Fatalf("UpsertCampaignConfig during the run: %v", err)
	}

	second := waitChannel(t, server.channels, 5*time.Second)
	if !strings.HasPrefix(second, "SIP/new/") {
		t.Fatalf("second channel = %q, want the reloaded trunk SIP/new", second)
	}

	cancelRun()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not stop after the context was cancelled")
	}
}

func waitChannel(t *testing.T, ch <-chan string, timeout time.Duration) string {
	t.Helper()
	select {
	case c := <-ch:
		return c
	case <-time.After(timeout):
		t.Fatal("no Originate reached the AMI server in time")
		return ""
	}
}
