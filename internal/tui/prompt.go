package tui

import (
	"context"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// PromptResult holds text entered by the user inside the TTY prompt.
type PromptResult struct {
	Value  string
	Action string // "submit", "back", "exit"
}

type promptModel struct {
	title       string
	subtitle    string
	placeholder string
	value       string
	action      string
	done        bool
	width       int
	btnHits     []buttonHit
}

// PromptText asks for text input inside Bubble Tea so os.Stdin is never shared with background readers.
func PromptText(ctx context.Context, title, subtitle, placeholder string, fallbackRead func(string) (string, error)) (PromptResult, error) {
	if !IsTTY() {
		line, err := fallbackRead(title + ": ")
		if err != nil {
			return PromptResult{}, err
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "0" {
			return PromptResult{Action: "exit"}, nil
		}
		if strings.EqualFold(trimmed, "b") {
			return PromptResult{Action: "back"}, nil
		}
		return PromptResult{Value: trimmed, Action: "submit"}, nil
	}

	m := &promptModel{
		title:       title,
		subtitle:    subtitle,
		placeholder: placeholder,
		width:       80,
	}
	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseCellMotion(), tea.WithContext(ctx))
	finalModel, err := p.Run()
	if err != nil {
		return PromptResult{}, err
	}
	res := finalModel.(*promptModel)
	if !res.done {
		return PromptResult{Action: "exit"}, nil
	}
	return PromptResult{Value: res.value, Action: res.action}, nil
}

func (m *promptModel) Init() tea.Cmd { return nil }

func (m *promptModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
	case tea.KeyMsg:
		switch msg.Type {
		case tea.KeyCtrlC:
			m.action = "exit"
			m.done = true
			return m, tea.Quit
		case tea.KeyEsc:
			m.action = "back"
			m.done = true
			return m, tea.Quit
		case tea.KeyEnter:
			m.action = "submit"
			m.done = true
			return m, tea.Quit
		case tea.KeyBackspace:
			if len(m.value) > 0 {
				r := []rune(m.value)
				m.value = string(r[:len(r)-1])
			}
		case tea.KeySpace:
			m.value += " "
		case tea.KeyRunes:
			m.value += string(msg.Runes)
		}
	case tea.MouseMsg:
		if msg.Action == tea.MouseActionPress && msg.Button == tea.MouseButtonLeft && msg.Y == 5 {
			for _, b := range m.btnHits {
				if msg.X >= b.startX && msg.X < b.endX {
					m.action = b.action
					m.done = true
					return m, tea.Quit
				}
			}
		}
	}
	return m, nil
}

func (m *promptModel) View() string {
	var lines []string
	// Row 0
	lines = append(lines, titleStyle.Render(m.title))
	// Row 1
	lines = append(lines, subStyle.Render(m.subtitle))
	// Row 2
	lines = append(lines, "")
	// Row 3: input box
	disp := m.value + "▌"
	if m.value == "" && m.placeholder != "" {
		disp = "▌ " + subStyle.Render(m.placeholder)
	}
	lines = append(lines, "> "+disp)
	// Row 4
	lines = append(lines, "")
	// Row 5: clickable buttons
	btns, hits := renderPromptButtons()
	m.btnHits = hits
	lines = append(lines, btns)
	// Row 6
	lines = append(lines, "")
	lines = append(lines, subStyle.Render("Press Enter to submit, Esc to go back, Ctrl+C to cancel."))
	return strings.Join(lines, "\n") + "\n"
}

func renderPromptButtons() (string, []buttonHit) {
	specs := []struct {
		label   string
		action  string
		primary bool
	}{
		{label: " Submit (Enter) ", action: "submit", primary: true},
		{label: " Back (Esc) ", action: "back"},
		{label: " Exit ", action: "exit"},
	}
	var parts []string
	var hits []buttonHit
	x := 0
	for i, sp := range specs {
		if i > 0 {
			parts = append(parts, " ")
			x++
		}
		var rendered string
		if sp.primary {
			rendered = btnPrimary.Render(sp.label)
		} else {
			rendered = btnStyle.Render(sp.label)
		}
		w := lipgloss.Width(rendered)
		hits = append(hits, buttonHit{startX: x, endX: x + w, action: sp.action})
		parts = append(parts, rendered)
		x += w
	}
	return strings.Join(parts, ""), hits
}
