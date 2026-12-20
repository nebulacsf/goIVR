package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// CampaignDeleteImpact is what `campaigns delete` reports and what --dry-run
// prints: the rows the delete removes (lists and leads, plus the live-run
// bookkeeping) and the rows it keeps (call_logs and webhook_queue, which are
// self-contained snapshots since schema v6).
type CampaignDeleteImpact struct {
	CampaignID int64
	Name       string
	Lists      int
	Leads      int
	Pending    int
	Interested int
	// Calls and webhooks are counted for the report only: since v6 neither
	// table has a foreign key to campaigns, so they survive the delete.
	Calls           int
	WebhooksPending int
}

// CampaignDeleteImpact counts what deleting a campaign would remove and what it
// would leave behind. It backs both --dry-run and the INTERESTED_1 refusal.
func (s *Store) CampaignDeleteImpact(ctx context.Context, campaignID int64) (CampaignDeleteImpact, error) {
	imp := CampaignDeleteImpact{CampaignID: campaignID}
	err := s.db.QueryRowContext(ctx, `SELECT name FROM campaigns WHERE id = ?`, campaignID).Scan(&imp.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return imp, ErrNotFound
	}
	if err != nil {
		return imp, fmt.Errorf("store: campaign %d impact: %w", campaignID, err)
	}
	if err := s.db.QueryRowContext(ctx,
		`SELECT (SELECT COUNT(*) FROM lists WHERE campaign_id = ?),
		        COUNT(*),
		        COALESCE(SUM(state = 'PENDING'), 0),
		        COALESCE(SUM(state = 'INTERESTED_1'), 0)
		   FROM leads WHERE campaign_id = ?`,
		campaignID, campaignID).
		Scan(&imp.Lists, &imp.Leads, &imp.Pending, &imp.Interested); err != nil {
		return imp, fmt.Errorf("store: campaign %d impact: %w", campaignID, err)
	}
	if err := s.db.QueryRowContext(ctx,
		`SELECT (SELECT COUNT(*) FROM call_logs WHERE campaign_id = ?),
		        (SELECT COUNT(*) FROM webhook_queue WHERE campaign_id = ? AND state IN (?, ?))`,
		campaignID, campaignID, WebhookPending, WebhookSending).
		Scan(&imp.Calls, &imp.WebhooksPending); err != nil {
		return imp, fmt.Errorf("store: campaign %d impact: %w", campaignID, err)
	}
	return imp, nil
}

// DeleteCampaign removes a campaign and, by cascade, its lists and leads. Since
// schema v6 call_logs and webhook_queue hold no foreign key to campaigns and
// carry campaign_name as a snapshot, so the call history and the pending
// webhooks of the deleted campaign survive and keep being delivered.
//
// A campaign with INTERESTED_1 leads is refused unless force is set: those rows
// are what `export --only-interested` prints, and losing them silently would be
// the one data loss this delete can still cause. A live run is not checked here
// because run_state is read with a heartbeat TTL by the caller; the cascade
// removes the row and the next heartbeat recreates it, which is why the CLI and
// the TUI refuse the delete while a heartbeat is fresh.
func (s *Store) DeleteCampaign(ctx context.Context, campaignID int64, force bool) (CampaignDeleteImpact, error) {
	imp, err := s.CampaignDeleteImpact(ctx, campaignID)
	if err != nil {
		return imp, err
	}
	if imp.Interested > 0 && !force {
		return imp, fmt.Errorf(
			"store: campaign %q has %d INTERESTED_1 lead(s): deleting it removes them from `export --only-interested` "+
				"(their call_logs and pending webhooks are kept); pass --force to delete anyway",
			imp.Name, imp.Interested)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return imp, fmt.Errorf("store: delete campaign %d: %w", campaignID, err)
	}
	defer func() { _ = tx.Rollback() }()

	// lists cascades into leads and leads into nothing else; run_state and
	// stop_request cascade from campaigns. Stated explicitly for lists so the
	// delete does not depend on the current ON DELETE clause.
	if _, err := tx.ExecContext(ctx, `DELETE FROM lists WHERE campaign_id = ?`, campaignID); err != nil {
		return imp, fmt.Errorf("store: delete lists of campaign %d: %w", campaignID, err)
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM campaigns WHERE id = ?`, campaignID)
	if err != nil {
		return imp, fmt.Errorf("store: delete campaign %d: %w", campaignID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return imp, ErrNotFound
	}
	if err := tx.Commit(); err != nil {
		return imp, fmt.Errorf("store: delete campaign %d: %w", campaignID, err)
	}
	return imp, nil
}

// RenameCampaign changes the name of a campaign. call_logs and webhook_queue
// keep the campaign_name snapshot they were written with: the rename changes
// which campaign is alive, it does not rewrite the audit trail, so a historical
// row keeps the name the campaign had when the call happened. Lists and leads
// are untouched: they hang off the id, not the name.
func (s *Store) RenameCampaign(ctx context.Context, campaignID int64, to string) error {
	to = strings.TrimSpace(to)
	if to == "" {
		return errors.New("store: campaign name is required")
	}
	if _, err := s.CampaignByName(ctx, to); err == nil {
		return fmt.Errorf("store: campaign %q already exists", to)
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE campaigns SET name = ? WHERE id = ?`, to, campaignID)
	if err != nil {
		return fmt.Errorf("store: rename campaign %d: %w", campaignID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetCampaignStatus writes the lifecycle state of a campaign. Archiving keeps
// every list, lead and log row: it only refuses to dial and to accept new
// imports, which is what `run` and `import` check.
func (s *Store) SetCampaignStatus(ctx context.Context, campaignID int64, status CampaignStatus) error {
	if !status.Valid() {
		return fmt.Errorf("store: unknown campaign status %q (valid: ACTIVE, ARCHIVED)", status)
	}
	res, err := s.db.ExecContext(ctx, `UPDATE campaigns SET status = ? WHERE id = ?`,
		string(status), campaignID)
	if err != nil {
		return fmt.Errorf("store: set campaign %d status: %w", campaignID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
