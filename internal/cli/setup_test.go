package cli

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"goivr/internal/store"
)

// newTestApp builds an app backed by a throwaway database, which is what the
// setup tests need: no logger output and a private SQLite file.
func newTestApp(t *testing.T) *app {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return &app{
		st:  st,
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func TestConfirmRunAcceptsYesInAnyCase(t *testing.T) {
	for _, input := range []string{"y\n", "Y\n", "yes\n", "YES\n", " yes \n", "Yes\n"} {
		var out bytes.Buffer
		ok, err := confirmRun(strings.NewReader(input), &out)
		if err != nil {
			t.Fatalf("confirmRun(%q): %v", input, err)
		}
		if !ok {
			t.Errorf("confirmRun(%q) = false, want true", input)
		}
		if !strings.Contains(out.String(), "start dialing?") {
			t.Errorf("confirmRun(%q) did not print the prompt: %q", input, out.String())
		}
	}
}

func TestConfirmRunRejectsEverythingElse(t *testing.T) {
	for _, input := range []string{"n\n", "no\n", "\n", "sure\n", "1\n"} {
		var out bytes.Buffer
		ok, err := confirmRun(strings.NewReader(input), &out)
		if err != nil {
			t.Fatalf("confirmRun(%q): %v", input, err)
		}
		if ok {
			t.Errorf("confirmRun(%q) = true, want false", input)
		}
	}
}

func TestConfirmRunEOFIsAnError(t *testing.T) {
	var out bytes.Buffer
	ok, err := confirmRun(strings.NewReader(""), &out)
	if err == nil {
		t.Fatal("confirmRun on empty stdin returned no error")
	}
	if ok {
		t.Error("confirmRun on empty stdin returned true")
	}
	if !strings.Contains(err.Error(), "--yes") {
		t.Errorf("error should point at --yes, got %q", err)
	}
}

func TestSetupDryRunWritesNothing(t *testing.T) {
	a := newTestApp(t)
	cmd := newSetupCmd(a)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{
		"--campaign", "promo",
		"--trunk", "SIP/Concentratrunk3",
		"--number-prefix", " 69 ",
		"--cps", "5",
		"--ami-secret", "topsecret",
		"--dry-run",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("setup --dry-run: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "dry run: nothing written") {
		t.Errorf("missing dry-run banner: %q", got)
	}
	if !strings.Contains(got, "SIP/Concentratrunk3") {
		t.Errorf("missing trunk in report: %q", got)
	}
	if !strings.Contains(got, "secret=set") {
		t.Errorf("secret should be reported as set: %q", got)
	}
	if strings.Contains(got, "topsecret") {
		t.Errorf("the AMI secret leaked into the output: %q", got)
	}

	if _, err := a.st.CampaignByName(context.Background(), "promo"); err == nil {
		t.Fatal("dry run created the campaign row")
	}
}

func TestSetupStoresConfigurationAndRunReadsIt(t *testing.T) {
	a := newTestApp(t)
	cmd := newSetupCmd(a)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{
		"--campaign", "promo",
		"--trunk", "PJSIP/troncal_salida",
		"--context", "ivr-marca1",
		"--exten", "s",
		"--number-prefix", "69",
		"--cps", "5",
		"--max-channels", "20",
		"--originator", "5551234567",
		"--webhook", "https://example.invalid/hook",
		"--ami-host", "10.0.0.10",
		"--ami-port", "5039",
		"--ami-user", "goivr",
		"--ami-secret", "stored-secret",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("setup: %v", err)
	}

	camp, err := a.st.CampaignByName(context.Background(), "promo")
	if err != nil {
		t.Fatalf("CampaignByName: %v", err)
	}
	if camp.Trunk != "PJSIP/troncal_salida" || camp.CPS != 5 || camp.MaxChannels != 20 {
		t.Errorf("dialing config not stored: %+v", camp)
	}
	if camp.NumberPrefix != "69" {
		t.Errorf("number prefix = %q, want the trimmed 69", camp.NumberPrefix)
	}
	if camp.AMI.Secret != "stored-secret" || camp.AMI.Host != "10.0.0.10" || camp.AMI.Port != 5039 {
		t.Errorf("AMI config not stored: %+v", camp.AMI)
	}
	if camp.ConfiguredAt == nil {
		t.Error("configured_at was not stamped")
	}

	// A second setup with a single flag keeps the rest of the row intact.
	again := newSetupCmd(a)
	var out2 bytes.Buffer
	again.SetOut(&out2)
	again.SetErr(io.Discard)
	again.SetArgs([]string{"--campaign", "promo", "--cps", "8"})
	if err := again.Execute(); err != nil {
		t.Fatalf("second setup: %v", err)
	}
	updated, err := a.st.CampaignByName(context.Background(), "promo")
	if err != nil {
		t.Fatalf("CampaignByName after update: %v", err)
	}
	if updated.CPS != 8 {
		t.Errorf("cps = %v, want 8", updated.CPS)
	}
	if updated.Trunk != camp.Trunk || updated.AMI.Secret != camp.AMI.Secret {
		t.Errorf("unchanged flags were reset: %+v", updated)
	}
}

func TestSetupRequiresTrunkOnNewCampaign(t *testing.T) {
	a := newTestApp(t)
	cmd := newSetupCmd(a)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--campaign", "promo", "--cps", "5"})
	err := cmd.Execute()
	if err == nil {
		t.Fatal("setup without --trunk created a campaign")
	}
	if !strings.Contains(err.Error(), "--trunk") {
		t.Errorf("error should mention --trunk, got %q", err)
	}
}
