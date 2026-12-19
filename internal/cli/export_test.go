package cli

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"goivr/internal/store"
)

// newExportTestApp opens a throwaway database and wires it into an app, the
// state PersistentPreRunE would produce in a real invocation.
func newExportTestApp(t *testing.T) (*app, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "export.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return &app{st: st, log: slog.Default()}, dir
}

// runExportCmd executes the export command with usage and error printing
// silenced so the returned error is the assertion target; it returns whatever
// the command printed to stdout.
func runExportCmd(t *testing.T, a *app, args ...string) (string, error) {
	t.Helper()
	cmd := newExportCmd(a)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return buf.String(), err
}

// readCSVRows parses a written export file back into rows.
func readCSVRows(t *testing.T, path string) [][]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return rows
}

// seedExportDay creates one campaign with one lead per phone and one call log
// per lead, all started inside the given UTC day, one minute apart from 09:00.
func seedExportDay(t *testing.T, st *store.Store, campaign, day string, phones []string) {
	t.Helper()
	ctx := context.Background()
	c, err := st.EnsureCampaign(ctx, campaign)
	if err != nil {
		t.Fatal(err)
	}
	dayStart, err := time.Parse("2006-01-02", day)
	if err != nil {
		t.Fatal(err)
	}
	inputs := make([]store.LeadInput, len(phones))
	for i, p := range phones {
		inputs[i] = store.LeadInput{Phone: p, Name: campaign + "-" + p}
	}
	if _, _, err := st.ImportLeads(ctx, c.ID, 0, inputs); err != nil {
		t.Fatal(err)
	}
	leads, err := st.ListLeads(ctx, store.LeadFilter{CampaignID: c.ID})
	if err != nil {
		t.Fatal(err)
	}
	for i, l := range leads {
		start := dayStart.Add(9*time.Hour + time.Duration(i)*time.Minute)
		if err := st.InsertCallLog(ctx, store.CallLog{
			CampaignID: c.ID, LeadID: l.ID,
			ActionID: fmt.Sprintf("act-%s-%d", campaign, i),
			Uniqueid: fmt.Sprintf("uid-%s-%d", campaign, i),
			Outcome:  "NO_ANSWER", HangupCause: "No answer",
			StartedAt: start, FinishedAt: start.Add(35 * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestExportFlagValidation(t *testing.T) {
	a, dir := newExportTestApp(t)
	out := filepath.Join(dir, "out.csv")

	cases := []struct {
		name string
		args []string
		want string
	}{
		{"leads mode still needs campaign", []string{"--out", out}, "--campaign is required"},
		{"date mode needs out", []string{"--since", "2026-01-15"}, "--out is required"},
		{"only-interested does not apply to calls", []string{"--since", "2026-01-15", "--only-interested", "--out", out}, "--only-interested"},
		{"malformed since", []string{"--since", "2026-13-45", "--out", out}, "--since"},
		{"malformed until", []string{"--until", "yesterday", "--out", out}, "--until"},
		{"reversed window", []string{"--since", "2026-01-16", "--until", "2026-01-15", "--out", out}, "not before"},
	}
	for _, tc := range cases {
		_, err := runExportCmd(t, a, tc.args...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to mention %q", tc.name, err, tc.want)
		}
	}
}

func TestExportCallLogsByDate(t *testing.T) {
	a, dir := newExportTestApp(t)
	st := a.st
	seedExportDay(t, st, "uno", "2026-06-01", []string{"5550000001", "5550000002", "5550000003"})
	seedExportDay(t, st, "dos", "2026-06-02", []string{"5550000004", "5550000005"})
	out := filepath.Join(dir, "dia.csv")

	// Same day on both flags: the whole UTC day, every campaign.
	printed, err := runExportCmd(t, a, "--since", "2026-06-01", "--until", "2026-06-01", "--out", out)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	if !strings.Contains(printed, "3 rows written") {
		t.Fatalf("stdout = %q, want the 3-row report", printed)
	}

	rows := readCSVRows(t, out)
	wantHeader := "id,campaign,campaign_id,list,list_id,lead_id,phone,name,action_id,uniqueid,outcome,hangup_cause,started_at,finished_at,duration_s"
	if len(rows) != 4 {
		t.Fatalf("got %d CSV rows, want 4 (header + 3 attempts)", len(rows))
	}
	if strings.Join(rows[0], ",") != wantHeader {
		t.Fatalf("header = %q, want %q", strings.Join(rows[0], ","), wantHeader)
	}
	for _, r := range rows[1:] {
		if r[1] != "uno" || !strings.HasPrefix(r[12], "2026-06-01") {
			t.Fatalf("row outside day one: %v", r)
		}
		if r[14] != "35" {
			t.Fatalf("duration_s = %q, want 35", r[14])
		}
	}

	// A full RFC3339 window trims to the minute: only the 09:01 attempt.
	window := filepath.Join(dir, "window.csv")
	if _, err := runExportCmd(t, a, "--since", "2026-06-01T09:01:00Z", "--until", "2026-06-01T09:02:00Z", "--out", window); err != nil {
		t.Fatalf("window export: %v", err)
	}
	wrows := readCSVRows(t, window)
	if len(wrows) != 2 {
		t.Fatalf("window export = %d rows, want 2 (header + the 09:01 attempt)", len(wrows))
	}
	if wrows[1][12] != "2026-06-01T09:01:00Z" {
		t.Fatalf("window row started_at = %q", wrows[1][12])
	}

	// --campaign narrows the dump while the range stays open.
	onlyDos := filepath.Join(dir, "dos.csv")
	if _, err := runExportCmd(t, a, "--campaign", "dos", "--since", "2026-06-01", "--out", onlyDos); err != nil {
		t.Fatalf("campaign export: %v", err)
	}
	drows := readCSVRows(t, onlyDos)
	if len(drows) != 3 {
		t.Fatalf("campaign export = %d rows, want 3 (header + 2 attempts)", len(drows))
	}
	for _, r := range drows[1:] {
		if r[1] != "dos" || !strings.HasPrefix(r[12], "2026-06-02") {
			t.Fatalf("campaign row outside day two: %v", r)
		}
	}
}

func TestExportLeadsModeUnchanged(t *testing.T) {
	a, dir := newExportTestApp(t)
	ctx := context.Background()
	st := a.st
	c, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ImportLeads(ctx, c.ID, 0, []store.LeadInput{
		{Phone: "600111222", Name: "Ana"},
		{Phone: "600111444", Name: "Carol"},
	}); err != nil {
		t.Fatal(err)
	}
	leads, err := st.ListLeads(ctx, store.LeadFilter{CampaignID: c.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkLeadInterested(ctx, leads[0].ID, "1699999999.42"); err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(dir, "leads.csv")
	printed, err := runExportCmd(t, a, "--campaign", "promo", "--out", out)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	if !strings.Contains(printed, "2 rows written") {
		t.Fatalf("stdout = %q, want the 2-row report", printed)
	}
	rows := readCSVRows(t, out)
	if len(rows) != 3 || strings.Join(rows[0], ",") != "phone,name,state,attempts,interested_at,last_uniqueid,list" {
		t.Fatalf("leads CSV = %v", rows)
	}
	if rows[1][2] != "INTERESTED_1" || rows[2][2] != "PENDING" {
		t.Fatalf("lead states = %v", rows)
	}
}
