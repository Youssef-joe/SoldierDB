"""Replay a recorded soldierdb session through a small terminal emulator and
encode it to MP4 with ffmpeg.

Usage: render.py IN.json OUT.mp4 [--bare]

With --bare the video is just the terminal, with no window frame or page
around it, for embedding in a page that frames it itself.

The emulator covers the escapes the shell emits (cursor moves, erase, SGR
truecolour, save/restore, iTerm2 inline images), so the video shows the real
output with the badge image as an image-capable terminal draws it. Needs
Pillow, ffmpeg and macOS's Menlo font."""
import base64, io, json, re, subprocess, sys
from PIL import Image, ImageDraw, ImageFont

CAST, OUT = sys.argv[1], sys.argv[2]
BARE = "--bare" in sys.argv[3:]
W, H, FPS = 1920, 1080, 30
cast = json.load(open(CAST))
COLS, ROWS = cast["cols"], cast["rows"]

# Field-manual dark palette from the site.
PAGE = (0x1C, 0x1E, 0x14)
TERM_BG = (0x11, 0x12, 0x09)
BAR = (0x24, 0x27, 0x1A)
EDGE = (0x3A, 0x3E, 0x2B)
FG = (0xE9, 0xDF, 0xC1)
CURSOR = (0xD2, 0xA2, 0x4C)

SIZE = 28
REG = ImageFont.truetype("/System/Library/Fonts/Menlo.ttc", SIZE, index=0)
BOLD = ImageFont.truetype("/System/Library/Fonts/Menlo.ttc", SIZE, index=1)
FALLBACKS = [ImageFont.truetype(p, SIZE) for p in (
    "/System/Library/Fonts/Apple Symbols.ttf",
    "/System/Library/Fonts/Supplemental/Arial Unicode.ttf",
)]
CW = REG.getlength("M")
CH = 34
ASC = (CH - (REG.getmetrics()[0] + REG.getmetrics()[1])) // 2

TW, TH = int(CW * COLS), CH * ROWS
PADX, PADY, BARH = 28, 20, 0 if BARE else 46
WINW, WINH = TW + 2 * PADX, TH + 2 * PADY + BARH
if BARE:
    W, H = WINW + WINW % 2, WINH + WINH % 2  # even sizes for yuv420p
    WX = WY = 0
else:
    WX, WY = (W - WINW) // 2, (H - WINH) // 2
OX, OY = WX + PADX, WY + BARH + PADY


def _mask(font, ch):
    m = font.getmask(ch)
    return m.size, bytes(m)


def missing(font, ch):
    return _mask(font, ch) == _mask(font, "\uE000")


_font_cache = {}


def font_for(ch, bold):
    key = (ch, bold)
    if key not in _font_cache:
        f = BOLD if bold else REG
        if missing(f, ch):
            f = next((fb for fb in FALLBACKS if not missing(fb, ch)), f)
        _font_cache[key] = f
    return _font_cache[key]


# Box drawing: (up, down, left, right), drawn as lines so they join.
BOX = {"─": (0, 0, 1, 1), "│": (1, 1, 0, 0), "┌": (0, 1, 0, 1), "┐": (0, 1, 1, 0),
       "└": (1, 0, 0, 1), "┘": (1, 0, 1, 0), "├": (1, 1, 0, 1), "┤": (1, 1, 1, 0),
       "┬": (0, 1, 1, 1), "┴": (1, 0, 1, 1), "┼": (1, 1, 1, 1),
       "╭": (0, 1, 0, 1), "╮": (0, 1, 1, 0), "╰": (1, 0, 0, 1), "╯": (1, 0, 1, 0)}


class Term:
    def __init__(self):
        self.grid = [[None] * COLS for _ in range(ROWS)]
        self.x = self.y = 0
        self.fg, self.bg, self.bold = None, None, False
        self.saved = (0, 0)
        self.cursor = True
        self.images = []  # [row, col, Image]
        self.buf = ""

    def scroll(self):
        self.grid.pop(0)
        self.grid.append([None] * COLS)
        for im in self.images:
            im[0] -= 1
        self.images = [im for im in self.images if im[0] + 13 > 0]

    def put(self, ch):
        if self.x >= COLS:
            self.x = 0
            self.lf()
        self.grid[self.y][self.x] = (ch, self.fg, self.bg, self.bold)
        self.x += 1

    def lf(self):
        if self.y == ROWS - 1:
            self.scroll()
        else:
            self.y += 1

    def sgr(self, params):
        p = [int(v) if v else 0 for v in params.split(";")] if params else [0]
        i = 0
        while i < len(p):
            v = p[i]
            if v == 0:
                self.fg, self.bg, self.bold = None, None, False
            elif v == 1:
                self.bold = True
            elif v == 22:
                self.bold = False
            elif v in (38, 48) and i + 4 < len(p) + 1 and p[i + 1] == 2:
                c = tuple(p[i + 2:i + 5])
                if v == 38:
                    self.fg = c
                else:
                    self.bg = c
                i += 4
            elif v == 39:
                self.fg = None
            elif v == 49:
                self.bg = None
            i += 1

    def image(self, payload):
        args, _, data = payload.partition(":")
        opts = dict(kv.split("=", 1) for kv in args.split(";") if "=" in kv)
        w, h = int(opts.get("width", 10)), int(opts.get("height", 5))
        img = Image.open(io.BytesIO(base64.b64decode(data))).convert("RGBA")
        bw, bh = int(w * CW), h * CH
        s = min(bw / img.width, bh / img.height)
        img = img.resize((round(img.width * s), round(img.height * s)), Image.LANCZOS)
        self.images.append([self.y, self.x, img, w, h])

    def feed(self, s):
        s = self.buf + s
        self.buf = ""
        i = 0
        while i < len(s):
            c = s[i]
            if c == "\x1b":
                if i + 1 >= len(s):
                    self.buf = s[i:]
                    return
                n = s[i + 1]
                if n == "[":
                    m = re.match(r"\x1b\[([?0-9;]*)([A-Za-z])", s[i:])
                    if not m:
                        self.buf = s[i:]
                        return
                    self.csi(m.group(1), m.group(2))
                    i += m.end()
                    continue
                if n == "]":
                    m = re.match(r"\x1b\](.*?)(\x07|\x1b\\)", s[i:], re.S)
                    if not m:
                        self.buf = s[i:]
                        return
                    body = m.group(1)
                    if body.startswith("1337;File="):
                        self.image(body[len("1337;File="):])
                    i += m.end()
                    continue
                if n == "7":
                    self.saved = (self.x, self.y)
                elif n == "8":
                    self.x, self.y = self.saved
                i += 2
                continue
            if c == "\r":
                self.x = 0
            elif c == "\n":
                self.lf()
            elif c == "\b":
                self.x = max(0, self.x - 1)
            elif c == "\a" or c < " ":
                pass
            else:
                self.put(c)
            i += 1

    def csi(self, params, cmd):
        if params.startswith("?"):
            if params == "?25" and cmd in "lh":
                self.cursor = cmd == "h"
            return
        n = int(params.split(";")[0]) if params and params.split(";")[0] else None
        if cmd == "m":
            self.sgr(params)
        elif cmd == "A":
            self.y = max(0, self.y - (n or 1))
        elif cmd == "B":
            self.y = min(ROWS - 1, self.y + (n or 1))
        elif cmd == "C":
            self.x = min(COLS - 1, self.x + (n or 1))
        elif cmd == "D":
            self.x = max(0, self.x - (n or 1))
        elif cmd == "H":
            self.x = self.y = 0
        elif cmd == "K":
            if n == 2:
                self.grid[self.y] = [None] * COLS
            else:
                for x in range(self.x, COLS):
                    self.grid[self.y][x] = None
        elif cmd == "J":
            if n == 2:
                self.grid = [[None] * COLS for _ in range(ROWS)]
                self.images = []
            elif not n:
                for x in range(self.x, COLS):
                    self.grid[self.y][x] = None
                for y in range(self.y + 1, ROWS):
                    self.grid[y] = [None] * COLS
                self.images = [im for im in self.images if im[0] <= self.y]


def chrome():
    if BARE:
        return Image.new("RGB", (W, H), TERM_BG)
    img = Image.new("RGB", (W, H), PAGE)
    d = ImageDraw.Draw(img)
    d.rounded_rectangle([WX - 1, WY - 1, WX + WINW, WY + WINH], 16, fill=EDGE)
    d.rounded_rectangle([WX, WY, WX + WINW - 1, WY + WINH - 1], 15, fill=TERM_BG)
    d.rounded_rectangle([WX, WY, WX + WINW - 1, WY + BARH], 15, fill=BAR)
    d.rectangle([WX, WY + BARH - 15, WX + WINW - 1, WY + BARH], fill=BAR)
    for k, col in enumerate(((0xD0, 0x56, 0x4C), (0xD2, 0xA2, 0x4C), (0x97, 0xA8, 0x4A))):
        cx, cy = WX + 26 + k * 26, WY + BARH // 2
        d.ellipse([cx - 7, cy - 7, cx + 7, cy + 7], fill=col)
    title = "soldierdb"
    tf = ImageFont.truetype("/System/Library/Fonts/Menlo.ttc", 20)
    d.text((WX + WINW / 2 - tf.getlength(title) / 2, WY + BARH / 2 - 12), title, font=tf, fill=(0x9A, 0x92, 0x77))
    return img


BASE = chrome()


def render(t, cursor_on):
    img = BASE.copy()
    d = ImageDraw.Draw(img)
    for y, row in enumerate(t.grid):
        py = OY + y * CH
        for x, cell in enumerate(row):
            if cell is None:
                continue
            ch, fg, bg, bold = cell
            px = OX + x * CW
            x0, x1 = round(px), round(px + CW)
            fg = fg or FG
            if ch == "▀":
                d.rectangle([x0, py, x1 - 1, py + CH // 2 - 1], fill=fg)
                if bg:
                    d.rectangle([x0, py + CH // 2, x1 - 1, py + CH - 1], fill=bg)
                continue
            if ch == "▄":
                if bg:
                    d.rectangle([x0, py, x1 - 1, py + CH // 2 - 1], fill=bg)
                d.rectangle([x0, py + CH // 2, x1 - 1, py + CH - 1], fill=fg)
                continue
            if bg:
                d.rectangle([x0, py, x1 - 1, py + CH - 1], fill=bg)
            if ch == " ":
                continue
            if ch in BOX:
                u, dn, l, r = BOX[ch]
                cx, cy = round(px + CW / 2), py + CH // 2
                if l: d.line([x0, cy, cx, cy], fill=fg, width=2)
                if r: d.line([cx, cy, x1, cy], fill=fg, width=2)
                if u: d.line([cx, py, cx, cy], fill=fg, width=2)
                if dn: d.line([cx, cy, cx, py + CH], fill=fg, width=2)
                continue
            f = font_for(ch, bold)
            d.text((px, py + ASC), ch, font=f, fill=fg)
    for row, col, im, w, h in t.images:
        # The image covers its cell box and scrolls off the top with the text.
        bx, by = round(OX + col * CW), OY + row * CH
        d.rectangle([bx, max(OY, by), bx + round(w * CW) - 1, by + h * CH - 1], fill=TERM_BG)
        px, py = bx + (round(w * CW) - im.width) // 2, by + (h * CH - im.height) // 2
        cut = max(0, OY - py)
        if cut < im.height:
            part = im.crop((0, cut, im.width, im.height))
            img.paste(part, (px, py + cut), part)
    if t.cursor and cursor_on:
        cx = round(OX + t.x * CW)
        d.rectangle([cx, OY + t.y * CH + 3, cx + round(CW) - 1, OY + t.y * CH + CH - 3], fill=CURSOR)
    return img


events = cast["events"]
# Open on a plain shell prompt, type the command, then the real session.
INTRO = [(0.4, "\x1b[38;2;154;146;119m~ %\x1b[0m ")]
tt = 1.0
for ch in "soldierdb":
    INTRO.append((tt, ch))
    tt += 0.09
INTRO.append((tt + 0.35, "\r\n"))
shift = tt + 0.45
events = [[a, b] for a, b in INTRO] + [[a + shift, b] for a, b in events]

duration = events[-1][0]
ff = subprocess.Popen(["ffmpeg", "-y", "-loglevel", "error", "-f", "rawvideo", "-pix_fmt", "rgb24",
                       "-s", f"{W}x{H}", "-r", str(FPS), "-i", "-", "-c:v", "libx264", "-preset", "slow",
                       "-crf", "16", "-pix_fmt", "yuv420p", "-movflags", "+faststart", OUT],
                      stdin=subprocess.PIPE)
term = Term()
k, frame, last, last_key = 0, 0, None, None
while frame / FPS <= duration:
    now = frame / FPS
    changed = False
    while k < len(events) and events[k][0] <= now:
        term.feed(events[k][1])
        k += 1
        changed = True
    blink = int(now * 1.6) % 2 == 0 or changed
    key = (k, blink and term.cursor)
    if key != last_key:
        last = render(term, blink).tobytes()
        last_key = key
    ff.stdin.write(last)
    frame += 1
ff.stdin.close()
ff.wait()
print(f"{frame} frames, {duration:.1f}s -> {OUT}")
