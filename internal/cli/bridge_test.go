package cli

import (
	"path/filepath"
	"strings"
	"testing"

	"goivr/internal/tui"
)

// newTestBridge builds a bridge pointed at a throwaway database inside a fresh
// temporary directory, which is what the TUI does with --db.
func newTestBridge(t *testing.T) (*bridge, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "bridge.db")
	return newBridge(bridgeOptions{dbPath: path, logLvl: "error", logFmt: "text"}), path
}

// The bridge has to capture both streams and return the command's own error, so
// a form result screen shows exactly what a shell would have printed.
func TestBridgeCapturesStreamsAndError(t *testing.T) {
	b, path := newTestBridge(t)

	res := b.Run([]string{"init"})
	if res.Err != nil {
		t.Fatalf("init through the bridge: %v (stderr %q)", res.Err, res.Stderr)
	}
	if !strings.Contains(res.Stdout, "database ready: "+path) {
		t.Fatalf("stdout = %q, want it to report the database path %q", res.Stdout, path)
	}

	// A usage-level failure must come back as an error and keep the CLI's own
	// message, which is what makes the TUI unable to bypass a guard.
	bad := b.Run([]string{"lists", "pause", "--campaign", "nope", "--all"})
	if bad.Err == nil {
		t.Fatal("lists pause on a missing campaign returned no error")
	}
	if !strings.Contains(bad.Err.Error(), "nope") {
		t.Fatalf("error = %q, want it to name the missing campaign", bad.Err)
	}
}

// The bridge refuses `run` (the supervisor child owns it) and `tui` (it would
// recurse into a second event loop), and says why instead of failing obscurely.
func TestBridgeRefusesRunAndTui(t *testing.T) {
	b, _ := newTestBridge(t)
	for _, name := range []string{"run", "tui"} {
		res := b.Run([]string{name})
		if res.Err == nil {
			t.Fatalf("%s through the bridge returned no error", name)
		}
		if !strings.Contains(res.Err.Error(), name) {
			t.Errorf("error for %s = %q, want it to name the command", name, res.Err)
		}
	}
	if res := b.Run(nil); res.Err == nil {
		t.Fatal("an empty command line returned no error")
	}
}

// `status --watch` is an endless redraw loop with its own signal handler: driven
// in-process it would never return, so the bridge refuses it and points at the
// one-shot form instead of hanging the interface.
func TestBridgeRefusesStatusWatch(t *testing.T) {
	b, _ := newTestBridge(t)
	for _, args := range [][]string{
		{"status", "--campaign", "promo", "--watch"},
		{"status", "--campaign", "promo", "--watch=true"},
		{"status", "--watch", "--campaign", "promo"},
		{"status", "--campaign", "promo", "-w"},
	} {
		res := b.Run(args)
		if res.Err == nil {
			t.Fatalf("%v through the bridge returned no error", args)
		}
		msg := res.Err.Error()
		if !strings.Contains(msg, "--watch") {
			t.Errorf("error for %v = %q, want it to name --watch", args, msg)
		}
		// The message has to say what to do instead, not just refuse.
		if !strings.Contains(msg, "Overview") {
			t.Errorf("error for %v = %q, want it to point at the Overview tab", args, msg)
		}
	}
	// An explicit --watch=false is a plain one-shot read and must keep working:
	// it gets as far as resolving the campaign (which does not exist in this
	// throwaway database), so the refusal must not be what stopped it.
	if res := b.Run([]string{"init"}); res.Err != nil {
		t.Fatalf("setup: init through the bridge: %v", res.Err)
	}
	oneShot := b.Run([]string{"status", "--campaign", "promo", "--watch=false"})
	if oneShot.Err == nil {
		t.Fatal("status --campaign promo succeeded on a database with no such campaign")
	}
	if strings.Contains(oneShot.Err.Error(), "not run inside the TUI") {
		t.Fatalf("status --watch=false was refused as a watch loop: %v", oneShot.Err)
	}
	if !strings.Contains(oneShot.Err.Error(), "promo") {
		t.Errorf("status --watch=false failed with %q, want it to report the missing campaign", oneShot.Err)
	}
}

// wantsWatch is the gate behind the refusal: it must match every spelling of the
// flag pflag accepts and nothing else, or the TUI would refuse a read that is
// safe to run.
func TestWantsWatchMatchesEverySpelling(t *testing.T) {
	yes := [][]string{
		{"status", "--watch"},
		{"status", "--watch=true"},
		{"status", "--watch=1"},
		{"status", "-w"},
		{"status", "--campaign", "promo", "--watch"},
	}
	for _, args := range yes {
		if !wantsWatch(args) {
			t.Errorf("wantsWatch(%v) = false, want true", args)
		}
	}
	no := [][]string{
		{"status"},
		{"status", "--campaign", "promo"},
		{"status", "--watch=false"},
		{"status", "--watch=0"},
		{"status", "--interval", "5s"},
		{"status", "--", "--watch"},
	}
	for _, args := range no {
		if wantsWatch(args) {
			t.Errorf("wantsWatch(%v) = true, want false", args)
		}
	}
}

// Every operator command must be visible to the palette, with the flags pflag
// itself reports, so a new flag appears in the TUI with no change here.
func TestBridgeIntrospectsEveryCommandAndFlag(t *testing.T) {
	b, _ := newTestBridge(t)

	byName := map[string]tui.CommandSpec{}
	for _, spec := range b.Commands() {
		byName[strings.Join(spec.Path, " ")] = spec
	}
	for _, want := range []string{
		"init", "import", "setup", "stop", "status", "campaigns", "lists",
		"lists create", "lists pause", "lists activate", "lists archive", "lists delete",
		"leads", "calls", "lookup", "reset", "set-state", "export",
	} {
		if _, ok := byName[want]; !ok {
			t.Errorf("the command %q is missing from the bridge tree", want)
		}
	}
	// `run` is the supervisor screen and `tui` is this process: neither gets a
	// generated form.
	if _, ok := byName["run"]; ok {
		t.Error("`run` must not be offered as a bridged command")
	}
	if _, ok := byName["tui"]; ok {
		t.Error("`tui` must not be offered as a bridged command")
	}

	flags := map[string]string{}
	for _, f := range b.Flags("import") {
		flags[f.Name] = f.Type
	}
	if flags["file"] != "stringArray" {
		t.Errorf("import --file type = %q, want stringArray (the repeatable CSV flag)", flags["file"])
	}
	if flags["min-digits"] != "int" {
		t.Errorf("import --min-digits type = %q, want int", flags["min-digits"])
	}
	if flags["dry-run"] != "bool" {
		t.Errorf("import --dry-run type = %q, want bool", flags["dry-run"])
	}
	// Globals are reported but marked, so a form hides them: the session owns
	// --db, --debug, --log-level and --log-format.
	for _, f := range b.Flags("import") {
		if f.Name == "db" && !f.Global {
			t.Error("--db is not marked as a global flag")
		}
		if f.Name == "help" {
			t.Error("--help leaked into the flag introspection")
		}
	}
	if got := b.Flags("nope"); got != nil {
		t.Errorf("Flags on an unknown command = %v, want nil", got)
	}
}

// A flag added to a command must show up without touching the TUI: this is the
// property the generated forms rely on, checked against a real command.
func TestBridgeSurfacesNewFlagsAutomatically(t *testing.T) {
	b, _ := newTestBridge(t)
	spec := tui.CommandSpec{}
	for _, s := range b.Commands() {
		if strings.Join(s.Path, " ") == "import" {
			spec = s
		}
	}
	// `spec.Flags` is only populated for the commands in the tree; Commands and
	// Flags must agree on the same set of names.
	fromTree := map[string]bool{}
	for _, f := range spec.Flags {
		fromTree[f.Name] = true
	}
	fromFlags := map[string]bool{}
	for _, f := range b.Flags("import") {
		fromFlags[f.Name] = true
	}
	if len(fromTree) != len(fromFlags) {
		t.Fatalf("Commands() reported %d flags, Flags() reported %d", len(fromTree), len(fromFlags))
	}
	for name := range fromFlags {
		if !fromTree[name] {
			t.Errorf("flag --%s is missing from Commands()", name)
		}
	}
}
