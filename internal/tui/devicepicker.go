package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/amitpadhan525/quickshare-cli/internal/discovery"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// DevicePickerResult holds the chosen target or navigation action.
type DevicePickerResult struct {
	Peer   discovery.Peer
	Action string // "selected", "qr", "rescan", "back", "exit"
}

type peerFoundMsg discovery.Peer
type scanDoneMsg struct{}
type tickMsg time.Time

type dpModel struct {
	peers       []discovery.Peer
	seen        map[string]int
	scanning    bool
	events      <-chan tea.Msg
	cursor      int
	rowMap      map[int]int
	toolbarHits []buttonHit
	numBuf      string
	result      DevicePickerResult
	done        bool
	spinnerIdx  int
}

// PickDevice runs a live mDNS scan and lets the user click or press a number (no Enter needed)
// as soon as the target device appears.
func PickDevice(ctx context.Context, selfID string, scanDur time.Duration) (DevicePickerResult, error) {
	if scanDur <= 0 {
		scanDur = 5 * time.Second
	}
	events := make(chan tea.Msg, 32)
	scanCtx, cancel := context.WithTimeout(ctx, scanDur)
	defer cancel()

	go func() {
		_ = discovery.Browse(scanCtx, selfID, func(peer discovery.Peer) {
			select {
			case events <- peerFoundMsg(peer):
			case <-scanCtx.Done():
			}
		})
		select {
		case events <- scanDoneMsg{}:
		case <-ctx.Done():
		}
	}()

	m := &dpModel{
		scanning: true,
		events:   events,
		seen:     make(map[string]int),
		rowMap:   make(map[int]int),
	}

	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseCellMotion(), tea.WithContext(ctx))
	finalModel, err := p.Run()
	cancel()
	if err != nil {
		return DevicePickerResult{}, err
	}
	res := finalModel.(*dpModel)
	if !res.done {
		return DevicePickerResult{Action: "exit"}, nil
	}
	return res.result, nil
}

func waitDeviceEvent(ch <-chan tea.Msg) tea.Cmd {
	return func() tea.Msg {
		msg, ok := <-ch
		if !ok {
			return scanDoneMsg{}
		}
		return msg
	}
}

func (m *dpModel) Init() tea.Cmd {
	return tea.Batch(
		waitDeviceEvent(m.events),
		tea.Tick(150*time.Millisecond, func(t time.Time) tea.Msg { return tickMsg(t) }),
	)
}

func (m *dpModel) selectAction(action string) (tea.Model, tea.Cmd) {
	m.result = DevicePickerResult{Action: action}
	m.done = true
	return m, tea.Quit
}

func (m *dpModel) selectPeer(idx int) (tea.Model, tea.Cmd) {
	if idx < 0 || idx >= len(m.peers) {
		return m, nil
	}
	m.result = DevicePickerResult{
		Peer:   m.peers[idx],
		Action: "selected",
	}
	m.done = true
	return m, tea.Quit
}

func (m *dpModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tickMsg:
		if m.scanning {
			m.spinnerIdx = (m.spinnerIdx + 1) % 4
			return m, tea.Tick(150*time.Millisecond, func(t time.Time) tea.Msg { return tickMsg(t) })
		}
	case peerFoundMsg:
		p := discovery.Peer(msg)
		if idx, ok := m.seen[p.EndpointID]; ok {
			m.peers[idx] = p
		} else {
			m.seen[p.EndpointID] = len(m.peers)
			m.peers = append(m.peers, p)
		}
		return m, waitDeviceEvent(m.events)
	case scanDoneMsg:
		m.scanning = false

	case tea.KeyMsg:
		switch msg.Type {
		case tea.KeyCtrlC:
			return m.selectAction("exit")
		case tea.KeyEsc:
			return m.selectAction("back")
		case tea.KeyUp:
			if m.cursor > 0 {
				m.cursor--
			}
		case tea.KeyDown:
			if m.cursor < len(m.peers)-1 {
				m.cursor++
			}
		case tea.KeyEnter:
			if len(m.peers) > 0 {
				return m.selectPeer(m.cursor)
			}
		case tea.KeyRunes:
			k := strings.ToLower(msg.String())
			switch k {
			case "0":
				return m.selectAction("exit")
			case "b":
				return m.selectAction("back")
			case "q":
				return m.selectAction("qr")
			case "r":
				return m.selectAction("rescan")
			case "k":
				if m.cursor > 0 {
					m.cursor--
				}
			case "j":
				if m.cursor < len(m.peers)-1 {
					m.cursor++
				}
			default:
				if len(k) == 1 && k[0] >= '1' && k[0] <= '9' {
					num := int(k[0] - '0')
					if num <= len(m.peers) && (len(m.peers) <= 9 || num*10 > len(m.peers)) {
						return m.selectPeer(num - 1)
					}
					if len(m.peers) > 9 {
						m.numBuf += k
						var parsed int
						fmt.Sscanf(m.numBuf, "%d", &parsed)
						if parsed >= 1 && parsed <= len(m.peers) && parsed*10 > len(m.peers) {
							return m.selectPeer(parsed - 1)
						}
					}
				}
			}
		}

	case tea.MouseMsg:
		if msg.Action == tea.MouseActionPress && msg.Button == tea.MouseButtonLeft {
			if msg.Y == 2 {
				for _, b := range m.toolbarHits {
					if msg.X >= b.startX && msg.X < b.endX {
						return m.selectAction(b.action)
					}
				}
				return m, nil
			}
			if idx, ok := m.rowMap[msg.Y]; ok && idx >= 0 && idx < len(m.peers) {
				return m.selectPeer(idx)
			}
		} else if msg.Action == tea.MouseActionMotion {
			if idx, ok := m.rowMap[msg.Y]; ok && idx >= 0 && idx < len(m.peers) {
				m.cursor = idx
			}
		}
	}
	return m, nil
}

func (m *dpModel) View() string {
	m.rowMap = make(map[int]int)
	var lines []string

	spinFrames := []string{"|", "/", "-", "\\"}
	status := okStyle.Render("Scan complete")
	if m.scanning {
		status = keyStyle.Render(fmt.Sprintf("Scanning LAN %s", spinFrames[m.spinnerIdx]))
	}
	lines = append(lines, titleStyle.Render("Quick Share — Select Target Device"))
	lines = append(lines, fmt.Sprintf("%s  %s", status, subStyle.Render(fmt.Sprintf("(%d found)", len(m.peers)))))
	toolbar, hits := m.renderToolbar()
	m.toolbarHits = hits
	lines = append(lines, toolbar)
	lines = append(lines, "")

	if len(m.peers) == 0 {
		if m.scanning {
			lines = append(lines, subStyle.Render("  Listening for Quick Share devices... (devices appear immediately when found)"))
		} else {
			lines = append(lines, errStyle.Render("  No Quick Share devices found. Ensure receiver is on same Wi-Fi & visible to Everyone, or click [q:QR Code]."))
		}
	} else {
		for i, p := range m.peers {
			row := len(lines)
			m.rowMap[row] = i
			name := p.Name
			if name == "" {
				name = "<hidden>"
			}
			prefix := "  "
			if i == m.cursor {
				prefix = "▸ "
			}
			text := fmt.Sprintf("%s[%d] %-24s (%s, ID: %s, %v)", prefix, i+1, name, p.DeviceType, p.EndpointID, p.Addrs())
			if i == m.cursor {
				lines = append(lines, activeStyle.Render(text))
			} else {
				lines = append(lines, normalStyle.Render(text))
			}
		}
	}

	lines = append(lines, "")
	lines = append(lines, subStyle.Render("Click a device or press its number (no Enter needed). r=rescan  q=QR code  b=back  0=exit"))
	return strings.Join(lines, "\n") + "\n"
}

func (m *dpModel) renderToolbar() (string, []buttonHit) {
	type spec struct {
		label  string
		action string
	}
	specs := []spec{
		{label: " r:Rescan ", action: "rescan"},
		{label: " q:QR Code ", action: "qr"},
		{label: " b:Back ", action: "back"},
		{label: " 0:Exit ", action: "exit"},
	}
	var parts []string
	var hits []buttonHit
	x := 0
	for i, sp := range specs {
		if i > 0 {
			parts = append(parts, " ")
			x++
		}
		rendered := btnStyle.Render(sp.label)
		w := lipgloss.Width(rendered)
		hits = append(hits, buttonHit{startX: x, endX: x + w, action: sp.action})
		parts = append(parts, rendered)
		x += w
	}
	return strings.Join(parts, ""), hits
}
