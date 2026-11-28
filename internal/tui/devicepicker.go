package tui

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/amitpadhan525/quickshare-cli/internal/discovery"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// DevicePickerResult holds the chosen target or navigation action.
type DevicePickerResult struct {
	Peer   discovery.Peer
	Action string // "selected", "qr", "rescan", "back", "exit"
}

type peerFoundMsg discovery.Peer
type scanDoneMsg struct {
	err error
}
type tickMsg time.Time

type dpModel struct {
	peers       []discovery.Peer
	seen        map[string]int
	scanning    bool
	scanErr     string
	events      <-chan tea.Msg
	cursor      int
	width       int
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
	return PickDeviceWithBLE(ctx, selfID, scanDur, false)
}

// PickDeviceWithBLE runs a live mDNS (and optional BETA BLE) scan and lets the user select a target immediately.
func PickDeviceWithBLE(ctx context.Context, selfID string, scanDur time.Duration, includeBLE bool) (DevicePickerResult, error) {
	if scanDur <= 0 {
		scanDur = 5 * time.Second
	}
	events := make(chan tea.Msg, 32)
	scanCtx, cancel := context.WithTimeout(ctx, scanDur)
	defer cancel()

	go func() {
		bErr := discovery.BrowseAll(scanCtx, selfID, includeBLE, func(peer discovery.Peer) {
			select {
			case events <- peerFoundMsg(peer):
			case <-scanCtx.Done():
			}
		})
		select {
		case events <- scanDoneMsg{err: bErr}:
		case <-scanCtx.Done():
		}
	}()

	m := &dpModel{
		scanning: true,
		events:   events,
		seen:     make(map[string]int),
		rowMap:   make(map[int]int),
		width:    80,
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
	case tea.WindowSizeMsg:
		m.width = msg.Width
	case tickMsg:
		if m.scanning {
			m.spinnerIdx = (m.spinnerIdx + 1) % 4
			return m, tea.Tick(150*time.Millisecond, func(t time.Time) tea.Msg { return tickMsg(t) })
		}
	case peerFoundMsg:
		p := discovery.Peer(msg)
		if idx, ok := m.seen[p.EndpointID]; ok {
			m.peers[idx] = m.peers[idx].Merge(p)
		} else {
			m.seen[p.EndpointID] = len(m.peers)
			m.peers = append(m.peers, p)
		}
		return m, waitDeviceEvent(m.events)
	case scanDoneMsg:
		m.scanning = false
		if msg.err != nil {
			m.scanErr = msg.err.Error()
		}

	case tea.KeyMsg:
		switch msg.Type {
		case tea.KeyCtrlC:
			return m.selectAction("exit")
		case tea.KeyEsc:
			return m.selectAction("back")
		case tea.KeyUp:
			m.numBuf = ""
			if m.cursor > 0 {
				m.cursor--
			}
		case tea.KeyDown:
			m.numBuf = ""
			if m.cursor < len(m.peers)-1 {
				m.cursor++
			}
		case tea.KeyBackspace:
			if len(m.numBuf) > 0 {
				m.numBuf = m.numBuf[:len(m.numBuf)-1]
			}
		case tea.KeyEnter:
			if m.numBuf != "" {
				if parsed, err := strconv.Atoi(m.numBuf); err == nil && parsed >= 1 && parsed <= len(m.peers) {
					return m.selectPeer(parsed - 1)
				}
				m.numBuf = ""
			}
			if len(m.peers) > 0 {
				return m.selectPeer(m.cursor)
			}
		case tea.KeyRunes:
			k := strings.ToLower(string(msg.Runes))
			switch k {
			case "0":
				if m.numBuf != "" {
					if parsed, err := strconv.Atoi(m.numBuf + "0"); err == nil && parsed >= 1 && parsed <= len(m.peers) {
						return m.selectPeer(parsed - 1)
					}
					m.numBuf = ""
					return m, nil
				}
				return m.selectAction("exit")
			case "b":
				return m.selectAction("back")
			case "q":
				return m.selectAction("qr")
			case "r":
				return m.selectAction("rescan")
			case "k":
				m.numBuf = ""
				if m.cursor > 0 {
					m.cursor--
				}
			case "j":
				m.numBuf = ""
				if m.cursor < len(m.peers)-1 {
					m.cursor++
				}
			default:
				if len(k) == 1 && k[0] >= '1' && k[0] <= '9' {
					num := int(k[0] - '0')
					if len(m.peers) <= 9 {
						if num <= len(m.peers) {
							return m.selectPeer(num - 1)
						}
						return m, nil
					}
					candidate := m.numBuf + k
					parsed, err := strconv.Atoi(candidate)
					if err != nil || parsed > len(m.peers) {
						// Restart prefix with the newly typed single digit if valid.
						if num <= len(m.peers) {
							if num*10 > len(m.peers) {
								return m.selectPeer(num - 1)
							}
							m.numBuf = k
						} else {
							m.numBuf = ""
						}
						return m, nil
					}
					m.numBuf = candidate
					if parsed*10 > len(m.peers) {
						return m.selectPeer(parsed - 1)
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
	maxW := m.width
	if maxW <= 0 {
		maxW = 80
	}

	spinFrames := []string{"|", "/", "-", "\\"}
	status := okStyle.Render("Scan complete")
	if m.scanning {
		status = keyStyle.Render(fmt.Sprintf("Scanning LAN %s", spinFrames[m.spinnerIdx]))
	}
	lines = append(lines, ansi.Truncate(titleStyle.Render("Quick Share — Select Target Device"), maxW, ""))
	lines = append(lines, ansi.Truncate(fmt.Sprintf("%s  %s", status, subStyle.Render(fmt.Sprintf("(%d found)", len(m.peers)))), maxW, "..."))
	toolbar, hits := m.renderToolbar()
	m.toolbarHits = hits
	lines = append(lines, ansi.Truncate(toolbar, maxW, ""))
	lines = append(lines, "")

	if len(m.peers) == 0 {
		if m.scanErr != "" {
			lines = append(lines, ansi.Truncate(errStyle.Render("  Scan error: "+m.scanErr), maxW, "..."))
		} else if m.scanning {
			lines = append(lines, ansi.Truncate(subStyle.Render("  Listening for Quick Share devices... (appear immediately when found)"), maxW, "..."))
		} else {
			lines = append(lines, ansi.Truncate(errStyle.Render("  No Quick Share devices found. Ensure receiver is visible to Everyone, or click [q:QR Code]."), maxW, "..."))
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
			targetInfo := fmt.Sprintf("%v", p.Addrs())
			if len(p.Addrs()) == 0 && p.HasBTAddr {
				targetInfo = fmt.Sprintf("BT %02X:%02X:%02X:%02X:%02X:%02X", p.BTAddr[0], p.BTAddr[1], p.BTAddr[2], p.BTAddr[3], p.BTAddr[4], p.BTAddr[5])
			}
			text := fmt.Sprintf("%s[%d] %-20s [%s] (%s, ID: %s, %s)", prefix, i+1, name, p.TransportLabel(), p.DeviceType, p.EndpointID, targetInfo)
			var rendered string
			if i == m.cursor {
				rendered = activeStyle.Render(text)
			} else {
				rendered = normalStyle.Render(text)
			}
			lines = append(lines, ansi.Truncate(rendered, maxW, "..."))
		}
	}

	lines = append(lines, "")
	lines = append(lines, ansi.Truncate(subStyle.Render("Click a device or press its number (no Enter). r=rescan q=QR b=back 0=exit"), maxW, "..."))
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
