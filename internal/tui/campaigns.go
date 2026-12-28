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

// campaignsPanel is the entry screen: every campaign with the counters
// `goivr campaigns` prints and a live-run badge.
type campaignsPanel struct {
	tbl  tableView
	cols []table.Column
	data campaignsData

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
	win := m.window.resolve(time.Now())
	winKey := win.SinceStamp() + "|" + win.UntilStamp()
	due := force || !p.rowsInit || p.rowsWindow != winKey || time.Since(p.rowsAt) >= campaignsCacheTTL
	if due && !p.rowsInFlight {
		p.rowsInFlight = true
		cmds = append(cmds, fetch("campaigns-rows", func(ctx context.Context) ([]store.CampaignSummary, error) {
			actx, cancel := aggregateContext(ctx)
			defer cancel()
			return m.deps.Store.ListCampaignsWindow(actx, win)
		}))
	}
	return tea.Batch(cmds...)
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
		group(b.Up, b.Down, b.Refresh, b.Palette, b.Help, b.Quit),
	)
}

func (p *campaignsPanel) applyData(d campaignsData) {
	p.data = d
	rows := make([]table.Row, 0, len(d.rows))
	ids := make([]string, 0, len(d.rows))
	for _, c := range d.rows {
		runBadge := "-"
		switch n := d.runs[c.ID]; n {
		case 0:
		case 1:
			runBadge = "live"
		default:
			runBadge = "dup x" + itoa(n)
		}
		configured := "no"
		if c.Configured {
			configured = "yes"
		}
		rows = append(rows, row(p.cols,
			itoa64(c.ID), c.Name, string(c.Status), runBadge, humanInt(c.Total), humanInt(c.Pending),
			humanInt(c.Dialing), humanInt(c.Ringing), humanInt(c.InCall),
			humanInt(c.Window.Pressed1), humanInt(c.Window.AnsweredNoDtm), humanInt(c.Window.Failed),
			humanInt(c.Calls), humanInt(c.HooksPending+c.HooksDead), configured))
		ids = append(ids, c.Name)
	}
	p.tbl.setRows(rows, ids)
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
		return bridgeCmd(m.deps.Bridge, "stop "+name, []string{"stop", "--campaign", name})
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
		return bridgeCmd(m.deps.Bridge, "campaigns archive "+name,
			[]string{"campaigns", "archive", "--campaign", name})
	case key.Matches(k, key.NewBinding(key.WithKeys("a"))):
		if name == "" {
			return nil
		}
		return bridgeCmd(m.deps.Bridge, "campaigns activate "+name,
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
	if len(p.data.rows) == 0 {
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
