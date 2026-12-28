package tui

import (
	"strings"

	"github.com/charmbracelet/bubbles/table"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// tableView wraps a bubbles/table with the two things every list screen here
// needs: a parallel slice of row ids (so an action knows what row it applies to
// without parsing the rendered cells) and a message shown when the query
// returned nothing.
type tableView struct {
	tbl      table.Model
	ids      []string
	empty    string
	pending  string // shown instead of empty while the first read is in flight
	loading  bool
	styledBy bool // plain theme currently applied
	styled   bool
}

// newTableView builds a table with the message shown when it has no rows.
// While the first read is in flight the "loading…" placeholder is shown instead
// of that message, so an operator never reads "no campaigns yet" on a database
// that simply has not answered yet.
func newTableView(cols []table.Column, empty string) tableView {
	m := table.New(
		table.WithColumns(cols),
		table.WithFocused(true),
	)
	return tableView{tbl: m, empty: empty, pending: "loading…"}
}

// setLoading marks the first read of this table as in flight (or finished): it
// is what turns the placeholder on and off. setRows clears it as well, so the
// arrival of data can never leave a stale placeholder behind.
func (t *tableView) setLoading(on bool) { t.loading = on }

// applyTheme installs the header and cell styles of the current theme. The
// theme of the very first frame is decided before the terminal has reported
// anything, so the styles are reused at render time instead of being frozen at
// construction.
func (t *tableView) applyTheme(th theme) {
	if t.styled && t.styledBy == th.plain {
		return
	}
	s := table.DefaultStyles()
	if th.plain {
		plain := lipgloss.NewStyle()
		s = table.Styles{Header: plain.Bold(true), Cell: plain, Selected: plain.Bold(true)}
	} else {
		s.Header = s.Header.
			BorderStyle(lipgloss.NormalBorder()).
			BorderForeground(lipgloss.Color("212")).
			BorderBottom(true).
			Bold(true).Foreground(lipgloss.Color("212"))
		s.Selected = s.Selected.Bold(true).Foreground(lipgloss.Color("212"))
	}
	t.tbl.SetStyles(s)
	t.styled, t.styledBy = true, th.plain
}

// setRows replaces the rows and the parallel ids, clamping the cursor so a
// refresh that shrank the list cannot leave it past the end.
func (t *tableView) setRows(rows []table.Row, ids []string) {
	t.tbl.SetRows(rows)
	t.ids = ids
	t.loading = false
	if n := len(rows); n == 0 {
		t.tbl.SetCursor(0)
	} else if c := t.tbl.Cursor(); c >= n {
		t.tbl.SetCursor(n - 1)
	}
}

// resize fits the table into the space the root model hands to a panel.
func (t *tableView) resize(width, height int) {
	if width > 0 {
		t.tbl.SetWidth(width)
	}
	h := height - 3
	if h < 3 {
		h = 3
	}
	t.tbl.SetHeight(h)
}

// update forwards a message to the table and returns any command it produced.
func (t *tableView) update(msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	t.tbl, cmd = t.tbl.Update(msg)
	return cmd
}

// selectedID is the id of the highlighted row, or "" when there is none.
func (t *tableView) selectedID() string {
	c := t.tbl.Cursor()
	if c < 0 || c >= len(t.ids) {
		return ""
	}
	return t.ids[c]
}

// selectedRow is the highlighted row, or nil.
func (t *tableView) selectedRow() table.Row {
	c := t.tbl.Cursor()
	if rows := t.tbl.Rows(); c >= 0 && c < len(rows) {
		return rows[c]
	}
	return nil
}

// cell returns the raw value of one column of the highlighted row. Widths used
// for truncation are generous, so the value is the stored one for every id and
// phone field the actions depend on.
func (t *tableView) cell(col int) string {
	r := t.selectedRow()
	if col < 0 || col >= len(r) {
		return ""
	}
	return r[col]
}

// rowCount is how many rows the table currently holds.
func (t *tableView) rowCount() int { return len(t.tbl.Rows()) }

// view renders the table, or the empty message when there are no rows: a header
// with nothing under it reads like a bug. While the first read is still in
// flight the loading placeholder replaces that message, because "no campaigns
// yet" is a wrong and alarming thing to print about a database that has simply
// not answered.
func (t *tableView) view(m *Model) string {
	t.applyTheme(m.th)
	if len(t.tbl.Rows()) == 0 {
		if t.loading {
			return m.th.dim.Render(t.pending)
		}
		return m.th.dim.Render(t.empty)
	}
	return t.tbl.View()
}

// columns builds the []table.Column a screen declares with a concise literal.
func columns(pairs ...any) []table.Column {
	cols := make([]table.Column, 0, len(pairs)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		title, _ := pairs[i].(string)
		width, _ := pairs[i+1].(int)
		cols = append(cols, table.Column{Title: title, Width: width})
	}
	return cols
}

// row renders one table row from its cells, truncating each to its column width
// so a long campaign name cannot break the alignment of the columns after it.
func row(cols []table.Column, cells ...string) table.Row {
	out := make(table.Row, len(cols))
	for i := range cols {
		cell := ""
		if i < len(cells) {
			cell = cells[i]
		}
		if visibleWidth(cell) > cols[i].Width {
			// A styled cell is never cut mid-sequence: an overflowing chip
			// falls back to truncating its plain text.
			cell = truncateStr(stripANSI(cell), cols[i].Width)
		}
		out[i] = cell
	}
	return out
}

// tabsView renders the tab strip of a multi-tab screen. The active tab carries
// the highlight; the rest are dim, so which panel the keys act on is obvious.
// Colours are the only difference: the text and the join with a single space
// are what keeps the strip one line tall on a 24-row terminal.
func tabsView(th theme, names []string, active int) string {
	parts := make([]string, len(names))
	for i, n := range names {
		if i == active {
			parts[i] = th.tabActive.Render(n)
			continue
		}
		parts[i] = th.tab.Render(n)
	}
	return strings.Join(parts, " ")
}
