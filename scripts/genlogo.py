#!/usr/bin/env python3
"""Turn the SoldierDB badge (site/logo.svg) into logo data for the shells.

The badge is the logo on the landing page. The shells show it two ways:

* As terminal pixels drawn with half blocks: each cell shows two pixels, the
  top one as the foreground of "▀" and the bottom one as its background. This
  works in any colour terminal and is what the boot animation plays.
* As a real image, for terminals that can display one (iTerm2, WezTerm,
  kitty, Ghostty, VS Code with images enabled). The image is a PNG rendered
  from the same SVG, embedded as base64.

Each pixel carries its final colour, the colour of whatever lies beneath its
top layer, the layer it belongs to and an "order" from 0 to 255 that says when
it appears within that layer (the sweep of the ring, the fill of the disc,
the rise of the cylinder, and so on).

Outputs, from one source:

    cmd/soldierdb/logo_gen.go
    clients/rust/src/logo_gen.rs
    clients/cpp/src/logo_gen.hpp

Requires Pillow (pip install pillow). Run from the repository root:

    python3 scripts/genlogo.py
"""

import base64
import io
import math
import os
import re
import xml.etree.ElementTree as ET

from PIL import Image, ImageDraw

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
SVG = os.path.join(ROOT, "site", "logo.svg")

PIXELS = 26          # terminal pixels across (and down); 26 columns x 13 rows
IMAGE_PX = 256       # size of the PNG shown by image-capable terminals
SUPERSAMPLE = 8

# Layers, bottom to top. The order of the SVG elements maps onto these.
LAYERS = ["none", "ring", "disc", "dial", "body", "helmet", "strap", "star"]
L = {name: i for i, name in enumerate(LAYERS)}
ELEMENT_LAYERS = [
    "ring",    # gold outer circle
    "disc",    # olive inner circle
    "dial",    # dashed ring
    "body",    # cylinder body
    "body",    # cylinder band
    "body",    # cylinder band (zero width in the SVG, skipped)
    "body",    # cylinder rim
    "helmet",  # dome
    "helmet",  # brim
    "helmet",  # highlight
    "strap",   # chin strap
    "star",    # rank star
]


# --- SVG geometry ---------------------------------------------------------------

def parse_path(d):
    """Flatten an SVG path (M L H V C S Z, absolute or relative) into polylines
    and report whether each one is closed."""
    toks = re.findall(r"[MmLlHhVvCcSsZz]|-?(?:\d+\.?\d*|\.\d+)", d)
    subs, cur, x, y, cmd, i = [], None, 0.0, 0.0, None, 0
    last_ctrl = None

    def num():
        nonlocal i
        v = float(toks[i])
        i += 1
        return v

    def cubic(x0, y0, c1, c2, end):
        for k in range(1, 33):
            t = k / 32
            mt = 1 - t
            cur[0].append((
                mt**3 * x0 + 3 * mt * mt * t * c1[0] + 3 * mt * t * t * c2[0] + t**3 * end[0],
                mt**3 * y0 + 3 * mt * mt * t * c1[1] + 3 * mt * t * t * c2[1] + t**3 * end[1],
            ))

    while i < len(toks):
        if re.match(r"[A-Za-z]", toks[i]):
            cmd = toks[i]
            i += 1
            if cmd in "Zz":
                cur[0].append(cur[0][0])
                cur[1] = True
                x, y = cur[0][0]
                continue
        rel = cmd.islower()
        if cmd in "Mm":
            nx, ny = num(), num()
            if rel:
                nx, ny = x + nx, y + ny
            x, y = nx, ny
            cur = [[(x, y)], False]
            subs.append(cur)
            cmd = "l" if rel else "L"
            last_ctrl = None
        elif cmd in "Ll":
            nx, ny = num(), num()
            if rel:
                nx, ny = x + nx, y + ny
            x, y = nx, ny
            cur[0].append((x, y))
            last_ctrl = None
        elif cmd in "Hh":
            v = num()
            x = x + v if rel else v
            cur[0].append((x, y))
            last_ctrl = None
        elif cmd in "Vv":
            v = num()
            y = y + v if rel else v
            cur[0].append((x, y))
            last_ctrl = None
        elif cmd in "Cc":
            p = [num() for _ in range(6)]
            if rel:
                p = [p[0] + x, p[1] + y, p[2] + x, p[3] + y, p[4] + x, p[5] + y]
            cubic(x, y, p[0:2], p[2:4], p[4:6])
            last_ctrl = (p[2], p[3])
            x, y = p[4], p[5]
        elif cmd in "Ss":
            p = [num() for _ in range(4)]
            if rel:
                p = [p[0] + x, p[1] + y, p[2] + x, p[3] + y]
            c1 = (2 * x - last_ctrl[0], 2 * y - last_ctrl[1]) if last_ctrl else (x, y)
            cubic(x, y, c1, p[0:2], p[2:4])
            last_ctrl = (p[0], p[1])
            x, y = p[2], p[3]
    return [(pts, closed) for pts, closed in subs]


def ellipse_points(cx, cy, rx, ry, n=360):
    return [(cx + rx * math.cos(2 * math.pi * k / n), cy + ry * math.sin(2 * math.pi * k / n))
            for k in range(n + 1)]


def densify(pts, step=0.05):
    out = [pts[0]]
    for a, b in zip(pts, pts[1:]):
        n = max(1, int(math.dist(a, b) / step))
        out += [(a[0] + (b[0] - a[0]) * k / n, a[1] + (b[1] - a[1]) * k / n) for k in range(1, n + 1)]
    return out


def dash(pts, pattern):
    """Split a polyline into the "on" pieces of a dash pattern."""
    pts = densify(pts, 0.05)
    pieces, on, left, idx = [[pts[0]]], True, pattern[0], 0
    for a, b in zip(pts, pts[1:]):
        left -= math.dist(a, b)
        if on:
            pieces[-1].append(b)
        if left <= 0:
            idx = (idx + 1) % len(pattern)
            left = pattern[idx]
            on = not on
            if on:
                pieces.append([b])
    return [p for p in pieces if len(p) > 1]


def hex_color(s):
    s = s.lstrip("#")
    if len(s) == 3:
        s = "".join(ch * 2 for ch in s)
    return tuple(int(s[i:i + 2], 16) for i in (0, 2, 4))


def load_elements():
    """Each drawable element as (layer, fill polygons, stroke polylines, ...)."""
    ns = "{http://www.w3.org/2000/svg}"
    root = ET.parse(SVG).getroot()
    elems = [e for e in root if e.tag in (ns + "circle", ns + "ellipse", ns + "path")]
    if len(elems) != len(ELEMENT_LAYERS):
        raise SystemExit(f"{SVG}: expected {len(ELEMENT_LAYERS)} shapes, found {len(elems)}; "
                         "update ELEMENT_LAYERS to match the new logo")
    out = []
    for e, layer in zip(elems, ELEMENT_LAYERS):
        tag = e.tag[len(ns):]
        if tag == "circle":
            r = float(e.get("r"))
            subs = [(ellipse_points(float(e.get("cx")), float(e.get("cy")), r, r), True)]
        elif tag == "ellipse":
            subs = [(ellipse_points(float(e.get("cx")), float(e.get("cy")),
                                    float(e.get("rx")), float(e.get("ry"))), True)]
        else:
            subs = parse_path(e.get("d"))
        fill = e.get("fill")
        stroke = e.get("stroke")
        width = float(e.get("stroke-width", "0") or 0)
        out.append({
            "layer": layer,
            "subs": subs,
            # An unfilled path still fills unless it says fill="none"; the
            # badge's open paths all say so.
            "fill": None if fill in (None, "none") else hex_color(fill),
            "stroke": None if stroke in (None, "none") or width <= 0 else hex_color(stroke),
            "width": width,
            "opacity": float(e.get("stroke-opacity", "1")),
            "dash": [float(v) for v in e.get("stroke-dasharray", "").replace(",", " ").split()],
        })
    return out


# --- rasterising ------------------------------------------------------------------

def masks(elements, size, ss):
    """Coverage masks (0..1 per output pixel) for every fill and stroke."""
    scale = size * ss / 128.0
    big = size * ss
    shapes = []
    for el in elements:
        if el["fill"]:
            m = Image.new("L", (big, big), 0)
            d = ImageDraw.Draw(m)
            for pts, _ in el["subs"]:
                d.polygon([(x * scale, y * scale) for x, y in densify(pts, 0.2)], fill=255)
            shapes.append((el["layer"], m.resize((size, size), Image.BOX), el["fill"], 1.0))
        if el["stroke"]:
            m = Image.new("L", (big, big), 0)
            d = ImageDraw.Draw(m)
            r = el["width"] * scale / 2
            for pts, _ in el["subs"]:
                runs = dash(pts, el["dash"]) if el["dash"] else [pts]
                for run in runs:
                    for x, y in densify(run, 0.08):
                        X, Y = x * scale, y * scale
                        d.ellipse([X - r, Y - r, X + r, Y + r], fill=255)
            shapes.append((el["layer"], m.resize((size, size), Image.BOX), el["stroke"], el["opacity"]))
    return shapes


def composite(shapes, px, py, upto=None):
    """Colour and alpha of a pixel, optionally only from layers below `upto`."""
    r = g = b = a = 0.0
    for layer, m, col, op in shapes:
        if upto is not None and L[layer] >= upto:
            continue
        cov = m.getpixel((px, py)) / 255 * op
        if cov <= 0:
            continue
        r = r * (1 - cov) + col[0] * cov
        g = g * (1 - cov) + col[1] * cov
        b = b * (1 - cov) + col[2] * cov
        a = a * (1 - cov) + cov
    return (r, g, b, a)


def pack(c):
    r, g, b, a = c
    if a <= 0:
        return 0
    return (round(r / a) << 16) | (round(g / a) << 8) | round(b / a)


def order_for(layer, x, y):
    """When a pixel appears within its layer, 0..1, in SVG units."""
    cx = cy = 64.0
    angle = (math.atan2(x - cx, -(y - cy)) / (2 * math.pi)) % 1.0  # clockwise from the top
    if layer in ("ring", "dial"):
        return angle
    if layer == "disc":
        return min(1.0, math.hypot(x - cx, y - cy) / 56.0)  # grows from the centre
    if layer == "body":
        return min(1.0, max(0.0, (106.0 - y) / 48.0))  # fills from the bottom
    if layer == "strap":
        return min(1.0, max(0.0, (x - 40.0) / 48.0))  # buckles left to right
    return 0.0


def rasterise_pixels(elements):
    shapes = masks(elements, PIXELS, SUPERSAMPLE)
    pixels = []
    for py in range(PIXELS):
        for px in range(PIXELS):
            final = composite(shapes, px, py)
            if final[3] < 0.5:
                pixels.append((0, 0, 0, 0))
                continue
            # The top layer is the highest one that visibly touches the pixel.
            top = "ring"
            for layer, m, _, op in shapes:
                if m.getpixel((px, py)) / 255 * op >= 0.12:
                    top = layer if L[layer] >= L[top] else top
            under = composite(shapes, px, py, upto=L[top])
            x, y = (px + 0.5) * 128 / PIXELS, (py + 0.5) * 128 / PIXELS
            order = round(order_for(top, x, y) * 255)
            pixels.append((pack(final), pack(under) if under[3] >= 0.5 else 0, L[top], order))
    return pixels


def render_png(elements):
    shapes = masks(elements, IMAGE_PX, 4)
    img = Image.new("RGBA", (IMAGE_PX, IMAGE_PX))
    for py in range(IMAGE_PX):
        for px in range(IMAGE_PX):
            r, g, b, a = composite(shapes, px, py)
            if a > 0:
                img.putpixel((px, py), (round(r / a), round(g / a), round(b / a), round(a * 255)))
    buf = io.BytesIO()
    img.save(buf, "PNG", optimize=True)
    return buf.getvalue()


# --- output -------------------------------------------------------------------------

HEADER = "Code generated by scripts/genlogo.py from site/logo.svg. DO NOT EDIT."
LAYER_DOC = ("Layers: " + ", ".join(f"{i} {name}" for i, name in enumerate(LAYERS)) + ".")


def rows_of(items, n):
    for k in range(0, len(items), n):
        yield items[k:k + n]


def b64_lines(data, width=96):
    s = base64.b64encode(data).decode()
    return [s[k:k + width] for k in range(0, len(s), width)]


def write(path, text):
    with open(os.path.join(ROOT, path), "w") as f:
        f.write(text)


def write_go(pixels, png):
    body = "\n".join("\t" + " ".join(f"{{0x{c:06x}, 0x{u:06x}, {l}, {o}}}," for c, u, l, o in row)
                     for row in rows_of(pixels, 4))
    b64 = "\n".join(f'\t"{line}" +' for line in b64_lines(png))[:-2]
    write("cmd/soldierdb/logo_gen.go", f"""// {HEADER}

package main

// {LAYER_DOC}
// Pixels are row-major: final colour, colour beneath the top layer, layer,
// order. Each terminal row shows two pixel rows.
const logoSize = {PIXELS}

var logoPixels = [logoSize * logoSize]logoPixel{{
{body}
}}

// logoPNG is the badge rendered at {IMAGE_PX}x{IMAGE_PX}, base64-encoded, for terminals
// that display images.
const logoPNG = "" +
{b64}
""")


def write_rust(pixels, png):
    body = "\n".join("    " + " ".join(f"(0x{c:06x}, 0x{u:06x}, {l}, {o})," for c, u, l, o in row)
                     for row in rows_of(pixels, 4))
    b64 = "\n".join(f'    "{line}",' for line in b64_lines(png))
    write("clients/rust/src/logo_gen.rs", f"""// {HEADER}
//
// {LAYER_DOC}
// Pixels are row-major (final colour, colour beneath the top layer, layer,
// order); each terminal row shows two pixel rows.

pub const LOGO_SIZE: usize = {PIXELS};

#[rustfmt::skip]
pub static LOGO_PIXELS: [(u32, u32, u8, u8); LOGO_SIZE * LOGO_SIZE] = [
{body}
];

/// The badge rendered at {IMAGE_PX}x{IMAGE_PX}, base64-encoded, for terminals that display
/// images. Concatenate the pieces.
#[rustfmt::skip]
pub static LOGO_PNG: &[&str] = &[
{b64}
];
""")


def write_cpp(pixels, png):
    body = "\n".join("    " + " ".join(f"{{0x{c:06x}, 0x{u:06x}, {l}, {o}}}," for c, u, l, o in row)
                     for row in rows_of(pixels, 4))
    b64 = "\n".join(f'    "{line}"' for line in b64_lines(png))
    write("clients/cpp/src/logo_gen.hpp", f"""// {HEADER}
//
// {LAYER_DOC}
// Pixels are row-major (final colour, colour beneath the top layer, layer,
// order); each terminal row shows two pixel rows.
#pragma once

#include <cstdint>

namespace soldierdb_ui {{

struct LogoPixel {{
    std::uint32_t color;
    std::uint32_t under;
    std::uint8_t layer;
    std::uint8_t order;
}};

inline constexpr int logo_size = {PIXELS};

inline constexpr LogoPixel logo_pixels[logo_size * logo_size] = {{
{body}
}};

// The badge rendered at {IMAGE_PX}x{IMAGE_PX}, base64-encoded, for terminals that display images.
inline constexpr const char* logo_png =
{b64};

}} // namespace soldierdb_ui
""")


if __name__ == "__main__":
    import sys
    elements = load_elements()
    if len(sys.argv) > 1 and sys.argv[1] == "--preview":
        # python3 scripts/genlogo.py --preview OUT.png [SIZE ...]: compare pixel sizes.
        out, sizes = sys.argv[2], [int(s) for s in sys.argv[3:]] or [PIXELS]
        tiles = []
        for size in sizes:
            PIXELS = size
            px = rasterise_pixels(elements)
            cw, ch = 10, 10
            img = Image.new("RGB", (size * cw + 20, size * ch + 20), (30, 30, 30))
            d = ImageDraw.Draw(img)
            for k, (c, _, _, _) in enumerate(px):
                if c or px[k][2]:
                    x, y = k % size, k // size
                    d.rectangle([10 + x * cw, 10 + y * ch, 10 + x * cw + cw - 1, 10 + y * ch + ch - 1],
                                fill=((c >> 16) & 255, (c >> 8) & 255, c & 255))
            tiles.append(img)
        sheet = Image.new("RGB", (sum(t.width for t in tiles), max(t.height for t in tiles)), (30, 30, 30))
        x = 0
        for t in tiles:
            sheet.paste(t, (x, 0))
            x += t.width
        sheet.save(out)
        raise SystemExit(0)
    pixels = rasterise_pixels(elements)
    png = render_png(elements)
    write_go(pixels, png)
    write_rust(pixels, png)
    write_cpp(pixels, png)
    print(f"logo: {PIXELS}x{PIXELS} pixels ({PIXELS} columns x {PIXELS // 2} rows), PNG {len(png)} bytes")
