// Field-terminal visuals for the SoldierDB C++ shell. Mirrors
// cmd/soldierdb/ui.go: the palette, badge and copy come from the landing page
// (site/index.html, site/logo.svg).
#pragma once

#include "soldierdb.hpp"

#include <algorithm>
#include <chrono>
#include <cstdint>
#include <optional>
#include <ostream>
#include <string>
#include <utility>
#include <vector>

namespace soldierdb_ui {

struct Rgb {
    std::uint8_t r, g, b;
};

// The shell's colour set, from the landing page: brass and olive on field
// paper, with the site's dark variant for dark terminals. Brass for the prompt,
// headers, keywords and checks; gold for the wordmark; olive for types,
// commands and the transaction tag; red, the stamp colour, for numbers and errors.
struct Palette {
    Rgb brass, gold, olive, red;
    Rgb text, text2, muted, muted2;
    Rgb rule, string_col, bool_col, comment;
};

extern const Palette dark_palette;
extern const Palette light_palette;

// The active palette.
extern Palette pal;

// Closest xterm-256 colour, for terminals without 24-bit colour.
int rgb_to_256(Rgb c);

// Number of terminal cells used by a UTF-8 string without escapes.
std::size_t visible_width(const std::string& s);

// Relative luminance in [0, 1] (Rec. 709 weights, no gamma).
double luminance(Rgb c);

// Reads the "fg;bg" COLORFGBG convention: "light", "dark", or nullopt.
std::optional<std::string> theme_from_colorfgbg(const std::string& value);

// Extracts the colour from an OSC 11 reply ("ESC ] 11 ; rgb:RRRR/GGGG/BBBB").
std::optional<Rgb> parse_osc11(const std::string& reply);

// Reports whether a DA1 reply (ESC [ ? ... c) has arrived.
bool da1_done(const std::string& reply);

// Removes OSC 11 and DA1 answers from raw tty input, leaving typed keys.
std::string strip_terminal_replies(const std::string& raw);

// Keystrokes that arrived while the terminal was being queried; the REPL
// reads them before std::cin so nothing typed is lost.
std::string& typeahead();

// What the terminal reported about itself (OSC 11 and DA1), queried once.
struct TerminalInfo {
    std::optional<Rgb> bg;
    std::vector<int> attrs; // DA1 attributes, e.g. 4 for sixel graphics
    bool queried = false;
    bool has_attr(int a) const { return std::find(attrs.begin(), attrs.end(), a) != attrs.end(); }
};
const TerminalInfo& query_terminal();

// Attributes from a DA1 reply "ESC [ ? 62 ; 4 ; 22 c".
std::vector<int> parse_da1(const std::string& reply);

// SOLDIERDB_THEME, then COLORFGBG, then an OSC 11 query; "light" or "dark".
std::string detect_theme();

using Duration = std::chrono::steady_clock::duration;

// One subsystem line in the boot readout.
struct BootCheck {
    std::string label;
    std::string detail;
};

// Boot timeline, in frames (mirrors cmd/soldierdb/ui.go). Every frame is a
// pure function of its index; `settled` means "long after".
constexpr int t_ring = 0;         // the gold ring sweeps round, like a seal being pressed
constexpr int t_disc = 3;         // the olive field spreads from the centre
constexpr int t_dial = 6;         // the dashed dial ticks round
constexpr int t_kicker = 6;       // "Field manual" line appears
constexpr int t_body = 9;         // the database cylinder fills from the bottom
constexpr int t_wordmark = 9;     // wordmark starts decoding
constexpr int t_helmet = 13;      // the helmet drops onto the cylinder...
constexpr int t_helmet_down = 16; // ...and lands
constexpr int t_strap = 16;       // the chin strap buckles
constexpr int t_tagline = 17;     // tagline types out
constexpr int t_star = 18;        // the rank star is awarded
constexpr int t_flash = 21;       // the badge catches the light
constexpr int t_checks = 22;      // systems check, frames_per_check each
constexpr int frames_per_check = 5;
constexpr int settled = 1 << 20;
constexpr int t_ready(int checks) { return t_checks + checks * frames_per_check; }
constexpr int last_frame(int checks) { return t_ready(checks) + 2; }

// Shortens a database path for the banner: home becomes ~, capped at 28 cols.
std::string display_path(const std::string& path);

// Badge layers, matching scripts/genlogo.py.
constexpr int layer_none = 0;
constexpr int layer_ring = 1;
constexpr int layer_disc = 2;
constexpr int layer_dial = 3;
constexpr int layer_body = 4;
constexpr int layer_helmet = 5;
constexpr int layer_strap = 6;
constexpr int layer_star = 7;
constexpr int logo_rows = 13; // logo_size / 2: two pixel rows per terminal row

// The badge in box characters, for terminals without colour (13 columns wide).
extern const std::vector<std::string> badge_art;

Rgb unpack(std::uint32_t v);
// Frame at which a pixel of the given layer is drawn.
int reveal_at(int layer, int order);
// The olive of the badge's field.
Rgb field_colour();

// Every visible pixel of the badge at frame t (logo_size square); nullopt is
// transparent.
std::vector<std::vector<std::optional<Rgb>>> logo_canvas_at(int t);

// Rows for the kicker line (wordmark and tagline follow it) and the first
// detail line, centring the text on the mark.
std::pair<int, int> mark_layout(int rows);

// Removes SGR and cursor escapes.
std::string strip_ansi(const std::string& s);

// How to draw the badge as a real image: "iterm" (iTerm2, WezTerm, VS Code with
// images enabled), "kitty" (kitty, Ghostty) or "" for none.
// SOLDIERDB_IMAGES=off|iterm|kitty overrides the guess.
std::string detect_image_protocol(bool color);

class Ui {
public:
    Ui(std::ostream& out, bool fancy, bool color, bool true_color, bool animate, std::string image = "")
        : out_(out), fancy_(fancy), color_(color), true_color_(true_color), animate_(animate),
          image_(std::move(image)) {}

    // Detects terminal capabilities for std::cout.
    static Ui detect();

    bool fancy() const noexcept { return fancy_; }
    bool color() const noexcept { return color_; }
    const std::string& image() const noexcept { return image_; }
    // The terminal height in lines; looked up on first use, or set here (tests).
    void set_rows(int rows) noexcept { rows_ = rows; }

    // Selects the palette: "dark", "light", or "auto" to detect the terminal
    // background. Returns the theme in effect.
    std::string set_theme(const std::string& mode);

    std::string paint(Rgb c, const std::string& s) const;
    std::string strong(Rgb c, const std::string& s) const;

    void show_banner(soldierdb::Database& db, const std::string& path) const;
    void about() const;
    void help() const;
    void vector_example() const;
    void farewell(const std::string& path) const;

    std::string prompt(bool in_tx, bool continuation) const;
    void note(const std::string& glyph, Rgb c, const std::string& text) const;
    void error(const std::string& message) const;
    void print_result(const soldierdb::Result& result, Duration elapsed) const;
    void table(const soldierdb::Result& result, Duration elapsed) const;
    std::string highlight_sql(const std::string& sql) const;

    // The pixel badge at frame t, drawn with half blocks.
    std::vector<std::string> logo_frame(int t) const;
    // The badge at frame t: pixels with colour, box characters without. With
    // blank set, the slot is left empty for a real image to be drawn over it.
    std::vector<std::string> mark_frame(int t, bool blank) const;
    // The badge PNG over a logo_size x logo_rows cell box at the cursor.
    std::string image_escape() const;
    // The whole banner at frame t.
    std::vector<std::string> boot_frame(int t, const std::vector<BootCheck>& checks) const;

private:
    std::string sgr(Rgb c, bool bold) const;
    std::string sgr_bg(Rgb c) const;
    std::string half_block(const std::optional<Rgb>& top, const std::optional<Rgb>& bottom) const;
    std::vector<std::string> compose_mark(const std::vector<std::string>& mark,
                                          const std::vector<std::string>& right) const;
    void overlay_image(std::size_t up) const;
    int term_rows() const;
    // Whether a block of height lines, plus the prompt under it, fits on screen.
    bool fits(std::size_t height) const;
    std::string kicker_frame(int t) const;
    std::string wordmark_frame(int t) const;
    std::string tagline_frame(int t) const;
    std::string check_line(const BootCheck& c, int i, int t) const;
    std::string status_strip(int stage) const;
    std::string hint_line() const;
    void message(const soldierdb::Result& result, Duration elapsed) const;

    std::ostream& out_;
    bool fancy_;
    bool color_;
    bool true_color_;
    bool animate_;
    // Mutable: a banner taller than the terminal turns the image off for itself.
    mutable std::string image_;
    mutable int rows_ = 0; // 0 not yet looked up, -1 unknown
    std::string theme_ = "dark";
};

} // namespace soldierdb_ui
