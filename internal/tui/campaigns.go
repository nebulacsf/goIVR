package tui

import (
	"context"
	"fmt"
	"time"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/table"
	tea "github.com/charmbracelet/bubbletea"

	"goivr/internal/store"
)

// campaignsData is one refresh of the root screen: every campaign with its
// counters plus the fresh run heartbeats, so the table can mark which campaigns
// are dialing right now.
type campaignsData struct {
	rows  []store.CampaignSummary
	runs  map[int64]int // campaign id -> number of fresh heartbeats
	taken time.Time
}

// campaignsShells is the cheap half of a refresh: the identity of every campaign
// and the highest call_logs id, with no aggregate over `leads`, `call_logs` or
// `webhook_queue`. It is what paints the table immediately, and the watermark is
// the freshness token the counters cache is keyed on.
type campaignsShells struct {
	shells    []store.CampaignShell
	watermark int64
}

// campaignsPanel is the entry screen: every campaign with the counters
// `goivr campaigns` prints and a live-run badge.
type campaignsPanel struct {
	tbl  tableView
	cols []table.Column
	data campaignsData

	// shells is the last identity read. It is what the table is drawn from
	// until the counters of the same refresh arrive, so the operator sees the
	// campaigns in milliseconds even when the aggregate takes seconds.
	shells          []store.CampaignShell
	shellsInFlight  bool
	shellsAt        time.Time
	shellsInit      bool
	watermark       int64 // last call_logs MAX(id) seen, part of the cache key
	rowsWatermark   int64 // watermark the cached counters were read at
	keepPlaceholder bool  // table shows "loading…" instead of the empty message

	// The counters come from ListCampaigns, an aggregate over every lead, call
	// and webhook row of the database, so they are a cached read: asked once
	// every campaignsCacheTTL instead of on every two-second tick. The run
	// heartbeats keep their own, cheap read on each tick, because the live
	// badge is what has to be honest while a campaign dials.
	//
	// rowsInFlight is the single-flight guard and only ever moves on the event
	// loop: refresh marks it when it emits the read and update clears it when
	// the answer arrives, so two aggregate reads can never overlap.
	rowsAt       time.Time
	rowsInit     bool
	rowsInFlight bool
	// rowsWindow is the identity of the window the cached counters were read
	// for: switching the selector has to miss the cache instead of painting the
	// CALLS total of the previous range.
	rowsWindow string
}

func newCampaignsPanel() *campaignsPanel {
	cols := columns(
		"ID", 4,
		"NAME", 20,
		"STATUS", 8,
		"RUN", 6,
		"LEADS", 7,
		"PEND", 7,
		"DIAL", 5,
		"RINGING", 7,
		"INCALL", 6,
		"1", 5,
		"ANSWER", 7,
		"FAIL", 6,
		"CALLS", 7,
		"HOOKS", 6,
		"CONF", 5,
	)
	return &campaignsPanel{
		cols: cols,
		tbl:  newTableView(cols, "no campaigns yet: press i to import the first lead list, or : to run any command"),
	}
}

func (p *campaignsPanel) title(*Model) string { return "campaigns" }

func (p *campaignsPanel) init(m *Model) tea.Cmd { return p.refresh(m) }

// refresh splits the root read in two, because the two halves have very
// different costs and very different freshness needs. The heartbeats are one
// row per `run` process and stay on every tick: they are what makes the live
// badge honest. The counters are a whole-database aggregate, so they are only
// asked when the cache expires, nobody else is reading them, or the operator
// forced a refresh.
func (p *campaignsPanel) refresh(m *Model) tea.Cmd {
	return p.refreshForce(m, false)
}

// refreshForce is refresh with the counters cache bypassed: the manual `r` key
// and the invalidation after a bridged command use it, so import/setup/delete
// show up immediately instead of after campaignsCacheTTL.
//
// The read is emitted in two phases with very different costs. Phase 1 is the
// shells plus the heartbeats plus the call_logs watermark: one row per campaign
// and one MAX(id), so the table is drawn in milliseconds even when the
// aggregate of phase 2 takes seconds. Phase 2 is the counters, and it is only
// asked when the cache expired, the window changed, nobody else is reading them
// or the operator forced it.
func (p *campaignsPanel) refreshForce(m *Model, force bool) tea.Cmd {
	cmds := []tea.Cmd{
		fetch("campaigns-runs", func(ctx context.Context) (map[int64]int, error) {
			runs, err := m.deps.Store.ListRunStates(ctx, 0)
			if err != nil {
				return nil, err
			}
			now := time.Now().UTC()
			live := map[int64]int{}
			for _, r := range runs {
				if now.Sub(r.HeartbeatAt) <= m.deps.HeartbeatTTL {
					live[r.CampaignID]++
				}
			}
			return live, nil
		}),
	}
	if !p.shellsInFlight {
		p.shellsInFlight = true
		cmds = append(cmds, fetch("campaigns-shells", func(ctx context.Context) (campaignsShells, error) {
			shells, err := m.deps.Store.CampaignShells(ctx)
			if err != nil {
				return campaignsShells{}, err
			}
			wm, err := m.deps.Store.CallLogWatermark(ctx)
			if err != nil {
				return campaignsShells{}, err
			}
			return campaignsShells{shells: shells, watermark: wm}, nil
		}))
	}
	win := m.window.resolve(time.Now())
	winKey := win.SinceStamp() + "|" + win.UntilStamp()
	due := force || !p.rowsInit || p.rowsWindow != winKey || time.Since(p.rowsAt) >= campaignsCacheTTL
	if due && !p.rowsInFlight {
		p.rowsInFlight = true
		// While nothing has been painted yet the table shows "loading…": the
		// alternative is the empty-state message, which would tell the operator
		// there are no campaigns on a database that simply has not answered.
		p.tbl.setLoading(p.shellsAt.IsZero())
		// If the TTL expired but no call was logged since the cached read
		// (watermark unchanged), the aggregate would return exactly the same
		// numbers, so the read is answered from the cache. The decision is
		// taken here, on the event loop, because it reads panel state.
		cached := p.rowsInit && !force && p.rowsWindow == winKey && p.watermark == p.rowsWatermark
		cachedRows := p.data.rows
		cmds = append(cmds, fetch("campaigns-rows", func(ctx context.Context) ([]store.CampaignSummary, error) {
			if cached && len(cachedRows) > 0 {
				return cachedRows, nil
			}
			actx, cancel := aggregateContext(ctx)
			defer cancel()
			return m.deps.Store.ListCampaignsWindow(actx, win)
		}))
	}
	return tea.Batch(cmds...)
}

// reading reports whether a read of this screen is in flight, which the status
// bar shows as "reading…": the entry screen is the first thing the operator
// sees, and a slow database there must read as slowness and not as a freeze.
func (p *campaignsPanel) reading() bool { return p.rowsInFlight || p.shellsInFlight }

// ownsDataKey claims the three reads of the root screen. It is what lets the
// counters of this screen land here after the operator has opened a campaign on
// top of it: a dropped answer would leave rowsInFlight armed for good.
func (p *campaignsPanel) ownsDataKey(key string) bool {
	switch key {
	case "campaigns-runs", "campaigns-shells", "campaigns-rows":
		return true
	}
	return false
}

// resetFlight drops the in-flight guards of this screen, so a hard refresh can
// ask again even if an answer was lost somewhere. Safe to force: the reads are
// pure, so a duplicated one costs a query and nothing else.
func (p *campaignsPanel) resetFlight() {
	p.rowsInFlight = false
	p.shellsInFlight = false
}

// invalidateRows drops the counters cache, so the next refresh reads them again.
func (p *campaignsPanel) invalidateRows() {
	p.rowsInit = false
	p.rowsAt = time.Time{}
	p.rowsWindow = ""
}

func (p *campaignsPanel) help(*Model) screenKeys {
	b := newBindings()
	return hints(
		group(b.Enter, b.Create, b.Delete, b.Import, b.Setup, b.Export, b.Run, b.Stop),
		group(b.Activate, key.NewBinding(key.WithKeys("N"), key.WithHelp("N", "rename selected")),
			key.NewBinding(key.WithKeys("C"), key.WithHelp("C", "clone selected")),
			b.Webhooks, b.Runs, b.Maint, b.Window),
		group(b.Up, b.Down, b.Refresh, b.HardRefresh, b.Palette, b.Help, b.Quit),
	)
}

func (p *campaignsPanel) applyData(d campaignsData) {
	p.data = d
	if len(p.shells) > 0 {
		p.paint(p.shells, d)
		return
	}
	rows := make([]table.Row, 0, len(d.rows))
	ids := make([]string, 0, len(d.rows))
	for _, c := range d.rows {
		rows = append(rows, p.summaryRow(c, d.runs))
		ids = append(ids, c.Name)
	}
	p.tbl.setRows(rows, ids)
}

// paint draws the table from the campaign shells, which is the cheap identity
// read of phase 1. The counters of every row come from the summaries of the last
// aggregate when there is one and are shown as "…" when there is not: what the
// operator already read is never replaced by a zero.
func (p *campaignsPanel) paint(shells []store.CampaignShell, d campaignsData) {
	known := make(map[int64]store.CampaignSummary, len(d.rows))
	for _, c := range d.rows {
		known[c.ID] = c
	}
	rows := make([]table.Row, 0, len(shells))
	ids := make([]string, 0, len(shells))
	for _, sh := range shells {
		if c, ok := known[sh.ID]; ok {
			rows = append(rows, p.summaryRow(c, d.runs))
		} else {
			rows = append(rows, row(p.cols,
				itoa64(sh.ID), sh.Name, string(sh.Status), runBadgeOf(d.runs[sh.ID]), "…", "…",
				"…", "…", "…", "…", "…", "…", "…", "…", configuredText(sh.Configured)))
		}
		ids = append(ids, sh.Name)
	}
	p.tbl.setRows(rows, ids)
}

// summaryRow renders one campaign with its counters.
func (p *campaignsPanel) summaryRow(c store.CampaignSummary, runs map[int64]int) table.Row {
	return row(p.cols,
		itoa64(c.ID), c.Name, string(c.Status), runBadgeOf(runs[c.ID]), humanInt(c.Total), humanInt(c.Pending),
		humanInt(c.Dialing), humanInt(c.Ringing), humanInt(c.InCall),
		humanInt(c.Window.Pressed1), humanInt(c.Window.AnsweredNoDtm), humanInt(c.Window.Failed),
		humanInt(c.Calls), humanInt(c.HooksPending+c.HooksDead), configuredText(c.Configured))
}

// runBadgeOf names the live-run badge of one campaign: "-" when nothing is
// dialing it, "live" for one process and "dup xN" when several are.
func runBadgeOf(n int) string {
	switch n {
	case 0:
		return "-"
	case 1:
		return "live"
	default:
		return "dup x" + itoa(n)
	}
}

func configuredText(ok bool) string {
	if ok {
		return "yes"
	}
	return "no"
}

func (p *campaignsPanel) update(m *Model, msg tea.Msg) tea.Cmd {
	switch d := msg.(type) {
	case dataMsg:
		switch d.key {
		case "campaigns-runs":
			live, _ := d.data.(map[int64]int)
			// A failed heartbeat read is not worth a banner: the counters the
			// operator is reading are still valid and the next tick retries.
			if d.err == nil {
				p.data.runs = live
			}
			// The badge is the only thing this read changes, so the table is
			// rebuilt in place instead of waiting for the counters.
			p.applyData(campaignsData{rows: p.data.rows, runs: p.data.runs, taken: p.data.taken})
			return nil
		case "campaigns-shells":
			p.shellsInFlight = false
			if d.err != nil {
				return nil
			}
			res, _ := d.data.(campaignsShells)
			p.shells, p.watermark = res.shells, res.watermark
			p.shellsAt, p.shellsInit = time.Now().UTC(), true
			p.paint(p.shells, p.data)
			return nil
		case "campaigns-rows":
			p.rowsInFlight = false
			if d.err != nil {
				// Best-effort: the table keeps the counters it already shows.
				// rowsAt stays untouched, so the next tick retries instead of
				// serving a stale read as if it were fresh.
				return nil
			}
			rows, _ := d.data.([]store.CampaignSummary)
			now := time.Now().UTC()
			p.rowsInit, p.rowsAt = true, now
			win := m.window.resolve(now)
			p.rowsWindow = win.SinceStamp() + "|" + win.UntilStamp()
			p.rowsWatermark = p.watermark
			p.applyData(campaignsData{rows: rows, runs: p.data.runs, taken: now})
			return nil
		}
	}

	k, ok := msg.(tea.KeyMsg)
	if !ok {
		return p.tbl.update(msg)
	}
	b := newBindings()
	name := p.tbl.selectedID()
	switch {
	case key.Matches(k, b.Enter):
		if name == "" {
			return nil
		}
		return m.push(newCampaignPanel(name))
	case key.Matches(k, b.Import), key.Matches(k, b.NewItem):
		// i is the key the footer advertises; n stays bound as an alias so the
		// habit of pressing it here does not break, but it is not announced.
		return m.push(newFormPanel(m, []string{"import"}, "import leads", nil))
	case key.Matches(k, b.Create):
		return m.push(newFormPanel(m, []string{"campaigns", "create"}, "create campaign", nil))
	case key.Matches(k, b.Delete):
		if name == "" {
			return nil
		}
		return p.deleteCampaign(m, name)
	case key.Matches(k, b.Setup):
		preset := map[string]string{}
		if name != "" {
			preset["campaign"] = name
		}
		return m.push(newFormPanel(m, []string{"setup"}, "setup campaign", preset))
	case key.Matches(k, b.Export):
		preset := map[string]string{}
		if name != "" {
			preset["campaign"] = name
		}
		return m.push(newFormPanel(m, []string{"export"}, "export", preset))
	case key.Matches(k, b.Run):
		if name == "" {
			return nil
		}
		return m.openRun(name)
	case key.Matches(k, b.Stop):
		if name == "" {
			return nil
		}
		return m.bridge("stop "+name, []string{"stop", "--campaign", name})
	case key.Matches(k, key.NewBinding(key.WithKeys("N"))):
		if name == "" {
			return nil
		}
		return m.push(newFormPanel(m, []string{"campaigns", "rename"}, "rename campaign",
			map[string]string{"campaign": name}))
	case key.Matches(k, key.NewBinding(key.WithKeys("C"))):
		if name == "" {
			return nil
		}
		return m.push(newFormPanel(m, []string{"campaigns", "clone"}, "clone campaign",
			map[string]string{"campaign": name}))
	case key.Matches(k, key.NewBinding(key.WithKeys("A"))):
		if name == "" {
			return nil
		}
		return m.bridge("campaigns archive "+name,
			[]string{"campaigns", "archive", "--campaign", name})
	case key.Matches(k, key.NewBinding(key.WithKeys("a"))):
		if name == "" {
			return nil
		}
		return m.bridge("campaigns activate "+name,
			[]string{"campaigns", "activate", "--campaign", name})
	case key.Matches(k, b.Webhooks):
		return m.push(newWebhooksPanel(name))
	case key.Matches(k, b.Runs):
		return m.push(newRunsPanel(name))
	case key.Matches(k, b.Maint):
		return m.push(newMaintenancePanel())
	}
	return p.tbl.update(msg)
}

// deleteCampaign asks the store for the impact first and shows it in a confirm
// modal; the modal's confirm callbacks run the real `campaigns delete`, so the
// command's own guards (a live run, INTERESTED_1 leads needing --force) are what
// decide the second step. A fresh heartbeat is turned down here, before the
// modal, so the operator never sees a choice that cannot work.
func (p *campaignsPanel) deleteCampaign(m *Model, name string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := m.deps.queryContext()
		defer cancel()
		c, err := m.deps.Store.CampaignByName(ctx, name)
		if err != nil {
			return cmdDoneMsg{label: "campaigns delete", res: Result{Err: err}}
		}
		runs, err := m.deps.Store.ListRunStates(ctx, c.ID)
		if err != nil {
			return cmdDoneMsg{label: "campaigns delete", res: Result{Err: err}}
		}
		now := time.Now().UTC()
		for _, r := range runs {
			if now.Sub(r.HeartbeatAt) <= m.deps.HeartbeatTTL {
				return cmdDoneMsg{label: "campaigns delete", res: Result{Err: fmt.Errorf(
					"campaign %q has a live `goivr run`: stop it first with `goivr stop --campaign %s`",
					c.Name, c.Name)}}
			}
		}
		imp, err := m.deps.Store.CampaignDeleteImpact(ctx, c.ID)
		if err != nil {
			return cmdDoneMsg{label: "campaigns delete", res: Result{Err: err}}
		}
		return campaignImpactMsg{imp: imp}
	}
}

// campaignImpactMsg carries the impact of deleting a campaign to the confirm
// modal, the same way listImpactMsg does for a list.
type campaignImpactMsg struct {
	imp store.CampaignDeleteImpact
}

func (p *campaignsPanel) view(m *Model) string {
	// The hint line below the table is part of the fixed layout, so the table
	// itself gives up a row for it.
	p.tbl.resize(m.bodyWidth(), m.bodyHeight()-1)
	out := p.tbl.view(m)
	if p.tbl.rowCount() == 0 {
		return out
	}
	live := 0
	for _, n := range p.data.runs {
		live += n
	}
	summary := "no run is dialing right now"
	if live > 0 {
		summary = itoa(live) + " live run(s) dialing"
	}
	if m.activeCampaign == "" {
		m.activeCampaign = "-"
	}
	// The rename/clone/archive/delete keys only exist once a campaign is
	// selected, so they are announced here instead of in the one-line footer,
	// which would wrap on an 80-column terminal.
	hint := summary + ", as of " + formatClock(p.data.taken) + ", window " + m.window.label(time.Now())
	if name := p.tbl.selectedID(); name != "" {
		hint += "   (N) rename  (C) clone  (a/A) activate/archive  (d) delete  (enter) open " + name
	}
	return out + "\n" + m.th.dim.Render(hint)
}
