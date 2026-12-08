package cli

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

// This file owns the screen: how a snapshot of the campaign becomes a fixed
// frame that is redrawn in place on a terminal, and what is printed instead
// when the output is a pipe, a log file or a test buffer.
//
// The dialer itself logs one line per event, but `status` is a dashboard: the
// point is that the header never scrolls away. Writing the view directly made
// every refresh append a whole new block, which is what turned a 5 s monitor
// into an endless log of duplicated headers.

// escape sequences for the in-place redraw. Home + per-line erase + erase to
// end of screen: this works on any ANSI terminal (Linux console, xterm, tmux,
// iTerm) and needs no terminal library.
const (
	seqHome     = "\x1b[H"
	seqClearEOL = "\x1b[K"
	seqClearEnd = "\x1b[J"
	seqShowCur  = "\x1b[?25h"
)

// defaultWidth is the frame width when COLUMNS is unset (redirected output, a
// daemon, a terminal that does not export it). It is wide enough for the
// two-column blocks and narrow enough to fit a 80-column tmux pane after the
// minimum clamp below.
const defaultWidth = 100

// minWidth keeps the progress bar readable on a narrow pane: below this the
// layout would be all ellipsis and no numbers.
const minWidth = 60

// maxWidth stops a 4K terminal from producing a bar of 300 characters, which
// is unreadable and slow to redraw.
const maxWidth = 160

// isInteractive reports whether out can be redrawn in place. It is a double
// check on purpose: ModeCharDevice alone is true for a pseudo-terminal created
// by CI and for some editors' output panes, and TERM=dumb is a terminal in name
// only. Anything that fails either test gets the compact mode, which appends one
// line per sample instead of fighting with the cursor.
func isInteractive(out io.Writer) bool {
	f, ok := out.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	if info.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	term := strings.TrimSpace(os.Getenv("TERM"))
	return term != "" && !strings.EqualFold(term, "dumb")
}

// terminalWidth is the frame width: COLUMNS when the environment provides a
// sane value, clamped to [minWidth, maxWidth].
func terminalWidth() int {
	width := defaultWidth
	if raw := strings.TrimSpace(os.Getenv("COLUMNS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			width = n
		}
	}
	if width < minWidth {
		return minWidth
	}
	if width > maxWidth {
		return maxWidth
	}
	return width
}

// frame draws a block of lines in place. It keeps how many lines it painted
// last time so shrinking a block (three run processes becoming one) does not
// leave the tail of the previous frame on screen: that is the bug a plain
// "\x1b[2J" hides but does not fix, because it also wipes the scrollback the
// operator may still want.
type frame struct {
	out   io.Writer
	width int
	drawn int
}

// newFrame builds a frame for the given width.
func newFrame(out io.Writer, width int) *frame {
	if width <= 0 {
		width = defaultWidth
	}
	return &frame{out: out, width: width}
}

// draw paints the lines, replacing whatever the previous frame left behind.
func (f *frame) draw(lines []string) {
	var b strings.Builder
	b.WriteString(seqHome)
	for _, line := range lines {
		b.WriteString(line)
		b.WriteString(seqClearEOL)
		b.WriteString("\n")
	}
	// Every line of the new frame erased itself; if the previous frame was
	// taller, the remaining rows still hold its content.
	if f.drawn > len(lines) {
		for i := len(lines); i < f.drawn; i++ {
			b.WriteString(seqClearEOL)
			b.WriteString("\n")
		}
		// Move back up to the first free row so the next frame starts there.
		fmt.Fprintf(&b, "\x1b[%dA", f.drawn-len(lines))
	}
	b.WriteString(seqClearEnd)
	f.drawn = len(lines)
	io.WriteString(f.out, b.String())
}

// finish restores the cursor before exiting the watch loop: a terminal left
// with a hidden cursor looks broken.
func (f *frame) finish() {
	if f.drawn > 0 {
		io.WriteString(f.out, seqShowCur)
	}
}

// pad right-pads s to width, truncating when it is longer. Two-column blocks
// use it so the right column does not drift with the numbers on the left.
func pad(s string, width int) string {
	n := runeLen(s)
	if n == width {
		return s
	}
	if n > width {
		return truncate(s, width)
	}
	return s + strings.Repeat(" ", width-n)
}

// truncate cuts s to width runes, ending in "…" when it had to cut, so a long
// campaign name cannot break the alignment of the frame.
func truncate(s string, width int) string {
	if runeLen(s) <= width {
		return s
	}
	if width <= 1 {
		return string([]rune(s)[:width])
	}
	return string([]rune(s)[:width-1]) + "…"
}

// runeLen counts characters, not bytes: the layout uses "│" and "█", and
// counting bytes would misalign every row that contains them.
func runeLen(s string) int { return len([]rune(s)) }

// bar renders a filled/unfilled progress bar of exactly width characters.
// A fraction outside [0,1] is clamped: a rounding error must not print a bar
// longer than the frame.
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

// barLine renders "<prefix>[bar]suffix" where the bar takes whatever room is
// left up to maxBar, never less than a minimum. Sizing the bar from the frame
// width instead of a fixed constant is what keeps the line inside the terminal:
// a long campaign name or a six-digit count must shrink the bar, not overflow
// the row.
func barLine(prefix, suffix string, fraction float64, width int) string {
	const minBar = 6
	const maxBar = 40
	if width <= 0 {
		width = defaultWidth
	}
	room := width - runeLen(prefix) - runeLen(suffix) - 1
	switch {
	case room < minBar:
		room = minBar
	case room > maxBar:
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

// humanCount formats an integer with thousands separators, which is what makes
// 20000 readable as 20,000 at a glance.
func humanCount(n int) string {
	neg := n < 0
	if neg {
		n = -n
	}
	s := strconv.Itoa(n)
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

// formatETA renders a time remaining as "1h 02m", "15m 52s" or "42s".
func formatETA(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	d = d.Round(time.Second)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm %02ds", int(d.Minutes()), int(d.Seconds())%60)
	default:
		return fmt.Sprintf("%dh %02dm", int(d.Hours()), int(d.Minutes())%60)
	}
}
