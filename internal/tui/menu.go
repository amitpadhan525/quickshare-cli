package tui

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"golang.org/x/term"
)

// MenuOption defines one selectable, clickable, hotkey-triggered menu item.
type MenuOption struct {
	Key     string   // Primary single-key shortcut (e.g. "1", "2", "0", "y")
	Aliases []string // Additional instant single-key shortcuts
	Label   string   // Display label
	Desc    string   // Optional muted description
	Value   string   // Returned identifier
}

// IsTTY reports whether stdin and stdout are both interactive terminals.
func IsTTY() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
}

var (
	titleStyle  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("39"))
	subStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
	activeStyle = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("15")).Background(lipgloss.Color("26")).Padding(0, 1)
	normalStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("252")).Padding(0, 1)
	keyStyle    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("214"))
	btnStyle    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("15")).Background(lipgloss.Color("238")).Padding(0, 1)
	btnPrimary  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("15")).Background(lipgloss.Color("28")).Padding(0, 1)
	errStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("196"))
	okStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("42"))
)

type menuModel struct {
	title    string
	subtitle string
	details  []string
	options  []MenuOption
	cursor   int
	chosen   string
	canceled bool
	lineMap  map[int]int // terminal Y row -> option index
	width    int
	height   int
}

func (m *menuModel) Init() tea.Cmd { return nil }

func (m *menuModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
	case tea.KeyMsg:
		switch msg.Type {
		case tea.KeyCtrlC, tea.KeyEsc:
			m.canceled = true
			return m, tea.Quit
		case tea.KeyUp:
			if m.cursor > 0 {
				m.cursor--
			} else {
				m.cursor = len(m.options) - 1
			}
		case tea.KeyDown:
			if m.cursor < len(m.options)-1 {
				m.cursor++
			} else {
				m.cursor = 0
			}
		case tea.KeyEnter:
			if len(m.options) > 0 {
				m.chosen = m.options[m.cursor].Value
				return m, tea.Quit
			}
		case tea.KeyRunes:
			k := strings.ToLower(string(msg.Runes))
			for _, opt := range m.options {
				if strings.ToLower(opt.Key) == k {
					m.chosen = opt.Value
					return m, tea.Quit
				}
				for _, al := range opt.Aliases {
					if strings.ToLower(al) == k {
						m.chosen = opt.Value
						return m, tea.Quit
					}
				}
			}
			switch k {
			case "k":
				if m.cursor > 0 {
					m.cursor--
				}
			case "j":
				if m.cursor < len(m.options)-1 {
					m.cursor++
				}
			}
		}
	case tea.MouseMsg:
		if msg.Action == tea.MouseActionPress && msg.Button == tea.MouseButtonLeft {
			if idx, ok := m.lineMap[msg.Y]; ok && idx >= 0 && idx < len(m.options) {
				m.chosen = m.options[idx].Value
				return m, tea.Quit
			}
		} else if msg.Action == tea.MouseActionMotion {
			if idx, ok := m.lineMap[msg.Y]; ok && idx >= 0 && idx < len(m.options) {
				m.cursor = idx
			}
		}
	}
	return m, nil
}

func (m *menuModel) View() string {
	m.lineMap = make(map[int]int)
	var lines []string
	maxW := m.width
	if maxW <= 0 {
		maxW = 80
	}

	lines = append(lines, ansi.Truncate(titleStyle.Render(m.title), maxW, ""))
	if m.subtitle != "" {
		lines = append(lines, ansi.Truncate(subStyle.Render(m.subtitle), maxW, "..."))
	}
	details := m.details
	if m.height > 0 && len(details) > 0 {
		// Reserve lines for title, subtitle, blank lines, options, and footer so lineMap Y aligns with terminal rows.
		avail := m.height - len(m.options) - 6
		if avail < 1 {
			avail = 1
		}
		if len(details) > avail {
			if avail > 1 {
				details = append(append([]string(nil), details[:avail-1]...), fmt.Sprintf("  ... and %d more", len(details)-(avail-1)))
			} else {
				details = []string{fmt.Sprintf("  (%d items)", len(details))}
			}
		}
	}
	for _, d := range details {
		lines = append(lines, ansi.Truncate(normalStyle.Render(d), maxW, "..."))
	}
	lines = append(lines, "")

	for i, opt := range m.options {
		row := len(lines)
		m.lineMap[row] = i

		prefix := "  "
		if i == m.cursor {
			prefix = "▸ "
		}
		text := fmt.Sprintf("%s[%s] %s", prefix, opt.Key, opt.Label)
		if opt.Desc != "" {
			text += "  " + opt.Desc
		}
		var rendered string
		if i == m.cursor {
			rendered = activeStyle.Render(text)
		} else {
			rendered = normalStyle.Render(text)
		}
		lines = append(lines, ansi.Truncate(rendered, maxW, "..."))
	}

	lines = append(lines, "")
	lines = append(lines, ansi.Truncate(subStyle.Render("Click an option, press its number/key (no Enter needed), or ↑/↓ + Enter."), maxW, "..."))
	return strings.Join(lines, "\n") + "\n"
}

// SelectMenu renders a clickable, instant-hotkey menu when running in a TTY,
// or falls back to line-based selection using fallbackRead when piped.
func SelectMenu(ctx context.Context, title, subtitle string, options []MenuOption, fallbackRead func(string) (string, error)) (string, error) {
	if len(options) == 0 {
		return "", nil
	}
	if !IsTTY() {
		fmt.Println(title)
		if subtitle != "" {
			fmt.Println(subtitle)
		}
		for _, opt := range options {
			if opt.Desc != "" {
				fmt.Printf("  %s. %s (%s)\n", opt.Key, opt.Label, opt.Desc)
			} else {
				fmt.Printf("  %s. %s\n", opt.Key, opt.Label)
			}
		}
		line, err := fallbackRead("Select option: ")
		if err != nil {
			return "", err
		}
		ans := strings.ToLower(strings.TrimSpace(line))
		for _, opt := range options {
			if strings.ToLower(opt.Key) == ans || strings.ToLower(opt.Value) == ans {
				return opt.Value, nil
			}
			for _, al := range opt.Aliases {
				if strings.ToLower(al) == ans {
					return opt.Value, nil
				}
			}
		}
		return "", fmt.Errorf("invalid selection %q", line)
	}

	m := &menuModel{
		title:    title,
		subtitle: subtitle,
		options:  options,
		lineMap:  make(map[int]int),
	}
	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseCellMotion(), tea.WithContext(ctx))
	finalModel, err := p.Run()
	if err != nil {
		return "", err
	}
	res := finalModel.(*menuModel)
	if res.canceled {
		return "", context.Canceled
	}
	return res.chosen, nil
}

// ConfirmTransfer prompts for Yes/No with single-key + clickable buttons in TTY mode.
func ConfirmTransfer(ctx context.Context, title string, detailLines []string, fallbackRead func(string) (string, error)) (bool, error) {
	if !IsTTY() {
		line, err := fallbackRead("Accept transfer? [y/N]: ")
		if err != nil {
			if err == io.EOF {
				return false, nil
			}
			return false, err
		}
		ans := strings.ToLower(strings.TrimSpace(line))
		return ans == "y" || ans == "yes" || ans == "1", nil
	}

	m := &menuModel{
		title:    "Incoming Quick Share Transfer",
		subtitle: title,
		details:  detailLines,
		options: []MenuOption{
			{Key: "y", Aliases: []string{"1"}, Label: "Accept Transfer", Desc: "(or press 1 / Enter)", Value: "accept"},
			{Key: "n", Aliases: []string{"0"}, Label: "Reject Transfer", Desc: "(or press 0 / Esc)", Value: "reject"},
		},
		lineMap: make(map[int]int),
		width:   80,
	}
	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseCellMotion(), tea.WithContext(ctx))
	finalModel, err := p.Run()
	if err != nil {
		return false, err
	}
	res := finalModel.(*menuModel)
	if res.canceled {
		return false, nil
	}
	return res.chosen == "accept", nil
}
