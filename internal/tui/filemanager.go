package tui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// FileManagerResult captures the user's choice from the terminal file manager.
type FileManagerResult struct {
	Files          []string
	Action         string // "files", "text", "url", "path", "back", "exit"
	SelectedLength int
}

type fmEntry struct {
	name     string
	fullPath string
	isDir    bool
	isParent bool
	size     int64
}

type buttonHit struct {
	startX int
	endX   int
	action string
}

type fmModel struct {
	cwd          string
	placesMode   bool
	allEntries   []fmEntry
	entries      []fmEntry
	selected     map[string]bool
	cursor       int
	offset       int
	showHidden   bool
	filterMode   bool
	filter       string
	statusMsg    string
	statusIsErr  bool
	width        int
	height       int
	toolbarHits  []buttonHit
	rowEntries   map[int]int // terminal Y -> index into m.entries
	lastClickRow int
	lastClickAt  time.Time
	result       FileManagerResult
	done         bool
}

// PickFiles opens an interactive clickable terminal file manager starting in startDir.
func PickFiles(ctx context.Context, startDir string) (FileManagerResult, error) {
	startDir = resolveStartDir(startDir)

	m := &fmModel{
		cwd:          startDir,
		selected:     make(map[string]bool),
		rowEntries:   make(map[int]int),
		lastClickRow: -1,
		width:        80,
		height:       24,
	}
	m.loadDir()

	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseCellMotion(), tea.WithContext(ctx))
	finalModel, err := p.Run()
	if err != nil {
		return FileManagerResult{}, err
	}
	res := finalModel.(*fmModel)
	if !res.done {
		return FileManagerResult{Action: "exit"}, nil
	}
	return res.result, nil
}

func resolveStartDir(startDir string) string {
	candidates := []string{startDir}
	if wd, err := os.Getwd(); err == nil && wd != "" {
		candidates = append(candidates, wd)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates, home)
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if abs, err := filepath.Abs(c); err == nil {
			if st, sErr := os.Stat(abs); sErr == nil && st.IsDir() {
				return abs
			}
		}
	}
	return string(filepath.Separator)
}

func (m *fmModel) Init() tea.Cmd { return nil }

func (m *fmModel) loadDir() {
	m.loadDirPath(m.cwd)
}

func (m *fmModel) loadDirPath(dir string) {
	dirEntries, err := os.ReadDir(dir)
	if err != nil {
		m.statusMsg = fmt.Sprintf("Cannot open %s: %v", dir, err)
		m.statusIsErr = true
		return
	}
	m.cwd = dir
	m.placesMode = false

	var dirs, files []fmEntry
	for _, de := range dirEntries {
		name := de.Name()
		if !m.showHidden && strings.HasPrefix(name, ".") {
			continue
		}
		info, iErr := de.Info()
		var sz int64
		if iErr == nil {
			sz = info.Size()
		}
		isDir := de.IsDir()
		if info != nil && info.Mode()&os.ModeSymlink != 0 {
			if st, sErr := os.Stat(filepath.Join(m.cwd, name)); sErr == nil {
				isDir = st.IsDir()
				sz = st.Size()
			}
		}
		ent := fmEntry{
			name:     name,
			fullPath: filepath.Join(m.cwd, name),
			isDir:    isDir,
			size:     sz,
		}
		if isDir {
			dirs = append(dirs, ent)
		} else {
			files = append(files, ent)
		}
	}

	sort.Slice(dirs, func(i, j int) bool { return strings.ToLower(dirs[i].name) < strings.ToLower(dirs[j].name) })
	sort.Slice(files, func(i, j int) bool { return strings.ToLower(files[i].name) < strings.ToLower(files[j].name) })

	list := make([]fmEntry, 0, 1+len(dirs)+len(files))
	parent := filepath.Dir(m.cwd)
	parentLabel := ".. (Parent Directory)"
	if parent == m.cwd {
		parentLabel = ".. (Drives & Quick Locations)"
	}
	list = append(list, fmEntry{
		name:     parentLabel,
		fullPath: parent,
		isDir:    true,
		isParent: true,
	})
	list = append(list, dirs...)
	list = append(list, files...)
	m.allEntries = list
	m.applyFilter()
	m.cursor = 0
	m.offset = 0
	m.statusMsg = ""
	m.statusIsErr = false
}

func (m *fmModel) loadPlaces() {
	m.placesMode = true
	m.filter = ""
	m.allEntries = discoverPlaces()
	m.applyFilter()
	m.cursor = 0
	m.offset = 0
	m.statusMsg = ""
	m.statusIsErr = false
}

func discoverPlaces() []fmEntry {
	var places []fmEntry
	seen := make(map[string]struct{})
	addPlace := func(label, p string) {
		if p == "" {
			return
		}
		clean := filepath.Clean(p)
		if _, ok := seen[clean]; ok {
			return
		}
		st, err := os.Stat(clean)
		if err != nil || !st.IsDir() {
			return
		}
		seen[clean] = struct{}{}
		places = append(places, fmEntry{
			name:     label,
			fullPath: clean,
			isDir:    true,
		})
	}

	if home, err := os.UserHomeDir(); err == nil && home != "" {
		addPlace("Home ("+home+")", home)
		for _, sub := range []string{"quickshare", "Downloads", "Desktop", "Documents", "Pictures", "Videos", "Music"} {
			addPlace(sub, filepath.Join(home, sub))
		}
	}

	if runtime.GOOS == "windows" {
		for c := 'A'; c <= 'Z'; c++ {
			drv := fmt.Sprintf("%c:\\", c)
			addPlace("Drive "+drv, drv)
		}
	} else {
		addPlace("Root (/)", "/")
		var mountParents []string
		if user := os.Getenv("USER"); user != "" {
			mountParents = append(mountParents, filepath.Join("/media", user), filepath.Join("/run/media", user))
		}
		mountParents = append(mountParents, "/media", "/mnt")
		for _, mp := range mountParents {
			if entries, err := os.ReadDir(mp); err == nil {
				for _, e := range entries {
					if e.IsDir() {
						addPlace("Mount: "+e.Name(), filepath.Join(mp, e.Name()))
					}
				}
			}
		}
	}
	return places
}

func (m *fmModel) applyFilter() {
	if m.filter == "" {
		m.entries = m.allEntries
		return
	}
	q := strings.ToLower(m.filter)
	filtered := make([]fmEntry, 0, len(m.allEntries))
	for _, e := range m.allEntries {
		if e.isParent || strings.Contains(strings.ToLower(e.name), q) {
			filtered = append(filtered, e)
		}
	}
	m.entries = filtered
	if m.cursor >= len(m.entries) {
		m.cursor = maxInt(0, len(m.entries)-1)
	}
}

func (m *fmModel) listHeight() int {
	// Header = 4 lines (title, path, toolbar, divider); Footer = 2 lines (status, help).
	h := m.height - 6
	if h < 5 {
		h = 5
	}
	return h
}

func (m *fmModel) ensureVisible() {
	lh := m.listHeight()
	if m.cursor < m.offset {
		m.offset = m.cursor
	}
	if m.cursor >= m.offset+lh {
		m.offset = m.cursor - lh + 1
	}
	if m.offset < 0 {
		m.offset = 0
	}
}

func (m *fmModel) selectedFilesList() []string {
	var out []string
	for p, ok := range m.selected {
		if ok {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

func (m *fmModel) triggerAction(action string) (tea.Model, tea.Cmd) {
	switch action {
	case "send":
		files := m.selectedFilesList()
		if len(files) == 0 && m.cursor >= 0 && m.cursor < len(m.entries) {
			cur := m.entries[m.cursor]
			if !cur.isParent {
				files = []string{cur.fullPath}
			}
		}
		if len(files) == 0 {
			m.statusMsg = "Select at least one file or folder first (Space or click)."
			m.statusIsErr = true
			return m, nil
		}
		m.result = FileManagerResult{Files: files, Action: "files"}
		m.done = true
		return m, tea.Quit
	case "up":
		if m.placesMode {
			m.loadDir()
			return m, nil
		}
		parent := filepath.Dir(m.cwd)
		if parent != m.cwd {
			m.filter = ""
			m.loadDirPath(parent)
		} else {
			m.loadPlaces()
		}
	case "places":
		if m.placesMode {
			m.loadDir()
		} else {
			m.loadPlaces()
		}
	case "hidden":
		m.showHidden = !m.showHidden
		m.loadDir()
	case "filter":
		m.filterMode = true
	case "text":
		m.result = FileManagerResult{Action: "text"}
		m.done = true
		return m, tea.Quit
	case "url":
		m.result = FileManagerResult{Action: "url"}
		m.done = true
		return m, tea.Quit
	case "path":
		m.result = FileManagerResult{Action: "path"}
		m.done = true
		return m, tea.Quit
	case "back":
		m.result = FileManagerResult{Action: "back"}
		m.done = true
		return m, tea.Quit
	case "exit":
		m.result = FileManagerResult{Action: "exit"}
		m.done = true
		return m, tea.Quit
	}
	return m, nil
}

func (m *fmModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.ensureVisible()

	case tea.KeyMsg:
		if m.filterMode {
			switch msg.Type {
			case tea.KeyCtrlC:
				return m.triggerAction("exit")
			case tea.KeyEsc:
				m.filterMode = false
				m.filter = ""
				m.applyFilter()
			case tea.KeyEnter:
				m.filterMode = false
			case tea.KeyBackspace:
				if len(m.filter) > 0 {
					r := []rune(m.filter)
					m.filter = string(r[:len(r)-1])
					m.applyFilter()
				}
			case tea.KeySpace:
				m.filter += " "
				m.applyFilter()
			case tea.KeyRunes:
				m.filter += string(msg.Runes)
				m.applyFilter()
			}
			return m, nil
		}

		switch msg.Type {
		case tea.KeyCtrlC:
			return m.triggerAction("exit")
		case tea.KeyEsc:
			if m.filter != "" {
				m.filter = ""
				m.applyFilter()
				return m, nil
			}
			return m.triggerAction("back")
		case tea.KeyUp:
			if m.cursor > 0 {
				m.cursor--
				m.ensureVisible()
			}
		case tea.KeyDown:
			if m.cursor < len(m.entries)-1 {
				m.cursor++
				m.ensureVisible()
			}
		case tea.KeyPgUp:
			m.cursor = maxInt(0, m.cursor-m.listHeight())
			m.ensureVisible()
		case tea.KeyPgDown:
			m.cursor = minInt(maxInt(0, len(m.entries)-1), m.cursor+m.listHeight())
			m.ensureVisible()
		case tea.KeyHome:
			m.cursor = 0
			m.ensureVisible()
		case tea.KeyEnd:
			m.cursor = maxInt(0, len(m.entries)-1)
			m.ensureVisible()
		case tea.KeyBackspace, tea.KeyLeft:
			return m.triggerAction("up")
		case tea.KeyRight:
			if m.cursor >= 0 && m.cursor < len(m.entries) && m.entries[m.cursor].isDir {
				ent := m.entries[m.cursor]
				if ent.isParent && ent.fullPath == m.cwd {
					m.loadPlaces()
					return m, nil
				}
				m.filter = ""
				m.loadDirPath(ent.fullPath)
			}
		case tea.KeySpace:
			if m.cursor >= 0 && m.cursor < len(m.entries) {
				ent := m.entries[m.cursor]
				if !ent.isParent {
					if m.selected[ent.fullPath] {
						delete(m.selected, ent.fullPath)
					} else {
						m.selected[ent.fullPath] = true
					}
					if m.cursor < len(m.entries)-1 {
						m.cursor++
						m.ensureVisible()
					}
				}
			}
		case tea.KeyEnter:
			if m.cursor >= 0 && m.cursor < len(m.entries) {
				ent := m.entries[m.cursor]
				if ent.isParent && ent.fullPath == m.cwd {
					m.loadPlaces()
					return m, nil
				}
				if ent.isDir {
					m.filter = ""
					m.loadDirPath(ent.fullPath)
					return m, nil
				}
				return m.triggerAction("send")
			}
		case tea.KeyRunes:
			switch strings.ToLower(msg.String()) {
			case "k":
				if m.cursor > 0 {
					m.cursor--
					m.ensureVisible()
				}
			case "j":
				if m.cursor < len(m.entries)-1 {
					m.cursor++
					m.ensureVisible()
				}
			case "g":
				return m.triggerAction("places")
			case "s":
				return m.triggerAction("send")
			case ".":
				return m.triggerAction("hidden")
			case "/":
				return m.triggerAction("filter")
			case "t":
				return m.triggerAction("text")
			case "u":
				return m.triggerAction("url")
			case "p":
				return m.triggerAction("path")
			case "b":
				return m.triggerAction("back")
			case "0", "q":
				return m.triggerAction("exit")
			}
		}

	case tea.MouseMsg:
		if msg.Action == tea.MouseActionPress {
			switch msg.Button {
			case tea.MouseButtonWheelUp:
				if m.offset > 0 {
					m.offset--
					if m.cursor >= m.offset+m.listHeight() {
						m.cursor = m.offset + m.listHeight() - 1
					}
				}
				return m, nil
			case tea.MouseButtonWheelDown:
				maxOff := maxInt(0, len(m.entries)-m.listHeight())
				if m.offset < maxOff {
					m.offset++
					if m.cursor < m.offset {
						m.cursor = m.offset
					}
				}
				return m, nil
			case tea.MouseButtonLeft:
				// Check clickable toolbar on row 2
				if msg.Y == 2 {
					for _, b := range m.toolbarHits {
						if msg.X >= b.startX && msg.X < b.endX {
							return m.triggerAction(b.action)
						}
					}
					return m, nil
				}
				// Check file/folder row
				if idx, ok := m.rowEntries[msg.Y]; ok && idx >= 0 && idx < len(m.entries) {
					m.cursor = idx
					ent := m.entries[idx]
					now := time.Now()
					doubleClick := m.lastClickRow == idx && now.Sub(m.lastClickAt) < 450*time.Millisecond
					m.lastClickRow = idx
					m.lastClickAt = now

					if ent.isParent && ent.fullPath == m.cwd {
						m.loadPlaces()
						return m, nil
					}
					if ent.isDir {
						m.filter = ""
						m.loadDirPath(ent.fullPath)
						return m, nil
					}
					if doubleClick {
						m.selected[ent.fullPath] = true
						return m.triggerAction("send")
					}
					if m.selected[ent.fullPath] {
						delete(m.selected, ent.fullPath)
					} else {
						m.selected[ent.fullPath] = true
					}
				}
			}
		}
	}
	return m, nil
}

func (m *fmModel) View() string {
	m.rowEntries = make(map[int]int)
	var lines []string
	maxW := m.width
	if maxW <= 0 {
		maxW = 80
	}

	selCount := len(m.selected)
	// Row 0
	lines = append(lines, ansi.Truncate(titleStyle.Render("Quick Share — Terminal File Manager"), maxW, ""))
	// Row 1
	locLabel := "Folder: " + m.cwd
	if m.placesMode {
		locLabel = "Drives & Quick Locations (select to open)"
	}
	lines = append(lines, ansi.Truncate(fmt.Sprintf("%s  %s",
		subStyle.Render(locLabel),
		okStyle.Render(fmt.Sprintf("[Selected: %d]", selCount)),
	), maxW, "..."))
	// Row 2: clickable toolbar with exact X hit ranges
	toolbar, hits := m.renderToolbar(selCount)
	m.toolbarHits = hits
	lines = append(lines, ansi.Truncate(toolbar, maxW, ""))
	// Row 3
	lines = append(lines, subStyle.Render(strings.Repeat("─", minInt(maxInt(32, maxW), 96))))

	// Rows 4 .. 4+lh-1
	lh := m.listHeight()
	end := minInt(len(m.entries), m.offset+lh)
	for i := m.offset; i < end; i++ {
		row := len(lines)
		m.rowEntries[row] = i
		ent := m.entries[i]

		var mark string
		switch {
		case ent.isParent:
			mark = "   "
		case m.selected[ent.fullPath]:
			mark = "[✓]"
		default:
			mark = "[ ]"
		}

		var label string
		if ent.isParent {
			label = ent.name
		} else if ent.isDir {
			label = fmt.Sprintf("[DIR] %s/", ent.name)
			if m.placesMode {
				label = fmt.Sprintf("[LOC] %s", ent.name)
			}
		} else {
			nameW := maxInt(18, minInt(42, maxW-22))
			label = fmt.Sprintf("%-*s %10s", nameW, truncateLabel(ent.name, nameW), formatSize(ent.size))
		}

		lineText := fmt.Sprintf(" %s %s", mark, label)
		var rendered string
		if i == m.cursor {
			rendered = activeStyle.Render(lineText)
		} else if m.selected[ent.fullPath] {
			rendered = okStyle.Render(lineText)
		} else {
			rendered = normalStyle.Render(lineText)
		}
		lines = append(lines, ansi.Truncate(rendered, maxW, "..."))
	}
	for len(lines) < 4+lh {
		lines = append(lines, "")
	}

	// Footer
	if m.filterMode {
		lines = append(lines, ansi.Truncate(keyStyle.Render("Filter: "+m.filter+"▌")+"  "+subStyle.Render("(Enter: keep, Esc: clear)"), maxW, "..."))
	} else if m.statusMsg != "" {
		if m.statusIsErr {
			lines = append(lines, ansi.Truncate(errStyle.Render(m.statusMsg), maxW, "..."))
		} else {
			lines = append(lines, ansi.Truncate(okStyle.Render(m.statusMsg), maxW, "..."))
		}
	} else if m.filter != "" {
		lines = append(lines, ansi.Truncate(subStyle.Render(fmt.Sprintf("Active filter: %q (Esc to clear)", m.filter)), maxW, "..."))
	} else {
		lines = append(lines, ansi.Truncate(subStyle.Render("Click folder to open, click file to check/uncheck (double-click or Enter to send)."), maxW, "..."))
	}

	lines = append(lines, ansi.Truncate(subStyle.Render("Space=select  Enter=open/send  s=send  /=filter  .=hidden  t=text  u=url  0=exit"), maxW, "..."))
	return strings.Join(lines, "\n")
}

func (m *fmModel) renderToolbar(selCount int) (string, []buttonHit) {
	type spec struct {
		label   string
		action  string
		primary bool
	}
	specs := []spec{
		{label: fmt.Sprintf("Send(%d)", selCount), action: "send", primary: true},
		{label: "..Up", action: "up"},
		{label: "g:Drives", action: "places"},
		{label: "Dot", action: "hidden"},
		{label: "/Find", action: "filter"},
		{label: "t:Text", action: "text"},
		{label: "u:URL", action: "url"},
		{label: "p:Path", action: "path"},
		{label: "0:Exit", action: "exit"},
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

func formatSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func truncateLabel(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max <= 3 {
		if max <= 0 {
			return ""
		}
		return string(r[:max])
	}
	return string(r[:max-3]) + "..."
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
