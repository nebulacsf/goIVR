package ami

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Header is a single "Key: Value" pair of an AMI packet.
type Header struct {
	Key   string
	Value string
}

// Message is one AMI packet: either an action, an action response or an
// event. AMI header names are case-insensitive, so Get/Set always compare with
// strings.EqualFold and repeated keys (e.g. Variable: for every channel
// variable) are preserved in order.
type Message struct {
	headers []Header
}

// NewMessage builds a message from alternating key/value pairs.
func NewMessage(pairs ...string) *Message {
	m := &Message{}
	for i := 0; i+1 < len(pairs); i += 2 {
		m.Set(pairs[i], pairs[i+1])
	}
	return m
}

// Set replaces the first header named key, or appends it.
func (m *Message) Set(key, value string) {
	for i := range m.headers {
		if strings.EqualFold(m.headers[i].Key, key) {
			m.headers[i].Value = value
			return
		}
	}
	m.headers = append(m.headers, Header{Key: key, Value: value})
}

// Add appends a header without replacing duplicates (needed for repeated
// Variable: headers).
func (m *Message) Add(key, value string) {
	m.headers = append(m.headers, Header{Key: key, Value: value})
}

// Get returns the first value for key, or "".
func (m *Message) Get(key string) string {
	for _, h := range m.headers {
		if strings.EqualFold(h.Key, key) {
			return h.Value
		}
	}
	return ""
}

// Has reports whether the header exists, even with an empty value.
func (m *Message) Has(key string) bool {
	for _, h := range m.headers {
		if strings.EqualFold(h.Key, key) {
			return true
		}
	}
	return false
}

// GetAll returns every value stored under key, in wire order.
func (m *Message) GetAll(key string) []string {
	var out []string
	for _, h := range m.headers {
		if strings.EqualFold(h.Key, key) {
			out = append(out, h.Value)
		}
	}
	return out
}

// Header returns all headers in wire order.
func (m *Message) Header() []Header { return m.headers }

// Len returns the number of headers.
func (m *Message) Len() int { return len(m.headers) }

// Event returns the Event header (empty for responses). The synthetic
// connection events GoivrConnected / GoivrDisconnected are reported here too.
func (m *Message) Event() string { return m.Get("Event") }

// IsResponse reports whether the packet answers an action.
func (m *Message) IsResponse() bool { return m.Has("Response") }

// Encode serialises the message in AMI wire format: one "Key: Value" line per
// header, CRLF terminated, plus the empty line that closes the packet.
func (m *Message) Encode() string {
	var b strings.Builder
	for _, h := range m.headers {
		b.WriteString(h.Key)
		b.WriteString(": ")
		b.WriteString(h.Value)
		b.WriteString("\r\n")
	}
	b.WriteString("\r\n")
	return b.String()
}

// String is used in logs: a single line with the identifying headers.
func (m *Message) String() string {
	if ev := m.Event(); ev != "" {
		return fmt.Sprintf("event %s (%s)", ev, m.Get("Uniqueid"))
	}
	return fmt.Sprintf("response %s for action %s (%s)", m.Get("Response"), m.Get("ActionID"), m.Get("Message"))
}

// ErrMalformed signals a packet without any header line.
var ErrMalformed = errors.New("ami: malformed packet")

// ReadMessage reads exactly one AMI packet from r. Packets are terminated by
// an empty line, and the reader is tolerant about the line terminator: both
// "\r\n" (canonical AMI) and bare "\n" (some Asterisk builds and practically
// every hand-written test fixture) are accepted.
//
// TCP is a stream, so callers must keep the same bufio.Reader around: a packet
// may arrive split across reads and ReadMessage blocks until the terminator.
func ReadMessage(r *bufio.Reader) (*Message, error) {
	m := &Message{}
	started := false
	for {
		line, err := readLine(r)
		if err != nil {
			if errors.Is(err, io.EOF) && started && m.Len() > 0 {
				// Packet not terminated but the peer closed: surface what we
				// have instead of losing it.
				return m, nil
			}
			return nil, err
		}
		if line == "" {
			if !started {
				// Tolerate stray blank lines between packets.
				continue
			}
			return m, nil
		}
		key, value, ok := splitHeader(line)
		if !ok {
			// Ignore noise instead of failing the whole connection.
			continue
		}
		m.Add(key, value)
		started = true
	}
}

// readLine reads up to '\n' and strips the trailing "\r\n"/"\n".
func readLine(r *bufio.Reader) (string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		if len(line) > 0 {
			return strings.TrimRight(line, "\r\n"), nil
		}
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// splitHeader splits "Key: Value" at the first colon. Values may contain
// colons, spaces and empty strings.
func splitHeader(line string) (key, value string, ok bool) {
	idx := strings.IndexByte(line, ':')
	if idx <= 0 {
		return "", "", false
	}
	key = strings.TrimSpace(line[:idx])
	value = strings.TrimSpace(line[idx+1:])
	return key, value, true
}
