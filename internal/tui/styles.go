package tui

import (
	"os"
	"strings"

	"github.com/charmbracelet/lipgloss"
)

// theme is the whole look of the TUI in one value. With NO_COLOR set or
// TERM=dumb every style collapses to the zero style, so the layout survives on
// a terminal that has no colour at all.
type theme struct {
	plain bool

	title       lipgloss.Style
	subtitle    lipgloss.Style
	dim         lipgloss.Style
	tab         lipgloss.Style
	tabActive   lipgloss.Style
	statusBar   lipgloss.Style
	statusError lipgloss.Style
	bannerOK    lipgloss.Style
	bannerErr   lipgloss.Style
	modal       lipgloss.Style
	modalTitle  lipgloss.Style
	modalChoice lipgloss.Style
	labelFocus  lipgloss.Style
	labelBlur   lipgloss.Style
	required    lipgloss.Style
	value       lipgloss.Style
	badgeRun    lipgloss.Style
	badgeIdle   lipgloss.Style
	badgeWarn   lipgloss.Style
	activeRow   lipgloss.Style
}

func newTheme() theme {
	if !colorAllowed() {
		s := lipgloss.NewStyle()
		return theme{
			plain: true, title: s, subtitle: s, dim: s, tab: s, tabActive: s,
			statusBar: s, statusError: s, bannerOK: s, bannerErr: s, modal: s,
			modalTitle: s, modalChoice: s, labelFocus: s, labelBlur: s, required: s,
			value: s, badgeRun: s, badgeIdle: s, badgeWarn: s, activeRow: s,
		}
	}
	base := lipgloss.NewStyle()
	return theme{
		title:       base.Bold(true).Foreground(lipgloss.Color("212")),
		subtitle:    base.Foreground(lipgloss.Color("245")),
		dim:         base.Foreground(lipgloss.Color("240")),
		tab:         base.Foreground(lipgloss.Color("245")).Padding(0, 1),
		tabActive:   base.Bold(true).Foreground(lipgloss.Color("231")).Background(lipgloss.Color("62")).Padding(0, 1),
		statusBar:   base.Foreground(lipgloss.Color("250")).Background(lipgloss.Color("236")).Padding(0, 1),
		statusError: base.Foreground(lipgloss.Color("231")).Background(lipgloss.Color("124")).Padding(0, 1),
		bannerOK:    base.Foreground(lipgloss.Color("42")),
		bannerErr:   base.Foreground(lipgloss.Color("203")),
		modal:       base.Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("62")).Padding(1, 2),
		modalTitle:  base.Bold(true).Foreground(lipgloss.Color("212")),
		modalChoice: base.Foreground(lipgloss.Color("231")),
		labelFocus:  base.Bold(true).Foreground(lipgloss.Color("212")),
		labelBlur:   base.Foreground(lipgloss.Color("245")),
		required:    base.Foreground(lipgloss.Color("203")).Bold(true),
		value:       base.Foreground(lipgloss.Color("231")),
		badgeRun:    base.Bold(true).Foreground(lipgloss.Color("42")),
		badgeIdle:   base.Foreground(lipgloss.Color("240")),
		badgeWarn:   base.Foreground(lipgloss.Color("214")).Bold(true),
		activeRow:   base.Bold(true).Foreground(lipgloss.Color("212")),
	}
}

// colorAllowed reports whether ANSI colour may be emitted: NO_COLOR (any value)
// and TERM=dumb both turn it off, which is the same rule the rest of the binary
// follows.
func colorAllowed() bool {
	if strings.TrimSpace(os.Getenv("NO_COLOR")) != "" {
		return false
	}
	term := strings.TrimSpace(os.Getenv("TERM"))
	return term != "" && !strings.EqualFold(term, "dumb")
}
