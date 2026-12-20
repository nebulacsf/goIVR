package tui

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"goivr/internal/store"
)

// campaignsModel builds a root model whose deps carry a real throwaway store,
// which is what the campaign-level actions need: they read the impact before
// asking for a confirmation.
func campaignsModel(t *testing.T) (*Model, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "tui.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	m := newModel(Deps{
		DBPath:       "tui.db",
		Version:      "test",
		Bridge:       &fakeBridge{},
		HeartbeatTTL: 15 * time.Second,
	})
	m.deps.Store = st
	m.w, m.h = 120, 40
	return m, st
}

// c opens the form that creates a campaign, and the form is generated from the
// command tree like every other one.
func TestCampaignsCreateKeyOpensTheCreateForm(t *testing.T) {
	m, _ := campaignsModel(t)
	press(m, "c")
	form, ok := m.top().(*formPanel)
	if !ok {
		t.Fatalf("c opened %T, want the create-campaign form", m.top())
	}
	if got, want := strings.Join(form.path, " "), "campaigns create"; got != want {
		t.Fatalf("the form runs %q, want %q", got, want)
	}
}

// With no campaign selected there is nothing to delete, so d must not open a
// modal nor reach the store.
func TestCampaignsDeleteKeyWithoutSelectionDoesNothing(t *testing.T) {
	m, _ := campaignsModel(t)
	cmd := press(m, "d")
	if cmd != nil {
		t.Fatalf("d on an empty table returned a command")
	}
	if _, still := m.top().(*campaignsPanel); !still {
		t.Fatalf("d on an empty table left the root screen: %T", m.top())
	}
}

// d on a selected campaign counts the impact and hands it to the modal through
// campaignImpactMsg, the same shape listImpactMsg has for lists.
func TestCampaignsDeleteKeyProducesTheImpactMessage(t *testing.T) {
	m, st := campaignsModel(t)
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ImportLeads(ctx, camp.ID, 0, []store.LeadInput{{Phone: "600111222"}}); err != nil {
		t.Fatal(err)
	}
	root, ok := m.top().(*campaignsPanel)
	if !ok {
		t.Fatalf("root screen is %T, want the campaigns table", m.top())
	}
	root.applyData(campaignsData{
		rows:  []store.CampaignSummary{{Campaign: *camp, Total: 1, Pending: 1}},
		runs:  map[int64]int{},
		taken: time.Now().UTC(),
	})

	cmd := press(m, "d")
	if cmd == nil {
		t.Fatal("d on a selected campaign returned no command")
	}
	msg, ok := cmd().(campaignImpactMsg)
	if !ok {
		t.Fatalf("d produced %T, want a campaignImpactMsg", cmd())
	}
	if msg.imp.Name != "promo" || msg.imp.Leads != 1 || msg.imp.Lists != 1 {
		t.Errorf("impact = %+v, want the selected campaign's lists and leads", msg.imp)
	}

	// The root model turns that message into the confirmation modal.
	m.Update(msg)
	if _, open := m.top().(*confirmPanel); !open {
		t.Fatalf("campaignImpactMsg opened %T, want the confirm modal", m.top())
	}
}

// A fresh heartbeat means a run is marking right now: the action is refused
// before any modal is shown, so the operator never picks an option that cannot
// work.
func TestCampaignsDeleteIsRefusedWhileARunIsLive(t *testing.T) {
	m, st := campaignsModel(t)
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertRunState(ctx, store.RunState{CampaignID: camp.ID, PID: 4242, MaxChannels: 5}); err != nil {
		t.Fatal(err)
	}
	root := m.top().(*campaignsPanel)
	root.applyData(campaignsData{
		rows:  []store.CampaignSummary{{Campaign: *camp}},
		runs:  map[int64]int{camp.ID: 1},
		taken: time.Now().UTC(),
	})

	cmd := press(m, "d")
	if cmd == nil {
		t.Fatal("d on a campaign with a live run returned no command")
	}
	msg, ok := cmd().(cmdDoneMsg)
	if !ok {
		t.Fatalf("d produced %T, want a refusal (cmdDoneMsg)", cmd())
	}
	if msg.res.Err == nil || !strings.Contains(msg.res.Err.Error(), "live") {
		t.Fatalf("refusal error = %v, want it to mention the live run", msg.res.Err)
	}
}

// The campaign modal offers a closed set of answers and states what is lost and
// what survives, exactly like the list one.
func TestDeleteCampaignModalOffersOnlyExplicitChoices(t *testing.T) {
	imp := store.CampaignDeleteImpact{
		CampaignID: 1, Name: "promo", Lists: 2, Leads: 120, Pending: 100,
		Interested: 3, Calls: 42, WebhooksPending: 2,
	}
	modal := deleteCampaignConfirm(imp)
	keys := modal.keys.ShortHelp()
	got := make([]string, 0, len(keys))
	for _, bnd := range keys {
		got = append(got, bnd.Keys()...)
	}
	joined := strings.Join(got, ",")
	for _, want := range []string{"y", "f", "esc"} {
		if !strings.Contains(joined, want) {
			t.Errorf("modal help %q does not mention %q", joined, want)
		}
	}
	body := strings.Join(modal.body, "\n")
	for _, want := range []string{"promo", "120", "INTERESTED_1", "call_logs", "webhook"} {
		if !strings.Contains(body, want) {
			t.Errorf("modal body does not mention %q:\n%s", want, body)
		}
	}
	if !strings.Contains(body, "survive") {
		t.Errorf("modal body does not say the call history survives:\n%s", body)
	}
}

// The help footer of the root screen has to announce both new keys, or an
// operator would never find them.
func TestCampaignsHelpNamesCreateAndDelete(t *testing.T) {
	m, _ := campaignsModel(t)
	help := m.top().help(m)
	short := make([]string, 0, len(help.ShortHelp()))
	for _, bnd := range help.ShortHelp() {
		short = append(short, bnd.Help().Key)
	}
	joined := strings.Join(short, " ")
	for _, want := range []string{"c", "d"} {
		if !strings.Contains(joined, want) {
			t.Errorf("footer %q does not offer %q", joined, want)
		}
	}
}
