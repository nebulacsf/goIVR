package tui

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
)

// itoa and itoa64 keep the row builders free of fmt verbosity.
func itoa(n int) string     { return strconv.Itoa(n) }
func itoa64(n int64) string { return strconv.FormatInt(n, 10) }

// trimFloat renders a float without a trailing ".0", so the CPS column of a
// campaign configured with 5 reads "5" and not "5.000000".
func trimFloat(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// truncateStr cuts s to width runes, ending in an ellipsis when it had to cut.
// Tables and the run log share it so a long campaign name cannot push the
// columns of a row out of alignment.
func truncateStr(s string, width int) string {
	if width <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= width {
		return s
	}
	if width == 1 {
		return "…"
	}
	return string(r[:width-1]) + "…"
}

// humanInt renders a counter the way `status` does, so a two-million-lead
// campaign fits in a table column.
func humanInt(n int) string {
	if n < 1000 {
		return fmt.Sprintf("%d", n)
	}
	units := []string{"", "k", "M", "G"}
	f := float64(n)
	i := 0
	for f >= 1000 && i < len(units)-1 {
		f /= 1000
		i++
	}
	if f < 10 {
		return fmt.Sprintf("%.1f%s", f, units[i])
	}
	return fmt.Sprintf("%.0f%s", f, units[i])
}

// formatAge renders how long ago something happened at the resolution that
// matters for a 15 s liveness check.
func formatAge(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Second {
		return "0s"
	}
	return d.Round(time.Second).String()
}

// formatTS renders a stored timestamp, or "-" when it is zero.
func formatTS(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format("2006-01-02 15:04:05")
}

// formatClock renders a wall-clock time, used by the run log and the status bar.
func formatClock(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.Local().Format("15:04:05")
}

// formatDuration renders a call duration in seconds with one decimal.
func formatDuration(d time.Duration) string {
	if d <= 0 {
		return "-"
	}
	return fmt.Sprintf("%.1fs", d.Seconds())
}

// commaInt renders a counter with thousands separators, the way `goivr status`
// does: the progress line has to read "1,040 / 2,000", not a lossy "1.0k / 2.0k",
// because the operator is watching exactly those two numbers move.
func commaInt(n int) string {
	neg := n < 0
	if neg {
		n = -n
	}
	s := strconv.Itoa(n)
	if len(s) <= 3 {
		if neg {
			return "-" + s
		}
		return s
	}
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

// bar renders a filled/unfilled progress bar of exactly width characters. The
// algorithm is the one internal/cli/render.go uses for `goivr status`, copied
// instead of imported so this package keeps depending on nothing from cli: a
// fraction outside [0,1] is clamped so a rounding error cannot overflow a row.
func bar(fraction float64, width int) string {
	if width < 4 {
		width = 4
	}
	if fraction < 0 {
		fraction = 0
	}
	if fraction > 1 {
		fraction = 1
	}
	filled := int(fraction*float64(width) + 0.5)
	if filled > width {
		filled = width
	}
	return strings.Repeat("█", filled) + strings.Repeat("░", width-filled)
}

// barRoom is the width budget of a bar row: how many cells the bar gets and,
// when even the minimum bar would overflow, the suffix cut to fit. The labels
// come as separate cells because they are styled differently, but they are
// measured plain, which is what keeps both bar lines inside the frame.
func barRoom(labels []string, suffix string, width int) (room int, cut string) {
	const minBar = 6
	const maxBar = 40
	if width <= 0 {
		width = 80
	}
	used := len([]rune(suffix)) + 1
	for _, l := range labels {
		used += len([]rune(l))
	}
	room = width - used
	if room < minBar {
		// Not enough space for the bar plus this suffix: shorten the suffix so
		// the row still fits, then give the bar its minimum.
		available := width - (used - len([]rune(suffix))) - minBar
		if available < 0 {
			available = 0
		}
		suffix = truncateStr(suffix, available)
		room = minBar
	}
	if room > maxBar {
		room = maxBar
	}
	return room, suffix
}

// barFillCells splits a clamped fraction into the filled and empty cell counts
// of a bar of the given width, so the plain and the styled bar cannot disagree.
func barFillCells(fraction float64, room int) (filled int) {
	if fraction < 0 {
		fraction = 0
	}
	if fraction > 1 {
		fraction = 1
	}
	filled = int(fraction*float64(room) + 0.5)
	if filled > room {
		filled = room
	}
	return filled
}

// barLine renders "<prefix>[bar]suffix" and guarantees the result fits width: the
// bar takes whatever room is left (between 6 and 40 cells) and, when even the
// minimum bar would overflow, the suffix is cut instead. The prefix carries the
// label and is never shortened; the suffix carries numbers the operator can read
// elsewhere (the outcomes block above it).
func barLine(prefix, suffix string, fraction float64, width int) string {
	room, suffix := barRoom([]string{prefix}, suffix, width)
	return prefix + bar(fraction, room) + suffix
}

// percent renders a fraction as a percentage with one decimal.
func percent(fraction float64) string {
	if fraction < 0 {
		fraction = 0
	}
	return fmt.Sprintf("%.1f%%", fraction*100)
}

// visibleWidth counts the cells a terminal actually shows for s: ANSI escape
// sequences occupy no columns. It is what lets row() keep a styled cell whole
// instead of counting its colour codes as text.
func visibleWidth(s string) int {
	n := 0
	inEsc := false
	for _, r := range s {
		switch {
		case inEsc:
			if r == 'm' {
				inEsc = false
			}
		case r == '\x1b':
			inEsc = true
		default:
			n++
		}
	}
	return n
}

// stripANSI removes the escape sequences from s, leaving the text the operator
// reads. Only used on the overflow path, where a styled cell has to fall back
// to plain truncation rather than being cut mid-sequence.
func stripANSI(s string) string {
	var b strings.Builder
	inEsc := false
	for _, r := range s {
		switch {
		case inEsc:
			if r == 'm' {
				inEsc = false
			}
		case r == '\x1b':
			inEsc = true
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// padRight pads s to width runes, truncating when it is longer.
func padRight(s string, width int) string {
	n := len([]rune(s))
	if n == width {
		return s
	}
	if n > width {
		return truncateStr(s, width)
	}
	return s + strings.Repeat(" ", width-n)
}

// barLineStyled is barLine with a styled label and the two halves of the bar
// painted by the theme: a fill that can carry urgency (ok/warn/danger) and the
// muted remainder. Sizing runs on the plain label, prefix and suffix exactly
// like barLine, so the fit guarantees of the dashboard hold; only the label and
// the bar cells carry ANSI, which nothing downstream pads or cuts.
func barLineStyled(th theme, label, prefix, suffix string, fraction float64, width int, fill lipgloss.Style) string {
	room, suffix := barRoom([]string{label, prefix}, suffix, width)
	filled := barFillCells(fraction, room)
	return th.section.Render(label) + prefix + fill.Render(strings.Repeat("█", filled)) +
		th.barEmpty.Render(strings.Repeat("░", room-filled)) + suffix
}

// channelFill picks the colour of the channel bar from the occupancy: green
// while there is headroom, amber past half, red when the cap is nearly gone.
func channelFill(th theme, occ float64) lipgloss.Style {
	switch {
	case occ > 0.85:
		return th.barDanger
	case occ > 0.5:
		return th.barWarn
	default:
		return th.barFill
	}
}

// sparkline renders samples as one rune each, normalised to the maximum of the
// series, so the shape of the last minutes is readable in one line. Fewer than
// two samples have no shape to draw: the caller decides what to show instead.
func sparkline(samples []float64, width int) string {
	if width <= 0 || len(samples) < 2 {
		return ""
	}
	ramp := []rune("▁▂▃▄▅▆▇█")
	top := len(ramp) - 1
	max := 0.0
	for _, v := range samples {
		if v > max {
			max = v
		}
	}
	out := make([]rune, 0, len(samples))
	for _, v := range samples {
		level := 0
		if max > 0 && v > 0 {
			level = int(v/max*float64(top) + 0.5)
			if level > top {
				level = top
			}
			if level < 1 {
				// A non-zero sample must still rise above the floor, or a
				// series of 1s looks like dead air.
				level = 1
			}
		}
		out = append(out, ramp[level])
	}
	// Keep the newest samples: the trend of the last window is what matters.
	if len(out) > width {
		out = out[len(out)-width:]
	}
	return string(out)
}

// sampleRates turns the sample ring into the two series the sparklines draw:
// originated calls per second and finalized leads per second, one value per
// refresh interval. A restart (negative delta) or two refreshes landing
// together contribute zero, the same silence applySample reports as unset.
func sampleRates(samples []overviewSample) (cps, finalized []float64) {
	for i := 1; i < len(samples); i++ {
		prev, next := samples[i-1], samples[i]
		c, f := 0.0, 0.0
		if dt := next.at.Sub(prev.at).Seconds(); dt > 0.5 {
			if d := next.originated - prev.originated; d > 0 {
				c = float64(d) / dt
			}
			if d := next.finalized - prev.finalized; d > 0 {
				f = float64(d) / dt
			}
		}
		cps = append(cps, c)
		finalized = append(finalized, f)
	}
	return cps, finalized
}

// trendRow renders one sparkline line of the Overview: a muted label, the
// runes of the series and the current value as a suffix. Before two samples
// exist there is no shape to draw, so the row says so instead of inventing one.
// The width budget is spent on the runes, so the line always fits.
func trendRow(th theme, label, value string, series []float64, width int) string {
	if width <= 0 {
		return ""
	}
	const labelWidth = 12
	prefix := "  " + padRight(label, labelWidth)
	suffix := ""
	if value != "" {
		suffix = " " + value
	}
	room := width - len([]rune(prefix)) - len([]rune(suffix))
	if room < 2 {
		return th.dim.Render(truncateStr(prefix+suffix, width))
	}
	spark := sparkline(series, room)
	if spark == "" {
		note := "(collecting samples)"
		room = width - len([]rune(prefix)) - len([]rune(suffix))
		return th.dim.Render(truncateStr(prefix+truncateStr(note, max(0, room))+suffix, width))
	}
	return th.dim.Render(prefix) + th.spark.Render(spark) + th.valueStrong.Render(suffix)
}

// twoColRow joins the left and right cells of a two-column block. Padding and
// the fit check run on the plain text and the styles are applied last, so the
// columns stay aligned and no escape sequence is ever cut: when the row still
// does not fit (a very narrow terminal) the plain line is used instead.
func twoColRow(left, right string, leftWidth, rightWidth, width int, ls, rs lipgloss.Style) string {
	lp := padRight(truncateStr(left, leftWidth), leftWidth)
	rp := truncateStr(right, rightWidth)
	line := lp + "  " + rp
	if len([]rune(line)) > width {
		return truncateStr(line, width)
	}
	if strings.TrimSpace(rp) == "" {
		return ls.Render(lp)
	}
	return ls.Render(lp) + "  " + rs.Render(rp)
}
