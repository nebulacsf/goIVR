package tui

import (
	"fmt"
	"strconv"
	"strings"
	"time"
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

// barLine renders "<prefix>[bar]suffix" and guarantees the result fits width: the
// bar takes whatever room is left (between 6 and 40 cells) and, when even the
// minimum bar would overflow, the suffix is cut instead. The prefix carries the
// label and is never shortened; the suffix carries numbers the operator can read
// elsewhere (the outcomes block above it).
func barLine(prefix, suffix string, fraction float64, width int) string {
	const minBar = 6
	const maxBar = 40
	if width <= 0 {
		width = 80
	}
	room := width - len([]rune(prefix)) - len([]rune(suffix)) - 1
	if room < minBar {
		// Not enough space for the bar plus this suffix: shorten the suffix so
		// the row still fits, then give the bar its minimum.
		available := width - len([]rune(prefix)) - 1 - minBar
		if available < 0 {
			available = 0
		}
		suffix = truncateStr(suffix, available)
		room = minBar
	}
	if room > maxBar {
		room = maxBar
	}
	return prefix + bar(fraction, room) + suffix
}

// percent renders a fraction as a percentage with one decimal.
func percent(fraction float64) string {
	if fraction < 0 {
		fraction = 0
	}
	return fmt.Sprintf("%.1f%%", fraction*100)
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
