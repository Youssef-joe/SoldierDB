//! Field-manual visuals for the SoldierDB shell. The palette, badge and copy
//! mirror the landing page (site/index.html, site/logo.svg) and the Go shell
//! (cmd/soldierdb/ui.go).

use std::cell::Cell;
use std::env;
use std::fmt::Write as _;
use std::io::{self, IsTerminal, Write};
use std::path::Path;
use std::process::{Command, Stdio};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Mutex, OnceLock};
use std::thread;
use std::time::{Duration, Instant};

use soldierdb::Value;

use crate::logo_gen::{LOGO_PIXELS, LOGO_PNG, LOGO_SIZE};

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Rgb(pub u8, pub u8, pub u8);

/// The shell's colour set, taken from the landing page (site/index.html):
/// brass and olive on field paper, with the site's dark variant for dark
/// terminals. Roles: brass for the prompt, headers, keywords and checks; gold
/// for the wordmark; olive for types, commands and the transaction tag; red,
/// the stamp colour, for numbers and errors.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Palette {
    pub brass: Rgb,
    pub gold: Rgb,
    pub olive: Rgb,
    pub red: Rgb,
    pub text: Rgb,
    pub text2: Rgb,
    pub muted: Rgb,
    pub muted2: Rgb,
    pub rule: Rgb,
    pub string: Rgb,
    pub bool: Rgb,
    pub comment: Rgb,
}

pub const DARK_PALETTE: Palette = Palette {
    brass: Rgb(0xd2, 0xa2, 0x4c), // --brass (dark)
    gold: Rgb(0xf1, 0xd5, 0x8f),  // .spec b
    olive: Rgb(0x97, 0xa8, 0x4a), // --olive-2 (dark)
    red: Rgb(0xd0, 0x56, 0x4c),   // --red (dark)
    text: Rgb(0xe9, 0xdf, 0xc1),  // --code-ink
    text2: Rgb(0xc8, 0xbe, 0x9f), // --ink-2 (dark)
    muted: Rgb(0x9a, 0x92, 0x77), // --ink-3 (dark)
    muted2: Rgb(0x7d, 0x76, 0x60),
    rule: Rgb(0x4a, 0x45, 0x35),    // --ink-2 (light), a rule on dark
    string: Rgb(0xa9, 0xb8, 0x6c),  // --code-str
    bool: Rgb(0x97, 0xa8, 0x4a),    // --olive-2 (dark)
    comment: Rgb(0x9c, 0x93, 0x78), // --code-dim
};

pub const LIGHT_PALETTE: Palette = Palette {
    brass: Rgb(0x86, 0x60, 0x1e), // --brass, deepened to read on paper
    gold: Rgb(0x1f, 0x1d, 0x17),  // --ink: stencil headings are ink on paper
    olive: Rgb(0x3f, 0x4a, 0x1f), // --olive
    red: Rgb(0x9e, 0x2b, 0x25),   // --red
    text: Rgb(0x1f, 0x1d, 0x17),  // --ink
    text2: Rgb(0x4a, 0x45, 0x35), // --ink-2
    muted: Rgb(0x6f, 0x68, 0x52), // --ink-3
    muted2: Rgb(0x7c, 0x74, 0x5b),
    rule: Rgb(0xb4, 0xa7, 0x84),   // --line on paper
    string: Rgb(0x56, 0x63, 0x29), // --olive-2
    bool: Rgb(0x3f, 0x4a, 0x1f),   // --olive
    comment: Rgb(0x7c, 0x74, 0x5b),
};

static LIGHT: AtomicBool = AtomicBool::new(false);

/// The active palette.
pub fn pal() -> &'static Palette {
    if LIGHT.load(Ordering::Relaxed) {
        &LIGHT_PALETTE
    } else {
        &DARK_PALETTE
    }
}

/// Decides how much decoration the current terminal can take.
#[derive(Default, Clone)]
pub struct Ui {
    /// stdout is a terminal: box tables, glyphs, timings.
    pub fancy: bool,
    /// Emit colour escapes.
    pub color: bool,
    /// 24-bit colour; otherwise nearest xterm-256 colour.
    pub true_color: bool,
    /// Play the boot sequence.
    pub animate: bool,
    /// "iterm", "kitty" or "": how to draw the badge as a real image.
    pub image: &'static str,
    /// Terminal height: 0 not yet looked up, -1 unknown.
    rows: Cell<i32>,
}

impl Ui {
    pub fn detect() -> Ui {
        let fancy = io::stdout().is_terminal();
        let color = fancy
            && env::var_os("NO_COLOR").map_or(true, |v| v.is_empty())
            && env::var("TERM").map_or(true, |t| t != "dumb");
        let mut true_color = matches!(
            env::var("COLORTERM")
                .unwrap_or_default()
                .to_lowercase()
                .as_str(),
            "truecolor" | "24bit"
        );
        if matches!(
            env::var("TERM_PROGRAM").unwrap_or_default().as_str(),
            "iTerm.app" | "WezTerm" | "vscode" | "ghostty" | "Hyper" | "Tabby"
        ) {
            true_color = true;
        }
        let animate = color
            && io::stdin().is_terminal()
            && env::var_os("SOLDIERDB_NO_ANIM").map_or(true, |v| v.is_empty());
        let mut ui = Ui {
            fancy,
            color,
            true_color,
            animate,
            image: "",
            rows: Cell::new(0),
        };
        ui.set_theme("auto");
        ui.image = detect_image_protocol(ui.color);
        ui
    }

    /// Selects the palette: "dark", "light", or "auto" to detect the terminal
    /// background. Returns the theme in effect.
    pub fn set_theme(&self, mode: &str) -> &'static str {
        let theme = match mode {
            "light" => "light",
            "auto" if self.color => detect_theme(),
            _ => "dark",
        };
        LIGHT.store(theme == "light", Ordering::Relaxed);
        theme
    }

    // --- colour ---------------------------------------------------------------

    fn sgr(&self, c: Rgb, bold: bool) -> String {
        let weight = if bold { "1;" } else { "" };
        if self.true_color {
            format!("\x1b[{weight}38;2;{};{};{}m", c.0, c.1, c.2)
        } else {
            format!("\x1b[{weight}38;5;{}m", rgb_to_256(c))
        }
    }

    pub fn paint(&self, c: Rgb, s: &str) -> String {
        if !self.color || s.is_empty() {
            return s.to_owned();
        }
        format!("{}{s}\x1b[0m", self.sgr(c, false))
    }

    pub fn strong(&self, c: Rgb, s: &str) -> String {
        if !self.color || s.is_empty() {
            return s.to_owned();
        }
        format!("{}{s}\x1b[0m", self.sgr(c, true))
    }

    // --- badge -----------------------------------------------------------------

    /// The badge at frame `t`: terminal pixels with colour, box characters
    /// without. With `blank` set, the slot is left empty for a real image to
    /// be drawn over it.
    fn mark_frame(&self, t: i64, blank: bool) -> Vec<String> {
        if blank {
            vec![" ".repeat(LOGO_SIZE); LOGO_ROWS]
        } else if self.color {
            self.logo_frame(t)
        } else {
            BADGE_ART.iter().map(|r| (*r).to_owned()).collect()
        }
    }

    /// Renders the badge at frame `t` with half blocks: each cell shows a top
    /// pixel (foreground of ▀) and a bottom pixel (its background).
    fn logo_frame(&self, t: i64) -> Vec<String> {
        let canvas = logo_canvas_at(t);
        (0..LOGO_ROWS)
            .map(|r| {
                (0..LOGO_SIZE)
                    .map(|x| self.half_block(canvas[2 * r][x], canvas[2 * r + 1][x]))
                    .collect()
            })
            .collect()
    }

    fn half_block(&self, top: Option<Rgb>, bottom: Option<Rgb>) -> String {
        match (top, bottom) {
            (None, None) => " ".to_owned(),
            (Some(top), None) => format!("{}▀\x1b[0m", self.sgr(top, false)),
            (None, Some(bottom)) => format!("{}▄\x1b[0m", self.sgr(bottom, false)),
            (Some(top), Some(bottom)) => {
                format!("{}{}▀\x1b[0m", self.sgr(top, false), self.sgr_bg(bottom))
            }
        }
    }

    fn sgr_bg(&self, c: Rgb) -> String {
        if self.true_color {
            format!("\x1b[48;2;{};{};{}m", c.0, c.1, c.2)
        } else {
            format!("\x1b[48;5;{}m", rgb_to_256(c))
        }
    }

    // --- real image -------------------------------------------------------------

    /// Draws the badge PNG over a LOGO_SIZE x LOGO_ROWS cell box at the
    /// cursor, without moving the cursor.
    fn image_escape(&self) -> String {
        let png = LOGO_PNG.concat();
        match self.image {
            "iterm" => format!(
                "\x1b]1337;File=inline=1;width={LOGO_SIZE};height={LOGO_ROWS};preserveAspectRatio=1:{png}\x07"
            ),
            "kitty" => {
                let mut out = String::new();
                let mut i = 0;
                while i < png.len() {
                    let end = (i + 4096).min(png.len());
                    let more = u8::from(end < png.len());
                    let chunk = &png[i..end];
                    if i == 0 {
                        let _ = write!(
                            out,
                            "\x1b_Ga=T,f=100,c={LOGO_SIZE},r={LOGO_ROWS},C=1,q=2,m={more};{chunk}\x1b\\"
                        );
                    } else {
                        let _ = write!(out, "\x1b_Gm={more};{chunk}\x1b\\");
                    }
                    i = end;
                }
                out
            }
            _ => String::new(),
        }
    }

    /// Draws the badge image into the mark slot of a banner whose first line
    /// is `up` lines above the cursor, then puts the cursor back.
    fn overlay_image(&self, up: usize) {
        if self.image.is_empty() {
            return;
        }
        let mut stdout = io::stdout().lock();
        let _ = write!(
            stdout,
            "\x1b7\x1b[{up}A\r\x1b[1C{}\x1b8",
            self.image_escape()
        );
        let _ = stdout.flush();
    }

    fn kicker_frame(&self, t: i64) -> String {
        if t < T_KICKER {
            return String::new();
        }
        self.paint(pal().muted2, KICKER)
    }

    /// Decodes the wordmark: letters lock left to right while the rest flicker
    /// through cipher glyphs. The flicker depends only on the frame index, so
    /// a frame always renders the same way.
    fn wordmark_frame(&self, t: i64) -> String {
        if t < T_WORDMARK {
            return String::new();
        }
        let locked = (t - T_WORDMARK - 2) * 9 / 8;
        if locked >= WORDMARK.len() as i64 {
            let spaced: Vec<String> = WORDMARK.chars().map(String::from).collect();
            return self.strong(pal().gold, &spaced.join(" "));
        }
        let glyphs: Vec<char> = "#%&@$*+=?/<>▓▒░".chars().collect();
        let n = glyphs.len() as i64;
        let mut out = String::new();
        for (i, r) in WORDMARK.chars().enumerate() {
            let i = i as i64;
            if i > 0 {
                out.push(' ');
            }
            let cell = if i < locked {
                self.strong(pal().gold, &r.to_string())
            } else if i == locked {
                let g = glyphs[((t * 5 + i * 3) % n) as usize];
                self.strong(pal().brass, &g.to_string())
            } else {
                let g = glyphs[((t * 7 + i * 11) % n) as usize];
                self.paint(pal().muted2, &g.to_string())
            };
            out.push_str(&cell);
        }
        out
    }

    /// Types the tagline out behind a block cursor.
    fn tagline_frame(&self, t: i64) -> String {
        let typed = (t - T_TAGLINE + 1) * 8;
        if typed <= 0 {
            return String::new();
        }
        if typed as usize >= TAGLINE.len() {
            return self.paint(pal().text2, TAGLINE);
        }
        format!(
            "{}{}",
            self.paint(pal().text2, &TAGLINE[..typed as usize]),
            self.paint(pal().brass, "▌")
        )
    }

    // --- boot sequence ------------------------------------------------------------

    /// Renders check `i` at frame `t`: hidden, arming with a filling bar, or
    /// reported in.
    fn check_line(&self, check: &BootCheck, i: usize, t: i64) -> String {
        const BAR_WIDTH: usize = 6;
        let f = t - (T_CHECKS + i as i64 * FRAMES_PER_CHECK);
        let label = pad_right(check.label, 8);
        if f < 0 {
            String::new()
        } else if f < FRAMES_PER_CHECK - 1 {
            let filled = ((f + 1) as usize * BAR_WIDTH) / (FRAMES_PER_CHECK - 1) as usize;
            format!(
                "{} {}{}{}{}",
                self.paint(pal().olive, SPINNER[t as usize % SPINNER.len()]),
                self.paint(pal().text2, &label),
                self.paint(pal().olive, &"▰".repeat(filled)),
                self.paint(pal().rule, &"▱".repeat(BAR_WIDTH - filled)),
                self.paint(pal().muted2, " arming")
            )
        } else {
            format!(
                "{} {}{}",
                self.strong(pal().brass, "✓"),
                self.paint(pal().text2, &label),
                self.paint(pal().muted, &check.detail)
            )
        }
    }

    /// The status footer; the lamp pulses on as it lands.
    fn status_strip(&self, stage: i64) -> String {
        let lamp = match stage {
            0 => format!(
                "{}{}",
                self.paint(pal().muted2, "○ "),
                self.strong(pal().gold, "READY FOR DUTY")
            ),
            1 => self.strong(pal().gold, "◉ READY FOR DUTY"),
            _ => self.strong(pal().brass, "● READY FOR DUTY"),
        };
        let sep = self.paint(pal().rule, "  ·  ");
        format!(
            "  {lamp}{sep}{}{sep}{}{sep}{}",
            self.strong(pal().red, "CRASH-SAFE"),
            self.paint(pal().muted2, "TX ATOMIC"),
            self.paint(pal().muted2, "MODE EMBEDDED")
        )
    }

    fn hint_line(&self) -> String {
        let sep = self.paint(pal().rule, "  ·  ");
        let item = |cmd: &str, what: &str| {
            format!(
                "{} {}",
                self.paint(pal().olive, cmd),
                self.paint(pal().muted, what)
            )
        };
        format!(
            "  {}{sep}{}{sep}{}",
            item("\\help", "shortcuts"),
            item("\\about", "identity"),
            item("\\q", "dismiss")
        )
    }

    /// Composes the whole banner at frame `t`. With a real image the final
    /// frame leaves the mark slot empty; the image is drawn over it once the
    /// frame is on screen.
    fn boot_frame(&self, t: i64, checks: &[BootCheck]) -> Vec<String> {
        let mark = self.mark_frame(t, !self.image.is_empty() && t >= last_frame(checks.len()));
        let (top, detail) = mark_layout(mark.len());
        let mut right = vec![String::new(); mark.len().max(detail + checks.len())];
        right[top] = self.kicker_frame(t);
        right[top + 1] = self.wordmark_frame(t);
        right[top + 2] = self.tagline_frame(t);
        for (i, check) in checks.iter().enumerate() {
            right[detail + i] = self.check_line(check, i, t);
        }
        let mut lines = compose_mark(&mark, &right);
        let ready = t_ready(checks.len());
        if t >= ready {
            lines.push(String::new());
            lines.push(self.status_strip(t - ready));
            if t >= last_frame(checks.len()) {
                lines.push(self.hint_line());
                lines.push(String::new());
            }
        }
        lines
    }

    /// Prints the boot sequence, animated when the terminal allows it.
    pub fn show_banner(&self, db_path: &str, tables: usize) {
        let checks = boot_checks(db_path, tables);

        if !self.fancy {
            println!("SoldierDB. {TAGLINE}");
            println!("Type \\help for shortcuts, \\about for identity, \\q to quit.");
            return;
        }
        println!();
        // Redrawing in place only works while the whole frame is on screen: a
        // terminal cannot move the cursor above its top row, so a taller frame
        // would leave torn copies in the scrollback. Print it once instead.
        let height = self.boot_frame(SETTLED, &checks).len();
        let fits = self.fits(height);
        let ui = self.fitted(height);
        let this = &ui;
        if !self.animate || !fits {
            let lines = this.boot_frame(SETTLED, &checks);
            for line in &lines {
                println!("{line}");
            }
            this.overlay_image(lines.len());
            return;
        }

        let _cursor = HiddenCursor::new();
        let mut fw = FrameWriter::default();
        for t in 0..=last_frame(checks.len()) {
            fw.draw(&this.boot_frame(t, &checks));
            thread::sleep(FRAME_DURATION);
        }
        // The pixel badge snaps into focus as the real image.
        this.overlay_image(fw.height);
    }

    /// Renders the identity card: the badge beside the field manual.
    pub fn about(&self) {
        if !self.fancy {
            println!("SoldierDB, field manual FM-DB. {TAGLINE}");
            println!("A relational database built from scratch in Go, served to Rust and C++ through a stable C ABI.");
            return;
        }
        let ui = self.fitted(about_height());
        let lines = ui.about_card();
        println!();
        for line in &lines {
            println!("{line}");
        }
        ui.overlay_image(lines.len());
        println!();
        println!(
            "  {}",
            self.paint(
                pal().text2,
                "A relational database built from scratch in Go, served to Rust and C++"
            )
        );
        println!(
            "  {}{}",
            self.paint(pal().text2, "through a stable C ABI. "),
            self.paint(pal().muted, "Built page by page.")
        );
        println!();
    }

    /// The terminal height, looked up once.
    fn term_rows(&self) -> i32 {
        if self.rows.get() == 0 {
            self.rows.set(terminal_rows().unwrap_or(-1));
        }
        self.rows.get()
    }

    /// Whether a block of `height` lines, plus the prompt line under it, fits
    /// on screen. An unknown height is assumed to fit.
    fn fits(&self, height: usize) -> bool {
        let rows = self.term_rows();
        rows < 0 || (height as i64) + 1 < i64::from(rows)
    }

    /// A copy of the UI with the real image turned off when a block of
    /// `height` lines does not fit: the image is drawn by moving the cursor
    /// back up to the block's first line.
    fn fitted(&self, height: usize) -> Ui {
        let mut ui = self.clone();
        if !self.fits(height) {
            ui.image = "";
        }
        ui
    }

    /// The badge beside the field manual, as printed by `about`.
    fn about_card(&self) -> Vec<String> {
        let mark = self.mark_frame(SETTLED, !self.image.is_empty());
        let (top, detail) = mark_layout(mark.len());
        let mut right = vec![String::new(); mark.len().max(detail + FIELD_MANUAL.len())];
        right[top] = self.kicker_frame(SETTLED);
        right[top + 1] = self.wordmark_frame(SETTLED);
        right[top + 2] = self.tagline_frame(SETTLED);
        for (i, (code, title)) in FIELD_MANUAL.iter().enumerate() {
            right[detail + i] = format!(
                "{}  {}",
                self.paint(pal().olive, code),
                self.paint(pal().text2, title)
            );
        }
        compose_mark(&mark, &right)
    }

    // --- prompt and messages ----------------------------------------------------

    pub fn prompt(&self, in_tx: bool, continuation: bool) -> String {
        let (name, tx, mark) = ("soldierdb", if in_tx { ":tx" } else { "" }, ">");
        if continuation {
            let width = visible_width(name) + visible_width(tx) + visible_width(mark);
            return format!(
                "{}{} ",
                " ".repeat(width - 4),
                self.paint(pal().muted2, "...>")
            );
        }
        format!(
            "{}{}{} ",
            self.strong(pal().brass, name),
            self.strong(pal().olive, tx),
            self.strong(pal().brass, mark)
        )
    }

    pub fn note(&self, glyph: &str, c: Rgb, text: &str) {
        if !self.fancy {
            println!("{text}");
            return;
        }
        println!(
            "{} {}",
            self.strong(c, glyph),
            self.paint(pal().muted, text)
        );
    }

    pub fn error(&self, message: &str) {
        if !io::stderr().is_terminal() || !self.color {
            eprintln!("error: {message}");
            return;
        }
        eprintln!(
            "{} {}",
            self.strong(pal().red, "✗ error"),
            self.paint(pal().text2, message)
        );
    }

    pub fn message(&self, message: &str, elapsed: Duration) {
        let (glyph, c, text) = match message {
            "BEGIN" => (
                "◆",
                pal().olive,
                "BEGIN · transaction open, COMMIT or ROLLBACK to close",
            ),
            "COMMIT" => ("✓", pal().brass, "COMMIT · transaction committed"),
            "ROLLBACK" => ("↺", pal().olive, "ROLLBACK · changes discarded"),
            other => ("✓", pal().brass, other),
        };
        println!(
            "{} {}{}",
            self.strong(c, glyph),
            self.paint(pal().text2, text),
            self.paint(pal().muted2, &format!(" · {}", format_elapsed(elapsed)))
        );
    }

    // --- result tables ------------------------------------------------------------

    /// Draws a result set as a ruled grid, in the style of the site's
    /// code-output panel.
    pub fn table(&self, columns: &[String], rows: &[Vec<Value>], elapsed: Duration) -> String {
        let mut widths: Vec<usize> = columns.iter().map(|c| visible_width(c)).collect();
        let cells: Vec<Vec<String>> = rows
            .iter()
            .map(|row| {
                row.iter()
                    .enumerate()
                    .map(|(i, v)| {
                        let s = sanitize_cell(&v.to_string());
                        if i < widths.len() {
                            widths[i] = widths[i].max(visible_width(&s));
                        }
                        s
                    })
                    .collect()
            })
            .collect();

        let rule = |left: &str, mid: &str, right: &str| {
            let parts: Vec<String> = widths.iter().map(|w| "─".repeat(w + 2)).collect();
            self.paint(pal().rule, &format!("{left}{}{right}", parts.join(mid)))
        };
        let bar = self.paint(pal().rule, "│");

        let mut out = String::new();
        out.push_str(&rule("┌", "┬", "┐"));
        out.push('\n');
        out.push_str(&bar);
        for (i, col) in columns.iter().enumerate() {
            let _ = write!(
                out,
                " {} {bar}",
                self.strong(pal().brass, &pad_right(col, widths[i]))
            );
        }
        out.push('\n');
        out.push_str(&rule("├", "┼", "┤"));
        out.push('\n');
        for (r, row) in rows.iter().enumerate() {
            out.push_str(&bar);
            for i in 0..columns.len() {
                let (text, color, right) = match row.get(i) {
                    Some(v) => (cells[r][i].as_str(), value_color(v), is_numeric(v)),
                    None => ("", pal().text, false),
                };
                let padded = if right {
                    pad_left(text, widths[i])
                } else {
                    pad_right(text, widths[i])
                };
                let _ = write!(out, " {} {bar}", self.paint(color, &padded));
            }
            out.push('\n');
        }
        out.push_str(&rule("└", "┴", "┘"));
        out.push('\n');
        let n = rows.len();
        out.push_str(&self.paint(
            pal().muted2,
            &format!("{n} {} · {}", row_noun(n), format_elapsed(elapsed)),
        ));
        out.push('\n');
        out
    }

    // --- help and SQL highlighting ----------------------------------------------------

    /// Colours SQL with the site's token palette. Without colour it returns the
    /// input unchanged.
    pub fn highlight_sql(&self, s: &str) -> String {
        if !self.color {
            return s.to_owned();
        }
        let rs: Vec<char> = s.chars().collect();
        let text = |a: usize, b: usize| rs[a..b].iter().collect::<String>();
        let mut out = String::new();
        let mut i = 0;
        while i < rs.len() {
            let r = rs[i];
            if r == '-' && rs.get(i + 1) == Some(&'-') {
                out.push_str(&self.paint(pal().comment, &text(i, rs.len())));
                i = rs.len();
            } else if r == '\'' {
                let mut j = i + 1;
                while j < rs.len() && rs[j] != '\'' {
                    j += 1;
                }
                j = (j + 1).min(rs.len());
                out.push_str(&self.paint(pal().string, &text(i, j)));
                i = j;
            } else if r.is_ascii_digit() {
                let mut j = i;
                while j < rs.len() && (rs[j].is_ascii_digit() || rs[j] == '.') {
                    j += 1;
                }
                out.push_str(&self.paint(pal().red, &text(i, j)));
                i = j;
            } else if r.is_alphabetic() || r == '_' {
                let mut j = i;
                while j < rs.len() && (rs[j].is_alphanumeric() || rs[j] == '_') {
                    j += 1;
                }
                let word = text(i, j);
                let upper = word.to_uppercase();
                let color = if SQL_TYPES.contains(&upper.as_str()) {
                    pal().olive
                } else if SQL_KEYWORDS.contains(&upper.as_str()) {
                    pal().brass
                } else if upper == "TRUE" || upper == "FALSE" {
                    pal().bool
                } else {
                    pal().text
                };
                out.push_str(&self.paint(color, &word));
                i = j;
            } else {
                out.push_str(&self.paint(pal().muted, &r.to_string()));
                i += 1;
            }
        }
        out
    }

    pub fn help(&self) -> String {
        let mut out = String::new();
        if !self.fancy {
            out.push_str("SoldierDB shell commands:\n");
            for (cmd, what) in SHORTCUTS {
                let _ = writeln!(out, "  {cmd:<17} {what}");
            }
            out.push_str("\nSQL statements end with a semicolon. Examples:\n");
            for ex in HELP_EXAMPLES {
                let _ = writeln!(out, "  {ex}");
            }
            return out;
        }
        out.push('\n');
        let _ = writeln!(out, "  {}", self.strong(pal().muted2, "SHORTCUTS"));
        for (cmd, what) in SHORTCUTS {
            let _ = writeln!(
                out,
                "  {}{}",
                self.paint(pal().olive, &pad_right(cmd, 18)),
                self.paint(pal().text2, what)
            );
        }
        out.push('\n');
        let _ = writeln!(
            out,
            "  {}{}",
            self.strong(pal().muted2, "SQL"),
            self.paint(pal().muted2, "  statements end with a semicolon")
        );
        for ex in HELP_EXAMPLES {
            let _ = writeln!(out, "  {}", self.highlight_sql(ex));
        }
        out.push('\n');
        out
    }

    pub fn vector_example(&self) -> String {
        let lines = [
            "CREATE TABLE docs (id INTEGER PRIMARY KEY, embedding VECTOR(3));",
            "SELECT id FROM docs ORDER BY cosine_distance(embedding, VECTOR(1, 0, 0)) LIMIT 10;",
        ];
        let mut out = String::new();
        if !self.fancy {
            out.push_str("Vector search example:\n");
            for l in lines {
                let _ = writeln!(out, "  {l}");
            }
            return out;
        }
        let _ = writeln!(out, "  {}", self.strong(pal().muted2, "VECTOR SEARCH"));
        for l in lines {
            let _ = writeln!(out, "  {}", self.highlight_sql(l));
        }
        out
    }

    pub fn farewell(&self, db_path: &str) {
        if !self.fancy {
            return;
        }
        println!(
            "{}",
            self.paint(
                pal().muted2,
                &format!("■ session closed · {} stood down", base_name(db_path))
            )
        );
    }
}

/// Maps a colour to the closest entry of the xterm-256 cube or grey ramp, for
/// terminals such as Apple Terminal that lack 24-bit colour.
pub fn rgb_to_256(c: Rgb) -> u8 {
    const LEVELS: [i32; 6] = [0, 95, 135, 175, 215, 255];
    let nearest = |v: u8| {
        (0..6)
            .min_by_key(|&i| (i32::from(v) - LEVELS[i]).abs())
            .unwrap_or(0)
    };
    let (r, g, b) = (i32::from(c.0), i32::from(c.1), i32::from(c.2));
    let (ri, gi, bi) = (nearest(c.0), nearest(c.1), nearest(c.2));
    let sq = |v: i32| v * v;
    let cube = sq(r - LEVELS[ri]) + sq(g - LEVELS[gi]) + sq(b - LEVELS[bi]);

    let gray_index = ((r + g + b) / 3 - 8).div_euclid(10).clamp(0, 23);
    let gv = 8 + gray_index * 10;
    let gray = sq(r - gv) + sq(g - gv) + sq(b - gv);

    if gray < cube {
        (232 + gray_index) as u8
    } else {
        (16 + 36 * ri + 6 * gi + bi) as u8
    }
}

pub fn visible_width(s: &str) -> usize {
    s.chars().count()
}

fn pad_right(s: &str, width: usize) -> String {
    format!("{s}{}", " ".repeat(width.saturating_sub(visible_width(s))))
}

fn pad_left(s: &str, width: usize) -> String {
    format!("{}{s}", " ".repeat(width.saturating_sub(visible_width(s))))
}

fn base_name(path: &str) -> String {
    Path::new(path)
        .file_name()
        .map(|n| n.to_string_lossy().into_owned())
        .unwrap_or_else(|| path.to_owned())
}

pub fn row_noun(n: usize) -> &'static str {
    if n == 1 {
        "row"
    } else {
        "rows"
    }
}

pub fn format_elapsed(d: Duration) -> String {
    let ms = d.as_micros() as f64 / 1000.0;
    if d < Duration::from_millis(1) {
        format!("{ms:.2} ms")
    } else if d < Duration::from_secs(1) {
        format!("{ms:.1} ms")
    } else {
        format!("{:.2} s", d.as_secs_f64())
    }
}

fn value_color(v: &Value) -> Rgb {
    match v {
        Value::Null => pal().muted2,
        Value::Integer(_) | Value::Real(_) => pal().red,
        Value::Boolean(_) => pal().bool,
        Value::Vector(_) => pal().string,
        Value::Text(_) => pal().text,
    }
}

fn is_numeric(v: &Value) -> bool {
    matches!(v, Value::Integer(_) | Value::Real(_))
}

/// Keeps control characters in stored text from breaking the grid.
fn sanitize_cell(s: &str) -> String {
    s.chars()
        .map(|r| match r {
            '\n' | '\r' | '\t' => ' ',
            r if r.is_control() => '?',
            r => r,
        })
        .collect()
}

// --- badge ----------------------------------------------------------------------

// The badge from site/logo.svg, rasterised by scripts/genlogo.py into
// logo_gen.rs: terminal pixels for the animation, and a PNG for terminals
// that can display images.

/// The badge in box characters, for terminals without colour: the helmet and
/// its star over the database cylinder.
const BADGE_ART: [&str; 7] = [
    "             ",
    "    ╭──★──╮  ",
    "  ╭─┴─────┴─╮",
    "  ╰┬───────┬╯",
    "   │═══════│ ",
    "   │═══════│ ",
    "   ╰───────╯ ",
];

#[cfg(test)]
const BADGE_ART_WIDTH: usize = 13;

const LAYER_NONE: u8 = 0;
const LAYER_RING: u8 = 1;
const LAYER_DISC: u8 = 2;
const LAYER_DIAL: u8 = 3;
const LAYER_BODY: u8 = 4;
const LAYER_HELMET: u8 = 5;
const LAYER_STRAP: u8 = 6;
const LAYER_STAR: u8 = 7;

const LOGO_ROWS: usize = LOGO_SIZE / 2;

// Boot timeline, in frames. Every frame is a pure function of its index, so
// the sequence is deterministic and testable; SETTLED is "long after".
const T_RING: i64 = 0; // the gold ring sweeps round, like a seal being pressed
const T_DISC: i64 = 3; // the olive field spreads from the centre
const T_DIAL: i64 = 6; // the dashed dial ticks round
const T_KICKER: i64 = 6; // "Field manual" line appears
const T_BODY: i64 = 9; // the database cylinder fills from the bottom
const T_WORDMARK: i64 = 9; // wordmark starts decoding
const T_HELMET: i64 = 13; // the helmet drops onto the cylinder...
const T_HELMET_DOWN: i64 = 16; // ...and lands
const T_STRAP: i64 = 16; // the chin strap buckles
const T_TAGLINE: i64 = 17; // tagline types out
const T_STAR: i64 = 18; // the rank star is awarded
const T_FLASH: i64 = 21; // the badge catches the light
const T_CHECKS: i64 = 22; // systems check, FRAMES_PER_CHECK each
const FRAMES_PER_CHECK: i64 = 5;
const SETTLED: i64 = 1 << 20;
const FRAME_DURATION: Duration = Duration::from_millis(28);

fn t_ready(checks: usize) -> i64 {
    T_CHECKS + checks as i64 * FRAMES_PER_CHECK
}

fn last_frame(checks: usize) -> i64 {
    t_ready(checks) + 2
}

const BADGE_GLOW: Rgb = Rgb(0xf1, 0xd5, 0x8f); // the site's spec-number gold
const STAR_GLINT: Rgb = Rgb(0xff, 0xf4, 0xcf);

fn unpack(v: u32) -> Rgb {
    Rgb((v >> 16) as u8, (v >> 8) as u8, v as u8)
}

/// The frame at which a pixel first shows, spreading a layer over `span`
/// frames by its order.
fn appears(start: i64, span: i64, order: u8) -> i64 {
    start + i64::from(order) * span / 256
}

/// The frame at which a pixel of the given layer is drawn.
fn reveal_at(layer: u8, order: u8) -> i64 {
    match layer {
        LAYER_RING => appears(T_RING, 6, order),
        LAYER_DISC => appears(T_DISC, 5, order),
        LAYER_DIAL => appears(T_DIAL, 5, order),
        LAYER_BODY => appears(T_BODY, 4, order),
        LAYER_HELMET => T_HELMET_DOWN,
        LAYER_STRAP => appears(T_STRAP, 2, order),
        _ => T_STAR,
    }
}

/// Locates a pixel clockwise from the top, 0..255.
fn badge_angle(x: usize, y: usize) -> u8 {
    let half = LOGO_SIZE as f64 / 2.0;
    let (dx, dy) = (x as f64 + 0.5 - half, y as f64 + 0.5 - half);
    let mut a = dx.atan2(-dy) / (2.0 * std::f64::consts::PI);
    if a < 0.0 {
        a += 1.0;
    }
    (a * 256.0).min(255.0) as u8
}

/// Locates a pixel from the centre out to the edge of the olive field, 0..255.
fn badge_radius(x: usize, y: usize) -> u8 {
    let half = LOGO_SIZE as f64 / 2.0;
    let (dx, dy) = (x as f64 + 0.5 - half, y as f64 + 0.5 - half);
    let r = dx.hypot(dy) / (half * 56.0 / 62.0);
    (r * 255.0).min(255.0) as u8
}

/// Whether what lies beneath a not-yet-drawn pixel is already there: the ring
/// under the field, the field under everything else.
fn under_shows(layer: u8, x: usize, y: usize, t: i64) -> bool {
    match layer {
        LAYER_RING => false,
        LAYER_DISC => t >= reveal_at(LAYER_RING, badge_angle(x, y)),
        _ => t >= reveal_at(LAYER_DISC, badge_radius(x, y)),
    }
}

/// The olive of the badge's field: the most common disc pixel.
fn field_colour() -> Rgb {
    static FIELD: OnceLock<Rgb> = OnceLock::new();
    *FIELD.get_or_init(|| {
        let mut counts: Vec<(u32, usize)> = Vec::new();
        for &(rgb, _, layer, _) in LOGO_PIXELS.iter() {
            if layer == LAYER_DISC {
                match counts.iter_mut().find(|(c, _)| *c == rgb) {
                    Some((_, n)) => *n += 1,
                    None => counts.push((rgb, 1)),
                }
            }
        }
        // First seen wins ties, matching the Go shell.
        let mut best = (0u32, 0usize);
        for &(c, n) in &counts {
            if n > best.1 {
                best = (c, n);
            }
        }
        unpack(best.0)
    })
}

type LogoCanvas = [[Option<Rgb>; LOGO_SIZE]; LOGO_SIZE];

/// Places every visible pixel of the badge at frame `t`; `None` is transparent.
fn logo_canvas_at(t: i64) -> LogoCanvas {
    let mut canvas: LogoCanvas = [[None; LOGO_SIZE]; LOGO_SIZE];
    for y in 0..LOGO_SIZE {
        for x in 0..LOGO_SIZE {
            let (rgb, under, layer, order) = LOGO_PIXELS[y * LOGO_SIZE + x];
            if layer == LAYER_NONE {
                continue;
            }
            let at = reveal_at(layer, order);
            let c = if t >= at {
                if layer == LAYER_STAR && t - at <= 1 {
                    STAR_GLINT
                } else if (t == T_FLASH && matches!(layer, LAYER_RING | LAYER_DIAL | LAYER_STAR))
                    || (layer == LAYER_RING && t == at)
                {
                    // The flash, and the leading edge of the ring's sweep.
                    BADGE_GLOW
                } else {
                    unpack(rgb)
                }
            } else if layer > LAYER_BODY && under != 0 && t < T_BODY + 4 {
                // What lies under the helmet includes the cylinder, which is
                // not there yet: show the bare field instead.
                if !under_shows(layer, x, y, t) {
                    continue;
                }
                field_colour()
            } else if under != 0 && under_shows(layer, x, y, t) {
                unpack(under)
            } else {
                continue;
            };
            canvas[y][x] = Some(c);
        }
    }
    // The helmet drops in from above before it lands.
    if (T_HELMET..T_HELMET_DOWN).contains(&t) {
        let off = ((T_HELMET_DOWN - t) * 3) as usize;
        for y in off..LOGO_SIZE {
            for x in 0..LOGO_SIZE {
                let (rgb, _, layer, _) = LOGO_PIXELS[y * LOGO_SIZE + x];
                if layer == LAYER_HELMET {
                    canvas[y - off][x] = Some(unpack(rgb));
                }
            }
        }
    }
    canvas
}

/// The rows for the kicker line (wordmark and tagline follow it) and the first
/// detail line, centring the text on the mark.
fn mark_layout(rows: usize) -> (usize, usize) {
    let top = rows.saturating_sub(7) / 2;
    (top, top + 4)
}

/// Lays text out to the right of the mark, row by row. The mark is padded
/// with blank rows if the text runs longer.
fn compose_mark(mark: &[String], right: &[String]) -> Vec<String> {
    let width = mark.first().map_or(0, |m| visible_width(&strip_sgr(m)));
    let blank = " ".repeat(width);
    (0..mark.len().max(right.len()))
        .map(|i| {
            let m = mark.get(i).unwrap_or(&blank);
            let r = right.get(i).map_or("", String::as_str);
            format!(" {m}   {r}").trim_end_matches(' ').to_owned()
        })
        .collect()
}

/// Removes CSI escapes, leaving the visible cells.
fn strip_sgr(s: &str) -> String {
    let mut out = String::new();
    let mut chars = s.chars().peekable();
    while let Some(c) = chars.next() {
        if c == '\x1b' && chars.peek() == Some(&'[') {
            chars.next();
            for c in chars.by_ref() {
                if c.is_ascii_alphabetic() {
                    break;
                }
            }
        } else {
            out.push(c);
        }
    }
    out
}

/// Picks how to draw the badge as a real image: "iterm" (iTerm2, WezTerm,
/// VS Code with images enabled), "kitty" (kitty, Ghostty), or "" for none.
/// SOLDIERDB_IMAGES=off|iterm|kitty overrides the guess.
fn detect_image_protocol(color: bool) -> &'static str {
    if !color {
        return "";
    }
    match env::var("SOLDIERDB_IMAGES")
        .unwrap_or_default()
        .to_lowercase()
        .as_str()
    {
        "0" | "off" | "no" | "false" | "none" => return "",
        "iterm" | "iterm2" => return "iterm",
        "kitty" => return "kitty",
        _ => {}
    }
    let term = env::var("TERM").unwrap_or_default();
    if env::var_os("TMUX").is_some_and(|v| !v.is_empty()) || term.starts_with("screen") {
        return ""; // multiplexers need passthrough wrapping; keep it simple
    }
    let program = env::var("TERM_PROGRAM").unwrap_or_default();
    if env::var_os("KITTY_WINDOW_ID").is_some_and(|v| !v.is_empty())
        || term == "xterm-kitty"
        || program == "ghostty"
    {
        return "kitty";
    }
    match program.as_str() {
        "iTerm.app" | "WezTerm" => "iterm",
        // VS Code only shows images with terminal.integrated.enableImages on;
        // it then reports sixel graphics (4) in its DA1 attributes.
        "vscode" if io::stdin().is_terminal() && query_terminal().has_attr(4) => "iterm",
        _ => "",
    }
}

const KICKER: &str = "FIELD MANUAL FM-DB · EDITION 1";
const WORDMARK: &str = "SOLDIERDB";
const TAGLINE: &str = "Holds the line on your data.";

/// The landing page's "field manual" section, one line each.
const FIELD_MANUAL: [(&str, &str); 6] = [
    ("FM 1-01", "Crash-safe page store"),
    ("FM 1-02", "Copy-on-write B+tree"),
    ("FM 1-03", "Atomic transactions"),
    ("FM 1-04", "A real SQL front end"),
    ("FM 1-05", "Vector search"),
    ("FM 1-06", "One engine, three languages"),
];
const SPINNER: [&str; 10] = ["⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"];

struct BootCheck {
    label: &'static str,
    detail: String,
}

/// Boot readout. The C ABI exposes no pager statistics, so the pager and tree
/// rows state fixed facts and the catalog row comes from SHOW TABLES.
fn boot_checks(db_path: &str, tables: usize) -> Vec<BootCheck> {
    let noun = if tables == 1 { "table" } else { "tables" };
    vec![
        BootCheck {
            label: "pager",
            detail: display_path(db_path),
        },
        BootCheck {
            label: "b+tree",
            detail: "copy-on-write · atomic commit".to_owned(),
        },
        BootCheck {
            label: "sql",
            detail: format!("{tables} {noun} in catalog"),
        },
    ]
}

/// Shortens a database path for the banner: home becomes ~, and long paths
/// keep their tail.
fn display_path(p: &str) -> String {
    let path = Path::new(p);
    let abs = if path.is_absolute() {
        path.to_path_buf()
    } else {
        env::current_dir()
            .map(|d| d.join(path))
            .unwrap_or_else(|_| path.to_path_buf())
    };
    let mut shown = abs.to_string_lossy().into_owned();
    if let Ok(home) = env::var("HOME") {
        let prefix = format!("{}/", home.trim_end_matches('/'));
        if !home.is_empty() && shown.starts_with(&prefix) {
            shown = format!("~/{}", &shown[prefix.len()..]);
        }
    }
    let chars: Vec<char> = shown.chars().collect();
    if chars.len() > 28 {
        return format!("…{}", chars[chars.len() - 27..].iter().collect::<String>());
    }
    shown
}

/// Redraws a block of lines in place.
#[derive(Default)]
struct FrameWriter {
    height: usize,
}

impl FrameWriter {
    fn draw(&mut self, lines: &[String]) {
        let mut out = String::new();
        if self.height > 0 {
            let _ = write!(out, "\x1b[{}A\r", self.height);
        }
        for line in lines {
            out.push_str("\x1b[2K");
            out.push_str(line);
            out.push('\n');
        }
        if lines.len() < self.height {
            out.push_str("\x1b[J");
        }
        let mut stdout = io::stdout().lock();
        let _ = stdout.write_all(out.as_bytes());
        let _ = stdout.flush();
        self.height = lines.len();
    }
}

/// Hides the cursor for the boot sequence and shows it again when dropped or
/// when the user interrupts with Ctrl-C.
struct HiddenCursor;

impl HiddenCursor {
    fn new() -> Self {
        print!("\x1b[?25l");
        let _ = io::stdout().flush();
        interrupt::install();
        HiddenCursor
    }
}

impl Drop for HiddenCursor {
    fn drop(&mut self) {
        interrupt::restore();
        print!("\x1b[?25h");
        let _ = io::stdout().flush();
    }
}

#[cfg(unix)]
mod interrupt {
    use std::ffi::{c_int, c_void};

    // std has no signal API; these libc symbols are always linked on Unix.
    extern "C" {
        fn signal(signum: c_int, handler: usize) -> usize;
        fn write(fd: c_int, buf: *const c_void, count: usize) -> isize;
        fn _exit(status: c_int) -> !;
    }

    const SIGINT: c_int = 2;
    const SIG_DFL: usize = 0;

    extern "C" fn on_interrupt(_: c_int) {
        // Only async-signal-safe calls: show the cursor, then exit.
        let msg = b"\x1b[?25h\n";
        unsafe {
            write(1, msg.as_ptr().cast(), msg.len());
            _exit(130);
        }
    }

    pub fn install() {
        let handler: extern "C" fn(c_int) = on_interrupt;
        unsafe {
            signal(SIGINT, handler as usize);
        }
    }

    pub fn restore() {
        unsafe {
            signal(SIGINT, SIG_DFL);
        }
    }
}

#[cfg(not(unix))]
mod interrupt {
    pub fn install() {}
    pub fn restore() {}
}

// --- theme detection --------------------------------------------------------------

/// Works out whether the terminal background is light or dark:
/// SOLDIERDB_THEME wins, then COLORFGBG, then an OSC 11 background query.
fn detect_theme() -> &'static str {
    match env::var("SOLDIERDB_THEME")
        .unwrap_or_default()
        .to_lowercase()
        .as_str()
    {
        "light" => return "light",
        "dark" => return "dark",
        _ => {}
    }
    if let Some(theme) = theme_from_colorfgbg(&env::var("COLORFGBG").unwrap_or_default()) {
        return theme;
    }
    if io::stdin().is_terminal() && io::stdout().is_terminal() {
        if let Some(bg) = query_terminal().bg {
            if luminance(bg) > 0.5 {
                return "light";
            }
        }
    }
    "dark"
}

/// Reads the "fg;bg" convention set by rxvt, Konsole and others. Background
/// indexes 7 and 9-15 are light.
pub fn theme_from_colorfgbg(v: &str) -> Option<&'static str> {
    if v.is_empty() {
        return None;
    }
    let bg: i32 = v.rsplit(';').next()?.parse().ok()?;
    Some(if bg == 7 || (9..=15).contains(&bg) {
        "light"
    } else {
        "dark"
    })
}

fn luminance(c: Rgb) -> f64 {
    (0.2126 * f64::from(c.0) + 0.7152 * f64::from(c.1) + 0.0722 * f64::from(c.2)) / 255.0
}

/// The terminal's height in lines, if it can be found.
fn terminal_rows() -> Option<i32> {
    let tty = std::fs::File::open("/dev/tty").ok()?;
    let out = stty(&tty, &["size"])?;
    out.split_whitespace().next()?.parse().ok().filter(|&r| r > 0)
}

/// The height of the `about` card's badge block.
fn about_height() -> usize {
    let (_, detail) = mark_layout(LOGO_ROWS);
    LOGO_ROWS.max(detail + FIELD_MANUAL.len())
}

fn stty(tty: &std::fs::File, args: &[&str]) -> Option<String> {
    let out = Command::new("stty")
        .args(args)
        .stdin(tty.try_clone().ok()?)
        .stderr(Stdio::null())
        .output()
        .ok()?;
    out.status
        .success()
        .then(|| String::from_utf8_lossy(&out.stdout).trim().to_owned())
}

/// What the terminal reported about itself.
#[derive(Default)]
struct TerminalInfo {
    bg: Option<Rgb>,
    /// DA1 attributes, e.g. 4 for sixel graphics.
    attrs: Vec<u32>,
}

impl TerminalInfo {
    fn has_attr(&self, a: u32) -> bool {
        self.attrs.contains(&a)
    }
}

/// Asks the terminal, once, for its background colour (OSC 11) and its
/// attributes (DA1). Every terminal answers DA1, so the read ends promptly
/// even when OSC 11 is unsupported. With VMIN=0 VTIME=1 each read gives up
/// after 100 ms, and the whole query after 250 ms.
fn query_terminal() -> &'static TerminalInfo {
    static INFO: OnceLock<TerminalInfo> = OnceLock::new();
    INFO.get_or_init(|| query_tty().unwrap_or_default())
}

fn query_tty() -> Option<TerminalInfo> {
    use std::io::Read;
    let mut tty = std::fs::OpenOptions::new()
        .read(true)
        .write(true)
        .open("/dev/tty")
        .ok()?;
    let saved = stty(&tty, &["-g"])?;
    stty(&tty, &["-echo", "-icanon", "min", "0", "time", "1"])?;

    let mut reply = Vec::new();
    if tty.write_all(b"\x1b]11;?\x1b\\\x1b[c").is_ok() {
        let deadline = Instant::now() + Duration::from_millis(250);
        let mut buf = [0u8; 128];
        while Instant::now() < deadline && !da1_done(&reply) {
            match tty.read(&mut buf) {
                Ok(n) if n > 0 => reply.extend_from_slice(&buf[..n]),
                _ => break,
            }
        }
    }
    stty(&tty, &[saved.as_str()]);

    TYPEAHEAD
        .lock()
        .unwrap_or_else(|e| e.into_inner())
        .extend(strip_terminal_replies(&reply));
    let text = String::from_utf8_lossy(&reply);
    Some(TerminalInfo {
        bg: parse_osc11(&text),
        attrs: parse_da1(&text),
    })
}

/// Extracts the attributes from a DA1 reply "ESC [ ? 62 ; 4 ; 22 c".
pub fn parse_da1(s: &str) -> Vec<u32> {
    let Some(start) = s.find("\x1b[?") else {
        return Vec::new();
    };
    let body = &s[start + 3..];
    let end = body
        .find(|c: char| !(c.is_ascii_digit() || c == ';'))
        .unwrap_or(body.len());
    if !body[end..].starts_with('c') {
        return Vec::new();
    }
    body[..end]
        .split(';')
        .filter_map(|f| f.parse().ok())
        .collect()
}

/// Reports whether a DA1 reply (ESC [ ? ... c) has arrived.
pub fn da1_done(b: &[u8]) -> bool {
    b.windows(3)
        .position(|w| w == b"\x1b[?")
        .is_some_and(|i| b[i..].contains(&b'c'))
}

/// Removes OSC 11 and DA1 answers from raw tty input, keeping the keystrokes
/// typed around them.
pub fn strip_terminal_replies(b: &[u8]) -> Vec<u8> {
    let mut out = Vec::with_capacity(b.len());
    let mut i = 0;
    while i < b.len() {
        if b[i..].starts_with(b"\x1b]11;") {
            let mut j = i + 5;
            while j < b.len() && b[j] != 0x07 && b[j] != 0x1b {
                j += 1;
            }
            if j < b.len() && b[j] == 0x07 {
                i = j + 1;
                continue;
            }
            if b[j..].starts_with(b"\x1b\\") {
                i = j + 2;
                continue;
            }
        } else if b[i..].starts_with(b"\x1b[?") {
            let mut j = i + 3;
            while j < b.len() && (b[j].is_ascii_digit() || b[j] == b';') {
                j += 1;
            }
            if j < b.len() && b[j] == b'c' {
                i = j + 1;
                continue;
            }
        }
        out.push(b[i]);
        i += 1;
    }
    out
}

/// Extracts the colour from "ESC ] 11 ; rgb:RRRR/GGGG/BBBB".
pub fn parse_osc11(s: &str) -> Option<Rgb> {
    let rest = &s[s.find("rgb:")? + 4..];
    let mut parts = rest.splitn(3, '/');
    let mut out = [0u8; 3];
    for slot in &mut out {
        let part = parts.next()?;
        let digits: String = part
            .chars()
            .take_while(char::is_ascii_hexdigit)
            .take(4)
            .collect();
        if digits.is_empty() {
            return None;
        }
        let v = u64::from_str_radix(&digits, 16).ok()?;
        let max = (1u64 << (4 * digits.len())) - 1;
        *slot = (v * 255 / max) as u8;
    }
    Some(Rgb(out[0], out[1], out[2]))
}

/// Keystrokes that arrived while the terminal was being queried; the REPL
/// reads them before stdin so nothing typed is lost.
static TYPEAHEAD: Mutex<Vec<u8>> = Mutex::new(Vec::new());

/// Stdin, preceded by any typeahead captured during a terminal query.
pub struct TypeaheadReader;

impl io::Read for TypeaheadReader {
    fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        {
            let mut pending = TYPEAHEAD.lock().unwrap_or_else(|e| e.into_inner());
            if !pending.is_empty() {
                let n = buf.len().min(pending.len());
                buf[..n].copy_from_slice(&pending[..n]);
                pending.drain(..n);
                return Ok(n);
            }
        }
        io::stdin().read(buf)
    }
}

// --- help content -----------------------------------------------------------------

const SQL_KEYWORDS: &[&str] = &[
    "SELECT", "FROM", "WHERE", "INSERT", "INTO", "VALUES", "UPDATE", "SET", "DELETE", "CREATE",
    "TABLE", "DROP", "PRIMARY", "KEY", "NOT", "NULL", "DEFAULT", "ORDER", "BY", "ASC", "DESC",
    "LIMIT", "AND", "OR", "BEGIN", "COMMIT", "ROLLBACK", "SHOW", "TABLES", "DESCRIBE", "IF",
    "EXISTS", "UNIQUE", "AS",
];

const SQL_TYPES: &[&str] = &[
    "INTEGER", "INT", "REAL", "TEXT", "BOOLEAN", "BOOL", "VECTOR",
];

const SHORTCUTS: [(&str, &str); 9] = [
    ("\\q, \\quit", "quit the shell"),
    ("\\h, \\help", "show this help"),
    ("\\dt, \\tables", "list tables"),
    ("\\d TABLE", "describe a table"),
    ("\\vector", "show a vector search example"),
    ("\\about", "show SoldierDB identity"),
    ("\\reset, \\cancel", "clear unfinished input"),
    ("\\clear, clear", "clear the terminal"),
    ("\\theme [MODE]", "light, dark or auto colours"),
];

const HELP_EXAMPLES: [&str; 6] = [
    "CREATE TABLE users (id INTEGER PRIMARY KEY, name pal().text NOT NULL, age INTEGER);",
    "INSERT INTO users VALUES (1, 'Ada', 36);",
    "SELECT name, age FROM users WHERE age > 30 ORDER BY age DESC;",
    "BEGIN; ... COMMIT; / ROLLBACK;",
    "SHOW TABLES;",
    "DESCRIBE users;",
];

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn maps_colours_to_xterm_256() {
        assert_eq!(rgb_to_256(Rgb(0, 0, 0)), 16);
        assert_eq!(rgb_to_256(Rgb(255, 255, 255)), 231);
        assert_eq!(rgb_to_256(Rgb(0x80, 0x80, 0x80)), 244);
        assert_eq!(rgb_to_256(DARK_PALETTE.brass), 179);
    }

    #[test]
    fn table_aligns_columns() {
        let ui = Ui {
            fancy: true,
            ..Ui::default()
        };
        let columns = vec!["id".to_owned(), "callsign".to_owned()];
        let rows = vec![
            vec![Value::Integer(1), Value::Text("Atlas".into())],
            vec![Value::Integer(12), Value::Null],
        ];
        let want = "\
┌────┬──────────┐
│ id │ callsign │
├────┼──────────┤
│  1 │ Atlas    │
│ 12 │ NULL     │
└────┴──────────┘
2 rows · 0.00 ms
";
        assert_eq!(ui.table(&columns, &rows, Duration::ZERO), want);
    }

    #[test]
    fn no_escapes_without_colour() {
        let ui = Ui {
            fancy: true,
            ..Ui::default()
        };
        let text = ui.help() + &ui.vector_example();
        assert!(!text.contains('\x1b'), "escape codes in {text:?}");
        let sql = "SELECT 'it''s', 42 FROM t -- note";
        assert_eq!(ui.highlight_sql(sql), sql);
    }

    #[test]
    fn prompt_continuation_aligns() {
        let ui = Ui::default();
        for in_tx in [false, true] {
            assert_eq!(
                visible_width(&ui.prompt(in_tx, false)),
                visible_width(&ui.prompt(in_tx, true))
            );
        }
    }

    #[test]
    fn parses_osc11_replies() {
        assert_eq!(
            parse_osc11("\x1b]11;rgb:ffff/ffff/ffff\x1b\\\x1b[?62;22c"),
            Some(Rgb(255, 255, 255))
        );
        assert_eq!(
            parse_osc11("\x1b]11;rgb:1e1e/1e1e/1e1e\x07"),
            Some(Rgb(0x1e, 0x1e, 0x1e))
        );
        assert_eq!(
            parse_osc11("\x1b]11;rgb:f9/f0/cb\x07"),
            Some(Rgb(0xf9, 0xf0, 0xcb))
        );
        assert_eq!(parse_osc11("\x1b[?62;22c"), None);
        assert!(da1_done(b"\x1b]11;rgb:0/0/0\x07\x1b[?1;2c"));
        assert!(!da1_done(b"\x1b]11;rgb:0/0/0\x07"));
    }

    #[test]
    fn reads_colorfgbg() {
        for (input, want) in [
            ("0;15", "light"),
            ("15;0", "dark"),
            ("0;default;7", "light"),
            ("7;8", "dark"),
        ] {
            assert_eq!(theme_from_colorfgbg(input), Some(want), "{input}");
        }
        assert_eq!(theme_from_colorfgbg(""), None);
    }

    /// Every foreground colour must stay readable on the site's paper.
    #[test]
    fn light_palette_contrast() {
        let paper = Rgb(0xec, 0xe2, 0xc6); // --paper on the landing page
        let rel = |c: Rgb| {
            let ch = |v: u8| {
                let x = f64::from(v) / 255.0;
                if x <= 0.03928 {
                    x / 12.92
                } else {
                    ((x + 0.055) / 1.055).powf(2.4)
                }
            };
            0.2126 * ch(c.0) + 0.7152 * ch(c.1) + 0.0722 * ch(c.2)
        };
        let contrast = |a: Rgb, b: Rgb| {
            let (la, lb) = (rel(a), rel(b));
            let (hi, lo) = if la > lb { (la, lb) } else { (lb, la) };
            (hi + 0.05) / (lo + 0.05)
        };
        let p = LIGHT_PALETTE;
        for (name, c) in [
            ("brass", p.brass),
            ("gold", p.gold),
            ("olive", p.olive),
            ("red", p.red),
            ("text", p.text),
            ("text2", p.text2),
            ("muted", p.muted),
            ("muted2", p.muted2),
            ("string", p.string),
            ("bool", p.bool),
        ] {
            let r = contrast(c, paper);
            assert!(r >= 3.0, "light {name} contrast {r:.2} on paper");
        }
    }

    #[test]
    fn terminal_replies_keep_typeahead() {
        let raw = b"SEL\x1b]11;rgb:ffff/ffff/ffff\x1b\\ECT 1;\n\x1b[?62;22c\\q\n";
        assert_eq!(strip_terminal_replies(raw), b"SELECT 1;\n\\q\n");
    }

    fn strip_escapes(s: &str) -> String {
        strip_sgr(s)
    }

    #[test]
    fn parses_da1_attributes() {
        assert_eq!(parse_da1("\x1b[?62;4;22c"), vec![62, 4, 22]);
        assert!(parse_da1("\x1b]11;rgb:0/0/0\x07").is_empty());
        assert!(query_info_has(&[62, 4], 4));
    }

    fn query_info_has(attrs: &[u32], a: u32) -> bool {
        TerminalInfo {
            bg: None,
            attrs: attrs.to_vec(),
        }
        .has_attr(a)
    }

    #[test]
    fn boot_frames_fit_and_settle() {
        let checks = vec![
            BootCheck {
                label: "pager",
                detail: "…/a/rather/long/soldierdb.db".to_owned(),
            },
            BootCheck {
                label: "b+tree",
                detail: "copy-on-write · atomic commit".to_owned(),
            },
            BootCheck {
                label: "sql",
                detail: "3 tables in catalog".to_owned(),
            },
        ];
        for color in [false, true] {
            let ui = Ui {
                fancy: true,
                color,
                true_color: true,
                ..Ui::default()
            };
            let last = last_frame(checks.len());
            for t in 0..=last {
                for line in ui.boot_frame(t, &checks) {
                    let width = visible_width(&strip_escapes(&line));
                    assert!(width <= 80, "frame {t} is {width} columns: {line:?}");
                }
            }
            assert_eq!(
                ui.boot_frame(last, &checks),
                ui.boot_frame(SETTLED, &checks),
                "color={color}: last animated frame differs from the static banner"
            );
        }
    }

    #[test]
    fn logo_settles_to_the_mark() {
        let fin = logo_canvas_at(SETTLED);
        let early = logo_canvas_at(T_RING);
        for y in 0..LOGO_SIZE {
            for x in 0..LOGO_SIZE {
                let (rgb, under, layer, _) = LOGO_PIXELS[y * LOGO_SIZE + x];
                let got = fin[y][x];
                if layer == LAYER_NONE {
                    assert!(got.is_none(), "pixel {x},{y} should be transparent");
                    continue;
                }
                assert_eq!(got, Some(unpack(rgb)), "pixel {x},{y} (layer {layer})");
                // On frame 0 only the start of the ring sweep shows; anything
                // else shows at most the ring beneath it.
                if let (true, Some(e)) = (layer != LAYER_RING, early[y][x]) {
                    assert!(
                        under != 0 && e == unpack(under),
                        "pixel {x},{y} (layer {layer}) visible on frame 0"
                    );
                }
            }
        }
    }

    #[test]
    fn badge_art_without_colour() {
        let ui = Ui::default();
        let got = ui.mark_frame(SETTLED, false);
        assert_eq!(got.len(), BADGE_ART.len());
        for (i, row) in BADGE_ART.iter().enumerate() {
            assert_eq!(visible_width(row), BADGE_ART_WIDTH, "badge row {i} width");
            assert_eq!(got[i], *row, "row {i}");
        }
    }

    #[test]
    fn image_escape() {
        let mut ui = Ui {
            image: "iterm",
            ..Ui::default()
        };
        let e = ui.image_escape();
        assert!(e.starts_with("\x1b]1337;File=inline=1;") && e.ends_with('\x07'));
        ui.image = "kitty";
        let png = LOGO_PNG.concat();
        let e = ui.image_escape();
        let tail = &png[png.len() / 4096 * 4096..];
        assert!(e.starts_with("\x1b_Ga=T,f=100,"));
        assert!(
            e.ends_with(&format!("m=0;{tail}\x1b\\")),
            "kitty escape malformed"
        );
        ui.image = "";
        assert!(ui.image_escape().is_empty());
    }

    #[test]
    fn image_protocol_override() {
        // The only test that touches SOLDIERDB_IMAGES, so no other test races it.
        for (v, want) in [("off", ""), ("iterm", "iterm"), ("kitty", "kitty")] {
            env::set_var("SOLDIERDB_IMAGES", v);
            assert_eq!(detect_image_protocol(true), want, "SOLDIERDB_IMAGES={v}");
        }
        env::set_var("SOLDIERDB_IMAGES", "kitty");
        assert_eq!(
            detect_image_protocol(false),
            "",
            "no colour should mean no image"
        );
        env::remove_var("SOLDIERDB_IMAGES");
    }

    #[test]
    fn blank_mark_keeps_the_slot() {
        let ui = Ui {
            fancy: true,
            color: true,
            true_color: true,
            image: "iterm",
            ..Ui::default()
        };
        let checks = vec![BootCheck {
            label: "pager",
            detail: "x.db".to_owned(),
        }];
        for line in ui.boot_frame(SETTLED, &checks) {
            assert!(
                !line.contains(['▀', '▄']),
                "settled frame with an image still draws pixels: {line:?}"
            );
        }
        assert!(ui.boot_frame(T_FLASH, &checks).concat().contains('▀'));
    }

    #[test]
    fn short_terminal_skips_animation_and_image() {
        let ui = Ui {
            fancy: true,
            color: true,
            true_color: true,
            animate: true,
            image: "iterm",
            rows: Cell::new(12),
        };
        let short = ui.fitted(about_height());
        assert_eq!(short.image, "", "an image in a terminal too short for it");
        assert!(
            short.about_card().concat().contains('▀'),
            "the pixel badge should stand in for the image"
        );
        assert_eq!(ui.image, "iterm", "the image setting was changed");

        ui.rows.set(60);
        let tall = ui.fitted(about_height());
        assert_eq!(tall.image, "iterm", "a tall terminal should get the image");
        assert!(!tall.about_card().concat().contains('▀'));
    }
}
