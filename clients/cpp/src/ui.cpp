#include "ui.hpp"
#include "logo_gen.hpp"

#include <algorithm>
#include <array>
#include <cctype>
#include <cmath>
#include <csignal>
#include <cstdio>
#include <cstdlib>
#include <filesystem>
#include <iostream>
#include <set>
#include <sstream>
#include <thread>

#include <regex>

#if defined(_WIN32)
#include <io.h>
#define SOLDIERDB_ISATTY(f) _isatty(_fileno(f))
#else
#include <fcntl.h>
#include <termios.h>
#include <sys/ioctl.h>
#include <unistd.h>
#define SOLDIERDB_ISATTY(f) isatty(fileno(f))
#endif

namespace soldierdb_ui {

// Values from the landing page (site/index.html); see cmd/soldierdb/ui.go.
const Palette dark_palette{
    {0xd2, 0xa2, 0x4c}, // brass: --brass (dark)
    {0xf1, 0xd5, 0x8f}, // gold: .spec b
    {0x97, 0xa8, 0x4a}, // olive: --olive-2 (dark)
    {0xd0, 0x56, 0x4c}, // red: --red (dark)
    {0xe9, 0xdf, 0xc1}, // text: --code-ink
    {0xc8, 0xbe, 0x9f}, // text2: --ink-2 (dark)
    {0x9a, 0x92, 0x77}, // muted: --ink-3 (dark)
    {0x7d, 0x76, 0x60}, // muted2
    {0x4a, 0x45, 0x35}, // rule
    {0xa9, 0xb8, 0x6c}, // string_col: --code-str
    {0x97, 0xa8, 0x4a}, // bool_col: --olive-2 (dark)
    {0x9c, 0x93, 0x78}, // comment: --code-dim
};

const Palette light_palette{
    {0x86, 0x60, 0x1e}, // brass: --brass, deepened to read on paper
    {0x1f, 0x1d, 0x17}, // gold: --ink, stencil headings are ink on paper
    {0x3f, 0x4a, 0x1f}, // olive: --olive
    {0x9e, 0x2b, 0x25}, // red: --red
    {0x1f, 0x1d, 0x17}, // text: --ink
    {0x4a, 0x45, 0x35}, // text2: --ink-2
    {0x6f, 0x68, 0x52}, // muted: --ink-3
    {0x7c, 0x74, 0x5b}, // muted2
    {0xb4, 0xa7, 0x84}, // rule: --line on paper
    {0x56, 0x63, 0x29}, // string_col: --olive-2
    {0x3f, 0x4a, 0x1f}, // bool_col: --olive
    {0x7c, 0x74, 0x5b}, // comment
};

Palette pal = dark_palette;

namespace {

const char* kicker = "FIELD MANUAL FM-DB · EDITION 1";
const char* tagline = "Holds the line on your data.";
const char* wordmark = "SOLDIERDB";

constexpr auto frame_duration = std::chrono::milliseconds(28);

const std::array<const char*, 10> spinner = {"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"};

// Splits a UTF-8 string into code points.
std::vector<std::string> code_points(const std::string& s) {
    std::vector<std::string> out;
    for (std::size_t i = 0; i < s.size();) {
        std::size_t n = 1;
        const auto c = static_cast<unsigned char>(s[i]);
        if (c >= 0xf0) n = 4;
        else if (c >= 0xe0) n = 3;
        else if (c >= 0xc0) n = 2;
        out.push_back(s.substr(i, n));
        i += n;
    }
    return out;
}

std::string repeat(const std::string& s, std::size_t n) {
    std::string out;
    for (std::size_t i = 0; i < n; ++i) out += s;
    return out;
}

std::string pad_right(const std::string& s, std::size_t width) {
    const auto n = visible_width(s);
    return n < width ? s + std::string(width - n, ' ') : s;
}

std::string pad_left(const std::string& s, std::size_t width) {
    const auto n = visible_width(s);
    return n < width ? std::string(width - n, ' ') + s : s;
}

std::string rtrim(std::string s) {
    while (!s.empty() && s.back() == ' ') s.pop_back();
    return s;
}

std::string upper(std::string s) {
    for (auto& c : s) c = static_cast<char>(std::toupper(static_cast<unsigned char>(c)));
    return s;
}

std::string basename(const std::string& path) {
    return std::filesystem::path(path).filename().string();
}

std::string format_elapsed(Duration d) {
    const double us = static_cast<double>(std::chrono::duration_cast<std::chrono::microseconds>(d).count());
    char buf[32];
    if (us < 1000) std::snprintf(buf, sizeof buf, "%.2f ms", us / 1000);
    else if (us < 1e6) std::snprintf(buf, sizeof buf, "%.1f ms", us / 1000);
    else std::snprintf(buf, sizeof buf, "%.2f s", us / 1e6);
    return buf;
}

std::string row_noun(std::size_t n) { return n == 1 ? "row" : "rows"; }

// Keeps control characters in stored text from breaking the grid.
std::string sanitize_cell(const std::string& s) {
    std::string out;
    out.reserve(s.size());
    for (const char ch : s) {
        const auto c = static_cast<unsigned char>(ch);
        if (c == '\n' || c == '\r' || c == '\t') out += ' ';
        else if (c < 0x20 || c == 0x7f) out += '?';
        else out += ch;
    }
    return out;
}

Rgb value_color(const soldierdb::Value& v) {
    switch (v.type()) {
    case soldierdb::ValueType::Null: return pal.muted2;
    case soldierdb::ValueType::Integer:
    case soldierdb::ValueType::Real: return pal.red;
    case soldierdb::ValueType::Boolean: return pal.bool_col;
    case soldierdb::ValueType::Vector: return pal.string_col;
    default: return pal.text;
    }
}

bool is_numeric(const soldierdb::Value& v) {
    return v.type() == soldierdb::ValueType::Integer || v.type() == soldierdb::ValueType::Real;
}

// Restores the cursor if the user interrupts the boot sequence.
extern "C" void restore_cursor_and_exit(int) {
    const char seq[] = "\033[?25h\n";
#if defined(_WIN32)
    std::fputs(seq, stdout);
#else
    [[maybe_unused]] auto ignored = ::write(STDOUT_FILENO, seq, sizeof seq - 1);
#endif
    std::_Exit(130);
}


// Redraws a block of lines in place.
struct FrameWriter {
    std::ostream& out;
    std::size_t height = 0;

    void draw(const std::vector<std::string>& lines) {
        std::string b;
        if (height > 0) b += "\033[" + std::to_string(height) + "A\r";
        for (const auto& line : lines) b += "\033[2K" + line + "\n";
        if (lines.size() < height) b += "\033[J";
        out << b << std::flush;
        height = lines.size();
    }
};

const std::vector<std::pair<std::string, std::string>> shortcuts = {
    {"\\q, \\quit", "quit the shell"},
    {"\\h, \\help", "show this help"},
    {"\\dt, \\tables", "list tables"},
    {"\\d TABLE", "describe a table"},
    {"\\vector", "show a vector search example"},
    {"\\about", "show SoldierDB identity"},
    {"\\reset, \\cancel", "clear unfinished input"},
    {"\\clear, clear", "clear the terminal"},
    {"\\theme [MODE]", "light, dark or auto colours"},
};

const std::set<std::string> sql_keywords = {
    "SELECT", "FROM", "WHERE", "INSERT", "INTO", "VALUES", "UPDATE", "SET", "DELETE", "CREATE",
    "TABLE", "DROP", "PRIMARY", "KEY", "NOT", "NULL", "DEFAULT", "ORDER", "BY", "ASC", "DESC",
    "LIMIT", "AND", "OR", "BEGIN", "COMMIT", "ROLLBACK", "SHOW", "TABLES", "DESCRIBE", "IF",
    "EXISTS", "UNIQUE", "AS",
};
const std::set<std::string> sql_types = {"INTEGER", "INT", "REAL", "TEXT", "BOOLEAN", "BOOL", "VECTOR"};

} // namespace

int rgb_to_256(Rgb c) {
    constexpr std::array<int, 6> levels = {0, 95, 135, 175, 215, 255};
    auto nearest = [&](int v) {
        int best = 0, best_d = 1 << 30;
        for (int i = 0; i < 6; ++i) {
            const int d = std::abs(v - levels[i]);
            if (d < best_d) best = i, best_d = d;
        }
        return best;
    };
    auto sq = [](int v) { return v * v; };
    const int ri = nearest(c.r), gi = nearest(c.g), bi = nearest(c.b);
    const int cube = sq(c.r - levels[ri]) + sq(c.g - levels[gi]) + sq(c.b - levels[bi]);
    const int avg = (c.r + c.g + c.b) / 3;
    const int gray_i = std::clamp((avg - 8) / 10, 0, 23);
    const int gv = 8 + gray_i * 10;
    const int gray = sq(c.r - gv) + sq(c.g - gv) + sq(c.b - gv);
    if (gray < cube) return 232 + gray_i;
    return 16 + 36 * ri + 6 * gi + bi;
}

std::size_t visible_width(const std::string& s) {
    std::size_t n = 0;
    for (const char ch : s) {
        if ((static_cast<unsigned char>(ch) & 0xc0) != 0x80) ++n;
    }
    return n;
}

Ui Ui::detect() {
    const bool fancy = SOLDIERDB_ISATTY(stdout) != 0;
    auto env = [](const char* name) {
        const char* v = std::getenv(name);
        return std::string(v ? v : "");
    };
    const bool color = fancy && env("NO_COLOR").empty() && env("TERM") != "dumb";
    bool true_color = false;
    const auto colorterm = env("COLORTERM");
    if (colorterm == "truecolor" || colorterm == "24bit") true_color = true;
    const auto program = env("TERM_PROGRAM");
    for (const char* p : {"iTerm.app", "WezTerm", "vscode", "ghostty", "Hyper", "Tabby"}) {
        if (program == p) true_color = true;
    }
    const bool animate = color && SOLDIERDB_ISATTY(stdin) != 0 && env("SOLDIERDB_NO_ANIM").empty();
    Ui ui(std::cout, fancy, color, true_color, animate, detect_image_protocol(color));
    ui.set_theme("auto");
    return ui;
}

std::string Ui::set_theme(const std::string& mode) {
    std::string theme = mode;
    if (mode == "auto") theme = color_ ? detect_theme() : "dark";
    theme_ = theme;
    pal = theme == "light" ? light_palette : dark_palette;
    return theme;
}

// --- theme detection ---------------------------------------------------------------

double luminance(Rgb c) {
    return (0.2126 * c.r + 0.7152 * c.g + 0.0722 * c.b) / 255.0;
}

std::optional<std::string> theme_from_colorfgbg(const std::string& value) {
    if (value.empty()) return std::nullopt;
    const auto field = value.substr(value.rfind(';') == std::string::npos ? 0 : value.rfind(';') + 1);
    if (field.empty() || !std::all_of(field.begin(), field.end(), [](unsigned char ch) { return std::isdigit(ch); })) {
        return std::nullopt;
    }
    const int bg = std::stoi(field);
    if (bg == 7 || (bg >= 9 && bg <= 15)) return std::string("light");
    return std::string("dark");
}

std::optional<Rgb> parse_osc11(const std::string& reply) {
    const auto at = reply.find("rgb:");
    if (at == std::string::npos) return std::nullopt;
    std::array<std::uint8_t, 3> out{};
    std::size_t pos = at + 4;
    for (std::size_t k = 0; k < 3; ++k) {
        if (k > 0) {
            if (pos >= reply.size() || reply[pos] != '/') return std::nullopt;
            ++pos;
        }
        std::size_t digits = 0;
        while (digits < 4 && pos + digits < reply.size() &&
               std::isxdigit(static_cast<unsigned char>(reply[pos + digits]))) {
            ++digits;
        }
        if (digits == 0) return std::nullopt;
        const unsigned long v = std::stoul(reply.substr(pos, digits), nullptr, 16);
        const unsigned long max = (1UL << (4 * digits)) - 1;
        out[k] = static_cast<std::uint8_t>(v * 255 / max);
        pos += digits;
        // Skip any extra hex digits beyond four.
        while (pos < reply.size() && std::isxdigit(static_cast<unsigned char>(reply[pos]))) ++pos;
    }
    return Rgb{out[0], out[1], out[2]};
}

bool da1_done(const std::string& reply) {
    const auto at = reply.find("\033[?");
    return at != std::string::npos && reply.find('c', at) != std::string::npos;
}

std::string strip_terminal_replies(const std::string& raw) {
    static const std::regex replies("\x1b\\]11;[^\x07\x1b]*(?:\x07|\x1b\\\\)|\x1b\\[\\?[0-9;]*c");
    return std::regex_replace(raw, replies, "");
}

std::string& typeahead() {
    static std::string buffer;
    return buffer;
}

TerminalInfo& term_info() {
    static TerminalInfo info;
    return info;
}

std::vector<int> parse_da1(const std::string& reply) {
    static const std::regex da1("\x1b\\[\\?([0-9;]*)c");
    std::smatch m;
    std::vector<int> attrs;
    if (!std::regex_search(reply, m, da1)) return attrs;
    std::stringstream fields(m[1].str());
    std::string f;
    while (std::getline(fields, f, ';')) {
        if (!f.empty() && std::all_of(f.begin(), f.end(), [](unsigned char ch) { return std::isdigit(ch); })) {
            attrs.push_back(std::stoi(f));
        }
    }
    return attrs;
}

// Asks the terminal, once, for its background colour (OSC 11) and attributes
// (DA1). Every terminal answers DA1, so the read ends promptly even when OSC 11
// is unsupported. VTIME bounds each read and a deadline bounds the whole query.
// (poll() cannot wait on tty devices on macOS, hence VTIME.)
const TerminalInfo& query_terminal() {
    TerminalInfo& info = term_info();
    if (info.queried) return info;
    info.queried = true;
#if !defined(_WIN32)
    const int fd = ::open("/dev/tty", O_RDWR | O_NOCTTY);
    if (fd < 0) return info;
    termios saved{};
    if (tcgetattr(fd, &saved) != 0) {
        ::close(fd);
        return info;
    }
    termios raw = saved;
    raw.c_lflag &= static_cast<tcflag_t>(~(ECHO | ICANON));
    raw.c_cc[VMIN] = 0;
    raw.c_cc[VTIME] = 1;
    if (tcsetattr(fd, TCSANOW, &raw) != 0) {
        ::close(fd);
        return info;
    }

    std::string reply;
    const std::string query = "\033]11;?\033\\\033[c";
    if (::write(fd, query.data(), query.size()) == static_cast<ssize_t>(query.size())) {
        const auto deadline = std::chrono::steady_clock::now() + std::chrono::milliseconds(250);
        char buf[128];
        while (std::chrono::steady_clock::now() < deadline && !da1_done(reply)) {
            const ssize_t n = ::read(fd, buf, sizeof buf);
            if (n <= 0) break;
            reply.append(buf, static_cast<std::size_t>(n));
        }
    }
    tcsetattr(fd, TCSANOW, &saved);
    ::close(fd);

    typeahead() += strip_terminal_replies(reply);
    info.bg = parse_osc11(reply);
    info.attrs = parse_da1(reply);
#endif
    return info;
}

std::string detect_theme() {
    const char* forced = std::getenv("SOLDIERDB_THEME");
    std::string mode = forced ? forced : "";
    std::transform(mode.begin(), mode.end(), mode.begin(), [](unsigned char ch) { return std::tolower(ch); });
    if (mode == "light" || mode == "dark") return mode;
    const char* fgbg = std::getenv("COLORFGBG");
    if (auto theme = theme_from_colorfgbg(fgbg ? fgbg : "")) return *theme;
    if (SOLDIERDB_ISATTY(stdin) != 0 && SOLDIERDB_ISATTY(stdout) != 0) {
        if (auto bg = query_terminal().bg; bg && luminance(*bg) > 0.5) return "light";
    }
    return "dark";
}

// --- colour ----------------------------------------------------------------------

std::string Ui::sgr(Rgb c, bool bold) const {
    std::string s = "\033[";
    if (bold) s += "1;";
    if (true_color_) {
        s += "38;2;" + std::to_string(c.r) + ";" + std::to_string(c.g) + ";" + std::to_string(c.b) + "m";
    } else {
        s += "38;5;" + std::to_string(rgb_to_256(c)) + "m";
    }
    return s;
}

std::string Ui::sgr_bg(Rgb c) const {
    if (true_color_) {
        return "\033[48;2;" + std::to_string(c.r) + ";" + std::to_string(c.g) + ";" + std::to_string(c.b) + "m";
    }
    return "\033[48;5;" + std::to_string(rgb_to_256(c)) + "m";
}

std::string Ui::paint(Rgb c, const std::string& s) const {
    if (!color_ || s.empty()) return s;
    return sgr(c, false) + s + "\033[0m";
}

std::string Ui::strong(Rgb c, const std::string& s) const {
    if (!color_ || s.empty()) return s;
    return sgr(c, true) + s + "\033[0m";
}

// --- badge -------------------------------------------------------------------------

// The badge in box characters, for terminals without colour.
const std::vector<std::string> badge_art = {
    "             ",
    "    ╭──★──╮  ",
    "  ╭─┴─────┴─╮",
    "  ╰┬───────┬╯",
    "   │═══════│ ",
    "   │═══════│ ",
    "   ╰───────╯ ",
};

std::vector<std::string> Ui::compose_mark(const std::vector<std::string>& mark,
                                          const std::vector<std::string>& right) const {
    const std::size_t width = mark.empty() ? 0 : visible_width(strip_ansi(mark[0]));
    const std::size_t n = std::max(mark.size(), right.size());
    std::vector<std::string> lines;
    for (std::size_t i = 0; i < n; ++i) {
        const std::string m = i < mark.size() ? mark[i] : std::string(width, ' ');
        lines.push_back(rtrim(" " + m + "   " + (i < right.size() ? right[i] : "")));
    }
    return lines;
}

std::pair<int, int> mark_layout(int rows) {
    const int top = std::max(0, (rows - 7) / 2);
    return {top, top + 4};
}

std::string strip_ansi(const std::string& s) {
    static const std::regex escape("\x1b\\[[0-9;?]*[A-Za-z]");
    return std::regex_replace(s, escape, "");
}

std::vector<std::string> Ui::mark_frame(int t, bool blank) const {
    if (blank) return std::vector<std::string>(logo_rows, std::string(logo_size, ' '));
    if (color_) return logo_frame(t);
    return badge_art;
}

namespace {

constexpr Rgb badge_glow{0xf1, 0xd5, 0x8f}; // the site's spec-number gold
constexpr Rgb star_glint{0xff, 0xf4, 0xcf};

// Frame at which a pixel first shows, spreading a layer over span frames.
int appears(int start, int span, int order) { return start + order * span / 256; }

// Clockwise from the top, and from the centre out to the edge of the field.
int badge_angle(int x, int y) {
    const double dx = x + 0.5 - logo_size / 2.0, dy = y + 0.5 - logo_size / 2.0;
    double a = std::atan2(dx, -dy) / (2 * M_PI);
    if (a < 0) a += 1;
    return static_cast<int>(std::min(255.0, a * 256));
}

int badge_radius(int x, int y) {
    const double dx = x + 0.5 - logo_size / 2.0, dy = y + 0.5 - logo_size / 2.0;
    const double r = std::hypot(dx, dy) / (logo_size / 2.0 * 56 / 62);
    return static_cast<int>(std::min(255.0, r * 255));
}

// Whether what lies beneath a not-yet-drawn pixel is already there: the ring
// under the field, the field under everything else.
bool under_shows(int layer, int x, int y, int t) {
    switch (layer) {
    case layer_ring: return false;
    case layer_disc: return t >= reveal_at(layer_ring, badge_angle(x, y));
    default: return t >= reveal_at(layer_disc, badge_radius(x, y));
    }
}

} // namespace

Rgb unpack(std::uint32_t v) {
    return Rgb{static_cast<std::uint8_t>(v >> 16), static_cast<std::uint8_t>(v >> 8), static_cast<std::uint8_t>(v)};
}

int reveal_at(int layer, int order) {
    switch (layer) {
    case layer_ring: return appears(t_ring, 6, order);
    case layer_disc: return appears(t_disc, 5, order);
    case layer_dial: return appears(t_dial, 5, order);
    case layer_body: return appears(t_body, 4, order);
    case layer_helmet: return t_helmet_down;
    case layer_strap: return appears(t_strap, 2, order);
    default: return t_star;
    }
}

// The olive of the badge's field: the most common disc pixel.
Rgb field_colour() {
    static const Rgb colour = [] {
        std::vector<std::pair<std::uint32_t, int>> counts;
        std::uint32_t best = 0;
        int best_n = 0;
        for (const auto& p : logo_pixels) {
            if (p.layer != layer_disc) continue;
            auto it = std::find_if(counts.begin(), counts.end(), [&](auto& e) { return e.first == p.color; });
            if (it == counts.end()) it = counts.insert(counts.end(), {p.color, 0});
            if (++it->second > best_n) best = p.color, best_n = it->second;
        }
        return unpack(best);
    }();
    return colour;
}

std::vector<std::vector<std::optional<Rgb>>> logo_canvas_at(int t) {
    std::vector<std::vector<std::optional<Rgb>>> canvas(logo_size, std::vector<std::optional<Rgb>>(logo_size));
    for (int y = 0; y < logo_size; ++y) {
        for (int x = 0; x < logo_size; ++x) {
            const LogoPixel& p = logo_pixels[y * logo_size + x];
            if (p.layer == layer_none) continue;
            const int at = reveal_at(p.layer, p.order);
            Rgb c{};
            if (t >= at) {
                c = unpack(p.color);
                if (p.layer == layer_star && t - at <= 1) c = star_glint;
                else if (t == t_flash && (p.layer == layer_ring || p.layer == layer_dial || p.layer == layer_star)) c = badge_glow;
                else if (p.layer == layer_ring && t == at) c = badge_glow; // the leading edge of the sweep
            } else if (p.layer > layer_body && p.under != 0 && t < t_body + 4) {
                // What lies under the helmet includes the cylinder, which is
                // not there yet: show the bare field instead.
                if (!under_shows(p.layer, x, y, t)) continue;
                c = field_colour();
            } else if (p.under != 0 && under_shows(p.layer, x, y, t)) {
                c = unpack(p.under);
            } else {
                continue;
            }
            canvas[y][x] = c;
        }
    }
    // The helmet drops in from above before it lands.
    if (t >= t_helmet && t < t_helmet_down) {
        const int off = (t_helmet_down - t) * 3;
        for (int y = off; y < logo_size; ++y) {
            for (int x = 0; x < logo_size; ++x) {
                const LogoPixel& p = logo_pixels[y * logo_size + x];
                if (p.layer == layer_helmet) canvas[y - off][x] = unpack(p.color);
            }
        }
    }
    return canvas;
}

std::string Ui::half_block(const std::optional<Rgb>& top, const std::optional<Rgb>& bottom) const {
    if (!top && !bottom) return " ";
    if (!bottom) return sgr(*top, false) + "▀\033[0m";
    if (!top) return sgr(*bottom, false) + "▄\033[0m";
    return sgr(*top, false) + sgr_bg(*bottom) + "▀\033[0m";
}

// The badge with half blocks: each cell shows a top pixel (foreground of ▀)
// and a bottom pixel (its background).
std::vector<std::string> Ui::logo_frame(int t) const {
    const auto canvas = logo_canvas_at(t);
    std::vector<std::string> rows(logo_rows);
    for (int r = 0; r < logo_rows; ++r) {
        for (int x = 0; x < logo_size; ++x) rows[r] += half_block(canvas[2 * r][x], canvas[2 * r + 1][x]);
    }
    return rows;
}

// --- real image ----------------------------------------------------------------------

std::string detect_image_protocol(bool color) {
    if (!color) return "";
    auto env = [](const char* name) {
        const char* v = std::getenv(name);
        return std::string(v ? v : "");
    };
    std::string forced = env("SOLDIERDB_IMAGES");
    std::transform(forced.begin(), forced.end(), forced.begin(), [](unsigned char ch) { return std::tolower(ch); });
    if (forced == "0" || forced == "off" || forced == "no" || forced == "false" || forced == "none") return "";
    if (forced == "iterm" || forced == "iterm2") return "iterm";
    if (forced == "kitty") return "kitty";
    if (!env("TMUX").empty() || env("TERM").rfind("screen", 0) == 0) return ""; // multiplexers need passthrough
    if (!env("KITTY_WINDOW_ID").empty() || env("TERM") == "xterm-kitty" || env("TERM_PROGRAM") == "ghostty") return "kitty";
    const auto program = env("TERM_PROGRAM");
    if (program == "iTerm.app" || program == "WezTerm") return "iterm";
    if (program == "vscode") {
        // VS Code only shows images with terminal.integrated.enableImages on;
        // it then reports sixel graphics (4) in its DA1 attributes.
        if (SOLDIERDB_ISATTY(stdin) != 0 && query_terminal().has_attr(4)) return "iterm";
    }
    return "";
}

std::string Ui::image_escape() const {
    const std::string png = logo_png;
    if (image_ == "iterm") {
        return "\033]1337;File=inline=1;width=" + std::to_string(logo_size) + ";height=" + std::to_string(logo_rows) +
               ";preserveAspectRatio=1:" + png + "\a";
    }
    if (image_ == "kitty") {
        std::string b;
        for (std::size_t i = 0; i < png.size(); i += 4096) {
            const auto chunk = png.substr(i, 4096);
            const int more = i + 4096 < png.size() ? 1 : 0;
            if (i == 0) {
                b += "\033_Ga=T,f=100,c=" + std::to_string(logo_size) + ",r=" + std::to_string(logo_rows) +
                     ",C=1,q=2,m=" + std::to_string(more) + ";" + chunk + "\033\\";
            } else {
                b += "\033_Gm=" + std::to_string(more) + ";" + chunk + "\033\\";
            }
        }
        return b;
    }
    return "";
}

// Draws the badge image into the mark slot of a banner whose first line is
// `up` lines above the cursor, then puts the cursor back.
void Ui::overlay_image(std::size_t up) const {
    if (image_.empty()) return;
    out_ << "\0337\033[" << up << "A\r\033[1C" << image_escape() << "\0338" << std::flush;
}

// --- text beside the badge -------------------------------------------------------------

std::string Ui::kicker_frame(int t) const {
    if (t < t_kicker) return "";
    return paint(pal.muted2, kicker);
}

// Letters lock left to right while the rest flicker through cipher glyphs,
// chosen by frame index so a frame always renders the same way.
std::string Ui::wordmark_frame(int t) const {
    if (t < t_wordmark) return "";
    const int len = static_cast<int>(std::char_traits<char>::length(wordmark));
    const int locked = (t - t_wordmark - 2) * 9 / 8;
    if (locked >= len) {
        std::string spaced;
        for (int i = 0; i < len; ++i) {
            if (i > 0) spaced += ' ';
            spaced += wordmark[i];
        }
        return strong(pal.gold, spaced);
    }
    static const auto glyphs = code_points("#%&@$*+=?/<>▓▒░");
    const int n = static_cast<int>(glyphs.size());
    auto mod = [n](int v) { return ((v % n) + n) % n; };
    std::string b;
    for (int i = 0; i < len; ++i) {
        if (i > 0) b += ' ';
        if (i < locked) b += strong(pal.gold, std::string(1, wordmark[i]));
        else if (i == locked) b += strong(pal.brass, glyphs[mod(t * 5 + i * 3)]);
        else b += paint(pal.muted2, glyphs[mod(t * 7 + i * 11)]);
    }
    return b;
}

// Types the tagline out behind a block cursor.
std::string Ui::tagline_frame(int t) const {
    const int typed = (t - t_tagline + 1) * 8;
    if (typed <= 0) return "";
    const std::string full = tagline;
    if (typed >= static_cast<int>(full.size())) return paint(pal.text2, full);
    return paint(pal.text2, full.substr(0, typed)) + paint(pal.brass, "▌");
}

// --- boot sequence ---------------------------------------------------------------

std::string display_path(const std::string& path) {
    std::error_code ec;
    std::string abs = std::filesystem::absolute(path, ec).lexically_normal().string();
    if (ec) return path;
    if (const char* home = std::getenv("HOME"); home && *home) {
        const std::string prefix = std::string(home) + "/";
        if (abs.rfind(prefix, 0) == 0) abs = "~" + abs.substr(prefix.size() - 1);
    }
    const auto cps = code_points(abs);
    if (cps.size() > 28) {
        std::string tail = "…";
        for (std::size_t k = cps.size() - 27; k < cps.size(); ++k) tail += cps[k];
        return tail;
    }
    return abs;
}

std::string Ui::check_line(const BootCheck& c, int i, int t) const {
    const int f = t - (t_checks + i * frames_per_check);
    const auto label = pad_right(c.label, 8);
    constexpr int bar_width = 6;
    if (f < 0) return "";
    if (f < frames_per_check - 1) {
        const int filled = (f + 1) * bar_width / (frames_per_check - 1);
        const auto bar = paint(pal.olive, repeat("▰", filled)) + paint(pal.rule, repeat("▱", bar_width - filled));
        return paint(pal.olive, spinner[t % spinner.size()]) + " " + paint(pal.text2, label) + bar +
               paint(pal.muted2, " arming");
    }
    return strong(pal.brass, "✓") + " " + paint(pal.text2, label) + paint(pal.muted, c.detail);
}

// The site's terminal footer; the lamp pulses on as it lands.
std::string Ui::status_strip(int stage) const {
    std::string lamp = strong(pal.brass, "● READY FOR DUTY");
    if (stage == 0) lamp = paint(pal.muted2, "○ ") + strong(pal.gold, "READY FOR DUTY");
    else if (stage == 1) lamp = strong(pal.gold, "◉ READY FOR DUTY");
    const auto sep = paint(pal.rule, "  ·  ");
    return "  " + lamp + sep + strong(pal.red, "CRASH-SAFE") + sep + paint(pal.muted2, "TX ATOMIC") + sep +
           paint(pal.muted2, "MODE EMBEDDED");
}

std::string Ui::hint_line() const {
    const auto sep = paint(pal.rule, "  ·  ");
    auto item = [&](const std::string& cmd, const std::string& what) {
        return paint(pal.olive, cmd) + " " + paint(pal.muted, what);
    };
    return "  " + item("\\help", "shortcuts") + sep + item("\\about", "identity") + sep + item("\\q", "dismiss");
}

std::vector<std::string> Ui::boot_frame(int t, const std::vector<BootCheck>& checks) const {
    const int n = static_cast<int>(checks.size());
    // With a real image the final frame leaves the slot empty; the image is
    // drawn over it once the frame is on screen.
    const auto mark = mark_frame(t, !image_.empty() && t >= last_frame(n));
    const auto [top, detail] = mark_layout(static_cast<int>(mark.size()));
    std::vector<std::string> right(std::max<std::size_t>(mark.size(), detail + checks.size()));
    right[top] = kicker_frame(t);
    right[top + 1] = wordmark_frame(t);
    right[top + 2] = tagline_frame(t);
    for (std::size_t i = 0; i < checks.size(); ++i) right[detail + i] = check_line(checks[i], static_cast<int>(i), t);
    auto lines = compose_mark(mark, right);
    if (t >= t_ready(n)) {
        lines.push_back("");
        lines.push_back(status_strip(t - t_ready(n)));
        if (t >= last_frame(n)) {
            lines.push_back(hint_line());
            lines.push_back("");
        }
    }
    return lines;
}

namespace {

// The terminal's height in lines, 0 if unknown.
int terminal_rows() {
#ifdef _WIN32
    return 0;
#else
    const int fd = ::open("/dev/tty", O_RDONLY);
    if (fd < 0) return 0;
    winsize ws{};
    const int rc = ::ioctl(fd, TIOCGWINSZ, &ws);
    ::close(fd);
    return rc == 0 ? ws.ws_row : 0;
#endif
}

// Turns the real image off while a block does not fit: the image is drawn by
// moving the cursor back up to the block's first line. Restores on scope exit.
class FitTo {
public:
    FitTo(std::string& image, bool fits) : image_(image), saved_(image) {
        if (!fits) image_.clear();
    }
    ~FitTo() { image_ = saved_; }
    FitTo(const FitTo&) = delete;
    FitTo& operator=(const FitTo&) = delete;

private:
    std::string& image_;
    std::string saved_;
};

} // namespace

int Ui::term_rows() const {
    if (rows_ == 0) {
        rows_ = terminal_rows();
        if (rows_ == 0) rows_ = -1;
    }
    return rows_;
}

bool Ui::fits(std::size_t height) const {
    const int rows = term_rows();
    return rows < 0 || static_cast<int>(height) + 1 < rows;
}

void Ui::show_banner(soldierdb::Database& db, const std::string& path) const {
    if (!fancy_) {
        out_ << "SoldierDB. " << tagline << "\n"
             << "Type \\help for shortcuts, \\about for identity, \\q to quit.\n";
        return;
    }

    std::size_t tables = 0;
    try {
        tables = db.exec("SHOW TABLES;").rows().size();
    } catch (const soldierdb::Error&) {
    }
    const std::vector<BootCheck> checks = {
        {"pager", display_path(path)},
        {"b+tree", "copy-on-write · atomic commit"},
        {"sql", std::to_string(tables) + (tables == 1 ? " table" : " tables") + " in catalog"},
    };

    out_ << '\n';
    // Redrawing in place only works while the whole frame is on screen: a
    // terminal cannot move the cursor above its top row, so a taller frame
    // would leave torn copies in the scrollback. Print it once instead.
    const std::size_t height = boot_frame(settled, checks).size();
    const bool fit = fits(height);
    FitTo guard(image_, fit);
    if (!animate_ || !fit) {
        const auto lines = boot_frame(settled, checks);
        for (const auto& line : lines) out_ << line << '\n';
        overlay_image(lines.size());
        return;
    }

    auto previous = std::signal(SIGINT, restore_cursor_and_exit);
    out_ << "\033[?25l";
    FrameWriter fw{out_};
    const int last = last_frame(static_cast<int>(checks.size()));
    for (int t = 0; t <= last; ++t) {
        fw.draw(boot_frame(t, checks));
        std::this_thread::sleep_for(frame_duration);
    }
    // The pixel badge snaps into focus as the real image.
    overlay_image(fw.height);
    out_ << "\033[?25h" << std::flush;
    std::signal(SIGINT, previous);
}

void Ui::about() const {
    if (!fancy_) {
        out_ << "SoldierDB, field manual FM-DB. " << tagline << "\n"
             << "A relational database built from scratch in Go, served to Rust and C++ through a stable C ABI.\n";
        return;
    }
    static const std::array<std::pair<const char*, const char*>, 6> field_manual = {{
        {"FM 1-01", "Crash-safe page store"},
        {"FM 1-02", "Copy-on-write B+tree"},
        {"FM 1-03", "Atomic transactions"},
        {"FM 1-04", "A real SQL front end"},
        {"FM 1-05", "Vector search"},
        {"FM 1-06", "One engine, three languages"},
    }};
    const auto [ltop, ldetail] = mark_layout(logo_rows);
    (void)ltop;
    FitTo guard(image_, fits(std::max<std::size_t>(logo_rows, ldetail + field_manual.size())));
    const auto mark = mark_frame(settled, !image_.empty());
    const auto [top, detail] = mark_layout(static_cast<int>(mark.size()));
    std::vector<std::string> right(std::max<std::size_t>(mark.size(), detail + field_manual.size()));
    right[top] = kicker_frame(settled);
    right[top + 1] = wordmark_frame(settled);
    right[top + 2] = tagline_frame(settled);
    for (std::size_t i = 0; i < field_manual.size(); ++i) {
        right[detail + i] = paint(pal.olive, field_manual[i].first) + "  " + paint(pal.text2, field_manual[i].second);
    }
    const auto lines = compose_mark(mark, right);
    out_ << '\n';
    for (const auto& line : lines) out_ << line << '\n';
    overlay_image(lines.size());
    out_ << '\n'
         << "  " << paint(pal.text2, "A relational database built from scratch in Go, served to Rust and C++") << '\n'
         << "  " << paint(pal.text2, "through a stable C ABI. ") << paint(pal.muted, "Built page by page.") << '\n'
         << '\n';
}

// --- prompt and messages ------------------------------------------------------------

std::string Ui::prompt(bool in_tx, bool continuation) const {
    const std::string name = "soldierdb", tx = in_tx ? ":tx" : "", mark = ">";
    if (continuation) {
        const auto width = visible_width(name + tx + mark);
        return std::string(width - 4, ' ') + paint(pal.muted2, "...>") + " ";
    }
    return strong(pal.brass, name) + strong(pal.olive, tx) + strong(pal.brass, mark) + " ";
}

void Ui::note(const std::string& glyph, Rgb c, const std::string& message) const {
    if (!fancy_) {
        out_ << message << '\n';
        return;
    }
    out_ << strong(c, glyph) << " " << paint(pal.muted, message) << '\n';
}

void Ui::error(const std::string& message) const {
    if (SOLDIERDB_ISATTY(stderr) == 0 || !color_) {
        std::cerr << "error: " << message << '\n';
        return;
    }
    std::cerr << strong(pal.red, "✗ error") << " " << paint(pal.text2, message) << '\n';
}

void Ui::message(const soldierdb::Result& result, Duration elapsed) const {
    std::string glyph = "✓", body = result.message();
    Rgb c = pal.brass;
    if (body == "BEGIN") {
        glyph = "◆", c = pal.olive, body = "BEGIN · transaction open, COMMIT or ROLLBACK to close";
    } else if (body == "COMMIT") {
        body = "COMMIT · transaction committed";
    } else if (body == "ROLLBACK") {
        glyph = "↺", c = pal.olive, body = "ROLLBACK · changes discarded";
    }
    out_ << strong(c, glyph) << " " << paint(pal.text2, body) << paint(pal.muted2, " · " + format_elapsed(elapsed)) << '\n';
}

void Ui::print_result(const soldierdb::Result& result, Duration elapsed) const {
    if (fancy_) {
        if (!result.columns().empty()) table(result, elapsed);
        else if (!result.message().empty()) message(result, elapsed);
        return;
    }
    // Script-friendly format used when stdout is not a terminal.
    if (result.columns().empty()) {
        if (!result.message().empty()) out_ << result.message() << '\n';
        return;
    }
    for (std::size_t i = 0; i < result.columns().size(); ++i) {
        if (i) out_ << "\t";
        out_ << result.columns()[i];
    }
    out_ << '\n';
    for (const auto& row : result.rows()) {
        for (std::size_t i = 0; i < row.size(); ++i) {
            if (i) out_ << "\t";
            out_ << row[i].to_string();
        }
        out_ << '\n';
    }
    out_ << "(" << result.rows().size() << (result.rows().size() == 1 ? " row)\n" : " rows)\n");
}

// --- result tables -----------------------------------------------------------------

void Ui::table(const soldierdb::Result& result, Duration elapsed) const {
    const auto& columns = result.columns();
    std::vector<std::size_t> widths;
    for (const auto& col : columns) widths.push_back(visible_width(col));
    std::vector<std::vector<std::string>> cells;
    for (const auto& row : result.rows()) {
        std::vector<std::string> rendered;
        for (std::size_t i = 0; i < row.size(); ++i) {
            auto s = sanitize_cell(row[i].to_string());
            if (i < widths.size()) widths[i] = std::max(widths[i], visible_width(s));
            rendered.push_back(std::move(s));
        }
        cells.push_back(std::move(rendered));
    }

    auto ruler = [&](const std::string& left, const std::string& mid, const std::string& right) {
        std::string s = left;
        for (std::size_t i = 0; i < widths.size(); ++i) {
            if (i) s += mid;
            s += repeat("─", widths[i] + 2);
        }
        return paint(pal.rule, s + right);
    };
    const auto bar = paint(pal.rule, "│");

    std::string b = ruler("┌", "┬", "┐") + "\n" + bar;
    for (std::size_t i = 0; i < columns.size(); ++i) {
        b += " " + strong(pal.brass, pad_right(columns[i], widths[i])) + " " + bar;
    }
    b += "\n" + ruler("├", "┼", "┤") + "\n";
    const auto& rows = result.rows();
    for (std::size_t r = 0; r < rows.size(); ++r) {
        b += bar;
        for (std::size_t i = 0; i < columns.size(); ++i) {
            std::string s;
            Rgb c = pal.text;
            bool right = false;
            if (i < rows[r].size()) {
                s = cells[r][i];
                c = value_color(rows[r][i]);
                right = is_numeric(rows[r][i]);
            }
            s = right ? pad_left(s, widths[i]) : pad_right(s, widths[i]);
            b += " " + paint(c, s) + " " + bar;
        }
        b += "\n";
    }
    b += ruler("└", "┴", "┘") + "\n";
    b += paint(pal.muted2, std::to_string(rows.size()) + " " + row_noun(rows.size()) + " · " + format_elapsed(elapsed)) + "\n";
    out_ << b;
}

// --- help and SQL highlighting --------------------------------------------------------

std::string Ui::highlight_sql(const std::string& sql) const {
    if (!color_) return sql;
    std::string b;
    auto is_word = [](unsigned char c) { return std::isalnum(c) || c == '_' || c >= 0x80; };
    for (std::size_t i = 0; i < sql.size();) {
        const auto c = static_cast<unsigned char>(sql[i]);
        if (c == '-' && i + 1 < sql.size() && sql[i + 1] == '-') {
            b += paint(pal.comment, sql.substr(i));
            i = sql.size();
        } else if (c == '\'') {
            std::size_t j = i + 1;
            while (j < sql.size() && sql[j] != '\'') ++j;
            j = std::min(j + 1, sql.size());
            b += paint(pal.string_col, sql.substr(i, j - i));
            i = j;
        } else if (std::isdigit(c)) {
            std::size_t j = i;
            while (j < sql.size() && (std::isdigit(static_cast<unsigned char>(sql[j])) || sql[j] == '.')) ++j;
            b += paint(pal.red, sql.substr(i, j - i));
            i = j;
        } else if (std::isalpha(c) || c == '_' || c >= 0x80) {
            std::size_t j = i;
            while (j < sql.size() && is_word(static_cast<unsigned char>(sql[j]))) ++j;
            const auto word = sql.substr(i, j - i);
            const auto up = upper(word);
            if (sql_types.count(up)) b += paint(pal.olive, word);
            else if (sql_keywords.count(up)) b += paint(pal.brass, word);
            else if (up == "TRUE" || up == "FALSE") b += paint(pal.bool_col, word);
            else b += paint(pal.text, word);
            i = j;
        } else {
            b += paint(pal.muted, std::string(1, sql[i]));
            ++i;
        }
    }
    return b;
}

void Ui::help() const {
    if (!fancy_) {
        out_ << "SoldierDB shell commands:\n";
        for (const auto& [cmd, what] : shortcuts) out_ << "  " << pad_right(cmd, 17) << " " << what << '\n';
        out_ << "\nSQL statements end with a semicolon.\n";
        return;
    }
    const std::array<const char*, 6> examples = {
        "CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT NOT NULL, age INTEGER);",
        "INSERT INTO users VALUES (1, 'Ada', 36);",
        "SELECT name, age FROM users WHERE age > 30 ORDER BY age DESC;",
        "BEGIN; ... COMMIT; / ROLLBACK;",
        "SHOW TABLES;",
        "DESCRIBE users;",
    };
    out_ << '\n' << "  " << strong(pal.muted2, "SHORTCUTS") << '\n';
    for (const auto& [cmd, what] : shortcuts) out_ << "  " << paint(pal.olive, pad_right(cmd, 18)) << paint(pal.text2, what) << '\n';
    out_ << '\n' << "  " << strong(pal.muted2, "SQL") << paint(pal.muted2, "  statements end with a semicolon") << '\n';
    for (const char* ex : examples) out_ << "  " << highlight_sql(ex) << '\n';
    out_ << '\n';
}

void Ui::vector_example() const {
    const std::array<const char*, 2> lines = {
        "CREATE TABLE docs (id INTEGER PRIMARY KEY, embedding VECTOR(3));",
        "SELECT id FROM docs ORDER BY cosine_distance(embedding, VECTOR(1, 0, 0)) LIMIT 10;",
    };
    if (!fancy_) {
        out_ << "Vector search example:\n";
        for (const char* l : lines) out_ << "  " << l << '\n';
        return;
    }
    out_ << "  " << strong(pal.muted2, "VECTOR SEARCH") << '\n';
    for (const char* l : lines) out_ << "  " << highlight_sql(l) << '\n';
}

void Ui::farewell(const std::string& path) const {
    if (!fancy_) return;
    out_ << paint(pal.muted2, "■ session closed · " + basename(path) + " stood down") << '\n';
}

} // namespace soldierdb_ui
