// Package store owns every SQLite access performed by goivr: schema
// migrations, campaign/lead persistence, call logs and the durable webhook
// queue. It is the single source of truth for lead states, so the dialer and
// the AMI correlator never invent their own strings.
package store

// LeadState is the lifecycle of a single lead inside a campaign.
//
//	PENDING           -> never dialed (or reverted after a process restart)
//	DIALING           -> Originate queued in Asterisk, outcome unknown
//	RINGING/IN_CALL   -> transient, observed from AMI events
//	INTERESTED_1      -> the callee pressed "1"
//	ANSWERED_NO_DTMF  -> the callee answered but pressed nothing
//	NO_ANSWER, BUSY   -> terminal failures that are not interest
//	FAILED            -> originate rejected / channel never came up
type LeadState string

// Lead states. Terminal states are never retried by a later `goivr run`.
const (
	StatePending    LeadState = "PENDING"
	StateDialing    LeadState = "DIALING"
	StateRinging    LeadState = "RINGING"
	StateInCall     LeadState = "IN_CALL"
	StateInterested LeadState = "INTERESTED_1"
	StateAnswered   LeadState = "ANSWERED_NO_DTMF"
	StateNoAnswer   LeadState = "NO_ANSWER"
	StateBusy       LeadState = "BUSY"
	StateFailed     LeadState = "FAILED"
)

// TransientStates lists the states that cannot survive a process restart: an
// AMI channel is bound to the process that originated it, so on startup they
// are reverted to PENDING and the lead becomes eligible again.
var TransientStates = []LeadState{StateDialing, StateRinging, StateInCall}

// IsTerminal reports whether state ended the lead for good.
func (s LeadState) IsTerminal() bool {
	switch s {
	case StateInterested, StateAnswered, StateNoAnswer, StateBusy, StateFailed:
		return true
	}
	return false
}

// Valid reports whether s is one of the known states.
func (s LeadState) Valid() bool {
	if s == StatePending {
		return true
	}
	for _, t := range TransientStates {
		if s == t {
			return true
		}
	}
	return s.IsTerminal()
}

// Webhook lifecycle states for the durable outbox.
const (
	WebhookPending = "PENDING"
	WebhookSending = "SENDING"
	WebhookSent    = "SENT"
	WebhookDead    = "DEAD"
)
