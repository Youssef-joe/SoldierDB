//! Command-line SQL shell for the SoldierDB Rust client.
//!
//! Usage:
//!   soldierdb-rs -db app.db -c "SELECT 1;"
//!   soldierdb-rs -db app.db "SELECT 1;"
//!   soldierdb-rs -db app.db            # interactive REPL

mod logo_gen;
mod ui;

use std::env;
use std::io::{self, BufRead, IsTerminal, Write};
use std::process::ExitCode;
use std::time::{Duration, Instant};

use soldierdb::{Database, QueryResult};
use ui::Ui;

const USAGE: &str = "\
SoldierDB Rust client

Usage:
  soldierdb-rs [options] [SQL]

Options:
  -db <path>       database file (default: soldierdb.db)
  -c <sql>         execute SQL and exit
  -h, --help       show this help
";

struct Options {
    db: String,
    command: Option<String>,
    sql: Option<String>,
}

fn main() -> ExitCode {
    match run() {
        Ok(()) => ExitCode::SUCCESS,
        Err(message) => {
            eprintln!("error: {message}");
            ExitCode::FAILURE
        }
    }
}

fn run() -> Result<(), String> {
    let options = parse_args(env::args().skip(1))?;

    let db = Database::open(&options.db).map_err(|e| e.to_string())?;
    let ui = Ui::detect();

    if let Some(sql) = options.command.or(options.sql) {
        let start = Instant::now();
        let result = db.exec(&sql).map_err(|e| e.to_string())?;
        print_result(&ui, &result, start.elapsed());
        return Ok(());
    }

    let interactive = io::stdin().is_terminal();
    if interactive {
        let tables = db.exec("SHOW TABLES;").map(|r| r.len()).unwrap_or(0);
        ui.show_banner(&options.db, tables);
    }
    let outcome = repl(&db, &ui, interactive).map_err(|e| e.to_string());
    if interactive {
        ui.farewell(&options.db);
    }
    outcome
}

fn parse_args(args: impl Iterator<Item = String>) -> Result<Options, String> {
    let mut options = Options {
        db: "soldierdb.db".to_owned(),
        command: None,
        sql: None,
    };
    let mut rest = Vec::new();
    let mut args = args.peekable();

    while let Some(arg) = args.next() {
        match arg.as_str() {
            "-h" | "--help" => {
                print!("{USAGE}");
                std::process::exit(0);
            }
            "-db" | "--db" => {
                options.db = args
                    .next()
                    .ok_or_else(|| format!("{arg} requires a path"))?;
            }
            "-c" | "--command" => {
                options.command = Some(args.next().ok_or_else(|| format!("{arg} requires SQL"))?);
            }
            _ if arg.starts_with('-') && arg != "-" => {
                return Err(format!("unknown option {arg}\n\n{USAGE}"));
            }
            _ => rest.push(arg),
        }
    }

    if !rest.is_empty() {
        options.sql = Some(rest.join(" "));
    }
    Ok(options)
}

fn repl(db: &Database, ui: &Ui, interactive: bool) -> io::Result<()> {
    let mut buffer = String::new();
    let mut lines = io::BufReader::new(ui::TypeaheadReader).lines();
    // The C ABI has no transaction query, so follow BEGIN/COMMIT/ROLLBACK.
    let mut in_tx = false;

    loop {
        if interactive {
            print!("{}", ui.prompt(in_tx, !buffer.is_empty()));
            io::stdout().flush()?;
        }

        let Some(line) = lines.next() else {
            if interactive {
                println!();
            }
            break;
        };
        let line = line?;

        if !buffer.is_empty() {
            match line.trim() {
                "\\reset" | "\\cancel" => {
                    buffer.clear();
                    ui.note("↺", ui::pal().olive, "input cleared");
                    continue;
                }
                "\\q" | "\\quit" | "exit" | "quit" => return Ok(()),
                _ => {}
            }
        }

        if buffer.is_empty() {
            match handle_meta_command(db, ui, line.trim(), &mut in_tx) {
                Some(true) => return Ok(()),
                Some(false) => continue,
                None => {}
            }
            if line.trim().is_empty() {
                continue;
            }
        }

        buffer.push_str(&line);
        buffer.push('\n');

        if !complete_statement(&buffer) {
            continue;
        }

        let sql = buffer.trim().to_owned();
        buffer.clear();
        execute(db, ui, &sql, &mut in_tx);
    }

    if !buffer.trim().is_empty() {
        execute(db, ui, buffer.trim(), &mut in_tx);
    }
    Ok(())
}

fn execute(db: &Database, ui: &Ui, sql: &str, in_tx: &mut bool) {
    let start = Instant::now();
    match db.exec(sql) {
        Ok(result) => {
            match result.message() {
                Some("BEGIN") => *in_tx = true,
                Some("COMMIT") | Some("ROLLBACK") => *in_tx = false,
                _ => {}
            }
            print_result(ui, &result, start.elapsed());
        }
        Err(err) => ui.error(&err.to_string()),
    }
}

fn print_result(ui: &Ui, result: &QueryResult, elapsed: Duration) {
    if ui.fancy {
        if !result.columns().is_empty() {
            print!("{}", ui.table(result.columns(), result.rows(), elapsed));
        } else if let Some(message) = result.message().filter(|m| !m.is_empty()) {
            ui.message(message, elapsed);
        }
        return;
    }
    print_plain_result(result);
}

/// The script-friendly format used when stdout is not a terminal.
fn print_plain_result(result: &QueryResult) {
    if result.columns().is_empty() {
        if let Some(message) = result.message() {
            println!("{message}");
        }
        return;
    }

    let mut widths: Vec<usize> = result
        .columns()
        .iter()
        .map(|column| column.chars().count())
        .collect();

    let rendered: Vec<Vec<String>> = result
        .rows()
        .iter()
        .map(|row| {
            row.iter()
                .enumerate()
                .map(|(index, value)| {
                    let text = value.to_string();
                    widths[index] = widths[index].max(text.chars().count());
                    text
                })
                .collect()
        })
        .collect();

    print_row(result.columns().iter().map(String::as_str), &widths);
    for row in &rendered {
        print_row(row.iter().map(String::as_str), &widths);
    }

    println!("({} {})", result.len(), ui::row_noun(result.len()));
}

fn print_row<'a>(cells: impl Iterator<Item = &'a str>, widths: &[usize]) {
    let cells: Vec<&str> = cells.collect();
    let mut line = String::new();
    for (index, cell) in cells.iter().enumerate() {
        if index > 0 {
            line.push_str("  ");
        }
        line.push_str(cell);
        if index + 1 < cells.len() {
            let pad = widths[index].saturating_sub(cell.chars().count());
            line.extend(std::iter::repeat(' ').take(pad));
        }
    }
    println!("{line}");
}

/// Handles a shell command. `Some(true)` means quit, `Some(false)` means the
/// command was handled, and `None` means the input is SQL.
fn handle_meta_command(db: &Database, ui: &Ui, command: &str, in_tx: &mut bool) -> Option<bool> {
    let fields: Vec<&str> = command.split_whitespace().collect();
    if fields.is_empty() {
        return Some(false);
    }
    match fields[0] {
        "\\q" | "\\quit" | "exit" | "quit" => Some(true),
        "\\h" | "\\help" | "help" => {
            print!("{}", ui.help());
            Some(false)
        }
        "\\dt" | "\\tables" => {
            execute(db, ui, "SHOW TABLES;", in_tx);
            Some(false)
        }
        "\\d" | "\\describe" => {
            if fields.len() != 2 {
                ui.error("usage: \\d TABLE");
            } else {
                execute(db, ui, &format!("DESCRIBE {};", fields[1]), in_tx);
            }
            Some(false)
        }
        "\\vector" => {
            print!("{}", ui.vector_example());
            Some(false)
        }
        "\\about" | "about" => {
            ui.about();
            Some(false)
        }
        "\\clear" | "\\cls" | "clear" | "cls" => {
            // kitty keeps images through a screen clear; delete them first.
            if ui.image == "kitty" {
                print!("\x1b_Ga=d\x1b\\");
            }
            // Home, erase screen, erase scrollback.
            print!("\x1b[H\x1b[2J\x1b[3J");
            let _ = io::stdout().flush();
            Some(false)
        }
        "\\theme" => {
            let mode = fields
                .get(1)
                .map_or("auto".to_owned(), |m| m.to_lowercase());
            if !ui.color {
                ui.note("·", ui::pal().muted, "colour is off for this terminal");
            } else if matches!(mode.as_str(), "light" | "dark" | "auto") {
                let theme = ui.set_theme(&mode);
                ui.note("◐", ui::pal().brass, &format!("theme {theme}"));
            } else {
                ui.error("usage: \\theme [light|dark|auto]");
            }
            Some(false)
        }
        _ => None,
    }
}

/// Reports whether `sql` contains a semicolon outside string literals, quoted
/// identifiers and comments.
fn complete_statement(sql: &str) -> bool {
    let bytes = sql.as_bytes();
    let mut index = 0;
    let mut in_single = false;
    let mut in_double = false;
    let mut in_line_comment = false;
    let mut in_block_comment = false;

    while index < bytes.len() {
        let byte = bytes[index];
        if in_line_comment {
            if byte == b'\n' {
                in_line_comment = false;
            }
        } else if in_block_comment {
            if byte == b'*' && bytes.get(index + 1) == Some(&b'/') {
                in_block_comment = false;
                index += 1;
            }
        } else if in_single {
            if byte == b'\'' {
                if bytes.get(index + 1) == Some(&b'\'') {
                    index += 1;
                } else {
                    in_single = false;
                }
            }
        } else if in_double {
            if byte == b'"' {
                if bytes.get(index + 1) == Some(&b'"') {
                    index += 1;
                } else {
                    in_double = false;
                }
            }
        } else if byte == b'-' && bytes.get(index + 1) == Some(&b'-') {
            in_line_comment = true;
            index += 1;
        } else if byte == b'/' && bytes.get(index + 1) == Some(&b'*') {
            in_block_comment = true;
            index += 1;
        } else if byte == b'\'' {
            in_single = true;
        } else if byte == b'"' {
            in_double = true;
        } else if byte == b';' {
            return true;
        }
        index += 1;
    }
    false
}

#[cfg(test)]
mod tests {
    use super::complete_statement;

    #[test]
    fn detects_statement_terminators() {
        assert!(!complete_statement("SELECT 1"));
        assert!(complete_statement("SELECT 1;"));
        assert!(!complete_statement("SELECT ';'"));
        assert!(complete_statement("SELECT ';';"));
        assert!(!complete_statement("-- comment; here\nSELECT 1"));
        assert!(complete_statement("-- comment; here\nSELECT 1;"));
        assert!(!complete_statement("SELECT 1 /* ; */"));
        assert!(complete_statement("SELECT 1 /* ; */;"));
        assert!(!complete_statement(""));
    }
}
