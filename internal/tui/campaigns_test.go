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

// The table has to show the lifecycle status, and the four lifecycle keys must
// reach the real commands through the bridge, so the CLI keeps its own guards
// (archiving a campaign with a live run is refused there, not here).
func TestCampaignsTableShowsStatusAndLifecycleKeysBridgeTheCommands(t *testing.T) {
	b := &fakeBridge{}
	m, st := campaignsModel(t)
	m.deps.Bridge = b
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	root := m.top().(*campaignsPanel)
	root.applyData(campaignsData{
		rows:  []store.CampaignSummary{{Campaign: *camp, Total: 2, Pending: 2}},
		runs:  map[int64]int{},
		taken: time.Now().UTC(),
	})
	row := root.tbl.tbl.Rows()[0]
	if row[2] != string(store.CampaignStatusActive) {
		t.Errorf("STATUS cell = %q, want %q", row[2], store.CampaignStatusActive)
	}

	for _, tc := range []struct {
		key  string
		want string
	}{
		{"a", "campaigns activate --campaign promo"},
		{"A", "campaigns archive --campaign promo"},
	} {
		b.ran = nil
		cmd := press(m, tc.key)
		if cmd == nil {
			t.Fatalf("%s on a selected campaign returned no command", tc.key)
		}
		cmd()
		if len(b.ran) != 1 || strings.Join(b.ran[0], " ") != tc.want {
			t.Errorf("%s bridged %v, want %q", tc.key, b.ran, tc.want)
		}
	}

	// Rename and clone open the generated forms, prefilled with the campaign.
	for _, tc := range []struct {
		key  string
		path string
	}{
		{"N", "campaigns rename"},
		{"C", "campaigns clone"},
	} {
		cmd := press(m, tc.key)
		form, ok := m.top().(*formPanel)
		if !ok {
			t.Fatalf("%s opened %T, want a form", tc.key, m.top())
		}
		if got := strings.Join(form.path, " "); got != tc.path {
			t.Errorf("%s opened the form %q, want %q", tc.key, got, tc.path)
		}
		// The form is generated from pflag, so with the fake bridge it carries no
		// fields: only the command path and the label can be asserted here.
		if form.label == "" {
			t.Errorf("%s opened a form with no label", tc.key)
		}
		_ = cmd
		press(m, "esc")
	}
}

// The root screen must honour the key its own footer advertises: i imports.
// n stays bound as an alias so an operator used to it is not left pressing a
// dead key, but it is not what the help promises.
func TestCampaignsImportKeyIsIAndNAliasesIt(t *testing.T) {
	for _, key := range []string{"i", "n"} {
		m, _ := campaignsModel(t)
		press(m, key)
		form, ok := m.top().(*formPanel)
		if !ok {
			t.Fatalf("%s opened %T, want the import form", key, m.top())
		}
		if got, want := strings.Join(form.path, " "), "import"; got != want {
			t.Errorf("%s opened the form %q, want %q", key, got, want)
		}
	}
}

// The footer is what the operator reads first, so it must advertise i for
// importing and stay silent about the n alias.
func TestCampaignsFooterAdvertisesImportOnlyThroughI(t *testing.T) {
	m, _ := campaignsModel(t)
	help := m.top().help(m)
	keys := make([]string, 0, len(help.ShortHelp()))
	for _, bnd := range help.ShortHelp() {
		keys = append(keys, bnd.Help().Key)
	}
	joined := strings.Join(keys, " ")
	if !strings.Contains(joined, "i") {
		t.Errorf("footer %q does not offer i", joined)
	}
	for _, g := range help.FullHelp() {
		for _, bnd := range g {
			for _, k := range bnd.Keys() {
				if k == "n" {
					t.Errorf("help still announces n for %q: the alias must stay undocumented", bnd.Help().Desc)
				}
			}
		}
	}
}

// With a campaign selected the screen has to name the keys that act on it,
// because rename/clone only live in the full help behind '?'.
func TestCampaignsViewNamesTheSelectedCampaignKeys(t *testing.T) {
	m, st := campaignsModel(t)
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	root, ok := m.top().(*campaignsPanel)
	if !ok {
		t.Fatalf("root screen is %T, want the campaigns table", m.top())
	}
	root.applyData(campaignsData{
		rows:  []store.CampaignSummary{{Campaign: *camp}},
		runs:  map[int64]int{},
		taken: time.Now().UTC(),
	})
	view := root.view(m)
	for _, want := range []string{"rename", "promo"} {
		if !strings.Contains(view, want) {
			t.Errorf("root view does not mention %q:\n%s", want, view)
		}
	}

	// With no row there is nothing to rename, so the hint must not promise it.
	root.applyData(campaignsData{taken: time.Now().UTC()})
	if view := root.view(m); strings.Contains(view, "rename") {
		t.Errorf("root view promises rename with no campaign selected:\n%s", view)
	}
}

// The transient counters of the table are the per-state breakdown, so DIAL
// (claimed, no channel), RINGING and INCALL are visible without opening the
// campaign; NA and BUSY left the table because they are retryable outcomes the
// Overview still reports.
func TestCampaignsTableShowsTransientBreakdownInsteadOfNAAndBusy(t *testing.T) {
	m, st := campaignsModel(t)
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	root, ok := m.top().(*campaignsPanel)
	if !ok {
		t.Fatalf("root screen is %T, want the campaigns table", m.top())
	}
	root.applyData(campaignsData{
		rows: []store.CampaignSummary{{
			Campaign: *camp,
			Stats: store.Stats{
				Total: 10, Pending: 4, InProgress: 6,
				Dialing: 3, Ringing: 2, InCall: 1,
				NoAnswer: 7, Busy: 8,
			},
		}},
		runs:  map[int64]int{},
		taken: time.Now().UTC(),
	})

	titles := make([]string, 0, len(root.cols))
	for _, c := range root.cols {
		titles = append(titles, c.Title)
	}
	joined := strings.Join(titles, " ")
	for _, want := range []string{"DIAL", "RINGING", "INCALL"} {
		if !strings.Contains(joined, want) {
			t.Errorf("header %q is missing %q", joined, want)
		}
	}
	for _, gone := range []string{"NA", "BUSY", "LIVE"} {
		for _, title := range titles {
			if title == gone {
				t.Errorf("header %q still has the dropped column %q", joined, gone)
			}
		}
	}

	cells := root.tbl.tbl.Rows()[0]
	// ID, NAME, STATUS, RUN, LEADS, PEND, DIAL, RINGING, INCALL, ...
	for i, want := range map[int]string{6: "3", 7: "2", 8: "1"} {
		if cells[i] != want {
			t.Errorf("cell %d (%s) = %q, want %q", i, titles[i], cells[i], want)
		}
	}
}

// The root footer must announce the three new panels, or nobody would find them.
func TestCampaignsHelpNamesTheAdminPanels(t *testing.T) {
	m, _ := campaignsModel(t)
	help := m.top().help(m)
	joined := ""
	for _, g := range help.FullHelp() {
		for _, bnd := range g {
			joined += " " + bnd.Help().Key
		}
	}
	for _, want := range []string{"w", "u", "m"} {
		if !strings.Contains(joined, want) {
			t.Errorf("help %q does not offer %q", joined, want)
		}
	}
}
