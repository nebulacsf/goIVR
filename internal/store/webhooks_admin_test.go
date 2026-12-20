package store

import (
	"context"
	"strings"
	"testing"
	"time"
)

// seedWebhook inserts one job in the state the test needs and returns its id.
// It goes through EnqueueWebhook (the same path the correlator uses) so the
// campaign_name snapshot is written exactly as a real run would write it.
func seedWebhook(t *testing.T, st *Store, campaignID, listID int64, phone, state string, attempts int, created time.Time) int64 {
	t.Helper()
	ctx := context.Background()
	id, err := st.EnqueueWebhook(ctx, 1, campaignID, listID, "2026-06-01", phone, "https://hook.example/x", `{"phone":"`+phone+`"}`)
	if err != nil {
		t.Fatalf("EnqueueWebhook: %v", err)
	}
	if _, err := st.db.ExecContext(ctx,
		`UPDATE webhook_queue SET state = ?, attempts = ?, created_at = ?, last_error = ? WHERE id = ?`,
		state, attempts, created.Format(timeLayout), "endpoint down", id); err != nil {
		t.Fatalf("seed webhook state: %v", err)
	}
	return id
}

func TestListWebhookQueueFiltersByStateAndCampaign(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	promo, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	other, err := st.EnsureCampaign(ctx, "other")
	if err != nil {
		t.Fatal(err)
	}
	list, err := st.EnsureList(ctx, promo.ID, "2026-06-01", "hoy.csv")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()

	deadPromo := seedWebhook(t, st, promo.ID, list.ID, "600111000", WebhookDead, 5, now.Add(-72*time.Hour))
	pendingPromo := seedWebhook(t, st, promo.ID, list.ID, "600111001", WebhookPending, 0, now)
	sentPromo := seedWebhook(t, st, promo.ID, list.ID, "600111002", WebhookSent, 1, now.Add(-48*time.Hour))
	deadOther := seedWebhook(t, st, other.ID, 0, "600222000", WebhookDead, 5, now)

	all, err := st.ListWebhookQueue(ctx, WebhookFilter{Limit: 10})
	if err != nil {
		t.Fatalf("ListWebhookQueue: %v", err)
	}
	if len(all) != 4 {
		t.Fatalf("ListWebhookQueue = %d rows, want 4", len(all))
	}

	onlyDead, err := st.ListWebhookQueue(ctx, WebhookFilter{States: []string{WebhookDead}, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(onlyDead) != 2 {
		t.Fatalf("ListWebhookQueue(DEAD) = %d rows, want 2", len(onlyDead))
	}
	for _, r := range onlyDead {
		if r.State != WebhookDead {
			t.Errorf("row %d has state %q, want DEAD", r.ID, r.State)
		}
	}

	scoped, err := st.ListWebhookQueue(ctx, WebhookFilter{CampaignID: promo.ID, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(scoped) != 3 {
		t.Fatalf("ListWebhookQueue(promo) = %d rows, want 3", len(scoped))
	}
	for _, r := range scoped {
		if r.CampaignID != promo.ID {
			t.Errorf("row %d belongs to campaign %d, want %d", r.ID, r.CampaignID, promo.ID)
		}
		if r.CampaignName != "promo" {
			t.Errorf("row %d campaign name = %q, want the snapshot 'promo'", r.ID, r.CampaignName)
		}
	}

	// An unknown state is an error, not an empty listing: a typo must not look
	// like "nothing queued".
	if _, err := st.ListWebhookQueue(ctx, WebhookFilter{States: []string{"NOPE"}}); err == nil {
		t.Error("ListWebhookQueue accepted an unknown state")
	}

	// The payload is only read when the caller asks for it.
	withPayload, err := st.ListWebhookQueue(ctx, WebhookFilter{IncludePayload: true, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[int64]bool{}
	for _, r := range withPayload {
		seen[r.ID] = true
		if r.Payload == "" {
			t.Errorf("row %d has an empty payload with IncludePayload", r.ID)
		}
	}
	for _, id := range []int64{deadPromo, pendingPromo, sentPromo, deadOther} {
		if !seen[id] {
			t.Errorf("row %d missing from the payload listing", id)
		}
	}
	plain, err := st.ListWebhookQueue(ctx, WebhookFilter{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range plain {
		if r.Payload != "" {
			t.Errorf("row %d carries a payload in the plain listing", r.ID)
		}
	}
}

func TestRetryWebhooksOnlyTouchesDeadAndNeedsASelection(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()

	dead := seedWebhook(t, st, camp.ID, 0, "600111000", WebhookDead, 5, now.Add(-time.Hour))
	sent := seedWebhook(t, st, camp.ID, 0, "600111001", WebhookSent, 1, now.Add(-time.Hour))
	pending := seedWebhook(t, st, camp.ID, 0, "600111002", WebhookPending, 2, now)

	// No selection: refused. Retrying a whole production queue is never implicit.
	if _, err := st.RetryWebhooks(ctx, WebhookRetryOptions{}); err == nil {
		t.Error("RetryWebhooks with no selection succeeded")
	}

	preview, err := st.RetryWebhooks(ctx, WebhookRetryOptions{CampaignID: camp.ID, DryRun: true})
	if err != nil {
		t.Fatalf("RetryWebhooks dry-run: %v", err)
	}
	if preview.Retried != 1 || preview.Selected != 3 || preview.Skipped != 2 || preview.Applied {
		t.Errorf("dry-run result = %+v, want 1 retried, 3 selected, 2 skipped, nothing applied", preview)
	}

	res, err := st.RetryWebhooks(ctx, WebhookRetryOptions{CampaignID: camp.ID})
	if err != nil {
		t.Fatalf("RetryWebhooks: %v", err)
	}
	if res.Retried != 1 || !res.Applied {
		t.Errorf("result = %+v, want 1 retried and applied", res)
	}

	stateOf := func(id int64) (state string, attempts int, errText string) {
		t.Helper()
		if err := st.db.QueryRowContext(ctx,
			`SELECT state, attempts, last_error FROM webhook_queue WHERE id = ?`, id).
			Scan(&state, &attempts, &errText); err != nil {
			t.Fatalf("read webhook %d: %v", id, err)
		}
		return
	}
	if got, attempts, errText := stateOf(dead); got != WebhookPending || attempts != 0 {
		t.Errorf("dead job after retry = %s/attempts %d, want PENDING/0", got, attempts)
	} else if errText != "endpoint down" {
		t.Errorf("last_error after retry = %q, want the original reason kept", errText)
	}
	// SENT must never be delivered twice, and PENDING is already queued: both
	// keep the attempts they had.
	if got, attempts, _ := stateOf(sent); got != WebhookSent || attempts != 1 {
		t.Errorf("sent job after retry = %s/attempts %d, want SENT/1 untouched", got, attempts)
	}
	if got, attempts, _ := stateOf(pending); got != WebhookPending || attempts != 2 {
		t.Errorf("pending job after retry = %s/attempts %d, want PENDING/2 untouched", got, attempts)
	}

	// Re-running the retry finds nothing left to do: the row is no longer DEAD.
	again, err := st.RetryWebhooks(ctx, WebhookRetryOptions{CampaignID: camp.ID})
	if err != nil {
		t.Fatal(err)
	}
	if again.Retried != 0 || again.Applied {
		t.Errorf("second retry = %+v, want nothing to do", again)
	}

	// A selection by id works on its own and ignores rows outside it.
	other := seedWebhook(t, st, camp.ID, 0, "600111003", WebhookDead, 5, now)
	if _, err := st.db.ExecContext(ctx, `UPDATE webhook_queue SET state = ? WHERE id = ?`, WebhookDead, dead); err != nil {
		t.Fatal(err)
	}
	byID, err := st.RetryWebhooks(ctx, WebhookRetryOptions{IDs: []int64{other}})
	if err != nil {
		t.Fatal(err)
	}
	if byID.Retried != 1 {
		t.Errorf("RetryWebhooks(ids) = %+v, want 1", byID)
	}
	if got, _, _ := stateOf(dead); got != WebhookDead {
		t.Errorf("job outside the id selection = %s, want DEAD untouched", got)
	}
}

func TestPurgeWebhooksRefusesLiveJobsAndRespectsTheAge(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()

	oldSent := seedWebhook(t, st, camp.ID, 0, "600111000", WebhookSent, 1, now.Add(-90*24*time.Hour))
	oldDead := seedWebhook(t, st, camp.ID, 0, "600111001", WebhookDead, 5, now.Add(-90*24*time.Hour))
	recentSent := seedWebhook(t, st, camp.ID, 0, "600111002", WebhookSent, 1, now.Add(-time.Hour))
	oldPending := seedWebhook(t, st, camp.ID, 0, "600111003", WebhookPending, 0, now.Add(-90*24*time.Hour))

	// A purge without an age bound is refused.
	if _, err := st.PurgeWebhooks(ctx, WebhookPurgeOptions{States: []string{WebhookSent}}); err == nil {
		t.Error("PurgeWebhooks without OlderThan succeeded")
	}
	// PENDING and SENDING are still owed to a lead: never purged.
	for _, live := range []string{WebhookPending, WebhookSending} {
		if _, err := st.PurgeWebhooks(ctx, WebhookPurgeOptions{
			States: []string{live}, OlderThan: now.Add(-30 * 24 * time.Hour),
		}); err == nil || !strings.Contains(err.Error(), "never purged") {
			t.Errorf("PurgeWebhooks(%s) error = %v, want a refusal", live, err)
		}
	}
	if _, err := st.PurgeWebhooks(ctx, WebhookPurgeOptions{OlderThan: now.Add(-30 * 24 * time.Hour)}); err != nil {
		t.Errorf("PurgeWebhooks without an explicit state = %v, want the SENT+DEAD default to apply", err)
	}
	// That call above did delete the old resolved rows, which is the default the
	// CLI documents; put them back so the assertions below start from the same
	// four rows the rest of the test describes.
	oldSent = seedWebhook(t, st, camp.ID, 0, "600111000", WebhookSent, 1, now.Add(-90*24*time.Hour))
	oldDead = seedWebhook(t, st, camp.ID, 0, "600111001", WebhookDead, 5, now.Add(-90*24*time.Hour))

	cutoff := now.Add(-30 * 24 * time.Hour)
	preview, err := st.PurgeWebhooks(ctx, WebhookPurgeOptions{
		OlderThan: cutoff, DryRun: true,
	})
	if err != nil {
		t.Fatalf("PurgeWebhooks dry-run: %v", err)
	}
	if preview.Total != 2 || preview.ByState[WebhookSent] != 1 || preview.ByState[WebhookDead] != 1 || preview.Applied {
		t.Errorf("dry-run result = %+v, want 2 (SENT=1 DEAD=1) and nothing applied", preview)
	}
	pendingBefore, deadBefore, err := st.WebhookQueueDepth(ctx)
	if err != nil {
		t.Fatal(err)
	}

	res, err := st.PurgeWebhooks(ctx, WebhookPurgeOptions{OlderThan: cutoff})
	if err != nil {
		t.Fatalf("PurgeWebhooks: %v", err)
	}
	if res.Total != 2 || !res.Applied {
		t.Errorf("result = %+v, want 2 deleted", res)
	}
	pendingAfter, deadAfter, err := st.WebhookQueueDepth(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if pendingAfter != pendingBefore {
		t.Errorf("pending depth = %d, want %d: PENDING jobs are never purged", pendingAfter, pendingBefore)
	}
	if deadAfter != deadBefore-1 {
		t.Errorf("dead depth = %d, want %d (only the old DEAD row goes)", deadAfter, deadBefore-1)
	}
	rows, err := st.ListWebhookQueue(ctx, WebhookFilter{IncludePayload: false, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	kept := map[int64]bool{}
	for _, r := range rows {
		kept[r.ID] = true
	}
	if kept[oldSent] || kept[oldDead] {
		t.Errorf("old rows survived the purge: %v", kept)
	}
	if !kept[recentSent] || !kept[oldPending] {
		t.Errorf("rows that had to stay were purged: %v", kept)
	}

	// One state at a time is honoured too.
	recentDead := seedWebhook(t, st, camp.ID, 0, "600111004", WebhookDead, 5, now.Add(-90*24*time.Hour))
	onlyDead, err := st.PurgeWebhooks(ctx, WebhookPurgeOptions{
		States: []string{WebhookDead}, OlderThan: cutoff,
	})
	if err != nil {
		t.Fatal(err)
	}
	if onlyDead.Total != 1 || onlyDead.ByState[WebhookDead] != 1 {
		t.Errorf("PurgeWebhooks(DEAD) = %+v, want 1 DEAD row", onlyDead)
	}
	if onlyDead.ByState[WebhookSent] != 0 {
		t.Errorf("PurgeWebhooks(DEAD) reported %d SENT rows", onlyDead.ByState[WebhookSent])
	}
	if _, err := st.db.ExecContext(ctx, `SELECT COUNT(*) FROM webhook_queue WHERE id = ?`, recentDead); err != nil {
		t.Fatal(err)
	}
}
