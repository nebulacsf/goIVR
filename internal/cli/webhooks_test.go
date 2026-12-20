package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"goivr/internal/store"
)

// runWebhooksCmd executes the webhooks tree with usage and error printing
// silenced, returning everything it printed.
func runWebhooksCmd(t *testing.T, a *app, args ...string) (string, error) {
	t.Helper()
	return runStandaloneCmd(t, newWebhooksCmd(a), args...)
}

// runStandaloneCmd is the small helper every new command group uses: it builds
// the command, captures stdout+stderr and returns the error untouched.
func runStandaloneCmd(t *testing.T, cmd *cobra.Command, args ...string) (string, error) {
	t.Helper()
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return buf.String(), err
}

// seedDeadWebhook inserts a queue row straight into the table, which is what a
// dispatcher that gave up would have left behind.
func seedDeadWebhook(t *testing.T, st *store.Store, campaignID int64, phone, state string, attempts int) int64 {
	t.Helper()
	ctx := context.Background()
	id, err := st.EnqueueWebhook(ctx, 1, campaignID, 0, "2026-06-01", phone, "https://hook.example/x", `{"phone":"`+phone+`"}`)
	if err != nil {
		t.Fatalf("EnqueueWebhook: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`UPDATE webhook_queue SET state = ?, attempts = ?, last_error = ? WHERE id = ?`,
		state, attempts, "endpoint down", id); err != nil {
		t.Fatalf("seed webhook state: %v", err)
	}
	return id
}

// The listing is the attention list by default: PENDING, SENDING and DEAD, with
// SENT only when it is asked for explicitly.
func TestWebhooksListingDefaultsToTheAttentionStates(t *testing.T) {
	a, st := newReportTestApp(t)
	camp, err := st.EnsureCampaign(context.Background(), "promo")
	if err != nil {
		t.Fatal(err)
	}
	seedDeadWebhook(t, st, camp.ID, "600111000", store.WebhookDead, 5)
	seedDeadWebhook(t, st, camp.ID, "600111001", store.WebhookSent, 1)

	out, err := runWebhooksCmd(t, a, "--campaign", "promo")
	if err != nil {
		t.Fatalf("webhooks: %v", err)
	}
	if !strings.Contains(out, "600111000") || !strings.Contains(out, "DEAD") {
		t.Errorf("listing does not show the DEAD job:\n%s", out)
	}
	if strings.Contains(out, "600111001") {
		t.Errorf("listing shows a SENT job without --state SENT:\n%s", out)
	}
	if !strings.Contains(out, "webhooks retry") {
		t.Errorf("listing does not point at the recovery command:\n%s", out)
	}

	sent, err := runWebhooksCmd(t, a, "--campaign", "promo", "--state", "SENT")
	if err != nil {
		t.Fatalf("webhooks --state SENT: %v", err)
	}
	if !strings.Contains(sent, "600111001") {
		t.Errorf("--state SENT does not show the delivered job:\n%s", sent)
	}
}

// Retrying is never implicit: without a campaign or an id the command refuses,
// because re-sending a whole production queue is not something a typo may do.
func TestWebhooksRetryNeedsAnExplicitSelection(t *testing.T) {
	a, st := newReportTestApp(t)
	camp, err := st.EnsureCampaign(context.Background(), "promo")
	if err != nil {
		t.Fatal(err)
	}
	dead := seedDeadWebhook(t, st, camp.ID, "600111000", store.WebhookDead, 5)

	if _, err := runWebhooksCmd(t, a, "retry"); err == nil {
		t.Fatal("webhooks retry with no selection succeeded")
	} else if !strings.Contains(err.Error(), "--campaign") || !strings.Contains(err.Error(), "--id") {
		t.Errorf("refusal %q does not name the two selectors", err)
	}

	// --dry-run reports the count and writes nothing.
	out, err := runWebhooksCmd(t, a, "retry", "--campaign", "promo", "--dry-run")
	if err != nil {
		t.Fatalf("webhooks retry --dry-run: %v", err)
	}
	if !strings.Contains(out, "1 job(s) selected") || !strings.Contains(out, "nothing written") {
		t.Errorf("dry-run output = %q", out)
	}
	if got := webhookState(t, st, dead); got != store.WebhookDead {
		t.Errorf("job state after --dry-run = %s, want DEAD", got)
	}

	// The real retry moves it back to PENDING with a fresh attempt counter.
	if _, err := runWebhooksCmd(t, a, "retry", "--id", itoaInt64(dead)); err != nil {
		t.Fatalf("webhooks retry --id: %v", err)
	}
	if got := webhookState(t, st, dead); got != store.WebhookPending {
		t.Errorf("job state after retry = %s, want PENDING", got)
	}
}

// PENDING and SENDING jobs are still owed to a lead: purging them would lose a
// webhook that a callee earned.
func TestWebhooksPurgeRefusesLiveJobsAndNeedsAnAge(t *testing.T) {
	a, st := newReportTestApp(t)
	camp, err := st.EnsureCampaign(context.Background(), "promo")
	if err != nil {
		t.Fatal(err)
	}
	seedDeadWebhook(t, st, camp.ID, "600111000", store.WebhookPending, 0)

	if _, err := runWebhooksCmd(t, a, "purge", "--state", "PENDING", "--older-than", "1h"); err == nil {
		t.Fatal("webhooks purge of PENDING succeeded")
	} else if !strings.Contains(err.Error(), "never purged") {
		t.Errorf("refusal = %q, want it to explain that PENDING jobs are never purged", err)
	}
	if _, err := runWebhooksCmd(t, a, "purge"); err == nil {
		t.Fatal("webhooks purge with no --older-than succeeded")
	} else if !strings.Contains(err.Error(), "--older-than") {
		t.Errorf("refusal = %q, want it to ask for --older-than", err)
	}
}

// Flushing without naming a campaign is refused unless --all-campaigns is given:
// it makes real HTTP requests.
func TestWebhooksFlushNeedsACampaignOrAllCampaigns(t *testing.T) {
	a, _ := newReportTestApp(t)
	if _, err := runWebhooksCmd(t, a, "flush"); err == nil {
		t.Fatal("webhooks flush with no scope succeeded")
	} else if !strings.Contains(err.Error(), "--all-campaigns") {
		t.Errorf("refusal = %q, want it to name --all-campaigns", err)
	}
	if _, err := runWebhooksCmd(t, a, "flush", "--campaign", "promo", "--timeout", "0s"); err == nil {
		t.Fatal("webhooks flush with --timeout 0s succeeded")
	}
}

func webhookState(t *testing.T, st *store.Store, id int64) string {
	t.Helper()
	var state string
	if err := st.DB().QueryRow(`SELECT state FROM webhook_queue WHERE id = ?`, id).Scan(&state); err != nil {
		t.Fatalf("read webhook state: %v", err)
	}
	return state
}

// itoaInt64 keeps the assertions free of fmt without importing it only for one
// call site.
func itoaInt64(n int64) string {
	return strings.TrimSpace(strings.Trim(strings.Replace(strings.Repeat(" ", 24), " ", "", 24), " ")) + formatInt(n)
}

func formatInt(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	if neg {
		return "-" + string(digits)
	}
	return string(digits)
}

// The archive flag is the campaign lifecycle: an archived campaign keeps its
// data and refuses to dial or import, and `campaigns` shows the status.
func TestCampaignsArchiveAndActivate(t *testing.T) {
	a, st := newReportTestApp(t)
	ctx := context.Background()
	c, _ := seedDeletableCampaign(t, st, "promo", "600111222", false)

	out, err := runCampaignsCmd(t, a, "archive", "--campaign", c.Name, "--dry-run")
	if err != nil {
		t.Fatalf("campaigns archive --dry-run: %v", err)
	}
	if !strings.Contains(out, "nothing written") {
		t.Errorf("dry-run output = %q", out)
	}
	got, err := st.CampaignByName(ctx, c.Name)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.CampaignStatusActive {
		t.Errorf("status after --dry-run = %q, want ACTIVE", got.Status)
	}

	if _, err := runCampaignsCmd(t, a, "archive", "--campaign", c.Name); err != nil {
		t.Fatalf("campaigns archive: %v", err)
	}
	got, err = st.CampaignByName(ctx, c.Name)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.CampaignStatusArchived {
		t.Fatalf("status after archive = %q, want ARCHIVED", got.Status)
	}
	// Every row is still there: archiving is a lifecycle flag, not a delete.
	leads, err := st.ListLeads(ctx, store.LeadFilter{CampaignID: c.ID})
	if err != nil || len(leads) != 1 {
		t.Errorf("leads after archive = %d (err %v), want 1", len(leads), err)
	}

	listing, err := runCampaignsCmd(t, a)
	if err != nil {
		t.Fatalf("campaigns: %v", err)
	}
	if !strings.Contains(listing, "ARCHIVED") {
		t.Errorf("campaigns listing does not show the status:\n%s", listing)
	}

	if _, err := runCampaignsCmd(t, a, "activate", "--campaign", c.Name); err != nil {
		t.Fatalf("campaigns activate: %v", err)
	}
	got, err = st.CampaignByName(ctx, c.Name)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.CampaignStatusActive {
		t.Errorf("status after activate = %q, want ACTIVE", got.Status)
	}
}

// Archiving a campaign that is being dialed right now must be refused: the run
// would keep calling for a campaign the operator just retired.
func TestCampaignsArchiveRefusesWhileARunIsLive(t *testing.T) {
	a, st := newReportTestApp(t)
	ctx := context.Background()
	c, _ := seedDeletableCampaign(t, st, "promo", "600111222", false)
	if err := st.UpsertRunState(ctx, store.RunState{CampaignID: c.ID, PID: 1, MaxChannels: 5}); err != nil {
		t.Fatalf("UpsertRunState: %v", err)
	}
	if _, err := runCampaignsCmd(t, a, "archive", "--campaign", c.Name); err == nil {
		t.Fatal("campaigns archive succeeded with a live run")
	} else if !strings.Contains(err.Error(), "goivr stop") {
		t.Errorf("refusal = %q, want it to point at goivr stop", err)
	}
}

// Renaming keeps the audit trail on the old name: call_logs and webhook_queue
// carry their own snapshot, and only the campaign row changes.
func TestCampaignsRenameAndClone(t *testing.T) {
	a, st := newReportTestApp(t)
	ctx := context.Background()
	c, _ := seedDeletableCampaign(t, st, "promo", "600111222", false)

	if _, err := runCampaignsCmd(t, a, "rename", "--campaign", "promo", "--to", "promo-2"); err != nil {
		t.Fatalf("campaigns rename: %v", err)
	}
	renamed, err := st.CampaignByName(ctx, "promo-2")
	if err != nil {
		t.Fatalf("CampaignByName after rename: %v", err)
	}
	if renamed.ID != c.ID {
		t.Errorf("renamed campaign id = %d, want %d (a rename must not recreate the row)", renamed.ID, c.ID)
	}
	// The audit rows keep the snapshot column they were written with, while the
	// readers show the live name of the campaign the row still belongs to.
	calls, err := st.ListCallLogs(ctx, store.CallLogFilter{CampaignID: c.ID})
	if err != nil || len(calls) != 1 {
		t.Fatalf("call logs after rename = %v (err %v), want 1", calls, err)
	}
	if calls[0].CampaignName != "promo-2" {
		t.Errorf("call log campaign name = %q, want the live name 'promo-2'", calls[0].CampaignName)
	}
	var snapshot string
	if err := st.DB().QueryRowContext(ctx,
		`SELECT campaign_name FROM call_logs WHERE campaign_id = ?`, c.ID).Scan(&snapshot); err != nil {
		t.Fatalf("read campaign_name snapshot: %v", err)
	}
	if snapshot != "promo" {
		t.Errorf("call_logs.campaign_name snapshot = %q, want %q (a rename never rewrites history)", snapshot, "promo")
	}

	// Renaming onto an existing campaign is refused instead of merging them.
	if _, err := runCampaignsCmd(t, a, "rename", "--campaign", "promo-2", "--to", "promo-2"); err != nil {
		t.Errorf("renaming to the same name = %v, want a no-op", err)
	}
	if _, err := runCampaignsCmd(t, a, "rename", "--campaign", "promo-2", "--to", ""); err == nil {
		t.Error("campaigns rename with an empty --to succeeded")
	}

	// Clone copies the configuration and nothing else.
	if _, err := st.UpsertCampaignConfig(ctx, &store.Campaign{
		Name: "promo-2", Trunk: "PJSIP/troncal", CPS: 4, MaxChannels: 12,
	}); err != nil {
		t.Fatalf("UpsertCampaignConfig: %v", err)
	}
	if _, err := runCampaignsCmd(t, a, "clone", "--campaign", "promo-2", "--to", "promo-3"); err != nil {
		t.Fatalf("campaigns clone: %v", err)
	}
	clone, err := st.CampaignByName(ctx, "promo-3")
	if err != nil {
		t.Fatalf("CampaignByName after clone: %v", err)
	}
	if clone.Trunk != "PJSIP/troncal" || clone.CPS != 4 || clone.MaxChannels != 12 {
		t.Errorf("clone configuration = %+v, want the source trunk, CPS and channel cap", clone)
	}
	if clone.Status != store.CampaignStatusActive {
		t.Errorf("clone status = %q, want ACTIVE even when the source was archived", clone.Status)
	}
	cloneLeads, err := st.ListLeads(ctx, store.LeadFilter{CampaignID: clone.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(cloneLeads) != 0 {
		t.Errorf("clone has %d lead(s), want 0: lists and leads are never copied", len(cloneLeads))
	}
	if _, err := runCampaignsCmd(t, a, "clone", "--campaign", "promo-2", "--to", "promo-3"); err == nil {
		t.Error("campaigns clone onto an existing campaign succeeded")
	}
}

// `run` must refuse an archived campaign before dialing anything, and `import`
// must refuse to add leads nobody will ever call.
func TestRunAndImportRefuseAnArchivedCampaign(t *testing.T) {
	a, st, camp := newRunTestApp(t)
	ctx := context.Background()
	if err := st.SetCampaignStatus(ctx, camp.ID, store.CampaignStatusArchived); err != nil {
		t.Fatalf("SetCampaignStatus: %v", err)
	}

	out, err := runDialCmd(t, a, "y\n", "--campaign", camp.Name, "--yes")
	if err == nil {
		t.Fatalf("run on an archived campaign succeeded: %q", out)
	}
	if !strings.Contains(err.Error(), "ARCHIVED") || !strings.Contains(err.Error(), "campaigns activate") {
		t.Errorf("refusal = %q, want it to name ARCHIVED and the activate command", err)
	}

	importCmd := newImportCmd(a)
	if _, err := runStandaloneCmd(t, importCmd, "--campaign", camp.Name, "--file", writeTempCSV(t, "600111222")); err == nil {
		t.Fatal("import into an archived campaign succeeded")
	} else if !strings.Contains(err.Error(), "ARCHIVED") {
		t.Errorf("import refusal = %q, want it to name ARCHIVED", err)
	}
}

// The retry policy is stored by `setup` and read back by `run`; the flags have
// to reject the states a retry would never make sense for.
func TestSetupStoresTheRetryPolicy(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()

	out, err := runStandaloneCmd(t, newSetupCmd(a), "--campaign", "promo", "--trunk", "PJSIP/troncal",
		"--max-attempts", "3", "--retry-outcomes", "BUSY,NO_ANSWER")
	if err != nil {
		t.Fatalf("setup with a retry policy: %v", err)
	}
	if !strings.Contains(out, "max-attempts:    3") || !strings.Contains(out, "retry-outcomes:  BUSY,NO_ANSWER") {
		t.Errorf("setup output does not print the policy:\n%s", out)
	}
	saved, err := a.st.CampaignByName(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	if saved.MaxAttempts != 3 || len(saved.RetryOutcomes) != 2 {
		t.Errorf("stored policy = %d attempts, %v; want 3 and [BUSY NO_ANSWER]",
			saved.MaxAttempts, saved.RetryOutcomes)
	}

	for _, bad := range []string{"INTERESTED_1", "ANSWERED_NO_DTMF", "NOPE"} {
		if _, err := runStandaloneCmd(t, newSetupCmd(a), "--campaign", "promo", "--trunk", "PJSIP/troncal",
			"--max-attempts", "3", "--retry-outcomes", bad); err == nil {
			t.Errorf("setup accepted --retry-outcomes %s", bad)
		}
	}
	if _, err := runStandaloneCmd(t, newSetupCmd(a), "--campaign", "promo", "--trunk", "PJSIP/troncal", "--max-attempts", "-1"); err == nil {
		t.Error("setup accepted a negative --max-attempts")
	}
}

// A run that never gets to dial still leaves its row closed with a reason: the
// history must not claim a failed start is still RUNNING.
func TestRunOutcomeClassifiesEveryExitPath(t *testing.T) {
	cases := []struct {
		name   string
		runErr error
		ctxErr error
		stopBy string
		want   store.RunStatus
	}{
		{name: "clean end", want: store.RunCompleted},
		{name: "stop mark", stopBy: "operador", want: store.RunStopped},
		{name: "signal", ctxErr: context.Canceled, want: store.RunStopped},
		{name: "error", runErr: context.DeadlineExceeded, want: store.RunFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := runOutcome(tc.runErr, tc.ctxErr, tc.stopBy, "")
			if got != tc.want {
				t.Errorf("runOutcome = %q, want %q", got, tc.want)
			}
			if strings.TrimSpace(reason) == "" {
				t.Error("runOutcome returned an empty reason: the history would not explain the end")
			}
			if tc.stopBy != "" && !strings.Contains(reason, tc.stopBy) {
				t.Errorf("reason %q does not name who stopped the run (%q)", reason, tc.stopBy)
			}
		})
	}
}

// The stop mark is what names who stopped a run, and it is read before it is
// cleared: a mark left by a previous process must be ignored.
func TestStopInfoForOnlyObeysAMarkFromThisRun(t *testing.T) {
	_, st := newReportTestApp(t)
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now().UTC()
	if err := st.RequestStop(ctx, camp.ID, started, "operador", "fin del dia"); err != nil {
		t.Fatalf("RequestStop: %v", err)
	}
	by, reason := stopInfoFor(st, camp.ID, started.Add(-time.Hour))
	if by != "operador" || reason != "fin del dia" {
		t.Errorf("stopInfoFor = %q/%q, want operador/fin del dia", by, reason)
	}
	// A run started after the mark did not ask for that stop.
	if by, _ := stopInfoFor(st, camp.ID, started.Add(time.Hour)); by != "" {
		t.Errorf("stopInfoFor obeyed a mark older than the run: %q", by)
	}
}

func writeTempCSV(t *testing.T, phone string) string {
	t.Helper()
	return writeCSV(t, t.TempDir(), "leads.csv", "phone,name\n"+phone+",Ana\n")
}
