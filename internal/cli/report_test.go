package cli

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"goivr/internal/store"
)

// newReportTestApp opens a throwaway database wired into an app, the state
// PersistentPreRunE would produce in a real invocation.
func newReportTestApp(t *testing.T) (*app, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "report.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return &app{st: st, log: slog.New(slog.NewTextHandler(io.Discard, nil))}, st
}

// runCampaignsCmd executes the campaigns tree with usage and error printing
// silenced, returning everything it printed to stdout.
func runCampaignsCmd(t *testing.T, a *app, args ...string) (string, error) {
	t.Helper()
	cmd := newCampaignsCmd(a)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return buf.String(), err
}

// campaigns create makes the row and nothing else: the campaign must show up in
// `campaigns` with no trunk, so a run would still refuse to start.
func TestCampaignsCreateInsertsAnUnconfiguredCampaign(t *testing.T) {
	a, st := newReportTestApp(t)
	ctx := context.Background()

	out, err := runCampaignsCmd(t, a, "create", "--campaign", "promo")
	if err != nil {
		t.Fatalf("campaigns create: %v", err)
	}
	if !strings.Contains(out, "promo") || !strings.Contains(out, "goivr setup") {
		t.Errorf("create output = %q, want it to name the campaign and point at setup", out)
	}
	c, err := st.CampaignByName(ctx, "promo")
	if err != nil {
		t.Fatalf("CampaignByName after create: %v", err)
	}
	if c.Trunk != "" || c.ConfiguredAt != nil {
		t.Errorf("campaign = %+v, want an unconfigured row with no trunk", c)
	}
	// --campaign is required: create is never implicit.
	if _, err := runCampaignsCmd(t, a, "create"); err == nil ||
		!strings.Contains(err.Error(), "--campaign is required") {
		t.Errorf("create without --campaign error = %v, want the missing flag", err)
	}
}

// Re-running create must fail instead of silently resetting the configuration:
// the error is what tells the operator to use `setup`.
func TestCampaignsCreateFailsOnDuplicateName(t *testing.T) {
	a, st := newReportTestApp(t)
	ctx := context.Background()
	if _, err := st.EnsureCampaign(ctx, "promo"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertCampaignConfig(ctx, &store.Campaign{Name: "promo", Trunk: "PJSIP/troncal"}); err != nil {
		t.Fatal(err)
	}

	_, err := runCampaignsCmd(t, a, "create", "--campaign", "promo")
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("create on an existing campaign error = %v, want an already-exists refusal", err)
	}
	c, err := st.CampaignByName(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	if c.Trunk != "PJSIP/troncal" {
		t.Errorf("trunk = %q after a refused create, want it untouched", c.Trunk)
	}
}

// seedDeletableCampaign creates a campaign with a list, a lead, one call log and
// a pending webhook, so the delete impact has something to count.
func seedDeletableCampaign(t *testing.T, st *store.Store, name, phone string, interested bool) (store.Campaign, store.List) {
	t.Helper()
	ctx := context.Background()
	c, err := st.EnsureCampaign(ctx, name)
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	l, err := st.CreateList(ctx, c.ID, "2026-06-01", "hoy.csv")
	if err != nil {
		t.Fatalf("CreateList: %v", err)
	}
	if _, _, err := st.ImportLeads(ctx, c.ID, l.ID, []store.LeadInput{{Phone: phone, Name: "Ana"}}); err != nil {
		t.Fatalf("ImportLeads: %v", err)
	}
	leads, err := st.ListLeads(ctx, store.LeadFilter{CampaignID: c.ID})
	if err != nil || len(leads) != 1 {
		t.Fatalf("ListLeads = %v (err %v), want one lead", leads, err)
	}
	state := store.StateAnswered
	if interested {
		state = store.StateInterested
		if err := st.MarkLeadInterested(ctx, leads[0].ID, "u-1"); err != nil {
			t.Fatalf("MarkLeadInterested: %v", err)
		}
	}
	if err := st.InsertCallLog(ctx, store.CallLog{
		CampaignID: c.ID, ListID: l.ID, LeadID: leads[0].ID,
		Phone: phone, Name: "Ana", Outcome: string(state), Uniqueid: "u-1",
	}); err != nil {
		t.Fatalf("InsertCallLog: %v", err)
	}
	if _, err := st.EnqueueWebhook(ctx, leads[0].ID, c.ID, l.ID, l.Name, phone,
		"http://127.0.0.1:1/hook", `{"phone":"`+phone+`"}`); err != nil {
		t.Fatalf("EnqueueWebhook: %v", err)
	}
	return *c, *l
}

// --dry-run must print the impact and write nothing at all.
func TestCampaignsDeleteDryRunPrintsImpactAndWritesNothing(t *testing.T) {
	a, st := newReportTestApp(t)
	c, _ := seedDeletableCampaign(t, st, "promo", "600111222", false)

	out, err := runCampaignsCmd(t, a, "delete", "--campaign", c.Name, "--dry-run")
	if err != nil {
		t.Fatalf("campaigns delete --dry-run: %v", err)
	}
	for _, want := range []string{"lists removed:      1", "leads removed:      1", "call_logs kept:     1", "nothing written"} {
		if !strings.Contains(out, want) {
			t.Errorf("dry-run output does not contain %q:\n%s", want, out)
		}
	}
	if _, err := st.CampaignByName(context.Background(), c.Name); err != nil {
		t.Fatalf("campaign is gone after --dry-run: %v", err)
	}
}

// Deleting a campaign removes its lists and leads but keeps call_logs and the
// pending webhooks, which is the whole point of the v6 snapshot.
func TestCampaignsDeleteKeepsCallLogsAndWebhooks(t *testing.T) {
	a, st := newReportTestApp(t)
	ctx := context.Background()
	c, _ := seedDeletableCampaign(t, st, "promo", "600111222", false)

	out, err := runCampaignsCmd(t, a, "delete", "--campaign", c.Name)
	if err != nil {
		t.Fatalf("campaigns delete: %v", err)
	}
	if !strings.Contains(out, "call_logs kept: 1") {
		t.Errorf("delete output = %q, want it to report the kept call logs", out)
	}
	if _, err := st.CampaignByName(ctx, c.Name); err == nil {
		t.Fatal("the campaign row survived the delete")
	}
	if _, err := st.ListRows(ctx, 0); err != nil {
		t.Fatalf("ListRows after delete: %v", err)
	}
	if rows, err := st.ListRows(ctx, 0); err != nil || len(rows) != 0 {
		t.Errorf("lists after delete = %v (err %v), want none", rows, err)
	}
	calls, err := st.ListCallLogs(ctx, store.CallLogFilter{})
	if err != nil {
		t.Fatalf("ListCallLogs after delete: %v", err)
	}
	if len(calls) != 1 {
		t.Fatalf("call_logs after delete = %d, want 1", len(calls))
	}
	// The snapshot is what keeps the row readable now that the campaign is gone.
	if calls[0].CampaignName != c.Name {
		t.Errorf("call_log campaign name after delete = %q, want %q", calls[0].CampaignName, c.Name)
	}
	hooks, err := st.ListWebhookRows(ctx, 0, "", 10)
	if err != nil {
		t.Fatalf("ListWebhookRows after delete: %v", err)
	}
	if len(hooks) != 1 || hooks[0].CampaignName != c.Name {
		t.Errorf("webhook rows after delete = %+v, want one keeping the campaign name", hooks)
	}
}

// A campaign with INTERESTED_1 leads is refused without --force: those rows are
// what `export --only-interested` prints.
func TestCampaignsDeleteRefusesInterestedWithoutForce(t *testing.T) {
	a, st := newReportTestApp(t)
	c, _ := seedDeletableCampaign(t, st, "promo", "600111222", true)

	_, err := runCampaignsCmd(t, a, "delete", "--campaign", c.Name)
	if err == nil || !strings.Contains(err.Error(), "INTERESTED_1") {
		t.Fatalf("delete of an interested campaign error = %v, want an INTERESTED_1 refusal", err)
	}
	if _, err := st.CampaignByName(context.Background(), c.Name); err != nil {
		t.Fatalf("the campaign was deleted despite the refusal: %v", err)
	}
	if _, err := runCampaignsCmd(t, a, "delete", "--campaign", c.Name, "--force"); err != nil {
		t.Fatalf("campaigns delete --force: %v", err)
	}
	if _, err := st.CampaignByName(context.Background(), c.Name); err == nil {
		t.Fatal("the campaign survived --force")
	}
}

// A fresh heartbeat means a `goivr run` is dialing: the delete has to be refused
// and point at `stop`, and a stale one must not block it.
func TestCampaignsDeleteRefusesWhileARunIsLive(t *testing.T) {
	a, st := newReportTestApp(t)
	ctx := context.Background()
	c, _ := seedDeletableCampaign(t, st, "promo", "600111222", false)

	if err := st.UpsertRunState(ctx, store.RunState{CampaignID: c.ID, PID: 4242, MaxChannels: 10}); err != nil {
		t.Fatalf("UpsertRunState: %v", err)
	}
	_, err := runCampaignsCmd(t, a, "delete", "--campaign", c.Name)
	if err == nil || !strings.Contains(err.Error(), "live") || !strings.Contains(err.Error(), "goivr stop") {
		t.Fatalf("delete with a live run error = %v, want a refusal pointing at stop", err)
	}
	if _, err := st.CampaignByName(ctx, c.Name); err != nil {
		t.Fatalf("the campaign was deleted despite the live run: %v", err)
	}

	// Age the heartbeat past the TTL: it belongs to a dead process and must not
	// stand in the way any more.
	if _, err := st.DB().ExecContext(ctx,
		`UPDATE run_state SET heartbeat_at = ? WHERE pid = 4242`,
		time.Now().UTC().Add(-2*runHeartbeatTTL).Format("2006-01-02T15:04:05Z")); err != nil {
		t.Fatalf("age heartbeat: %v", err)
	}
	if _, err := runCampaignsCmd(t, a, "delete", "--campaign", c.Name); err != nil {
		t.Fatalf("delete with a stale heartbeat: %v", err)
	}
}

// After the campaign is gone `goivr calls` must still list its dial attempts
// with the campaign name, which is what the LEFT JOIN + snapshot buys.
func TestCallsAndLookupStillShowADeletedCampaign(t *testing.T) {
	a, st := newReportTestApp(t)
	ctx := context.Background()
	c, _ := seedDeletableCampaign(t, st, "promo", "600111222", false)

	if _, err := runCampaignsCmd(t, a, "delete", "--campaign", c.Name); err != nil {
		t.Fatalf("campaigns delete: %v", err)
	}

	callsCmd := newCallsCmd(a)
	callsCmd.SilenceUsage = true
	callsCmd.SilenceErrors = true
	var callsOut bytes.Buffer
	callsCmd.SetOut(&callsOut)
	callsCmd.SetErr(&callsOut)
	if err := callsCmd.Execute(); err != nil {
		t.Fatalf("calls after delete: %v", err)
	}
	if !strings.Contains(callsOut.String(), "promo") || !strings.Contains(callsOut.String(), "600111222") {
		t.Errorf("calls output after delete does not show the historical row:\n%s", callsOut.String())
	}

	lookupCmd := newLookupCmd(a)
	lookupCmd.SilenceUsage = true
	lookupCmd.SilenceErrors = true
	var lookupOut bytes.Buffer
	lookupCmd.SetOut(&lookupOut)
	lookupCmd.SetErr(&lookupOut)
	lookupCmd.SetArgs([]string{"--phone", "600111222"})
	if err := lookupCmd.Execute(); err != nil {
		t.Fatalf("lookup after delete: %v", err)
	}
	if !strings.Contains(lookupOut.String(), "promo") {
		t.Errorf("lookup output after delete does not name the deleted campaign:\n%s", lookupOut.String())
	}
	if rows, err := st.ListWebhookRows(ctx, c.ID, "", 10); err != nil || len(rows) != 1 {
		t.Errorf("webhook rows of the deleted campaign = %v (err %v), want the kept job", rows, err)
	}
}
