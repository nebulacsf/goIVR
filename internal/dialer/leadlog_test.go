package dialer

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"goivr/internal/ami"
	"goivr/internal/store"
)

// bufferLogger returns a logger at the default level (Info) writing text to buf,
// which is what the operator sees on stderr without --debug.
func bufferLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

// logLines splits the captured output into non-empty lines.
func logLines(buf *bytes.Buffer) []string {
	var out []string
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out
}

// The console line for a lead movement is a single, stable shape: the operator
// scans for it and the message must carry the identity of the lead plus the new
// state, in the text format and in the JSON one.
func TestLogLeadStateFormat(t *testing.T) {
	var buf bytes.Buffer
	logLeadState(bufferLogger(&buf), 42, "600111222", store.StateRinging,
		"uniqueid", "u-1", "hangup_cause", "")

	line := strings.TrimSpace(buf.String())
	if !strings.Contains(line, leadStateMsg) {
		t.Fatalf("line %q does not contain %q", line, leadStateMsg)
	}
	for _, want := range []string{"lead_id=42", "phone=600111222", "state=RINGING", "uniqueid=u-1"} {
		if !strings.Contains(line, want) {
			t.Fatalf("line %q does not contain %q", line, want)
		}
	}

	var jsonBuf bytes.Buffer
	logLeadState(slog.New(slog.NewJSONHandler(&jsonBuf, nil)), 42, "600111222", store.StateInterested, "uniqueid", "u-1")
	for _, want := range []string{`"msg":"dialer: lead state"`, `"lead_id":42`, `"state":"INTERESTED_1"`} {
		if !strings.Contains(jsonBuf.String(), want) {
			t.Fatalf("json line %q does not contain %q", jsonBuf.String(), want)
		}
	}
}

// Regression test for the original complaint: a full call of one lead must
// produce one Info line per transition and nothing else, and the AMI traffic of
// channels that belong to other systems must stay completely silent.
func TestCorrelatorLogsOnlyLeadTransitions(t *testing.T) {
	st, _, lead := newCorrelatorTestStore(t)
	var buf bytes.Buffer
	c := NewCorrelator(st, bufferLogger(&buf))
	c.SetRelease(func() {})
	// No webhook URL on purpose: an outbox write is not part of this test.

	c.Register("action-log", lead)
	c.Handle(ami.NewMessage("Event", "Newchannel", "Uniqueid", "u-log", "Channel", "SIP/trunk/1"))
	c.Handle(ami.NewMessage("Event", "VarSet", "Variable", VarLeadID, "Value", "1", "Uniqueid", "u-log"))
	c.Handle(ami.NewMessage("Event", "Newstate", "Uniqueid", "u-log", "ChannelStateDesc", "Up"))
	// Asterisk can repeat the answer as Newstate(Up) plus Up: only the first
	// one may persist and log.
	c.Handle(ami.NewMessage("Event", "Up", "Uniqueid", "u-log"))
	c.Handle(ami.NewMessage("Event", "DTMFEnd", "Digit", "1", "Uniqueid", "u-log"))
	c.Handle(ami.NewMessage("Event", "Hangup", "Uniqueid", "u-log", "Cause", "16", "Cause-txt", "Normal Clearing"))

	lines := logLines(&buf)
	if len(lines) != 4 {
		t.Fatalf("got %d log lines, want 4:\n%s", len(lines), strings.Join(lines, "\n"))
	}
	wantStates := []string{"state=RINGING", "state=IN_CALL", "lead pressed 1", "state=INTERESTED_1"}
	for i, want := range wantStates {
		if !strings.Contains(lines[i], want) {
			t.Fatalf("line %d = %q, want it to contain %q", i, lines[i], want)
		}
	}
	if !strings.Contains(lines[3], "hangup_cause=") {
		t.Fatalf("final line %q has no hangup_cause", lines[3])
	}

	// The noise the ticket was about: hangups of channels goivr never owned.
	buf.Reset()
	c.Handle(ami.NewMessage("Event", "Hangup", "Uniqueid", "someone-elses-channel", "Cause", "16"))
	if got := logLines(&buf); len(got) != 0 {
		t.Fatalf("unrelated Hangup produced %d line(s) at Info level: %v", len(got), got)
	}
}
