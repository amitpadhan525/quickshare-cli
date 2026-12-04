use std::collections::{BTreeMap, BTreeSet};
use std::io::{self, IsTerminal, Write};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Mutex, OnceLock};
use std::time::{Duration, Instant};

use anyhow::{Result, anyhow};
use crossterm::cursor::{Hide, MoveTo, Show};
use crossterm::event::{
    self, DisableMouseCapture, EnableMouseCapture, Event, KeyCode, KeyEvent, KeyModifiers,
    MouseButton, MouseEventKind,
};
use crossterm::execute;
use crossterm::terminal::{
    Clear, ClearType, EnterAlternateScreen, LeaveAlternateScreen, disable_raw_mode,
    enable_raw_mode, size as term_size,
};
use rqs_lib::EndpointInfo;
use tokio::sync::broadcast;

#[derive(Clone, Debug)]
pub struct MenuOption {
    pub key: String,
    pub aliases: Vec<String>,
    pub label: String,
    pub desc: String,
    pub value: String,
}

impl MenuOption {
    pub fn new(key: &str, label: &str, desc: &str, value: &str) -> Self {
        Self {
            key: key.to_string(),
            aliases: Vec::new(),
            label: label.to_string(),
            desc: desc.to_string(),
            value: value.to_string(),
        }
    }

    pub fn with_aliases(mut self, aliases: &[&str]) -> Self {
        self.aliases = aliases.iter().map(|s| s.to_string()).collect();
        self
    }
}

#[derive(Clone, Debug)]
pub enum FileManagerAction {
    Files(Vec<String>),
    Text,
    Url,
    Path,
    Back,
    Exit,
}

#[derive(Clone, Debug)]
pub enum DevicePickerAction {
    Selected(EndpointInfo),
    Rescan,
    Back,
    Exit,
}

#[derive(Clone, Debug)]
pub enum PromptAction {
    Submit(String),
    Back,
    Exit,
}

pub fn is_tty() -> bool {
    io::stdin().is_terminal() && io::stdout().is_terminal()
}

pub fn prompt_line_sync(prompt: &str) -> Result<String> {
    print!("{prompt}");
    io::stdout().flush().ok();
    let mut line = String::new();
    let n = io::stdin().read_line(&mut line)?;
    if n == 0 {
        return Err(anyhow!("EOF on stdin"));
    }
    Ok(line.trim().to_string())
}

// Lipgloss-matching 256-color ANSI styling helpers.
fn s_title(s: &str) -> String {
    format!("\x1b[1;38;5;39m{s}\x1b[0m")
}
fn s_sub(s: &str) -> String {
    format!("\x1b[38;5;244m{s}\x1b[0m")
}
fn s_active(s: &str) -> String {
    format!("\x1b[1;38;5;15;48;5;26m {s} \x1b[0m")
}
fn s_normal(s: &str) -> String {
    format!("\x1b[38;5;252m {s} \x1b[0m")
}
fn s_key(s: &str) -> String {
    format!("\x1b[1;38;5;214m{s}\x1b[0m")
}
fn s_btn(s: &str) -> String {
    format!("\x1b[1;38;5;15;48;5;238m {s} \x1b[0m")
}
fn s_btn_primary(s: &str) -> String {
    format!("\x1b[1;38;5;15;48;5;28m {s} \x1b[0m")
}
fn s_dir(s: &str) -> String {
    format!("\x1b[38;5;39m {s} \x1b[0m")
}
fn s_ok_row(s: &str) -> String {
    format!("\x1b[38;5;42m {s} \x1b[0m")
}
fn s_err(s: &str) -> String {
    format!("\x1b[38;5;196m{s}\x1b[0m")
}
fn s_ok(s: &str) -> String {
    format!("\x1b[38;5;42m{s}\x1b[0m")
}

fn truncate_chars(s: &str, max_chars: usize) -> String {
    if max_chars == 0 {
        return String::new();
    }
    let count = s.chars().count();
    if count <= max_chars {
        return s.to_string();
    }
    if max_chars <= 3 {
        return s.chars().take(max_chars).collect();
    }
    let head: String = s.chars().take(max_chars - 3).collect();
    format!("{head}...")
}

pub fn human_bytes(n: u64) -> String {
    const UNITS: [&str; 6] = ["B", "KiB", "MiB", "GiB", "TiB", "PiB"];
    if n < 1024 {
        return format!("{n} B");
    }
    let mut val = n as f64;
    let mut idx = 0usize;
    while val >= 1024.0 && idx + 1 < UNITS.len() {
        val /= 1024.0;
        idx += 1;
    }
    format!("{val:.1} {}", UNITS[idx])
}

struct TuiGuard;

static TUI_ACTIVE: AtomicBool = AtomicBool::new(false);
static BUFFERED_LOGS: OnceLock<Mutex<Vec<u8>>> = OnceLock::new();

fn log_buffer() -> &'static Mutex<Vec<u8>> {
    BUFFERED_LOGS.get_or_init(|| Mutex::new(Vec::new()))
}

/// Returns a `Write` sink for `tracing` that buffers background logs while a
/// full-screen raw-mode TUI is open so logs never corrupt the alternate screen,
/// flushing them once `TuiGuard` exits.
pub fn tui_safe_log_writer() -> TuiSafeWriter {
    TuiSafeWriter
}

pub struct TuiSafeWriter;

impl io::Write for TuiSafeWriter {
    fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
        if TUI_ACTIVE.load(Ordering::SeqCst) {
            if let Ok(mut b) = log_buffer().lock() {
                if b.len() < 64 * 1024 {
                    b.extend_from_slice(buf);
                }
            }
            Ok(buf.len())
        } else {
            io::stderr().write(buf)
        }
    }

    fn flush(&mut self) -> io::Result<()> {
        if TUI_ACTIVE.load(Ordering::SeqCst) {
            Ok(())
        } else {
            io::stderr().flush()
        }
    }
}

fn flush_buffered_logs() {
    if let Ok(mut b) = log_buffer().lock() {
        if !b.is_empty() {
            let mut out = io::stderr();
            let _ = out.write_all(&b);
            let _ = out.flush();
            b.clear();
        }
    }
}

pub fn install_panic_hook() {
    let prev = std::panic::take_hook();
    std::panic::set_hook(Box::new(move |info| {
        TUI_ACTIVE.store(false, Ordering::SeqCst);
        let mut out = io::stdout();
        let _ = execute!(out, Show, DisableMouseCapture, LeaveAlternateScreen);
        let _ = disable_raw_mode();
        flush_buffered_logs();
        prev(info);
    }));
}

impl TuiGuard {
    fn enter() -> Result<Self> {
        TUI_ACTIVE.store(true, Ordering::SeqCst);
        if let Err(e) = enable_raw_mode() {
            TUI_ACTIVE.store(false, Ordering::SeqCst);
            return Err(e.into());
        }
        let mut out = io::stdout();
        if let Err(e) = execute!(out, EnterAlternateScreen, EnableMouseCapture, Hide) {
            let _ = disable_raw_mode();
            TUI_ACTIVE.store(false, Ordering::SeqCst);
            return Err(e.into());
        }
        Ok(Self)
    }
}

impl Drop for TuiGuard {
    fn drop(&mut self) {
        let mut out = io::stdout();
        let _ = execute!(out, Show, DisableMouseCapture, LeaveAlternateScreen);
        let _ = disable_raw_mode();
        TUI_ACTIVE.store(false, Ordering::SeqCst);
        flush_buffered_logs();
    }
}

#[derive(Clone)]
struct ButtonHit {
    start_x: u16,
    end_x: u16,
    action: String,
}

fn render_screen(lines: &[String]) {
    let mut out = io::stdout();
    let _ = execute!(out, MoveTo(0, 0), Clear(ClearType::All));
    for (idx, line) in lines.iter().enumerate() {
        if idx > 0 {
            let _ = write!(out, "\r\n");
        }
        let _ = write!(out, " {line}");
    }
    let _ = out.flush();
}

pub fn select_menu(
    title: &str,
    subtitle: &str,
    details: &[String],
    options: &[MenuOption],
) -> Result<Option<String>> {
    if options.is_empty() {
        return Ok(None);
    }
    if !is_tty() {
        println!("{title}");
        if !subtitle.is_empty() {
            println!("{subtitle}");
        }
        for d in details {
            println!("{d}");
        }
        for opt in options {
            if opt.desc.is_empty() {
                println!("  {}. {}", opt.key, opt.label);
            } else {
                println!("  {}. {} ({})", opt.key, opt.label, opt.desc);
            }
        }
        let line = prompt_line_sync("Select option: ")?;
        let ans = line.trim().to_ascii_lowercase();
        for opt in options {
            if opt.key.eq_ignore_ascii_case(&ans)
                || opt.value.eq_ignore_ascii_case(&ans)
                || opt.aliases.iter().any(|a| a.eq_ignore_ascii_case(&ans))
            {
                return Ok(Some(opt.value.clone()));
            }
        }
        return Err(anyhow!("invalid selection {line:?}"));
    }

    let _guard = TuiGuard::enter()?;
    let mut cursor = 0usize;

    loop {
        let (tw, th) = term_size().unwrap_or((80, 24));
        let max_w = (tw as usize).saturating_sub(2).max(20);
        let max_h = th as usize;

        let mut shown_details: Vec<String> = details.to_vec();
        if max_h > 0 && !shown_details.is_empty() {
            let avail = max_h.saturating_sub(options.len() + 7).max(1);
            if shown_details.len() > avail {
                if avail > 1 {
                    let rem = shown_details.len() - (avail - 1);
                    shown_details.truncate(avail - 1);
                    shown_details.push(format!("  ... and {rem} more"));
                } else {
                    shown_details = vec![format!("  ({} items)", shown_details.len())];
                }
            }
        }

        let mut lines = Vec::new();
        lines.push(s_title(&truncate_chars(title, max_w)));
        if !subtitle.is_empty() {
            lines.push(s_sub(&truncate_chars(subtitle, max_w)));
        }
        lines.push(s_sub(&"─".repeat(max_w.min(72))));
        for d in &shown_details {
            lines.push(s_normal(&truncate_chars(d, max_w.saturating_sub(4))));
        }
        if !shown_details.is_empty() {
            lines.push(String::new());
        }

        let mut row_map: BTreeMap<u16, usize> = BTreeMap::new();
        for (i, opt) in options.iter().enumerate() {
            let row = lines.len() as u16;
            row_map.insert(row, i);
            let prefix = if i == cursor { "▸ " } else { "  " };
            let mut text = format!("{prefix}[{}] {}", opt.key, opt.label);
            if !opt.desc.is_empty() {
                text.push_str("  ·  ");
                text.push_str(&opt.desc);
            }
            let clipped = truncate_chars(&text, max_w.saturating_sub(4));
            if i == cursor {
                lines.push(s_active(&clipped));
            } else {
                lines.push(s_normal(&clipped));
            }
        }

        lines.push(String::new());
        lines.push(s_sub(&truncate_chars(
            "Click, press key, or ↑/↓ + Enter · Esc: Back",
            max_w,
        )));

        render_screen(&lines);

        match event::read()? {
            Event::Key(KeyEvent {
                code, modifiers, ..
            }) => {
                if modifiers.contains(KeyModifiers::CONTROL) && matches!(code, KeyCode::Char('c')) {
                    return Ok(None);
                }
                match code {
                    KeyCode::Esc => return Ok(None),
                    KeyCode::Up => {
                        cursor = if cursor > 0 {
                            cursor - 1
                        } else {
                            options.len() - 1
                        };
                    }
                    KeyCode::Down => {
                        cursor = (cursor + 1) % options.len();
                    }
                    KeyCode::Enter => {
                        return Ok(Some(options[cursor].value.clone()));
                    }
                    KeyCode::Char(ch) => {
                        let k = ch.to_ascii_lowercase().to_string();
                        for opt in options {
                            if opt.key.eq_ignore_ascii_case(&k)
                                || opt.aliases.iter().any(|a| a.eq_ignore_ascii_case(&k))
                            {
                                return Ok(Some(opt.value.clone()));
                            }
                        }
                        if k == "k" && cursor > 0 {
                            cursor -= 1;
                        } else if k == "j" && cursor + 1 < options.len() {
                            cursor += 1;
                        }
                    }
                    _ => {}
                }
            }
            Event::Mouse(m) => match m.kind {
                MouseEventKind::Down(MouseButton::Left) => {
                    if let Some(&idx) = row_map.get(&m.row) {
                        return Ok(Some(options[idx].value.clone()));
                    }
                }
                MouseEventKind::Moved => {
                    if let Some(&idx) = row_map.get(&m.row) {
                        cursor = idx;
                    }
                }
                _ => {}
            },
            Event::Resize(_, _) => {}
            _ => {}
        }
    }
}

pub fn confirm_transfer(subtitle: &str, detail_lines: &[String]) -> Result<bool> {
    if !is_tty() {
        println!("\nIncoming Quick Share Transfer");
        println!("{subtitle}");
        for d in detail_lines {
            println!("  {d}");
        }
        let ans = prompt_line_sync("Accept transfer? [y/N]: ").unwrap_or_default();
        let a = ans.trim().to_ascii_lowercase();
        return Ok(matches!(a.as_str(), "y" | "yes" | "1"));
    }

    let opts = vec![
        MenuOption::new("y", "Accept Transfer", "(or press 1 / Enter)", "accept")
            .with_aliases(&["1"]),
        MenuOption::new("n", "Reject Transfer", "(or press 0 / Esc)", "reject")
            .with_aliases(&["0"]),
    ];
    let choice = select_menu("Incoming Quick Share Transfer", subtitle, detail_lines, &opts)?;
    Ok(matches!(choice.as_deref(), Some("accept")))
}

pub fn prompt_text(title: &str, subtitle: &str, placeholder: &str) -> Result<PromptAction> {
    if !is_tty() {
        let line = prompt_line_sync(&format!("{title}: "))?;
        let trimmed = line.trim();
        if trimmed == "0" {
            return Ok(PromptAction::Exit);
        }
        if trimmed.eq_ignore_ascii_case("b") {
            return Ok(PromptAction::Back);
        }
        return Ok(PromptAction::Submit(trimmed.to_string()));
    }

    let _guard = TuiGuard::enter()?;
    let mut value = String::new();

    loop {
        let (tw, _) = term_size().unwrap_or((80, 24));
        let max_w = (tw as usize).saturating_sub(2).max(20);

        let specs = [
            (" Submit (Enter) ", "submit", true),
            (" Back (Esc) ", "back", false),
            (" Exit ", "exit", false),
        ];
        let mut btn_str = String::new();
        let mut hits = Vec::new();
        let mut x: u16 = 2; // render_screen prepends a leading space to each line
        for (i, (label, action, primary)) in specs.iter().enumerate() {
            if i > 0 {
                btn_str.push(' ');
                x += 1;
            }
            let rendered = if *primary {
                s_btn_primary(label)
            } else {
                s_btn(label)
            };
            let w = (label.chars().count() + 2) as u16;
            hits.push(ButtonHit {
                start_x: x,
                end_x: x + w,
                action: (*action).to_string(),
            });
            btn_str.push_str(&rendered);
            x += w;
        }

        let disp = if value.is_empty() && !placeholder.is_empty() {
            format!("▌ {}", s_sub(placeholder))
        } else {
            format!("{value}▌")
        };

        let mut lines = vec![
            s_title(&truncate_chars(title, max_w)),
            s_sub(&truncate_chars(subtitle, max_w)),
            s_sub(&"─".repeat(max_w.min(72))),
            format!("> {disp}"),
            String::new(),
        ];
        let btn_row = lines.len() as u16;
        lines.push(btn_str);
        lines.push(String::new());
        lines.push(s_sub(&truncate_chars(
            "Enter: Submit · Esc: Back · Ctrl+C: Cancel",
            max_w,
        )));
        render_screen(&lines);

        match event::read()? {
            Event::Key(KeyEvent {
                code, modifiers, ..
            }) => {
                if modifiers.contains(KeyModifiers::CONTROL) && matches!(code, KeyCode::Char('c')) {
                    return Ok(PromptAction::Exit);
                }
                match code {
                    KeyCode::Esc => return Ok(PromptAction::Back),
                    KeyCode::Enter => return Ok(PromptAction::Submit(value)),
                    KeyCode::Backspace => {
                        value.pop();
                    }
                    KeyCode::Char(c) => value.push(c),
                    _ => {}
                }
            }
            Event::Mouse(m) => {
                if matches!(m.kind, MouseEventKind::Down(MouseButton::Left)) && m.row == btn_row {
                    for b in &hits {
                        if m.column >= b.start_x && m.column < b.end_x {
                            return match b.action.as_str() {
                                "submit" => Ok(PromptAction::Submit(value)),
                                "back" => Ok(PromptAction::Back),
                                _ => Ok(PromptAction::Exit),
                            };
                        }
                    }
                }
            }
            Event::Resize(_, _) => {}
            _ => {}
        }
    }
}

#[derive(Clone)]
struct FmEntry {
    name: String,
    full_path: PathBuf,
    is_dir: bool,
    is_parent: bool,
    size: u64,
}

fn resolve_start_dir(start_dir: &Path) -> PathBuf {
    let mut candidates = vec![start_dir.to_path_buf()];
    if let Ok(wd) = std::env::current_dir() {
        candidates.push(wd);
    }
    if let Some(u) = dirs_next::UserDirs::new() {
        candidates.push(u.home_dir().to_path_buf());
    }
    for c in candidates {
        if c.is_dir() {
            return c;
        }
    }
    PathBuf::from("/")
}

fn discover_places() -> Vec<FmEntry> {
    let mut places = Vec::new();
    let mut seen = BTreeSet::new();
    let mut add_place = |label: String, p: PathBuf| {
        if let Ok(canon) = std::fs::canonicalize(&p) {
            if canon.is_dir() && seen.insert(canon.clone()) {
                places.push(FmEntry {
                    name: label,
                    full_path: canon,
                    is_dir: true,
                    is_parent: false,
                    size: 0,
                });
            }
        }
    };

    if let Some(u) = dirs_next::UserDirs::new() {
        let home = u.home_dir().to_path_buf();
        add_place(format!("Home ({})", home.display()), home.clone());
        for sub in [
            "quickshare",
            "Downloads",
            "Desktop",
            "Documents",
            "Pictures",
            "Videos",
            "Music",
        ] {
            add_place(sub.to_string(), home.join(sub));
        }
    }
    add_place("Root (/)".to_string(), PathBuf::from("/"));

    let mut mount_parents = vec![PathBuf::from("/media"), PathBuf::from("/mnt")];
    if let Ok(user) = std::env::var("USER") {
        if !user.is_empty() {
            mount_parents.insert(0, PathBuf::from("/media").join(&user));
            mount_parents.insert(1, PathBuf::from("/run/media").join(&user));
        }
    }
    for mp in mount_parents {
        if let Ok(rd) = std::fs::read_dir(mp) {
            for e in rd.flatten() {
                let p = e.path();
                if p.is_dir() {
                    let name = e.file_name().to_string_lossy().into_owned();
                    add_place(format!("Mount: {name}"), p);
                }
            }
        }
    }
    places
}

fn load_dir_entries(dir: &Path, show_hidden: bool) -> io::Result<Vec<FmEntry>> {
    let mut dirs = Vec::new();
    let mut files = Vec::new();
    for entry in std::fs::read_dir(dir)? {
        let entry = entry?;
        let name = entry.file_name().to_string_lossy().into_owned();
        if !show_hidden && name.starts_with('.') {
            continue;
        }
        let path = entry.path();
        let meta = std::fs::metadata(&path);
        let (is_dir, size) = match meta {
            Ok(m) => (m.is_dir(), m.len()),
            Err(_) => (entry.file_type().map(|t| t.is_dir()).unwrap_or(false), 0),
        };
        let item = FmEntry {
            name,
            full_path: path,
            is_dir,
            is_parent: false,
            size,
        };
        if is_dir {
            dirs.push(item);
        } else {
            files.push(item);
        }
    }
    dirs.sort_by_key(|e| e.name.to_ascii_lowercase());
    files.sort_by_key(|e| e.name.to_ascii_lowercase());

    let parent = dir.parent().unwrap_or(dir).to_path_buf();
    let parent_label = if parent == dir {
        ".. (Drives & Quick Locations)"
    } else {
        ".. (Parent Directory)"
    };

    let mut out = Vec::with_capacity(1 + dirs.len() + files.len());
    out.push(FmEntry {
        name: parent_label.to_string(),
        full_path: parent,
        is_dir: true,
        is_parent: true,
        size: 0,
    });
    out.extend(dirs);
    out.extend(files);
    Ok(out)
}

pub fn pick_files(start_dir: &Path) -> Result<FileManagerAction> {
    let _guard = TuiGuard::enter()?;
    let mut cwd = resolve_start_dir(start_dir);
    let mut places_mode = false;
    let mut show_hidden = false;
    let mut filter_mode = false;
    let mut filter = String::new();
    let mut selected: BTreeSet<PathBuf> = BTreeSet::new();
    let mut all_entries = load_dir_entries(&cwd, show_hidden).unwrap_or_else(|_| discover_places());
    let mut cursor: usize = 0;
    let mut offset: usize = 0;
    let mut status_msg = String::new();
    let mut status_err = false;
    let mut last_click: Option<(usize, Instant)> = None;

    loop {
        let entries: Vec<FmEntry> = if filter.is_empty() {
            all_entries.clone()
        } else {
            let q = filter.to_ascii_lowercase();
            all_entries
                .iter()
                .filter(|e| e.is_parent || e.name.to_ascii_lowercase().contains(&q))
                .cloned()
                .collect()
        };
        if cursor >= entries.len() {
            cursor = entries.len().saturating_sub(1);
        }

        let (tw, th) = term_size().unwrap_or((80, 24));
        let max_w = (tw as usize).saturating_sub(2).max(32);
        let list_h = (th as usize).saturating_sub(6).max(5);
        if cursor < offset {
            offset = cursor;
        }
        if cursor >= offset + list_h {
            offset = cursor - list_h + 1;
        }

        let sel_count = selected.len();
        let mut lines = Vec::new();
        lines.push(s_title(&truncate_chars("Send Files", max_w)));

        let loc_label = if places_mode {
            "Quick Locations".to_string()
        } else {
            format!("Folder: {}", cwd.display())
        };
        let sel_badge = if sel_count == 0 {
            String::new()
        } else {
            format!("  {}", s_ok(&format!("({sel_count} selected)")))
        };
        lines.push(format!(
            "{}{}",
            s_sub(&truncate_chars(&loc_label, max_w.saturating_sub(18))),
            sel_badge
        ));

        let send_lbl = if sel_count == 0 {
            "Send".to_string()
        } else {
            format!("Send ({sel_count})")
        };
        let specs = [
            (send_lbl.as_str(), "send", true),
            ("Up", "up", false),
            ("Places", "places", false),
            ("Text", "text", false),
            ("URL", "url", false),
            ("Back", "back", false),
        ];
        let mut toolbar = String::new();
        let mut toolbar_hits = Vec::new();
        let mut x: u16 = 2; // render_screen prepends a leading space to each line
        for (i, (label, action, primary)) in specs.iter().enumerate() {
            if i > 0 {
                toolbar.push(' ');
                x += 1;
            }
            let rendered = if *primary {
                s_btn_primary(label)
            } else {
                s_btn(label)
            };
            let w = (label.chars().count() + 2) as u16;
            toolbar_hits.push(ButtonHit {
                start_x: x,
                end_x: x + w,
                action: (*action).to_string(),
            });
            toolbar.push_str(&rendered);
            x += w;
        }
        let toolbar_row = lines.len() as u16;
        lines.push(toolbar);
        lines.push(s_sub(&"─".repeat(max_w.min(84))));

        let mut row_entries: BTreeMap<u16, usize> = BTreeMap::new();
        let end = entries.len().min(offset + list_h);
        for (i, ent) in entries.iter().enumerate().take(end).skip(offset) {
            let row = lines.len() as u16;
            row_entries.insert(row, i);
            let mark = if ent.is_parent {
                "   "
            } else if selected.contains(&ent.full_path) {
                "[✓]"
            } else {
                "[ ]"
            };
            let label = if ent.is_parent {
                if ent.full_path == cwd {
                    "Quick Locations".to_string()
                } else {
                    ".. (Parent folder)".to_string()
                }
            } else if ent.is_dir {
                if places_mode {
                    ent.name.clone()
                } else {
                    format!("{}/", ent.name)
                }
            } else {
                let name_w = max_w.saturating_sub(22).clamp(18, 44);
                format!(
                    "{:<width$} {:>10}",
                    truncate_chars(&ent.name, name_w),
                    human_bytes(ent.size),
                    width = name_w
                )
            };
            let line_text = truncate_chars(&format!(" {mark} {label}"), max_w.saturating_sub(4));
            if i == cursor {
                lines.push(s_active(&line_text));
            } else if selected.contains(&ent.full_path) {
                lines.push(s_ok_row(&line_text));
            } else if ent.is_dir {
                lines.push(s_dir(&line_text));
            } else {
                lines.push(s_normal(&line_text));
            }
        }
        while lines.len() < 4 + list_h {
            lines.push(String::new());
        }

        if filter_mode {
            lines.push(format!(
                "{}  {}",
                s_key(&format!("Filter: {filter}▌")),
                s_sub("(Enter: apply, Esc: clear)")
            ));
        } else if !status_msg.is_empty() {
            let clipped = truncate_chars(&status_msg, max_w);
            lines.push(if status_err {
                s_err(&clipped)
            } else {
                s_ok(&clipped)
            });
        } else if !filter.is_empty() {
            lines.push(s_sub(&truncate_chars(
                &format!("Filter: {filter:?} · Esc to clear"),
                max_w,
            )));
        } else {
            lines.push(s_sub(&truncate_chars(
                "Enter: Open/Send · Space: Select · /: Filter · .: Hidden · Esc: Back",
                max_w,
            )));
        }

        render_screen(&lines);

        let mut run_action: Option<String> = None;
        match event::read()? {
            Event::Key(KeyEvent {
                code, modifiers, ..
            }) => {
                if modifiers.contains(KeyModifiers::CONTROL) && matches!(code, KeyCode::Char('c')) {
                    return Ok(FileManagerAction::Exit);
                }
                if filter_mode {
                    match code {
                        KeyCode::Esc => {
                            filter_mode = false;
                            filter.clear();
                        }
                        KeyCode::Enter => {
                            filter_mode = false;
                        }
                        KeyCode::Backspace => {
                            filter.pop();
                        }
                        KeyCode::Char(c) => {
                            filter.push(c);
                        }
                        _ => {}
                    }
                    continue;
                }
                match code {
                    KeyCode::Esc => {
                        if !filter.is_empty() {
                            filter.clear();
                        } else {
                            return Ok(FileManagerAction::Back);
                        }
                    }
                    KeyCode::Up => cursor = cursor.saturating_sub(1),
                    KeyCode::Down => {
                        if cursor + 1 < entries.len() {
                            cursor += 1;
                        }
                    }
                    KeyCode::PageUp => cursor = cursor.saturating_sub(list_h),
                    KeyCode::PageDown => {
                        cursor = (cursor + list_h).min(entries.len().saturating_sub(1));
                    }
                    KeyCode::Home => cursor = 0,
                    KeyCode::End => cursor = entries.len().saturating_sub(1),
                    KeyCode::Backspace | KeyCode::Left => run_action = Some("up".to_string()),
                    KeyCode::Right => {
                        if let Some(ent) = entries.get(cursor) {
                            if ent.is_dir {
                                if ent.is_parent && ent.full_path == cwd {
                                    places_mode = true;
                                    all_entries = discover_places();
                                    cursor = 0;
                                    offset = 0;
                                } else {
                                    match load_dir_entries(&ent.full_path, show_hidden) {
                                        Ok(next) => {
                                            cwd = ent.full_path.clone();
                                            places_mode = false;
                                            filter.clear();
                                            all_entries = next;
                                            cursor = 0;
                                            offset = 0;
                                            status_msg.clear();
                                        }
                                        Err(e) => {
                                            status_msg = format!("Cannot open {}: {e}", ent.full_path.display());
                                            status_err = true;
                                        }
                                    }
                                }
                            }
                        }
                    }
                    KeyCode::Char(' ') => {
                        if let Some(ent) = entries.get(cursor) {
                            if !ent.is_parent {
                                if !selected.remove(&ent.full_path) {
                                    selected.insert(ent.full_path.clone());
                                }
                                if cursor + 1 < entries.len() {
                                    cursor += 1;
                                }
                            }
                        }
                    }
                    KeyCode::Enter => {
                        if let Some(ent) = entries.get(cursor) {
                            if ent.is_parent && ent.full_path == cwd {
                                places_mode = true;
                                filter.clear();
                                all_entries = discover_places();
                                cursor = 0;
                                offset = 0;
                            } else if ent.is_dir {
                                match load_dir_entries(&ent.full_path, show_hidden) {
                                    Ok(next) => {
                                        cwd = ent.full_path.clone();
                                        places_mode = false;
                                        filter.clear();
                                        all_entries = next;
                                        cursor = 0;
                                        offset = 0;
                                        status_msg.clear();
                                    }
                                    Err(e) => {
                                        status_msg = format!("Cannot open {}: {e}", ent.full_path.display());
                                        status_err = true;
                                    }
                                }
                            } else {
                                run_action = Some("send".to_string());
                            }
                        }
                    }
                    KeyCode::Char(c) => match c.to_ascii_lowercase() {
                        'k' => cursor = cursor.saturating_sub(1),
                        'j' => {
                            if cursor + 1 < entries.len() {
                                cursor += 1;
                            }
                        }
                        'g' => run_action = Some("places".to_string()),
                        's' => run_action = Some("send".to_string()),
                        '.' => run_action = Some("hidden".to_string()),
                        '/' => run_action = Some("filter".to_string()),
                        't' => run_action = Some("text".to_string()),
                        'u' => run_action = Some("url".to_string()),
                        'p' => run_action = Some("path".to_string()),
                        'b' => run_action = Some("back".to_string()),
                        '0' | 'q' => run_action = Some("exit".to_string()),
                        _ => {}
                    },
                    _ => {}
                }
            }
            Event::Mouse(m) => match m.kind {
                MouseEventKind::ScrollUp => {
                    if offset > 0 {
                        offset -= 1;
                        if cursor >= offset + list_h {
                            cursor = offset + list_h - 1;
                        }
                    }
                }
                MouseEventKind::ScrollDown => {
                    let max_off = entries.len().saturating_sub(list_h);
                    if offset < max_off {
                        offset += 1;
                        if cursor < offset {
                            cursor = offset;
                        }
                    }
                }
                MouseEventKind::Down(MouseButton::Left) => {
                    if m.row == toolbar_row {
                        for b in &toolbar_hits {
                            if m.column >= b.start_x && m.column < b.end_x {
                                run_action = Some(b.action.clone());
                                break;
                            }
                        }
                    } else if let Some(&idx) = row_entries.get(&m.row) {
                        cursor = idx;
                        let now = Instant::now();
                        let dbl = last_click
                            .is_some_and(|(r, t)| r == idx && now.duration_since(t) < Duration::from_millis(450));
                        last_click = Some((idx, now));
                        if let Some(ent) = entries.get(idx) {
                            if ent.is_parent && ent.full_path == cwd {
                                places_mode = true;
                                filter.clear();
                                all_entries = discover_places();
                                cursor = 0;
                                offset = 0;
                            } else if ent.is_dir {
                                match load_dir_entries(&ent.full_path, show_hidden) {
                                    Ok(next) => {
                                        cwd = ent.full_path.clone();
                                        places_mode = false;
                                        filter.clear();
                                        all_entries = next;
                                        cursor = 0;
                                        offset = 0;
                                        status_msg.clear();
                                    }
                                    Err(e) => {
                                        status_msg = format!("Cannot open {}: {e}", ent.full_path.display());
                                        status_err = true;
                                    }
                                }
                            } else if dbl {
                                selected.insert(ent.full_path.clone());
                                run_action = Some("send".to_string());
                            } else if !selected.remove(&ent.full_path) {
                                selected.insert(ent.full_path.clone());
                            }
                        }
                    }
                }
                _ => {}
            },
            _ => {}
        }

        if let Some(action) = run_action {
            match action.as_str() {
                "send" => {
                    let mut files: Vec<String> = selected
                        .iter()
                        .map(|p| p.to_string_lossy().into_owned())
                        .collect();
                    if files.is_empty() {
                        if let Some(ent) = entries.get(cursor) {
                            if !ent.is_parent {
                                files.push(ent.full_path.to_string_lossy().into_owned());
                            }
                        }
                    }
                    if files.is_empty() {
                        status_msg = "Select at least one file or folder first (Space or click).".to_string();
                        status_err = true;
                    } else {
                        return Ok(FileManagerAction::Files(files));
                    }
                }
                "up" => {
                    if places_mode {
                        places_mode = false;
                        all_entries = load_dir_entries(&cwd, show_hidden).unwrap_or_default();
                        cursor = 0;
                        offset = 0;
                    } else if let Some(parent) = cwd.parent().map(Path::to_path_buf) {
                        if parent != cwd {
                            filter.clear();
                            if let Ok(next) = load_dir_entries(&parent, show_hidden) {
                                cwd = parent;
                                all_entries = next;
                                cursor = 0;
                                offset = 0;
                                status_msg.clear();
                            }
                        } else {
                            places_mode = true;
                            filter.clear();
                            all_entries = discover_places();
                            cursor = 0;
                            offset = 0;
                        }
                    } else {
                        places_mode = true;
                        filter.clear();
                        all_entries = discover_places();
                        cursor = 0;
                        offset = 0;
                    }
                }
                "places" => {
                    places_mode = !places_mode;
                    filter.clear();
                    all_entries = if places_mode {
                        discover_places()
                    } else {
                        load_dir_entries(&cwd, show_hidden).unwrap_or_default()
                    };
                    cursor = 0;
                    offset = 0;
                }
                "hidden" => {
                    show_hidden = !show_hidden;
                    if !places_mode {
                        all_entries = load_dir_entries(&cwd, show_hidden).unwrap_or_default();
                        cursor = 0;
                        offset = 0;
                    }
                }
                "filter" => filter_mode = true,
                "text" => return Ok(FileManagerAction::Text),
                "url" => return Ok(FileManagerAction::Url),
                "path" => return Ok(FileManagerAction::Path),
                "back" => return Ok(FileManagerAction::Back),
                "exit" => return Ok(FileManagerAction::Exit),
                _ => {}
            }
        }
    }
}

fn device_kind_badge(ei: &EndpointInfo) -> &'static str {
    let dbg = ei
        .rtype
        .as_ref()
        .map(|d| format!("{d:?}"))
        .unwrap_or_default();
    if dbg.eq_ignore_ascii_case("Unknown") || dbg.is_empty() {
        "Device"
    } else if dbg.eq_ignore_ascii_case("Phone") {
        "Phone"
    } else if dbg.eq_ignore_ascii_case("Tablet") {
        "Tablet"
    } else if dbg.eq_ignore_ascii_case("Laptop") {
        "Laptop"
    } else {
        "Device"
    }
}

fn device_connection_badge(ei: &EndpointInfo) -> &'static str {
    if ei.ble_addr.is_some() {
        "Nearby · Fast Wi-Fi"
    } else if ei.ip.is_some() {
        "Same Wi-Fi"
    } else {
        "Nearby"
    }
}

pub fn pick_device(
    disc_rx: &mut broadcast::Receiver<EndpointInfo>,
    scan_dur: Duration,
) -> Result<DevicePickerAction> {
    let _guard = TuiGuard::enter()?;
    let mut peers: Vec<EndpointInfo> = Vec::new();
    let mut seen: BTreeMap<String, usize> = BTreeMap::new();
    let mut cursor: usize = 0;
    let mut num_buf = String::new();
    let mut spinner_idx: usize = 0;
    let started = Instant::now();

    loop {
        let mut updated = false;
        loop {
            match disc_rx.try_recv() {
                Ok(ei) => {
                    if ei.present == Some(false) {
                        continue;
                    }
                    if let Some(&idx) = seen.get(&ei.id) {
                        peers[idx] = ei;
                    } else {
                        seen.insert(ei.id.clone(), peers.len());
                        peers.push(ei);
                        updated = true;
                    }
                }
                Err(broadcast::error::TryRecvError::Lagged(_)) => continue,
                Err(_) => break,
            }
        }
        if updated {
            peers.sort_by_key(|ei| (ei.ble_addr.is_some(), ei.name.clone().unwrap_or_default()));
            seen.clear();
            for (idx, ei) in peers.iter().enumerate() {
                seen.insert(ei.id.clone(), idx);
            }
        }

        let scanning = started.elapsed() < scan_dur;
        let (tw, _) = term_size().unwrap_or((80, 24));
        let max_w = (tw as usize).saturating_sub(2).max(32);

        let spin_frames = ["⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"];
        let status = if scanning {
            s_key(&format!(
                "{} Scanning nearby devices...",
                spin_frames[spinner_idx % spin_frames.len()]
            ))
        } else {
            s_ok("Scan finished")
        };

        let mut lines = Vec::new();
        lines.push(s_title(&truncate_chars(
            "Select Target Device",
            max_w,
        )));
        lines.push(format!(
            "{status}  {}",
            s_sub(&format!("({} found)", peers.len()))
        ));

        let specs = [
            (" r:Rescan ", "rescan"),
            (" b:Back ", "back"),
            (" 0:Exit ", "exit"),
        ];
        let mut toolbar = String::new();
        let mut hits = Vec::new();
        let mut x: u16 = 2; // render_screen prepends a leading space to each line
        for (i, (label, action)) in specs.iter().enumerate() {
            if i > 0 {
                toolbar.push(' ');
                x += 1;
            }
            let w = (label.chars().count() + 2) as u16;
            hits.push(ButtonHit {
                start_x: x,
                end_x: x + w,
                action: (*action).to_string(),
            });
            toolbar.push_str(&s_btn(label));
            x += w;
        }
        let toolbar_row = lines.len() as u16;
        lines.push(toolbar);
        lines.push(s_sub(&"─".repeat(max_w.min(72))));

        let mut row_map: BTreeMap<u16, usize> = BTreeMap::new();
        if peers.is_empty() {
            if scanning {
                lines.push(s_sub(&truncate_chars(
                    "  Make sure Quick Share is open or set to Everyone on the receiving device...",
                    max_w,
                )));
            } else {
                lines.push(s_err(&truncate_chars(
                    "  No devices found. Set receiving device to Everyone, then press [r] to rescan.",
                    max_w,
                )));
            }
        } else {
            for (i, p) in peers.iter().enumerate() {
                let row = lines.len() as u16;
                row_map.insert(row, i);
                let name = p.name.as_deref().unwrap_or("Unnamed device");
                let prefix = if i == cursor { "▸ " } else { "  " };
                let text = truncate_chars(
                    &format!(
                        "{prefix}[{}] {:<22}  {} · {}",
                        i + 1,
                        name,
                        device_kind_badge(p),
                        device_connection_badge(p),
                    ),
                    max_w.saturating_sub(4),
                );
                if i == cursor {
                    lines.push(s_active(&text));
                } else {
                    lines.push(s_normal(&text));
                }
            }
        }

        lines.push(String::new());
        lines.push(s_sub(&truncate_chars(
            "Click a device or press its number to send · r: Rescan · Esc: Back",
            max_w,
        )));
        render_screen(&lines);

        if event::poll(Duration::from_millis(150))? {
            match event::read()? {
                Event::Key(KeyEvent {
                    code, modifiers, ..
                }) => {
                    if modifiers.contains(KeyModifiers::CONTROL)
                        && matches!(code, KeyCode::Char('c'))
                    {
                        return Ok(DevicePickerAction::Exit);
                    }
                    match code {
                        KeyCode::Esc => return Ok(DevicePickerAction::Back),
                        KeyCode::Up => {
                            num_buf.clear();
                            cursor = cursor.saturating_sub(1);
                        }
                        KeyCode::Down => {
                            num_buf.clear();
                            if cursor + 1 < peers.len() {
                                cursor += 1;
                            }
                        }
                        KeyCode::Backspace => {
                            num_buf.pop();
                        }
                        KeyCode::Enter => {
                            if !num_buf.is_empty() {
                                if let Ok(n) = num_buf.parse::<usize>() {
                                    if n >= 1 && n <= peers.len() {
                                        return Ok(DevicePickerAction::Selected(
                                            peers[n - 1].clone(),
                                        ));
                                    }
                                }
                                num_buf.clear();
                            }
                            if let Some(p) = peers.get(cursor) {
                                return Ok(DevicePickerAction::Selected(p.clone()));
                            }
                        }
                        KeyCode::Char(c) => {
                            let lc = c.to_ascii_lowercase();
                            match lc {
                                '0' => {
                                    if !num_buf.is_empty() {
                                        let cand = format!("{num_buf}0");
                                        if let Ok(n) = cand.parse::<usize>() {
                                            if n >= 1 && n <= peers.len() {
                                                return Ok(DevicePickerAction::Selected(
                                                    peers[n - 1].clone(),
                                                ));
                                            }
                                        }
                                        num_buf.clear();
                                    } else {
                                        return Ok(DevicePickerAction::Exit);
                                    }
                                }
                                'b' => return Ok(DevicePickerAction::Back),
                                'r' => return Ok(DevicePickerAction::Rescan),
                                'k' => {
                                    num_buf.clear();
                                    cursor = cursor.saturating_sub(1);
                                }
                                'j' => {
                                    num_buf.clear();
                                    if cursor + 1 < peers.len() {
                                        cursor += 1;
                                    }
                                }
                                '1'..='9' => {
                                    let d = (lc as u8 - b'0') as usize;
                                    if peers.len() <= 9 {
                                        if d <= peers.len() {
                                            return Ok(DevicePickerAction::Selected(
                                                peers[d - 1].clone(),
                                            ));
                                        }
                                    } else {
                                        num_buf.push(lc);
                                        if let Ok(parsed) = num_buf.parse::<usize>() {
                                            if parsed <= peers.len() && parsed * 10 > peers.len() {
                                                return Ok(DevicePickerAction::Selected(
                                                    peers[parsed - 1].clone(),
                                                ));
                                            } else if parsed > peers.len() {
                                                num_buf.clear();
                                            }
                                        }
                                    }
                                }
                                _ => {}
                            }
                        }
                        _ => {}
                    }
                }
                Event::Mouse(m) => match m.kind {
                    MouseEventKind::Down(MouseButton::Left) => {
                        if m.row == toolbar_row {
                            for b in &hits {
                                if m.column >= b.start_x && m.column < b.end_x {
                                    return Ok(match b.action.as_str() {
                                        "rescan" => DevicePickerAction::Rescan,
                                        "back" => DevicePickerAction::Back,
                                        _ => DevicePickerAction::Exit,
                                    });
                                }
                            }
                        } else if let Some(&idx) = row_map.get(&m.row) {
                            if let Some(p) = peers.get(idx) {
                                return Ok(DevicePickerAction::Selected(p.clone()));
                            }
                        }
                    }
                    MouseEventKind::Moved => {
                        if let Some(&idx) = row_map.get(&m.row) {
                            cursor = idx;
                        }
                    }
                    _ => {}
                },
                _ => {}
            }
        }
        if scanning {
            spinner_idx = spinner_idx.wrapping_add(1);
        }
    }
}
