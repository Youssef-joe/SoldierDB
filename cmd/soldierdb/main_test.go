package main

import (
	"bytes"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Youssef-joe/SoldierDB/engine/sql"
)

func TestCompleteStatement(t *testing.T) {
	cases := []struct {
		input string
		want  bool
	}{
		{"SELECT 1", false},
		{"SELECT 1;", true},
		{"SELECT ';'", false},
		{"SELECT ';';", true},
		{"SELECT 'it''s;';", true},
		{"SELECT \"a;b\"", false},
		{"SELECT \"a;b\";", true},
		{"-- a comment; still a comment\nSELECT 1", false},
		{"-- a comment; still a comment\nSELECT 1;", true},
		{"SELECT 1 /* ; */", false},
		{"SELECT 1 /* ; */;", true},
		{"", false},
	}
	for _, tc := range cases {
		if got := completeStatement(tc.input); got != tc.want {
			t.Errorf("completeStatement(%q) = %v, want %v", tc.input, got, tc.want)
		}
	}
}

func TestRGBTo256(t *testing.T) {
	cases := []struct {
		in   rgb
		want int
	}{
		{rgb{0, 0, 0}, 16},
		{rgb{255, 255, 255}, 231},
		{rgb{0x80, 0x80, 0x80}, 244},
		{rgb{0xd2, 0xa2, 0x4c}, 179},
	}
	for _, tc := range cases {
		if got := rgbTo256(tc.in); got != tc.want {
			t.Errorf("rgbTo256(%v) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestTableAlignsColumns(t *testing.T) {
	var out bytes.Buffer
	u := &termUI{out: &out, fancy: true}
	u.table(&sql.Result{
		Columns: []string{"id", "callsign"},
		Rows: [][]sql.Value{
			{sql.IntValue(1), sql.TextValue("Atlas")},
			{sql.IntValue(12), sql.NullValue()},
		},
	}, 0)
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	want := []string{
		"┌────┬──────────┐",
		"│ id │ callsign │",
		"├────┼──────────┤",
		"│  1 │ Atlas    │",
		"│ 12 │ NULL     │",
		"└────┴──────────┘",
		"2 rows · 0.00 ms",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("table output:\n%s\nwant:\n%s", out.String(), strings.Join(want, "\n"))
	}
}

func TestNoEscapesWithoutColor(t *testing.T) {
	var out bytes.Buffer
	u := &termUI{out: &out, fancy: true}
	u.help()
	u.about()
	u.vectorExample()
	if strings.Contains(out.String(), "\033") {
		t.Fatalf("colourless output contains escape codes:\n%q", out.String())
	}
	sqlText := "SELECT 'it''s', 42 FROM t -- note"
	if got := u.highlightSQL(sqlText); got != sqlText {
		t.Fatalf("highlightSQL changed text without colour: %q", got)
	}
}

func TestPromptContinuationAligns(t *testing.T) {
	u := &termUI{}
	for _, inTx := range []bool{false, true} {
		if a, b := visibleWidth(u.prompt(inTx, false)), visibleWidth(u.prompt(inTx, true)); a != b {
			t.Errorf("inTx=%v: prompt width %d, continuation width %d", inTx, a, b)
		}
	}
}

func TestParseOSC11(t *testing.T) {
	cases := []struct {
		in    string
		want  rgb
		valid bool
	}{
		{"\033]11;rgb:ffff/ffff/ffff\033\\\033[?62;22c", rgb{255, 255, 255}, true},
		{"\033]11;rgb:1e1e/1e1e/1e1e\007", rgb{0x1e, 0x1e, 0x1e}, true},
		{"\033]11;rgb:f9/f0/cb\007", rgb{0xf9, 0xf0, 0xcb}, true},
		{"\033[?62;22c", rgb{}, false},
	}
	for _, tc := range cases {
		got, ok := parseOSC11(tc.in)
		if ok != tc.valid || got != tc.want {
			t.Errorf("parseOSC11(%q) = %v, %v; want %v, %v", tc.in, got, ok, tc.want, tc.valid)
		}
	}
	if !da1Done([]byte("\033]11;rgb:0/0/0\007\033[?1;2c")) || da1Done([]byte("\033]11;rgb:0/0/0\007")) {
		t.Error("da1Done misdetects the DA1 terminator")
	}
}

func TestThemeFromColorFGBG(t *testing.T) {
	cases := map[string]string{"0;15": "light", "15;0": "dark", "0;default;7": "light", "7;8": "dark"}
	for in, want := range cases {
		if got, ok := themeFromColorFGBG(in); !ok || got != want {
			t.Errorf("themeFromColorFGBG(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	if _, ok := themeFromColorFGBG(""); ok {
		t.Error("empty COLORFGBG should not decide a theme")
	}
}

// Every foreground colour must stay readable on the site's paper background.
func TestLightPaletteContrast(t *testing.T) {
	paper := rgb{0xec, 0xe2, 0xc6} // --paper on the landing page
	rel := func(c rgb) float64 {
		ch := func(v uint8) float64 {
			x := float64(v) / 255
			if x <= 0.03928 {
				return x / 12.92
			}
			return math.Pow((x+0.055)/1.055, 2.4)
		}
		return 0.2126*ch(c.r) + 0.7152*ch(c.g) + 0.0722*ch(c.b)
	}
	contrast := func(a, b rgb) float64 {
		la, lb := rel(a), rel(b)
		if la < lb {
			la, lb = lb, la
		}
		return (la + 0.05) / (lb + 0.05)
	}
	p := lightPalette
	for name, c := range map[string]rgb{
		"Brass": p.Brass, "Gold": p.Gold, "Olive": p.Olive, "Red": p.Red, "Text": p.Text,
		"Text2": p.Text2, "Muted": p.Muted, "Muted2": p.Muted2, "String": p.String, "Bool": p.Bool,
	} {
		if r := contrast(c, paper); r < 3 {
			t.Errorf("light %s contrast %.2f on paper, want >= 3", name, r)
		}
	}
}

func TestTerminalReplyKeepsTypeahead(t *testing.T) {
	raw := "SEL\033]11;rgb:ffff/ffff/ffff\033\\ECT 1;\n\033[?62;22c\\q\n"
	if got := string(terminalReply.ReplaceAllString(raw, "")); got != "SELECT 1;\n\\q\n" {
		t.Fatalf("typeahead = %q", got)
	}
}

func TestBootFramesFitAndSettle(t *testing.T) {
	checks := []bootCheck{
		{"pager", "…/a/rather/long/soldierdb.db"},
		{"b+tree", "999999 pages · root 999998 · tx 99999"},
		{"sql", "3 tables in catalog"},
	}
	for _, color := range []bool{false, true} {
		u := &termUI{fancy: true, color: color, trueColor: true}
		last := lastFrame(len(checks))
		for f := 0; f <= last; f++ {
			for _, line := range u.bootFrame(f, checks) {
				if w := visibleWidth(ansiEscape.ReplaceAllString(line, "")); w > 80 {
					t.Fatalf("frame %d is %d columns wide: %q", f, w, line)
				}
			}
		}
		final := strings.Join(u.bootFrame(last, checks), "\n")
		if want := strings.Join(u.bootFrame(settled, checks), "\n"); final != want {
			t.Errorf("color=%v: last animated frame differs from the static banner", color)
		}
	}
}

func TestBadgeArtWithoutColor(t *testing.T) {
	u := &termUI{}
	got := u.markFrame(settled, false)
	if len(got) != len(badgeArt) {
		t.Fatalf("got %d rows, want %d", len(got), len(badgeArt))
	}
	for i, row := range badgeArt {
		if w := visibleWidth(row); w != badgeArtWidth {
			t.Errorf("badgeArt row %d is %d wide, want %d", i, w, badgeArtWidth)
		}
		if got[i] != row {
			t.Errorf("row %d = %q, want %q", i, got[i], row)
		}
	}
}

func TestResolveDBPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // the home directory on Windows

	t.Setenv("SOLDIERDB_DB", "")
	got, err := resolveDBPath("")
	if want := filepath.Join(home, ".soldierdb", "soldierdb.db"); err != nil || got != want {
		t.Fatalf("default = %q, %v; want %q", got, err, want)
	}
	if info, err := os.Stat(filepath.Dir(got)); err != nil || !info.IsDir() {
		t.Fatalf("default directory not created: %v", err)
	}

	t.Setenv("SOLDIERDB_DB", filepath.Join(home, "env.db"))
	if got, _ := resolveDBPath(""); got != filepath.Join(home, "env.db") {
		t.Errorf("SOLDIERDB_DB ignored: %q", got)
	}
	if got, _ := resolveDBPath("~/x/explicit.db"); got != filepath.Join(home, "x", "explicit.db") {
		t.Errorf("explicit ~ path = %q", got)
	}
}

func TestLooksLikeDBFile(t *testing.T) {
	cases := map[string]bool{
		"app.db": true, "data/prod.sdb": true, "SELECT 1;": false,
		"SHOW TABLES": false, "users": false, "notes.txt": false,
	}
	for in, want := range cases {
		if got := looksLikeDBFile(in); got != want {
			t.Errorf("looksLikeDBFile(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestLogoSettlesToTheMark(t *testing.T) {
	final := logoCanvasAt(settled)
	early := logoCanvasAt(tRing)
	for y := 0; y < logoSize; y++ {
		for x := 0; x < logoSize; x++ {
			p := logoPixels[y*logoSize+x]
			got := final[y][x]
			if p.layer == layerNone {
				if got != nil {
					t.Fatalf("pixel %d,%d should be transparent", x, y)
				}
				continue
			}
			if want := unpack(p.rgb); got == nil || *got != want {
				t.Fatalf("pixel %d,%d (layer %d) = %v, want %v", x, y, p.layer, got, want)
			}
			// On frame 0 only the start of the ring sweep shows; anything else
			// shows at most the ring beneath it.
			if e := early[y][x]; p.layer != layerRing && e != nil && (p.under == 0 || *e != unpack(p.under)) {
				t.Fatalf("pixel %d,%d (layer %d) visible on frame 0", x, y, p.layer)
			}
		}
	}
}

func TestImageEscape(t *testing.T) {
	u := &termUI{image: "iterm"}
	if e := u.imageEscape(); !strings.HasPrefix(e, "\033]1337;File=inline=1;") || !strings.HasSuffix(e, "\a") {
		t.Errorf("iterm escape malformed: %.40q", e)
	}
	u.image = "kitty"
	e := u.imageEscape()
	if !strings.HasPrefix(e, "\033_Ga=T,f=100,") || !strings.HasSuffix(e, "m=0;"+logoPNG[len(logoPNG)/4096*4096:]+"\033\\") {
		t.Errorf("kitty escape malformed")
	}
	u.image = ""
	if u.imageEscape() != "" {
		t.Error("no protocol should draw nothing")
	}
}

func TestImageProtocolOverride(t *testing.T) {
	u := &termUI{color: true}
	for env, want := range map[string]string{"off": "", "iterm": "iterm", "kitty": "kitty"} {
		t.Setenv("SOLDIERDB_IMAGES", env)
		if got := detectImageProtocol(u); got != want {
			t.Errorf("SOLDIERDB_IMAGES=%s gives %q, want %q", env, got, want)
		}
	}
	t.Setenv("SOLDIERDB_IMAGES", "kitty")
	if got := detectImageProtocol(&termUI{}); got != "" {
		t.Errorf("no colour should mean no image, got %q", got)
	}
}

func TestBlankMarkKeepsTheSlot(t *testing.T) {
	u := &termUI{fancy: true, color: true, trueColor: true, image: "iterm"}
	checks := []bootCheck{{"pager", "x.db"}}
	for _, line := range u.bootFrame(settled, checks) {
		if strings.Contains(line, "▀") || strings.Contains(line, "▄") {
			t.Fatalf("settled frame with an image still draws pixels: %q", line)
		}
	}
	if !strings.Contains(strings.Join(u.bootFrame(tFlash, checks), ""), "▀") {
		t.Error("the animation should still draw the pixel badge")
	}
}

func TestShortTerminalSkipsAnimationAndImage(t *testing.T) {
	var out strings.Builder
	u := &termUI{out: &out, fancy: true, color: true, trueColor: true, animate: true, image: "iterm", rows: 12}
	u.about()
	if strings.Contains(out.String(), "]1337;") {
		t.Error("an image was drawn into a terminal too short for it")
	}
	if !strings.Contains(out.String(), "▀") {
		t.Error("the pixel badge should stand in for the image")
	}
	if u.image != "iterm" {
		t.Error("the image setting was not restored")
	}

	out.Reset()
	u.rows = 60
	u.about()
	if !strings.Contains(out.String(), "]1337;") {
		t.Error("a tall terminal should get the image")
	}
}
