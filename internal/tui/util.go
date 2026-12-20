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
