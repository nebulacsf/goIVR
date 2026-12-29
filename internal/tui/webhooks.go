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

// webhooksPanel is the operator face of the durable outbox: the same table
// `goivr webhooks` prints, with the three recovery actions exposed as keys. It
// holds no delivery logic of its own: retry, purge and flush are bridged
// commands, so the guards of the CLI (an explicit selection, PENDING never
// purged, the same dispatcher `run` uses) stay in force.
type webhooksPanel struct {
	tbl  tableView
	cols []table.Column

	campaign string
	state    string
	phone    string
	limit    int

	rows []store.WebhookRow
	dead int
}

func newWebhooksPanel(campaign string) *webhooksPanel {
	cols := columns(
		"ID", 6,
		"CAMPAIGN", 16,
		"PHONE", 16,
		"STATE", 8,
		"TRY", 4,
		"NEXT", 19,
		"CREATED", 19,
		"ERROR", 34,
	)
	return &webhooksPanel{
		cols:     cols,
		campaign: campaign,
		limit:    100,
		tbl:      newTableView(cols, "no webhook jobs match: a job is queued when a lead presses 1"),
	}
}

func (p *webhooksPanel) title(*Model) string {
	if p.campaign != "" {
		return "webhooks · " + p.campaign
	}
	return "webhooks"
}

func (p *webhooksPanel) init(m *Model) tea.Cmd    { return p.refresh(m) }
func (p *webhooksPanel) refresh(m *Model) tea.Cmd { return p.load(m) }

// ownsDataKey claims the webhook list read so its answer reaches this panel even
// when a result screen is on top of it.
func (p *webhooksPanel) ownsDataKey(key string) bool { return key == "webhooks" }

// defaultWebhookStates is the "needs attention" listing: what still has to be
// delivered, what a dispatcher holds right now, and what gave up. SENT is the
// delivered history and is asked for explicitly with the s filter.
var defaultWebhookStates = []string{store.WebhookPending, store.WebhookSending, store.WebhookDead}

func (p *webhooksPanel) filter() store.WebhookFilter {
	f := store.WebhookFilter{Phone: p.phone, Limit: p.limit, States: defaultWebhookStates}
	if p.state != "" {
		f.States = splitList(p.state)
	}
	return f
}

func (p *webhooksPanel) load(m *Model) tea.Cmd {
	return fetch("webhooks", func(ctx context.Context) ([]store.WebhookRow, error) {
		f := p.filter()
		if p.campaign != "" {
			c, err := m.deps.Store.ResolveCampaign(ctx, p.campaign)
			if err != nil {
				return nil, err
			}
			f.CampaignID = c.ID
		}
		return m.deps.Store.ListWebhookQueue(ctx, f)
	})
}

func (p *webhooksPanel) applyRows(rows []store.WebhookRow) {
	p.rows = rows
	p.dead = 0
	out := make([]table.Row, 0, len(rows))
	ids := make([]string, 0, len(rows))
	for _, r := range rows {
		if r.State == store.WebhookDead {
			p.dead++
		}
		next := "-"
		if r.State == store.WebhookPending && !r.NextAttemptAt.IsZero() {
			next = formatTS(r.NextAttemptAt)
		}
		// The campaign column prefers the snapshot the row was written with,
		// which is what keeps a deleted campaign's jobs readable.
		name := r.CampaignName
		if name == "" {
			name = "-"
		}
		out = append(out, row(p.cols,
			itoa64(r.ID), name, r.Phone, r.State, itoa(r.Attempts), next,
			formatTS(r.CreatedAt), r.LastError))
		ids = append(ids, itoa64(r.ID))
	}
	p.tbl.setRows(out, ids)
}

func (p *webhooksPanel) help(*Model) screenKeys {
	b := newBindings()
	return hints(
		group(b.Retry, b.Flush, b.Prune, b.Enter),
		group(b.Filter, b.Up, b.Down, b.Refresh, b.HardRefresh, b.Back, b.Help, b.Quit),
	)
}

func (p *webhooksPanel) update(m *Model, msg tea.Msg) tea.Cmd {
	if d, ok := msg.(dataMsg); ok && d.key == "webhooks" {
		if d.err != nil {
			m.setBanner(bannerErr, d.err.Error())
			return nil
		}
		rows, _ := d.data.([]store.WebhookRow)
		p.applyRows(rows)
		return nil
	}
	k, ok := msg.(tea.KeyMsg)
	if !ok {
		return p.tbl.update(msg)
	}
	b := newBindings()
	switch {
	case key.Matches(k, b.Retry):
		return p.retry(m)
	case key.Matches(k, b.Flush):
		return p.flush(m)
	case key.Matches(k, b.Prune):
		return m.push(newPromptPanel("purge SENT/DEAD older than (duration, e.g. 720h)",
			"720h", "720h", func(mm *Model, v string) tea.Cmd {
				return p.purge(mm, v)
			}))
	case key.Matches(k, b.Filter):
		return p.filters(m)
	case key.Matches(k, b.Enter):
		if id := p.tbl.selectedID(); id != "" {
			return m.push(newFormPanel(m, []string{"lookup"}, "lookup webhook "+id,
				map[string]string{"phone": p.tbl.cell(2)}))
		}
		return nil
	}
	return p.tbl.update(msg)
}

// retry asks the operator to confirm the recovery, because putting a DEAD job
// back in the queue makes a real POST happen. The command is still the one that
// decides what can be retried.
func (p *webhooksPanel) retry(m *Model) tea.Cmd {
	if p.campaign == "" && p.tbl.selectedID() == "" {
		m.setBanner(bannerErr, "pick a campaign or a row to retry: retrying the whole queue is never implicit")
		return nil
	}
	args := []string{"webhooks", "retry"}
	if p.campaign != "" {
		args = append(args, "--campaign", p.campaign)
	}
	target := "campaign " + p.campaign
	if p.campaign == "" {
		args = append(args, "--id", p.tbl.selectedID())
		target = "job " + p.tbl.selectedID()
	}
	body := []string{
		"Put the DEAD webhook jobs of " + target + " back in the queue?",
		"",
		"  dead jobs in this view: " + itoa(p.dead),
		"  they will be POSTed again on the next dispatch",
		"",
		"last_error is kept, so the table still explains why they died.",
	}
	return m.push(newConfirmPanel("webhooks retry", body,
		confirmChoice{
			key:   "y",
			label: "requeue them (webhooks retry)",
			run: func(mm *Model) tea.Cmd {
				return mm.bridge("webhooks retry "+target, args)
			},
		}))
}

// flush delivers what is due right now with the same dispatcher a run uses, so
// recovering a DEAD job does not require starting a campaign.
func (p *webhooksPanel) flush(m *Model) tea.Cmd {
	args := []string{"webhooks", "flush"}
	switch {
	case p.campaign != "":
		args = append(args, "--campaign", p.campaign)
	case len(p.rows) > 0:
		// A flush without a campaign is refused by the command unless every
		// campaign is named explicitly, so the panel says so instead of
		// letting the operator discover it from an error.
		args = append(args, "--all-campaigns")
	default:
		m.setBanner(bannerInfo, "nothing queued to flush")
		return nil
	}
	return m.bridge("webhooks flush", args)
}

func (p *webhooksPanel) purge(m *Model, olderThan string) tea.Cmd {
	olderThan = strings.TrimSpace(olderThan)
	if olderThan == "" {
		return nil
	}
	args := []string{"webhooks", "purge", "--older-than", olderThan, "--dry-run"}
	if p.campaign != "" {
		args = append(args, "--campaign", p.campaign)
	}
	// The purge is always shown as a dry run first: the row counts are the
	// confirm dialog of a delete that cannot be undone.
	return m.bridge("webhooks purge --dry-run", args)
}

// filters opens the small filter form of the panel: state, phone and limit,
// one prompt at a time, the same way the Leads and Calls tabs do it.
func (p *webhooksPanel) filters(m *Model) tea.Cmd {
	return m.push(newPromptPanel("webhook states (comma separated, empty = PENDING,SENDING,DEAD)",
		"DEAD", p.state, func(mm *Model, v string) tea.Cmd {
			p.state = v
			return p.refresh(mm)
		}))
}

func (p *webhooksPanel) view(m *Model) string {
	p.tbl.resize(m.bodyWidth(), m.bodyHeight()-2)
	state := p.state
	if state == "" {
		state = "PENDING,SENDING,DEAD"
	}
	phone := p.phone
	if phone == "" {
		phone = "any"
	}
	campaign := p.campaign
	if campaign == "" {
		campaign = "all"
	}
	line := "filters: campaign=" + campaign + " state=" + state + " phone=" + phone +
		" rows=" + itoa(p.tbl.rowCount())
	if p.dead > 0 {
		line += "   DEAD=" + itoa(p.dead) + "   (R) retry  (o) flush  (p) purge  (f) filters"
	} else {
		line += "   (o) flush  (p) purge  (f) filters"
	}
	return m.th.dim.Render(line) + "\n" + p.tbl.view(m)
}

// webhookRowAge is how long ago the highlighted row was created, which is the
// number the operator compares against the retention of a purge. It is a helper
// of the panel so the view stays a pure function of the loaded rows.
func (p *webhooksPanel) webhookRowAge(now time.Time) time.Duration {
	id := p.tbl.selectedID()
	for _, r := range p.rows {
		if itoa64(r.ID) == id {
			return now.Sub(r.CreatedAt)
		}
	}
	return 0
}
