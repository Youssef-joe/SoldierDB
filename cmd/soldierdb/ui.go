package main

// Field-terminal visuals for the SoldierDB shell. The palette, shield mark and
// status strip mirror the landing page (site/styles.css, site/assets/mark.svg)
// so the CLI and the site read as one identity.

import (
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Youssef-joe/SoldierDB/engine/db"
	"github.com/Youssef-joe/SoldierDB/engine/sql"
)

type rgb struct{ r, g, b uint8 }

// palette is the shell's colour set, taken from the landing page
// (site/index.html): brass and olive on field paper, with the site's dark
// variant for dark terminals. Roles: Brass for the prompt, headers, keywords
// and checks; Gold for the wordmark; Olive for types, commands and the
// transaction tag; Red, the stamp colour, for numbers and errors.
type palette struct {
	Brass, Gold, Olive, Red     rgb
	Text, Text2, Muted, Muted2  rgb
	Rule, String, Bool, Comment rgb
}

var darkPalette = palette{
	Brass:   rgb{0xd2, 0xa2, 0x4c}, // --brass (dark)
	Gold:    rgb{0xf1, 0xd5, 0x8f}, // .spec b
	Olive:   rgb{0x97, 0xa8, 0x4a}, // --olive-2 (dark)
	Red:     rgb{0xd0, 0x56, 0x4c}, // --red (dark)
	Text:    rgb{0xe9, 0xdf, 0xc1}, // --code-ink
	Text2:   rgb{0xc8, 0xbe, 0x9f}, // --ink-2 (dark)
	Muted:   rgb{0x9a, 0x92, 0x77}, // --ink-3 (dark)
	Muted2:  rgb{0x7d, 0x76, 0x60},
	Rule:    rgb{0x4a, 0x45, 0x35}, // --ink-2 (light), a rule on dark
	String:  rgb{0xa9, 0xb8, 0x6c}, // --code-str
	Bool:    rgb{0x97, 0xa8, 0x4a}, // --olive-2 (dark)
	Comment: rgb{0x9c, 0x93, 0x78}, // --code-dim
}

var lightPalette = palette{
	Brass:   rgb{0x86, 0x60, 0x1e}, // --brass, deepened to read on paper
	Gold:    rgb{0x1f, 0x1d, 0x17}, // --ink: stencil headings are ink on paper
	Olive:   rgb{0x3f, 0x4a, 0x1f}, // --olive
	Red:     rgb{0x9e, 0x2b, 0x25}, // --red
	Text:    rgb{0x1f, 0x1d, 0x17}, // --ink
	Text2:   rgb{0x4a, 0x45, 0x35}, // --ink-2
	Muted:   rgb{0x6f, 0x68, 0x52}, // --ink-3
	Muted2:  rgb{0x7c, 0x74, 0x5b},
	Rule:    rgb{0xb4, 0xa7, 0x84}, // --line on paper
	String:  rgb{0x56, 0x63, 0x29}, // --olive-2
	Bool:    rgb{0x3f, 0x4a, 0x1f}, // --olive
	Comment: rgb{0x7c, 0x74, 0x5b},
}

// pal is the active palette.
var pal = darkPalette

// termUI decides how much decoration the current terminal can take.
type termUI struct {
	out       io.Writer
	fancy     bool // stdout is a terminal: box tables, glyphs, timings
	color     bool // emit colour escapes
	trueColor bool // 24-bit colour; otherwise nearest xterm-256 colour
	animate   bool // play the boot sequence
	theme     string
	image     string // "iterm", "kitty" or "": how to draw the badge as a real image
	rows      int    // terminal height: 0 not yet looked up, -1 unknown
}

func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func detectUI() *termUI {
	u := &termUI{out: os.Stdout, fancy: isTerminal(os.Stdout)}
	term := os.Getenv("TERM")
	u.color = u.fancy && os.Getenv("NO_COLOR") == "" && term != "dumb"
	switch strings.ToLower(os.Getenv("COLORTERM")) {
	case "truecolor", "24bit":
		u.trueColor = true
	}
	switch os.Getenv("TERM_PROGRAM") {
	case "iTerm.app", "WezTerm", "vscode", "ghostty", "Hyper", "Tabby":
		u.trueColor = true
	}
	u.animate = u.color && isTerminal(os.Stdin) && os.Getenv("SOLDIERDB_NO_ANIM") == ""
	u.setTheme("auto")
	u.image = detectImageProtocol(u)
	return u
}

// setTheme selects the palette: "dark", "light", or "auto" to detect the
// terminal background. It returns the theme in effect.
func (u *termUI) setTheme(mode string) string {
	theme := mode
	if mode == "auto" {
		theme = "dark"
		if u.color {
			theme = detectTheme()
		}
	}
	u.theme = theme
	if theme == "light" {
		pal = lightPalette
	} else {
		pal = darkPalette
	}
	return theme
}

// detectTheme works out whether the terminal background is light or dark:
// SOLDIERDB_THEME wins, then COLORFGBG, then an OSC 11 background query.
func detectTheme() string {
	switch strings.ToLower(os.Getenv("SOLDIERDB_THEME")) {
	case "light":
		return "light"
	case "dark":
		return "dark"
	}
	if theme, ok := themeFromColorFGBG(os.Getenv("COLORFGBG")); ok {
		return theme
	}
	if isTerminal(os.Stdin) && isTerminal(os.Stdout) {
		if bg, ok := queryBackground(); ok && luminance(bg) > 0.5 {
			return "light"
		}
	}
	return "dark"
}

// themeFromColorFGBG reads the "fg;bg" convention set by rxvt, Konsole and
// others. Background indexes 7 and 9-15 are light.
func themeFromColorFGBG(v string) (string, bool) {
	if v == "" {
		return "", false
	}
	fields := strings.Split(v, ";")
	bg, err := strconv.Atoi(fields[len(fields)-1])
	if err != nil {
		return "", false
	}
	if bg == 7 || (bg >= 9 && bg <= 15) {
		return "light", true
	}
	return "dark", true
}

func luminance(c rgb) float64 {
	return (0.2126*float64(c.r) + 0.7152*float64(c.g) + 0.0722*float64(c.b)) / 255
}

func stty(tty *os.File, args ...string) (string, error) {
	cmd := exec.Command("stty", args...)
	cmd.Stdin = tty
	out, err := cmd.Output()
	return string(out), err
}

// terminalInfo is what the terminal reported about itself.
type terminalInfo struct {
	bg      rgb
	hasBG   bool
	attrs   []int // DA1 attributes, e.g. 4 for sixel graphics
	queried bool
}

var termInfo terminalInfo

func (i terminalInfo) hasAttr(a int) bool {
	for _, v := range i.attrs {
		if v == a {
			return true
		}
	}
	return false
}

// queryBackground asks the terminal for its background colour.
func queryBackground() (rgb, bool) {
	info := queryTerminal()
	return info.bg, info.hasBG
}

// queryTerminal asks the terminal, once, for its background colour (OSC 11)
// and its attributes (DA1). Every terminal answers DA1, so the read ends
// promptly even when OSC 11 is unsupported. Reads time out regardless.
func queryTerminal() terminalInfo {
	if termInfo.queried {
		return termInfo
	}
	termInfo.queried = true
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return termInfo
	}
	defer tty.Close()
	saved, err := stty(tty, "-g")
	if err != nil {
		return termInfo
	}
	if _, err := stty(tty, "-echo", "-icanon", "min", "0", "time", "1"); err != nil {
		return termInfo
	}
	defer stty(tty, strings.TrimSpace(saved))

	if _, err := tty.WriteString("\033]11;?\033\\\033[c"); err != nil {
		return termInfo
	}
	deadline := time.Now().Add(250 * time.Millisecond)
	_ = tty.SetReadDeadline(deadline)
	var reply []byte
	buf := make([]byte, 128)
	for time.Now().Before(deadline) && !da1Done(reply) {
		n, err := tty.Read(buf)
		reply = append(reply, buf[:n]...)
		if n == 0 || err != nil {
			break
		}
	}
	rest := terminalReply.ReplaceAll(reply, nil)
	typeahead = append(typeahead, rest...)
	termInfo.bg, termInfo.hasBG = parseOSC11(string(reply))
	termInfo.attrs = parseDA1(string(reply))
	return termInfo
}

// parseDA1 extracts the attributes from a DA1 reply "ESC [ ? 62 ; 4 ; 22 c".
func parseDA1(s string) []int {
	m := regexp.MustCompile("\x1b\\[\\?([0-9;]*)c").FindStringSubmatch(s)
	if m == nil {
		return nil
	}
	var attrs []int
	for _, f := range strings.Split(m[1], ";") {
		if v, err := strconv.Atoi(f); err == nil {
			attrs = append(attrs, v)
		}
	}
	return attrs
}

// terminalReply matches the OSC 11 and DA1 answers inside raw tty input.
var terminalReply = regexp.MustCompile("\x1b\\]11;[^\x07\x1b]*(?:\x07|\x1b\\\\)|\x1b\\[\\?[0-9;]*c")

// typeahead holds keystrokes that arrived while the terminal was being
// queried; the REPL reads them before stdin so nothing typed is lost.
var typeahead []byte

type typeaheadReader struct{ r io.Reader }

func (t typeaheadReader) Read(p []byte) (int, error) {
	if len(typeahead) > 0 {
		n := copy(p, typeahead)
		typeahead = typeahead[n:]
		return n, nil
	}
	return t.r.Read(p)
}

// da1Done reports whether a DA1 reply (ESC [ ? ... c) has arrived.
func da1Done(b []byte) bool {
	i := strings.Index(string(b), "\033[?")
	return i >= 0 && strings.IndexByte(string(b[i:]), 'c') >= 0
}

// parseOSC11 extracts the colour from "ESC ] 11 ; rgb:RRRR/GGGG/BBBB".
func parseOSC11(s string) (rgb, bool) {
	i := strings.Index(s, "rgb:")
	if i < 0 {
		return rgb{}, false
	}
	parts := strings.SplitN(s[i+4:], "/", 3)
	if len(parts) != 3 {
		return rgb{}, false
	}
	var out [3]uint8
	for k, part := range parts {
		end := 0
		for end < len(part) && end < 4 && strings.IndexByte("0123456789abcdefABCDEF", part[end]) >= 0 {
			end++
		}
		if end == 0 {
			return rgb{}, false
		}
		v, err := strconv.ParseUint(part[:end], 16, 32)
		if err != nil {
			return rgb{}, false
		}
		max := uint64(1)<<(4*end) - 1
		out[k] = uint8(v * 255 / max)
	}
	return rgb{out[0], out[1], out[2]}, true
}

// --- colour ------------------------------------------------------------------

func (u *termUI) sgr(c rgb, bold bool) string {
	var b strings.Builder
	b.WriteString("\033[")
	if bold {
		b.WriteString("1;")
	}
	if u.trueColor {
		fmt.Fprintf(&b, "38;2;%d;%d;%dm", c.r, c.g, c.b)
	} else {
		fmt.Fprintf(&b, "38;5;%dm", rgbTo256(c))
	}
	return b.String()
}

func (u *termUI) sgrBg(c rgb) string {
	if u.trueColor {
		return fmt.Sprintf("\033[48;2;%d;%d;%dm", c.r, c.g, c.b)
	}
	return fmt.Sprintf("\033[48;5;%dm", rgbTo256(c))
}

func (u *termUI) paint(c rgb, s string) string {
	if !u.color || s == "" {
		return s
	}
	return u.sgr(c, false) + s + "\033[0m"
}

func (u *termUI) strong(c rgb, s string) string {
	if !u.color || s == "" {
		return s
	}
	return u.sgr(c, true) + s + "\033[0m"
}

// rgbTo256 maps a colour to the closest entry of the xterm-256 cube or ramp,
// for terminals such as Apple Terminal that lack 24-bit colour.
func rgbTo256(c rgb) int {
	levels := [6]int{0, 95, 135, 175, 215, 255}
	nearest := func(v uint8) int {
		best, bestD := 0, 1<<30
		for i, l := range levels {
			if d := abs(int(v) - l); d < bestD {
				best, bestD = i, d
			}
		}
		return best
	}
	ri, gi, bi := nearest(c.r), nearest(c.g), nearest(c.b)
	cubeDist := sq(int(c.r)-levels[ri]) + sq(int(c.g)-levels[gi]) + sq(int(c.b)-levels[bi])

	avg := (int(c.r) + int(c.g) + int(c.b)) / 3
	gi2 := (avg - 8) / 10
	if gi2 < 0 {
		gi2 = 0
	}
	if gi2 > 23 {
		gi2 = 23
	}
	gv := 8 + gi2*10
	grayDist := sq(int(c.r)-gv) + sq(int(c.g)-gv) + sq(int(c.b)-gv)

	if grayDist < cubeDist {
		return 232 + gi2
	}
	return 16 + 36*ri + 6*gi + bi
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func sq(v int) int { return v * v }

// visibleWidth is the number of terminal cells a string without escapes uses.
func visibleWidth(s string) int { return utf8.RuneCountInString(s) }

func padRight(s string, width int) string {
	if n := visibleWidth(s); n < width {
		return s + strings.Repeat(" ", width-n)
	}
	return s
}

func padLeft(s string, width int) string {
	if n := visibleWidth(s); n < width {
		return strings.Repeat(" ", width-n) + s
	}
	return s
}

// --- the badge -------------------------------------------------------------------

// The SoldierDB badge from the landing page (site/logo.svg): a gold ring, an
// olive field with a dashed dial, a database cylinder for the soldier's body,
// a helmet, a chin strap and a rank star. scripts/genlogo.py turns the SVG
// into logo_gen.go: terminal pixels for the animation, and a PNG for
// terminals that can display images.

// badgeArt is the badge in box characters, for terminals without colour: the
// helmet and its star over the database cylinder.
var badgeArt = []string{
	"             ",
	"    ╭──★──╮  ",
	"  ╭─┴─────┴─╮",
	"  ╰┬───────┬╯",
	"   │═══════│ ",
	"   │═══════│ ",
	"   ╰───────╯ ",
}

const badgeArtWidth = 13

// logoPixel is one pixel of the badge.
type logoPixel struct {
	rgb   uint32 // final colour
	under uint32 // colour beneath the pixel's top layer, 0 if none
	layer uint8  // layerRing .. layerStar
	order uint8  // when it appears within its layer, 0..255
}

const (
	layerNone = iota
	layerRing
	layerDisc
	layerDial
	layerBody
	layerHelmet
	layerStrap
	layerStar
)

const logoRows = logoSize / 2

// Boot timeline, in frames. Every frame is a pure function of its index, so
// the sequence is deterministic and testable; settled is "long after".
const (
	tRing          = 0  // the gold ring sweeps round, like a seal being pressed
	tDisc          = 3  // the olive field spreads from the centre
	tDial          = 6  // the dashed dial ticks round
	tKicker        = 6  // "Field manual" line appears
	tBody          = 9  // the database cylinder fills from the bottom
	tWordmark      = 9  // wordmark starts decoding
	tHelmet        = 13 // the helmet drops onto the cylinder...
	tHelmetDown    = 16 // ...and lands
	tStrap         = 16 // the chin strap buckles
	tTagline       = 17 // tagline types out
	tStar          = 18 // the rank star is awarded
	tFlash         = 21 // the badge catches the light
	tChecks        = 22 // systems check, framesPerCheck each
	framesPerCheck = 5
	settled        = 1 << 20
	frameDuration  = 28 * time.Millisecond
)

func tReady(checks int) int    { return tChecks + checks*framesPerCheck }
func lastFrame(checks int) int { return tReady(checks) + 2 }

var (
	badgeGlow = rgb{0xf1, 0xd5, 0x8f} // the site's spec-number gold
	starGlint = rgb{0xff, 0xf4, 0xcf}
)

func unpack(v uint32) rgb { return rgb{uint8(v >> 16), uint8(v >> 8), uint8(v)} }

// appears returns the frame at which a pixel first shows, spreading a layer
// over span frames by its order.
func appears(start, span int, order uint8) int { return start + int(order)*span/256 }

// revealAt is the frame at which a pixel of the given layer is drawn.
func revealAt(layer, order uint8) int {
	switch layer {
	case layerRing:
		return appears(tRing, 6, order)
	case layerDisc:
		return appears(tDisc, 5, order)
	case layerDial:
		return appears(tDial, 5, order)
	case layerBody:
		return appears(tBody, 4, order)
	case layerHelmet:
		return tHelmetDown
	case layerStrap:
		return appears(tStrap, 2, order)
	default:
		return tStar
	}
}

// badgeAngle and badgeRadius locate a pixel on the badge: clockwise from the
// top, and from the centre out to the edge of the olive field.
func badgeAngle(x, y int) uint8 {
	dx, dy := float64(x)+0.5-logoSize/2.0, float64(y)+0.5-logoSize/2.0
	a := math.Atan2(dx, -dy) / (2 * math.Pi)
	if a < 0 {
		a++
	}
	return uint8(min(255, a*256))
}

func badgeRadius(x, y int) uint8 {
	dx, dy := float64(x)+0.5-logoSize/2.0, float64(y)+0.5-logoSize/2.0
	r := math.Hypot(dx, dy) / (logoSize / 2.0 * 56 / 62)
	return uint8(min(255, r*255))
}

// underShows reports whether what lies beneath a not-yet-drawn pixel is
// already there: the ring under the field, the field under everything else.
func underShows(layer uint8, x, y, t int) bool {
	switch layer {
	case layerRing:
		return false
	case layerDisc:
		return t >= revealAt(layerRing, badgeAngle(x, y))
	default:
		return t >= revealAt(layerDisc, badgeRadius(x, y))
	}
}

// fieldColour is the olive of the badge's field: the most common disc pixel.
func fieldColour() rgb {
	counts := map[uint32]int{}
	best := uint32(0)
	for _, p := range logoPixels {
		if p.layer == layerDisc {
			counts[p.rgb]++
			if counts[p.rgb] > counts[best] {
				best = p.rgb
			}
		}
	}
	return unpack(best)
}

// logoCanvasAt places every visible pixel of the badge at frame t. Absent
// pixels are transparent.
func logoCanvasAt(t int) [logoSize][logoSize]*rgb {
	var canvas [logoSize][logoSize]*rgb
	for y := 0; y < logoSize; y++ {
		for x := 0; x < logoSize; x++ {
			p := logoPixels[y*logoSize+x]
			if p.layer == layerNone {
				continue
			}
			at := revealAt(p.layer, p.order)
			var c rgb
			switch {
			case t >= at:
				c = unpack(p.rgb)
				switch {
				case p.layer == layerStar && t-at <= 1:
					c = starGlint
				case t == tFlash && (p.layer == layerRing || p.layer == layerDial || p.layer == layerStar):
					c = badgeGlow
				case p.layer == layerRing && t == at:
					c = badgeGlow // the leading edge of the sweep
				}
			case p.layer > layerBody && p.under != 0 && t < tBody+4:
				// What lies under the helmet includes the cylinder, which
				// is not there yet: show the bare field instead.
				if !underShows(p.layer, x, y, t) {
					continue
				}
				c = fieldColour()
			case p.under != 0 && underShows(p.layer, x, y, t):
				c = unpack(p.under)
			default:
				continue
			}
			canvas[y][x] = &c
		}
	}
	// The helmet drops in from above before it lands.
	if t >= tHelmet && t < tHelmetDown {
		off := (tHelmetDown - t) * 3
		for y := off; y < logoSize; y++ {
			for x := 0; x < logoSize; x++ {
				if p := logoPixels[y*logoSize+x]; p.layer == layerHelmet {
					c := unpack(p.rgb)
					canvas[y-off][x] = &c
				}
			}
		}
	}
	return canvas
}

// logoFrame renders the badge at frame t with half blocks: each cell shows a
// top pixel (foreground of ▀) and a bottom pixel (its background).
func (u *termUI) logoFrame(t int) []string {
	canvas := logoCanvasAt(t)
	rows := make([]string, logoRows)
	for r := range rows {
		var b strings.Builder
		for x := 0; x < logoSize; x++ {
			b.WriteString(u.halfBlock(canvas[2*r][x], canvas[2*r+1][x]))
		}
		rows[r] = b.String()
	}
	return rows
}

func (u *termUI) halfBlock(top, bottom *rgb) string {
	switch {
	case top == nil && bottom == nil:
		return " "
	case bottom == nil:
		return u.sgr(*top, false) + "▀\033[0m"
	case top == nil:
		return u.sgr(*bottom, false) + "▄\033[0m"
	default:
		return u.sgr(*top, false) + u.sgrBg(*bottom) + "▀\033[0m"
	}
}

// markFrame is the badge at frame t: terminal pixels with colour, box
// characters without. With blank set, the slot is left empty for a real
// image to be drawn over it.
func (u *termUI) markFrame(t int, blank bool) []string {
	switch {
	case blank:
		rows := make([]string, logoRows)
		for i := range rows {
			rows[i] = strings.Repeat(" ", logoSize)
		}
		return rows
	case u.color:
		return u.logoFrame(t)
	default:
		return append([]string(nil), badgeArt...)
	}
}

// markLayout gives the rows for the kicker line (wordmark and tagline follow
// it) and the first detail line, centring the text on the mark.
func markLayout(rows int) (kickerRow, detailRow int) {
	top := max(0, (rows-7)/2)
	return top, top + 4
}

// composeMark lays text out to the right of the mark, row by row. The mark is
// padded with blank rows if the text runs longer.
func composeMark(mark, right []string) []string {
	width := 0
	if len(mark) > 0 {
		width = visibleWidth(ansiEscape.ReplaceAllString(mark[0], ""))
	}
	n := max(len(mark), len(right))
	lines := make([]string, n)
	for i := range lines {
		m, r := strings.Repeat(" ", width), ""
		if i < len(mark) {
			m = mark[i]
		}
		if i < len(right) {
			r = right[i]
		}
		lines[i] = strings.TrimRight(" "+m+"   "+r, " ")
	}
	return lines
}

var ansiEscape = regexp.MustCompile("\x1b\\[[0-9;?]*[A-Za-z]")

// --- real image ----------------------------------------------------------------

// detectImageProtocol picks how to draw the badge as a real image: "iterm"
// (iTerm2, WezTerm, VS Code with images enabled), "kitty" (kitty, Ghostty), or
// "" for none. SOLDIERDB_IMAGES=off|iterm|kitty overrides the guess.
func detectImageProtocol(u *termUI) string {
	if !u.color {
		return ""
	}
	switch strings.ToLower(os.Getenv("SOLDIERDB_IMAGES")) {
	case "0", "off", "no", "false", "none":
		return ""
	case "iterm", "iterm2":
		return "iterm"
	case "kitty":
		return "kitty"
	}
	if os.Getenv("TMUX") != "" || strings.HasPrefix(os.Getenv("TERM"), "screen") {
		return "" // multiplexers need passthrough wrapping; keep it simple
	}
	if os.Getenv("KITTY_WINDOW_ID") != "" || os.Getenv("TERM") == "xterm-kitty" || os.Getenv("TERM_PROGRAM") == "ghostty" {
		return "kitty"
	}
	switch os.Getenv("TERM_PROGRAM") {
	case "iTerm.app", "WezTerm":
		return "iterm"
	case "vscode":
		// VS Code only shows images with terminal.integrated.enableImages on;
		// it then reports sixel graphics (4) in its DA1 attributes.
		if isTerminal(os.Stdin) && queryTerminal().hasAttr(4) {
			return "iterm"
		}
	}
	return ""
}

// imageEscape draws the badge PNG over a logoSize x logoRows cell box at the
// cursor, without moving the cursor.
func (u *termUI) imageEscape() string {
	switch u.image {
	case "iterm":
		return fmt.Sprintf("\033]1337;File=inline=1;width=%d;height=%d;preserveAspectRatio=1:%s\a",
			logoSize, logoRows, logoPNG)
	case "kitty":
		var b strings.Builder
		for i := 0; i < len(logoPNG); i += 4096 {
			chunk := logoPNG[i:min(i+4096, len(logoPNG))]
			more := 0
			if i+4096 < len(logoPNG) {
				more = 1
			}
			if i == 0 {
				fmt.Fprintf(&b, "\033_Ga=T,f=100,c=%d,r=%d,C=1,q=2,m=%d;%s\033\\", logoSize, logoRows, more, chunk)
			} else {
				fmt.Fprintf(&b, "\033_Gm=%d;%s\033\\", more, chunk)
			}
		}
		return b.String()
	}
	return ""
}

// overlayImage draws the badge image into the mark slot of a banner whose
// first line is `up` lines above the cursor, then puts the cursor back.
func (u *termUI) overlayImage(up int) {
	if u.image == "" {
		return
	}
	fmt.Fprintf(u.out, "\0337\033[%dA\r\033[1C%s\0338", up, u.imageEscape())
}

const kicker = "FIELD MANUAL FM-DB · EDITION 1"
const wordmark = "SOLDIERDB"
const tagline = "Holds the line on your data."

func (u *termUI) kickerFrame(t int) string {
	if t < tKicker {
		return ""
	}
	return u.paint(pal.Muted2, kicker)
}

// wordmarkFrame decodes the wordmark: letters lock left to right while the
// rest flicker through cipher glyphs. The flicker is seeded by the frame
// index, so a frame always renders the same way.
func (u *termUI) wordmarkFrame(t int) string {
	if t < tWordmark {
		return ""
	}
	locked := (t - tWordmark - 2) * 9 / 8
	if locked >= len(wordmark) {
		return u.strong(pal.Gold, strings.Join(strings.Split(wordmark, ""), " "))
	}
	glyphs := []rune("#%&@$*+=?/<>▓▒░")
	var b strings.Builder
	for i, r := range wordmark {
		if i > 0 {
			b.WriteByte(' ')
		}
		switch {
		case i < locked:
			b.WriteString(u.strong(pal.Gold, string(r)))
		case i == locked:
			b.WriteString(u.strong(pal.Brass, string(glyphs[(t*5+i*3)%len(glyphs)])))
		default:
			b.WriteString(u.paint(pal.Muted2, string(glyphs[(t*7+i*11)%len(glyphs)])))
		}
	}
	return b.String()
}

// taglineFrame types the tagline out behind a block cursor.
func (u *termUI) taglineFrame(t int) string {
	typed := (t - tTagline + 1) * 8
	if typed <= 0 {
		return ""
	}
	if typed >= len(tagline) {
		return u.paint(pal.Text2, tagline)
	}
	return u.paint(pal.Text2, tagline[:typed]) + u.paint(pal.Brass, "▌")
}

// --- boot sequence -------------------------------------------------------------

type bootCheck struct {
	label  string
	detail string
}

// bootChecks reports real state from the opened database file.
func bootChecks(engine *sql.Engine, dbPath string) []bootCheck {
	stats := engine.DB().Stats()
	tables := 0
	_ = engine.DB().View(func(tx *db.Tx) error {
		list, err := sql.ListTables(tx)
		tables = len(list)
		return err
	})
	noun := "tables"
	if tables == 1 {
		noun = "table"
	}
	tree := fmt.Sprintf("%d pages · empty tree", stats.Pages)
	if stats.TxID > 0 {
		tree = fmt.Sprintf("%d pages · root %d · tx %d", stats.Pages, stats.Root, stats.TxID)
	}
	return []bootCheck{
		{"pager", displayPath(dbPath)},
		{"b+tree", tree},
		{"sql", fmt.Sprintf("%d %s in catalog", tables, noun)},
	}
}

// displayPath shortens a database path for the banner: home becomes ~.
func displayPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	if home, err := os.UserHomeDir(); err == nil && strings.HasPrefix(abs, home+string(filepath.Separator)) {
		abs = "~" + abs[len(home):]
	}
	if visibleWidth(abs) > 28 {
		return "…" + string([]rune(abs)[visibleWidth(abs)-27:])
	}
	return abs
}

var spinner = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// checkLine renders check i at frame t: hidden, arming with a filling bar,
// or reported in.
func (u *termUI) checkLine(c bootCheck, i, t int) string {
	f := t - (tChecks + i*framesPerCheck)
	label := padRight(c.label, 8)
	const barWidth = 6
	switch {
	case f < 0:
		return ""
	case f < framesPerCheck-1:
		filled := (f + 1) * barWidth / (framesPerCheck - 1)
		bar := u.paint(pal.Olive, strings.Repeat("▰", filled)) + u.paint(pal.Rule, strings.Repeat("▱", barWidth-filled))
		return u.paint(pal.Olive, spinner[t%len(spinner)]) + " " + u.paint(pal.Text2, label) + bar + u.paint(pal.Muted2, " arming")
	default:
		return u.strong(pal.Brass, "✓") + " " + u.paint(pal.Text2, label) + u.paint(pal.Muted, c.detail)
	}
}

// statusStrip is the site's terminal footer; the lamp pulses on as it lands.
func (u *termUI) statusStrip(stage int) string {
	lamp := u.strong(pal.Brass, "● READY FOR DUTY")
	switch stage {
	case 0:
		lamp = u.paint(pal.Muted2, "○ ") + u.strong(pal.Gold, "READY FOR DUTY")
	case 1:
		lamp = u.strong(pal.Gold, "◉ READY FOR DUTY")
	}
	sep := u.paint(pal.Rule, "  ·  ")
	return "  " + lamp + sep + u.strong(pal.Red, "CRASH-SAFE") + sep + u.paint(pal.Muted2, "TX ATOMIC") + sep + u.paint(pal.Muted2, "MODE EMBEDDED")
}

func (u *termUI) hintLine() string {
	sep := u.paint(pal.Rule, "  ·  ")
	item := func(cmd, what string) string {
		return u.paint(pal.Olive, cmd) + " " + u.paint(pal.Muted, what)
	}
	return "  " + item(`\help`, "shortcuts") + sep + item(`\about`, "identity") + sep + item(`\q`, "dismiss")
}

// bootFrame composes the whole banner at frame t.
func (u *termUI) bootFrame(t int, checks []bootCheck) []string {
	// With a real image the final frame leaves the slot empty; the image is
	// drawn over it once the frame is on screen.
	mark := u.markFrame(t, u.image != "" && t >= lastFrame(len(checks)))
	top, detail := markLayout(len(mark))
	right := make([]string, max(len(mark), detail+len(checks)))
	right[top] = u.kickerFrame(t)
	right[top+1] = u.wordmarkFrame(t)
	right[top+2] = u.taglineFrame(t)
	for i, c := range checks {
		right[detail+i] = u.checkLine(c, i, t)
	}
	lines := composeMark(mark, right)
	if ready := tReady(len(checks)); t >= ready {
		lines = append(lines, "", u.statusStrip(t-ready))
		if t >= lastFrame(len(checks)) {
			lines = append(lines, u.hintLine(), "")
		}
	}
	return lines
}

// frameWriter redraws a block of lines in place.
type frameWriter struct {
	out    io.Writer
	height int
}

func (f *frameWriter) draw(lines []string) {
	var b strings.Builder
	if f.height > 0 {
		fmt.Fprintf(&b, "\033[%dA\r", f.height)
	}
	for _, line := range lines {
		b.WriteString("\033[2K")
		b.WriteString(line)
		b.WriteByte('\n')
	}
	if len(lines) < f.height {
		b.WriteString("\033[J")
	}
	io.WriteString(f.out, b.String())
	f.height = len(lines)
}

// showBanner prints the boot sequence, animated when the terminal allows it.
func (u *termUI) showBanner(engine *sql.Engine, dbPath string) {
	checks := bootChecks(engine, dbPath)

	if !u.fancy {
		fmt.Fprintln(u.out, "SoldierDB. "+tagline)
		fmt.Fprintln(u.out, `Type \help for shortcuts, \about for identity, \q to quit.`)
		return
	}
	fmt.Fprintln(u.out)
	// Redrawing in place only works while the whole frame is on screen: a
	// terminal cannot move the cursor above its top row, so a taller frame
	// would leave torn copies in the scrollback. Print it once instead.
	height := len(u.bootFrame(settled, checks))
	animate, restore := u.animate, u.fitTo(height)
	defer restore()
	if !animate || !u.fits(height) {
		lines := u.bootFrame(settled, checks)
		for _, line := range lines {
			fmt.Fprintln(u.out, line)
		}
		u.overlayImage(len(lines))
		return
	}

	// Restore the cursor if the user interrupts the sequence.
	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, os.Interrupt)
	defer signal.Stop(interrupt)
	fmt.Fprint(u.out, "\033[?25l")
	defer fmt.Fprint(u.out, "\033[?25h")

	fw := &frameWriter{out: u.out}
	for t := 0; t <= lastFrame(len(checks)); t++ {
		fw.draw(u.bootFrame(t, checks))
		select {
		case <-interrupt:
			fmt.Fprint(u.out, "\033[?25h\n")
			os.Exit(130)
		case <-time.After(frameDuration):
		}
	}
	// The pixel badge snaps into focus as the real image.
	u.overlayImage(fw.height)
}

// terminalRows is the terminal's height in lines, 0 if unknown.
func terminalRows() int {
	tty, err := os.Open("/dev/tty")
	if err != nil {
		return 0
	}
	defer tty.Close()
	out, err := stty(tty, "size")
	if err != nil {
		return 0
	}
	var rows, cols int
	if _, err := fmt.Sscan(out, &rows, &cols); err != nil {
		return 0
	}
	return rows
}

// rows is the terminal height, looked up once; tests set it directly.
func (u *termUI) termRows() int {
	if u.rows == 0 {
		u.rows = terminalRows()
		if u.rows == 0 {
			u.rows = -1
		}
	}
	return u.rows
}

// fits reports whether a block of height lines, plus the prompt line under
// it, fits on screen. An unknown height is assumed to fit.
func (u *termUI) fits(height int) bool {
	rows := u.termRows()
	return rows < 0 || height+1 < rows
}

// fitTo turns the real image off while a block of height lines does not fit:
// the image is drawn by moving the cursor back up to the block's first line.
// It returns a func that restores the setting.
func (u *termUI) fitTo(height int) func() {
	image := u.image
	if !u.fits(height) {
		u.image = ""
	}
	return func() { u.image = image }
}

// fieldManual is the landing page's "field manual" section, one line each.
var fieldManual = [][2]string{
	{"FM 1-01", "Crash-safe page store"},
	{"FM 1-02", "Copy-on-write B+tree"},
	{"FM 1-03", "Atomic transactions"},
	{"FM 1-04", "A real SQL front end"},
	{"FM 1-05", "Vector search"},
	{"FM 1-06", "One engine, three languages"},
}

// about renders the identity card: the badge beside the field manual.
func (u *termUI) about() {
	if !u.fancy {
		fmt.Fprintln(u.out, "SoldierDB, field manual FM-DB. "+tagline)
		fmt.Fprintln(u.out, "A relational database built from scratch in Go, served to Rust and C++ through a stable C ABI.")
		return
	}
	_, detail := markLayout(logoRows)
	height := max(logoRows, detail+len(fieldManual))
	defer u.fitTo(height)()
	mark := u.markFrame(settled, u.image != "")
	top, detail := markLayout(len(mark))
	right := make([]string, max(len(mark), detail+len(fieldManual)))
	right[top] = u.kickerFrame(settled)
	right[top+1] = u.wordmarkFrame(settled)
	right[top+2] = u.taglineFrame(settled)
	for i, fm := range fieldManual {
		right[detail+i] = u.paint(pal.Olive, fm[0]) + "  " + u.paint(pal.Text2, fm[1])
	}
	lines := composeMark(mark, right)
	fmt.Fprintln(u.out)
	for _, line := range lines {
		fmt.Fprintln(u.out, line)
	}
	u.overlayImage(len(lines))
	fmt.Fprintln(u.out)
	fmt.Fprintln(u.out, "  "+u.paint(pal.Text2, "A relational database built from scratch in Go, served to Rust and C++"))
	fmt.Fprintln(u.out, "  "+u.paint(pal.Text2, "through a stable C ABI. ")+u.paint(pal.Muted, "Built page by page."))
	fmt.Fprintln(u.out)
}

// --- prompt and messages --------------------------------------------------------

func (u *termUI) prompt(inTx, continuation bool) string {
	name, tx, mark := "soldierdb", "", ">"
	if inTx {
		tx = ":tx"
	}
	if continuation {
		width := visibleWidth(name + tx + mark)
		return strings.Repeat(" ", width-4) + u.paint(pal.Muted2, "...>") + " "
	}
	return u.strong(pal.Brass, name) + u.strong(pal.Olive, tx) + u.strong(pal.Brass, mark) + " "
}

func formatElapsed(d time.Duration) string {
	switch {
	case d < time.Millisecond:
		return strconv.FormatFloat(float64(d.Microseconds())/1000, 'f', 2, 64) + " ms"
	case d < time.Second:
		return strconv.FormatFloat(float64(d.Microseconds())/1000, 'f', 1, 64) + " ms"
	default:
		return strconv.FormatFloat(d.Seconds(), 'f', 2, 64) + " s"
	}
}

func (u *termUI) note(glyph string, c rgb, text string) {
	if !u.fancy {
		fmt.Fprintln(u.out, text)
		return
	}
	fmt.Fprintln(u.out, u.strong(c, glyph)+" "+u.paint(pal.Muted, text))
}

func (u *termUI) errorf(err error) {
	if !isTerminal(os.Stderr) || !u.color {
		fmt.Fprintln(os.Stderr, "error:", err)
		return
	}
	fmt.Fprintln(os.Stderr, u.strong(pal.Red, "✗ error")+" "+u.paint(pal.Text2, err.Error()))
}

func (u *termUI) message(res *sql.Result, elapsed time.Duration) {
	if !u.fancy {
		fmt.Fprintln(u.out, res.Message)
		return
	}
	glyph, c, text := "✓", pal.Brass, res.Message
	switch res.Message {
	case "BEGIN":
		glyph, c, text = "◆", pal.Olive, "BEGIN · transaction open, COMMIT or ROLLBACK to close"
	case "COMMIT":
		text = "COMMIT · transaction committed"
	case "ROLLBACK":
		glyph, c, text = "↺", pal.Olive, "ROLLBACK · changes discarded"
	}
	fmt.Fprintln(u.out, u.strong(c, glyph)+" "+u.paint(pal.Text2, text)+u.paint(pal.Muted2, " · "+formatElapsed(elapsed)))
}

// --- result tables ----------------------------------------------------------------

func valueColor(v sql.Value) rgb {
	if v.Null {
		return pal.Muted2
	}
	switch v.Type {
	case sql.IntegerType, sql.RealType:
		return pal.Red
	case sql.BooleanType:
		return pal.Bool
	case sql.VectorType:
		return pal.String
	default:
		return pal.Text
	}
}

func isNumeric(v sql.Value) bool {
	return !v.Null && (v.Type == sql.IntegerType || v.Type == sql.RealType)
}

func rowNoun(n int) string {
	if n == 1 {
		return "row"
	}
	return "rows"
}

// table draws a result set as a ruled grid, in the style of the site's
// code-output panel.
func (u *termUI) table(res *sql.Result, elapsed time.Duration) {
	widths := make([]int, len(res.Columns))
	for i, col := range res.Columns {
		widths[i] = visibleWidth(col)
	}
	cells := make([][]string, len(res.Rows))
	for r, row := range res.Rows {
		cells[r] = make([]string, len(row))
		for i, v := range row {
			s := sanitizeCell(v.String())
			cells[r][i] = s
			if i < len(widths) && visibleWidth(s) > widths[i] {
				widths[i] = visibleWidth(s)
			}
		}
	}

	rule := func(left, mid, right string) string {
		parts := make([]string, len(widths))
		for i, w := range widths {
			parts[i] = strings.Repeat("─", w+2)
		}
		return u.paint(pal.Rule, left+strings.Join(parts, mid)+right)
	}
	bar := u.paint(pal.Rule, "│")

	var b strings.Builder
	b.WriteString(rule("┌", "┬", "┐") + "\n")
	b.WriteString(bar)
	for i, col := range res.Columns {
		b.WriteString(" " + u.strong(pal.Brass, padRight(col, widths[i])) + " " + bar)
	}
	b.WriteString("\n" + rule("├", "┼", "┤") + "\n")
	for r, row := range res.Rows {
		b.WriteString(bar)
		for i := range res.Columns {
			s, c, right := "", pal.Text, false
			if i < len(row) {
				s, c, right = cells[r][i], valueColor(row[i]), isNumeric(row[i])
			}
			if right {
				s = padLeft(s, widths[i])
			} else {
				s = padRight(s, widths[i])
			}
			b.WriteString(" " + u.paint(c, s) + " " + bar)
		}
		b.WriteByte('\n')
	}
	b.WriteString(rule("└", "┴", "┘") + "\n")
	fmt.Fprintf(&b, "%s\n", u.paint(pal.Muted2, fmt.Sprintf("%d %s · %s", len(res.Rows), rowNoun(len(res.Rows)), formatElapsed(elapsed))))
	io.WriteString(u.out, b.String())
}

// sanitizeCell keeps control characters in stored text from breaking the grid.
func sanitizeCell(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			return ' '
		case unicode.IsControl(r):
			return '?'
		}
		return r
	}, s)
}

// --- help and SQL highlighting ------------------------------------------------------

var sqlKeywords = map[string]bool{
	"SELECT": true, "FROM": true, "WHERE": true, "INSERT": true, "INTO": true, "VALUES": true,
	"UPDATE": true, "SET": true, "DELETE": true, "CREATE": true, "TABLE": true, "DROP": true,
	"PRIMARY": true, "KEY": true, "NOT": true, "NULL": true, "DEFAULT": true, "ORDER": true,
	"BY": true, "ASC": true, "DESC": true, "LIMIT": true, "AND": true, "OR": true, "BEGIN": true,
	"COMMIT": true, "ROLLBACK": true, "SHOW": true, "TABLES": true, "DESCRIBE": true, "IF": true,
	"EXISTS": true, "UNIQUE": true, "AS": true,
}

var sqlTypes = map[string]bool{
	"INTEGER": true, "INT": true, "REAL": true, "TEXT": true, "BOOLEAN": true, "BOOL": true, "VECTOR": true,
}

// highlightSQL colours SQL with the site's token palette. Without colour it
// returns the input unchanged.
func (u *termUI) highlightSQL(s string) string {
	if !u.color {
		return s
	}
	var b strings.Builder
	rs := []rune(s)
	for i := 0; i < len(rs); {
		r := rs[i]
		switch {
		case r == '-' && i+1 < len(rs) && rs[i+1] == '-':
			b.WriteString(u.paint(pal.Comment, string(rs[i:])))
			i = len(rs)
		case r == '\'':
			j := i + 1
			for j < len(rs) && rs[j] != '\'' {
				j++
			}
			j = min(j+1, len(rs))
			b.WriteString(u.paint(pal.String, string(rs[i:j])))
			i = j
		case unicode.IsDigit(r):
			j := i
			for j < len(rs) && (unicode.IsDigit(rs[j]) || rs[j] == '.') {
				j++
			}
			b.WriteString(u.paint(pal.Red, string(rs[i:j])))
			i = j
		case unicode.IsLetter(r) || r == '_':
			j := i
			for j < len(rs) && (unicode.IsLetter(rs[j]) || unicode.IsDigit(rs[j]) || rs[j] == '_') {
				j++
			}
			word := string(rs[i:j])
			upper := strings.ToUpper(word)
			switch {
			case sqlTypes[upper]:
				b.WriteString(u.paint(pal.Olive, word))
			case sqlKeywords[upper]:
				b.WriteString(u.paint(pal.Brass, word))
			case upper == "TRUE" || upper == "FALSE":
				b.WriteString(u.paint(pal.Bool, word))
			default:
				b.WriteString(u.paint(pal.Text, word))
			}
			i = j
		default:
			b.WriteString(u.paint(pal.Muted, string(r)))
			i++
		}
	}
	return b.String()
}

var shortcuts = [][2]string{
	{`\q, \quit`, "quit the shell"},
	{`\h, \help`, "show this help"},
	{`\dt, \tables`, "list tables"},
	{`\d TABLE`, "describe a table"},
	{`\vector`, "show a vector search example"},
	{`\about`, "show SoldierDB identity"},
	{`\reset, \cancel`, "clear unfinished input"},
	{`\clear, clear`, "clear the terminal"},
	{`\theme [MODE]`, "light, dark or auto colours"},
}

var helpExamples = []string{
	"CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT NOT NULL, age INTEGER);",
	"INSERT INTO users VALUES (1, 'Ada', 36);",
	"SELECT name, age FROM users WHERE age > 30 ORDER BY age DESC;",
	"BEGIN; ... COMMIT; / ROLLBACK;",
	"SHOW TABLES;",
	"DESCRIBE users;",
}

func (u *termUI) help() {
	if !u.fancy {
		fmt.Fprintln(u.out, "SoldierDB shell commands:")
		for _, s := range shortcuts {
			fmt.Fprintf(u.out, "  %-17s %s\n", s[0], s[1])
		}
		fmt.Fprintln(u.out, "\nSQL statements end with a semicolon. Examples:")
		for _, ex := range helpExamples {
			fmt.Fprintln(u.out, "  "+ex)
		}
		return
	}
	fmt.Fprintln(u.out)
	fmt.Fprintln(u.out, "  "+u.strong(pal.Muted2, "SHORTCUTS"))
	for _, s := range shortcuts {
		fmt.Fprintln(u.out, "  "+u.paint(pal.Olive, padRight(s[0], 18))+u.paint(pal.Text2, s[1]))
	}
	fmt.Fprintln(u.out)
	fmt.Fprintln(u.out, "  "+u.strong(pal.Muted2, "SQL")+u.paint(pal.Muted2, "  statements end with a semicolon"))
	for _, ex := range helpExamples {
		fmt.Fprintln(u.out, "  "+u.highlightSQL(ex))
	}
	fmt.Fprintln(u.out)
}

func (u *termUI) vectorExample() {
	lines := []string{
		"CREATE TABLE docs (id INTEGER PRIMARY KEY, embedding VECTOR(3));",
		"SELECT id FROM docs ORDER BY cosine_distance(embedding, VECTOR(1, 0, 0)) LIMIT 10;",
	}
	if !u.fancy {
		fmt.Fprintln(u.out, "Vector search example:")
		for _, l := range lines {
			fmt.Fprintln(u.out, "  "+l)
		}
		return
	}
	fmt.Fprintln(u.out, "  "+u.strong(pal.Muted2, "VECTOR SEARCH"))
	for _, l := range lines {
		fmt.Fprintln(u.out, "  "+u.highlightSQL(l))
	}
}

func (u *termUI) farewell(dbPath string) {
	if !u.fancy {
		return
	}
	fmt.Fprintln(u.out, u.paint(pal.Muted2, "■ session closed · "+filepath.Base(dbPath)+" stood down"))
}
