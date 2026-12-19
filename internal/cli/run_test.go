package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"goivr/internal/store"
)

// newRunTestApp builds an app with one configured campaign, ready for `run` to
// dial: the duplicate-run check happens before anything reaches AMI, so a
// closed port is enough for these tests.
func newRunTestApp(t *testing.T) (*app, *store.Store, store.Campaign) {
	t.Helper()
	a := newTestApp(t)
	ctx := context.Background()
	camp, err := a.st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	cfg := &store.Campaign{
		Name: camp.Name, Trunk: "PJSIP/troncal_salida", Context: "ivr-marca1", Exten: "s",
		CPS: 5, MaxChannels: 10, DrainTimeout: time.Second, CallTimeout: time.Minute,
		AMI: store.AMIConfig{Host: "127.0.0.1", Port: 1, User: "goivr", Secret: "secret"},
	}
	saved, err := a.st.UpsertCampaignConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("UpsertCampaignConfig: %v", err)
	}
	// A campaign with no lead and no list is not runnable: `run` refuses it, so
	// the fixture imports one lead to get the default ACTIVE list in place.
	if _, _, err := a.st.ImportLeads(ctx, saved.ID, 0, []store.LeadInput{{Phone: "5551000001"}}); err != nil {
		t.Fatalf("ImportLeads: %v", err)
	}
	return a, a.st, *saved
}

// runDialCmd executes `run` with stdin wired, returning stdout+stderr and the
// command error, so a test can assert on both the refusal and the prompt.
func runDialCmd(t *testing.T, a *app, stdin string, args ...string) (string, error) {
	t.Helper()
	cmd := newRunCmd(a)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetArgs(args)
	err := cmd.Execute()
	return buf.String(), err
}

// A second `run` on a campaign that is already dialing must be refused with an
// actionable message: two processes duplicate the calls of every lead the first
// one has in flight, because the channel semaphore is per process.
func TestRunRefusesCampaignAlreadyBeingDialed(t *testing.T) {
	a, st, camp := newRunTestApp(t)
	ctx := context.Background()
	if err := st.UpsertRunState(ctx, store.RunState{
		CampaignID: camp.ID, PID: otherPID(), SlotsUsed: 3, MaxChannels: 10,
	}); err != nil {
		t.Fatalf("UpsertRunState: %v", err)
	}

	out, err := runDialCmd(t, a, "y\n", "--campaign", camp.Name)
	if err == nil {
		t.Fatalf("run on a campaign already dialing succeeded, output: %q", out)
	}
	msg := err.Error()
	for _, want := range []string{"already being dialed", "goivr stop", "--allow-duplicate-run"} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal %q does not mention %q", msg, want)
		}
	}
	// Nothing may have been dialed or prompted: the refusal comes first.
	if strings.Contains(out, "channel sample") {
		t.Errorf("the run summary was printed before refusing: %q", out)
	}
}

// --allow-duplicate-run is the escape hatch: the run continues past the check
// and warns instead. The prompt is answered "n" so the test never dials.
func TestRunAllowDuplicateRunProceedsWithWarning(t *testing.T) {
	a, st, camp := newRunTestApp(t)
	ctx := context.Background()
	if err := st.UpsertRunState(ctx, store.RunState{
		CampaignID: camp.ID, PID: otherPID(), SlotsUsed: 1, MaxChannels: 10,
	}); err != nil {
		t.Fatalf("UpsertRunState: %v", err)
	}

	out, err := runDialCmd(t, a, "n\n", "--campaign", camp.Name, "--allow-duplicate-run")
	if err != nil {
		t.Fatalf("run --allow-duplicate-run: %v (output: %q)", err, out)
	}
	if !strings.Contains(out, "aborted: nothing dialed") {
		t.Fatalf("run did not reach the confirmation prompt: %q", out)
	}
	if !strings.Contains(out, "already dialing campaign") {
		t.Errorf("the duplicate warning is missing: %q", out)
	}
}

// A heartbeat older than the TTL is a killed process, not a live one: it must
// never block a new run.
func TestRunIgnoresStaleHeartbeat(t *testing.T) {
	a, st, camp := newRunTestApp(t)
	ctx := context.Background()
	if err := st.UpsertRunState(ctx, store.RunState{
		CampaignID: camp.ID, PID: otherPID(), MaxChannels: 10,
	}); err != nil {
		t.Fatalf("UpsertRunState: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`UPDATE run_state SET heartbeat_at = ?`,
		time.Now().UTC().Add(-time.Hour).Format("2006-01-02T15:04:05Z")); err != nil {
		t.Fatalf("backdate heartbeat: %v", err)
	}

	out, err := runDialCmd(t, a, "n\n", "--campaign", camp.Name)
	if err != nil {
		t.Fatalf("run with a stale heartbeat: %v (output: %q)", err, out)
	}
	if !strings.Contains(out, "aborted: nothing dialed") {
		t.Fatalf("stale heartbeat blocked the run: %q", out)
	}
}

// otherPID returns a pid that is not this process, so the duplicate check sees a
// different run. PID 1 is never the test binary.
func otherPID() int { return 1 }

// `setup` has to say what a live run will pick up by itself and what needs a new
// `run`, instead of letting the operator assume everything applied.
func TestSetupAnnouncesHotReloadAndRestartFields(t *testing.T) {
	a, st, camp := newRunTestApp(t)
	ctx := context.Background()
	if err := st.UpsertRunState(ctx, store.RunState{
		CampaignID: camp.ID, PID: otherPID(), MaxChannels: 10,
	}); err != nil {
		t.Fatalf("UpsertRunState: %v", err)
	}

	cmd := newSetupCmd(a)
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{"--campaign", camp.Name, "--cps", "12"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("setup: %v", err)
	}
	got := errOut.String()
	if !strings.Contains(got, "reloadable in hot") {
		t.Errorf("setup did not list the hot-reloadable fields: %q", got)
	}
	if !strings.Contains(got, "requires a new `goivr run`") {
		t.Errorf("setup did not list the fields that need a restart: %q", got)
	}
	for _, flag := range []string{"--ami-secret", "--webhook-workers"} {
		if !strings.Contains(got, flag) {
			t.Errorf("restart list %q is missing %s", got, flag)
		}
	}
	// The value is still stored: the note is advisory, never a refusal.
	updated, err := st.CampaignByName(ctx, camp.Name)
	if err != nil {
		t.Fatal(err)
	}
	if updated.CPS != 12 {
		t.Errorf("cps = %v, want 12 (the note must not block the write)", updated.CPS)
	}
}

// With no live run the note is noise: `setup` stays quiet on stderr.
func TestSetupStaysQuietWithoutLiveRun(t *testing.T) {
	a, _, camp := newRunTestApp(t)
	cmd := newSetupCmd(a)
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{"--campaign", camp.Name, "--cps", "12"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("setup: %v", err)
	}
	if strings.Contains(errOut.String(), "reloadable in hot") {
		t.Errorf("setup mentioned a live run that does not exist: %q", errOut.String())
	}
}
