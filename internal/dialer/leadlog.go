package dialer

import (
	"log/slog"

	"goivr/internal/store"
)

// leadStateMsg is the one message the console prints for a lead movement. The
// point of a single, stable message is that the operator can follow a campaign
// by scanning for "lead state" and sees nothing else: the AMI firehose is for
// --debug, not for the screen.
const leadStateMsg = "dialer: lead state"

// logLeadState records one persisted lead transition.
//
// Callers must invoke it *after* the SQLite write succeeded, never before: the
// screen then shows exactly the states the database holds, and a failed write
// can never be mistaken for a real transition. attrs are the context of the
// movement (uniqueid, channel, source, hangup_cause) and are appended verbatim
// so both the text and the JSON handler render the same fields.
func logLeadState(log *slog.Logger, leadID int64, phone string, state store.LeadState, attrs ...any) {
	if log == nil {
		return
	}
	args := make([]any, 0, 6+len(attrs))
	args = append(args, "lead_id", leadID, "phone", phone, "state", string(state))
	args = append(args, attrs...)
	log.Info(leadStateMsg, args...)
}
