#include "soldierdb.hpp"
#include "ui.hpp"

#include <algorithm>
#include <cctype>
#include <cstdlib>
#include <chrono>
#include <iostream>
#include <sstream>

#if defined(_WIN32)
#include <io.h>
#define SOLDIERDB_ISATTY _isatty(_fileno(stdin))
#else
#include <unistd.h>
#define SOLDIERDB_ISATTY isatty(fileno(stdin))
#endif

namespace {

using Clock = std::chrono::steady_clock;

// ui holds the terminal capabilities detected at startup.
soldierdb_ui::Ui& ui() {
    static soldierdb_ui::Ui instance = soldierdb_ui::Ui::detect();
    return instance;
}

// Tracks the explicit transaction from result messages; the C ABI has no
// in-transaction query. The engine keeps a transaction open after an error.
bool in_tx = false;

void execute(soldierdb::Database& db, const std::string& sql) {
    const auto start = Clock::now();
    try {
        const auto result = db.exec(sql);
        const auto elapsed = Clock::now() - start;
        if (result.message() == "BEGIN") in_tx = true;
        else if (result.message() == "COMMIT" || result.message() == "ROLLBACK") in_tx = false;
        ui().print_result(result, elapsed);
    } catch (const soldierdb::Error& error) {
        ui().error(error.what());
    }
}

bool complete_statement(const std::string& sql) {
    bool single = false;
    bool doubled = false;
    for (std::size_t i = 0; i < sql.size(); ++i) {
        const char c = sql[i];
        if (single) {
            if (c == '\'' && i + 1 < sql.size() && sql[i + 1] == '\'') ++i;
            else if (c == '\'') single = false;
        } else if (doubled) {
            if (c == '"' && i + 1 < sql.size() && sql[i + 1] == '"') ++i;
            else if (c == '"') doubled = false;
        } else if (c == '\'') {
            single = true;
        } else if (c == '"') {
            doubled = true;
        } else if (c == ';') {
            return true;
        }
    }
    return false;
}

// Returns true when handled, and sets quit when the command requests exit.
bool meta_command(soldierdb::Database& db, const std::string& input, bool& quit) {
    std::istringstream stream(input);
    std::string command;
    stream >> command;
    if (command.empty()) return true;
    if (command == "\\q" || command == "\\quit" || command == "exit" || command == "quit") {
        quit = true;
        return true;
    }
    if (command == "\\h" || command == "\\help" || command == "help") {
        ui().help();
        return true;
    }
    if (command == "\\dt" || command == "\\tables") {
        execute(db, "SHOW TABLES;");
        return true;
    }
    if (command == "\\d" || command == "\\describe") {
        std::string table;
        stream >> table;
        if (table.empty()) std::cerr << "usage: \\d TABLE\n";
        else execute(db, "DESCRIBE " + table + ";");
        return true;
    }
    if (command == "\\vector") {
        ui().vector_example();
        return true;
    }
    if (command == "\\about" || command == "about") {
        ui().about();
        return true;
    }
    if (command == "\\clear" || command == "\\cls" || command == "clear" || command == "cls") {
        // kitty keeps images through a screen clear, so delete them first.
        if (ui().image() == "kitty") std::cout << "\033_Ga=d\033\\";
        // Home, erase screen, erase scrollback.
        std::cout << "\033[H\033[2J\033[3J" << std::flush;
        return true;
    }
    if (command == "\\theme") {
        std::string mode = "auto";
        if (std::string arg; stream >> arg) {
            std::transform(arg.begin(), arg.end(), arg.begin(), [](unsigned char ch) { return std::tolower(ch); });
            mode = arg;
        }
        if (!ui().color()) {
            ui().note("·", soldierdb_ui::pal.muted, "colour is off for this terminal");
        } else if (mode == "light" || mode == "dark" || mode == "auto") {
            const std::string theme = ui().set_theme(mode);
            ui().note("◐", soldierdb_ui::pal.brass, "theme " + theme);
        } else {
            ui().error("usage: \\theme [light|dark|auto]");
        }
        return true;
    }
    return false;
}

// Reads one line, serving keystrokes captured during a terminal query before
// std::cin so typeahead is not lost.
bool read_line(std::string& line) {
    auto& pending = soldierdb_ui::typeahead();
    if (!pending.empty()) {
        const auto newline = pending.find('\n');
        if (newline != std::string::npos) {
            line = pending.substr(0, newline);
            pending.erase(0, newline + 1);
        } else {
            std::string rest;
            const std::string head = pending;
            pending.clear();
            if (!std::getline(std::cin, rest) && head.empty()) return false;
            line = head + rest;
        }
    } else if (!std::getline(std::cin, line)) {
        return false;
    }
    if (!line.empty() && line.back() == '\r') line.pop_back();
    return true;
}

struct Farewell {
    const std::string& path;
    ~Farewell() { ui().farewell(path); }
};

int run_repl(soldierdb::Database& db) {
    const bool interactive = SOLDIERDB_ISATTY != 0;
    std::string buffer;
    std::string line;
    while (true) {
        if (interactive) std::cout << ui().prompt(in_tx, !buffer.empty()) << std::flush;
        if (!read_line(line)) {
            if (interactive) std::cout << '\n';
            break;
        }
        if (!buffer.empty() && (line == "\\reset" || line == "\\cancel")) {
            buffer.clear();
            ui().note("↺", soldierdb_ui::pal.olive, "input cleared");
            continue;
        }
        if (!buffer.empty() && (line == "\\q" || line == "\\quit" || line == "exit" || line == "quit")) {
            return 0;
        }
        if (buffer.empty()) {
            bool quit = false;
            if (meta_command(db, line, quit)) {
                if (quit) return 0;
                continue;
            }
        }
        buffer += line + '\n';
        if (!complete_statement(buffer)) continue;
        execute(db, buffer);
        buffer.clear();
    }
    if (!buffer.empty()) execute(db, buffer);
    return 0;
}

int repl(soldierdb::Database& db, const std::string& path) {
    if (SOLDIERDB_ISATTY == 0) return run_repl(db);
    ui().show_banner(db, path);
    Farewell farewell{path};
    return run_repl(db);
}

} // namespace

int main(int argc, char** argv) {
    std::string path = "soldierdb.db";
    std::string sql;
    for (int i = 1; i < argc; ++i) {
        std::string arg = argv[i];
        if (arg == "-h" || arg == "--help") {
            std::cout << "Usage: soldierdb-cpp [-db PATH] [-c SQL] [SQL]\n"
                      << "With no SQL argument, starts the interactive shell.\n";
            return 0;
        }
        if ((arg == "-db" || arg == "--db" || arg == "-c" || arg == "--command") && i + 1 < argc) {
            if (arg == "-db" || arg == "--db") path = argv[++i];
            else sql = argv[++i];
            continue;
        }
        if (!arg.empty() && arg[0] == '-') {
            std::cerr << "unknown option: " << arg << "\n";
            return 2;
        }
        if (!sql.empty()) sql += ' ';
        sql += arg;
    }

    try {
        auto db = soldierdb::Database::open(path);
        if (sql.empty()) return repl(db, path);
        const auto start = Clock::now();
        const auto result = db.exec(sql);
        ui().print_result(result, Clock::now() - start);
        return 0;
    } catch (const soldierdb::Error& error) {
        std::cerr << "error: " << error.what() << '\n';
        return 1;
    }
}
