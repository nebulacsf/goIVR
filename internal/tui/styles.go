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

	// section heads a block of the Overview dashboard: bold and accented, so
	// the frame reads as titled panels instead of one flat list of lines.
	section lipgloss.Style

	// barFill/barEmpty paint the two halves of a progress bar; barWarn and
	// barDanger are the occupation-dependent fills of the channel bar.
	barFill   lipgloss.Style
	barEmpty  lipgloss.Style
	barWarn   lipgloss.Style
	barDanger lipgloss.Style

	// chips colour one status word without boxing it: foreground only keeps
	// the tables light, and the tab strip keeps the theme's only background.
	chipLive     lipgloss.Style
	chipPaused   lipgloss.Style
	chipWarn     lipgloss.Style
	chipDead     lipgloss.Style
	chipArchived lipgloss.Style

	// valueStrong emphasises the numbers the operator is watching and spark
	// paints the trend runes of the Overview.
	valueStrong lipgloss.Style
	spark       lipgloss.Style

	// statusAgeWarn marks a refresh age the ticker should never reach. It
	// carries the status bar background because it is rendered as the last
	// part of that bar.
	statusAgeWarn lipgloss.Style
}

func newTheme() theme {
	if !colorAllowed() {
		s := lipgloss.NewStyle()
		return theme{
			plain: true, title: s, subtitle: s, dim: s, tab: s, tabActive: s,
			statusBar: s, statusError: s, bannerOK: s, bannerErr: s, modal: s,
			modalTitle: s, modalChoice: s, labelFocus: s, labelBlur: s, required: s,
			value: s, badgeRun: s, badgeIdle: s, badgeWarn: s, activeRow: s,
			section: s, barFill: s, barEmpty: s, barWarn: s, barDanger: s,
			chipLive: s, chipPaused: s, chipWarn: s, chipDead: s, chipArchived: s,
			valueStrong: s, spark: s, statusAgeWarn: s,
		}
	}
	base := lipgloss.NewStyle()
	return theme{
		title:       base.Bold(true).Foreground(lipgloss.Color("212")),
		subtitle:    base.Foreground(lipgloss.Color("245")),
		dim:         base.Foreground(lipgloss.Color("240")),
		tab:         base.Foreground(lipgloss.Color("240")).Padding(0, 1),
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

		section:       base.Bold(true).Foreground(lipgloss.Color("212")),
		barFill:       base.Foreground(lipgloss.Color("42")),
		barEmpty:      base.Foreground(lipgloss.Color("240")),
		barWarn:       base.Foreground(lipgloss.Color("214")),
		barDanger:     base.Bold(true).Foreground(lipgloss.Color("203")),
		chipLive:      base.Bold(true).Foreground(lipgloss.Color("42")),
		chipPaused:    base.Foreground(lipgloss.Color("214")),
		chipWarn:      base.Bold(true).Foreground(lipgloss.Color("214")),
		chipDead:      base.Bold(true).Foreground(lipgloss.Color("203")),
		chipArchived:  base.Foreground(lipgloss.Color("240")),
		valueStrong:   base.Bold(true).Foreground(lipgloss.Color("231")),
		spark:         base.Foreground(lipgloss.Color("212")),
		statusAgeWarn: base.Bold(true).Foreground(lipgloss.Color("214")).Background(lipgloss.Color("236")),
	}
}

// statusChip maps one status, state or outcome word to the chip colour that
// reads at a glance: green is live or interested, amber is parked or
// retryable, red is failed or dead, grey is anything neutral. The text itself
// is never rewritten, only wrapped, so truncation and tests are unaffected.
func (th theme) statusChip(status string) lipgloss.Style {
	s := strings.ToUpper(strings.TrimSpace(status))
	if strings.HasPrefix(s, "DUP X") {
		// Several runs on one campaign double the real channel count: that is
		// a warning even though the badge is not a status word.
		return th.chipWarn
	}
	switch s {
	case "ACTIVE", "RUNNING", "LIVE", "INTERESTED_1", "DIALING", "RINGING", "IN_CALL":
		return th.chipLive
	case "PAUSED":
		return th.chipPaused
	case "BUSY", "NO_ANSWER", "DELETING":
		return th.chipWarn
	case "FAILED", "CRASHED", "DEAD":
		return th.chipDead
	default: // ARCHIVED, PENDING, ANSWERED_NO_DTMF, COMPLETED, STOPPED, ""
		return th.chipArchived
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
