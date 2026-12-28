package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// schemaSQL is the whole DDL, embedded so the binary is self-contained: no
// migrations directory to ship next to the executable.
//
//go:embed schema.sql
var schemaSQL string

// schemaVersion is tracked in PRAGMA user_version so future releases can run
// incremental migrations without guessing what the file already contains.
//
//	v4: stop_request, the external stop channel used by `goivr stop`.
//	v5: the campaign/list split. `lists` owns the uploaded leads, leads is
//	    unique per (list_id, phone) instead of per (campaign_id, phone), and
//	    call_logs / webhook_queue become self-contained rows with no foreign
//	    key to leads so that deleting a list cannot erase them.
//	v6: `campaigns delete`. call_logs and webhook_queue lose the cascading
//	    foreign key to campaigns and gain campaign_name as a snapshot, so
//	    deleting a campaign keeps the call history and the pending webhooks.
//	v7: administration. `runs` records every execution durably (run_state is
//	    only its heartbeat, plus a run_id linking the two), campaigns gain
//	    status / max_attempts / retry_outcomes. Purely additive: no table is
//	    rebuilt and every default reproduces the previous behaviour.
//	v8: auto-reset policy. `campaigns` gains auto_reset (0/1, default 1) and
//	    auto_reset_limit (default 0 = no limit) and `runs` gains auto_resets,
//	    the number of recycle passes one execution performed. Additive too.
//	v9: nothing but an index. `call_logs` gains
//	    idx_call_logs_campaign_cause (campaign_id, hangup_cause), which turns
//	    the dashboard's hangup-cause ranking into an index-only scan. It needs
//	    no Go step because the CREATE INDEX statements of schema.sql are
//	    applied at the end of migrate, once the v5/v6 table rebuilds are done.
const schemaVersion = 9

// ErrNotFound is returned when a campaign or lead lookup fails.
var ErrNotFound = errors.New("store: not found")

const timeLayout = "2006-01-02T15:04:05Z"

// storeDSNPragmas is the query string every connection is opened with. It is a
// constant so the two branches of Open (absolute and relative path) cannot drift
// apart, and so the review of a performance change has one line to look at.
//
//   - busy_timeout(5000)   wait for a writer instead of failing fast.
//   - journal_mode(WAL)    readers never block the dialer writer.
//   - foreign_keys(1)      the schema relies on the cascades.
//   - synchronous(NORMAL)  safe with WAL and much cheaper than FULL.
//   - cache_size(-65536)   64 MiB page cache per connection: the default 2 MB
//     evicts a page on nearly every step of a big aggregate.
//   - mmap_size(268435456) read the file through the OS cache, no copy.
//   - temp_store(MEMORY)   the GROUP BY of the dashboards spills to RAM instead
//     of to a temp file.
//   - _txlock=immediate    take the write lock when the transaction starts.
const storeDSNPragmas = "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)" +
	"&_pragma=synchronous(NORMAL)&_pragma=cache_size(-65536)&_pragma=mmap_size(268435456)" +
	"&_pragma=temp_store(MEMORY)&_txlock=immediate"

func nowStr() string { return time.Now().UTC().Format(timeLayout) }

// Store wraps the SQLite database. It is safe for concurrent use: all writes
// go through single statements executed by database/sql.
type Store struct {
	db   *sql.DB
	path string
}

// Campaign holds the whole configuration of a dialing campaign: `setup` writes
// it and `run` only reads it, so a campaign can be prepared without dialing.
type Campaign struct {
	ID           int64
	Name         string
	Trunk        string
	Context      string
	Exten        string
	WebhookURL   string
	CPS          float64
	MaxChannels  int
	NumberPrefix string
	Originator   string
	BatchSize    int
	DrainTimeout time.Duration
	CallTimeout  time.Duration
	HookWorkers  int
	AMI          AMIConfig
	// Status is the campaign lifecycle: CampaignStatusActive or
	// CampaignStatusArchived. An archived campaign is kept for the record and
	// refused by `run` and `import`.
	Status CampaignStatus
	// MaxAttempts and RetryOutcomes are the retry policy: with MaxAttempts > 0
	// a run start moves the leads sitting in RetryOutcomes whose attempts
	// counter is still below it back to PENDING. MaxAttempts == 0 means "never
	// retry", which is the behaviour every pre-v7 campaign keeps.
	MaxAttempts   int
	RetryOutcomes []LeadState
	// AutoReset and AutoResetLimit are the auto-reset policy: when a run has
	// nothing left to claim and no call in flight, the leads of the ACTIVE lists
	// that are not PENDING, INTERESTED_1 or ANSWERED_NO_DTMF go back to PENDING
	// and the same run keeps dialing. AutoResetLimit caps how many of those
	// passes one execution may do; 0 means no limit.
	AutoReset      bool
	AutoResetLimit int
	ConfiguredAt   *time.Time
	CreatedAt     time.Time
}

// CampaignStatus is the lifecycle of a campaign. Active is the default; an
// archived campaign keeps its lists, leads and history but cannot be dialed.
type CampaignStatus string

const (
	CampaignStatusActive   CampaignStatus = "ACTIVE"
	CampaignStatusArchived CampaignStatus = "ARCHIVED"
)

// Valid reports whether s is a known campaign status.
func (s CampaignStatus) Valid() bool {
	return s == CampaignStatusActive || s == CampaignStatusArchived
}

// AMIConfig is the Asterisk manager endpoint stored with the campaign. Secret
// is kept in plain text inside the SQLite file: goivr is a single-host tool and
// the file must be 0600, which the docs state explicitly.
type AMIConfig struct {
	Host   string
	Port   int
	User   string
	Secret string
}

// Lead is one phone number inside a list.
type Lead struct {
	ID           int64
	CampaignID   int64
	ListID       int64
	ListName     string
	Phone        string
	Name         string
	State        LeadState
	Attempts     int
	LastUniqueid string
	InterestedAt *time.Time
	UpdatedAt    time.Time
}

// LeadInput is what the CSV importer feeds the store.
type LeadInput struct {
	Phone string
	Name  string
}

// CallLog is one dial attempt, appended on every final state. Phone, Name and
// ListID are snapshots of the lead at dial time so the log survives the
// deletion of the list it belonged to.
type CallLog struct {
	CampaignID  int64
	ListID      int64
	LeadID      int64
	Phone       string
	Name        string
	ActionID    string
	Uniqueid    string
	Outcome     string
	HangupCause string
	StartedAt   time.Time
	FinishedAt  time.Time
}

// WebhookItem is a row of the durable outbox.
type WebhookItem struct {
	ID         int64
	LeadID     int64
	CampaignID int64
	ListID     int64
	Phone      string
	URL        string
	Payload    string
	Attempts   int
	State      string
}

// Stats is the summary printed by `goivr status`.
//
// InProgress is the sum of the three transient states and is kept for every
// caller that only wants "how many leads are in flight". The breakdown matters
// because a lead claimed from SQLite is DIALING before it owns a channel: only
// RINGING and IN_CALL prove that Asterisk created (and answered) the channel,
// so only those are real live calls.
type Stats struct {
	Total         int
	Pending       int
	InProgress    int
	Dialing       int
	Ringing       int
	InCall        int
	Interested    int
	AnsweredNoDtm int
	NoAnswer      int
	Busy          int
	Failed        int
}

// ExportRow is one line of `goivr export`.
type ExportRow struct {
	Phone        string
	Name         string
	State        LeadState
	Attempts     int
	InterestedAt *time.Time
	LastUniqueid string
	ListID       int64
	ListName     string
}

// Open opens (creating if needed) the SQLite file and applies the schema.
func Open(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("store: empty database path")
	}
	// WAL keeps readers (status/export) from blocking the dialer writer;
	// busy_timeout makes concurrent writers wait instead of failing fast.
	//
	// cache_size and mmap_size are per-connection and are what keep a dashboard
	// read from re-reading the same pages over and over: the default cache is
	// about 2 MB, which for a file of hundreds of megabytes means an eviction
	// on nearly every page of a big aggregate. A negative cache_size is a
	// budget in KiB, so -65536 is 64 MB; mmap_size lets SQLite read the file
	// through the OS page cache without a copy.
	dsn := fmt.Sprintf(
		"file:%s?%s",
		url.PathEscape(path),
		storeDSNPragmas,
	)
	if strings.HasPrefix(path, "/") {
		// PathEscape keeps the leading slash untouched (slashes are legal in
		// the path component), so absolute paths stay absolute.
		dsn = fmt.Sprintf(
			"file:%s?%s",
			path,
			storeDSNPragmas,
		)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	db.SetConnMaxLifetime(0)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: ping %s: %w", path, err)
	}
	s := &Store{db: db, path: path}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Path returns the database file backing this store.
func (s *Store) Path() string { return s.path }

// Close releases the database handle.
//
// PRAGMA optimize before closing is what keeps the planner's statistics honest
// across runs: SQLite decides there whether the queries it served during this
// session need a fresh ANALYZE, so the next process picks the new covering
// indexes without a full ANALYZE at startup. It is cheap (a no-op when nothing
// changed) and best-effort: a failure must not stop the handle from closing.
func (s *Store) Close() error {
	_, _ = s.db.ExecContext(context.Background(), "PRAGMA optimize")
	return s.db.Close()
}

// DB exposes the raw handle for advanced use (tests, ad-hoc queries).
func (s *Store) DB() *sql.DB { return s.db }

func (s *Store) migrate(ctx context.Context) error {
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("store: read user_version: %w", err)
	}
	// Tables first, indexes last: on a pre-v5 file `leads` has no list_id yet,
	// so an index over that column can only be created once the v5 step below
	// has rebuilt the table. The DDL of the indexes lives in indexes.go, which
	// is also what `goivr db update` applies, so the two paths cannot drift.
	for _, stmt := range splitStatements(schemaSQL) {
		if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(stmt)), "CREATE INDEX") {
			continue
		}
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("store: apply schema: %w\nstatement: %s", err, stmt)
		}
	}
	// CREATE TABLE IF NOT EXISTS is a no-op on a v1 file, so the columns added
	// in v2 have to be appended explicitly. The step is idempotent: it only
	// issues the ALTERs for columns that are actually missing.
	if err := s.ensureCampaignColumns(ctx); err != nil {
		return err
	}
	// v5 cannot be expressed as ALTER TABLE: it moves the dedup key of `leads`
	// and drops two cascading foreign keys. The step is idempotent too: it
	// probes the real table shapes, so it also finishes a half-applied upgrade.
	if err := s.migrateToListLevel(ctx); err != nil {
		return err
	}
	// v6 drops the cascading foreign key from call_logs/webhook_queue to
	// campaigns, which is only expressible as a table rebuild as well.
	if err := s.migrateCampaignSnapshot(ctx); err != nil {
		return err
	}
	// v7 is additive: it appends the campaign lifecycle columns and the run_id
	// that links a heartbeat to its durable row in `runs`. The `runs` table
	// itself comes from the CREATE TABLE IF NOT EXISTS above.
	if err := s.migrateRunHistory(ctx); err != nil {
		return err
	}
	// v8 is additive as well: the auto-reset policy columns of `campaigns` and
	// the auto_resets counter of `runs`.
	if err := s.migrateAutoReset(ctx); err != nil {
		return err
	}
	// Indexes are applied last, once every table has its final shape, because
	// the v5 rebuild above moves the columns some of them index. Only the
	// missing ones are built and only while the table is still small enough to
	// afford it: a big file is left to `goivr db update`, which the operator
	// runs once per upgrade (see indexes.go).
	if err := s.applyIndexesAtStartup(ctx); err != nil {
		return err
	}
	if version < schemaVersion {
		if _, err := s.db.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
			return fmt.Errorf("store: set user_version: %w", err)
		}
	}
	return nil
}

// campaignColumn is one column added after schema v1. The default is the SQL
// literal used by ALTER TABLE, so an upgraded database behaves exactly like a
// freshly created one until `goivr setup` fills the real values in.
type campaignColumn struct {
	name string
	ddl  string
}

// campaignV2Columns are the columns schemaVersion 2 adds to `campaigns`. Keep
// them in sync with the DDL in schema.sql.
var campaignV2Columns = []campaignColumn{
	{"cps", "REAL NOT NULL DEFAULT 1"},
	{"max_channels", "INTEGER NOT NULL DEFAULT 10"},
	{"number_prefix", "TEXT NOT NULL DEFAULT ''"},
	{"originator", "TEXT NOT NULL DEFAULT ''"},
	{"batch_size", "INTEGER NOT NULL DEFAULT 0"},
	{"drain_timeout_s", "INTEGER NOT NULL DEFAULT 60"},
	{"call_timeout_s", "INTEGER NOT NULL DEFAULT 120"},
	{"webhook_workers", "INTEGER NOT NULL DEFAULT 4"},
	{"ami_host", "TEXT NOT NULL DEFAULT '127.0.0.1'"},
	{"ami_port", "INTEGER NOT NULL DEFAULT 5038"},
	{"ami_user", "TEXT NOT NULL DEFAULT 'goivr'"},
	{"ami_secret", "TEXT NOT NULL DEFAULT ''"},
	{"configured_at", "TEXT"},
}

// ensureCampaignColumns brings a pre-v2 `campaigns` table up to date without
// touching the rows it already holds.
func (s *Store) ensureCampaignColumns(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, "PRAGMA table_info(campaigns)")
	if err != nil {
		return fmt.Errorf("store: inspect campaigns columns: %w", err)
	}
	existing := make(map[string]struct{}, len(campaignV2Columns)+8)
	for rows.Next() {
		var (
			cid        int
			name, typ  string
			notNull    int
			defaultVal sql.NullString
			pk         int
		)
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultVal, &pk); err != nil {
			rows.Close()
			return fmt.Errorf("store: read campaigns columns: %w", err)
		}
		existing[name] = struct{}{}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("store: read campaigns columns: %w", err)
	}
	for _, col := range campaignV2Columns {
		if _, ok := existing[col.name]; ok {
			continue
		}
		stmt := fmt.Sprintf("ALTER TABLE campaigns ADD COLUMN %s %s", col.name, col.ddl)
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("store: add campaigns.%s: %w", col.name, err)
		}
	}
	return nil
}

// splitStatements cuts the embedded DDL into single statements, dropping
// "--" comments so they cannot swallow the following statement.
func splitStatements(src string) []string {
	var (
		out  []string
		cur  strings.Builder
		seen bool
	)
	for _, line := range strings.Split(src, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "--") {
			continue
		}
		cur.WriteString(line)
		cur.WriteString("\n")
		seen = true
		if strings.HasSuffix(trimmed, ";") {
			out = append(out, strings.TrimSpace(cur.String()))
			cur.Reset()
			seen = false
		}
	}
	if seen {
		out = append(out, strings.TrimSpace(cur.String()))
	}
	return out
}

// ---------------------------------------------------------------------------
// Campaigns
// ---------------------------------------------------------------------------

// CreateCampaign inserts a campaign, failing if the name already exists.
func (s *Store) CreateCampaign(ctx context.Context, name, trunk, contextName, exten, webhookURL string) (*Campaign, error) {
	now := nowStr()
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO campaigns (name, trunk, context, exten, webhook_url, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		name, trunk, contextName, exten, webhookURL, now)
	if err != nil {
		return nil, fmt.Errorf("store: create campaign %q: %w", name, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	return s.CampaignByID(ctx, id)
}

// EnsureCampaign returns the campaign called name, creating it when missing.
// This is what `goivr import --create` uses.
func (s *Store) EnsureCampaign(ctx context.Context, name string) (*Campaign, error) {
	c, err := s.CampaignByName(ctx, name)
	if err == nil {
		return c, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	now := nowStr()
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO campaigns (name, created_at) VALUES (?, ?) ON CONFLICT (name) DO NOTHING`, name, now)
	if err != nil {
		return nil, fmt.Errorf("store: ensure campaign %q: %w", name, err)
	}
	if id, _ := res.LastInsertId(); id > 0 {
		return s.CampaignByID(ctx, id)
	}
	return s.CampaignByName(ctx, name)
}

// campaignColumns is the column list every campaign SELECT and UPDATE shares,
// so adding a field cannot silently leave one of them behind.
const campaignColumns = `id, name, trunk, context, exten, webhook_url,
	cps, max_channels, number_prefix, originator, batch_size,
	drain_timeout_s, call_timeout_s, webhook_workers,
	ami_host, ami_port, ami_user, ami_secret, configured_at,
	status, max_attempts, retry_outcomes, auto_reset, auto_reset_limit, created_at`

// CampaignByID loads a campaign by primary key.
func (s *Store) CampaignByID(ctx context.Context, id int64) (*Campaign, error) {
	return s.queryCampaign(ctx, `SELECT `+campaignColumns+` FROM campaigns WHERE id = ?`, id)
}

// CampaignByName loads a campaign by its unique name.
func (s *Store) CampaignByName(ctx context.Context, name string) (*Campaign, error) {
	return s.queryCampaign(ctx, `SELECT `+campaignColumns+` FROM campaigns WHERE name = ?`, name)
}

func (s *Store) queryCampaign(ctx context.Context, query string, arg any) (*Campaign, error) {
	var (
		c            Campaign
		drainSecs    int64
		callSecs     int64
		configuredAt sql.NullString
		status       string
		retryRaw     string
		autoReset    int64
		createdAt    string
		err          error
	)
	row := s.db.QueryRowContext(ctx, query, arg)
	err = row.Scan(&c.ID, &c.Name, &c.Trunk, &c.Context, &c.Exten, &c.WebhookURL,
		&c.CPS, &c.MaxChannels, &c.NumberPrefix, &c.Originator, &c.BatchSize,
		&drainSecs, &callSecs, &c.HookWorkers,
		&c.AMI.Host, &c.AMI.Port, &c.AMI.User, &c.AMI.Secret, &configuredAt,
		&status, &c.MaxAttempts, &retryRaw, &autoReset, &c.AutoResetLimit, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	// Durations live in SQLite as integer seconds and are rebuilt here.
	c.DrainTimeout = time.Duration(drainSecs) * time.Second
	c.CallTimeout = time.Duration(callSecs) * time.Second
	c.Status = CampaignStatus(status)
	if c.Status == "" || !c.Status.Valid() {
		c.Status = CampaignStatusActive
	}
	// The column is an integer flag: any non-zero value means ON, so a value
	// written by hand with an unexpected number still does not silently
	// disable the policy.
	c.AutoReset = autoReset != 0
	if c.AutoResetLimit < 0 {
		c.AutoResetLimit = 0
	}
	c.RetryOutcomes = parseRetryOutcomes(retryRaw)
	if configuredAt.Valid && configuredAt.String != "" {
		if ts, perr := time.Parse(timeLayout, configuredAt.String); perr == nil {
			c.ConfiguredAt = &ts
		}
	}
	c.CreatedAt, _ = time.Parse(timeLayout, createdAt)
	return &c, nil
}

// parseRetryOutcomes reads the comma-separated retry_outcomes column back into
// states, dropping blanks and values that are no longer lead states. An
// unreadable policy must degrade to "retry nothing", never to a state the
// dialer would not recognize.
func parseRetryOutcomes(raw string) []LeadState {
	out := make([]LeadState, 0, 4)
	seen := make(map[LeadState]bool, 4)
	for _, part := range strings.Split(raw, ",") {
		st := LeadState(strings.ToUpper(strings.TrimSpace(part)))
		if st == "" || !st.Valid() || seen[st] {
			continue
		}
		seen[st] = true
		out = append(out, st)
	}
	return out
}

// formatRetryOutcomes is the inverse of parseRetryOutcomes: the column stores
// the states as a comma-separated list.
func formatRetryOutcomes(states []LeadState) string {
	if len(states) == 0 {
		return ""
	}
	parts := make([]string, 0, len(states))
	for _, st := range states {
		if st.Valid() {
			parts = append(parts, string(st))
		}
	}
	return strings.Join(parts, ",")
}

// FormatRetryOutcomes renders a retry policy for the CLI reports, the same way
// the column stores it.
func FormatRetryOutcomes(states []LeadState) string { return formatRetryOutcomes(states) }

// ParseRetryOutcomes parses the comma-separated states of --retry-outcomes or of
// the stored campaign row. Unknown states are rejected so a typo cannot silently
// disable the retry of a state the operator expected.
func ParseRetryOutcomes(raw string) ([]LeadState, error) {
	out := make([]LeadState, 0, 4)
	seen := make(map[LeadState]bool, 4)
	for _, part := range strings.Split(raw, ",") {
		name := strings.ToUpper(strings.TrimSpace(part))
		if name == "" {
			continue
		}
		st := LeadState(name)
		if !st.Valid() {
			return nil, fmt.Errorf("unknown lead state %q (valid: %s)", name, stateList())
		}
		if seen[st] {
			continue
		}
		seen[st] = true
		out = append(out, st)
	}
	return out, nil
}

// ResolveCampaign accepts either a numeric id or a campaign name, which is how
// every CLI command receives --campaign.
func (s *Store) ResolveCampaign(ctx context.Context, ref string) (*Campaign, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, errors.New("store: empty campaign reference")
	}
	if id, err := strconv.ParseInt(ref, 10, 64); err == nil {
		c, err := s.CampaignByID(ctx, id)
		if err == nil {
			return c, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	}
	c, err := s.CampaignByName(ctx, ref)
	if errors.Is(err, ErrNotFound) {
		return nil, fmt.Errorf("store: campaign %q does not exist (run `goivr import --campaign %s --create --file leads.csv`)", ref, ref)
	}
	return c, err
}

// SaveCampaignConfig writes the whole configuration of an existing campaign and
// stamps configured_at, which is what makes the row runnable by `run`.
func (s *Store) SaveCampaignConfig(ctx context.Context, c *Campaign) error {
	if c == nil {
		return errors.New("store: nil campaign")
	}
	if c.ID <= 0 {
		return errors.New("store: campaign id is required")
	}
	now := nowStr()
	_, err := s.db.ExecContext(ctx,
		`UPDATE campaigns SET trunk = ?, context = ?, exten = ?, webhook_url = ?,
		        cps = ?, max_channels = ?, number_prefix = ?, originator = ?, batch_size = ?,
		        drain_timeout_s = ?, call_timeout_s = ?, webhook_workers = ?,
		        ami_host = ?, ami_port = ?, ami_user = ?, ami_secret = ?,
		        max_attempts = ?, retry_outcomes = ?, auto_reset = ?, auto_reset_limit = ?, configured_at = ?
		 WHERE id = ?`,
		c.Trunk, c.Context, c.Exten, c.WebhookURL,
		c.CPS, c.MaxChannels, c.NumberPrefix, c.Originator, c.BatchSize,
		int64(c.DrainTimeout/time.Second), int64(c.CallTimeout/time.Second), c.HookWorkers,
		c.AMI.Host, c.AMI.Port, c.AMI.User, c.AMI.Secret,
		c.MaxAttempts, formatRetryOutcomes(c.RetryOutcomes), boolToInt(c.AutoReset), c.AutoResetLimit, now,
		c.ID)
	if err != nil {
		return fmt.Errorf("store: save campaign config: %w", err)
	}
	if ts, perr := time.Parse(timeLayout, now); perr == nil {
		c.ConfiguredAt = &ts
	}
	return nil
}

// UpsertCampaignConfig is SaveCampaignConfig for a campaign that may not exist
// yet: `goivr setup` creates the row and fills it in a single step.
func (s *Store) UpsertCampaignConfig(ctx context.Context, c *Campaign) (*Campaign, error) {
	if c == nil || strings.TrimSpace(c.Name) == "" {
		return nil, errors.New("store: campaign name is required")
	}
	name := strings.TrimSpace(c.Name)
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO campaigns (name, created_at) VALUES (?, ?) ON CONFLICT (name) DO NOTHING`,
		name, nowStr()); err != nil {
		return nil, fmt.Errorf("store: upsert campaign %q: %w", name, err)
	}
	existing, err := s.CampaignByName(ctx, name)
	if err != nil {
		return nil, err
	}
	existing.Trunk = c.Trunk
	existing.Context = c.Context
	existing.Exten = c.Exten
	existing.WebhookURL = c.WebhookURL
	existing.CPS = c.CPS
	existing.MaxChannels = c.MaxChannels
	existing.NumberPrefix = c.NumberPrefix
	existing.Originator = c.Originator
	existing.BatchSize = c.BatchSize
	existing.DrainTimeout = c.DrainTimeout
	existing.CallTimeout = c.CallTimeout
	existing.HookWorkers = c.HookWorkers
	existing.AMI = c.AMI
	existing.MaxAttempts = c.MaxAttempts
	existing.RetryOutcomes = c.RetryOutcomes
	existing.AutoReset = c.AutoReset
	existing.AutoResetLimit = c.AutoResetLimit
	if err := s.SaveCampaignConfig(ctx, existing); err != nil {
		return nil, err
	}
	return s.CampaignByID(ctx, existing.ID)
}

// ---------------------------------------------------------------------------
// Leads
// ---------------------------------------------------------------------------

// ImportLeads inserts phones in a single transaction, skipping numbers that
// already exist in the target list. It also de-duplicates within the input
// slice, so a CSV that repeats a number reports it once as a duplicate.
//
// The dedup key is (list_id, phone), not the campaign: the same number may be
// called again by a later list of the same campaign, which is the whole point
// of a daily upload. The caller warns about numbers that another ACTIVE list of
// the campaign is already going to call (CountOverlapWithActiveLists); the store
// does not refuse them, because that is a business decision.
func (s *Store) ImportLeads(ctx context.Context, campaignID, listID int64, leads []LeadInput) (inserted, duplicates int, err error) {
	if campaignID <= 0 {
		return 0, 0, errors.New("store: import needs a campaign id")
	}
	// A zero listID means "the campaign's default list", the campaign-named one
	// the v5 migration creates. It keeps callers that predate lists working and
	// gives every lead a real list to belong to.
	if listID <= 0 {
		c, cerr := s.CampaignByID(ctx, campaignID)
		if cerr != nil {
			return 0, 0, cerr
		}
		l, lerr := s.EnsureList(ctx, campaignID, c.Name, "")
		if lerr != nil {
			return 0, 0, lerr
		}
		listID = l.ID
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx,
		`INSERT INTO leads (campaign_id, list_id, phone, name, state, updated_at) VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT (list_id, phone) DO NOTHING`)
	if err != nil {
		return 0, 0, err
	}
	defer stmt.Close()

	seen := make(map[string]struct{}, len(leads))
	now := nowStr()
	for _, l := range leads {
		phone := strings.TrimSpace(l.Phone)
		if phone == "" {
			continue
		}
		if _, ok := seen[phone]; ok {
			duplicates++
			continue
		}
		seen[phone] = struct{}{}
		res, err := stmt.ExecContext(ctx, campaignID, listID, phone, l.Name, string(StatePending), now)
		if err != nil {
			return inserted, duplicates, fmt.Errorf("store: insert lead %s: %w", phone, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			duplicates++
			continue
		}
		inserted++
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	return inserted, duplicates, nil
}

// ClaimPendingLeads marks up to limit PENDING leads as DIALING and returns
// them. The UPDATE ... WHERE state = 'PENDING' guard makes the claim atomic
// even if a second `goivr run` is pointed at the same campaign.
//
// Only leads whose list is ACTIVE are eligible. That single predicate is the
// whole "pause a list" feature: the dialer claims batch by batch, so pausing a
// list mid-run stops it taking new leads without touching the calls in flight
// and without restarting anything.
func (s *Store) ClaimPendingLeads(ctx context.Context, campaignID int64, limit int) ([]Lead, error) {
	if limit <= 0 {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx,
		`SELECT l.id FROM leads l JOIN lists li ON li.id = l.list_id
		  WHERE l.campaign_id = ? AND l.state = ? AND li.status = ?
		  ORDER BY l.id LIMIT ?`,
		campaignID, string(StatePending), string(ListActive), limit)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, tx.Commit()
	}

	placeholders := make([]string, len(ids))
	args := make([]any, 0, len(ids)+3)
	args = append(args, string(StateDialing), nowStr())
	for i, id := range ids {
		placeholders[i] = "?"
		args = append(args, id)
	}
	args = append(args, string(StatePending))
	query := fmt.Sprintf(
		`UPDATE leads SET state = ?, updated_at = ? WHERE id IN (%s) AND state = ?`,
		strings.Join(placeholders, ","))
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return nil, err
	}

	out := make([]Lead, 0, len(ids))
	idArgs := make([]any, len(ids))
	for i, id := range ids {
		idArgs[i] = id
	}
	rows, err = tx.QueryContext(ctx,
		fmt.Sprintf(`SELECT l.id, l.campaign_id, l.list_id, li.name, l.phone, l.name, l.state,
		                    l.attempts, l.last_uniqueid, l.interested_at, l.updated_at
		             FROM leads l JOIN lists li ON li.id = l.list_id
		             WHERE l.id IN (%s) AND l.state = ? ORDER BY l.id`,
			strings.Join(placeholders, ",")), append(idArgs, string(StateDialing))...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		l, err := scanLead(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *l)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

// RevertLeadToPending puts a lead that was claimed but never actually dialed
// (AMI down, originate rejected before sending) back in the queue.
func (s *Store) RevertLeadToPending(ctx context.Context, leadID int64) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE leads SET state = ?, updated_at = ? WHERE id = ?`,
		string(StatePending), nowStr(), leadID)
	if err != nil {
		return fmt.Errorf("store: revert lead %d: %w", leadID, err)
	}
	return nil
}

// RevertTransientStates resets DIALING/RINGING/IN_CALL to PENDING. Called at
// the start of every `run`: an AMI channel dies with the process that
// originated it, so those states are always stale after a restart.
//
// olderThan bounds the damage a second process can do. Only leads whose
// updated_at is older than the cutoff are reverted, so a run started while
// another one is (wrongly) still dialing never reopens the leads the first
// process has in flight right now: those were claimed seconds ago, not before
// the cutoff. The ghosts of a crashed run are older than the heartbeat TTL and
// are still recovered.
func (s *Store) RevertTransientStates(ctx context.Context, campaignID int64, olderThan time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE leads SET state = ?, updated_at = ?
		 WHERE campaign_id = ? AND state IN (?, ?, ?) AND updated_at <= ?`,
		string(StatePending), nowStr(), campaignID,
		string(StateDialing), string(StateRinging), string(StateInCall),
		olderThan.UTC().Format(timeLayout))
	if err != nil {
		return 0, fmt.Errorf("store: revert transient states: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// RevertRetryable moves the leads of a campaign that ended in one of the
// configured retryable states (BUSY, NO_ANSWER by default) and have not yet
// spent their attempt budget back to PENDING, so the next `run` dials them
// again. It is the retry policy: maxAttempts is the total number of attempts a
// lead may have (0 means "never retry" and disables the call entirely).
//
// attempts is deliberately left untouched: it is the lead's history and the
// counter this very query compares against, so bumping it would make a single
// run spend two attempts and converge too early. The updated_at guard is the
// same one RevertTransientStates uses: a lead touched seconds ago probably
// belongs to a run that is still in flight.
func (s *Store) RevertRetryable(ctx context.Context, campaignID int64, states []LeadState, maxAttempts int, olderThan time.Time) (int64, error) {
	if campaignID <= 0 || maxAttempts <= 0 || len(states) == 0 {
		return 0, nil
	}
	marks := make([]string, 0, len(states))
	args := make([]any, 0, len(states)+5)
	args = append(args, string(StatePending), nowStr(), campaignID, maxAttempts)
	for _, st := range states {
		if !st.Valid() || st == StatePending || st == StateInterested {
			continue
		}
		marks = append(marks, "?")
		args = append(args, string(st))
	}
	if len(marks) == 0 {
		return 0, nil
	}
	args = append(args, olderThan.UTC().Format(timeLayout))
	res, err := s.db.ExecContext(ctx,
		`UPDATE leads SET state = ?, updated_at = ?
		 WHERE campaign_id = ? AND attempts < ? AND state IN (`+strings.Join(marks, ",")+`)
		   AND updated_at <= ?`, args...)
	if err != nil {
		return 0, fmt.Errorf("store: revert retryable states: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// AutoResetCampaign moves the leads of the ACTIVE lists of a campaign back to
// PENDING so the same run can dial them again once it has no pending lead left.
// It is the auto-reset policy: it recycles every state except PENDING itself
// (rewriting it would only touch updated_at), INTERESTED_1 and ANSWERED_NO_DTMF
// (terminal verdicts about the callee: calling them again would dial somebody
// who already pressed 1 or already picked up), and leaves the leads of PAUSED
// or ARCHIVED lists untouched, the same way ClaimPendingLeads ignores them.
//
// A lead in DIALING/RINGING/IN_CALL belongs to the AMI correlator of a live
// call; reverting it would dial it twice, so the call refuses and moves nothing.
// It is the caller's job to invoke this only when it has no call in flight.
// With maxAttempts > 0 the leads that already spent their attempt budget
// (attempts >= maxAttempts) are left as they are, so the auto-reset cannot undo
// the retry policy the operator configured.
//
// attempts, last_uniqueid and interested_at are history and are never touched.
// There is deliberately no updated_at cutoff: the leads a run just dialed are
// the ones it has to recycle, so a recency guard would exclude the whole queue.
func (s *Store) AutoResetCampaign(ctx context.Context, campaignID int64, maxAttempts int) (int64, error) {
	if campaignID <= 0 {
		return 0, nil
	}
	now := nowStr()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("store: auto reset: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// A transient state means a dialer holds the lead in memory: refusing here
	// is what keeps an auto-reset from duplicating a live call.
	var transient int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM leads WHERE campaign_id = ? AND state IN (?, ?, ?)`,
		campaignID, string(StateDialing), string(StateRinging), string(StateInCall)).Scan(&transient); err != nil {
		return 0, fmt.Errorf("store: auto reset: check transient leads: %w", err)
	}
	if transient > 0 {
		return 0, nil
	}

	query := `UPDATE leads SET state = ?, updated_at = ?
	  WHERE campaign_id = ? AND state NOT IN (?, ?, ?)
	    AND list_id IN (SELECT id FROM lists WHERE campaign_id = ? AND status = ?)`
	args := []any{string(StatePending), now, campaignID,
		string(StatePending), string(StateInterested), string(StateAnswered),
		campaignID, string(ListActive)}
	if maxAttempts > 0 {
		query += ` AND attempts < ?`
		args = append(args, maxAttempts)
	}
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("store: auto reset leads: %w", err)
	}
	n, _ := res.RowsAffected()
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("store: auto reset commit: %w", err)
	}
	return n, nil
}

// and (when the callee pressed 1) stamps interested_at once.
func (s *Store) CompleteLead(ctx context.Context, leadID int64, state LeadState, uniqueid string, interested bool) error {
	if !state.Valid() {
		return fmt.Errorf("store: invalid state %q", state)
	}
	now := nowStr()
	var err error
	if interested {
		_, err = s.db.ExecContext(ctx,
			`UPDATE leads SET state = ?, attempts = attempts + 1, last_uniqueid = ?,
			        interested_at = COALESCE(interested_at, ?), updated_at = ?
			 WHERE id = ?`, string(state), uniqueid, now, now, leadID)
	} else {
		_, err = s.db.ExecContext(ctx,
			`UPDATE leads SET state = ?, attempts = attempts + 1, last_uniqueid = ?, updated_at = ?
			 WHERE id = ?`, string(state), uniqueid, now, leadID)
	}
	if err != nil {
		return fmt.Errorf("store: complete lead %d: %w", leadID, err)
	}
	return nil
}

// MarkLeadProgress records a transient state (RINGING / IN_CALL) so `status`
// reflects what is happening while the campaign runs.
func (s *Store) MarkLeadProgress(ctx context.Context, leadID int64, state LeadState, uniqueid string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE leads SET state = ?, last_uniqueid = CASE WHEN ? <> '' THEN ? ELSE last_uniqueid END, updated_at = ?
		 WHERE id = ? AND state NOT IN (?, ?, ?, ?, ?)`,
		string(state), uniqueid, uniqueid, nowStr(), leadID,
		string(StateInterested), string(StateAnswered), string(StateNoAnswer), string(StateBusy), string(StateFailed))
	if err != nil {
		return fmt.Errorf("store: mark lead %d %s: %w", leadID, state, err)
	}
	return nil
}

// MarkLeadInterested flips a lead to INTERESTED_1 as soon as the "1" is
// detected, without touching the attempt counter (CompleteLead does that at
// hangup). Persisting the interest immediately is what makes the webhook
// outbox write safe: the lead is already marked when the job is enqueued.
func (s *Store) MarkLeadInterested(ctx context.Context, leadID int64, uniqueid string) error {
	now := nowStr()
	_, err := s.db.ExecContext(ctx,
		`UPDATE leads SET state = ?, interested_at = COALESCE(interested_at, ?),
		        last_uniqueid = CASE WHEN ? <> '' THEN ? ELSE last_uniqueid END, updated_at = ?
		 WHERE id = ?`,
		string(StateInterested), now, uniqueid, uniqueid, now, leadID)
	if err != nil {
		return fmt.Errorf("store: mark lead %d interested: %w", leadID, err)
	}
	return nil
}

// InsertCallLog appends one dial attempt to the audit trail. The phone, the
// name and the list id are snapshots of the lead at dial time: the log holds no
// foreign key to `leads`, so it outlives `lists delete` and keeps answering
// "what happened to this number".
func (s *Store) InsertCallLog(ctx context.Context, entry CallLog) error {
	if entry.StartedAt.IsZero() {
		entry.StartedAt = time.Now().UTC()
	}
	if entry.FinishedAt.IsZero() {
		entry.FinishedAt = entry.StartedAt
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO call_logs (campaign_id, campaign_name, list_id, lead_id, phone, name, action_id, uniqueid, outcome, hangup_cause, started_at, finished_at)
		 VALUES (?, COALESCE((SELECT name FROM campaigns WHERE id = ?), ''), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		entry.CampaignID, entry.CampaignID, entry.ListID, entry.LeadID, entry.Phone, entry.Name, entry.ActionID, entry.Uniqueid,
		entry.Outcome, entry.HangupCause,
		entry.StartedAt.UTC().Format(timeLayout), entry.FinishedAt.UTC().Format(timeLayout))
	if err != nil {
		return fmt.Errorf("store: insert call log: %w", err)
	}
	return nil
}

// ExportRows returns the campaign snapshot for `goivr export`. A zero listID
// exports the whole campaign; a positive one narrows it to that list.
func (s *Store) ExportRows(ctx context.Context, campaignID, listID int64, onlyInterested bool) ([]ExportRow, error) {
	query := `SELECT l.phone, l.name, l.state, l.attempts, l.interested_at, l.last_uniqueid,
	                 l.list_id, li.name
	          FROM leads l JOIN lists li ON li.id = l.list_id WHERE l.campaign_id = ?`
	args := []any{campaignID}
	if listID > 0 {
		query += ` AND l.list_id = ?`
		args = append(args, listID)
	}
	if onlyInterested {
		query += ` AND l.state = 'INTERESTED_1'`
	}
	query += ` ORDER BY l.id`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ExportRow
	for rows.Next() {
		var (
			r     ExportRow
			state string
			iat   sql.NullString
		)
		if err := rows.Scan(&r.Phone, &r.Name, &state, &r.Attempts, &iat, &r.LastUniqueid,
			&r.ListID, &r.ListName); err != nil {
			return nil, err
		}
		r.State = LeadState(state)
		if iat.Valid && iat.String != "" {
			if t, err := time.Parse(timeLayout, iat.String); err == nil {
				r.InterestedAt = &t
			}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// CampaignStats aggregates the counters shown by `goivr status`.
func (s *Store) CampaignStats(ctx context.Context, campaignID int64) (Stats, error) {
	var st Stats
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*),
		        COALESCE(SUM(state = 'PENDING'), 0),
		        COALESCE(SUM(state = 'DIALING'), 0),
		        COALESCE(SUM(state = 'RINGING'), 0),
		        COALESCE(SUM(state = 'IN_CALL'), 0),
		        COALESCE(SUM(state IN ('DIALING','RINGING','IN_CALL')), 0),
		        COALESCE(SUM(state = 'INTERESTED_1'), 0),
		        COALESCE(SUM(state = 'ANSWERED_NO_DTMF'), 0),
		        COALESCE(SUM(state = 'NO_ANSWER'), 0),
		        COALESCE(SUM(state = 'BUSY'), 0),
		        COALESCE(SUM(state = 'FAILED'), 0)
		 FROM leads WHERE campaign_id = ?`, campaignID).
		Scan(&st.Total, &st.Pending, &st.Dialing, &st.Ringing, &st.InCall, &st.InProgress,
			&st.Interested, &st.AnsweredNoDtm, &st.NoAnswer, &st.Busy, &st.Failed)
	if err != nil {
		return st, fmt.Errorf("store: campaign stats: %w", err)
	}
	return st, nil
}

// ---------------------------------------------------------------------------
// Webhook outbox
// ---------------------------------------------------------------------------

// EnqueueWebhook writes a webhook job. It is called in the same code path that
// flips the lead to INTERESTED_1, so an interested lead is never lost. The list
// id and name are snapshotted into the row and there is no foreign key to
// `leads`, so a job queued for a list deleted afterwards is still delivered.
func (s *Store) EnqueueWebhook(ctx context.Context, leadID, campaignID, listID int64, listName, phone, targetURL, payload string) (int64, error) {
	now := nowStr()
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO webhook_queue (lead_id, campaign_id, campaign_name, list_id, list_name, phone, url, payload, attempts, state, next_attempt_at, created_at)
		 VALUES (?, ?, COALESCE((SELECT name FROM campaigns WHERE id = ?), ''), ?, ?, ?, ?, ?, 0, ?, ?, ?)`,
		leadID, campaignID, campaignID, listID, listName, phone, targetURL, payload, WebhookPending, now, now)
	if err != nil {
		return 0, fmt.Errorf("store: enqueue webhook: %w", err)
	}
	return res.LastInsertId()
}

// ResetStaleWebhooks returns jobs left in SENDING by a crash to PENDING so a
// restart retries them. It is scoped to one campaign: a global reset also
// requeues the jobs another campaign's dispatcher has in flight right now,
// which delivers them twice. A zero campaignID means every campaign, which is
// what the admin tooling uses.
func (s *Store) ResetStaleWebhooks(ctx context.Context, campaignID int64) (int64, error) {
	query := `UPDATE webhook_queue SET state = ?, next_attempt_at = ? WHERE state = ?`
	args := []any{WebhookPending, nowStr(), WebhookSending}
	if campaignID > 0 {
		query += ` AND campaign_id = ?`
		args = append(args, campaignID)
	}
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("store: reset stale webhooks: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// WebhookQueueDepth counts jobs still waiting to be delivered.
func (s *Store) WebhookQueueDepth(ctx context.Context) (pending, dead int, err error) {
	err = s.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(state IN ('PENDING','SENDING')), 0), COALESCE(SUM(state = 'DEAD'), 0) FROM webhook_queue`).
		Scan(&pending, &dead)
	return pending, dead, err
}

// ClaimDueWebhooks atomically hands up to limit due jobs to a worker.
func (s *Store) ClaimDueWebhooks(ctx context.Context, limit int) ([]WebhookItem, error) {
	if limit <= 0 {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx,
		`SELECT id FROM webhook_queue WHERE state = ? AND next_attempt_at <= ? ORDER BY next_attempt_at, id LIMIT ?`,
		WebhookPending, nowStr(), limit)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, tx.Commit()
	}

	placeholders := make([]string, len(ids))
	args := make([]any, 0, len(ids)+2)
	args = append(args, WebhookSending, WebhookPending)
	for i, id := range ids {
		placeholders[i] = "?"
		args = append(args, id)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(
		`UPDATE webhook_queue SET state = ? WHERE state = ? AND id IN (%s)`,
		strings.Join(placeholders, ",")), args...); err != nil {
		return nil, err
	}

	idArgs := make([]any, len(ids))
	for i, id := range ids {
		idArgs[i] = id
	}
	rows, err = tx.QueryContext(ctx, fmt.Sprintf(
		`SELECT id, lead_id, campaign_id, list_id, phone, url, payload, attempts, state
		 FROM webhook_queue WHERE id IN (%s) AND state = ? ORDER BY id`,
		strings.Join(placeholders, ",")), append(idArgs, WebhookSending)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WebhookItem
	for rows.Next() {
		var it WebhookItem
		if err := rows.Scan(&it.ID, &it.LeadID, &it.CampaignID, &it.ListID, &it.Phone, &it.URL, &it.Payload, &it.Attempts, &it.State); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

// MarkWebhookSent records a successful delivery.
func (s *Store) MarkWebhookSent(ctx context.Context, id int64) error {
	now := nowStr()
	_, err := s.db.ExecContext(ctx,
		`UPDATE webhook_queue SET state = ?, attempts = attempts + 1, sent_at = ? WHERE id = ?`,
		WebhookSent, now, id)
	if err != nil {
		return fmt.Errorf("store: mark webhook %d sent: %w", id, err)
	}
	return nil
}

// MarkWebhookFailed reschedules a failed delivery with a persisted backoff.
func (s *Store) MarkWebhookFailed(ctx context.Context, id int64, nextAttempt time.Time, errMsg string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE webhook_queue SET state = ?, attempts = attempts + 1, next_attempt_at = ?, last_error = ? WHERE id = ?`,
		WebhookPending, nextAttempt.UTC().Format(timeLayout), truncate(errMsg, 500), id)
	if err != nil {
		return fmt.Errorf("store: mark webhook %d failed: %w", id, err)
	}
	return nil
}

// MarkWebhookDead gives up on a delivery after the retry budget is exhausted.
func (s *Store) MarkWebhookDead(ctx context.Context, id int64, errMsg string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE webhook_queue SET state = ?, last_error = ? WHERE id = ?`,
		WebhookDead, truncate(errMsg, 500), id)
	if err != nil {
		return fmt.Errorf("store: mark webhook %d dead: %w", id, err)
	}
	return nil
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}

// boolToInt stores a boolean flag in an INTEGER column as 0/1.
func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func scanLead(rows *sql.Rows) (*Lead, error) {
	var (
		l    Lead
		iat  sql.NullString
		upd  string
		stat string
	)
	if err := rows.Scan(&l.ID, &l.CampaignID, &l.ListID, &l.ListName, &l.Phone, &l.Name, &stat,
		&l.Attempts, &l.LastUniqueid, &iat, &upd); err != nil {
		return nil, err
	}
	l.State = LeadState(stat)
	l.UpdatedAt, _ = time.Parse(timeLayout, upd)
	if iat.Valid && iat.String != "" {
		if t, err := time.Parse(timeLayout, iat.String); err == nil {
			l.InterestedAt = &t
		}
	}
	return &l, nil
}
