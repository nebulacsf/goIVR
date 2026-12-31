package tui

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/table"
	tea "github.com/charmbracelet/bubbletea"

	"goivr/internal/store"
)

// overviewData is one refresh of the Overview tab: everything `goivr status
// --watch` shows, read with the same store calls that command uses, plus the
// derived values the view needs so it stays a pure function of the data.
type overviewData struct {
	campaign *store.Campaign
	stats    store.Stats
	runs     []store.RunState
	fresh    int
	rate     store.CallRate
	causes   []store.HangupCauseStat
	hooksP   int
	hooksD   int
	lists    []store.ListSummary
	taken    time.Time

	// finalized is Total - Pending - InProgress; answered is the subset the
	// callee actually picked up (the denominator of the conversion ratio).
	finalized int
	answered  int

	// cap is the channel ceiling to compare live calls against: the running
	// semaphore when a heartbeat exists, the stored value otherwise.
	cap int

	// observed and finalizedPerSec come from the delta between two refreshes,
	// computed on the event loop; both are unset on the first one.
	observed         float64
	observedSet      bool
	finalizedPerSec  float64
	finalizedRateSet bool

	// eta is the remaining time at the current finalization rate.
	eta    time.Duration
	etaSet bool

	// winStats is the outcome breakdown of the call_logs started inside the
	// selected window. It is separate from stats (the current queue) because
	// only call_logs carries a timestamp: the WINDOW block is the historical
	// report, the pipeline above it is the live queue.
	winStats store.CallWindowStats

	// warnings lists the situations where the counters misrepresent the real
	// concurrency (dead heartbeats, several runs, live calls over the cap, a
	// stored max-channels the live process does not use).
	warnings []string
}

// overviewSample is the pair of counters one refresh read, kept so the next
// refresh can derive the observed CPS and the finalization rate from their
// delta. It holds no presentation state, only what the arithmetic needs.
type overviewSample struct {
	at         time.Time
	originated int
	finalized  int
}

// overviewResult bundles a refresh with the sample the next one diffs against.
// force records that the operator asked for a read that bypasses the aggregate
// caches, so the two aggregates the core triggers know to recompute themselves.
type overviewResult struct {
	data   overviewData
	sample overviewSample
	force  bool
}

// overviewIdentity is phase 1 of an Overview refresh: the campaign row, the
// live heartbeats and the call_logs watermark, which is everything needed to
// paint the header, the channel bar and the warnings. It runs no aggregate over
// `leads` or `call_logs`, so it answers in milliseconds even on a database with
// hundreds of thousands of rows; the counters arrive later as an overviewResult.
type overviewIdentity struct {
	campaign  *store.Campaign
	runs      []store.RunState
	fresh     int
	cap       int
	watermark int64
}

// leadsData is one refresh of the Leads tab.
type leadsData struct {
	rows []store.LeadRow
}

// callsData is one refresh of the Calls tab.
type callsData struct {
	rows []store.CallLogRow
}

// runsData is one refresh of the Runs tab: the durable execution history of
// this campaign, the same rows `goivr runs --campaign` prints.
type runsData struct {
	rows []store.Run
}

// campaignData is the Config tab's read: the stored campaign row plus its
// active list count, which is the one thing that decides whether `run` can
// start at all.
type campaignData struct {
	campaign *store.Campaign
	active   []store.List
}

// tabs of the campaign screen. The order is the order of the strip and the
// index used everywhere.
const (
	tabOverview = iota
	tabLists
	tabLeads
	tabCalls
	tabRuns
	tabConfig
)

var campaignTabNames = []string{"Overview", "Lists", "Leads", "Calls", "Runs", "Config"}

// overviewSamplesKept is how many refreshes the sparkline ring keeps: with the
// 2 s ticker that is ~80 s of trend in memory and nothing anywhere else.
const overviewSamplesKept = 40

// campaignPanel is everything about one campaign: its live counters, its
// lists, its leads, its call log and its stored configuration. It is where the
// daily work happens (import a list, retire the old ones, watch the run).
type campaignPanel struct {
	name string

	tab int

	overview overviewData
	// identityLoaded is true once phase 1 of the Overview has answered with the
	// campaign row and the heartbeats: from then on the screen can paint its
	// header and bars, and the refresh emits the counters (phase 2) instead of
	// asking for the identity again.
	identityLoaded bool
	// watermark is the call_logs MAX(id) last seen. It is part of the cache key
	// of every aggregate of this screen: if no call was logged since the last
	// read, recomputing them would return exactly the same numbers.
	watermark int64
	// overviewPrev and the fields below only ever move on the event loop.
	overviewPrev *overviewSample
	// samples is the in-memory ring of the last refreshes behind the Overview
	// sparklines: observed CPS and finalized/s per tick, oldest first. It is
	// presentation-only state, never persisted and never read by a query.
	samples []overviewSample
	// overviewTop is the first visible line of the Overview dashboard: the
	// panel is taller than a 24-row terminal, so it scrolls like the run log.
	overviewTop int
	// The hangup-cause ranking is an aggregate over the whole call_logs table,
	// so it is cached with the same rule `status --watch` uses: it is asked
	// again only when the failure counter moves or causesCacheTTL has passed.
	// causesAt/causesFailed/causesInit belong to the goroutine that read them
	// only as a snapshot of the last successful read; they are written and read
	// inside loadOverview, which is serialised by the single refresh in flight.
	causes       []store.HangupCauseStat
	causesAt     time.Time
	causesFailed int
	// causesWindow is the identity of the window the cached ranking was read
	// for: changing the selector has to miss the cache, or the ranking of the
	// previous range would be painted under the new label until the TTL expires.
	causesWindow string
	causesInit   bool

	// The LISTS block is the other aggregate of the screen: ListRows walks the
	// leads of the campaign and counts the call_logs of each list, so it is
	// reused for listsCacheTTL and re-read when the lead counter moved (an
	// import or a delete is exactly what changes the number of rows).
	listsRows  []store.ListSummary
	listsAt    time.Time
	listsTotal int
	listsInit  bool
	// listsWindow is the window identity the cached list rows were read for,
	// for the same reason as causesWindow.
	listsWindow string

	// coreLoaded is true once the Overview has painted the numbers of its core
	// read (the live queue, the rate, the window and the webhook depth). Until
	// then the numeric blocks say "…" instead of a zero nobody read.
	coreLoaded bool
	// listsPainted and causesPainted record that the two heavy aggregates of the
	// Overview have answered at least once, so the blocks that depend on them
	// distinguish "not read yet" (…) from "read and empty".
	listsPainted  bool
	causesPainted bool

	// The Lists tab has the same two phases as the root screen. listsHeadersInit
	// records that the identity of every list - one row per list, no aggregate at
	// all - has been painted, and it is what the table is drawn from in
	// milliseconds; the counters are a LEFT JOIN over every lead of the campaign
	// plus a call_logs count per list, so they travel as their own message and are
	// cached for listsCacheTTL.
	listsHeadersInit bool
	tabListsAt       time.Time
	tabListsWindow   string
	tabListsInit     bool

	// flight holds the dataMsg key of every read this panel has emitted and not
	// yet received. The tick fires every two seconds and a slow read takes
	// longer than that, so without this guard three sequences of six queries
	// would overlap on the four connections of the pool and expire by
	// congestion rather than by cost. It only ever moves on the event loop.
	flight map[string]bool

	lists    tableView
	listCols []table.Column

	leads     tableView
	leadCols  []table.Column
	leadState string
	leadPhone string
	leadList  string
	leadLimit int

	calls       tableView
	callCols    []table.Column
	callOutcome string
	callPhone   string
	callLimit   int

	// runs is the execution history of this campaign. It reads the same rows
	// `goivr runs --campaign` prints, so the tab and the command agree.
	runs     tableView
	runCols  []table.Column
	runRows  []store.Run
	runState string
	runLimit int

	config campaignData
}

func newCampaignPanel(name string) *campaignPanel {
	listCols := columns(
		"ID", 5,
		"LIST", 20,
		"STATUS", 9,
		"LEADS", 7,
		"PEND", 7,
		"DIAL", 5,
		"RINGING", 7,
		"INCALL", 6,
		"1", 5,
		"ANSWER", 7,
		"FAIL", 6,
		"CALLS", 7,
		"CREATED", 19,
		"SOURCE", 16,
	)
	leadCols := columns(
		"ID", 7,
		"PHONE", 16,
		"NAME", 20,
		"STATE", 16,
		"TRY", 4,
		"LIST", 18,
		"UPDATED", 19,
	)
	callCols := columns(
		"ID", 7,
		"STARTED", 19,
		"DUR", 6,
		"OUTCOME", 20,
		"CAUSE", 8,
		"PHONE", 16,
		"NAME", 18,
		"LIST", 16,
	)
	runCols := columns(
		"ID", 6,
		"STATUS", 10,
		"STARTED", 19,
		"DUR", 8,
		"ORIG", 7,
		"1", 6,
		"DONE", 7,
		"PID", 7,
		"REASON", 30,
	)
	p := &campaignPanel{
		name:      name,
		listCols:  listCols,
		leadCols:  leadCols,
		callCols:  callCols,
		runCols:   runCols,
		leadLimit: 50,
		callLimit: 100,
		runLimit:  50,
	}
	p.lists = newTableView(listCols, "this campaign has no lists yet: press i to import a CSV into one, or n to create an empty list")
	p.leads = newTableView(leadCols, "no leads match the current filters: press f to clear them")
	p.calls = newTableView(callCols, "no calls logged for the current filters")
	p.runs = newTableView(runCols, "no executions recorded yet: each `goivr run` writes one row here")
	return p
}

func (p *campaignPanel) title(*Model) string { return "campaign " + p.name }

// tabKey is the dataMsg key of the active tab. It is also the key of the
// single-flight guard, so the panel can hold at most one read in flight per
// tab and a slow query of the tab the operator left can never block the one
// they are looking at.
func (p *campaignPanel) tabKey() string {
	switch p.tab {
	case tabLists:
		return "campaign-lists-headers"
	case tabLeads:
		return "campaign-leads"
	case tabCalls:
		return "campaign-calls"
	case tabRuns:
		return "campaign-runs"
	case tabConfig:
		return "campaign-config"
	default:
		return "campaign-overview-core"
	}
}

// arm marks the read of a tab as in flight and reports whether it may be
// emitted: a key already flying is refused. It runs on the event loop, which is
// what makes the guard race-free.
func (p *campaignPanel) arm(key string) bool {
	if p.flight == nil {
		p.flight = map[string]bool{}
	}
	if p.flight[key] {
		return false
	}
	p.flight[key] = true
	return true
}

// reading reports whether a read of the active tab is in flight: the status bar
// shows it so a slow database reads as a slow screen, not as a stuck one.
func (p *campaignPanel) reading() bool {
	if p.flight[p.tabKey()] {
		return true
	}
	// The Overview and the Lists tab are the two tabs whose refresh has phases of
	// its own, so the status bar must report every one of them: a slow database
	// there is what the operator would otherwise read as a frozen screen.
	switch p.tab {
	case tabOverview:
		return p.flight["campaign-identity"] || p.flight["campaign-overview-core"] ||
			p.flight["campaign-overview-lists"] || p.flight["campaign-overview-causes"]
	case tabLists:
		return p.flight["campaign-lists-headers"]
	}
	return false
}

// invalidateRows drops the cached aggregates of the campaign screen, so the
// next refresh reads them again after a bridged command changed the data. The
// identities are cheap enough to keep: they are re-read on every tick anyway.
func (p *campaignPanel) invalidateRows() {
	p.listsInit = false
	p.listsAt = time.Time{}
	p.causesInit = false
	p.causesAt = time.Time{}
	p.tabListsInit = false
	p.tabListsAt = time.Time{}
	// The identity of the Lists tab is dropped too: a command that just ran may
	// have created or removed a list, and a header read is one scan of `lists`,
	// so it costs nothing to ask again.
	p.listsHeadersInit = false
}

// ownsDataKey claims every read of this screen, including both phases of the
// Overview and of the Lists tab. A list delete launched from this screen pushes
// a result panel on top of it while the fresh reads it just asked for are still
// running; without this the answers would be delivered to that result panel and
// dropped there, leaving the flight guards of this screen armed and the screen
// frozen.
func (p *campaignPanel) ownsDataKey(key string) bool {
	switch key {
	case "campaign-identity", "campaign-overview",
		"campaign-overview-core", "campaign-overview-lists", "campaign-overview-causes",
		"campaign-lists", "campaign-lists-headers", "campaign-lists-rows",
		"campaign-leads", "campaign-calls", "campaign-runs", "campaign-config":
		return true
	}
	return false
}

// resetFlight drops every in-flight guard of this screen, which is what makes a
// hard refresh able to re-read a tab whose answer never arrived.
func (p *campaignPanel) resetFlight() { p.flight = map[string]bool{} }

func (p *campaignPanel) init(m *Model) tea.Cmd {
	m.activeCampaign = p.name
	return p.refresh(m)
}

func (p *campaignPanel) help(*Model) screenKeys { return p.helpForTab() }

// helpForTab builds the help of the tab that is on screen: each tab honours a
// different subset of the keymap, and the footer must not promise a key that
// would do nothing here.
func (p *campaignPanel) helpForTab() screenKeys {
	b := newBindings()
	switch p.tab {
	case tabLists:
		return hints(
			group(b.Pause, b.Activate, b.Archive, b.Delete, b.AllBut, b.NewItem, b.Import),
			group(b.Tab, b.Window, b.Up, b.Down, b.Refresh, b.HardRefresh, b.Back, b.Help, b.Quit),
		)
	case tabLeads:
		return hints(
			group(b.SetState, b.Reset, b.Enter, b.Filter),
			group(b.Tab, b.Up, b.Down, b.Refresh, b.HardRefresh, b.Back, b.Help, b.Quit),
		)
	case tabCalls:
		return hints(
			group(b.Enter, b.Window),
			group(b.Tab, b.Up, b.Down, b.Refresh, b.HardRefresh, b.Back, b.Help, b.Quit),
		)
	case tabRuns:
		return hints(
			group(b.Stop, b.Enter, b.Filter, b.Window),
			group(b.Tab, b.Up, b.Down, b.Refresh, b.HardRefresh, b.Back, b.Help, b.Quit),
		)
	case tabConfig:
		return hints(
			group(b.Setup, b.Enter),
			group(b.Tab, b.Refresh, b.HardRefresh, b.Back, b.Help, b.Quit),
		)
	default:
		return hints(
			group(b.Run, b.Stop, b.Import, b.Window),
			group(b.Tab, b.Up, b.Down, key.NewBinding(key.WithKeys("pgup", "pgdown"), key.WithHelp("pgup/pgdn", "page")),
				b.Refresh, b.HardRefresh, b.Back, b.Help, b.Quit),
		)
	}
}

// refresh loads only the active tab: the leads and calls queries are the
// expensive ones and there is no point running them while the operator is
// looking at the counters.
func (p *campaignPanel) refresh(m *Model) tea.Cmd { return p.refreshForce(m, false) }

// refreshOverview is the Overview read, split in phases with very different
// costs so the screen never waits for a whole aggregate to show the campaign.
//
// Phase 1 is campaign-identity: the campaign row, the live heartbeats and the
// call_logs watermark - no aggregate at all, so the header, the channel bar and
// the warnings paint in milliseconds. It runs once, because from then on the
// core of every tick carries the heartbeats too.
// Phase 2 is campaign-overview-core: the live queue, the rate, the window
// breakdown and the webhook depth - the numbers without the two heavy
// aggregates.
// Phase 3 is two independent reads, campaign-overview-lists and
// campaign-overview-causes, emitted by the core's answer; each one fills its own
// block, so a slow cause ranking no longer holds back the rate or the queue, and
// each keeps its own cache and its own single-flight guard.
func (p *campaignPanel) refreshOverview(m *Model, force bool) tea.Cmd {
	if !p.identityLoaded {
		if !p.arm("campaign-identity") {
			return nil
		}
		return fetch("campaign-identity", func(ctx context.Context) (overviewIdentity, error) {
			return p.loadIdentity(ctx, m)
		})
	}
	if !p.arm("campaign-overview-core") {
		return nil
	}
	return fetch("campaign-overview-core", func(ctx context.Context) (overviewResult, error) {
		res, err := p.loadOverviewCore(ctx, m)
		res.force = force
		return res, err
	})
}

// aggregateCmd emits one of the two heavy aggregates of the Overview under its
// own key and its own single-flight guard. Only the guard and the painted state
// are read here, on the event loop; the cache (TTL + watermark + lead count) is
// consulted inside the read itself, which is where the cached counters already
// live, so no cache field is touched by two goroutines at once.
func (p *campaignPanel) aggregateCmd(m *Model, key string, force bool) tea.Cmd {
	camp := p.overview.campaign
	if camp == nil || !p.arm(key) {
		return nil
	}
	now := time.Now().UTC()
	win := m.window.resolve(now)
	id, wm := camp.ID, p.watermark
	switch key {
	case "campaign-overview-lists":
		total := p.overview.stats.Total
		return fetch(key, func(ctx context.Context) ([]store.ListSummary, error) {
			return p.loadLists(ctx, m, id, total, now, force, wm), nil
		})
	default:
		windowTotal := p.overview.winStats.Total
		return fetch(key, func(ctx context.Context) ([]store.HangupCauseStat, error) {
			return p.loadCauses(ctx, m, id, windowTotal, win, now, force, wm), nil
		})
	}
}

// refreshLists is the Lists tab read, split in the same two phases as the root
// screen: campaign-lists-headers is one row per list and no aggregate at all, so
// the identities (name, status, created, source) paint in milliseconds, and
// campaign-lists-rows is the per-list aggregate - a LEFT JOIN over every lead of
// the campaign plus a call_logs count per list - which arrives as its own
// message and is cached for listsCacheTTL.
func (p *campaignPanel) refreshLists(m *Model, force bool) tea.Cmd {
	var cmds []tea.Cmd
	if !p.listsHeadersInit {
		if !p.arm("campaign-lists-headers") {
			return nil
		}
		// While nothing has been painted yet the table shows "loading…" instead
		// of the empty-state message, which would tell the operator the campaign
		// has no lists on a campaign that simply has not answered.
		p.lists.setLoading(p.lists.rowCount() == 0)
		cmds = append(cmds, fetch("campaign-lists-headers", func(ctx context.Context) ([]store.List, error) {
			c, err := m.deps.Store.CampaignByName(ctx, p.name)
			if err != nil {
				return nil, err
			}
			return m.deps.Store.ListHeaders(ctx, c.ID)
		}))
	}
	win := m.window.resolve(time.Now())
	winKey := win.SinceStamp() + "|" + win.UntilStamp()
	if force || !p.tabListsInit || p.tabListsWindow != winKey || time.Since(p.tabListsAt) >= listsCacheTTL {
		if p.arm("campaign-lists-rows") {
			// A second fetch on the last tick is refused by the guard above, so a
			// heavy aggregate can never be asked twice at once.
			p.tabListsWindow = winKey
			cmds = append(cmds, fetch("campaign-lists-rows", func(ctx context.Context) ([]store.ListSummary, error) {
				c, err := m.deps.Store.CampaignByName(ctx, p.name)
				if err != nil {
					return nil, err
				}
				return m.deps.Store.ListRowsWindow(ctx, c.ID, m.window.resolve(time.Now()))
			}))
		}
	}
	return tea.Batch(cmds...)
}

func (p *campaignPanel) refreshForce(m *Model, force bool) tea.Cmd {
	switch p.tab {
	case tabOverview:
		return p.refreshOverview(m, force)
	case tabLists:
		return p.refreshLists(m, force)
	}
	key := p.tabKey()
	if !p.arm(key) {
		return nil
	}
	switch p.tab {
	case tabLeads:
		return fetch(key, func(ctx context.Context) (leadsData, error) {
			c, err := m.deps.Store.CampaignByName(ctx, p.name)
			if err != nil {
				return leadsData{}, err
			}
			f := store.LeadFilter{CampaignID: c.ID, Phone: p.leadPhone, Limit: p.leadLimit}
			if p.leadState != "" {
				for _, part := range splitList(p.leadState) {
					st := store.LeadState(strings.ToUpper(part))
					if st.Valid() {
						f.States = append(f.States, st)
					}
				}
			}
			if p.leadList != "" {
				l, err := m.deps.Store.ResolveList(ctx, c.ID, p.leadList)
				if err != nil {
					return leadsData{}, err
				}
				f.ListID = l.ID
			}
			rows, err := m.deps.Store.ListLeads(ctx, f)
			return leadsData{rows: rows}, err
		})
	case tabCalls:
		return fetch(key, func(ctx context.Context) (callsData, error) {
			c, err := m.deps.Store.CampaignByName(ctx, p.name)
			if err != nil {
				return callsData{}, err
			}
			// The window selector is the only time bound of this tab: the two
			// bounds it resolves to travel as full UTC timestamps, so the store
			// compares them literally and never reinterprets a bare day.
			w := m.window.resolve(time.Now())
			rows, err := m.deps.Store.ListCallLogs(ctx, store.CallLogFilter{
				CampaignID: c.ID,
				Phone:      p.callPhone,
				Outcome:    p.callOutcome,
				Since:      w.SinceStamp(),
				Until:      w.UntilStamp(),
				Limit:      p.callLimit,
			})
			return callsData{rows: rows}, err
		})
	case tabRuns:
		return fetch(key, func(ctx context.Context) (runsData, error) {
			c, err := m.deps.Store.CampaignByName(ctx, p.name)
			if err != nil {
				return runsData{}, err
			}
			f := store.RunFilter{CampaignID: c.ID, Limit: p.runLimit, Window: m.window.resolve(time.Now())}
			if p.runState != "" {
				f.Status = store.RunStatus(strings.ToUpper(strings.TrimSpace(p.runState)))
			}
			rows, err := m.deps.Store.ListRuns(ctx, f, time.Now().UTC(), m.deps.HeartbeatTTL)
			return runsData{rows: rows}, err
		})
	default:
		return fetch(key, func(ctx context.Context) (campaignData, error) {
			c, err := m.deps.Store.CampaignByName(ctx, p.name)
			if err != nil {
				return campaignData{}, err
			}
			active, err := m.deps.Store.ActiveLists(ctx, c.ID)
			return campaignData{campaign: c, active: active}, err
		})
	}
}

// loadIdentity is phase 1 of the Overview: the campaign row, its live
// heartbeats and the call_logs watermark. It runs no aggregate at all, so the
// screen has its header, channel bar and warnings in milliseconds; the counters
// come from loadOverview right after.
func (p *campaignPanel) loadIdentity(ctx context.Context, m *Model) (overviewIdentity, error) {
	c, err := read(ctx, func(ctx context.Context) (*store.Campaign, error) {
		return m.deps.Store.CampaignByName(ctx, p.name)
	})
	if err != nil {
		return overviewIdentity{}, err
	}
	now := time.Now().UTC()
	runs, err := read(ctx, func(ctx context.Context) ([]store.RunState, error) {
		return m.deps.Store.ListRunStates(ctx, c.ID)
	})
	if err != nil {
		return overviewIdentity{}, err
	}
	wm, err := read(ctx, func(ctx context.Context) (int64, error) {
		return m.deps.Store.CallLogWatermark(ctx)
	})
	if err != nil {
		return overviewIdentity{}, err
	}
	fresh, cap := 0, c.MaxChannels
	for _, r := range runs {
		if now.Sub(r.HeartbeatAt) > m.deps.HeartbeatTTL {
			continue
		}
		fresh++
		// The process reports the semaphore it is really using; the stored row
		// may already have been edited, and that gap is one of the warnings.
		if r.MaxChannels > 0 {
			cap = r.MaxChannels
		}
	}
	return overviewIdentity{campaign: c, runs: runs, fresh: fresh, cap: cap, watermark: wm}, nil
}

// loadOverview reads every counter the Overview tab prints. It mirrors the
// collect closure of `status`: same store calls, same window, so the TUI and
// the CLI cannot show different numbers for the same moment. It returns the
// sample the next refresh diffs against, and does not compute the delta
// itself: that happens on the event loop, where the previous sample lives.
//
// Every store call goes through read, so each one carries its own deadline:
// the six queries of a refresh no longer share a single budget, which is what
// used to expire the whole sequence as soon as one of them was slow.
//
// watermark is the call_logs MAX(id) read by phase 1 (or by this refresh when
// the sequence started): it is the freshness token of the two cached aggregates
// of the screen, so an expired TTL with no new call logged reuses them instead
// of recomputing the same numbers.
// loadOverviewCore is the middle of an Overview refresh: the campaign row, the
// lead counters, the heartbeats, the rate, the window breakdown and the webhook
// depth. It deliberately stops before the two heavy aggregates (the list
// breakdown and the hangup-cause ranking), which travel as their own reads, so a
// slow ranking can no longer hold the whole dashboard hostage.
//
// Every store call goes through read, so each one carries its own deadline: the
// queries of a refresh no longer share a single budget, which is what used to
// expire the whole sequence as soon as one of them was slow.
func (p *campaignPanel) loadOverviewCore(ctx context.Context, m *Model) (overviewResult, error) {
	c, err := read(ctx, func(ctx context.Context) (*store.Campaign, error) {
		return m.deps.Store.CampaignByName(ctx, p.name)
	})
	if err != nil {
		return overviewResult{}, err
	}
	now := time.Now().UTC()
	stats, err := read(ctx, func(ctx context.Context) (store.Stats, error) {
		return m.deps.Store.CampaignStats(ctx, c.ID)
	})
	if err != nil {
		return overviewResult{}, err
	}
	runs, err := read(ctx, func(ctx context.Context) ([]store.RunState, error) {
		return m.deps.Store.ListRunStates(ctx, c.ID)
	})
	if err != nil {
		return overviewResult{}, err
	}
	fresh, cap := 0, c.MaxChannels
	for _, r := range runs {
		if now.Sub(r.HeartbeatAt) > m.deps.HeartbeatTTL {
			continue
		}
		fresh++
		// The process reports the semaphore it is really using; the stored row
		// may already have been edited, and that gap is one of the warnings.
		if r.MaxChannels > 0 {
			cap = r.MaxChannels
		}
	}
	rate, err := read(ctx, func(ctx context.Context) (store.CallRate, error) {
		return m.deps.Store.CallRateSince(ctx, c.ID, now.Add(-5*time.Minute))
	})
	if err != nil {
		return overviewResult{}, err
	}
	// The selected window is resolved on every refresh, so the dashboards roll
	// over to the new day by themselves and the store receives absolute UTC
	// bounds it can compare literally.
	win := m.window.resolve(now)
	winStats, err := read(ctx, func(ctx context.Context) (store.CallWindowStats, error) {
		return m.deps.Store.CallWindowStatsFor(ctx, c.ID, win)
	})
	if err != nil {
		return overviewResult{}, err
	}
	type hookDepth struct{ pending, dead int }
	hooks, err := read(ctx, func(ctx context.Context) (hookDepth, error) {
		pending, dead, err := m.deps.Store.WebhookQueueDepth(ctx)
		return hookDepth{pending: pending, dead: dead}, err
	})
	if err != nil {
		return overviewResult{}, err
	}
	hooksP, hooksD := hooks.pending, hooks.dead
	finalized := stats.Total - stats.Pending - stats.InProgress
	if finalized < 0 {
		finalized = 0
	}
	data := overviewData{
		campaign:  c,
		stats:     stats,
		runs:      runs,
		fresh:     fresh,
		rate:      rate,
		winStats:  winStats,
		hooksP:    hooksP,
		hooksD:    hooksD,
		taken:     now,
		finalized: finalized,
		// answered is the denominator of the conversion ratio and now comes from
		// the window, like every other outcome of the dashboard: stats is the
		// live queue and carries no timestamp to window on.
		answered: winStats.Answered,
		cap:      cap,
	}
	data.warnings = overviewWarnings(data, m.deps.HeartbeatTTL)
	// With no previous sample yet the ETA falls back to the call_logs window,
	// which is the best estimate a single look can give (same fallback as
	// one-shot `goivr status`).
	if rate.Total > 0 {
		data.finalizedPerSec = float64(rate.Total) / (5 * 60)
		data.finalizedRateSet = true
	}
	if stats.Pending == 0 {
		data.eta, data.etaSet = 0, true
	} else if data.finalizedRateSet && data.finalizedPerSec > 0 {
		data.eta = time.Duration(float64(stats.Pending)/data.finalizedPerSec) * time.Second
		data.etaSet = true
	}
	return overviewResult{
		data: data,
		sample: overviewSample{
			at:         now,
			originated: freshOriginated(runs, now, m.deps.HeartbeatTTL),
			finalized:  finalized,
		},
	}, nil
}

// loadCauses returns the hangup-cause ranking of the Overview tab, recomputing
// it only when the failure counter moved or causesCacheTTL has elapsed, the
// same rule `status --watch` applies. The read is an aggregate over the whole
// call_logs table, so asking it on every two-second tick is what made the
// Overview time out while a run was dialing.
//
// It is best-effort: a failed aggregate keeps the previous ranking instead of
// failing the whole refresh, because a stale ranking is still a useful
// diagnosis while a banner replaces the dashboard with an error.
// watermark is the call_logs MAX(id) read by phase 1: it joins the window in
// the cache key, so an expired TTL with no new call logged reuses the ranking
// instead of recomputing the same numbers.
func (p *campaignPanel) loadCauses(ctx context.Context, m *Model, campaignID int64, windowTotal int, win store.Window, now time.Time, force bool, watermark int64) []store.HangupCauseStat {
	key := win.SinceStamp() + "|" + win.UntilStamp() + "|" + itoa64(watermark)
	if !force && p.causesInit && windowTotal == p.causesFailed && key == p.causesWindow && now.Sub(p.causesAt) < causesCacheTTL {
		return p.causes
	}
	actx, cancel := aggregateContext(ctx)
	defer cancel()
	causes, err := m.deps.Store.TopHangupCausesWindow(actx, campaignID, 3, win)
	if err != nil {
		// Keep what the operator was already reading. causesAt is left
		// untouched so the next tick retries instead of serving a ranking
		// marked as fresh: a slow database recovers on its own.
		return p.causes
	}
	p.causes, p.causesAt, p.causesFailed, p.causesWindow, p.causesInit = causes, now, windowTotal, key, true
	return causes
}

// loadLists returns the per-list counters of the LISTS block, recomputing them
// only when the cache expired or the number of leads moved (an import, a
// delete or a reset is exactly what changes it). ListRows aggregates every lead
// of the campaign and counts the call_logs of each list, so it is the other
// heavy read of the screen.
//
// It is best-effort like loadCauses: a failed read keeps the counters the
// operator was already reading and leaves the cache untouched, so the next tick
// retries instead of serving a stale answer as fresh.
func (p *campaignPanel) loadLists(ctx context.Context, m *Model, campaignID int64, total int, now time.Time, force bool, watermark int64) []store.ListSummary {
	win := m.window.resolve(now)
	key := win.SinceStamp() + "|" + win.UntilStamp() + "|" + itoa64(watermark)
	if !force && p.listsInit && total == p.listsTotal && key == p.listsWindow && now.Sub(p.listsAt) < listsCacheTTL {
		return p.listsRows
	}
	rows, err := read(ctx, func(ctx context.Context) ([]store.ListSummary, error) {
		return m.deps.Store.ListRowsWindow(ctx, campaignID, win)
	})
	if err != nil {
		return p.listsRows
	}
	p.listsRows, p.listsAt, p.listsTotal, p.listsWindow, p.listsInit = rows, now, total, key, true
	return rows
}

// freshOriginated sums the originated counter of the live runs only: a stale
// row belongs to a killed process and its counter would make the delta jump.
func freshOriginated(runs []store.RunState, now time.Time, ttl time.Duration) int {
	total := 0
	for _, r := range runs {
		if now.Sub(r.HeartbeatAt) <= ttl {
			total += r.Originated
		}
	}
	return total
}

// applySample folds a new sample into the data, deriving the observed CPS, the
// finalization rate and the ETA from the delta with the previous one. It runs on
// the event loop: prev is owned by the panel, so this is also where the state
// stays single-threaded.
func (d *overviewData) applySample(prev *overviewSample, next overviewSample) {
	if prev != nil {
		// A tiny dt is two refreshes landing together; a negative originated or
		// finalized delta means the run restarted or a stale heartbeat was just
		// dropped, and dividing it would report a negative rate.
		if dt := next.at.Sub(prev.at).Seconds(); dt > 0.5 {
			if delta := next.originated - prev.originated; delta >= 0 {
				d.observed = float64(delta) / dt
				d.observedSet = true
			}
			if delta := next.finalized - prev.finalized; delta >= 0 {
				d.finalizedPerSec = float64(delta) / dt
				d.finalizedRateSet = true
			}
		}
	}
	if prev == nil && !d.finalizedRateSet && d.rate.Total > 0 {
		// The first refresh has nothing to diff: fall back to the call_logs
		// window, which is the best estimate a single look can give. Same
		// fallback one-shot `goivr status` uses.
		d.finalizedPerSec = float64(d.rate.Total) / (5 * 60)
		d.finalizedRateSet = d.finalizedPerSec > 0
	}
	switch {
	case d.stats.Pending == 0:
		d.eta, d.etaSet = 0, true
	case d.finalizedRateSet && d.finalizedPerSec > 0:
		d.eta = time.Duration(float64(d.stats.Pending)/d.finalizedPerSec) * time.Second
		d.etaSet = true
	default:
		d.eta, d.etaSet = 0, false
	}
}

// overviewWarnings lists the situations where the counters misrepresent the
// real concurrency. It mirrors statusWarnings of internal/cli, recomputed from
// the data the tab already has: the alternative would be to import cli, which
// this package must not do.
func overviewWarnings(d overviewData, ttl time.Duration) []string {
	var out []string
	if d.fresh == 0 && len(d.runs) > 0 {
		out = append(out, itoa(len(d.runs))+" stale heartbeat(s) from a killed process: nothing is dialing this campaign")
	}
	if d.fresh > 1 {
		out = append(out, itoa(d.fresh)+" run processes on this campaign: --max-channels is per process, so up to "+
			itoa(d.fresh*d.cap)+" real channels")
	}
	if live := d.stats.Ringing + d.stats.InCall; live > d.cap && d.cap > 0 {
		out = append(out, "live calls ("+itoa(live)+") exceed max-channels ("+itoa(d.cap)+"): another process may be dialing, or AMI events are missing")
	}
	if d.fresh > 0 && d.campaign != nil {
		for _, r := range d.runs {
			if d.taken.Sub(r.HeartbeatAt) > ttl {
				continue
			}
			if r.MaxChannels != 0 && r.MaxChannels != d.campaign.MaxChannels {
				out = append(out, "stored max-channels ("+itoa(d.campaign.MaxChannels)+") differs from the live run's ("+
					itoa(r.MaxChannels)+", pid "+itoa(r.PID)+"): applied on the next heartbeat tick, or restart run")
			}
			break
		}
	}
	return out
}

func (p *campaignPanel) update(m *Model, msg tea.Msg) tea.Cmd {
	switch d := msg.(type) {
	case dataMsg:
		return p.handleData(m, d)
	case tea.KeyMsg:
		return p.handleKey(m, d)
	}
	// Overview and Config have no table, so every non-key message (a cursor
	// blink left in flight by a form that has already closed, a stray tick) is
	// dropped here instead of dereferencing a nil *tableView.
	if t := p.activeTable(); t != nil {
		return t.update(msg)
	}
	return nil
}

func (p *campaignPanel) handleData(m *Model, d dataMsg) tea.Cmd {
	// The answer frees the flight whatever it says: an error is an answer too,
	// and leaving the guard armed on a failure would freeze the screen forever.
	delete(p.flight, d.key)
	if d.err != nil {
		if errors.Is(d.err, context.DeadlineExceeded) || errors.Is(d.err, context.Canceled) {
			// Best-effort: a read that ran out of time is a database that is
			// busy, not a screen that is broken. The counters already painted
			// are kept and the next tick retries; a banner here would replace a
			// useful dashboard with an error for a condition that fixes itself.
			m.setBanner(bannerInfo, "read timed out: keeping the last counters, retrying on the next tick")
			return nil
		}
		m.setBanner(bannerErr, d.err.Error())
		return nil
	}
	switch d.key {
	case "campaign-identity":
		id, _ := d.data.(overviewIdentity)
		p.identityLoaded = true
		p.watermark = id.watermark
		// Phase 1 only carries what a header needs; the counters of the previous
		// read (if any) are kept as they are, so the screen never shows a zero it
		// did not read. The numbers of this refresh arrive as a
		// campaign-overview-core message right behind this one.
		data := p.overview
		data.campaign = id.campaign
		data.runs = id.runs
		data.fresh = id.fresh
		data.cap = id.cap
		data.taken = time.Now().UTC()
		data.warnings = overviewWarnings(data, m.deps.HeartbeatTTL)
		p.overview = data
		// The core the identity does not carry is asked for now, in the same
		// refresh, so a screen that already paid for its identity never waits a
		// whole tick for the numbers.
		if p.arm("campaign-overview-core") {
			return fetch("campaign-overview-core", func(ctx context.Context) (overviewResult, error) {
				return p.loadOverviewCore(ctx, m)
			})
		}
	case "campaign-overview-core":
		res, _ := d.data.(overviewResult)
		data := res.data
		// The two heavy aggregates are not part of the core: whatever the screen
		// was already showing for them is kept, so the blocks the operator is
		// reading do not blink to empty while their own refresh is on its way.
		data.lists = p.overview.lists
		data.causes = p.overview.causes
		// The delta between two refreshes is what turns the raw counters into
		// an observed CPS and a real finalization rate. It is computed here,
		// on the event loop, because the previous sample belongs to the panel
		// and must not be touched from the goroutine that read the database.
		data.applySample(p.overviewPrev, res.sample)
		prev := res.sample
		p.overviewPrev = &prev
		p.overview = data
		p.coreLoaded = true
		// The sparkline ring is fed on the same path, one entry per refresh:
		// pure presentation state, capped so a long session cannot grow it.
		p.samples = append(p.samples, prev)
		if len(p.samples) > overviewSamplesKept {
			p.samples = p.samples[len(p.samples)-overviewSamplesKept:]
		}
		// The two aggregates of the screen travel on their own from here, so a
		// slow cause ranking no longer holds back the rate or the queue.
		var cmds []tea.Cmd
		if cmd := p.aggregateCmd(m, "campaign-overview-lists", res.force); cmd != nil {
			cmds = append(cmds, cmd)
		}
		if cmd := p.aggregateCmd(m, "campaign-overview-causes", res.force); cmd != nil {
			cmds = append(cmds, cmd)
		}
		return tea.Batch(cmds...)
	case "campaign-overview-lists":
		rows, _ := d.data.([]store.ListSummary)
		p.overview.lists = rows
		p.listsPainted = true
	case "campaign-overview-causes":
		causes, _ := d.data.([]store.HangupCauseStat)
		p.overview.causes = causes
		p.causesPainted = true
	case "campaign-lists-headers":
		rows, _ := d.data.([]store.List)
		p.listsHeadersInit = true
		p.applyListHeaders(rows)
	case "campaign-lists-rows":
		rows, _ := d.data.([]store.ListSummary)
		p.applyLists(rows)
		p.tabListsInit = true
		p.tabListsAt = time.Now().UTC()
	case "campaign-leads":
		rows, _ := d.data.(leadsData)
		p.applyLeads(rows.rows)
	case "campaign-calls":
		rows, _ := d.data.(callsData)
		p.applyCalls(rows.rows)
	case "campaign-runs":
		rows, _ := d.data.(runsData)
		p.applyRuns(rows.rows, m.deps.HeartbeatTTL)
	case "campaign-config":
		p.config, _ = d.data.(campaignData)
	}
	return nil
}

// applyListHeaders paints the Lists tab from the identity read: one row per list
// with its name, status, creation date and source, which is a single scan of
// `lists`. Every counter column says "…" until the aggregate of the same refresh
// arrives, because a zero the screen never read is a lie the operator would act
// on. A list being cascaded away says so instead.
func (p *campaignPanel) applyListHeaders(rows []store.List) {
	out := make([]table.Row, 0, len(rows))
	ids := make([]string, 0, len(rows))
	for _, l := range rows {
		if l.Status == store.ListDeleting {
			out = append(out, row(p.listCols,
				itoa64(l.ID), l.Name, string(l.Status), "deleting…", "-", "-", "-", "-",
				"-", "-", "-", "-", formatTS(l.CreatedAt), l.Source))
			ids = append(ids, l.Name)
			continue
		}
		out = append(out, row(p.listCols,
			itoa64(l.ID), l.Name, string(l.Status), "…", "…", "…", "…", "…",
			"…", "…", "…", "…", formatTS(l.CreatedAt), l.Source))
		ids = append(ids, l.Name)
	}
	p.lists.setRows(out, ids)
}

// applyLists merges the per-list aggregate over the headers of the same
// campaign: the identities come from the aggregate too (it selects the same
// columns), so the merge is a plain replacement and a list that appeared or
// disappeared between the two reads ends up right either way.
func (p *campaignPanel) applyLists(rows []store.ListSummary) {
	out := make([]table.Row, 0, len(rows))
	ids := make([]string, 0, len(rows))
	for _, l := range rows {
		// A list marked DELETING is being cascaded away right now: its lead
		// counters are about to be wrong, so the row says what is happening
		// instead of printing numbers that are on their way out.
		if l.Status == store.ListDeleting {
			out = append(out, row(p.listCols,
				itoa64(l.ID), l.Name, string(l.Status), "deleting…", "-", "-", "-", "-",
				"-", "-", "-", "-", formatTS(l.CreatedAt), l.Source))
			ids = append(ids, l.Name)
			continue
		}
		out = append(out, row(p.listCols,
			itoa64(l.ID), l.Name, string(l.Status), humanInt(l.Total), humanInt(l.Pending),
			humanInt(l.Dialing), humanInt(l.Ringing), humanInt(l.InCall),
			humanInt(l.Window.Pressed1), humanInt(l.Window.AnsweredNoDtm), humanInt(l.Window.Failed),
			humanInt(l.Calls), formatTS(l.CreatedAt), l.Source))
		ids = append(ids, l.Name)
	}
	p.lists.setRows(out, ids)
}

func (p *campaignPanel) applyLeads(rows []store.LeadRow) {
	out := make([]table.Row, 0, len(rows))
	ids := make([]string, 0, len(rows))
	for _, l := range rows {
		out = append(out, row(p.leadCols,
			itoa64(l.ID), l.Phone, l.Name, string(l.State), itoa(l.Attempts),
			l.ListName, formatTS(l.UpdatedAt)))
		ids = append(ids, itoa64(l.ID))
	}
	p.leads.setRows(out, ids)
}

func (p *campaignPanel) applyCalls(rows []store.CallLogRow) {
	out := make([]table.Row, 0, len(rows))
	ids := make([]string, 0, len(rows))
	for _, c := range rows {
		out = append(out, row(p.callCols,
			itoa64(c.ID), formatTS(c.StartedAt), formatDuration(c.FinishedAt.Sub(c.StartedAt)),
			c.Outcome, c.HangupCause, c.Phone, c.LeadName, c.ListName))
		ids = append(ids, c.Phone)
	}
	p.calls.setRows(out, ids)
}

func (p *campaignPanel) applyRuns(rows []store.Run, ttl time.Duration) {
	now := time.Now().UTC()
	p.runRows = rows
	out := make([]table.Row, 0, len(rows))
	ids := make([]string, 0, len(rows))
	for _, r := range rows {
		reason := r.StopReason
		if r.StopBy != "" {
			reason += " (" + r.StopBy + ")"
		}
		out = append(out, row(p.runCols,
			itoa64(r.ID), string(r.EffectiveStatus(now, ttl)), formatTS(r.StartedAt),
			formatAge(r.Duration(now)), humanInt(r.Originated), humanInt(r.Interested),
			humanInt(r.Completed), itoa(r.PID), reason))
		ids = append(ids, itoa64(r.ID))
	}
	p.runs.setRows(out, ids)
}

func (p *campaignPanel) runFilterLine(m *Model) string {
	status := p.runState
	if status == "" {
		status = "any"
	}
	return "filters: window=" + m.window.label(time.Now()) + " status=" + status + " limit=" + itoa(p.runLimit) +
		" rows=" + itoa(p.runs.rowCount()) +
		"   (f) status  (x) stop the campaign  (t) window  (enter) detail"
}

func (p *campaignPanel) runsAction(m *Model, k tea.KeyMsg, b bindings) (tea.Cmd, bool) {
	switch {
	case key.Matches(k, b.Stop):
		return m.bridge("stop "+p.name, []string{"stop", "--campaign", p.name}), true
	case key.Matches(k, b.Filter):
		return m.push(newPromptPanel("run status (RUNNING, COMPLETED, STOPPED, FAILED, CRASHED; empty = any)",
			"COMPLETED", p.runState, func(mm *Model, v string) tea.Cmd {
				p.runState = v
				return p.refresh(mm)
			})), true
	case key.Matches(k, b.Enter):
		if id := p.runs.selectedID(); id != "" {
			return m.bridge("runs show "+id, []string{"runs", "show", "--id", id}), true
		}
		return nil, true
	}
	return nil, false
}

// activeTable is the table the current tab scrolls.
func (p *campaignPanel) activeTable() *tableView {
	switch p.tab {
	case tabLists:
		return &p.lists
	case tabLeads:
		return &p.leads
	case tabCalls:
		return &p.calls
	case tabRuns:
		return &p.runs
	}
	return nil
}

func (p *campaignPanel) handleKey(m *Model, k tea.KeyMsg) tea.Cmd {
	b := newBindings()
	if key.Matches(k, b.Tab) {
		p.tab = (p.tab + 1) % len(campaignTabNames)
		return p.refresh(m)
	}
	if key.Matches(k, key.NewBinding(key.WithKeys("shift+tab"))) {
		p.tab = (p.tab - 1 + len(campaignTabNames)) % len(campaignTabNames)
		return p.refresh(m)
	}
	// Tab-specific actions come before the table so a scroll key that no action
	// claims still reaches the table below.
	if cmd, handled := p.tabAction(m, k); handled {
		return cmd
	}
	if t := p.activeTable(); t != nil {
		return t.update(k)
	}
	return nil
}

func (p *campaignPanel) tabAction(m *Model, k tea.KeyMsg) (tea.Cmd, bool) {
	b := newBindings()
	switch p.tab {
	case tabOverview:
		return p.overviewAction(m, k, b)
	case tabLists:
		return p.listsAction(m, k, b)
	case tabLeads:
		return p.leadsAction(m, k, b)
	case tabCalls:
		return p.callsAction(m, k, b)
	case tabRuns:
		return p.runsAction(m, k, b)
	case tabConfig:
		return p.configAction(m, k, b)
	}
	return nil, false
}

func (p *campaignPanel) overviewAction(m *Model, k tea.KeyMsg, b bindings) (tea.Cmd, bool) {
	switch {
	case key.Matches(k, b.Run):
		return m.openRun(p.name), true
	case key.Matches(k, b.Stop):
		return m.bridge("stop "+p.name, []string{"stop", "--campaign", p.name}), true
	case key.Matches(k, key.NewBinding(key.WithKeys("i"))):
		return m.push(newFormPanel(m, []string{"import"}, "import leads", map[string]string{"campaign": p.name})), true
	case key.Matches(k, b.Up):
		p.scrollOverview(-1, m)
		return nil, true
	case key.Matches(k, b.Down):
		p.scrollOverview(1, m)
		return nil, true
	case key.Matches(k, key.NewBinding(key.WithKeys("pgup"))):
		p.scrollOverview(-p.overviewWindow(m), m)
		return nil, true
	case key.Matches(k, key.NewBinding(key.WithKeys("pgdown"))):
		p.scrollOverview(p.overviewWindow(m), m)
		return nil, true
	case key.Matches(k, key.NewBinding(key.WithKeys("home", "g"))):
		p.overviewTop = 0
		return nil, true
	case key.Matches(k, key.NewBinding(key.WithKeys("end", "G"))):
		p.scrollOverview(len(p.overviewLines(m)), m)
		return nil, true
	}
	return nil, false
}

func (p *campaignPanel) listsAction(m *Model, k tea.KeyMsg, b bindings) (tea.Cmd, bool) {
	name := p.lists.selectedID()
	switch {
	case key.Matches(k, b.Pause):
		if name == "" {
			return nil, true
		}
		return m.bridge("lists pause "+name,
			[]string{"lists", "pause", "--campaign", p.name, "--list", name}), true
	case key.Matches(k, b.Activate):
		if name == "" {
			return nil, true
		}
		return m.bridge("lists activate "+name,
			[]string{"lists", "activate", "--campaign", p.name, "--list", name}), true
	case key.Matches(k, b.Archive):
		if name == "" {
			return nil, true
		}
		return m.bridge("lists archive "+name,
			[]string{"lists", "archive", "--campaign", p.name, "--list", name}), true
	case key.Matches(k, b.AllBut):
		return m.bridge("lists pause --all-but-last",
			[]string{"lists", "pause", "--campaign", p.name, "--all-but-last"}), true
	case key.Matches(k, b.NewItem):
		preset := map[string]string{"campaign": p.name}
		return m.push(newFormPanel(m, []string{"lists", "create"}, "create list", preset)), true
	case key.Matches(k, key.NewBinding(key.WithKeys("i"))):
		return m.push(newFormPanel(m, []string{"import"}, "import leads", map[string]string{"campaign": p.name})), true
	case key.Matches(k, b.Delete):
		if name == "" {
			return nil, true
		}
		return p.deleteList(m, name), true
	}
	return nil, false
}

// deleteList asks the store for the impact first and shows it in a confirm
// modal; the modal's confirm callback runs the real `lists delete`, so the
// command's own refusal (a list with INTERESTED_1 leads needs --force) is what
// decides the second step.
func (p *campaignPanel) deleteList(m *Model, name string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := m.deps.queryContext()
		defer cancel()
		c, err := m.deps.Store.CampaignByName(ctx, p.name)
		if err != nil {
			return cmdDoneMsg{label: "lists delete", res: Result{Err: err}}
		}
		l, err := m.deps.Store.ResolveList(ctx, c.ID, name)
		if err != nil {
			return cmdDoneMsg{label: "lists delete", res: Result{Err: err}}
		}
		imp, err := m.deps.Store.ListDeleteImpact(ctx, l.ID)
		if err != nil {
			return cmdDoneMsg{label: "lists delete", res: Result{Err: err}}
		}
		return listImpactMsg{campaign: p.name, imp: imp}
	}
}

// listImpactMsg carries the impact of deleting a list to the confirm modal.
type listImpactMsg struct {
	campaign string
	imp      store.ListDeleteImpact
}

func (p *campaignPanel) leadsAction(m *Model, k tea.KeyMsg, b bindings) (tea.Cmd, bool) {
	id := p.leads.selectedID()
	switch {
	case key.Matches(k, key.NewBinding(key.WithKeys("f"))):
		return m.push(newPromptPanel("filter leads by state (comma separated, empty clears)", "PENDING,FAILED", p.leadState,
			func(mm *Model, v string) tea.Cmd {
				p.leadState = v
				return p.refresh(mm)
			})), true
	case key.Matches(k, key.NewBinding(key.WithKeys("F"))):
		return m.push(newPromptPanel("filter leads by phone (partial, empty clears)", "600111", p.leadPhone,
			func(mm *Model, v string) tea.Cmd {
				p.leadPhone = v
				return p.refresh(mm)
			})), true
	case key.Matches(k, key.NewBinding(key.WithKeys("L"))):
		return m.push(newPromptPanel("filter leads by list (name or id, empty clears)", "2026-06-01", p.leadList,
			func(mm *Model, v string) tea.Cmd {
				p.leadList = v
				return p.refresh(mm)
			})), true
	case key.Matches(k, b.SetState):
		preset := map[string]string{"campaign": p.name}
		if id != "" {
			preset["lead-id"] = id
		}
		return m.push(newFormPanel(m, []string{"set-state"}, "set-state", preset)), true
	case key.Matches(k, b.Reset):
		return m.push(newFormPanel(m, []string{"reset"}, "reset leads", map[string]string{"campaign": p.name})), true
	case key.Matches(k, b.Enter):
		phone := p.leads.cell(1)
		if phone == "" {
			return nil, true
		}
		return m.push(newFormPanel(m, []string{"lookup"}, "lookup "+phone,
			map[string]string{"campaign": p.name, "phone": phone})), true
	}
	return nil, false
}

func (p *campaignPanel) callsAction(m *Model, k tea.KeyMsg, b bindings) (tea.Cmd, bool) {
	switch {
	case key.Matches(k, key.NewBinding(key.WithKeys("o"))):
		return m.push(newPromptPanel("filter calls by outcome (empty clears)", "BUSY", p.callOutcome,
			func(mm *Model, v string) tea.Cmd {
				p.callOutcome = v
				return p.refresh(mm)
			})), true
	case key.Matches(k, key.NewBinding(key.WithKeys("F"))):
		return m.push(newPromptPanel("filter calls by phone (partial, empty clears)", "600111", p.callPhone,
			func(mm *Model, v string) tea.Cmd {
				p.callPhone = v
				return p.refresh(mm)
			})), true
	case key.Matches(k, b.Enter):
		phone := p.calls.cell(5)
		if phone == "" {
			return nil, true
		}
		return m.push(newFormPanel(m, []string{"lookup"}, "lookup "+phone,
			map[string]string{"campaign": p.name, "phone": phone})), true
	}
	return nil, false
}

func (p *campaignPanel) configAction(m *Model, k tea.KeyMsg, b bindings) (tea.Cmd, bool) {
	if key.Matches(k, b.Setup) || key.Matches(k, b.Enter) {
		return m.push(newFormPanel(m, []string{"setup"}, "setup "+p.name, p.configPreset())), true
	}
	return nil, false
}

// configPreset prefills `setup` with everything already stored, so editing one
// field does not mean retyping the whole configuration. Empty values are left
// out: the form placeholder already shows the CLI default for those.
func (p *campaignPanel) configPreset() map[string]string {
	c := p.config.campaign
	if c == nil {
		return map[string]string{"campaign": p.name}
	}
	out := map[string]string{
		"campaign":        p.name,
		"trunk":           c.Trunk,
		"context":         c.Context,
		"exten":           c.Exten,
		"webhook":         c.WebhookURL,
		"number-prefix":   c.NumberPrefix,
		"originator":      c.Originator,
		"cps":             trimFloat(c.CPS),
		"max-channels":    itoa(c.MaxChannels),
		"batch-size":      itoa(c.BatchSize),
		"webhook-workers": itoa(c.HookWorkers),
		"ami-host":        c.AMI.Host,
		"ami-port":        itoa(c.AMI.Port),
		"ami-user":        c.AMI.User,
	}
	if c.DrainTimeout > 0 {
		out["drain-timeout"] = c.DrainTimeout.String()
	}
	if c.CallTimeout > 0 {
		out["call-timeout"] = c.CallTimeout.String()
	}
	return out
}

// view draws the tab strip, the active tab and the filter line that says what
// the visible rows are filtered by.
func (p *campaignPanel) view(m *Model) string {
	strip := tabsView(m.th, campaignTabNames, p.tab)
	body := ""
	switch p.tab {
	case tabOverview:
		body = p.overviewView(m)
	case tabLists:
		p.lists.resize(m.bodyWidth(), m.bodyHeight()-3)
		body = m.th.dim.Render(p.listFilterLine(m)) + "\n" + p.lists.view(m)
	case tabLeads:
		p.leads.resize(m.bodyWidth(), m.bodyHeight()-2)
		body = m.th.dim.Render(p.leadFilterLine()) + "\n" + p.leads.view(m)
	case tabCalls:
		p.calls.resize(m.bodyWidth(), m.bodyHeight()-2)
		body = m.th.dim.Render(p.callFilterLine(m)) + "\n" + p.calls.view(m)
	case tabRuns:
		p.runs.resize(m.bodyWidth(), m.bodyHeight()-2)
		body = m.th.dim.Render(p.runFilterLine(m)) + "\n" + p.runs.view(m)
	case tabConfig:
		body = p.configView(m)
	}
	return strip + "\n\n" + body
}

func (p *campaignPanel) leadFilterLine() string {
	state := p.leadState
	if state == "" {
		state = "all"
	}
	phone := p.leadPhone
	if phone == "" {
		phone = "any"
	}
	list := p.leadList
	if list == "" {
		list = "all"
	}
	return "filters: state=" + state + " phone=" + phone + " list=" + list +
		" limit=" + itoa(p.leadLimit) + " rows=" + itoa(p.leads.rowCount()) +
		"   (f) state  (F) phone  (L) list"
}

func (p *campaignPanel) callFilterLine(m *Model) string {
	outcome := p.callOutcome
	if outcome == "" {
		outcome = "any"
	}
	phone := p.callPhone
	if phone == "" {
		phone = "any"
	}
	return "filters: window=" + m.window.label(time.Now()) + " outcome=" + outcome + " phone=" + phone +
		" limit=" + itoa(p.callLimit) + " rows=" + itoa(p.calls.rowCount()) +
		"   (o) outcome  (F) phone  (t) window"
}

// listFilterLine is the header of the Lists tab: the lead counters are the
// current queue, the 1/ANSWER/FAIL/CALLS columns of each row are restricted to
// the window. While a `lists delete` is running it says so here as well, because
// the row of the list being deleted is still in the table (its leads are only
// gone at the end of the cascade) and the operator has to know why.
func (p *campaignPanel) listFilterLine(m *Model) string {
	line := "window=" + m.window.label(time.Now()) + " (1/ANSWER/FAIL/CALLS columns; LEADS/PEND/DIAL/RINGING/INCALL are the live queue)" +
		"  rows=" + itoa(p.lists.rowCount()) + "   (t) window"
	if m.inFlight != nil && strings.HasPrefix(m.inFlight.label, "lists delete") {
		line += "  ·  " + m.inFlight.spinnerFrame() + " " + m.inFlight.label + " deleting…"
	}
	return line
}

// overviewLines builds the whole live dashboard: the header with the stored
// configuration and the live PID, the progress bar, the channel bar with the
// pipeline, the outcome table beside the health block, the list breakdown and
// the warnings. It is a pure function of overviewData, so a test can render it
// without a store or a terminal.
func (p *campaignPanel) overviewLines(m *Model) []string {
	o := p.overview
	if o.campaign == nil {
		return []string{m.th.dim.Render("loading…")}
	}
	width := m.bodyWidth()
	c, s := o.campaign, o.stats
	cap := o.cap
	if cap <= 0 {
		cap = c.MaxChannels
	}
	live := s.Ringing + s.InCall
	idSuffix := "  id " + itoa64(c.ID)
	lines := []string{
		m.th.title.Render(truncateStr(c.Name, max(8, width-len([]rune(idSuffix))))) + m.th.dim.Render(idSuffix),
		m.th.dim.Render(truncateStr("CPS="+trimFloat(c.CPS)+" (obs "+observedText(o)+")  max-channels="+itoa(cap)+
			"  batch="+itoa(batchOf(c))+"  timeout="+formatDuration(c.CallTimeout)+"  "+
			runPIDText(o, m), width)),
		"",
	}

	// --- progress ---------------------------------------------------------
	// The core of the Overview is its own read: until it answers, every number
	// that comes from it is drawn as "…" instead of a zero nobody read. A zero
	// here would read as "the campaign is finished", which is a lie the operator
	// would act on.
	loaded := p.coreLoaded
	num := func(v int) string {
		if !loaded {
			return "…"
		}
		return humanInt(v)
	}
	cnum := func(v int) string {
		if !loaded {
			return "…"
		}
		return commaInt(v)
	}
	pct := func(v float64) string {
		if !loaded {
			return "…"
		}
		return percent(v)
	}
	done := 0.0
	if s.Total > 0 {
		done = float64(o.finalized) / float64(s.Total)
	}
	eta := "ETA unknown"
	switch {
	case !loaded:
		eta = "…"
	case s.Pending == 0 && s.Total > 0:
		eta = "done"
	case o.etaSet:
		eta = "ETA ~" + o.eta.Round(time.Second).String()
	}
	lines = append(lines, barLineStyled(m.th, "PROGRESS (live queue)", "  [", "] "+pct(done)+"  ("+cnum(o.finalized)+" / "+
		cnum(s.Total)+" finalized │ "+cnum(s.Pending)+" to go │ "+eta+")", done, width, m.th.barFill))
	lines = append(lines, "")

	// --- live pipeline ----------------------------------------------------
	occ := 0.0
	if cap > 0 {
		occ = float64(live) / float64(cap)
	}
	lines = append(lines, m.th.section.Render(truncateStr("LIVE PIPELINE ("+num(s.InProgress)+" active claims)", width)))
	lines = append(lines, barLineStyled(m.th, "  Channels:", " [",
		"] "+num(live)+"/"+itoa(cap)+" ("+pct(occ)+")   Queue waiting channel: "+num(s.Dialing),
		occ, width, channelFill(m.th, occ)))
	lines = append(lines, "  Ringing: "+num(s.Ringing)+"   │  In call (IVR): "+num(s.InCall))
	if s.Dialing > cap && cap > 0 {
		// Expected, not a problem: the batch is claimed before a slot is free.
		lines = append(lines, truncateStr("  Queue ahead of the semaphore: "+humanInt(s.Dialing)+
			" claims vs "+itoa(cap)+" channels (normal: the batch is claimed first)", width))
	}
	for _, r := range o.runs {
		if o.taken.Sub(r.HeartbeatAt) > m.deps.HeartbeatTTL {
			continue
		}
		lines = append(lines, m.th.dim.Render(truncateStr("  run pid "+itoa(r.PID)+": slots "+itoa(r.SlotsUsed)+"/"+itoa(r.MaxChannels)+
			"  in flight "+itoa(r.InFlight)+"  originated "+itoa(r.Originated)+
			"  interested "+itoa(r.Interested)+"  heartbeat "+formatAge(o.taken.Sub(r.HeartbeatAt))+" ago", width)))
	}
	if o.fresh == 0 {
		lines = append(lines, m.th.dim.Render("  no live run: nothing is being dialed for this campaign"))
	}
	lines = append(lines, "")

	// --- trends -----------------------------------------------------------
	// The sparklines are drawn from the in-memory ring of the last refreshes,
	// so the shape of the last ~80 s is visible without storing anything.
	cpsSeries, finSeries := sampleRates(p.samples)
	cpsNow, finNow := "", ""
	if o.observedSet {
		cpsNow = trimFloat(o.observed) + "/s"
	}
	if o.finalizedRateSet {
		finNow = trimFloat(o.finalizedPerSec) + "/s"
	}
	lines = append(lines, m.th.section.Render(truncateStr("TRENDS (last "+itoa(overviewSamplesKept)+" refreshes)", width)))
	lines = append(lines, trendRow(m.th, "CPS", cpsNow, cpsSeries, width))
	lines = append(lines, trendRow(m.th, "Finalized/s", finNow, finSeries, width))
	lines = append(lines, "")

	// --- outcomes next to the health block --------------------------------
	// Every number in this block comes from call_logs inside the selected
	// window: the pipeline and the progress bar above are the live queue (the
	// state of `leads`, which carries no timestamp to window on), this is the
	// history of the range and it survives `lists delete` and `reset`.
	ws := o.winStats
	winLabel := m.window.label(o.taken)
	share := func(count, total int) float64 {
		if total <= 0 {
			return 0
		}
		return float64(count) / float64(total)
	}
	asr := share(ws.Answered, ws.Total)
	conv := share(ws.Pressed1, ws.Answered)
	outcomes := []string{
		"[★] Pressed 1:        " + num(ws.Pressed1) + " (" + pct(conv) + " ans / " + pct(share(ws.Pressed1, ws.Total)) + " tot)",
		"[·] Answered (no 1):  " + num(ws.AnsweredNoDtm) + " (" + pct(share(ws.AnsweredNoDtm, ws.Total)) + ")",
		"[·] No Answer:        " + num(ws.NoAnswer) + " (" + pct(share(ws.NoAnswer, ws.Total)) + ")",
		"[·] Busy:             " + num(ws.Busy) + " (" + pct(share(ws.Busy, ws.Total)) + ")",
		"[!] Failed:           " + num(ws.Failed) + " (" + pct(share(ws.Failed, ws.Total)) + ")",
	}
	window := "5m"
	calls5m := num(o.rate.Total)
	if o.rate.Total > 0 {
		calls5m += " (~" + trimFloat(float64(o.rate.Total)/(5*60)) + "/s)"
	}
	hooks := func(v int) string {
		if !loaded {
			return "…"
		}
		return itoa(v)
	}
	health := []string{
		"ASR (Answer Rate):   " + pct(asr),
		"Conversion (of ans): " + pct(conv),
		"Observed CPS:        " + observedText(o) + " / " + trimFloat(c.CPS),
		"Calls (" + window + "):        " + calls5m,
		"Webhooks Queued:     " + hooks(o.hooksP),
		"Webhooks Dead:       " + hooks(o.hooksD),
	}
	leftWidth := width * 48 / 100
	if leftWidth < 30 {
		leftWidth = 30
	}
	if leftWidth > 52 {
		leftWidth = 52
	}
	const gap = "  "
	rightWidth := width - leftWidth - len(gap)
	if rightWidth < 24 {
		rightWidth = 24
	}
	lines = append(lines, m.th.section.Render(truncateStr(
		padRight("OUTCOMES ("+winLabel+": "+humanInt(ws.Total)+" attempts)", leftWidth)+
			gap+"HEALTH & RATES (Last "+window+": "+humanInt(o.rate.Total)+")", width)))
	for i := 0; i < len(outcomes) || i < len(health); i++ {
		left, right := "", ""
		if i < len(outcomes) {
			left = outcomes[i]
		}
		if i < len(health) {
			right = health[i]
		}
		// Each column is truncated before joining so the right one is never cut
		// mid-number by the frame width; the styles go on last, once the row is
		// known to fit.
		lines = append(lines, twoColRow("  "+left, right, leftWidth, rightWidth, width,
			m.th.value, m.th.subtitle))
	}
	// The cause ranking needs the whole width: it is the line that tells a bad
	// lead list apart from a saturated trunk. It is one of the two aggregates that
	// arrive on their own, so before its first answer the line says "…" instead
	// of claiming there is no cause yet.
	switch {
	case !p.causesPainted && !p.causesInit && len(o.causes) == 0:
		lines = append(lines, m.th.dim.Render("  Top Causes: …"))
	case len(o.causes) == 0:
		lines = append(lines, m.th.dim.Render("  Top Causes: none yet"))
	default:
		// The share is computed against the sum of the ranking itself, not
		// against stats.Failed: the counts come from a cached aggregate over the
		// whole call_logs history while stats.Failed is the failure counter of
		// this refresh, so mixing them reported shares over 100 %.
		ranked := 0
		for _, cause := range o.causes {
			ranked += cause.Count
		}
		parts := make([]string, 0, len(o.causes))
		for _, cause := range o.causes {
			value := cause.Value
			if value == "" {
				value = "(none)"
			}
			parts = append(parts, value+"("+percent(share(cause.Count, ranked))+")")
		}
		lines = append(lines, truncateStr("  Top Causes: "+strings.Join(parts, " "), width))
	}
	lines = append(lines, "")

	// --- lists ------------------------------------------------------------
	active := 0
	for _, l := range o.lists {
		if l.Status == store.ListActive {
			active++
		}
	}
	lines = append(lines, m.th.section.Render(truncateStr("LISTS ("+itoa(len(o.lists))+" total, "+itoa(active)+
		" ACTIVE; only ACTIVE ones are dialed)", width)))
	const maxLists = 8
	for i, l := range o.lists {
		if i >= maxLists {
			lines = append(lines, m.th.dim.Render("  … and "+itoa(len(o.lists)-maxLists)+" more (Lists tab)"))
			break
		}
		// The row is assembled in three plain segments and the status one is
		// chipped last, so the padding is decided before any ANSI exists and the
		// columns cannot drift.
		head := "  " + padRight(l.Name, 24) + " "
		status := padRight(string(l.Status), 8)
		tail := " leads=" + humanInt(l.Total) + " pending=" + humanInt(l.Pending) +
			" pressed1=" + humanInt(l.Window.Pressed1) + " calls=" + humanInt(l.Calls)
		if len([]rune(head+status+tail)) > width {
			lines = append(lines, truncateStr(head+string(l.Status)+tail, width))
			continue
		}
		lines = append(lines, head+m.th.statusChip(string(l.Status)).Render(status)+tail)
	}
	if active == 0 && len(o.lists) > 0 {
		lines = append(lines, m.th.bannerErr.Render("no ACTIVE list: a run would refuse to start"))
	}

	// --- warnings ---------------------------------------------------------
	if len(o.warnings) > 0 {
		lines = append(lines, "")
		for _, w := range o.warnings {
			lines = append(lines, m.th.badgeWarn.Render("⚠ "+truncateStr(w, width-2)))
		}
	}

	lines = append(lines, "", m.th.dim.Render("as of "+formatClock(o.taken)+" · (i) import  (R) run  (x) stop  (↑/↓) scroll"))
	return lines
}

// overviewView draws the dashboard into the body window, scrolling when the
// content is taller than the terminal. A 24-row terminal cannot fit the whole
// frame together with the header, the help line and the status bar, and pushing
// the status bar off screen would hide the campaign and the last refresh.
func (p *campaignPanel) overviewView(m *Model) string {
	all := p.overviewLines(m)
	height := p.overviewWindow(m)
	scrollable := len(all) > height
	if scrollable {
		height-- // one line for the position indicator
	}
	if p.overviewTop < 0 {
		p.overviewTop = 0
	}
	if p.overviewTop > len(all)-height {
		p.overviewTop = max(0, len(all)-height)
	}
	end := min(len(all), p.overviewTop+height)
	visible := append([]string{}, all[p.overviewTop:end]...)
	if scrollable {
		indicator := "rows " + itoa(p.overviewTop+1) + "-" + itoa(end) + " of " + itoa(len(all)) +
			"   (↑/↓ line, pgup/pgdn page)"
		visible = append(visible, m.th.dim.Render(indicator))
	}
	return strings.Join(visible, "\n")
}

// overviewWindow is how many dashboard lines fit in the body: the tab strip and
// its blank line are outside bodyHeight, and the root's own frame stays reserved.
func (p *campaignPanel) overviewWindow(m *Model) int {
	height := m.bodyHeight() - 3
	if height < 5 {
		height = 5
	}
	return height
}

// scrollOverview moves the dashboard window by delta lines, clamped to the
// content, and is the only place that touches overviewTop from a key.
func (p *campaignPanel) scrollOverview(delta int, m *Model) {
	total := len(p.overviewLines(m))
	maxTop := max(0, total-p.overviewWindow(m))
	p.overviewTop += delta
	if p.overviewTop < 0 {
		p.overviewTop = 0
	}
	if p.overviewTop > maxTop {
		p.overviewTop = maxTop
	}
}

// observedText renders the CPS measured between two refreshes, or why there is
// none yet.
func observedText(o overviewData) string {
	switch {
	case o.observedSet:
		return trimFloat(o.observed)
	case o.fresh > 0:
		return "measuring"
	default:
		return "n/a"
	}
}

// runPIDText is the PID block of the header: one live process, several of them
// or none at all.
func runPIDText(o overviewData, m *Model) string {
	if len(o.runs) == 0 {
		return "PID=— (no live run)"
	}
	live := 0
	var first store.RunState
	for _, r := range o.runs {
		if o.taken.Sub(r.HeartbeatAt) > m.deps.HeartbeatTTL {
			continue
		}
		if live == 0 {
			first = r
		}
		live++
	}
	if live == 0 {
		return "PID=— (" + itoa(len(o.runs)) + " stale heartbeat(s))"
	}
	s := "PID=" + itoa(first.PID) + " (up " + formatAge(o.taken.Sub(first.StartedAt)) + ")"
	if extra := live - 1; extra > 0 {
		s += " +" + itoa(extra) + " more (!)"
	}
	return s
}

// batchOf is the effective claim size: the configured one, or the dialer
// default of 2x the channel cap when setup left it at 0.
func batchOf(c *store.Campaign) int {
	if c.BatchSize > 0 {
		return c.BatchSize
	}
	return c.MaxChannels * 2
}

func (p *campaignPanel) configView(m *Model) string {
	c := p.config.campaign
	if c == nil {
		return m.th.dim.Render("loading…")
	}
	row := func(label, value string) string {
		if value == "" {
			value = m.th.dim.Render("(empty)")
		}
		return "  " + padRight(label, 18) + value
	}
	secret := "(empty)"
	if c.AMI.Secret != "" {
		secret = "(stored)"
	}
	configured := "(never)"
	if c.ConfiguredAt != nil {
		configured = formatTS(*c.ConfiguredAt)
	}
	lines := []string{
		m.th.title.Render(c.Name) + m.th.dim.Render("  id "+itoa64(c.ID)),
		"",
		row("trunk", c.Trunk),
		row("context", c.Context),
		row("exten", c.Exten),
		row("number-prefix", c.NumberPrefix),
		row("originator", c.Originator),
		row("cps", trimFloat(c.CPS)),
		row("max-channels", itoa(c.MaxChannels)),
		row("batch-size", itoa(c.BatchSize)+" (0 means 2x max-channels)"),
		row("drain-timeout", c.DrainTimeout.String()),
		row("call-timeout", c.CallTimeout.String()),
		row("webhook", c.WebhookURL),
		row("webhook-workers", itoa(c.HookWorkers)),
		row("ami", c.AMI.Host+":"+itoa(c.AMI.Port)+" user "+c.AMI.User+" secret "+secret),
		row("configured at", configured),
		"",
	}
	if c.Trunk == "" {
		lines = append(lines, m.th.bannerErr.Render("no trunk stored yet: a run would refuse to start"))
	}
	if len(p.config.active) == 0 {
		lines = append(lines, m.th.bannerErr.Render("no ACTIVE list: a run would refuse to start"))
	} else {
		names := make([]string, 0, len(p.config.active))
		for _, l := range p.config.active {
			names = append(names, l.Name)
		}
		lines = append(lines, m.th.dim.Render("ACTIVE lists: "+strings.Join(names, ", ")))
	}
	lines = append(lines, "", m.th.dim.Render("(s) edit with setup — the form is prefilled with these values"))
	return strings.Join(lines, "\n")
}
