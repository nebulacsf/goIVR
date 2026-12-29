package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	"goivr/internal/store"
)

// w on the root screen opens the webhook queue panel, and the panel is the same
// data `goivr webhooks` prints: a real read of webhook_queue, no CLI involved.
func TestWebhooksKeyOpensTheQueuePanel(t *testing.T) {
	m, st := campaignsModel(t)
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	dead := seedQueueWebhook(t, st, camp.ID, "600111222", store.WebhookDead, 5)

	press(m, "w")
	p, ok := m.top().(*webhooksPanel)
	if !ok {
		t.Fatalf("w opened %T, want the webhooks panel", m.top())
	}
	if p.title(m) == "" {
		t.Error("the webhooks panel has no title")
	}

	// The rows the panel renders come from a real ListWebhookQueue call.
	rows, err := st.ListWebhookQueue(ctx, p.filter())
	if err != nil {
		t.Fatalf("ListWebhookQueue: %v", err)
	}
	p.applyRows(rows)
	if p.tbl.rowCount() != 1 {
		t.Fatalf("the panel shows %d row(s), want 1", p.tbl.rowCount())
	}
	if p.dead != 1 {
		t.Errorf("dead counter = %d, want 1 (a DEAD job must be visible as such)", p.dead)
	}
	if got := p.tbl.selectedID(); got != itoa64(dead) {
		t.Errorf("selected id = %q, want %q", got, itoa64(dead))
	}
	if view := p.view(m); !strings.Contains(view, "DEAD") {
		t.Errorf("the view does not mark the DEAD job:\n%s", view)
	}
}

// R only ever runs an explicit selection: with no campaign and no row the panel
// refuses instead of requeueing the whole outbox.
func TestWebhooksRetryRefusesAnImplicitSelection(t *testing.T) {
	m, _ := campaignsModel(t)
	press(m, "w")
	p, ok := m.top().(*webhooksPanel)
	if !ok {
		t.Fatalf("w opened %T, want the webhooks panel", m.top())
	}
	// Empty campaign and empty table: nothing is selected.
	if cmd := p.retry(m); cmd != nil {
		t.Fatal("retry without a selection returned a command")
	}
	if m.bannerKind != bannerErr || !strings.Contains(m.bannerText, "never implicit") {
		t.Errorf("banner = %q (%v), want the explicit-selection refusal", m.bannerText, m.bannerKind)
	}
}

// With a campaign in scope, R opens a confirm modal whose choice runs the real
// `webhooks retry` through the bridge, so the CLI keeps its own guards.
func TestWebhooksRetryConfirmRunsTheBridgedCommand(t *testing.T) {
	b := &fakeBridge{}
	m, _ := campaignsModel(t)
	m.deps.Bridge = b
	p := newWebhooksPanel("promo")
	m.push(p)

	p.retry(m)
	modal, ok := m.top().(*confirmPanel)
	if !ok {
		t.Fatalf("retry opened %T, want the confirm modal", m.top())
	}
	if len(modal.choices) != 1 {
		t.Fatalf("the retry modal offers %d choice(s), want 1", len(modal.choices))
	}
	cmd := press(m, "y")
	if cmd == nil {
		t.Fatal("accepting the retry modal returned no command")
	}
	cmdMessages(t, cmd)
	if len(b.ran) != 1 {
		t.Fatalf("the bridge ran %d command(s), want 1", len(b.ran))
	}
	got := strings.Join(b.ran[0], " ")
	want := "webhooks retry --campaign promo"
	if got != want {
		t.Errorf("bridged command = %q, want %q", got, want)
	}
}

// The purge key never deletes: it always previews, because the row counts are
// the only confirmation an irreversible delete can have.
func TestWebhooksPurgeKeyAlwaysAsksForADryRun(t *testing.T) {
	b := &fakeBridge{}
	m, _ := campaignsModel(t)
	m.deps.Bridge = b
	p := newWebhooksPanel("promo")
	m.push(p)

	// The command is the closure; run it to see what the bridge receives.
	purge := p.purge(m, "720h")
	if purge == nil {
		t.Fatal("purge returned no command")
	}
	cmdMessages(t, purge)
	if len(b.ran) != 1 {
		t.Fatalf("the bridge ran %d command(s), want 1", len(b.ran))
	}
	got := strings.Join(b.ran[0], " ")
	if !strings.Contains(got, "webhooks purge") || !strings.Contains(got, "--dry-run") {
		t.Errorf("bridged command = %q, want webhooks purge --dry-run", got)
	}
	if !strings.Contains(got, "--older-than 720h") {
		t.Errorf("bridged command = %q, want the age bound", got)
	}
}

// A flush scoped to no campaign must say so explicitly, mirroring the refusal the
// command itself produces: the panel never lets the operator discover it.
func TestWebhooksFlushScopesTheCampaignExplicitly(t *testing.T) {
	b := &fakeBridge{}
	m, _ := campaignsModel(t)
	m.deps.Bridge = b

	p := newWebhooksPanel("promo")
	flush := p.flush(m)
	if flush == nil {
		t.Fatal("flush returned no command")
	}
	cmdMessages(t, flush)
	if len(b.ran) == 0 || !strings.Contains(strings.Join(b.ran[0], " "), "--campaign promo") {
		t.Errorf("bridged flush = %v, want --campaign promo", b.ran)
	}

	// Without a campaign and without rows there is nothing to flush.
	empty := newWebhooksPanel("")
	if cmd := empty.flush(m); cmd != nil {
		t.Errorf("flush with nothing queued returned a command")
	}
}

// The maintenance screen reads the same DBStats `goivr db status` prints and
// offers the three maintenance actions as bridged commands.
func TestMaintenanceKeyOpensTheDatabaseScreen(t *testing.T) {
	m, st := campaignsModel(t)
	ctx := context.Background()
	if _, err := st.EnsureCampaign(ctx, "promo"); err != nil {
		t.Fatal(err)
	}

	press(m, "m")
	p, ok := m.top().(*maintenancePanel)
	if !ok {
		t.Fatalf("m opened %T, want the maintenance panel", m.top())
	}

	stats, err := st.DBStats(ctx, m.deps.HeartbeatTTL, time.Now().UTC())
	if err != nil {
		t.Fatalf("DBStats: %v", err)
	}
	p.update(m, dataMsg{key: "maintenance", data: stats})
	if len(p.lines) == 0 {
		t.Fatal("the maintenance screen rendered no line")
	}
	joined := strings.Join(p.lines, "\n")
	for _, want := range []string{"schema version", "campaigns", "webhooks", "executions"} {
		if !strings.Contains(joined, want) {
			t.Errorf("the maintenance screen does not show %q:\n%s", want, joined)
		}
	}
	if view := p.view(m); !strings.Contains(view, "backup") {
		t.Errorf("the maintenance footer does not mention the backup key:\n%s", view)
	}
}

// `b` asks for a destination and then runs the real `db backup` through the
// bridge, so the command's refusal to overwrite stays in force.
func TestMaintenanceBackupRunsTheBridgedCommand(t *testing.T) {
	b := &fakeBridge{}
	m, _ := campaignsModel(t)
	m.deps.Bridge = b
	m.push(newMaintenancePanel())
	press(m, "b")

	prompt, ok := m.top().(*promptPanel)
	if !ok {
		t.Fatalf("b opened %T, want the destination prompt", m.top())
	}
	prompt.ti.SetValue("/tmp/goivr-backup.db")
	cmd := press(m, "enter")
	if cmd == nil {
		t.Fatal("enter on the backup prompt returned no command")
	}
	cmdMessages(t, cmd)
	if len(b.ran) != 1 {
		t.Fatalf("the bridge ran %d command(s), want 1", len(b.ran))
	}
	got := strings.Join(b.ran[0], " ")
	if got != "db backup --out /tmp/goivr-backup.db" {
		t.Errorf("bridged command = %q, want db backup --out <path>", got)
	}
}

// An empty destination must be refused before the bridge is called, so a typo
// cannot produce an empty path argument.
func TestMaintenanceBackupNeedsAPath(t *testing.T) {
	b := &fakeBridge{}
	m, _ := campaignsModel(t)
	m.deps.Bridge = b
	m.push(newMaintenancePanel())
	press(m, "b")

	prompt, ok := m.top().(*promptPanel)
	if !ok {
		t.Fatalf("b opened %T, want the destination prompt", m.top())
	}
	prompt.ti.SetValue("   ")
	if cmd := press(m, "enter"); cmd != nil {
		t.Error("an empty backup path returned a command")
	}
	if len(b.ran) != 0 {
		t.Errorf("the bridge ran %v with an empty path", b.ran)
	}
}

// seedQueueWebhook writes one webhook_queue row in the given state through the
// same EnqueueWebhook path the correlator uses.
func seedQueueWebhook(t *testing.T, st *store.Store, campaignID int64, phone, state string, attempts int) int64 {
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
