package dialer

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"goivr/internal/ami"
	"goivr/internal/store"
)

// testLogger silences slog output during tests while keeping the package's
// logger contract (a *slog.Logger, never nil).
func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

// newCorrelatorTestStore opens a temporary database with one campaign and one
// imported lead, which is what the correlator needs to persist transitions.
func newCorrelatorTestStore(t *testing.T) (*store.Store, store.Campaign, store.Lead) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "corr.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	camp, err := st.EnsureCampaign(ctx, "corr")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	if _, _, err := st.ImportLeads(ctx, camp.ID, 0, []store.LeadInput{{Phone: "5551000001"}}); err != nil {
		t.Fatalf("ImportLeads: %v", err)
	}
	leads, err := st.ClaimPendingLeads(ctx, camp.ID, 1)
	if err != nil || len(leads) != 1 {
		t.Fatalf("ClaimPendingLeads = %+v err=%v", leads, err)
	}
	return st, *camp, leads[0]
}

func leadRow(t *testing.T, st *store.Store, campaignID, leadID int64) store.ExportRow {
	t.Helper()
	rows, err := st.ExportRows(context.Background(), campaignID, 0, false)
	if err != nil {
		t.Fatalf("ExportRows: %v", err)
	}
	for _, r := range rows {
		if r.State != "" {
			// ExportRows does not expose ids, so the test keeps a single lead.
			return r
		}
	}
	t.Fatalf("no rows for campaign %d (lead %d)", campaignID, leadID)
	return store.ExportRow{}
}

// The happy path: LEAD_ID binds the channel through VarSet, DTMFEnd 1 marks
// interest, Hangup persists INTERESTED_1 and queues the webhook.
func TestCorrelatorDetectsDTMFOne(t *testing.T) {
	st, camp, lead := newCorrelatorTestStore(t)
	c := NewCorrelator(st, testLogger())
	c.SetWebhookURL("http://example.invalid/hook")

	var releases int
	interested := 0
	c.SetRelease(func() { releases++ })
	c.SetInterestedCallback(func(string) { interested++ })

	c.Register("action-1", lead)
	c.Handle(ami.NewMessage("Event", "VarSet", "Variable", VarLeadID, "Value", "1", "Uniqueid", "u-1"))
	if got := c.InFlight(); got != 1 {
		t.Fatalf("InFlight = %d, want 1 after bind", got)
	}
	c.Handle(ami.NewMessage("Event", "DTMFEnd", "Digit", "1", "Uniqueid", "u-1"))
	c.Handle(ami.NewMessage("Event", "Hangup", "Uniqueid", "u-1", "Cause", "16", "Cause-txt", "Normal Clearing"))

	if got := c.InFlight(); got != 0 {
		t.Fatalf("InFlight = %d, want 0 after hangup", got)
	}
	if releases != 1 {
		t.Fatalf("release called %d times, want 1", releases)
	}
	if interested != 1 {
		t.Fatalf("interested callback called %d times, want 1", interested)
	}
	row := leadRow(t, st, camp.ID, lead.ID)
	if row.State != store.StateInterested {
		t.Fatalf("state = %s, want INTERESTED_1", row.State)
	}
	if row.InterestedAt == nil {
		t.Fatal("interested_at was not stamped")
	}
	pending, _, err := st.WebhookQueueDepth(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if pending != 1 {
		t.Fatalf("webhook queue depth = %d, want 1", pending)
	}
}

// MARCA_UNO=1 set by the dialplan is the redundant detection path.
func TestCorrelatorDetectsVarSetMarkedOne(t *testing.T) {
	st, camp, lead := newCorrelatorTestStore(t)
	c := NewCorrelator(st, testLogger())
	c.SetRelease(func() {})

	c.Register("action-1", lead)
	c.Handle(ami.NewMessage("Event", "VarSet", "Variable", VarLeadID, "Value", "1", "Uniqueid", "u-2"))
	c.Handle(ami.NewMessage("Event", "VarSet", "Variable", VarMarkedOne, "Value", "1", "Uniqueid", "u-2"))
	c.Handle(ami.NewMessage("Event", "Hangup", "Uniqueid", "u-2"))

	row := leadRow(t, st, camp.ID, lead.ID)
	if row.State != store.StateInterested {
		t.Fatalf("state = %s, want INTERESTED_1", row.State)
	}
}

// A rejected Originate has no channel and no Hangup: the classification must
// happen on OriginateResponse itself. A bare Reason code carries no textual
// hint, so the safe outcome is FAILED.
func TestCorrelatorClassifiesBusyRejection(t *testing.T) {
	st, camp, lead := newCorrelatorTestStore(t)
	c := NewCorrelator(st, testLogger())
	c.SetRelease(func() {})

	c.Register("action-busy", lead)
	c.Handle(ami.NewMessage("Event", "OriginateResponse", "ActionID", "action-busy",
		"Response", "Failure", "Reason", "3", "Uniqueid", "u-3"))

	if got := c.InFlight(); got != 0 {
		t.Fatalf("InFlight = %d, want 0", got)
	}
	row := leadRow(t, st, camp.ID, lead.ID)
	if row.State != store.StateFailed {
		t.Fatalf("state = %s, want FAILED for reason 3 without a channel", row.State)
	}
}

// Asterisk reports BUSY as a textual reason on some versions.
func TestCorrelatorClassifiesTextRejection(t *testing.T) {
	cases := map[string]store.LeadState{
		"BUSY":               store.StateBusy,
		"NO ANSWER":          store.StateNoAnswer,
		"NOANSWER":           store.StateNoAnswer,
		"CHANUNAVAIL":        store.StateFailed,
		"CONGESTION":         store.StateFailed,
		"Call Rejected (21)": store.StateFailed,
	}
	for reason, want := range cases {
		if got := classifyReject(reason); got != want {
			t.Errorf("classifyReject(%q) = %s, want %s", reason, got, want)
		}
	}
}

// An answered call where nobody pressed anything ends as ANSWERED_NO_DTMF.
func TestCorrelatorAnsweredWithoutDTMF(t *testing.T) {
	st, camp, lead := newCorrelatorTestStore(t)
	c := NewCorrelator(st, testLogger())
	c.SetRelease(func() {})

	c.Register("action-ok", lead)
	c.Handle(ami.NewMessage("Event", "VarSet", "Variable", VarLeadID, "Value", "1", "Uniqueid", "u-4"))
	c.Handle(ami.NewMessage("Event", "Newstate", "Uniqueid", "u-4", "ChannelStateDesc", "Up"))
	c.Handle(ami.NewMessage("Event", "Hangup", "Uniqueid", "u-4", "Cause", "16"))
	c.Handle(ami.NewMessage("Event", "Hangup", "Uniqueid", "u-4", "Cause", "16")) // duplicate

	row := leadRow(t, st, camp.ID, lead.ID)
	if row.State != store.StateAnswered {
		t.Fatalf("state = %s, want ANSWERED_NO_DTMF", row.State)
	}
	if row.Attempts != 1 {
		t.Fatalf("attempts = %d, want 1 (duplicate hangup must not double count)", row.Attempts)
	}
	// A late OriginateResponse must not resurrect a finished call.
	c.Handle(ami.NewMessage("Event", "OriginateResponse", "ActionID", "action-ok",
		"Response", "Success", "Uniqueid", "u-4"))
	if got := c.InFlight(); got != 0 {
		t.Fatalf("InFlight = %d after late response, want 0", got)
	}
}

// A channel that never reaches Up and hangs up with cause 19 is NO_ANSWER.
func TestCorrelatorNoAnswer(t *testing.T) {
	st, camp, lead := newCorrelatorTestStore(t)
	c := NewCorrelator(st, testLogger())
	c.SetRelease(func() {})

	c.Register("action-na", lead)
	c.Handle(ami.NewMessage("Event", "VarSet", "Variable", VarLeadID, "Value", "1", "Uniqueid", "u-5"))
	c.Handle(ami.NewMessage("Event", "Hangup", "Uniqueid", "u-5", "Cause", "19", "Cause-txt", "No answer"))

	row := leadRow(t, st, camp.ID, lead.ID)
	if row.State != store.StateNoAnswer {
		t.Fatalf("state = %s, want NO_ANSWER", row.State)
	}
}

// A call that never receives its final event must be closed by the watchdog,
// otherwise it holds a channel slot for the rest of the run.
func TestCorrelatorExpireStale(t *testing.T) {
	st, camp, lead := newCorrelatorTestStore(t)
	c := NewCorrelator(st, testLogger())

	var releases int
	c.SetRelease(func() { releases++ })

	c.Register("action-stale", lead)
	c.Handle(ami.NewMessage("Event", "VarSet", "Variable", VarLeadID, "Value", "1", "Uniqueid", "u-stale"))
	if got := c.InFlight(); got != 1 {
		t.Fatalf("InFlight = %d, want 1 after registering", got)
	}

	// Nothing is old enough yet.
	if expired := c.ExpireStale(time.Now().UTC().Add(-time.Hour)); len(expired) != 0 {
		t.Fatalf("ExpireStale expired %d calls, want 0 for a fresh call", len(expired))
	}

	expired := c.ExpireStale(time.Now().UTC().Add(time.Second))
	if len(expired) != 1 {
		t.Fatalf("ExpireStale expired %d calls, want 1", len(expired))
	}
	if expired[0].LeadID != lead.ID || expired[0].Uniqueid != "u-stale" {
		t.Fatalf("expired call = %+v, want lead %d with uniqueid u-stale", expired[0], lead.ID)
	}
	if got := c.InFlight(); got != 0 {
		t.Fatalf("InFlight = %d, want 0 after expiry", got)
	}
	if releases != 1 {
		t.Fatalf("release called %d times, want 1", releases)
	}

	row := leadRow(t, st, camp.ID, lead.ID)
	if row.State != store.StateFailed {
		t.Fatalf("state = %s, want FAILED", row.State)
	}
	if row.Attempts != 1 {
		t.Fatalf("attempts = %d, want 1", row.Attempts)
	}

	// A second sweep must not expire or persist the same call twice.
	if again := c.ExpireStale(time.Now().UTC().Add(time.Hour)); len(again) != 0 {
		t.Fatalf("second ExpireStale expired %d calls, want 0", len(again))
	}
	if releases != 1 {
		t.Fatalf("release called %d times after a second sweep, want 1", releases)
	}
}

// Cancel only forgets the registration: the dialer owns the channel semaphore
// and frees the slot itself, so a cancel must never free (or count) a call.
func TestCorrelatorCancelDoesNotRelease(t *testing.T) {
	st, _, lead := newCorrelatorTestStore(t)
	c := NewCorrelator(st, testLogger())

	var releases int
	c.SetRelease(func() { releases++ })

	c.Register("action-cancel", lead)
	if !c.Cancel("action-cancel") {
		t.Fatal("Cancel returned false for a registered action")
	}
	if got := c.InFlight(); got != 0 {
		t.Fatalf("InFlight = %d, want 0 after Cancel", got)
	}
	if releases != 0 {
		t.Fatalf("release called %d times, want 0: the dialer frees the slot", releases)
	}
	if c.Cancel("action-cancel") {
		t.Fatal("Cancel returned true for an unknown action")
	}
}

func TestCPSLimiterSpacesCalls(t *testing.T) {
	limiter, err := NewCPSLimiter(20) // one call every 50ms
	if err != nil {
		t.Fatal(err)
	}
	defer limiter.Stop()
	if got := limiter.Interval(); got != 50*time.Millisecond {
		t.Fatalf("Interval = %s, want 50ms", got)
	}

	ctx := context.Background()
	start := time.Now()
	for i := 0; i < 3; i++ {
		if err := limiter.Wait(ctx); err != nil {
			t.Fatalf("Wait: %v", err)
		}
	}
	// Two gaps of ~50ms between three tokens.
	if elapsed := time.Since(start); elapsed < 90*time.Millisecond {
		t.Fatalf("three tokens in %s, expected >= 90ms", elapsed)
	}
}

func TestCPSLimiterUnlimitedAndCancellation(t *testing.T) {
	unlimited, err := NewCPSLimiter(0)
	if err != nil {
		t.Fatal(err)
	}
	unlimited.Stop() // must not panic without a ticker
	if err := unlimited.Wait(context.Background()); err != nil {
		t.Fatalf("unlimited Wait: %v", err)
	}

	if _, err := NewCPSLimiter(-1); err == nil {
		t.Fatal("negative CPS must be rejected")
	}

	slow, err := NewCPSLimiter(1) // 1s
	if err != nil {
		t.Fatal(err)
	}
	defer slow.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := slow.Wait(ctx); err == nil {
		t.Fatal("Wait must return the context error")
	}
}
