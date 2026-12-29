package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"

	"goivr/internal/store"
)

// confirmChoice is one key the operator can press in a confirm modal. Each
// choice carries its own action so the modal never guesses what "yes" means:
// deleting a list and forcing the delete are two different commands.
type confirmChoice struct {
	key   string
	label string
	run   func(m *Model) tea.Cmd
}

// confirmPanel is a modal question: a short explanation plus a closed set of
// answers. It exists for the two places where a keystroke is not enough
// information: deleting a list (which removes leads) and leaving the TUI while a
// `run` child is still dialing.
type confirmPanel struct {
	titleText string
	body      []string
	choices   []confirmChoice
	keys      screenKeys
}

func newConfirmPanel(title string, body []string, choices ...confirmChoice) *confirmPanel {
	p := &confirmPanel{titleText: title, body: body, choices: choices}
	bindings := make([]key.Binding, 0, len(choices)+1)
	for _, c := range choices {
		bindings = append(bindings, key.NewBinding(key.WithKeys(c.key), key.WithHelp(c.key, c.label)))
	}
	bindings = append(bindings, key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "cancel")))
	p.keys = hints(group(bindings...))
	return p
}

func (p *confirmPanel) capturesKeys() bool { return true }

func (p *confirmPanel) title(*Model) string { return p.titleText }

func (p *confirmPanel) init(*Model) tea.Cmd { return nil }

func (p *confirmPanel) refresh(*Model) tea.Cmd { return nil }

func (p *confirmPanel) help(*Model) screenKeys { return p.keys }

func (p *confirmPanel) update(m *Model, msg tea.Msg) tea.Cmd {
	k, ok := msg.(tea.KeyMsg)
	if !ok {
		return nil
	}
	if k.String() == "esc" {
		return m.pop()
	}
	for _, c := range p.choices {
		if k.String() == c.key {
			run := c.run
			// The modal is popped before the choice runs, so the action either
			// lands on the screen that opened it or pushes its own follow-up
			// question on top of that screen.
			m.pop()
			if run == nil {
				return nil
			}
			return run(m)
		}
	}
	return nil
}

func (p *confirmPanel) view(m *Model) string {
	lines := make([]string, 0, len(p.body)+len(p.choices)+2)
	for _, l := range p.body {
		lines = append(lines, truncateStr(l, m.bodyWidth()-2))
	}
	lines = append(lines, "")
	for _, c := range p.choices {
		lines = append(lines, "  "+m.th.modalChoice.Render(padRight(c.key, 8))+" "+c.label)
	}
	return m.th.modal.Render(strings.Join(lines, "\n"))
}

// deleteListConfirm builds the modal that precedes a list delete. It prints the
// impact the store counted and only offers the destructive choice; the command
// itself is still what decides whether deleting is allowed, so a list with
// INTERESTED_1 leads is refused and the operator is offered --force explicitly
// instead.
func deleteListConfirm(campaign string, imp store.ListDeleteImpact) *confirmPanel {
	body := []string{
		"Delete list " + imp.ListName + " from campaign " + campaign + "?",
		"",
		"  leads removed:      " + itoa(imp.Leads) + " (" + itoa(imp.Pending) + " PENDING, " + itoa(imp.Interested) + " INTERESTED_1)",
		"  call_logs kept:     " + itoa(imp.Calls),
		"  webhooks kept:      " + itoa(imp.WebhooksPending),
		"",
		"call_logs and webhook_queue survive the delete; the leads do not.",
		"",
		"the list is marked DELETING while its leads go: the delete cannot be cancelled",
		"half-way, and until it finishes the list keeps showing its rows. If it is",
		"interrupted, run the delete again to finish it.",
	}
	return newConfirmPanel("delete list "+imp.ListName, body,
		confirmChoice{
			key:   "y",
			label: "delete the list and its leads",
			run: func(m *Model) tea.Cmd {
				return m.bridge("lists delete "+imp.ListName,
					[]string{"lists", "delete", "--campaign", campaign, "--list", imp.ListName})
			},
		},
		confirmChoice{
			key:   "f",
			label: "delete even with INTERESTED_1 leads (--force)",
			run: func(m *Model) tea.Cmd {
				return m.bridge("lists delete --force "+imp.ListName,
					[]string{"lists", "delete", "--campaign", campaign, "--list", imp.ListName, "--force"})
			},
		},
		confirmChoice{
			key:   "A",
			label: "archive it instead (keeps the leads, never dialed again)",
			run: func(m *Model) tea.Cmd {
				return m.bridge("lists archive "+imp.ListName,
					[]string{"lists", "archive", "--campaign", campaign, "--list", imp.ListName})
			},
		},
	)
}

// deleteCampaignConfirm builds the modal that precedes a campaign delete. Like
// the list modal it states what disappears and what survives; since schema v6
// call_logs and webhook_queue hold no foreign key to campaigns, so the call
// history and the pending webhooks survive. The confirm callbacks run the real
// `campaigns delete`, so its own guards (a live run, INTERESTED_1) still decide.
func deleteCampaignConfirm(imp store.CampaignDeleteImpact) *confirmPanel {
	body := []string{
		"Delete campaign " + imp.Name + "?",
		"",
		"  lists removed:      " + itoa(imp.Lists),
		"  leads removed:      " + itoa(imp.Leads) + " (" + itoa(imp.Pending) + " PENDING, " + itoa(imp.Interested) + " INTERESTED_1)",
		"  call_logs kept:     " + itoa(imp.Calls),
		"  webhooks kept:      " + itoa(imp.WebhooksPending),
		"",
		"Only the lists and the leads go: call_logs and webhook_queue survive the delete.",
	}
	return newConfirmPanel("delete campaign "+imp.Name, body,
		confirmChoice{
			key:   "y",
			label: "delete the campaign, its lists and its leads",
			run: func(m *Model) tea.Cmd {
				return m.bridge("campaigns delete "+imp.Name,
					[]string{"campaigns", "delete", "--campaign", imp.Name})
			},
		},
		confirmChoice{
			key:   "f",
			label: "delete even with INTERESTED_1 leads (--force)",
			run: func(m *Model) tea.Cmd {
				return m.bridge("campaigns delete --force "+imp.Name,
					[]string{"campaigns", "delete", "--campaign", imp.Name, "--force"})
			},
		},
	)
}

// quitWithLiveRunModal asks what to do with the `run` child process before the
// interface exits. Leaving silently is not an option: the child dials in its own
// session, so quitting detaches the campaign rather than stopping it, and the
// operator has to say which of the two they meant.
func quitWithLiveRunModal(p panel) *confirmPanel {
	campaign, pid := "", 0
	if rp, ok := p.(*runPanel); ok {
		campaign, pid = rp.campaign, rp.livePID()
	}
	body := []string{
		fmt.Sprintf("A `goivr run` child (pid %d) is still dialing campaign %s.", pid, campaign),
		"",
		"The child runs in its own session, so quitting the interface does not stop it:",
		"the campaign keeps dialing until it runs out of leads, `stop` is called, or the process ends.",
	}
	return newConfirmPanel("quit with a live run", body,
		confirmChoice{
			key:   "k",
			label: "keep dialing and quit the interface",
			run: func(m *Model) tea.Cmd {
				// Nothing has to happen before leaving: end the program here
				// instead of going through a message, so the choice is final
				// the moment it is pressed.
				m.quitting = true
				return tea.Quit
			},
		},
		confirmChoice{
			key:   "s",
			label: "stop the run (drains live calls, then exits) and quit",
			run: func(m *Model) tea.Cmd {
				if rp, ok := p.(*runPanel); ok {
					rp.stopping = true
				}
				return func() tea.Msg {
					res := m.deps.Bridge.Run([]string{"stop", "--campaign", campaign})
					if res.Err != nil {
						return cmdDoneMsg{label: "stop " + campaign, res: res}
					}
					return quitNowMsg{}
				}
			},
		},
	)
}
