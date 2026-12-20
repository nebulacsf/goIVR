package tui

import (
	"sort"
	"strings"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
)

// requiredFlags is the curated list of flags each command path cannot run
// without. The names are read off the "(required)" in the flag usage text; the
// CLI itself never marks them required with cobra (that would change what
// `goivr <cmd>` prints), so the form is where an empty value can be caught
// before a command is sent off to fail.
var requiredFlags = map[string][]string{
	"import":         {"campaign"},
	"lists create":   {"campaign", "list"},
	"lists pause":    {"campaign"},
	"lists activate": {"campaign"},
	"lists archive":  {"campaign"},
	"lists delete":   {"campaign", "list"},
	"leads":          {"campaign"},
	"reset":          {"campaign"},
	"set-state":      {"state"},
	"export":         {"out"},
	"status":         {"campaign"},
	"stop":           {},
	"campaigns":      {},
	"calls":          {},
	"lookup":         {"phone"},
	"setup":          {"campaign"},
	"init":           {},
	"tui":            {},
	"version":        {},
	"lists":          {},
}

// extraRequired holds requirements the usage text cannot express, because they
// are conditional on another flag ("--campaign is required with --phone").
var extraRequired = map[string][][2]string{
	"set-state": {{"phone", "lead-id"}, {"campaign", "lead-id"}},
	"export":    {{"campaign", "since"}, {"campaign", "until"}},
}

// formField is one flag turned into a widget.
type formField struct {
	spec     FlagSpec
	ti       textinput.Model
	isBool   bool
	required bool
	touched  bool
}

// formPanel is a generated form for one command path: every non-global flag of
// that command becomes a field, so a flag added to the CLI later appears here
// with no change to this package. Boolean flags toggle on space, text flags take
// a line of input, and untouched fields are omitted from the command line so the
// CLI default applies.
type formPanel struct {
	path   []string
	label  string
	fields []*formField
	focus  int
	top    int
	keys   screenKeys
	err    string
}

func newFormPanel(m *Model, path []string, label string, preset map[string]string) *formPanel {
	p := &formPanel{path: append([]string{}, path...), label: label}
	req := requiredSet(path)
	reqOneOf := extraRequired[strings.Join(path, " ")]

	for _, spec := range m.deps.Bridge.Flags(path...) {
		if spec.Global {
			continue
		}
		f := &formField{spec: spec, isBool: spec.Type == "bool", required: req[spec.Name]}
		initial := ""
		if v, ok := preset[spec.Name]; ok {
			initial = v
			f.touched = true
		}
		if f.isBool {
			if initial == "" {
				initial = spec.Default
			}
			f.ti.SetValue(initial)
		} else {
			ti := textinput.New()
			ti.Prompt = "> "
			ti.CharLimit = 512
			ti.Placeholder = placeholderFor(spec)
			ti.SetValue(initial)
			ti.CursorEnd()
			f.ti = ti
		}
		p.fields = append(p.fields, f)
	}
	// Required flags first: an operator opening `lists delete` wants --campaign
	// and --list at the top, not the two boolean switches.
	sort.SliceStable(p.fields, func(i, j int) bool {
		a, b := p.fields[i], p.fields[j]
		rank := func(f *formField) int {
			if f.required {
				return 0
			}
			if !f.isBool {
				return 1
			}
			return 2
		}
		if ra, rb := rank(a), rank(b); ra != rb {
			return ra < rb
		}
		return a.spec.Name < b.spec.Name
	})
	_ = reqOneOf

	p.keys = hints(
		group(
			key.NewBinding(key.WithKeys("tab", "down"), key.WithHelp("tab", "next field")),
			key.NewBinding(key.WithKeys("shift+tab", "up"), key.WithHelp("shift+tab", "previous")),
			key.NewBinding(key.WithKeys(" "), key.WithHelp("space", "toggle bool")),
			key.NewBinding(key.WithKeys("ctrl+s"), key.WithHelp("ctrl+s", "run")),
			key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "cancel")),
		),
	)
	if len(p.fields) > 0 {
		p.fields[0].ti.Focus()
	}
	return p
}

// placeholderFor shows the CLI default as the placeholder of a text field, so
// "leave it empty" reads as "use the default the CLI would use".
func placeholderFor(spec FlagSpec) string {
	if spec.Default == "" || spec.Default == "[]" || spec.Default == "0" || spec.Default == "false" {
		return ""
	}
	return "default: " + spec.Default
}

func requiredSet(path []string) map[string]bool {
	out := map[string]bool{}
	for _, n := range requiredFlags[strings.Join(path, " ")] {
		out[n] = true
	}
	return out
}

// capturesKeys marks the form as the owner of printable keys: inside a field,
// q and r are text, not navigation.
func (p *formPanel) capturesKeys() bool { return true }

func (p *formPanel) title(*Model) string    { return p.label }
func (p *formPanel) init(*Model) tea.Cmd    { return textinput.Blink }
func (p *formPanel) refresh(*Model) tea.Cmd { return nil }
func (p *formPanel) help(*Model) screenKeys { return p.keys }

func (p *formPanel) focusField(i int) tea.Cmd {
	if len(p.fields) == 0 {
		return nil
	}
	if i < 0 {
		i = len(p.fields) - 1
	}
	if i >= len(p.fields) {
		i = 0
	}
	p.fields[p.focus].ti.Blur()
	p.focus = i
	return p.fields[p.focus].ti.Focus()
}

func (p *formPanel) update(m *Model, msg tea.Msg) tea.Cmd {
	k, ok := msg.(tea.KeyMsg)
	if !ok {
		if len(p.fields) == 0 {
			return nil
		}
		var cmd tea.Cmd
		f := p.fields[p.focus]
		if !f.isBool {
			f.ti, cmd = f.ti.Update(msg)
			f.touched = true
		}
		return cmd
	}
	switch k.String() {
	case "esc":
		return m.pop()
	case "ctrl+s":
		return p.submit(m)
	}
	// A command with no flags (init, campaigns, stop without --campaign) opens an
	// empty form: only cancel and submit apply, every other key is swallowed so
	// the field navigation below has something to move between.
	if len(p.fields) == 0 {
		return nil
	}
	switch k.String() {
	case "tab", "down":
		return p.focusField(p.focus + 1)
	case "shift+tab", "up":
		return p.focusField(p.focus - 1)
	case " ":
		f := p.fields[p.focus]
		if f.isBool {
			f.ti.SetValue(boolStr(!f.boolValue()))
			f.touched = true
			return nil
		}
	case "ctrl+o":
		return p.openFilePicker(m)
	case "enter":
		// Enter on a boolean toggles it; on a text field it advances, so a long
		// form can be filled without leaving the home row.
		f := p.fields[p.focus]
		if f.isBool {
			f.ti.SetValue(boolStr(!f.boolValue()))
			f.touched = true
			return nil
		}
		return p.focusField(p.focus + 1)
	}
	f := p.fields[p.focus]
	if f.isBool {
		return nil
	}
	var cmd tea.Cmd
	f.ti, cmd = f.ti.Update(msg)
	f.touched = true
	return cmd
}

// submit validates the assembled command line and sends it through the bridge.
// The validation is deliberately limited to what the CLI cannot tell from a
// missing flag (an empty required value); everything else, guards included, is
// the command's own job.
func (p *formPanel) submit(m *Model) tea.Cmd {
	args := formArgs(p.path, p.fields)
	if err := validateRequired(p.path, p.fields); err != nil {
		p.err = err.Error()
		return nil
	}
	p.err = ""
	label := strings.Join(p.path, " ")
	return bridgeCmd(m.deps.Bridge, label, args)
}

// openFilePicker opens the file chooser for the focused field when it is a
// path-shaped flag (--file, --out), writing the choice back into the field.
func (p *formPanel) openFilePicker(m *Model) tea.Cmd {
	if len(p.fields) == 0 {
		return nil
	}
	f := p.fields[p.focus]
	if f.spec.Name != "file" && f.spec.Name != "out" {
		return nil
	}
	collect := f.spec.Type == "stringArray" || f.spec.Type == "stringSlice"
	idx := p.focus
	onPick := func(mm *Model, chosen string) tea.Cmd {
		if idx < len(p.fields) {
			p.fields[idx].ti.SetValue(chosen)
			p.fields[idx].touched = true
		}
		return nil
	}
	return m.push(newFilePickPanel(f.spec.Name, collect, onPick))
}

func (p *formPanel) view(m *Model) string {
	header := []string{
		m.th.subtitle.Render("$ goivr " + strings.Join(p.path, " ")),
		"",
	}
	if len(p.fields) == 0 {
		// A flagless command still gets the command-line preview and any error:
		// the preview is the operator's only confirmation of what will run.
		lines := append(header, m.th.dim.Render("this command takes no flags: press ctrl+s to run it"))
		if p.err != "" {
			lines = append(lines, "", m.th.bannerErr.Render("error: "+p.err))
		}
		return strings.Join(lines, "\n")
	}
	height := m.bodyHeight()
	if height < 4 {
		height = 4
	}
	if p.focus < p.top {
		p.top = p.focus
	}
	if p.focus >= p.top+height {
		p.top = p.focus - height + 1
	}
	if p.top > len(p.fields)-1 {
		p.top = max(0, len(p.fields)-height)
	}
	end := min(len(p.fields), p.top+height)

	lines := make([]string, 0, end-p.top+4)
	lines = append(lines, header...)
	for i := p.top; i < end; i++ {
		f := p.fields[i]
		lines = append(lines, p.renderField(m, f, i == p.focus))
	}
	if p.err != "" {
		lines = append(lines, "", m.th.bannerErr.Render("error: "+p.err))
	}
	return strings.Join(lines, "\n")
}

func (p *formPanel) renderField(m *Model, f *formField, focused bool) string {
	label := "--" + f.spec.Name
	if f.required {
		label += " *"
	}
	style := m.th.labelBlur
	if focused {
		style = m.th.labelFocus
	} else if f.required {
		style = m.th.required
	}
	left := padRight(label, 22)
	value := f.ti.View()
	if f.isBool && !focused {
		value = boolMark(f.boolValue())
	}
	line := style.Render(left) + value
	if !f.touched && !focused {
		line += m.th.dim.Render("  " + truncateStr(f.spec.Usage, max(20, m.bodyWidth()-56)))
	}
	return line
}

// formArgs assembles the command line for a set of form fields. A field left
// untouched contributes nothing, so the CLI default applies exactly as it would
// from a shell; a boolean is only emitted when it is true, which is what both
// `--flag` and `--flag=false` mean but keeps the command recognisable.
func formArgs(path []string, fields []*formField) []string {
	args := append([]string{}, path...)
	for _, f := range fields {
		if !f.touched {
			continue
		}
		if f.isBool {
			if f.boolValue() {
				args = append(args, "--"+f.spec.Name)
			}
			continue
		}
		v := strings.TrimSpace(f.ti.Value())
		if v == "" {
			continue
		}
		switch f.spec.Type {
		case "stringSlice", "stringArray":
			for _, part := range splitList(v) {
				args = append(args, "--"+f.spec.Name, part)
			}
		default:
			args = append(args, "--"+f.spec.Name, v)
		}
	}
	return args
}

// splitList splits a comma-separated field value into its entries.
func splitList(raw string) []string {
	parts := strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == '\n' })
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// validateRequired reports the first empty required flag, so the operator gets
// the message before the command runs and prints its own variant of it.
func validateRequired(path []string, fields []*formField) error {
	values := map[string]string{}
	for _, f := range fields {
		if f.isBool {
			values[f.spec.Name] = boolStr(f.boolValue())
			continue
		}
		values[f.spec.Name] = strings.TrimSpace(f.ti.Value())
	}
	for _, name := range requiredFlags[strings.Join(path, " ")] {
		if strings.TrimSpace(values[name]) == "" {
			return errMissingFlag(name)
		}
	}
	for _, pair := range extraRequired[strings.Join(path, " ")] {
		// each pair is "this flag OR that flag": satisfied when either is set.
		if strings.TrimSpace(values[pair[0]]) == "" && strings.TrimSpace(values[pair[1]]) == "" {
			return errMissingFlag(pair[1])
		}
	}
	return nil
}

// flagError keeps the message wording in one place.
type flagError struct{ name string }

func (e flagError) Error() string { return "--" + e.name + " is required" }

func errMissingFlag(name string) error { return flagError{name: name} }

func (f *formField) boolValue() bool {
	return strings.EqualFold(strings.TrimSpace(f.ti.Value()), "true")
}

func boolStr(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

func boolMark(v bool) string {
	if v {
		return "[x]"
	}
	return "[ ]"
}
