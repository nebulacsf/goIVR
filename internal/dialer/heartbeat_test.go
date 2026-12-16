package dialer

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"goivr/internal/ami"
	"goivr/internal/store"
)

// idleClient is an AMI client that is never connected: New only needs a
// non-nil client, and neither Snapshot nor the heartbeat touches the socket.
func idleClient() *ami.Client {
	return ami.New(ami.Config{Host: "127.0.0.1", Port: 5038, Username: "goivr", Secret: "secret"}, testLogger())
}

// Snapshot is what `goivr status` shows as "channels occupied", so it has to
// report the semaphore, not the configured cap.
func TestSnapshotReportsChannelOccupancy(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "snapshot.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "snap")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}

	d, err := New(Config{
		CampaignID:  camp.ID,
		Trunk:       "SIP/trunk",
		Context:     "ivr-marca1",
		CPS:         3,
		MaxChannels: 3,
	}, st, idleClient(), testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Two of the three channels are taken, as they would be mid-call.
	if err := d.slots.Acquire(ctx); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if err := d.slots.Acquire(ctx); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	snap := d.Snapshot()
	if snap.SlotsUsed != 2 || snap.MaxChannels != 3 || snap.CPS != 3 {
		t.Fatalf("snapshot = %+v, want 2/3 slots at 3 cps", snap)
	}

	d.slots.Release()
	d.slots.Release()
	if got := d.Snapshot().SlotsUsed; got != 0 {
		t.Fatalf("slots used = %d after releasing both, want 0", got)
	}
}

// The heartbeat is the only way another process can see this run, and a clean
// exit must delete it: a row left behind is a run that looks alive forever.
func TestHeartbeatIsPublishedAndCleared(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "beat.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "beat")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}

	d, err := New(Config{
		CampaignID:        camp.ID,
		Trunk:             "SIP/trunk",
		Context:           "ivr-marca1",
		MaxChannels:       7,
		HeartbeatInterval: 10 * time.Millisecond,
	}, st, idleClient(), testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	d.originated.Store(4)
	d.completed.Store(1)
	d.slots.Acquire(ctx)

	d.publishHeartbeat(ctx)
	rows, err := st.ListRunStates(ctx, camp.ID)
	if err != nil {
		t.Fatalf("ListRunStates: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("run_state rows = %d, want 1", len(rows))
	}
	if rows[0].Originated != 4 || rows[0].Completed != 1 || rows[0].SlotsUsed != 1 || rows[0].MaxChannels != 7 {
		t.Fatalf("heartbeat = %+v, want the live counters", rows[0])
	}

	d.clearHeartbeat()
	if rows, err = st.ListRunStates(ctx, camp.ID); err != nil || len(rows) != 0 {
		t.Fatalf("run_state rows after clear = %+v, err=%v, want none", rows, err)
	}
	d.slots.Release()
}
