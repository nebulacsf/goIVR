package tui

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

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
		cmdMessages(t, cmd)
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
				Interested: 4, AnsweredNoDtm: 9, Failed: 11,
			},
			// The window counters differ from the lead stats on purpose: the
			// 1/ANSWER/FAIL columns must show these, not the lifetime ones.
			Window: store.CallWindowStats{Total: 20, Pressed1: 2, AnsweredNoDtm: 3, Failed: 5},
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
	// ID, NAME, STATUS, RUN, LEADS, PEND, DIAL, RINGING, INCALL, 1, ANSWER, FAIL, ...
	for i, want := range map[int]string{6: "3", 7: "2", 8: "1"} {
		if cells[i] != want {
			t.Errorf("cell %d (%s) = %q, want %q", i, titles[i], cells[i], want)
		}
	}
	// The 1/ANSWER/FAIL columns are the window of the summary, not the lifetime
	// lead stats: 2/3/5, not 4/9/11.
	for i, want := range map[int]string{9: "2", 10: "3", 11: "5"} {
		if cells[i] != want {
			t.Errorf("cell %d (%s) = %q, want the window value %q", i, titles[i], cells[i], want)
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

// cmdMessages runs one tea.Cmd and returns every message it produces, flattening
// a BatchMsg so a test can see both halves of the root refresh.
func cmdMessages(t *testing.T, cmd tea.Cmd) []tea.Msg {
	t.Helper()
	if cmd == nil {
		return nil
	}
	msg := cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		var out []tea.Msg
		for _, c := range batch {
			out = append(out, cmdMessages(t, c)...)
		}
		return out
	}
	return []tea.Msg{msg}
}

// doneOf runs one bridged command and returns its completion message: the
// bridge answers in two beats (a start and an outcome), so a test that only
// wants the outcome flattens the batch and picks the cmdDoneMsg out of it.
func doneOf(t *testing.T, cmd tea.Cmd) cmdDoneMsg {
	t.Helper()
	if cmd == nil {
		t.Fatal("no command to run")
	}
	for _, msg := range cmdMessages(t, cmd) {
		if done, ok := msg.(cmdDoneMsg); ok {
			return done
		}
	}
	t.Fatalf("the command produced no cmdDoneMsg")
	return cmdDoneMsg{}
}

// dataKeys returns the dataMsg keys a refresh emitted, in order.
func dataKeys(msgs []tea.Msg) []string {
	keys := make([]string, 0, len(msgs))
	for _, msg := range msgs {
		if d, ok := msg.(dataMsg); ok {
			keys = append(keys, d.key)
		}
	}
	return keys
}

func hasKey(keys []string, want string) bool {
	for _, k := range keys {
		if k == want {
			return true
		}
	}
	return false
}

// deliverRootRefresh runs the root refresh and hands every message back to the
// model, so the panel state ends up exactly as it would in a live session.
func deliverRootRefresh(t *testing.T, m *Model, cmd tea.Cmd) []string {
	t.Helper()
	msgs := cmdMessages(t, cmd)
	for _, msg := range msgs {
		m.Update(msg)
	}
	return dataKeys(msgs)
}

// ListCampaigns aggregates every lead, call and webhook row of the database, so
// the root screen must not ask it on every two-second tick: the heartbeats stay
// on each tick, the counters are reused until the cache expires.
func TestCampaignsRootCachesTheCountersAggregate(t *testing.T) {
	m, st := campaignsModel(t)
	ctx := context.Background()
	if _, err := st.EnsureCampaign(ctx, "promo"); err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	root := m.top().(*campaignsPanel)

	first := deliverRootRefresh(t, m, root.refresh(m))
	if !hasKey(first, "campaigns-runs") || !hasKey(first, "campaigns-rows") {
		t.Fatalf("first refresh emitted %v, want both the heartbeats and the counters", first)
	}
	if len(root.data.rows) != 1 || root.data.rows[0].Name != "promo" {
		t.Fatalf("root rows = %+v, want the campaign", root.data.rows)
	}

	// Inside the TTL the tick re-reads only the heartbeats.
	second := deliverRootRefresh(t, m, root.refresh(m))
	if hasKey(second, "campaigns-rows") {
		t.Errorf("a tick inside the TTL re-emitted the counters aggregate: %v", second)
	}
	if !hasKey(second, "campaigns-runs") {
		t.Errorf("a tick dropped the heartbeat read: %v", second)
	}

	// The manual refresh bypasses the cache, so the operator never waits for it.
	manual := dataKeys(cmdMessages(t, press(m, "r")))
	if !hasKey(manual, "campaigns-rows") {
		t.Errorf("r inside the TTL emitted %v, want the counters read", manual)
	}
	// That read is still in flight, so it has to be answered before the next one.
	root.update(m, dataMsg{key: "campaigns-rows", data: root.data.rows})

	// An expired cache reads them again on its own.
	root.rowsAt = time.Now().UTC().Add(-campaignsCacheTTL - time.Second)
	expired := deliverRootRefresh(t, m, root.refresh(m))
	if !hasKey(expired, "campaigns-rows") {
		t.Errorf("a tick after the TTL emitted %v, want the counters read", expired)
	}
}

// A bridged command just changed the database, so the cached counters must be
// dropped: the next tick has to read them without waiting for the TTL.
func TestCampaignsRootDropsTheCacheAfterBridgedCommand(t *testing.T) {
	m, st := campaignsModel(t)
	ctx := context.Background()
	if _, err := st.EnsureCampaign(ctx, "promo"); err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	root := m.top().(*campaignsPanel)
	deliverRootRefresh(t, m, root.refresh(m))

	// The cache is fresh now: a plain tick would not re-emit the counters.
	if keys := dataKeys(cmdMessages(t, root.refresh(m))); hasKey(keys, "campaigns-rows") {
		t.Fatalf("setup: the counters read is not cached: %v", keys)
	}

	_, cmd := m.Update(cmdDoneMsg{label: "import", res: Result{}, silent: true})
	keys := dataKeys(cmdMessages(t, cmd))
	if !hasKey(keys, "campaigns-rows") {
		t.Errorf("after a bridged command the refresh emitted %v, want the counters read", keys)
	}
}

// The aggregate is single-flight: while the counters read is in flight, no tick
// may start another one, however often it fires.
func TestCampaignsRootCountersReadIsSingleFlight(t *testing.T) {
	m, st := campaignsModel(t)
	ctx := context.Background()
	if _, err := st.EnsureCampaign(ctx, "promo"); err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	root := m.top().(*campaignsPanel)

	// Emit the read but never answer it: it is still in flight.
	keys := dataKeys(cmdMessages(t, root.refresh(m)))
	if !hasKey(keys, "campaigns-rows") {
		t.Fatalf("first refresh emitted %v, want the counters read", keys)
	}
	if !root.rowsInFlight {
		t.Fatal("the read was emitted without arming the single-flight guard")
	}
	for i := 0; i < 3; i++ {
		again := dataKeys(cmdMessages(t, root.refresh(m)))
		if hasKey(again, "campaigns-rows") {
			t.Fatalf("refresh %d started a second counters read while one was in flight: %v", i, again)
		}
	}
	// Even the forced refresh respects the guard: two aggregates must never
	// overlap, so `r` before the answer only re-reads the heartbeats.
	forced := dataKeys(cmdMessages(t, root.refreshForce(m, true)))
	if hasKey(forced, "campaigns-rows") {
		t.Errorf("a forced refresh overlapped the in-flight aggregate: %v", forced)
	}

	// Answering it frees the guard.
	root.update(m, dataMsg{key: "campaigns-rows", data: root.data.rows})
	if root.rowsInFlight {
		t.Fatal("the answer did not clear the single-flight guard")
	}
	if keys := dataKeys(cmdMessages(t, root.refreshForce(m, true))); !hasKey(keys, "campaigns-rows") {
		t.Errorf("after the answer a forced refresh emitted %v, want the counters read", keys)
	}
}

// A failing aggregate must not wipe the table or paint an error banner: the
// counters the operator is already reading are still the best answer available.
func TestCampaignsRootKeepsTheTableWhenTheAggregateFails(t *testing.T) {
	m, st := campaignsModel(t)
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	root := m.top().(*campaignsPanel)
	root.update(m, dataMsg{key: "campaigns-rows", data: []store.CampaignSummary{{Campaign: *camp, Total: 600000, Pending: 10}}})
	if got := root.tbl.tbl.Rows(); len(got) != 1 || got[0][1] != "promo" {
		t.Fatalf("setup: table = %v, want the promo row", got)
	}
	stamped := root.rowsAt

	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	root.update(m, dataMsg{key: "campaigns-rows", err: fmt.Errorf("store: list campaigns: context deadline exceeded")})

	if got := root.tbl.tbl.Rows(); len(got) != 1 || got[0][1] != "promo" {
		t.Errorf("a failed aggregate wiped the table: %v", got)
	}
	if m.bannerText != "" || m.bannerKind == bannerErr {
		t.Errorf("a failed aggregate raised the banner %q", m.bannerText)
	}
	if !root.rowsAt.Equal(stamped) {
		t.Errorf("a failed aggregate marked the counters as fresh: rowsAt = %v, want %v", root.rowsAt, stamped)
	}
}

// The entry screen is the first thing an operator sees, and the aggregate it
// needs walks the whole database: while the first read is in flight the table
// must say "loading…", never the empty-state message that announces there are
// no campaigns.
func TestCampaignsRootShowsLoadingInsteadOfTheEmptyState(t *testing.T) {
	m, st := campaignsModel(t)
	ctx := context.Background()
	if _, err := st.EnsureCampaign(ctx, "promo"); err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	root := m.top().(*campaignsPanel)

	// Emit the refresh and never answer it: the read is in flight.
	cmd := root.refresh(m)
	if cmd == nil {
		t.Fatal("the first refresh emitted nothing")
	}
	if view := root.view(m); !strings.Contains(view, "loading…") {
		t.Fatalf("the first paint does not say loading:\n%s", view)
	} else if strings.Contains(view, "no campaigns yet") {
		t.Errorf("the first paint announced there are no campaigns:\n%s", view)
	}
	if !root.reading() {
		t.Error("the entry screen does not report its read as in flight")
	}

	// Phase 1 paints the campaigns themselves as soon as it answers, and the
	// counters read it arms is reported as in flight until it is answered.
	pendingRows := false
	for _, msg := range cmdMessages(t, cmd) {
		if d, ok := msg.(dataMsg); ok && d.key == "campaigns-rows" {
			pendingRows = true
			continue
		}
		m.Update(msg)
	}
	if view := root.view(m); !strings.Contains(view, "promo") {
		t.Errorf("phase 1 did not paint the campaign:\n%s", view)
	}
	if !pendingRows {
		t.Fatal("the refresh did not emit the counters read")
	}
	if !root.reading() {
		t.Error("the counters read that phase 1 triggers is not reported as in flight")
	}

	// The counters arrive last and fill the numbers in place.
	root.update(m, dataMsg{key: "campaigns-rows", data: []store.CampaignSummary{{
		Campaign: store.Campaign{ID: 1, Name: "promo"},
		Stats:    store.Stats{Total: 1234, Pending: 56},
	}}})
	view := root.view(m)
	if !strings.Contains(view, "1.2k") || !strings.Contains(view, "56") {
		t.Errorf("phase 2 did not paint the counters:\n%s", view)
	}
	if root.reading() {
		t.Error("the entry screen still reports a read in flight after the answer")
	}
}

// The two phases must never paint a zero the operator did not read: until the
// counters of a campaign arrive its cells are placeholders, and once they are
// painted a later shell refresh keeps them.
func TestCampaignsRootKeepsTheCountersWhileShellsArrive(t *testing.T) {
	m, st := campaignsModel(t)
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	root := m.top().(*campaignsPanel)
	root.update(m, dataMsg{key: "campaigns-shells", data: campaignsShells{
		shells:    []store.CampaignShell{{Campaign: *camp}},
		watermark: 1,
	}})
	if got := root.tbl.tbl.Rows(); len(got) != 1 || got[0][1] != "promo" {
		t.Fatalf("the shells painted %v, want the promo row", got)
	}
	if got := root.tbl.tbl.Rows()[0][4]; got != "…" {
		t.Errorf("LEADS cell before the counters = %q, want the placeholder", got)
	}

	total := store.CampaignSummary{Campaign: *camp, Stats: store.Stats{Total: 5000, Pending: 10}}
	root.update(m, dataMsg{key: "campaigns-rows", data: []store.CampaignSummary{total}})
	if got := root.tbl.tbl.Rows()[0][4]; got != "5.0k" {
		t.Fatalf("LEADS cell after phase 2 = %q, want the counter", got)
	}

	// A later shell refresh only knows the identity: the counters already read
	// must survive it instead of being replaced by the placeholder.
	root.update(m, dataMsg{key: "campaigns-shells", data: campaignsShells{
		shells:    []store.CampaignShell{{Campaign: *camp}},
		watermark: 2,
	}})
	if got := root.tbl.tbl.Rows()[0][4]; got != "5.0k" {
		t.Errorf("LEADS cell after a shell refresh = %q, want the counter kept", got)
	}
}

// The counters are keyed on the call_logs watermark: once the TTL expired, a
// database where nothing new was logged must not be aggregated again.
func TestCampaignsRootReusesTheCountersWhenTheLogDidNotGrow(t *testing.T) {
	m, st := campaignsModel(t)
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	root := m.top().(*campaignsPanel)
	rows := []store.CampaignSummary{{Campaign: *camp, Stats: store.Stats{Total: 7, Pending: 7}}}
	root.update(m, dataMsg{key: "campaigns-shells", data: campaignsShells{
		shells:    []store.CampaignShell{{Campaign: *camp}},
		watermark: 42,
	}})
	root.update(m, dataMsg{key: "campaigns-rows", data: rows})
	if !root.rowsInit || root.rowsWatermark != 42 {
		t.Fatalf("setup: rowsInit=%v watermark=%d, want true/42", root.rowsInit, root.rowsWatermark)
	}

	// The TTL expired but phase 1 reports the same watermark: the answer is the
	// cached one, so the store is not asked again.
	root.rowsAt = time.Now().UTC().Add(-campaignsCacheTTL - time.Second)
	root.update(m, dataMsg{key: "campaigns-shells", data: campaignsShells{
		shells:    []store.CampaignShell{{Campaign: *camp}},
		watermark: 42,
	}})
	for _, msg := range cmdMessages(t, root.refresh(m)) {
		d, ok := msg.(dataMsg)
		if ok && d.key == "campaigns-rows" {
			// The read was answered from the cache: it returns the same rows.
			got, _ := d.data.([]store.CampaignSummary)
			if len(got) != 1 || got[0].Total != 7 {
				t.Errorf("cached counters = %+v, want the previous rows", got)
			}
		}
		m.Update(msg)
	}

	// A new attempt moves the watermark and forces the aggregate again.
	root.rowsAt = time.Now().UTC().Add(-campaignsCacheTTL - time.Second)
	root.update(m, dataMsg{key: "campaigns-shells", data: campaignsShells{
		shells:    []store.CampaignShell{{Campaign: *camp}},
		watermark: 43,
	}})
	if got := deliverRootRefresh(t, m, root.refresh(m)); !hasKey(got, "campaigns-rows") {
		t.Errorf("a grown call_logs did not trigger the counters read: %v", got)
	}
}
