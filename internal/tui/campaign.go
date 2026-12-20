package tui

import (
	"context"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/table"
	tea "github.com/charmbracelet/bubbletea"

	"goivr/internal/store"
)

// overviewData is one refresh of the Overview tab: everything `goivr status
// --watch` shows, read with the same store calls that command uses.
type overviewData struct {
	campaign *store.Campaign
	stats    store.Stats
	runs     []store.RunState
	fresh    int
	rate     store.CallRate
	causes   []store.HangupCauseStat
	hooksP   int
	hooksD   int
	lists    []store.ListSummary
	taken    time.Time
}

// leadsData is one refresh of the Leads tab.
type leadsData struct {
	rows []store.LeadRow
}

// callsData is one refresh of the Calls tab.
type callsData struct {
	rows []store.CallLogRow
}

// campaignData is the Config tab's read: the stored campaign row plus its
// active list count, which is the one thing that decides whether `run` can
// start at all.
type campaignData struct {
	campaign *store.Campaign
	active   []store.List
}

// tabs of the campaign screen. The order is the order of the strip and the
// index used everywhere.
const (
	tabOverview = iota
	tabLists
	tabLeads
	tabCalls
	tabConfig
)

var campaignTabNames = []string{"Overview", "Lists", "Leads", "Calls", "Config"}

// campaignPanel is everything about one campaign: its live counters, its
// lists, its leads, its call log and its stored configuration. It is where the
// daily work happens (import a list, retire the old ones, watch the run).
type campaignPanel struct {
	name string

	tab int

	overview overviewData

	lists    tableView
	listCols []table.Column

	leads     tableView
	leadCols  []table.Column
	leadState string
	leadPhone string
	leadList  string
	leadLimit int

	calls       tableView
	callCols    []table.Column
	callOutcome string
	callPhone   string
	callSince   string
	callLimit   int

	config campaignData
}

func newCampaignPanel(name string) *campaignPanel {
	listCols := columns(
		"ID", 5,
		"LIST", 20,
		"STATUS", 9,
		"LEADS", 7,
		"PEND", 7,
		"LIVE", 6,
		"1", 5,
		"ANSWER", 7,
		"NA", 6,
		"BUSY", 6,
		"FAIL", 6,
		"CALLS", 7,
		"CREATED", 19,
		"SOURCE", 16,
	)
	leadCols := columns(
		"ID", 7,
		"PHONE", 16,
		"NAME", 20,
		"STATE", 16,
		"TRY", 4,
		"LIST", 18,
		"UPDATED", 19,
	)
	callCols := columns(
		"ID", 7,
		"STARTED", 19,
		"DUR", 6,
		"OUTCOME", 20,
		"CAUSE", 8,
		"PHONE", 16,
		"NAME", 18,
		"LIST", 16,
	)
	p := &campaignPanel{
		name:      name,
		listCols:  listCols,
		leadCols:  leadCols,
		callCols:  callCols,
		leadLimit: 50,
		callLimit: 100,
	}
	p.lists = newTableView(listCols, "this campaign has no lists yet: press n to import a CSV into one")
	p.leads = newTableView(leadCols, "no leads match the current filters: press f to clear them")
	p.calls = newTableView(callCols, "no calls logged for the current filters")
	return p
}

func (p *campaignPanel) title(*Model) string { return "campaign " + p.name }

func (p *campaignPanel) init(m *Model) tea.Cmd {
	m.activeCampaign = p.name
	return p.refresh(m)
}

func (p *campaignPanel) help(*Model) screenKeys { return p.helpForTab() }

// helpForTab builds the help of the tab that is on screen: each tab honours a
// different subset of the keymap, and the footer must not promise a key that
// would do nothing here.
func (p *campaignPanel) helpForTab() screenKeys {
	b := newBindings()
	switch p.tab {
	case tabLists:
		return hints(
			group(b.Pause, b.Activate, b.Archive, b.Delete, b.AllBut, b.NewItem, b.Import),
			group(b.Tab, b.Up, b.Down, b.Refresh, b.Back, b.Help, b.Quit),
		)
	case tabLeads:
		return hints(
			group(b.SetState, b.Reset, b.Enter, b.Filter),
			group(b.Tab, b.Up, b.Down, b.Refresh, b.Back, b.Help, b.Quit),
		)
	case tabCalls:
		return hints(
			group(b.Enter),
			group(b.Tab, b.Up, b.Down, b.Refresh, b.Back, b.Help, b.Quit),
		)
	case tabConfig:
		return hints(
			group(b.Setup, b.Enter),
			group(b.Tab, b.Refresh, b.Back, b.Help, b.Quit),
		)
	default:
		return hints(
			group(b.Run, b.Stop, b.Import),
			group(b.Tab, b.Refresh, b.Back, b.Help, b.Quit),
		)
	}
}

// refresh loads only the active tab: the leads and calls queries are the
// expensive ones and there is no point running them while the operator is
// looking at the counters.
func (p *campaignPanel) refresh(m *Model) tea.Cmd {
	switch p.tab {
	case tabOverview:
		return fetch("campaign-overview", func(ctx context.Context) (overviewData, error) {
			return p.loadOverview(ctx, m)
		})
	case tabLists:
		return fetch("campaign-lists", func(ctx context.Context) ([]store.ListSummary, error) {
			c, err := m.deps.Store.CampaignByName(ctx, p.name)
			if err != nil {
				return nil, err
			}
			return m.deps.Store.ListRows(ctx, c.ID)
		})
	case tabLeads:
		return fetch("campaign-leads", func(ctx context.Context) (leadsData, error) {
			c, err := m.deps.Store.CampaignByName(ctx, p.name)
			if err != nil {
				return leadsData{}, err
			}
			f := store.LeadFilter{CampaignID: c.ID, Phone: p.leadPhone, Limit: p.leadLimit}
			if p.leadState != "" {
				for _, part := range splitList(p.leadState) {
					st := store.LeadState(strings.ToUpper(part))
					if st.Valid() {
						f.States = append(f.States, st)
					}
				}
			}
			if p.leadList != "" {
				l, err := m.deps.Store.ResolveList(ctx, c.ID, p.leadList)
				if err != nil {
					return leadsData{}, err
				}
				f.ListID = l.ID
			}
			rows, err := m.deps.Store.ListLeads(ctx, f)
			return leadsData{rows: rows}, err
		})
	case tabCalls:
		return fetch("campaign-calls", func(ctx context.Context) (callsData, error) {
			c, err := m.deps.Store.CampaignByName(ctx, p.name)
			if err != nil {
				return callsData{}, err
			}
			rows, err := m.deps.Store.ListCallLogs(ctx, store.CallLogFilter{
				CampaignID: c.ID,
				Phone:      p.callPhone,
				Outcome:    p.callOutcome,
				Since:      p.callSince,
				Limit:      p.callLimit,
			})
			return callsData{rows: rows}, err
		})
	default:
		return fetch("campaign-config", func(ctx context.Context) (campaignData, error) {
			c, err := m.deps.Store.CampaignByName(ctx, p.name)
			if err != nil {
				return campaignData{}, err
			}
			active, err := m.deps.Store.ActiveLists(ctx, c.ID)
			return campaignData{campaign: c, active: active}, err
		})
	}
}

// loadOverview reads every counter the Overview tab prints. It mirrors the
// collect closure of `status`: same store calls, same window, so the TUI and
// the CLI cannot show different numbers for the same moment.
func (p *campaignPanel) loadOverview(ctx context.Context, m *Model) (overviewData, error) {
	c, err := m.deps.Store.CampaignByName(ctx, p.name)
	if err != nil {
		return overviewData{}, err
	}
	now := time.Now().UTC()
	stats, err := m.deps.Store.CampaignStats(ctx, c.ID)
	if err != nil {
		return overviewData{}, err
	}
	runs, err := m.deps.Store.ListRunStates(ctx, c.ID)
	if err != nil {
		return overviewData{}, err
	}
	fresh := 0
	for _, r := range runs {
		if now.Sub(r.HeartbeatAt) <= m.deps.HeartbeatTTL {
			fresh++
		}
	}
	rate, err := m.deps.Store.CallRateSince(ctx, c.ID, now.Add(-5*time.Minute))
	if err != nil {
		return overviewData{}, err
	}
	causes, err := m.deps.Store.TopHangupCauses(ctx, c.ID, 3)
	if err != nil {
		return overviewData{}, err
	}
	hooksP, hooksD, err := m.deps.Store.WebhookQueueDepth(ctx)
	if err != nil {
		return overviewData{}, err
	}
	lists, err := m.deps.Store.ListRows(ctx, c.ID)
	if err != nil {
		return overviewData{}, err
	}
	return overviewData{
		campaign: c, stats: stats, runs: runs, fresh: fresh, rate: rate,
		causes: causes, hooksP: hooksP, hooksD: hooksD, lists: lists, taken: now,
	}, nil
}

func (p *campaignPanel) update(m *Model, msg tea.Msg) tea.Cmd {
	switch d := msg.(type) {
	case dataMsg:
		return p.handleData(m, d)
	case tea.KeyMsg:
		return p.handleKey(m, d)
	}
	return p.activeTable().update(msg)
}

func (p *campaignPanel) handleData(m *Model, d dataMsg) tea.Cmd {
	if d.err != nil {
		m.setBanner(bannerErr, d.err.Error())
		return nil
	}
	switch d.key {
	case "campaign-overview":
		p.overview, _ = d.data.(overviewData)
	case "campaign-lists":
		rows, _ := d.data.([]store.ListSummary)
		p.applyLists(rows)
	case "campaign-leads":
		rows, _ := d.data.(leadsData)
		p.applyLeads(rows.rows)
	case "campaign-calls":
		rows, _ := d.data.(callsData)
		p.applyCalls(rows.rows)
	case "campaign-config":
		p.config, _ = d.data.(campaignData)
	}
	return nil
}

func (p *campaignPanel) applyLists(rows []store.ListSummary) {
	out := make([]table.Row, 0, len(rows))
	ids := make([]string, 0, len(rows))
	for _, l := range rows {
		out = append(out, row(p.listCols,
			itoa64(l.ID), l.Name, string(l.Status), humanInt(l.Total), humanInt(l.Pending),
			humanInt(l.InProgress), humanInt(l.Interested), humanInt(l.AnsweredNoDtm),
			humanInt(l.NoAnswer), humanInt(l.Busy), humanInt(l.Failed), humanInt(l.Calls),
			formatTS(l.CreatedAt), l.Source))
		ids = append(ids, l.Name)
	}
	p.lists.setRows(out, ids)
}

func (p *campaignPanel) applyLeads(rows []store.LeadRow) {
	out := make([]table.Row, 0, len(rows))
	ids := make([]string, 0, len(rows))
	for _, l := range rows {
		out = append(out, row(p.leadCols,
			itoa64(l.ID), l.Phone, l.Name, string(l.State), itoa(l.Attempts),
			l.ListName, formatTS(l.UpdatedAt)))
		ids = append(ids, itoa64(l.ID))
	}
	p.leads.setRows(out, ids)
}

func (p *campaignPanel) applyCalls(rows []store.CallLogRow) {
	out := make([]table.Row, 0, len(rows))
	ids := make([]string, 0, len(rows))
	for _, c := range rows {
		out = append(out, row(p.callCols,
			itoa64(c.ID), formatTS(c.StartedAt), formatDuration(c.FinishedAt.Sub(c.StartedAt)),
			c.Outcome, c.HangupCause, c.Phone, c.LeadName, c.ListName))
		ids = append(ids, c.Phone)
	}
	p.calls.setRows(out, ids)
}

// activeTable is the table the current tab scrolls.
func (p *campaignPanel) activeTable() *tableView {
	switch p.tab {
	case tabLists:
		return &p.lists
	case tabLeads:
		return &p.leads
	case tabCalls:
		return &p.calls
	}
	return nil
}

func (p *campaignPanel) handleKey(m *Model, k tea.KeyMsg) tea.Cmd {
	b := newBindings()
	if key.Matches(k, b.Tab) {
		p.tab = (p.tab + 1) % len(campaignTabNames)
		return p.refresh(m)
	}
	if key.Matches(k, key.NewBinding(key.WithKeys("shift+tab"))) {
		p.tab = (p.tab - 1 + len(campaignTabNames)) % len(campaignTabNames)
		return p.refresh(m)
	}
	// Tab-specific actions come before the table so a scroll key that no action
	// claims still reaches the table below.
	if cmd, handled := p.tabAction(m, k); handled {
		return cmd
	}
	if t := p.activeTable(); t != nil {
		return t.update(k)
	}
	return nil
}

func (p *campaignPanel) tabAction(m *Model, k tea.KeyMsg) (tea.Cmd, bool) {
	b := newBindings()
	switch p.tab {
	case tabOverview:
		return p.overviewAction(m, k, b)
	case tabLists:
		return p.listsAction(m, k, b)
	case tabLeads:
		return p.leadsAction(m, k, b)
	case tabCalls:
		return p.callsAction(m, k, b)
	case tabConfig:
		return p.configAction(m, k, b)
	}
	return nil, false
}

func (p *campaignPanel) overviewAction(m *Model, k tea.KeyMsg, b bindings) (tea.Cmd, bool) {
	switch {
	case key.Matches(k, b.Run):
		return m.openRun(p.name), true
	case key.Matches(k, b.Stop):
		return bridgeCmd(m.deps.Bridge, "stop "+p.name, []string{"stop", "--campaign", p.name}), true
	case key.Matches(k, key.NewBinding(key.WithKeys("i"))):
		return m.push(newFormPanel(m, []string{"import"}, "import leads", map[string]string{"campaign": p.name})), true
	}
	return nil, false
}

func (p *campaignPanel) listsAction(m *Model, k tea.KeyMsg, b bindings) (tea.Cmd, bool) {
	name := p.lists.selectedID()
	switch {
	case key.Matches(k, b.Pause):
		if name == "" {
			return nil, true
		}
		return bridgeCmd(m.deps.Bridge, "lists pause "+name,
			[]string{"lists", "pause", "--campaign", p.name, "--list", name}), true
	case key.Matches(k, b.Activate):
		if name == "" {
			return nil, true
		}
		return bridgeCmd(m.deps.Bridge, "lists activate "+name,
			[]string{"lists", "activate", "--campaign", p.name, "--list", name}), true
	case key.Matches(k, b.Archive):
		if name == "" {
			return nil, true
		}
		return bridgeCmd(m.deps.Bridge, "lists archive "+name,
			[]string{"lists", "archive", "--campaign", p.name, "--list", name}), true
	case key.Matches(k, b.AllBut):
		return bridgeCmd(m.deps.Bridge, "lists pause --all-but-last",
			[]string{"lists", "pause", "--campaign", p.name, "--all-but-last"}), true
	case key.Matches(k, b.NewItem):
		preset := map[string]string{"campaign": p.name}
		return m.push(newFormPanel(m, []string{"lists", "create"}, "create list", preset)), true
	case key.Matches(k, key.NewBinding(key.WithKeys("i"))):
		return m.push(newFormPanel(m, []string{"import"}, "import leads", map[string]string{"campaign": p.name})), true
	case key.Matches(k, b.Delete):
		if name == "" {
			return nil, true
		}
		return p.deleteList(m, name), true
	}
	return nil, false
}

// deleteList asks the store for the impact first and shows it in a confirm
// modal; the modal's confirm callback runs the real `lists delete`, so the
// command's own refusal (a list with INTERESTED_1 leads needs --force) is what
// decides the second step.
func (p *campaignPanel) deleteList(m *Model, name string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := m.deps.queryContext()
		defer cancel()
		c, err := m.deps.Store.CampaignByName(ctx, p.name)
		if err != nil {
			return cmdDoneMsg{label: "lists delete", res: Result{Err: err}}
		}
		l, err := m.deps.Store.ResolveList(ctx, c.ID, name)
		if err != nil {
			return cmdDoneMsg{label: "lists delete", res: Result{Err: err}}
		}
		imp, err := m.deps.Store.ListDeleteImpact(ctx, l.ID)
		if err != nil {
			return cmdDoneMsg{label: "lists delete", res: Result{Err: err}}
		}
		return listImpactMsg{campaign: p.name, imp: imp}
	}
}

// listImpactMsg carries the impact of deleting a list to the confirm modal.
type listImpactMsg struct {
	campaign string
	imp      store.ListDeleteImpact
}

func (p *campaignPanel) leadsAction(m *Model, k tea.KeyMsg, b bindings) (tea.Cmd, bool) {
	id := p.leads.selectedID()
	switch {
	case key.Matches(k, key.NewBinding(key.WithKeys("f"))):
		return m.push(newPromptPanel("filter leads by state (comma separated, empty clears)", "PENDING,FAILED", p.leadState,
			func(mm *Model, v string) tea.Cmd {
				p.leadState = v
				return p.refresh(mm)
			})), true
	case key.Matches(k, key.NewBinding(key.WithKeys("F"))):
		return m.push(newPromptPanel("filter leads by phone (partial, empty clears)", "600111", p.leadPhone,
			func(mm *Model, v string) tea.Cmd {
				p.leadPhone = v
				return p.refresh(mm)
			})), true
	case key.Matches(k, key.NewBinding(key.WithKeys("L"))):
		return m.push(newPromptPanel("filter leads by list (name or id, empty clears)", "2026-06-01", p.leadList,
			func(mm *Model, v string) tea.Cmd {
				p.leadList = v
				return p.refresh(mm)
			})), true
	case key.Matches(k, b.SetState):
		preset := map[string]string{"campaign": p.name}
		if id != "" {
			preset["lead-id"] = id
		}
		return m.push(newFormPanel(m, []string{"set-state"}, "set-state", preset)), true
	case key.Matches(k, b.Reset):
		return m.push(newFormPanel(m, []string{"reset"}, "reset leads", map[string]string{"campaign": p.name})), true
	case key.Matches(k, b.Enter):
		phone := p.leads.cell(1)
		if phone == "" {
			return nil, true
		}
		return m.push(newFormPanel(m, []string{"lookup"}, "lookup "+phone,
			map[string]string{"campaign": p.name, "phone": phone})), true
	}
	return nil, false
}

func (p *campaignPanel) callsAction(m *Model, k tea.KeyMsg, b bindings) (tea.Cmd, bool) {
	switch {
	case key.Matches(k, key.NewBinding(key.WithKeys("o"))):
		return m.push(newPromptPanel("filter calls by outcome (empty clears)", "BUSY", p.callOutcome,
			func(mm *Model, v string) tea.Cmd {
				p.callOutcome = v
				return p.refresh(mm)
			})), true
	case key.Matches(k, key.NewBinding(key.WithKeys("F"))):
		return m.push(newPromptPanel("filter calls by phone (partial, empty clears)", "600111", p.callPhone,
			func(mm *Model, v string) tea.Cmd {
				p.callPhone = v
				return p.refresh(mm)
			})), true
	case key.Matches(k, key.NewBinding(key.WithKeys("s"))):
		return m.push(newPromptPanel("only calls started on or after (YYYY-MM-DD, empty clears)", "2026-06-01", p.callSince,
			func(mm *Model, v string) tea.Cmd {
				p.callSince = v
				return p.refresh(mm)
			})), true
	case key.Matches(k, b.Enter):
		phone := p.calls.cell(5)
		if phone == "" {
			return nil, true
		}
		return m.push(newFormPanel(m, []string{"lookup"}, "lookup "+phone,
			map[string]string{"campaign": p.name, "phone": phone})), true
	}
	return nil, false
}

func (p *campaignPanel) configAction(m *Model, k tea.KeyMsg, b bindings) (tea.Cmd, bool) {
	if key.Matches(k, b.Setup) || key.Matches(k, b.Enter) {
		return m.push(newFormPanel(m, []string{"setup"}, "setup "+p.name, p.configPreset())), true
	}
	return nil, false
}

// configPreset prefills `setup` with everything already stored, so editing one
// field does not mean retyping the whole configuration. Empty values are left
// out: the form placeholder already shows the CLI default for those.
func (p *campaignPanel) configPreset() map[string]string {
	c := p.config.campaign
	if c == nil {
		return map[string]string{"campaign": p.name}
	}
	out := map[string]string{
		"campaign":        p.name,
		"trunk":           c.Trunk,
		"context":         c.Context,
		"exten":           c.Exten,
		"webhook":         c.WebhookURL,
		"number-prefix":   c.NumberPrefix,
		"originator":      c.Originator,
		"cps":             trimFloat(c.CPS),
		"max-channels":    itoa(c.MaxChannels),
		"batch-size":      itoa(c.BatchSize),
		"webhook-workers": itoa(c.HookWorkers),
		"ami-host":        c.AMI.Host,
		"ami-port":        itoa(c.AMI.Port),
		"ami-user":        c.AMI.User,
	}
	if c.DrainTimeout > 0 {
		out["drain-timeout"] = c.DrainTimeout.String()
	}
	if c.CallTimeout > 0 {
		out["call-timeout"] = c.CallTimeout.String()
	}
	return out
}

// view draws the tab strip, the active tab and the filter line that says what
// the visible rows are filtered by.
func (p *campaignPanel) view(m *Model) string {
	strip := tabsView(m.th, campaignTabNames, p.tab)
	body := ""
	switch p.tab {
	case tabOverview:
		body = p.overviewView(m)
	case tabLists:
		p.lists.resize(m.bodyWidth(), m.bodyHeight()-2)
		body = p.lists.view(m)
	case tabLeads:
		p.leads.resize(m.bodyWidth(), m.bodyHeight()-2)
		body = m.th.dim.Render(p.leadFilterLine()) + "\n" + p.leads.view(m)
	case tabCalls:
		p.calls.resize(m.bodyWidth(), m.bodyHeight()-2)
		body = m.th.dim.Render(p.callFilterLine()) + "\n" + p.calls.view(m)
	case tabConfig:
		body = p.configView(m)
	}
	return strip + "\n\n" + body
}

func (p *campaignPanel) leadFilterLine() string {
	state := p.leadState
	if state == "" {
		state = "all"
	}
	phone := p.leadPhone
	if phone == "" {
		phone = "any"
	}
	list := p.leadList
	if list == "" {
		list = "all"
	}
	return "filters: state=" + state + " phone=" + phone + " list=" + list +
		" limit=" + itoa(p.leadLimit) + " rows=" + itoa(p.leads.rowCount()) +
		"   (f) state  (F) phone  (L) list"
}

func (p *campaignPanel) callFilterLine() string {
	outcome := p.callOutcome
	if outcome == "" {
		outcome = "any"
	}
	phone := p.callPhone
	if phone == "" {
		phone = "any"
	}
	since := p.callSince
	if since == "" {
		since = "always"
	}
	return "filters: outcome=" + outcome + " phone=" + phone + " since=" + since +
		" limit=" + itoa(p.callLimit) + " rows=" + itoa(p.calls.rowCount()) +
		"   (o) outcome  (F) phone  (s) since"
}

// overviewView is the live dashboard: the counters broken down the way `status`
// breaks them, the run heartbeats, the observed rate, the ETA and the hangup
// cause ranking that tells a bad list from a saturated trunk.
func (p *campaignPanel) overviewView(m *Model) string {
	o := p.overview
	if o.campaign == nil {
		return m.th.dim.Render("loading…")
	}
	s := o.stats
	finalized := s.Total - s.Pending - s.InProgress
	if finalized < 0 {
		finalized = 0
	}
	lines := []string{
		m.th.title.Render(o.campaign.Name) + m.th.dim.Render("  id "+itoa64(o.campaign.ID)),
		"",
		"leads      " + humanInt(s.Total) + "   pending " + humanInt(s.Pending) +
			"   live " + humanInt(s.InProgress) +
			" (dialing " + itoa(s.Dialing) + ", ringing " + itoa(s.Ringing) + ", in call " + itoa(s.InCall) + ")",
		"outcomes   pressed 1 " + humanInt(s.Interested) +
			"   answered no 1 " + humanInt(s.AnsweredNoDtm) +
			"   no answer " + humanInt(s.NoAnswer) +
			"   busy " + humanInt(s.Busy) +
			"   failed " + humanInt(s.Failed),
		"progress   finalized " + humanInt(finalized) + " of " + humanInt(s.Total) +
			"   webhooks pending " + itoa(o.hooksP) + " dead " + itoa(o.hooksD),
		"",
	}
	// Run heartbeats: this is what `status --watch` adds on top of the counters.
	if o.fresh == 0 {
		lines = append(lines, m.th.dim.Render("no live run: nothing is being dialed for this campaign"))
	} else {
		for _, r := range o.runs {
			if o.taken.Sub(r.HeartbeatAt) > m.deps.HeartbeatTTL {
				continue
			}
			lines = append(lines, m.th.badgeRun.Render("run pid "+itoa(r.PID))+
				"  channels "+itoa(r.SlotsUsed)+"/"+itoa(r.MaxChannels)+
				"  in flight "+itoa(r.InFlight)+
				"  originated "+itoa(r.Originated)+
				"  interested "+itoa(r.Interested)+
				"  heartbeat "+formatAge(o.taken.Sub(r.HeartbeatAt))+" ago")
		}
		lines = append(lines, m.th.dim.Render("(press R to open the run screen, x to stop it)"))
	}
	lines = append(lines, "")
	rate := "call_logs window: " + itoa(o.rate.Total) + " attempts in the last 5m"
	if o.rate.Total > 0 {
		perSec := float64(o.rate.Total) / (5 * 60)
		rate += "  (~" + trimFloat(perSec) + "/s)"
	}
	lines = append(lines, rate)
	if s.Pending > 0 && o.rate.Total > 0 {
		perSec := float64(o.rate.Total) / (5 * 60)
		if perSec > 0 {
			eta := time.Duration(float64(s.Pending)/perSec) * time.Second
			lines = append(lines, "eta at that rate: "+eta.Round(time.Second).String())
		}
	}
	lines = append(lines, "")
	if len(o.causes) == 0 {
		lines = append(lines, m.th.dim.Render("no hangup cause recorded yet"))
	} else {
		parts := make([]string, 0, len(o.causes))
		for _, c := range o.causes {
			value := c.Value
			if value == "" {
				value = "(none)"
			}
			parts = append(parts, value+" ×"+itoa(c.Count))
		}
		lines = append(lines, "top hangup causes: "+strings.Join(parts, "   "))
	}
	lines = append(lines, "")
	active := 0
	for _, l := range o.lists {
		if l.Status == store.ListActive {
			active++
		}
	}
	lines = append(lines, "lists: "+itoa(len(o.lists))+" total, "+itoa(active)+" ACTIVE (only ACTIVE ones are dialed)")
	if active == 0 {
		lines = append(lines, m.th.bannerErr.Render("no ACTIVE list: a run would refuse to start"))
	}
	lines = append(lines, "", m.th.dim.Render("as of "+formatClock(o.taken)+" · (i) import  (R) run  (x) stop"))
	return strings.Join(lines, "\n")
}

func (p *campaignPanel) configView(m *Model) string {
	c := p.config.campaign
	if c == nil {
		return m.th.dim.Render("loading…")
	}
	row := func(label, value string) string {
		if value == "" {
			value = m.th.dim.Render("(empty)")
		}
		return "  " + padRight(label, 18) + value
	}
	secret := "(empty)"
	if c.AMI.Secret != "" {
		secret = "(stored)"
	}
	configured := "(never)"
	if c.ConfiguredAt != nil {
		configured = formatTS(*c.ConfiguredAt)
	}
	lines := []string{
		m.th.title.Render(c.Name) + m.th.dim.Render("  id "+itoa64(c.ID)),
		"",
		row("trunk", c.Trunk),
		row("context", c.Context),
		row("exten", c.Exten),
		row("number-prefix", c.NumberPrefix),
		row("originator", c.Originator),
		row("cps", trimFloat(c.CPS)),
		row("max-channels", itoa(c.MaxChannels)),
		row("batch-size", itoa(c.BatchSize)+" (0 means 2x max-channels)"),
		row("drain-timeout", c.DrainTimeout.String()),
		row("call-timeout", c.CallTimeout.String()),
		row("webhook", c.WebhookURL),
		row("webhook-workers", itoa(c.HookWorkers)),
		row("ami", c.AMI.Host+":"+itoa(c.AMI.Port)+" user "+c.AMI.User+" secret "+secret),
		row("configured at", configured),
		"",
	}
	if c.Trunk == "" {
		lines = append(lines, m.th.bannerErr.Render("no trunk stored yet: a run would refuse to start"))
	}
	if len(p.config.active) == 0 {
		lines = append(lines, m.th.bannerErr.Render("no ACTIVE list: a run would refuse to start"))
	} else {
		names := make([]string, 0, len(p.config.active))
		for _, l := range p.config.active {
			names = append(names, l.Name)
		}
		lines = append(lines, m.th.dim.Render("ACTIVE lists: "+strings.Join(names, ", ")))
	}
	lines = append(lines, "", m.th.dim.Render("(s) edit with setup — the form is prefilled with these values"))
	return strings.Join(lines, "\n")
}
