package tui

import (
	"context"
	"time"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/table"
	tea "github.com/charmbracelet/bubbletea"

	"goivr/internal/store"
)

// runsPanel is the execution history: the same rows `goivr runs` prints, read
// straight from the store. The live execution is marked, and `x` sends the same
// `goivr stop` the campaigns screen sends, so a run can be stopped from the
// history that says it is still going.
type runsPanel struct {
	tbl  tableView
	cols []table.Column

	// campaign is the campaign the panel is scoped to: empty means every
	// campaign, which is what the root screen opens.
	campaign string
	status   string
	limit    int

	rows []store.Run
}

func newRunsPanel(campaign string) *runsPanel {
	cols := columns(
		"ID", 6,
		"CAMPAIGN", 18,
		"STATUS", 10,
		"STARTED", 19,
		"DUR", 8,
		"ORIG", 7,
		"1", 6,
		"DONE", 7,
		"PID", 7,
		"REASON", 30,
	)
	return &runsPanel{
		cols:     cols,
		campaign: campaign,
		limit:    50,
		tbl:      newTableView(cols, "no executions recorded yet: each `goivr run` writes one row here"),
	}
}

func (p *runsPanel) title(*Model) string {
	if p.campaign != "" {
		return "runs · " + p.campaign
	}
	return "runs"
}

func (p *runsPanel) init(m *Model) tea.Cmd    { return p.refresh(m) }
func (p *runsPanel) refresh(m *Model) tea.Cmd { return p.load(m) }

// ownsDataKey claims the run list read, so a result panel opened on top of this
// screen does not swallow the answer and leave the panel without rows.
func (p *runsPanel) ownsDataKey(key string) bool { return key == "runs" }

func (p *runsPanel) load(m *Model) tea.Cmd {
	return fetch("runs", func(ctx context.Context) ([]store.Run, error) {
		now := time.Now().UTC()
		f := store.RunFilter{Limit: p.limit}
		if p.campaign != "" {
			c, err := m.deps.Store.ResolveCampaign(ctx, p.campaign)
			if err != nil {
				return nil, err
			}
			f.CampaignID = c.ID
		}
		if p.status != "" {
			f.Status = store.RunStatus(p.status)
		}
		return m.deps.Store.ListRuns(ctx, f, now, m.deps.HeartbeatTTL)
	})
}

func (p *runsPanel) applyRows(rows []store.Run, now time.Time, ttl time.Duration) {
	p.rows = rows
	out := make([]table.Row, 0, len(rows))
	ids := make([]string, 0, len(rows))
	for _, r := range rows {
		name := r.CampaignName
		if name == "" {
			name = "-"
		}
		reason := r.StopReason
		if r.StopBy != "" {
			reason += " (" + r.StopBy + ")"
		}
		out = append(out, row(p.cols,
			itoa64(r.ID), name, string(r.EffectiveStatus(now, ttl)), formatTS(r.StartedAt),
			formatAge(r.Duration(now)), humanInt(r.Originated), humanInt(r.Interested),
			humanInt(r.Completed), itoa(r.PID), reason))
		ids = append(ids, itoa64(r.ID))
	}
	p.tbl.setRows(out, ids)
}

func (p *runsPanel) help(*Model) screenKeys {
	b := newBindings()
	return hints(
		group(b.Stop, b.Enter),
		group(b.Filter, b.Up, b.Down, b.Refresh, b.HardRefresh, b.Back, b.Help, b.Quit),
	)
}

func (p *runsPanel) update(m *Model, msg tea.Msg) tea.Cmd {
	if d, ok := msg.(dataMsg); ok && d.key == "runs" {
		if d.err != nil {
			m.setBanner(bannerErr, d.err.Error())
			return nil
		}
		rows, _ := d.data.([]store.Run)
		p.applyRows(rows, time.Now().UTC(), m.deps.HeartbeatTTL)
		return nil
	}
	k, ok := msg.(tea.KeyMsg)
	if !ok {
		return p.tbl.update(msg)
	}
	b := newBindings()
	switch {
	case key.Matches(k, b.Stop):
		return p.stopSelected(m)
	case key.Matches(k, b.Enter):
		if id := p.tbl.selectedID(); id != "" {
			return m.bridge("runs show "+id, []string{"runs", "show", "--id", id})
		}
		return nil
	case key.Matches(k, b.Filter):
		return m.push(newPromptPanel("run status (RUNNING, COMPLETED, STOPPED, FAILED, CRASHED; empty = any)",
			"STOPPED", p.status, func(mm *Model, v string) tea.Cmd {
				p.status = v
				return p.refresh(mm)
			}))
	}
	return p.tbl.update(msg)
}

// stopSelected asks for the stop mark of the campaign that owns the highlighted
// execution. The CLI is what checks whether there is a live run to stop, so the
// panel never decides on its own that a row is stoppable.
func (p *runsPanel) stopSelected(m *Model) tea.Cmd {
	id := p.tbl.selectedID()
	if id == "" {
		m.setBanner(bannerInfo, "select an execution to stop")
		return nil
	}
	var target string
	for _, r := range p.rows {
		if itoa64(r.ID) == id {
			target = r.CampaignName
			break
		}
	}
	if target == "" {
		m.setBanner(bannerErr, "this execution has no campaign name: stop it with `goivr stop --campaign <name>`")
		return nil
	}
	return m.bridge("stop "+target, []string{"stop", "--campaign", target})
}

func (p *runsPanel) view(m *Model) string {
	p.tbl.resize(m.bodyWidth(), m.bodyHeight()-2)
	campaign := p.campaign
	if campaign == "" {
		campaign = "all"
	}
	status := p.status
	if status == "" {
		status = "any"
	}
	line := "filters: campaign=" + campaign + " status=" + status +
		" rows=" + itoa(p.tbl.rowCount()) + "   (f) status  (x) stop the campaign  (enter) detail"
	return m.th.dim.Render(line) + "\n" + p.tbl.view(m)
}
