package ami

import (
	"bufio"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestReadMessageCanonicalPacket(t *testing.T) {
	wire := "Event: Hangup\r\n" +
		"Privilege: call,all\r\n" +
		"Uniqueid: 1234.5\r\n" +
		"Cause: 17\r\n" +
		"Cause-txt: User busy\r\n" +
		"\r\n"

	m, err := ReadMessage(bufio.NewReader(strings.NewReader(wire)))
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	if got := m.Event(); got != "Hangup" {
		t.Errorf("Event = %q, want Hangup", got)
	}
	if got := m.Get("Uniqueid"); got != "1234.5" {
		t.Errorf("Uniqueid = %q, want 1234.5", got)
	}
	// Values may contain spaces and colons.
	if got := m.Get("Cause-txt"); got != "User busy" {
		t.Errorf("Cause-txt = %q, want %q", got, "User busy")
	}
	// Header names are case-insensitive.
	if got := m.Get("cause"); got != "17" {
		t.Errorf("lowercase lookup = %q, want 17", got)
	}
	if m.IsResponse() {
		t.Error("an event must not be reported as a response")
	}
}

func TestReadMessageToleratesBareLF(t *testing.T) {
	wire := "Event: VarSet\nVariable: LEAD_ID\nValue: 42\n\n"
	m, err := ReadMessage(bufio.NewReader(strings.NewReader(wire)))
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	if got := m.Get("Variable"); got != "LEAD_ID" {
		t.Errorf("Variable = %q, want LEAD_ID", got)
	}
	if got := m.Get("Value"); got != "42" {
		t.Errorf("Value = %q, want 42", got)
	}
}

func TestReadMessageMultiplePacketsFromOneStream(t *testing.T) {
	wire := "Event: Newchannel\r\nUniqueid: a\r\n\r\n" +
		"Event: Hangup\r\nUniqueid: b\r\n\r\n"
	r := bufio.NewReader(strings.NewReader(wire))

	first, err := ReadMessage(r)
	if err != nil {
		t.Fatalf("first packet: %v", err)
	}
	second, err := ReadMessage(r)
	if err != nil {
		t.Fatalf("second packet: %v", err)
	}
	if first.Get("Uniqueid") != "a" || second.Get("Uniqueid") != "b" {
		t.Fatalf("packets out of order: %q then %q", first.Get("Uniqueid"), second.Get("Uniqueid"))
	}
	if _, err := ReadMessage(r); !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF at end of stream, got %v", err)
	}
}

// A TCP read can split a packet anywhere, even inside the CRLF terminator. The
// reader must keep consuming until the blank line arrives.
func TestReadMessageSplitAcrossReads(t *testing.T) {
	full := "Event: DTMFEnd\r\nDigit: 1\r\nUniqueid: 777\r\n\r\n"
	for split := 1; split < len(full); split++ {
		wire := strings.NewReader(full[:split])
		tail := strings.NewReader(full[split:])
		r := bufio.NewReader(io.MultiReader(wire, tail))
		m, err := ReadMessage(r)
		if err != nil {
			t.Fatalf("split at %d: %v", split, err)
		}
		if got := m.Get("Digit"); got != "1" {
			t.Fatalf("split at %d: Digit = %q, want 1", split, got)
		}
	}
}

func TestReadMessageIgnoresNoiseAndBlankLines(t *testing.T) {
	wire := "\r\n\r\nnot a header\r\nEvent: Newstate\r\n\r\n"
	m, err := ReadMessage(bufio.NewReader(strings.NewReader(wire)))
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	if got := m.Event(); got != "Newstate" {
		t.Errorf("Event = %q, want Newstate", got)
	}
}

func TestMessageRepeatedHeadersAndEncode(t *testing.T) {
	m := NewMessage("Action", "Originate", "Async", "true")
	m.Add("Variable", "LEAD_ID=7")
	m.Add("Variable", "CAMPAIGN_ID=3")

	if got := len(m.GetAll("Variable")); got != 2 {
		t.Fatalf("GetAll(Variable) = %d, want 2", got)
	}
	// Set replaces the first occurrence instead of duplicating it.
	m.Set("Async", "false")
	if got := m.Get("Async"); got != "false" {
		t.Errorf("Async = %q, want false", got)
	}
	wire := m.Encode()
	if !strings.HasSuffix(wire, "\r\n\r\n") {
		t.Errorf("encoded packet must end with a blank CRLF line, got %q", wire)
	}
	if !strings.Contains(wire, "Variable: LEAD_ID=7\r\n") {
		t.Errorf("encoded packet lost a header: %q", wire)
	}
}

func TestSplitHeader(t *testing.T) {
	tests := []struct {
		line  string
		key   string
		value string
		ok    bool
	}{
		{"Key: value", "Key", "value", true},
		{"Response: Success", "Response", "Success", true},
		{"Message: a:b:c", "Message", "a:b:c", true},
		{"Event:", "Event", "", true},
		{"no colon here", "", "", false},
		{": leading colon", "", "", false},
	}
	for _, tc := range tests {
		key, value, ok := splitHeader(tc.line)
		if ok != tc.ok || key != tc.key || value != tc.value {
			t.Errorf("splitHeader(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.line, key, value, ok, tc.key, tc.value, tc.ok)
		}
	}
}

func TestConfigAddrDefaults(t *testing.T) {
	cfg := Config{}
	cfg.applyDefaults()
	if got := cfg.Addr(); got != "127.0.0.1:5038" {
		t.Errorf("Addr() = %q, want 127.0.0.1:5038", got)
	}
	cfg = Config{Host: "pbx.local", Port: 5039}
	if got := cfg.Addr(); got != "pbx.local:5039" {
		t.Errorf("Addr() = %q, want pbx.local:5039", got)
	}
}
