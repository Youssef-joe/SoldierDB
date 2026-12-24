// Command soldierdb is the SoldierDB SQL shell.
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Youssef-joe/SoldierDB/engine/db"
	"github.com/Youssef-joe/SoldierDB/engine/sql"
	"github.com/Youssef-joe/SoldierDB/internal/version"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// ui holds the terminal capabilities detected at startup.
var ui = &termUI{out: os.Stdout}

func run() error {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "serve":
			return serve(os.Args[2:])
		case "passwd":
			return passwd(os.Args[2:])
		}
	}
	ui = detectUI()
	flag.Usage = usage
	dbFlag := flag.String("db", "", "path to the database file (default $SOLDIERDB_DB, else ~/.soldierdb/soldierdb.db)")
	command := flag.String("c", "", "execute SQL and exit")
	walFlag := flag.Bool("wal", false, "keep a write-ahead log: commits are faster, and faster still when they overlap")
	checkFlag := flag.Bool("check", false, "verify the database file and its indexes, and exit")
	versionFlag := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *versionFlag {
		fmt.Println("soldierdb", version.Version)
		return nil
	}

	args := flag.Args()
	path := *dbFlag
	// "soldierdb app.db" opens app.db: a lone argument that names a database
	// file is a path, not SQL.
	if path == "" && *command == "" && len(args) == 1 && looksLikeDBFile(args[0]) {
		path, args = args[0], nil
	}
	dbPath, err := resolveDBPath(path)
	if err != nil {
		return err
	}

	if *checkFlag {
		// Opening would create it.
		if _, err := os.Stat(dbPath); err != nil {
			return err
		}
	}
	engine, err := sql.OpenWithOptions(dbPath, db.Options{WAL: *walFlag})
	if err != nil {
		return err
	}
	defer engine.Close()
	if *checkFlag {
		return check(engine, dbPath)
	}

	if *command != "" {
		start := time.Now()
		res, err := engine.Exec(*command)
		if err != nil {
			return err
		}
		printResult(res, time.Since(start))
		return nil
	}

	if len(args) > 0 {
		start := time.Now()
		res, err := engine.Exec(strings.Join(args, " "))
		if err != nil {
			return err
		}
		printResult(res, time.Since(start))
		return nil
	}

	return repl(engine, dbPath)
}

func check(engine *sql.Engine, path string) error {
	problems, err := engine.Check()
	if err != nil {
		return err
	}
	for _, p := range problems {
		fmt.Println(p)
	}
	if len(problems) > 0 {
		return fmt.Errorf("%s is damaged: %d problem(s) found", path, len(problems))
	}
	fmt.Printf("%s is sound (%d pages)\n", path, engine.DB().Stats().Pages)
	return nil
}

func usage() {
	fmt.Fprint(flag.CommandLine.Output(), `SoldierDB, mission-ready embedded database

Usage:
  soldierdb [-db PATH]           open the interactive shell
  soldierdb PATH.db              open the shell on PATH.db
  soldierdb [-db PATH] -c SQL    execute SQL and exit
  soldierdb [-db PATH] SQL...    execute SQL and exit
  soldierdb [-db PATH] -check    verify the file and exit
  soldierdb serve [-h]           serve the database to PostgreSQL clients
  soldierdb passwd USER          print a line for the user file of the server

Without -db the shell opens $SOLDIERDB_DB, or ~/.soldierdb/soldierdb.db.

Options:
`)
	flag.PrintDefaults()
}

// resolveDBPath picks the database file: an explicit path, then
// $SOLDIERDB_DB, then ~/.soldierdb/soldierdb.db, so the shell can be started
// from any directory without scattering database files.
func resolveDBPath(explicit string) (string, error) {
	path := explicit
	if path == "" {
		path = os.Getenv("SOLDIERDB_DB")
	}
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("no -db given and no home directory: %w", err)
		}
		path = filepath.Join(home, ".soldierdb", "soldierdb.db")
	}
	// Windows accepts both separators, so ~/ has to work there as well as ~\.
	if len(path) > 1 && path[0] == '~' && os.IsPathSeparator(path[1]) {
		if home, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(home, path[2:])
		}
	}
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", err
		}
	}
	return path, nil
}

// looksLikeDBFile reports whether a lone argument names a database file
// rather than a SQL statement.
func looksLikeDBFile(arg string) bool {
	if strings.ContainsAny(arg, " ;\t\n") {
		return false
	}
	switch strings.ToLower(filepath.Ext(arg)) {
	case ".db", ".sdb", ".soldierdb":
		return true
	}
	info, err := os.Stat(arg)
	return err == nil && info.Mode().IsRegular()
}

func repl(engine *sql.Engine, dbPath string) error {
	interactive := isTerminal(os.Stdin)

	if interactive {
		ui.showBanner(engine, dbPath)
		defer ui.farewell(dbPath)
	}

	reader := bufio.NewReader(typeaheadReader{os.Stdin})
	var buffer strings.Builder

	for {
		if interactive {
			fmt.Print(ui.prompt(engine.InTransaction(), buffer.Len() > 0))
		}

		line, err := reader.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if line == "" {
			if interactive {
				fmt.Println()
			}
			break
		}
		line = strings.TrimSuffix(line, "\n")
		line = strings.TrimSuffix(line, "\r")

		trimmed := strings.TrimSpace(line)
		if buffer.Len() > 0 {
			switch trimmed {
			case "\\reset", "\\cancel":
				buffer.Reset()
				ui.note("↺", pal.Olive, "input cleared")
				continue
			case "\\q", "\\quit", "exit", "quit":
				return nil
			}
		}
		if buffer.Len() == 0 {
			handled, quit := handleMetaCommand(engine, trimmed)
			if quit {
				return nil
			}
			if handled {
				continue
			}
		}

		buffer.WriteString(line)
		buffer.WriteString("\n")

		if !completeStatement(buffer.String()) {
			if err != nil {
				break
			}
			continue
		}

		query := strings.TrimSpace(buffer.String())
		buffer.Reset()
		execute(engine, query)
	}

	if strings.TrimSpace(buffer.String()) != "" {
		execute(engine, strings.TrimSpace(buffer.String()))
	}
	return nil
}

func execute(engine *sql.Engine, query string) {
	start := time.Now()
	res, err := engine.Exec(query)
	if err != nil {
		ui.errorf(err)
		return
	}
	printResult(res, time.Since(start))
}

func printResult(res *sql.Result, elapsed time.Duration) {
	if ui.fancy {
		switch {
		case len(res.Columns) > 0:
			ui.table(res, elapsed)
		case res.Message != "":
			ui.message(res, elapsed)
		}
		return
	}
	printPlainResult(res)
}

// printPlainResult is the script-friendly format used when stdout is not a
// terminal.
func printPlainResult(res *sql.Result) {
	if len(res.Columns) > 0 {
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, strings.Join(res.Columns, "\t"))
		for _, row := range res.Rows {
			cells := make([]string, len(row))
			for i, value := range row {
				cells[i] = value.String()
			}
			fmt.Fprintln(w, strings.Join(cells, "\t"))
		}
		if err := w.Flush(); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			return
		}
		fmt.Printf("(%d %s)\n", len(res.Rows), rowNoun(len(res.Rows)))
		return
	}
	if res.Message != "" {
		fmt.Println(res.Message)
	}
}

func handleMetaCommand(engine *sql.Engine, command string) (handled, quit bool) {
	fields := strings.Fields(command)
	if len(fields) == 0 {
		return true, false
	}
	switch fields[0] {
	case "\\q", "\\quit", "exit", "quit":
		return true, true
	case "\\h", "\\help", "help":
		ui.help()
		return true, false
	case "\\dt", "\\tables":
		execute(engine, "SHOW TABLES;")
		return true, false
	case "\\d", "\\describe":
		if len(fields) != 2 {
			ui.errorf(errors.New("usage: \\d TABLE"))
		} else {
			execute(engine, "DESCRIBE "+fields[1]+";")
		}
		return true, false
	case "\\vector":
		ui.vectorExample()
		return true, false
	case "\\about", "about":
		ui.about()
		return true, false
	case "\\clear", "\\cls", "clear", "cls":
		// Home, erase screen, erase scrollback.
		if ui.image == "kitty" {
			fmt.Print("\033_Ga=d\033\\")
		}
		fmt.Print("\033[H\033[2J\033[3J")
		return true, false
	case "\\theme":
		mode := "auto"
		if len(fields) > 1 {
			mode = strings.ToLower(fields[1])
		}
		switch {
		case !ui.color:
			ui.note("·", pal.Muted, "colour is off for this terminal")
		case mode == "light" || mode == "dark" || mode == "auto":
			theme := ui.setTheme(mode)
			ui.note("◐", pal.Brass, "theme "+theme)
		default:
			ui.errorf(errors.New("usage: \\theme [light|dark|auto]"))
		}
		return true, false
	default:
		return false, false
	}
}

// completeStatement reports whether s contains a semicolon outside of string
// literals, quoted identifiers and comments.
func completeStatement(s string) bool {
	inSingle := false
	inDouble := false
	inLineComment := false
	inBlockComment := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case inLineComment:
			if c == '\n' {
				inLineComment = false
			}
		case inBlockComment:
			if c == '*' && i+1 < len(s) && s[i+1] == '/' {
				inBlockComment = false
				i++
			}
		case inSingle:
			if c == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
				} else {
					inSingle = false
				}
			}
		case inDouble:
			if c == '"' {
				if i+1 < len(s) && s[i+1] == '"' {
					i++
				} else {
					inDouble = false
				}
			}
		default:
			switch {
			case c == '-' && i+1 < len(s) && s[i+1] == '-':
				inLineComment = true
				i++
			case c == '/' && i+1 < len(s) && s[i+1] == '*':
				inBlockComment = true
				i++
			case c == '\'':
				inSingle = true
			case c == '"':
				inDouble = true
			case c == ';':
				return true
			}
		}
	}
	return false
}
