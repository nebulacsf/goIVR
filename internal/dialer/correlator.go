package dialer

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"time"

	"goivr/internal/ami"
	"goivr/internal/store"
)

// Variables the dialplan contract uses. They are set by goivr on Originate and
// echoed back by Asterisk through VarSet events, which is how a Uniqueid gets
// bound to a lead.
const (
	VarLeadID     = "LEAD_ID"
	VarCampaignID = "CAMPAIGN_ID"
	VarListID     = "LIST_ID"
	// VarMarkedOne is set by the dialplan with Set(MARCA_UNO=1) when the callee
	// presses 1. It is the redundant path for Asterisk builds where DTMFEnd is
	// not emitted to AMI listeners.
	VarMarkedOne = "MARCA_UNO"
)

// timeoutCause is stamped on the call log of a call the watchdog closed because
// no final AMI event ever arrived for it.
const timeoutCause = "goivr: call timeout, no final AMI event"

// callState is the in-memory state of one in-flight Originate. It lives only
// while the call is up: the durable truth is in SQLite.
type callState struct {
	leadID     int64
	campaignID int64
	listID     int64
	listName   string
	phone      string
	leadName   string
	actionID   string
	uniqueid   string

	startedAt time.Time

	answered bool
	interest bool
	// finished guards against double persistence: Hangup and a late
	// OriginateResponse can both close the same call.
	finished bool
	// originated is true once Asterisk accepted the action; if it never does and
	// the channel hangs up, the lead is FAILED.
	originated bool
	// responseReason is the raw OriginateResponse "Reason" field.
	responseReason string
}

// Correlator turns the AMI event firehose into lead state transitions.
//
// It keeps two indexes: ActionID -> call (so an Originate can be cleaned up even
// when no channel was created) and Uniqueid -> call (so DTMF/Hangup for a
// channel resolve to a lead). All access is serialised: AMI events are handled
// from a single goroutine, and the API calls from the dialer take the same lock.
type Correlator struct {
	st  *store.Store
	log *slog.Logger

	mu       sync.Mutex
	byAction map[string]*callState
	byUnique map[string]*callState

	// release is called exactly once per call, when its slot in the channel
	// semaphore can be freed. It is injected by the dialer.
	release func()
	// onInterested runs after the lead is marked and the webhook enqueued.
	onInterested func(phone string)
	// webhookURL is stamped on queued jobs. Empty means "no webhook
	// configured": the lead is still marked INTERESTED_1, but no job is
	// written, so the queue does not fill with undeliverable rows.
	webhookURL string
}

// NewCorrelator builds a correlator bound to a store.
func NewCorrelator(st *store.Store, log *slog.Logger) *Correlator {
	if log == nil {
		log = slog.Default()
	}
	return &Correlator{
		st:       st,
		log:      log,
		byAction: make(map[string]*callState),
		byUnique: make(map[string]*callState),
	}
}

// SetRelease installs the callback that frees a channel slot.
func (c *Correlator) SetRelease(fn func()) {
	c.mu.Lock()
	c.release = fn
	c.mu.Unlock()
}

// SetInterestedCallback installs a notification hook (metrics/logging).
func (c *Correlator) SetInterestedCallback(fn func(phone string)) {
	c.mu.Lock()
	c.onInterested = fn
	c.mu.Unlock()
}

// SetWebhookURL sets the destination stamped on queued webhook jobs.
func (c *Correlator) SetWebhookURL(url string) {
	c.mu.Lock()
	c.webhookURL = strings.TrimSpace(url)
	c.mu.Unlock()
}

// Register binds an ActionID to a lead *before* the Originate is written to the
// socket. Doing it first removes the race where VarSet/Hangup for the new
// channel arrives before Send has returned.
func (c *Correlator) Register(actionID string, lead store.Lead) {
	st := &callState{
		leadID:     lead.ID,
		campaignID: lead.CampaignID,
		listID:     lead.ListID,
		listName:   lead.ListName,
		phone:      lead.Phone,
		leadName:   lead.Name,
		actionID:   actionID,
		startedAt:  time.Now().UTC(),
	}
	c.mu.Lock()
	c.byAction[actionID] = st
	c.mu.Unlock()
}

// Cancel drops a registration whose Originate produced no channel (the write
// failed or Asterisk refused the action), so there is nothing to wait for.
//
// The channel slot is NOT released here: the dialer owns the semaphore and
// frees the slot itself on every path that aborts an Originate. Releasing from
// both places would free a slot that another call already owns, and it used to
// count calls as "completed" that were never marked.
func (c *Correlator) Cancel(actionID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	st, ok := c.byAction[actionID]
	if ok {
		delete(c.byAction, actionID)
		if st.uniqueid != "" {
			delete(c.byUnique, st.uniqueid)
		}
	}
	return ok
}

// ExpiredCall identifies a call the watchdog closed because Asterisk never sent
// its final event.
type ExpiredCall struct {
	LeadID   int64
	Phone    string
	Uniqueid string
}

// ExpireStale closes every call that has been waiting for a final event since
// before cutoff, and returns the ones it actually closed.
//
// Asterisk does not always emit the closing event (lost event, filtered
// subscription, correlator miss). Such a call would otherwise hold its channel
// slot until the process exits, silently shrinking --max-channels. Expiring a
// call always means an event was missed, so the caller logs each one.
func (c *Correlator) ExpireStale(cutoff time.Time) []ExpiredCall {
	c.mu.Lock()
	stale := make([]*callState, 0, len(c.byAction))
	for _, st := range c.byAction {
		if st.startedAt.Before(cutoff) {
			stale = append(stale, st)
		}
	}
	c.mu.Unlock()

	out := make([]ExpiredCall, 0, len(stale))
	for _, st := range stale {
		if !c.finish(st, store.StateFailed, "", timeoutCause) {
			// Another path closed it in the meantime; not a miss.
			continue
		}
		out = append(out, ExpiredCall{
			LeadID:   st.leadID,
			Phone:    st.phone,
			Uniqueid: st.uniqueid,
		})
	}
	return out
}

// InFlight returns how many calls are still awaiting a final state.
func (c *Correlator) InFlight() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.byAction)
}

// Active returns the leads of all calls awaiting a final state. Used at shutdown
// to persist whatever is left as FAILED instead of leaving rows transient.
func (c *Correlator) Active() []store.Lead {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]store.Lead, 0, len(c.byAction))
	for _, st := range c.byAction {
		out = append(out, store.Lead{ID: st.leadID, CampaignID: st.campaignID, ListID: st.listID,
			ListName: st.listName, Phone: st.phone, Name: st.leadName})
	}
	return out
}

// correlatorEvents lists exactly the events Handle understands, plus the two
// synthetic connection events the dialer needs to gate originating. The dialer
// subscribes with this list instead of the whole firehose: a busy Asterisk
// (Vicidial, queues, other trunks) emits far more events than goivr will ever
// use, and dragging them through the subscriber buffer only costs memory and
// CPU. It is declared next to the switch below on purpose, so adding a case
// forces a matching update here.
var correlatorEvents = []string{
	"Newchannel",
	"Newstate",
	"Up",
	"VarSet",
	"DTMFEnd",
	"DTMFBegin",
	"OriginateResponse",
	"Hangup",
	ami.EventConnected,
	ami.EventDisconnected,
}

// Handle consumes one AMI packet. Unknown events are ignored cheaply.
func (c *Correlator) Handle(ev *ami.Message) {
	switch ev.Event() {
	case "Newchannel":
		c.onNewChannel(ev)
	case "Newstate", "Up":
		c.onNewState(ev)
	case "VarSet":
		c.onVarSet(ev)
	case "DTMFEnd", "DTMFBegin":
		c.onDTMF(ev)
	case "OriginateResponse":
		c.onOriginateResponse(ev)
	case "Hangup":
		c.onHangup(ev)
	}
}

// onNewChannel links a freshly created channel through the LEAD_ID variable when
// Asterisk sends variables inline (some versions do), otherwise the mapping is
// completed by onVarSet.
func (c *Correlator) onNewChannel(ev *ami.Message) {
	c.log.Debug("ami: channel created",
		"uniqueid", ev.Get("Uniqueid"),
		"channel", ev.Get("Channel"),
		"context", ev.Get("Context"),
		"exten", ev.Get("Exten"))
	for _, v := range ev.GetAll("Variable") {
		key, val, ok := strings.Cut(v, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(key, VarLeadID) {
			c.log.Debug("ami: channel carries LEAD_ID", "lead_id", val)
		}
	}
}

// onNewState records that the channel was answered (Up) so a hangup can be
// classified as ANSWERED_NO_DTMF instead of NO_ANSWER.
func (c *Correlator) onNewState(ev *ami.Message) {
	uniqueid := ev.Get("Uniqueid")
	c.mu.Lock()
	st := c.byUnique[uniqueid]
	if st == nil && uniqueid == "" {
		st = c.byAction[ev.Get("ActionID")]
	}
	if st == nil {
		c.mu.Unlock()
		return
	}
	answered := strings.EqualFold(ev.Get("ChannelStateDesc"), "Up") || ev.Event() == "Up"
	// Asterisk may report the same answer twice (a Newstate with
	// ChannelStateDesc=Up and a separate Up event), so only the first one is
	// persisted and logged.
	firstAnswer := answered && !st.answered
	if answered {
		st.answered = true
	}
	// A lead that already pressed 1 is terminal in SQLite: MarkLeadProgress
	// would be a no-op there, and logging IN_CALL would show a state the
	// database does not hold (and flip back to INTERESTED_1 at hangup).
	terminal := st.interest
	leadID, phone := st.leadID, st.phone
	c.mu.Unlock()

	if !firstAnswer || terminal {
		return
	}
	if err := c.st.MarkLeadProgress(context.Background(), leadID, store.StateInCall, uniqueid); err != nil {
		return
	}
	logLeadState(c.log, leadID, phone, store.StateInCall, "uniqueid", uniqueid)
}

// onVarSet is the heart of the correlation: Asterisk emits VarSet for the
// variables we set on Originate, which binds Uniqueid to lead. It also carries
// the dialplan's MARCA_UNO=1 when the callee pressed 1.
func (c *Correlator) onVarSet(ev *ami.Message) {
	variable := ev.Get("Variable")
	value := ev.Get("Value")
	uniqueid := ev.Get("Uniqueid")

	// Variables set at Originate time arrive before the channel is known to us;
	// the ActionID is not present in VarSet, so the lookup is by Uniqueid and,
	// for the very first VarSet, by the lead inside the value itself.
	c.mu.Lock()
	st := c.byUnique[uniqueid]
	c.mu.Unlock()

	if strings.EqualFold(variable, VarLeadID) {
		leadID := parseLeadID(value)
		if leadID == 0 {
			return
		}
		c.bindUnique(uniqueid, leadID)
		return
	}

	if strings.EqualFold(variable, VarCampaignID) {
		c.log.Debug("ami: campaign variable seen", "uniqueid", uniqueid, "value", value)
		return
	}

	if strings.EqualFold(variable, VarListID) {
		c.log.Debug("ami: list variable seen", "uniqueid", uniqueid, "value", value)
		return
	}

	if !strings.EqualFold(variable, VarMarkedOne) || !isOne(value) {
		return
	}
	if st == nil {
		// VarSet for MARCA_UNO can race ahead of the LEAD_ID VarSet on the same
		// channel; the lead id is not in this packet, so fall back to the
		// channel name lookup performed at bind time.
		c.log.Debug("ami: MARCA_UNO before channel binding", "uniqueid", uniqueid)
		return
	}
	c.markInterested(st, uniqueid, "varset")
}

// bindUnique attaches a Uniqueid to a registered call. The lead id is known from
// the variable value, so no ActionID is required.
func (c *Correlator) bindUnique(uniqueid string, leadID int64) {
	if uniqueid == "" {
		return
	}
	c.mu.Lock()
	if _, ok := c.byUnique[uniqueid]; ok {
		c.mu.Unlock()
		return
	}
	var st *callState
	for _, cand := range c.byAction {
		if cand.leadID == leadID {
			st = cand
			break
		}
	}
	if st == nil {
		c.mu.Unlock()
		return
	}
	st.uniqueid = uniqueid
	c.byUnique[uniqueid] = st
	phone := st.phone
	c.mu.Unlock()

	// The channel now exists in Asterisk and is bound to the lead: this is the
	// first proof the Originate turned into a real call.
	if err := c.st.MarkLeadProgress(context.Background(), leadID, store.StateRinging, uniqueid); err != nil {
		return
	}
	logLeadState(c.log, leadID, phone, store.StateRinging, "uniqueid", uniqueid)
}

// onDTMF detects the "1" through the DTMF stream.
func (c *Correlator) onDTMF(ev *ami.Message) {
	if ev.Event() != "DTMFEnd" || !isOne(ev.Get("Digit")) {
		return
	}
	uniqueid := ev.Get("Uniqueid")
	c.mu.Lock()
	st := c.byUnique[uniqueid]
	c.mu.Unlock()
	if st == nil {
		return
	}
	c.markInterested(st, uniqueid, "dtmf")
}

// markInterested flips the lead, then enqueues the webhook. Order matters:
// persisting the state first means a crash between the two steps leaves a lead
// marked INTERESTED_1 with a missing job, which is recoverable from the DB,
// whereas the reverse order would lose the lead entirely.
func (c *Correlator) markInterested(st *callState, uniqueid, source string) {
	c.mu.Lock()
	if st.interest {
		c.mu.Unlock()
		return
	}
	st.interest = true
	leadID, campaignID, phone := st.leadID, st.campaignID, st.phone
	listID, listName := st.listID, st.listName
	onInterested, webhookURL := c.onInterested, c.webhookURL
	c.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := c.st.MarkLeadInterested(ctx, leadID, uniqueid); err != nil {
		c.log.Error("dialer: could not mark lead interested", "lead_id", leadID, "err", err)
		return
	}
	if webhookURL != "" {
		payload := webhookPayload(leadID, campaignID, listID, listName, phone, string(store.StateInterested))
		if _, err := c.st.EnqueueWebhook(ctx, leadID, campaignID, listID, listName, phone, webhookURL, payload); err != nil {
			// The lead is already marked, so this is logged loudly but does not
			// change the call outcome.
			c.log.Error("dialer: could not enqueue webhook", "lead_id", leadID, "err", err)
		}
	}
	c.log.Info("dialer: lead pressed 1", "lead_id", leadID, "phone", phone, "source", source)
	if onInterested != nil {
		onInterested(phone)
	}
}

// onOriginateResponse classifies an immediate rejection (busy, congestion,
// no answer when Asterisk answers synchronously) and records the Reason for the
// later Hangup classification.
func (c *Correlator) onOriginateResponse(ev *ami.Message) {
	actionID := ev.Get("ActionID")
	uniqueid := ev.Get("Uniqueid")
	response := ev.Get("Response")
	reason := ev.Get("Reason")

	c.mu.Lock()
	st := c.byAction[actionID]
	if st == nil && uniqueid != "" {
		st = c.byUnique[uniqueid]
	}
	if st == nil {
		c.mu.Unlock()
		return
	}
	if uniqueid != "" && st.uniqueid == "" {
		st.uniqueid = uniqueid
		c.byUnique[uniqueid] = st
	}
	st.responseReason = reason
	accepted := strings.EqualFold(response, "Success")
	st.originated = accepted
	c.mu.Unlock()

	if accepted {
		return
	}
	// A rejected Originate has no channel and therefore no Hangup: this is the
	// only chance to persist the outcome.
	state := classifyReject(reason)
	c.finish(st, state, "", reason)
}

// onHangup closes a call. Asterisk sends Hangup for soft-hangup and channel
// destruction; the Cause/Cause-txt headers classify the failure.
func (c *Correlator) onHangup(ev *ami.Message) {
	uniqueid := ev.Get("Uniqueid")
	cause := ev.Get("Cause")
	causeTxt := ev.Get("Cause-txt")

	c.mu.Lock()
	st := c.byUnique[uniqueid]
	c.mu.Unlock()
	if st == nil {
		// The channel was never bound to a lead, so this Hangup cannot close
		// anything: the usual cause is a lost LEAD_ID VarSet (event filtered or
		// dropped), and the call will only end via the watchdog. Debug, not
		// Warn: Hangup arrives for every channel of the switch, and a shared
		// Asterisk (Vicidial, queues, other trunks) hangs up hundreds of
		// channels goivr never owned, so warning here is background noise. A
		// call of ours that loses its binding is reported by the watchdog,
		// which does name a lead.
		c.log.Debug("ami: Hangup for an unbound channel, no lead to update",
			"uniqueid", uniqueid,
			"channel", ev.Get("Channel"),
			"cause", cause,
			"cause_txt", causeTxt)
		return
	}

	c.mu.Lock()
	answered, interest, originated, reason := st.answered, st.interest, st.originated, st.responseReason
	c.mu.Unlock()

	var final store.LeadState
	switch {
	case interest:
		final = store.StateInterested
	case answered:
		final = store.StateAnswered
	case strings.TrimSpace(reason) != "" && !originated:
		final = classifyReject(reason)
	case cause == "17" || strings.EqualFold(causeTxt, "User busy"):
		final = store.StateBusy
	case cause == "19" || strings.EqualFold(causeTxt, "No answer"):
		final = store.StateNoAnswer
	case cause == "21" || strings.EqualFold(causeTxt, "Call rejected"):
		final = store.StateFailed
	case !originated:
		final = store.StateFailed
	default:
		// Channel came up but never reported an answered state: the callee
		// never picked up.
		final = store.StateNoAnswer
	}
	c.finish(st, final, uniqueid, causeTxt)
}

// finish persists the terminal state exactly once, writes the call log and frees
// the channel slot. It reports whether this caller was the one that closed the
// call, so concurrent closers never persist twice.
func (c *Correlator) finish(st *callState, final store.LeadState, uniqueid, hangupCause string) bool {
	c.mu.Lock()
	if st.finished {
		c.mu.Unlock()
		return false
	}
	st.finished = true
	if uniqueid == "" {
		uniqueid = st.uniqueid
	}
	leadID, campaignID, actionID, interest := st.leadID, st.campaignID, st.actionID, st.interest
	phone, leadName := st.phone, st.leadName
	listID := st.listID
	if st.uniqueid != "" {
		delete(c.byUnique, st.uniqueid)
	}
	if uniqueid != "" {
		delete(c.byUnique, uniqueid)
	}
	delete(c.byAction, actionID)
	release := c.release
	c.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := c.st.CompleteLead(ctx, leadID, final, uniqueid, interest); err != nil {
		c.log.Error("dialer: could not persist final state", "lead_id", leadID, "state", final, "err", err)
	} else {
		// Same place the state becomes durable, so every closing path (Hangup,
		// rejected Originate, watchdog, FinishAll) reports the lead exactly once.
		attrs := []any{"uniqueid", uniqueid}
		if hangupCause != "" {
			attrs = append(attrs, "hangup_cause", hangupCause)
		}
		logLeadState(c.log, leadID, phone, final, attrs...)
	}
	entry := store.CallLog{
		CampaignID:  campaignID,
		ListID:      listID,
		LeadID:      leadID,
		Phone:       phone,
		Name:        leadName,
		ActionID:    actionID,
		Uniqueid:    uniqueid,
		Outcome:     string(final),
		HangupCause: hangupCause,
		StartedAt:   st.startedAt,
		FinishedAt:  time.Now().UTC(),
	}
	if err := c.st.InsertCallLog(ctx, entry); err != nil {
		c.log.Error("dialer: could not write call log", "lead_id", leadID, "err", err)
	}
	if release != nil {
		release()
	}
	return true
}

// FinishAll persists every still-open call as FAILED. Used on shutdown after the
// drain deadline so the next run does not find rows stuck in IN_CALL.
func (c *Correlator) FinishAll(reason string) {
	c.mu.Lock()
	open := make([]*callState, 0, len(c.byAction))
	for _, st := range c.byAction {
		open = append(open, st)
	}
	c.mu.Unlock()
	for _, st := range open {
		c.finish(st, store.StateFailed, "", reason)
	}
}

// classifyReject maps an OriginateResponse Reason to a lead state.
func classifyReject(reason string) store.LeadState {
	fields := strings.Fields(strings.ToUpper(reason))
	for _, f := range fields {
		switch f {
		case "BUSY":
			return store.StateBusy
		case "CONGESTION":
			return store.StateFailed
		case "NOANSWER", "NO-ANSWER":
			return store.StateNoAnswer
		}
	}
	switch {
	case strings.Contains(strings.ToUpper(reason), "BUSY"):
		return store.StateBusy
	case strings.Contains(strings.ToUpper(reason), "NO ANSWER"),
		strings.Contains(strings.ToUpper(reason), "NOANSWER"):
		return store.StateNoAnswer
	case reason == "":
		return store.StateFailed
	}
	return store.StateFailed
}

func isOne(v string) bool {
	v = strings.TrimSpace(v)
	return v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
}

func parseLeadID(v string) int64 {
	var id int64
	for _, r := range strings.TrimSpace(v) {
		if r < '0' || r > '9' {
			return 0
		}
		id = id*10 + int64(r-'0')
	}
	return id
}

// webhookPayload builds the JSON body posted for an interested lead. list_id and
// list_name are additive fields: consumers that only read campaign_id/phone keep
// working, and the list identifies which daily upload produced the lead.
func webhookPayload(leadID, campaignID, listID int64, listName, phone, state string) string {
	body := map[string]any{
		"lead_id":     leadID,
		"campaign_id": campaignID,
		"list_id":     listID,
		"list_name":   listName,
		"phone":       phone,
		"state":       state,
		"timestamp":   time.Now().UTC().Format(time.RFC3339),
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return "{}"
	}
	return string(raw)
}
