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

func (p *campaignsPanel) refresh(m *Model) tea.Cmd {
	return fetch("campaigns", func(ctx context.Context) (campaignsData, error) {
		rows, err := m.deps.Store.ListCampaigns(ctx)
		if err != nil {
			return campaignsData{}, err
		}
		runs, err := m.deps.Store.ListRunStates(ctx, 0)
		if err != nil {
			return campaignsData{}, err
		}
		now := time.Now().UTC()
		live := map[int64]int{}
		for _, r := range runs {
			if now.Sub(r.HeartbeatAt) <= m.deps.HeartbeatTTL {
				live[r.CampaignID]++
			}
		}
		return campaignsData{rows: rows, runs: live, taken: now}, nil
	})
}

func (p *campaignsPanel) help(*Model) screenKeys {
	b := newBindings()
	return hints(
		group(b.Enter, b.Create, b.Delete, b.Import, b.Setup, b.Export, b.Run, b.Stop),
		group(b.Activate, key.NewBinding(key.WithKeys("N"), key.WithHelp("N", "rename selected")),
			key.NewBinding(key.WithKeys("C"), key.WithHelp("C", "clone selected")),
			b.Webhooks, b.Runs, b.Maint),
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
			humanInt(c.Interested), humanInt(c.AnsweredNoDtm), humanInt(c.Failed),
			humanInt(c.Calls), humanInt(c.HooksPending+c.HooksDead), configured))
		ids = append(ids, c.Name)
	}
	p.tbl.setRows(rows, ids)
}

func (p *campaignsPanel) update(m *Model, msg tea.Msg) tea.Cmd {
	if d, ok := msg.(dataMsg); ok && d.key == "campaigns" {
		if d.err != nil {
			m.setBanner(bannerErr, d.err.Error())
			return nil
		}
		data, _ := d.data.(campaignsData)
		p.applyData(data)
		return nil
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
	hint := summary + ", as of " + formatClock(p.data.taken)
	if name := p.tbl.selectedID(); name != "" {
		hint += "   (N) rename  (C) clone  (a/A) activate/archive  (d) delete  (enter) open " + name
	}
	return out + "\n" + m.th.dim.Render(hint)
}
