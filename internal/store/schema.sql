-- goivr schema (SQLite 3).
--
-- Every timestamp is stored as RFC3339 UTC text ("2006-01-02T15:04:05Z"), so
-- lexicographic ordering equals chronological ordering and comparisons in
-- WHERE clauses need no date parsing.
--
-- The model has two levels, as in Vicidial:
--
--   campaigns  configuration that never changes (trunk, CPS, webhook, AMI) and
--              the unit `run` and `stop` operate on. `campaigns delete` removes
--              the row and cascades into its lists and leads, but the call
--              history must survive that, so `call_logs` and `webhook_queue`
--              keep campaign_id as an informative reference and carry the
--              campaign name inside the row.
--   lists      one upload of leads inside a campaign (a day, a batch, a
--              provider). `status` decides whether its PENDING leads may be
--              dialed: only `lists.status = 'ACTIVE'` is eligible.
--
-- Deletion is what shapes the foreign keys below: `lists delete` removes the
-- list and cascades into its leads, but the audit trail must survive that, so
-- `call_logs` and `webhook_queue` are self-contained snapshots that carry the
-- phone, the name and the list id inside the row and point at no lead at all.

-- One row per campaign holds the whole `setup` configuration: the dialing
-- parameters, the webhook wiring and the AMI credentials. `run` only reads this
-- row, so a campaign can be prepared without originating a single call.
-- Durations are stored as integer seconds and rebuilt on read; configured_at is
-- NULL until `goivr setup` writes the row for the first time.
--
-- `status` is the campaign lifecycle: ACTIVE (normal) or ARCHIVED (kept for the
-- record, refused by run and import). `max_attempts` and `retry_outcomes` are
-- the retry policy applied when a run starts: with max_attempts > 0 the leads in
-- retry_outcomes whose attempts counter is still below it go back to PENDING.
--
-- `auto_reset` and `auto_reset_limit` are the auto-reset policy: when a run has
-- no PENDING lead left and no call in flight, the leads of the ACTIVE lists that
-- are not PENDING/INTERESTED_1/ANSWERED_NO_DTMF go back to PENDING and the same
-- run keeps dialing. auto_reset_limit counts those recycle passes per execution:
-- 0 means no limit, so the run only ends with `goivr stop`, a signal or an
-- aborting error.
CREATE TABLE IF NOT EXISTS campaigns (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    name            TEXT    NOT NULL UNIQUE,
    trunk           TEXT    NOT NULL DEFAULT '',
    context         TEXT    NOT NULL DEFAULT 'ivr-marca1',
    exten           TEXT    NOT NULL DEFAULT 's',
    webhook_url     TEXT    NOT NULL DEFAULT '',
    cps             REAL    NOT NULL DEFAULT 1,
    max_channels    INTEGER NOT NULL DEFAULT 10,
    number_prefix   TEXT    NOT NULL DEFAULT '',
    originator      TEXT    NOT NULL DEFAULT '',
    batch_size      INTEGER NOT NULL DEFAULT 0,
    drain_timeout_s INTEGER NOT NULL DEFAULT 60,
    call_timeout_s  INTEGER NOT NULL DEFAULT 120,
    webhook_workers INTEGER NOT NULL DEFAULT 4,
    ami_host        TEXT    NOT NULL DEFAULT '127.0.0.1',
    ami_port        INTEGER NOT NULL DEFAULT 5038,
    ami_user        TEXT    NOT NULL DEFAULT 'goivr',
    ami_secret      TEXT    NOT NULL DEFAULT '',
    configured_at   TEXT,
    status          TEXT    NOT NULL DEFAULT 'ACTIVE',
    max_attempts    INTEGER NOT NULL DEFAULT 0,
    retry_outcomes  TEXT    NOT NULL DEFAULT 'BUSY,NO_ANSWER',
    auto_reset      INTEGER NOT NULL DEFAULT 1,
    auto_reset_limit INTEGER NOT NULL DEFAULT 0,
    created_at      TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
);

-- One row per uploaded batch of leads. The name is unique inside a campaign
-- only: two campaigns may both have a list called "2026-06-01". `status` is
-- ACTIVE (dialable), PAUSED (kept, temporarily not dialed) or ARCHIVED (kept
-- for the record, terminal). Deleting a list is a real delete that cascades
-- into its leads and leaves call_logs and webhook_queue untouched.
CREATE TABLE IF NOT EXISTS lists (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    campaign_id INTEGER NOT NULL REFERENCES campaigns (id) ON DELETE CASCADE,
    name        TEXT    NOT NULL,
    status      TEXT    NOT NULL DEFAULT 'ACTIVE',
    source      TEXT    NOT NULL DEFAULT '',
    created_at  TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
    updated_at  TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
    UNIQUE (campaign_id, name)
);

-- One row per phone number inside a list. UNIQUE(list_id, phone) is the
-- deduplication key used by `goivr import`: the same number may be called
-- again in a later list of the same campaign, which is the whole point of
-- daily uploads. campaign_id stays denormalized so campaign-wide reporting
-- stays a single index scan, and (list_id, state) is the index that makes
-- "give me the next pending leads" cheap.
CREATE TABLE IF NOT EXISTS leads (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    campaign_id   INTEGER NOT NULL REFERENCES campaigns (id) ON DELETE CASCADE,
    list_id       INTEGER NOT NULL REFERENCES lists (id) ON DELETE CASCADE,
    phone         TEXT    NOT NULL,
    name          TEXT    NOT NULL DEFAULT '',
    state         TEXT    NOT NULL DEFAULT 'PENDING',
    attempts      INTEGER NOT NULL DEFAULT 0,
    last_uniqueid TEXT    NOT NULL DEFAULT '',
    interested_at TEXT,
    updated_at    TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
    UNIQUE (list_id, phone)
);

-- Append-only audit trail: one row per dial attempt. It is a self-contained
-- fact, not a child of the lead: phone, name and list_id are snapshots taken
-- at dial time, so the log outlives `lists delete` and keeps answering "what
-- happened to this number". lead_id is kept as an informative reference with
-- no foreign key, precisely so the deletion cannot cascade into the log.
-- campaign_id is informative for the same reason and campaign_name is the
-- snapshot that keeps the row readable after `campaigns delete`.
CREATE TABLE IF NOT EXISTS call_logs (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    campaign_id  INTEGER NOT NULL DEFAULT 0,
    campaign_name TEXT   NOT NULL DEFAULT '',
    list_id      INTEGER NOT NULL DEFAULT 0,
    lead_id      INTEGER NOT NULL DEFAULT 0,
    phone        TEXT    NOT NULL DEFAULT '',
    name         TEXT    NOT NULL DEFAULT '',
    action_id    TEXT    NOT NULL DEFAULT '',
    uniqueid     TEXT    NOT NULL DEFAULT '',
    outcome      TEXT    NOT NULL DEFAULT '',
    hangup_cause TEXT    NOT NULL DEFAULT '',
    started_at   TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
    finished_at  TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
);

-- Durable outbox: a webhook for an interested lead is written here in the
-- same code path that marks the lead INTERESTED_1, so a crash or a dead
-- endpoint can never lose the lead. Workers claim rows by
-- (state, next_attempt_at) and retry with a persisted backoff. url, phone and
-- payload all travel inside the row and there is no foreign key to leads, so a
-- job queued for a since-deleted list is still delivered.
CREATE TABLE IF NOT EXISTS webhook_queue (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    lead_id         INTEGER NOT NULL DEFAULT 0,
    campaign_id     INTEGER NOT NULL DEFAULT 0,
    campaign_name   TEXT    NOT NULL DEFAULT '',
    list_id         INTEGER NOT NULL DEFAULT 0,
    list_name       TEXT    NOT NULL DEFAULT '',
    phone           TEXT    NOT NULL,
    url             TEXT    NOT NULL DEFAULT '',
    payload         TEXT    NOT NULL,
    attempts        INTEGER NOT NULL DEFAULT 0,
    state           TEXT    NOT NULL DEFAULT 'PENDING',
    next_attempt_at TEXT    NOT NULL,
    sent_at         TEXT,
    last_error      TEXT    NOT NULL DEFAULT '',
    created_at      TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
);

-- Live heartbeat of every `goivr run` process. One row per (campaign, pid),
-- rewritten every few seconds with the counters that only exist inside the
-- process: the channel semaphore occupancy and the originated calls. `status`
-- reads it to tell "lead claimed from SQLite" apart from "channel actually in
-- flight", and to notice a dead or duplicated run. The row is deleted on a
-- clean exit, so a stale heartbeat always means a process that died.
CREATE TABLE IF NOT EXISTS run_state (
    campaign_id  INTEGER NOT NULL REFERENCES campaigns (id) ON DELETE CASCADE,
    pid          INTEGER NOT NULL,
    started_at   TEXT    NOT NULL,
    heartbeat_at TEXT    NOT NULL,
    originated   INTEGER NOT NULL DEFAULT 0,
    interested   INTEGER NOT NULL DEFAULT 0,
    completed    INTEGER NOT NULL DEFAULT 0,
    in_flight    INTEGER NOT NULL DEFAULT 0,
    slots_used   INTEGER NOT NULL DEFAULT 0,
    max_channels INTEGER NOT NULL DEFAULT 0,
    run_id       INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (campaign_id, pid)
);

-- Durable record of every `goivr run`, one row per execution. run_state is the
-- 5-second heartbeat and is deleted on exit; this table is its archive: it
-- keeps what happened after the process is gone (who stopped it and why, how
-- many calls it originated, how many callees pressed 1).
--
-- A row with finished_at IS NULL is either a run still dialing or a process
-- that was killed: the reader tells them apart by comparing heartbeat_at
-- against the heartbeat TTL and labels the second CRASHED. campaign_name is a
-- snapshot, like in call_logs and webhook_queue, so the history survives
-- `campaigns delete`.
CREATE TABLE IF NOT EXISTS runs (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    campaign_id   INTEGER NOT NULL DEFAULT 0,
    campaign_name TEXT    NOT NULL DEFAULT '',
    pid           INTEGER NOT NULL DEFAULT 0,
    started_at    TEXT    NOT NULL,
    heartbeat_at  TEXT    NOT NULL,
    finished_at   TEXT,
    status        TEXT    NOT NULL DEFAULT 'RUNNING',
    stop_reason   TEXT    NOT NULL DEFAULT '',
    stop_by       TEXT    NOT NULL DEFAULT '',
    originated    INTEGER NOT NULL DEFAULT 0,
    interested    INTEGER NOT NULL DEFAULT 0,
    completed     INTEGER NOT NULL DEFAULT 0,
    cps           REAL    NOT NULL DEFAULT 0,
    max_channels  INTEGER NOT NULL DEFAULT 0,
    auto_resets   INTEGER NOT NULL DEFAULT 0
);

-- External stop channel: `goivr stop` writes one row per campaign and the `run`
-- of that campaign polls it and cancels its context, which triggers the same
-- graceful shutdown a SIGTERM does (stop originating, drain live channels,
-- flush the webhook queue). It lives in SQLite and not in a signal because the
-- run may be inside a container, a screen session or a systemd unit owned by
-- another user: the database is the one thing both processes share. The row
-- survives a restart until the target run consumes it; a run ignores any
-- request older than its own start time, so a stale mark can never stop a
-- later run.
CREATE TABLE IF NOT EXISTS stop_request (
    campaign_id  INTEGER PRIMARY KEY REFERENCES campaigns (id) ON DELETE CASCADE,
    requested_at TEXT    NOT NULL,
    requested_by TEXT    NOT NULL DEFAULT '',
    reason       TEXT    NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_leads_campaign_state ON leads (campaign_id, state);
CREATE INDEX IF NOT EXISTS idx_leads_list_state     ON leads (list_id, state);
CREATE INDEX IF NOT EXISTS idx_lists_campaign_status ON lists (campaign_id, status);
CREATE INDEX IF NOT EXISTS idx_call_logs_lead       ON call_logs (lead_id);
CREATE INDEX IF NOT EXISTS idx_call_logs_uniqueid   ON call_logs (uniqueid);
CREATE INDEX IF NOT EXISTS idx_call_logs_campaign_started ON call_logs (campaign_id, started_at);
CREATE INDEX IF NOT EXISTS idx_call_logs_campaign_phone   ON call_logs (campaign_id, phone);
-- Covers the per-list call counter of Store.ListRows (the LISTS block of the
-- Overview) and the impact reports of `lists delete` and `campaigns delete`.
-- Without it every list costs a full scan of call_logs, so a campaign with two
-- lists re-scanned the whole table on every refresh of the dashboard.
CREATE INDEX IF NOT EXISTS idx_call_logs_list             ON call_logs (list_id);
-- Covers the hangup-cause ranking of one campaign (Store.TopHangupCauses): the
-- aggregate is answered by an index-only scan, already ordered by cause, so a
-- table that grows while a run is dialing does not turn the dashboard read into
-- a full scan.
CREATE INDEX IF NOT EXISTS idx_call_logs_campaign_cause   ON call_logs (campaign_id, hangup_cause);
CREATE INDEX IF NOT EXISTS idx_webhook_queue_due    ON webhook_queue (state, next_attempt_at);
-- Per-campaign counts of the outbox (`ListCampaigns`, `CampaignDeleteImpact`):
-- an index-only scan instead of walking every queued row of the campaign.
CREATE INDEX IF NOT EXISTS idx_webhook_queue_campaign_state ON webhook_queue (campaign_id, state);
CREATE INDEX IF NOT EXISTS idx_webhook_queue_lead   ON webhook_queue (lead_id);
CREATE INDEX IF NOT EXISTS idx_run_state_heartbeat  ON run_state (heartbeat_at);
CREATE INDEX IF NOT EXISTS idx_runs_campaign_started ON runs (campaign_id, started_at DESC);
CREATE INDEX IF NOT EXISTS idx_stop_request_at      ON stop_request (requested_at);
