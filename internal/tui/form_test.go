package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

// formFor builds a form from literal flag specs, the way newFormPanel builds it
// from pflag introspection, and returns the panel plus its fields by flag name.
func formFor(t *testing.T, path []string, specs []FlagSpec, preset map[string]string) (*Model, *formPanel, map[string]*formField) {
	t.Helper()
	b := &fakeBridge{flags: map[string][]FlagSpec{strings.Join(path, " "): specs}}
	m := testModel(t, b)
	form := newFormPanel(m, path, strings.Join(path, " "), preset)
	byName := make(map[string]*formField, len(form.fields))
	for _, f := range form.fields {
		byName[f.spec.Name] = f
	}
	return m, form, byName
}

// Every flag of the command becomes a field, so a flag added to the CLI later
// appears in the form without a change here. Global flags are the exception:
// the session owns --db, --debug and friends.
func TestFormShowsEveryNonGlobalFlag(t *testing.T) {
	specs := []FlagSpec{
		{Name: "campaign", Type: "string", Usage: "campaign id or name (required)"},
		{Name: "include-interested", Type: "bool", Default: "false", Usage: "also reset INTERESTED_1"},
		{Name: "state", Type: "stringSlice", Usage: "only reset these states"},
		{Name: "dry-run", Type: "bool", Default: "false", Usage: "print without writing"},
		{Name: "db", Type: "string", Default: "./goivr.db", Global: true},
	}
	m, form, byName := formFor(t, []string{"reset"}, specs, nil)
	if _, ok := m.top().(*campaignsPanel); !ok {
		t.Fatalf("newFormPanel pushed a screen: %T", m.top())
	}
	if len(form.fields) != 4 {
		t.Fatalf("form has %d fields, want 4 (the global --db is hidden)", len(form.fields))
	}
	if _, hidden := byName["db"]; hidden {
		t.Error("the global --db leaked into the form")
	}
	// Required flags come first and booleans last, so `reset` opens on --campaign.
	if form.fields[0].spec.Name != "campaign" || !form.fields[0].required {
		t.Errorf("first field = %q (required %v), want the required --campaign", form.fields[0].spec.Name, form.fields[0].required)
	}
	last := form.fields[len(form.fields)-1]
	if !last.isBool {
		t.Errorf("last field = %q, want a boolean switch", last.spec.Name)
	}
}

// An untouched form sends nothing but the command path: the CLI defaults apply
// exactly as they would from a shell.
func TestFormArgsOmitsUntouchedFields(t *testing.T) {
	specs := []FlagSpec{
		{Name: "campaign", Type: "string"},
		{Name: "dry-run", Type: "bool", Default: "false"},
		{Name: "cps", Type: "float64", Default: "1"},
	}
	_, form, _ := formFor(t, []string{"setup"}, specs, nil)
	if got := formArgs(form.path, form.fields); len(got) != 1 || got[0] != "setup" {
		t.Fatalf("formArgs on an untouched form = %v, want just [setup]", got)
	}
}

// A boolean is only emitted when it is true: that is both what `--flag` and
// `--flag=true` mean, and it keeps the assembled command line readable.
func TestFormArgsEmitsBooleansOnlyWhenTrue(t *testing.T) {
	specs := []FlagSpec{
		{Name: "campaign", Type: "string"},
		{Name: "dry-run", Type: "bool", Default: "false"},
		{Name: "force", Type: "bool", Default: "false"},
	}
	_, form, byName := formFor(t, []string{"reset"}, specs, map[string]string{"campaign": "promo"})
	byName["dry-run"].touched = true
	byName["dry-run"].value = true
	byName["force"].touched = true
	byName["force"].value = false

	got := strings.Join(formArgs(form.path, form.fields), " ")
	want := "reset --campaign promo --dry-run"
	if got != want {
		t.Fatalf("formArgs = %q, want %q", got, want)
	}
}

// A repeatable flag is spelled once per entry, which is what pflag's
// stringSlice/stringArray accepts on the command line.
func TestFormArgsRepeatsSliceFlagsPerEntry(t *testing.T) {
	specs := []FlagSpec{
		{Name: "campaign", Type: "string"},
		{Name: "state", Type: "stringSlice"},
		{Name: "file", Type: "stringArray"},
	}
	preset := map[string]string{
		"campaign": "promo",
		"state":    "BUSY, NO_ANSWER",
		"file":     "leads.csv, more.csv",
	}
	_, form, _ := formFor(t, []string{"reset"}, specs, preset)
	args := formArgs(form.path, form.fields)

	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--campaign promo",
		"--state BUSY", "--state NO_ANSWER",
		"--file leads.csv", "--file more.csv",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("formArgs = %q, want it to contain %q", joined, want)
		}
	}
	if strings.Contains(joined, ",") {
		t.Errorf("formArgs = %q: a comma survived the split", joined)
	}
}

// The required map is curated from the flags' own usage text, and it is what
// turns an empty field into a message before the command runs.
func TestValidateRequiredNamesTheMissingFlag(t *testing.T) {
	specs := []FlagSpec{
		{Name: "campaign", Type: "string"},
		{Name: "list", Type: "string"},
		{Name: "dry-run", Type: "bool"},
	}
	_, form, byName := formFor(t, []string{"lists", "delete"}, specs, map[string]string{"list": "2026-06-01"})
	err := validateRequired(form.path, form.fields)
	if err == nil {
		t.Fatal("validateRequired accepted a form with no --campaign")
	}
	if !strings.Contains(err.Error(), "--campaign") {
		t.Fatalf("error = %q, want it to name --campaign", err)
	}
	byName["campaign"].ti.SetValue("promo")
	if err := validateRequired(form.path, form.fields); err != nil {
		t.Fatalf("validateRequired rejected a complete form: %v", err)
	}
}

// set-state accepts either --phone or --lead-id, and export either --campaign or
// a date window: the OR pairs are what keep the curated map honest.
func TestValidateRequiredHonoursEitherOrPairs(t *testing.T) {
	specs := []FlagSpec{
		{Name: "lead-id", Type: "string"},
		{Name: "phone", Type: "string"},
		{Name: "campaign", Type: "string"},
		{Name: "state", Type: "string"},
	}
	_, form, byName := formFor(t, []string{"set-state"}, specs, map[string]string{"state": "PENDING"})
	if err := validateRequired(form.path, form.fields); err == nil {
		t.Fatal("validateRequired accepted set-state with neither --phone nor --lead-id")
	}
	byName["lead-id"].ti.SetValue("42")
	if err := validateRequired(form.path, form.fields); err != nil {
		t.Fatalf("validateRequired rejected set-state with --lead-id: %v", err)
	}
}

// Submitting an incomplete form must not reach the bridge: the operator gets the
// message in the form itself, and nothing runs.
func TestFormSubmitBlocksAnIncompleteForm(t *testing.T) {
	b := &fakeBridge{flags: map[string][]FlagSpec{
		"lists pause": {{Name: "campaign", Type: "string", Usage: "campaign id or name (required)"}},
	}}
	m := testModel(t, b)
	form := newFormPanel(m, []string{"lists", "pause"}, "lists pause", nil)
	m.push(form)

	press(m, "ctrl+s")
	if form.err == "" {
		t.Fatal("ctrl+s on an empty required form set no error")
	}
	if len(b.ran) != 0 {
		t.Fatalf("the bridge ran %v, want nothing on an incomplete form", b.ran)
	}
	if _, still := m.top().(*formPanel); !still {
		t.Fatalf("an incomplete submit left the form: %T", m.top())
	}
}

// A complete form goes through the bridge with the exact command line the CLI
// would have received.
func TestFormSubmitSendsTheAssembledCommandLine(t *testing.T) {
	b := &fakeBridge{flags: map[string][]FlagSpec{
		"reset": {
			{Name: "campaign", Type: "string"},
			{Name: "dry-run", Type: "bool", Default: "false"},
		},
	}}
	m := testModel(t, b)
	form := newFormPanel(m, []string{"reset"}, "reset", map[string]string{"campaign": "promo"})
	m.push(form)

	cmd := press(m, "ctrl+s")
	if cmd == nil {
		t.Fatal("ctrl+s on a complete form returned no command")
	}
	msg, ok := cmd().(cmdDoneMsg)
	if !ok {
		t.Fatalf("the form returned %T, want a cmdDoneMsg", cmd())
	}
	if got, want := strings.Join(msg.res.Args, " "), "reset --campaign promo"; got != want {
		t.Fatalf("bridge received %q, want %q", got, want)
	}
	if msg.label != "reset" {
		t.Errorf("result label = %q, want the command path", msg.label)
	}
}

// Esc leaves the form without sending anything, so a half-filled setup never
// writes to the database by accident.
func TestFormEscCancelsWithoutRunning(t *testing.T) {
	b := &fakeBridge{flags: map[string][]FlagSpec{
		"setup": {{Name: "campaign", Type: "string"}},
	}}
	m := testModel(t, b)
	m.push(newFormPanel(m, []string{"setup"}, "setup", map[string]string{"campaign": "promo"}))

	press(m, "esc")
	if _, ok := m.top().(*campaignsPanel); !ok {
		t.Fatalf("esc left %T on top, want the campaigns table", m.top())
	}
	if len(b.ran) != 0 {
		t.Fatalf("esc ran %v, want nothing", b.ran)
	}
}

// A command without flags opens with the cursor already on the run row: the
// terminal may swallow ctrl+s, so enter has to be enough to send it. Other
// printable keys stay swallowed instead of indexing an empty field slice.
func TestFormWithoutFlagsOpensOnTheRunRow(t *testing.T) {
	b := &fakeBridge{flags: map[string][]FlagSpec{"campaigns": nil}}
	m := testModel(t, b)
	form := newFormPanel(m, []string{"campaigns"}, "campaigns", nil)
	m.push(form)
	if !form.runFocused() {
		t.Fatalf("a flagless form opened at focus %d, want the run row", form.focus)
	}
	for _, k := range []string{"x", "tab", "shift+tab"} {
		press(m, k)
		if len(b.ran) != 0 {
			t.Fatalf("%q ran %v, want nothing", k, b.ran)
		}
	}
	cmd := press(m, "enter")
	if cmd == nil {
		t.Fatal("enter on the run row of a flagless form returned no command")
	}
	cmd()
	if len(b.ran) != 1 || strings.Join(b.ran[0], " ") != "campaigns" {
		t.Fatalf("enter on the run row ran %v, want the campaigns command", b.ran)
	}
}

// The run row is the last stop of the focus cycle, and it is reachable with the
// plain navigation keys: one tab past the last field, or shift+tab from the
// first. From there shift+tab lands on the last flag, which is the boolean
// --dry-run of `setup`. That boolean used to call Focus() on a textinput that
// was never built and panicked; it must be reachable and toggleable.
func TestFormWrapsBackOntoBooleanFieldWithoutPanicking(t *testing.T) {
	specs := []FlagSpec{
		{Name: "campaign", Type: "string", Usage: "campaign id or name"},
		{Name: "trunk", Type: "string"},
		{Name: "cps", Type: "float64", Default: "1"},
		{Name: "dry-run", Type: "bool", Default: "false"},
	}
	m, form, byName := formFor(t, []string{"setup"}, specs, nil)
	m.push(form)
	if form.fields[0].spec.Name != "campaign" {
		t.Fatalf("setup opens on %q, want the --campaign text field", form.fields[0].spec.Name)
	}

	// shift+tab (and up) from the first field wraps to the run row, the extra
	// stop the cycle gained so the form can be sent without ctrl+s.
	for _, k := range []string{"shift+tab", "up"} {
		press(m, k)
		if !form.runFocused() {
			t.Fatalf("%s from the first field focused field %d, want the run row", k, form.focus)
		}
		press(m, "tab")
		if got := form.fields[form.focus].spec.Name; got != "campaign" {
			t.Fatalf("tab from the run row focused %q, want the first text field", got)
		}
		if !form.fields[form.focus].hasInput {
			t.Error("the focused text field is not marked as owning an input")
		}
	}

	// One more shift+tab from the run row lands on the boolean at the end.
	press(m, "shift+tab")
	press(m, "shift+tab")
	if got := form.fields[form.focus].spec.Name; got != "dry-run" {
		t.Fatalf("shift+tab from the run row focused %q, want the --dry-run switch", got)
	}
	if form.fields[form.focus].hasInput {
		t.Fatalf("the boolean field %q claims a textinput", form.fields[form.focus].spec.Name)
	}

	// Space and enter both flip the switch, and the value is what formArgs reads.
	press(m, " ")
	if !byName["dry-run"].value {
		t.Fatal("space did not turn --dry-run on")
	}
	press(m, "enter")
	if byName["dry-run"].value {
		t.Fatal("enter did not turn --dry-run back off")
	}
	press(m, "enter")
	if !byName["dry-run"].value || !byName["dry-run"].touched {
		t.Fatalf("enter left --dry-run at value=%v touched=%v, want true/true",
			byName["dry-run"].value, byName["dry-run"].touched)
	}
	if got := strings.Join(formArgs(form.path, form.fields), " "); got != "setup --dry-run" {
		t.Fatalf("formArgs = %q, want %q", got, "setup --dry-run")
	}

	// Moving forward from the boolean lands on the run row, and one more tab
	// wraps to the first text field and gives its cursor back, with no panic on
	// the way.
	press(m, "tab")
	if !form.runFocused() {
		t.Fatalf("tab from the boolean focused field %d, want the run row", form.focus)
	}
	press(m, "tab")
	if got := form.fields[form.focus].spec.Name; got != "campaign" {
		t.Fatalf("tab from the run row focused %q, want the first text field", got)
	}
	if !form.fields[form.focus].hasInput {
		t.Error("the focused text field is not marked as owning an input")
	}
}

// A form is sent from the run row with enter or space, with no control key at
// all, because those are the two keys every terminal delivers.
func TestFormSubmitsFromTheRunRowWithEnterOrSpace(t *testing.T) {
	for _, key := range []string{"enter", " "} {
		b := &fakeBridge{flags: map[string][]FlagSpec{
			"reset": {
				{Name: "campaign", Type: "string"},
				{Name: "dry-run", Type: "bool", Default: "false"},
			},
		}}
		m := testModel(t, b)
		form := newFormPanel(m, []string{"reset"}, "reset", map[string]string{"campaign": "promo"})
		m.push(form)
		// campaign is focused first and dry-run comes second; one tab from the
		// switch is the run row.
		press(m, "tab", "tab")
		if !form.runFocused() {
			t.Fatalf("focus after tabbing past the last field is %d, want the run row", form.focus)
		}
		cmd := press(m, key)
		if cmd == nil {
			t.Fatalf("%q on the run row returned no command", key)
		}
		cmd()
		if len(b.ran) != 1 {
			t.Fatalf("%q on the run row ran %v, want the command once", key, b.ran)
		}
		if got, want := strings.Join(b.ran[0], " "), "reset --campaign promo"; got != want {
			t.Fatalf("%q on the run row sent %q, want %q", key, got, want)
		}
	}
}

// A run row that is not focused shows how to reach it, and the form view keeps
// rendering both the fields and the row.
func TestFormViewShowsTheRunRow(t *testing.T) {
	m, form, _ := formFor(t, []string{"lists", "pause"}, []FlagSpec{
		{Name: "campaign", Type: "string", Usage: "campaign id or name (required)"},
	}, nil)
	m.push(form)
	view := form.view(m)
	if !strings.Contains(view, "▶ run") {
		t.Errorf("form view does not show the run row:\n%s", view)
	}
	// Focusing the row must keep it inside the window even on a short terminal.
	m.h = 12
	form.focusField(len(form.fields))
	if view := form.view(m); !strings.Contains(view, "▶ run") {
		t.Errorf("a focused run row fell out of the view:\n%s", view)
	}
}

// A form whose every flag is a boolean used to panic on open: the initial focus
// called Focus() on the first field's empty textinput.
func TestFormOfOnlyBooleansOpens(t *testing.T) {
	specs := []FlagSpec{
		{Name: "force", Type: "bool", Default: "false"},
		{Name: "dry-run", Type: "bool", Default: "false"},
	}
	m, form, byName := formFor(t, []string{"lists", "delete"}, specs, nil)
	m.push(form)
	if form.focus != 0 {
		t.Fatalf("form opened at field %d, want the first switch", form.focus)
	}
	press(m, "tab")
	press(m, " ")
	if !byName["force"].value && !byName["dry-run"].value {
		t.Fatal("space on the second switch toggled nothing")
	}
	// No text field exists, so the form must render without touching any.
	if view := form.view(m); !strings.Contains(view, "[x]") {
		t.Errorf("form view does not mark the toggled switch:\n%s", view)
	}
}

// A boolean set in the preset arrives on, and one left untouched keeps the
// pflag default, so a prefilled `setup` form sends what it shows.
func TestFormBooleanPresetIsParsed(t *testing.T) {
	specs := []FlagSpec{
		{Name: "campaign", Type: "string"},
		{Name: "dry-run", Type: "bool", Default: "false"},
		{Name: "force", Type: "bool", Default: "true"},
	}
	_, form, byName := formFor(t, []string{"reset"}, specs, map[string]string{"dry-run": "true"})
	if !byName["dry-run"].value || !byName["dry-run"].touched {
		t.Errorf("preset true left the switch at value=%v touched=%v", byName["dry-run"].value, byName["dry-run"].touched)
	}
	if !byName["force"].value {
		t.Error("a bool flag defaulting to true opened switched off")
	}
	if !strings.Contains(strings.Join(formArgs(form.path, form.fields), " "), "--dry-run") {
		t.Errorf("formArgs = %v, want it to carry --dry-run", formArgs(form.path, form.fields))
	}
}

// The form view must stay inside the width it is given and must show the command
// line it is about to send, which is the operator's only preview.
func TestFormViewShowsTheCommandLineAndErrors(t *testing.T) {
	m := testModel(t, &fakeBridge{})
	form := newFormPanel(m, []string{"lists", "pause"}, "lists pause", nil)
	form.err = "--campaign is required"
	view := form.view(m)
	if !strings.Contains(view, "goivr lists pause") {
		t.Errorf("form view does not show the command line:\n%s", view)
	}
	if !strings.Contains(view, "--campaign is required") {
		t.Errorf("form view does not show the validation error:\n%s", view)
	}
	for _, line := range strings.Split(view, "\n") {
		if n := len([]rune(line)); n > m.bodyWidth()+8 {
			t.Errorf("form line is %d runes wide, wider than the %d-column body: %q", n, m.bodyWidth(), line)
		}
	}
}

// The result screen prints exactly what the command printed, plus its status,
// and a failure keeps the error message visible.
func TestResultPanelRendersCapturedOutputStreams(t *testing.T) {
	ok := resultLines("lists pause", Result{
		Args:   []string{"lists", "pause", "--campaign", "promo", "--list", "2026-06-01"},
		Stdout: "list 2026-06-01 (id 3) ACTIVE -> PAUSED\n",
		Stderr: "warning: nothing\n",
	})
	joined := strings.Join(ok, "\n")
	for _, want := range []string{"$ goivr lists pause", "status: OK", "ACTIVE -> PAUSED", "warning: nothing"} {
		if !strings.Contains(joined, want) {
			t.Errorf("result output does not contain %q:\n%s", want, joined)
		}
	}

	bad := resultLines("lists delete", Result{
		Args: []string{"lists", "delete", "--campaign", "promo", "--list", "x"},
		Err:  errString("store: list has 3 INTERESTED_1 lead(s)"),
	})
	joinedBad := strings.Join(bad, "\n")
	if !strings.Contains(joinedBad, "status: ERROR") {
		t.Errorf("a failed command is not marked ERROR:\n%s", joinedBad)
	}
	if !strings.Contains(joinedBad, "INTERESTED_1") {
		t.Errorf("the command's error message is missing:\n%s", joinedBad)
	}
}

// errString is a tiny error so the result test needs no extra import.
type errString string

func (e errString) Error() string { return string(e) }

// The palette is built from the bridge's introspection, so a command the CLI
// gains later is reachable from the interface without touching this package.
func TestPaletteListsEveryCommandFromTheBridge(t *testing.T) {
	b := &fakeBridge{commands: []CommandSpec{
		{Path: []string{"campaigns"}, Short: "every campaign"},
		{Path: []string{"lists"}, Short: "lists of a campaign"},
		{Path: []string{"lists", "pause"}, Short: "stop dialing a list"},
		{Path: []string{"lists", "activate"}, Short: "resume a list"},
		{Path: []string{"export"}, Short: "dump leads to CSV"},
	}}
	m := testModel(t, b)
	press(m, ":")
	p, ok := m.top().(*palettePanel)
	if !ok {
		t.Fatalf(": opened %T, want the palette", m.top())
	}
	if len(p.shown) != len(b.commands) {
		t.Fatalf("palette shows %d commands, want all %d", len(p.shown), len(b.commands))
	}
	// Prefix matches rank above substring ones, so "lis" lists the parent first.
	press(m, "l", "i", "s")
	if strings.Join(p.shown[0].Path, " ") != "lists" {
		t.Errorf("first match for \"lis\" = %v, want `lists`", p.shown[0].Path)
	}
}

// Typing in a text prompt must not be read as navigation: a phone filter is
// digits, but a list name is free text and contains every letter the frame uses.
func TestPromptCapturesTypedText(t *testing.T) {
	m := testModel(t, nil)
	var got string
	m.push(newPromptPanel("filter", "600111", "", func(_ *Model, v string) tea.Cmd {
		got = v
		return nil
	}))
	for _, r := range "qrx?:" {
		press(m, string(r))
	}
	if m.quitting {
		t.Fatal("typing in a prompt quit the program")
	}
	press(m, "enter")
	if got != "qrx?:" {
		t.Fatalf("prompt submitted %q, want %q", got, "qrx?:")
	}
}
