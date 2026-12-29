package tui

import (
	"context"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"

	"goivr/internal/store"
)

// maintenancePanel is the database health screen: the same numbers `goivr db
// status` prints, read straight from the store. It holds no logic of its own:
// backup, prune and vacuum are bridged commands, so the guards of the CLI (a
// backup never overwrites, a prune only deletes with --yes, a bare prune deletes
// nothing) stay in force when the action comes from a keystroke.
type maintenancePanel struct {
	stats store.DBStats
	// lines is what the screen renders. It is rebuilt from stats on every
	// refresh so the view stays a pure function of the data.
	lines []string
	top   int
}

func newMaintenancePanel() *maintenancePanel { return &maintenancePanel{} }

func (p *maintenancePanel) title(*Model) string { return "database maintenance" }

func (p *maintenancePanel) init(m *Model) tea.Cmd { return p.refresh(m) }

// ownsDataKey claims the db stats read so a result screen pushed after a backup
// cannot eat the answer of the refresh that ran behind it.
func (p *maintenancePanel) ownsDataKey(key string) bool { return key == "maintenance" }

func (p *maintenancePanel) refresh(m *Model) tea.Cmd {
	return fetch("maintenance", func(ctx context.Context) (store.DBStats, error) {
		return m.deps.Store.DBStats(ctx, m.deps.HeartbeatTTL, time.Now().UTC())
	})
}

func (p *maintenancePanel) help(*Model) screenKeys {
	b := newBindings()
	return hints(
		group(b.Backup, b.Prune, b.Enter),
		group(b.Up, b.Down, b.Refresh, b.HardRefresh, b.Back, b.Help, b.Quit),
	)
}

func (p *maintenancePanel) update(m *Model, msg tea.Msg) tea.Cmd {
	if d, ok := msg.(dataMsg); ok && d.key == "maintenance" {
		if d.err != nil {
			m.setBanner(bannerErr, d.err.Error())
			return nil
		}
		stats, _ := d.data.(store.DBStats)
		p.stats = stats
		p.lines = maintenanceLines(stats)
		return nil
	}
	k, ok := msg.(tea.KeyMsg)
	if !ok {
		return nil
	}
	b := newBindings()
	switch {
	case key.Matches(k, b.Backup):
		return m.push(newPromptPanel("path of the backup file to write (must not exist)",
			"goivr-backup.db", "", func(mm *Model, v string) tea.Cmd {
				if strings.TrimSpace(v) == "" {
					mm.setBanner(bannerErr, "a backup needs a destination path")
					return nil
				}
				return mm.bridge("db backup", []string{"db", "backup", "--out", v})
			}))
	case key.Matches(k, b.Prune):
		// The prune screen only ever previews: the counts are the confirm
		// dialog, and deleting needs the `db prune --yes` form or the palette.
		return m.push(newFormPanel(m, []string{"db", "prune"}, "db prune (dry run)", nil))
	case key.Matches(k, b.Enter):
		return m.bridge("db status", []string{"db", "status"})
	case key.Matches(k, b.Up):
		if p.top > 0 {
			p.top--
		}
	case key.Matches(k, b.Down):
		if p.top < len(p.lines)-1 {
			p.top++
		}
	}
	return nil
}

func (p *maintenancePanel) view(m *Model) string {
	if len(p.lines) == 0 {
		return m.th.dim.Render("loading…")
	}
	height := m.bodyHeight() - 2
	if height < 3 {
		height = 3
	}
	if p.top > len(p.lines)-height {
		p.top = len(p.lines) - height
	}
	if p.top < 0 {
		p.top = 0
	}
	end := p.top + height
	if end > len(p.lines) {
		end = len(p.lines)
	}
	visible := make([]string, 0, end-p.top)
	for _, l := range p.lines[p.top:end] {
		visible = append(visible, truncateStr(l, m.bodyWidth()))
	}
	footer := m.th.dim.Render("(b) backup  (p) prune preview  (enter) the full db status report")
	return strings.Join(visible, "\n") + "\n\n" + footer
}

// maintenanceLines renders the DBStats the same way `goivr db status` does, so
// the screen and the command cannot disagree about the numbers.
func maintenanceLines(s store.DBStats) []string {
	out := []string{
		"database:       " + s.Path,
		"schema version: " + itoa(s.SchemaVersion),
		"size:           " + tuiBytes(s.SizeBytes) + " (" + itoa(s.PageCount) + " pages x " + itoa(s.PageSize) + " bytes)",
		"in use:         " + tuiBytes(s.BytesInUse()),
		"reclaimable:    " + tuiBytes(s.Reclaimable()) + " (" + itoa(s.FreelistCount) + " free pages; db vacuum)",
	}
	if s.WALBytes > 0 {
		out = append(out, "wal sidecar:    "+tuiBytes(s.WALBytes)+" (folded in by the next checkpoint)")
	}
	out = append(out,
		"journal mode:   "+strings.ToUpper(s.JournalMode),
		"",
		"TABLE                ROWS",
	)
	for _, t := range s.Tables {
		out = append(out, padRight("  "+t.Name, 20)+" "+itoa(t.Count))
	}
	out = append(out,
		"",
		"webhooks:       "+itoa(s.HooksPending)+" queued, "+itoa(s.HooksDead)+" dead",
		"executions:     "+itoa(s.RunsOpen)+" open, "+itoa(s.OrphanRuns)+" orphaned (heartbeat expired)",
		"heartbeats:     "+itoa(s.OrphanStates)+" orphaned",
	)
	if s.HooksDead > 0 {
		out = append(out, "", itoa(s.HooksDead)+" dead webhook(s): press w on the root screen to inspect and retry them")
	}
	if s.Reclaimable() > 0 {
		out = append(out, "", tuiBytes(s.Reclaimable())+" are free pages: `goivr db vacuum` gives them back")
	}
	return out
}

// tuiBytes renders a byte count with one decimal in the unit that reads best.
// It mirrors the helper of internal/cli without importing it: this package
// never depends on cli.
func tuiBytes(n int64) string {
	if n < 0 {
		n = 0
	}
	const unit = 1024
	if n < unit {
		return itoa64(n) + " B"
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit && exp < 4; v /= unit {
		div *= unit
		exp++
	}
	return formatOneDecimal(float64(n)/float64(div)) + " " + string("KMGTP"[exp]) + "iB"
}

// formatOneDecimal prints a float with exactly one decimal without importing
// strconv again for a single call site.
func formatOneDecimal(f float64) string {
	hundredths := int64(f*10 + 0.5)
	whole := hundredths / 10
	frac := hundredths % 10
	return itoa64(whole) + "." + itoa(int(frac))
}
