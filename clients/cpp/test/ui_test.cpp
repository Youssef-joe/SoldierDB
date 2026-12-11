#include "soldierdb.hpp"
#include "ui.hpp"
#include "logo_gen.hpp"

#include <cctype>
#include <cstdlib>
#include <cmath>
#include <vector>
#include <cstdint>
#include <cstdio>
#include <utility>
#include <iostream>
#include <sstream>
#include <string>

namespace {

int failures = 0;

void check(bool ok, const std::string& what) {
    if (!ok) {
        std::cerr << "FAIL: " << what << '\n';
        ++failures;
    }
}

} // namespace

int main() {
    using namespace soldierdb_ui;

    check(rgb_to_256({0, 0, 0}) == 16, "black -> 16");
    check(rgb_to_256({255, 255, 255}) == 231, "white -> 231");
    check(rgb_to_256({0x80, 0x80, 0x80}) == 244, "#808080 -> 244");
    check(rgb_to_256(dark_palette.brass) == 179, "brass -> 179");

    // OSC 11 parsing (mirrors TestParseOSC11).
    {
        auto white = parse_osc11("\033]11;rgb:ffff/ffff/ffff\033\\\033[?62;22c");
        check(white && white->r == 255 && white->g == 255 && white->b == 255, "osc11 16-bit white");
        auto grey = parse_osc11("\033]11;rgb:1e1e/1e1e/1e1e\007");
        check(grey && grey->r == 0x1e && grey->g == 0x1e && grey->b == 0x1e, "osc11 16-bit grey");
        auto paper = parse_osc11("\033]11;rgb:f9/f0/cb\007");
        check(paper && paper->r == 0xf9 && paper->g == 0xf0 && paper->b == 0xcb, "osc11 8-bit paper");
        check(!parse_osc11("\033[?62;22c"), "osc11 absent");
        check(da1_done("\033]11;rgb:0/0/0\007\033[?1;2c"), "da1 terminator found");
        check(!da1_done("\033]11;rgb:0/0/0\007"), "da1 terminator absent");
        check(parse_da1("\033]11;rgb:0/0/0\007\033[?62;4;22c") == std::vector<int>{62, 4, 22}, "da1 attributes");
        check(parse_da1("\033]11;rgb:0/0/0\007").empty(), "no da1 attributes");
    }

    // COLORFGBG (mirrors TestThemeFromColorFGBG).
    {
        const std::pair<const char*, const char*> cases[] = {
            {"0;15", "light"}, {"15;0", "dark"}, {"0;default;7", "light"}, {"7;8", "dark"}};
        for (const auto& [in, want] : cases) {
            const auto got = theme_from_colorfgbg(in);
            check(got && *got == want, std::string("colorfgbg ") + in);
        }
        check(!theme_from_colorfgbg(""), "empty COLORFGBG decides nothing");
    }

    // Light palette legibility on --paper (mirrors TestLightPaletteContrast).
    {
        const Rgb paper{0xec, 0xe2, 0xc6}; // --paper on the landing page
        auto rel = [](Rgb c) {
            auto ch = [](std::uint8_t v) {
                const double x = v / 255.0;
                return x <= 0.03928 ? x / 12.92 : std::pow((x + 0.055) / 1.055, 2.4);
            };
            return 0.2126 * ch(c.r) + 0.7152 * ch(c.g) + 0.0722 * ch(c.b);
        };
        auto contrast = [&](Rgb a, Rgb b) {
            double la = rel(a), lb = rel(b);
            if (la < lb) std::swap(la, lb);
            return (la + 0.05) / (lb + 0.05);
        };
        const auto& p = light_palette;
        const std::pair<const char*, Rgb> colours[] = {
            {"brass", p.brass}, {"gold", p.gold}, {"olive", p.olive}, {"red", p.red},
            {"text", p.text}, {"text2", p.text2}, {"muted", p.muted}, {"muted2", p.muted2},
            {"string", p.string_col}, {"bool", p.bool_col}};
        for (const auto& [name, c] : colours) {
            check(contrast(c, paper) >= 3.0, std::string("light ") + name + " contrast >= 3");
        }
    }

    // Typeahead survives the terminal query (mirrors TestTerminalReplyKeepsTypeahead).
    {
        const std::string raw = "SEL\033]11;rgb:ffff/ffff/ffff\033\\ECT 1;\n\033[?62;22c\\q\n";
        check(strip_terminal_replies(raw) == "SELECT 1;\n\\q\n", "typeahead kept: " + strip_terminal_replies(raw));
    }

    const std::string path = "soldierdb-cpp-ui-test.db";
    std::remove(path.c_str());
    {
        auto db = soldierdb::Database::open(path);
        db.exec("CREATE TABLE ops (id INTEGER PRIMARY KEY, callsign TEXT)");
        db.exec("INSERT INTO ops VALUES (1, 'Atlas'), (12, NULL)");
        const auto result = db.exec("SELECT id, callsign FROM ops ORDER BY id");

        std::ostringstream out;
        Ui ui(out, true, false, false, false);
        ui.table(result, {});
        const std::string want =
            "┌────┬──────────┐\n"
            "│ id │ callsign │\n"
            "├────┼──────────┤\n"
            "│  1 │ Atlas    │\n"
            "│ 12 │ NULL     │\n"
            "└────┴──────────┘\n"
            "2 rows · 0.00 ms\n";
        check(out.str() == want, "table alignment:\n" + out.str());

        std::ostringstream plain;
        Ui colorless(plain, true, false, false, false);
        colorless.help();
        colorless.about();
        colorless.vector_example();
        check(plain.str().find('\033') == std::string::npos, "colourless output has no escapes");

        const std::string sql = "SELECT 'it''s', 42 FROM t -- note";
        check(colorless.highlight_sql(sql) == sql, "highlight_sql is identity without colour");
        for (bool tx : {false, true}) {
            check(visible_width(colorless.prompt(tx, false)) == visible_width(colorless.prompt(tx, true)),
                  "continuation prompt aligns");
        }
    }
    std::remove(path.c_str());

    // Boot frames fit and settle (mirrors TestBootFramesFitAndSettle).
    {
        const std::vector<BootCheck> checks = {
            {"pager", "…/a/rather/long/soldierdb.db"},
            {"b+tree", "copy-on-write · atomic commit"},
            {"sql", "3 tables in catalog"},
        };
        auto strip = [](const std::string& s) {
            std::string out;
            for (std::size_t i = 0; i < s.size(); ++i) {
                if (s[i] == '\033' && i + 1 < s.size() && s[i + 1] == '[') {
                    i += 2;
                    while (i < s.size() && !std::isalpha(static_cast<unsigned char>(s[i]))) ++i;
                    continue;
                }
                out += s[i];
            }
            return out;
        };
        for (bool color : {false, true}) {
            std::ostringstream sink;
            Ui u(sink, true, color, true, false);
            const int last = last_frame(static_cast<int>(checks.size()));
            for (int f = 0; f <= last; ++f) {
                for (const auto& line : u.boot_frame(f, checks)) {
                    check(visible_width(strip(line)) <= 80, "frame " + std::to_string(f) + " fits 80 cols: " + strip(line));
                }
            }
            check(u.boot_frame(last, checks) == u.boot_frame(settled, checks),
                  std::string("last animated frame equals settled banner, color=") + (color ? "on" : "off"));
        }
    }

    // Without colour the badge is box characters (mirrors TestBadgeArtWithoutColor).
    {
        std::ostringstream sink;
        Ui u(sink, true, false, false, false);
        const auto got = u.mark_frame(settled, false);
        check(got == badge_art, "colourless mark is badge_art");
        for (const auto& row : badge_art) check(visible_width(row) == 13, "badge_art row is 13 wide: " + row);
    }

    // The pixel badge settles to the generated logo (mirrors TestLogoSettlesToTheMark).
    {
        const auto final_canvas = logo_canvas_at(settled);
        const auto early = logo_canvas_at(t_ring);
        bool ok = true;
        auto same = [](const std::optional<Rgb>& a, Rgb b) { return a && a->r == b.r && a->g == b.g && a->b == b.b; };
        for (int y = 0; y < logo_size && ok; ++y) {
            for (int x = 0; x < logo_size && ok; ++x) {
                const LogoPixel& p = logo_pixels[y * logo_size + x];
                const auto& got = final_canvas[y][x];
                const std::string where = std::to_string(x) + "," + std::to_string(y);
                if (p.layer == layer_none) {
                    ok = !got.has_value();
                    check(ok, "pixel " + where + " should be transparent");
                    continue;
                }
                ok = same(got, unpack(p.color));
                check(ok, "pixel " + where + " settles to its logo colour");
                // On frame 0 only the start of the ring sweep shows; anything
                // else shows at most the ring beneath it.
                const auto& e = early[y][x];
                if (ok && p.layer != layer_ring && e) {
                    ok = p.under != 0 && same(e, unpack(p.under));
                    check(ok, "pixel " + where + " hidden on frame 0");
                }
            }
        }
    }

    // Image escapes (mirrors TestImageEscape).
    {
        std::ostringstream sink;
        const std::string png = logo_png;
        const auto iterm = Ui(sink, true, true, true, false, "iterm").image_escape();
        check(iterm.rfind("\033]1337;File=inline=1;", 0) == 0 && iterm.back() == '\a', "iterm escape");
        const auto kitty = Ui(sink, true, true, true, false, "kitty").image_escape();
        const std::string tail = "m=0;" + png.substr(png.size() / 4096 * 4096) + "\033\\";
        check(kitty.rfind("\033_Ga=T,f=100,", 0) == 0 &&
                  kitty.size() >= tail.size() && kitty.compare(kitty.size() - tail.size(), tail.size(), tail) == 0,
              "kitty escape");
        check(Ui(sink, true, true, true, false).image_escape().empty(), "no protocol draws nothing");
    }

    // SOLDIERDB_IMAGES overrides the guess (mirrors TestImageProtocolOverride).
    {
        const std::pair<const char*, const char*> cases[] = {{"off", ""}, {"iterm", "iterm"}, {"kitty", "kitty"}};
        for (const auto& [env, want] : cases) {
            ::setenv("SOLDIERDB_IMAGES", env, 1);
            check(detect_image_protocol(true) == want, std::string("SOLDIERDB_IMAGES=") + env);
        }
        ::setenv("SOLDIERDB_IMAGES", "kitty", 1);
        check(detect_image_protocol(false).empty(), "no colour means no image");
        ::unsetenv("SOLDIERDB_IMAGES");
    }

    // With an image the settled frame keeps the slot blank (mirrors TestBlankMarkKeepsTheSlot).
    {
        std::ostringstream sink;
        Ui u(sink, true, true, true, false, "iterm");
        const std::vector<BootCheck> checks = {{"pager", "x.db"}};
        std::string settled_text, flash_text;
        for (const auto& l : u.boot_frame(settled, checks)) settled_text += l;
        for (const auto& l : u.boot_frame(t_flash, checks)) flash_text += l;
        check(settled_text.find("▀") == std::string::npos && settled_text.find("▄") == std::string::npos,
              "settled frame with an image draws no pixels");
        check(flash_text.find("▀") != std::string::npos, "the animation still draws the pixel badge");
    }

    // A terminal too short for the card gets the pixel badge, not the image
    // (mirrors TestShortTerminalSkipsAnimationAndImage).
    {
        std::ostringstream out;
        Ui u(out, true, true, true, true, "iterm");
        u.set_rows(12);
        u.about();
        check(out.str().find("]1337;") == std::string::npos, "no image in a short terminal");
        check(out.str().find("▀") != std::string::npos, "pixel badge stands in for the image");
        check(u.image() == "iterm", "image setting restored");

        out.str("");
        u.set_rows(60);
        u.about();
        check(out.str().find("]1337;") != std::string::npos, "a tall terminal gets the image");
    }

    if (failures == 0) std::cout << "ui tests passed\n";
    return failures == 0 ? 0 : 1;
}
