package tui

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/amitpadhan525/quickshare-cli/internal/discovery"
	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
	tea "github.com/charmbracelet/bubbletea"
)

func TestMenuInstantNumberKeyAndMouseClick(t *testing.T) {
	opts := []MenuOption{
		{Key: "1", Label: "Send", Value: "send"},
		{Key: "2", Label: "Receive", Value: "receive"},
		{Key: "0", Label: "Exit", Value: "exit"},
	}

	// Instant number press without Enter
	m := &menuModel{title: "Quick Share", options: opts, lineMap: make(map[int]int)}
	_ = m.View()
	updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'1'}})
	if cmd == nil {
		t.Fatalf("expected quit cmd on instant hotkey press")
	}
	if updated.(*menuModel).chosen != "send" {
		t.Fatalf("chosen = %q, want send", updated.(*menuModel).chosen)
	}

	// Mouse click on "Receive" row
	m2 := &menuModel{title: "Quick Share", options: opts, lineMap: make(map[int]int)}
	_ = m2.View()
	var receiveRow int
	found := false
	for y, idx := range m2.lineMap {
		if idx == 1 {
			receiveRow = y
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("receive row missing from lineMap")
	}
	updated2, cmd2 := m2.Update(tea.MouseMsg{X: 4, Y: receiveRow, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	if cmd2 == nil {
		t.Fatalf("expected quit cmd on mouse click")
	}
	if updated2.(*menuModel).chosen != "receive" {
		t.Fatalf("chosen = %q, want receive", updated2.(*menuModel).chosen)
	}
}

func TestFileManagerNavigationSelectionAndClicks(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "photos")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	f1 := filepath.Join(dir, "doc.pdf")
	f2 := filepath.Join(sub, "pic.jpg")
	if err := os.WriteFile(f1, []byte("pdf"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f2, []byte("jpg"), 0o644); err != nil {
		t.Fatal(err)
	}

	m := &fmModel{
		cwd:          dir,
		selected:     make(map[string]bool),
		rowEntries:   make(map[int]int),
		lastClickRow: -1,
		width:        80,
		height:       24,
	}
	m.loadDir()
	_ = m.View()

	// Find photos dir row and click it to open
	var photosRow int
	for y, idx := range m.rowEntries {
		if m.entries[idx].name == "photos" {
			photosRow = y
			break
		}
	}
	m.Update(tea.MouseMsg{X: 5, Y: photosRow, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	if m.cwd != sub {
		t.Fatalf("cwd after clicking photos dir = %q, want %q", m.cwd, sub)
	}

	// Render inside photos dir, click pic.jpg to select, then click Send button on toolbar (row 2)
	_ = m.View()
	var picRow int
	for y, idx := range m.rowEntries {
		if m.entries[idx].name == "pic.jpg" {
			picRow = y
			break
		}
	}
	m.Update(tea.MouseMsg{X: 5, Y: picRow, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	if !m.selected[f2] {
		t.Fatalf("expected %s to be selected on click", f2)
	}

	sendBtnX := m.toolbarHits[0].startX + 1
	_, cmd := m.Update(tea.MouseMsg{X: sendBtnX, Y: 2, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	if cmd == nil || !m.done || m.result.Action != "files" {
		t.Fatalf("expected Send button click to finish with files, got done=%v result=%+v", m.done, m.result)
	}
	if len(m.result.Files) != 1 || m.result.Files[0] != f2 {
		t.Fatalf("result.Files = %v, want [%s]", m.result.Files, f2)
	}
}

func TestDiscoverPlacesDynamic(t *testing.T) {
	places := discoverPlaces()
	if len(places) == 0 {
		t.Fatalf("expected at least one dynamic place/drive")
	}
	for _, p := range places {
		if !p.isDir || p.fullPath == "" {
			t.Fatalf("unexpected place entry: %+v", p)
		}
	}
}

func TestDevicePickerInstantNumberAndClick(t *testing.T) {
	m := &dpModel{
		scanning: true,
		seen:     make(map[string]int),
		rowMap:   make(map[int]int),
	}
	peer := discovery.Peer{
		EndpointID: "Ab12",
		Name:       "Pixel 9",
		DeviceType: protocol.DevicePhone,
		IPs:        []net.IP{net.ParseIP("192.168.1.25")},
		Port:       45333,
	}
	m.peers = []discovery.Peer{peer}
	m.seen[peer.EndpointID] = 0
	_ = m.View()

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'1'}})
	if cmd == nil || !m.done || m.result.Action != "selected" || m.result.Peer.EndpointID != "Ab12" {
		t.Fatalf("expected instant selection of peer 1, got done=%v result=%+v", m.done, m.result)
	}
}

func TestPromptPasteDoesNotWrapBrackets(t *testing.T) {
	m := &promptModel{title: "URL", width: 80}
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("https://example.com"), Paste: true})
	if m.value != "https://example.com" {
		t.Fatalf("pasted value = %q, want https://example.com", m.value)
	}
}

func TestDevicePickerMultiDigitSelection(t *testing.T) {
	m := &dpModel{
		seen:   make(map[string]int),
		rowMap: make(map[int]int),
	}
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("P%03d", i+1)
		m.peers = append(m.peers, discovery.Peer{
			EndpointID: id,
			Name:       fmt.Sprintf("Device %d", i+1),
			DeviceType: protocol.DevicePhone,
			IPs:        []net.IP{net.ParseIP("192.168.1.25")},
			Port:       45333,
		})
		m.seen[id] = i
	}
	_ = m.View()

	// Typing '1' followed by '0' should select peer 10 (index 9), not exit.
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'1'}})
	if cmd != nil || m.done {
		t.Fatalf("expected first digit '1' to wait for second digit when 12 peers exist")
	}
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'0'}})
	if cmd == nil || !m.done || m.result.Action != "selected" || m.result.Peer.EndpointID != "P010" {
		t.Fatalf("expected selection of peer 10 (P010), got done=%v result=%+v", m.done, m.result)
	}
}

func TestMenuHotkeyBeforeVimNav(t *testing.T) {
	opts := []MenuOption{
		{Key: "1", Label: "First", Value: "first"},
		{Key: "j", Label: "Jump", Value: "jump"},
	}
	m := &menuModel{title: "Test", options: opts, lineMap: make(map[int]int)}
	_ = m.View()
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	if cmd == nil || m.chosen != "jump" {
		t.Fatalf("expected hotkey 'j' to select option, got chosen=%q", m.chosen)
	}
}
