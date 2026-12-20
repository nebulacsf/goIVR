package dialer

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"goivr/internal/store"
)

// autoResetFixture builds a campaign whose only list is ACTIVE and whose leads
// already reached a terminal outcome, which is exactly the state a run is in
// when the auto-reset policy has to decide whether to recycle.
func autoResetFixture(t *testing.T, states ...store.LeadState) (*store.Store, *store.Campaign) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "autoreset.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "auto")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	inputs := make([]store.LeadInput, 0, len(states))
	for i := range states {
		inputs = append(inputs, store.LeadInput{Phone: "60011100" + string(rune('0'+i))})
	}
	if _, _, err := st.ImportLeads(ctx, camp.ID, 0, inputs); err != nil {
		t.Fatalf("ImportLeads: %v", err)
	}
	rows, err := st.ListLeads(ctx, store.LeadFilter{CampaignID: camp.ID})
	if err != nil {
		t.Fatalf("ListLeads: %v", err)
	}
	for i, l := range rows {
		if _, err := st.DB().ExecContext(ctx,
			`UPDATE leads SET state = ?, attempts = 1 WHERE id = ?`, string(states[i]), l.ID); err != nil {
			t.Fatalf("set state %s: %v", l.Phone, err)
		}
	}
	return st, camp
}

// With auto-reset on and limit 1 the run does exactly one recycle pass and then
// ends claiming the limit; with limit 0 it never ends on its own; with
// auto-reset off it ends at once without touching a lead.
func TestMaybeAutoResetRespectsTheLimit(t *testing.T) {
	ctx := context.Background()

	t.Run("limit 1 stops after the second pass", func(t *testing.T) {
		st, camp := autoResetFixture(t, store.StateNoAnswer, store.StateBusy)
		d, err := New(Config{
			CampaignID: camp.ID, Trunk: "SIP/trunk", Context: "ivr-marca1",
			AutoReset: true, AutoResetLimit: 1,
		}, st, idleClient(), testLogger())
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		done, err := d.maybeAutoReset(ctx)
		if err != nil || done {
			t.Fatalf("first maybeAutoReset = %v, %v; want false, nil", done, err)
		}
		if got := d.AutoResets(); got != 1 {
			t.Fatalf("auto resets after the first pass = %d, want 1", got)
		}
		if got := countPending(t, st, camp.ID); got != 2 {
			t.Fatalf("pending leads after the recycle = %d, want 2", got)
		}

		done, err = d.maybeAutoReset(ctx)
		if err != nil || !done {
			t.Fatalf("second maybeAutoReset = %v, %v; want true, nil", done, err)
		}
		if !d.AutoResetLimitReached() {
			t.Error("AutoResetLimitReached = false, want true: the run stopped on the limit")
		}
		if got := d.AutoResets(); got != 1 {
			t.Errorf("auto resets = %d, want it to stay 1 (the limit refused the pass)", got)
		}
	})

	t.Run("limit 0 never ends on its own", func(t *testing.T) {
		st, camp := autoResetFixture(t, store.StateNoAnswer)
		d, err := New(Config{
			CampaignID: camp.ID, Trunk: "SIP/trunk", Context: "ivr-marca1",
			AutoReset: true, AutoResetLimit: 0,
		}, st, idleClient(), testLogger())
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		for i := 1; i <= 3; i++ {
			done, err := d.maybeAutoReset(ctx)
			if err != nil || done {
				t.Fatalf("maybeAutoReset #%d = %v, %v; want false, nil (no limit)", i, done, err)
			}
			if got := d.AutoResets(); got != int64(i) {
				t.Fatalf("auto resets = %d after %d passes, want %d", got, i, i)
			}
			// One more dial of the recycled lead ends in NO_ANSWER again, which
			// is what the next pass of the same infinite run would see.
			if _, err := st.DB().ExecContext(ctx,
				`UPDATE leads SET state = ? WHERE campaign_id = ?`,
				string(store.StateNoAnswer), camp.ID); err != nil {
				t.Fatalf("re-arm lead: %v", err)
			}
		}
		if d.AutoResetLimitReached() {
			t.Error("AutoResetLimitReached = true with limit 0, want false")
		}
	})

	t.Run("off ends the run without recycling", func(t *testing.T) {
		st, camp := autoResetFixture(t, store.StateNoAnswer)
		d, err := New(Config{
			CampaignID: camp.ID, Trunk: "SIP/trunk", Context: "ivr-marca1",
			AutoReset: false,
		}, st, idleClient(), testLogger())
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		done, err := d.maybeAutoReset(ctx)
		if err != nil || !done {
			t.Fatalf("maybeAutoReset with auto-reset off = %v, %v; want true, nil", done, err)
		}
		if got := d.AutoResets(); got != 0 {
			t.Errorf("auto resets = %d, want 0", got)
		}
		if got := countPending(t, st, camp.ID); got != 0 {
			t.Errorf("pending leads = %d, want 0 (nothing may be recycled)", got)
		}
	})
}

// The retry budget bounds the recycle: with max_attempts 1 a lead that already
// spent its attempt is not handed back to the queue, so the auto-reset cannot
// undo the policy the operator configured.
func TestMaybeAutoResetHonoursTheRetryBudget(t *testing.T) {
	ctx := context.Background()
	st, camp := autoResetFixture(t, store.StateBusy)
	d, err := New(Config{
		CampaignID: camp.ID, Trunk: "SIP/trunk", Context: "ivr-marca1",
		AutoReset: true, AutoResetLimit: 0, MaxAttempts: 1,
	}, st, idleClient(), testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	done, err := d.maybeAutoReset(ctx)
	if err != nil {
		t.Fatalf("maybeAutoReset: %v", err)
	}
	if !done {
		t.Error("maybeAutoReset = false, want true: nothing was eligible, so the run ends")
	}
	if got := countPending(t, st, camp.ID); got != 0 {
		t.Errorf("pending leads = %d, want 0 (attempts >= max_attempts)", got)
	}
}

// The policy travels in the snapshot, so a `setup` written while the run dials
// has to reach it in the next reload.
func TestApplyConfigReloadsAutoResetPolicy(t *testing.T) {
	st, camp := autoResetFixture(t, store.StateNoAnswer)
	d, err := New(Config{
		CampaignID: camp.ID, Trunk: "SIP/trunk", Context: "ivr-marca1", Exten: "s",
		AutoReset: true, AutoResetLimit: 0,
		HeartbeatInterval: 10 * time.Millisecond,
	}, st, idleClient(), testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	changes := d.ApplyConfig(&store.Campaign{
		Trunk: "SIP/trunk", Context: "ivr-marca1", Exten: "s",
		AutoReset: false, AutoResetLimit: 3,
	})
	if len(changes) != 2 {
		t.Fatalf("ApplyConfig reported %d changes, want 2: %+v", len(changes), changes)
	}
	if cfg := d.current(); cfg.AutoReset || cfg.AutoResetLimit != 3 {
		t.Fatalf("snapshot = auto_reset %v limit %d, want off/3", cfg.AutoReset, cfg.AutoResetLimit)
	}
}

func countPending(t *testing.T, st *store.Store, campaignID int64) int {
	t.Helper()
	var n int
	if err := st.DB().QueryRow(
		`SELECT COUNT(*) FROM leads WHERE campaign_id = ? AND state = ?`,
		campaignID, string(store.StatePending)).Scan(&n); err != nil {
		t.Fatalf("count pending: %v", err)
	}
	return n
}
