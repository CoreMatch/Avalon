#!/usr/bin/env python3
"""Generate the Avalon logo asset set from the construction geometry.

Canonical source: this script + brand/master/*.svg.
Everything under svg/, png/, favicon/ and print/ is generated; do not edit by hand.
"""
from __future__ import annotations

import hashlib
import json
import math
import re
import struct
from pathlib import Path

import cairosvg
from fontTools.pens.boundsPen import BoundsPen
from fontTools.pens.svgPathPen import SVGPathPen
from fontTools.pens.transformPen import TransformPen
from fontTools.ttLib import TTFont
from PIL import Image

BRAND = Path(__file__).resolve().parents[1]
REPO = BRAND.parent

PRODUCT = "avalon"
NAME = "Avalon"
VERSION = "1.0.0"
UPDATED = "2026-12-02"

PRIMARY = "#0F766E"
INK = "#14181F"
PAPER = "#F4F7F9"
MONO = "#000000"

# Master canvas
CANVAS = 1000
GRID = 20
LIVE = 800

# Symbol construction (all coordinates are 20 U multiples)
S = 80                 # stroke width
SYM_H = 720            # visual height / width (keyline square 720)
A_TOP = 180            # path y of the flat top; stroke outer top = 140
A_FLAT = 120           # flat-top width
A_FOOT = 820           # legs end inside the waterline
WATER_Y = 780          # waterline top; bottom = 860
WATER_X = 140
WATER_W = 720
BAR_X = 340
BAR_Y = 520
BAR_W = 320
BAR_H = 80

# Wordmark
FONT_PATH = "/usr/share/fonts/google-noto/NotoSans-SemiBold.ttf"
FONT_NAME = "Noto Sans SemiBold"
FONT_LICENSE = "SIL Open Font License 1.1"
WORD = "AVALON"
CAP = 320              # C
TRACKING = 0.02        # +2 %
GAP = 0.5 * CAP        # G = 160
STACK_GAP = 0.4 * CAP  # Gs = 128

# Lockup canvases (computed from the wordmark, rounded up to 20 U)
H_W = 2740
H_H = 740
S_W = 1860
S_H = 1180

SYMBOL_SIZES = [16, 24, 32, 48, 64, 128, 256, 512, 1024]
HORIZONTAL_SIZES = [96, 160, 320, 640, 1280]
STACKED_SIZES = [64, 96, 192, 384, 768]
VARIANTS = {
    "primary-color": (PRIMARY, INK),
    "mono-black": (MONO, MONO),
    "reverse-white": (PAPER, PAPER),
}


def num(v: float) -> str:
    s = f"{v:.2f}".rstrip("0").rstrip(".")
    return "0" if s in ("", "-0") else s


def clean_path(d: str) -> str:
    return re.sub(r"-?\d+\.\d+", lambda m: num(float(m.group())), d)


def outline_wordmark() -> tuple[str, float, float, float]:
    f = TTFont(FONT_PATH)
    upm = f["head"].unitsPerEm
    cap = f["OS/2"].sCapHeight
    cmap = f.getBestCmap()
    gs = f.getGlyphSet()
    s = CAP / cap
    x = 0.0
    parts: list[str] = []
    minx, maxx, miny, maxy = 1e9, -1e9, 1e9, -1e9
    for i, ch in enumerate(WORD):
        gn = cmap[ord(ch)]
        pen = SVGPathPen(gs)
        gs[gn].draw(TransformPen(pen, (s, 0, 0, -s, x, 0)))
        parts.append(pen.getCommands())
        bp = BoundsPen(gs)
        gs[gn].draw(bp)
        x0, y0, x1, y1 = bp.bounds
        minx = min(minx, x + x0 * s)
        maxx = max(maxx, x + x1 * s)
        miny = min(miny, -y1 * s)
        maxy = max(maxy, -y0 * s)
        x += f["hmtx"][gn][0] * s
        if i != len(WORD) - 1:
            x += TRACKING * upm * s
    return clean_path(" ".join(parts)), maxx - minx, miny, maxy


WORD_D, WORD_W, WORD_TOP, WORD_BOTTOM = outline_wordmark()


def symbol_body(fill: str) -> str:
    left = int(500 - A_FLAT / 2)
    right = int(500 + A_FLAT / 2)
    return (
        f'<g id="avalon-symbol">\n'
        f'  <rect id="avalon-waterline" x="{WATER_X}" y="{WATER_Y}" width="{WATER_W}" height="{S}" fill="{fill}"/>\n'
        f'  <rect id="avalon-crossbar" x="{BAR_X}" y="{BAR_Y}" width="{BAR_W}" height="{BAR_H}" fill="{fill}"/>\n'
        f'  <path id="avalon-legs" d="M 280 {A_FOOT} L {left} {A_TOP} L {right} {A_TOP} L 720 {A_FOOT}" '
        f'fill="none" stroke="{fill}" stroke-width="{S}" stroke-linejoin="miter" stroke-linecap="butt"/>\n'
        f'</g>'
    )


def wordmark_body(fill: str, x: float, baseline: float) -> str:
    return (
        f'<g id="avalon-wordmark-group" transform="translate({num(x)},{num(baseline)})">'
        f'<path id="avalon-wordmark" d="{WORD_D}" fill="{fill}"/></g>'
    )


def svg_doc(w: float, h: float, body: str, label: str = NAME) -> str:
    return (
        '<?xml version="1.0" encoding="UTF-8"?>\n'
        f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {num(w)} {num(h)}" '
        f'width="{num(w)}" height="{num(h)}" role="img" aria-label="{label}">\n'
        f'<title>{label}</title>\n{body}\n</svg>\n'
    )


def symbol_svg(fill: str) -> str:
    return svg_doc(CANVAS, CANVAS, symbol_body(fill))


def horizontal_svg(sym_fill: str, word_fill: str) -> str:
    # Ink box: 720 x 720 at (px, py); wordmark baseline = py + 720.
    W = SYM_H + GAP + WORD_W
    H = SYM_H + max(0.0, WORD_BOTTOM)
    px = (H_W - W) / 2
    py = (H_H - H) / 2
    body = (
        f'<g transform="translate({num(px - WATER_X)},{num(py - 140)})">{symbol_body(sym_fill)}</g>\n'
        + wordmark_body(word_fill, px + SYM_H + GAP, py + SYM_H)
    )
    return svg_doc(H_W, H_H, body)


def stacked_svg(sym_fill: str, word_fill: str) -> str:
    ink_h = WORD_BOTTOM - WORD_TOP
    H = SYM_H + STACK_GAP + ink_h
    sy = (S_H - H) / 2
    sx = (S_W - SYM_H) / 2
    wx = (S_W - WORD_W) / 2
    wy = sy + SYM_H + STACK_GAP - WORD_TOP
    body = (
        f'<g transform="translate({num(sx - WATER_X)},{num(sy - 140)})">{symbol_body(sym_fill)}</g>\n'
        + wordmark_body(word_fill, wx, wy)
    )
    return svg_doc(S_W, S_H, body)


def pixel_symbol_svg(size: int, fill: str) -> str:
    """Dedicated 16/24/32 px redraw. Integer coordinates, snapped stroke."""
    if size == 16:
        plinth = (2, 13, 12, 2)
        legs = "M 4 14 L 7 2 L 9 2 L 12 14"
        stroke = 2
        bar = (5, 8, 6, 2)
    elif size == 24:
        plinth = (3, 20, 18, 2)
        legs = "M 7 21 L 10 4 L 14 4 L 17 21"
        stroke = 2
        bar = (8, 13, 8, 2)
    elif size == 32:
        plinth = (4, 27, 24, 3)
        legs = "M 9 28 L 13 5 L 19 5 L 23 28"
        stroke = 3
        bar = (11, 18, 10, 3)
    else:
        raise ValueError(size)
    x, y, w, h = plinth
    bx, by, bw, bh = bar
    body = (
        f'<g id="avalon-symbol">\n'
        f'  <rect id="avalon-waterline" x="{x}" y="{y}" width="{w}" height="{h}" fill="{fill}"/>\n'
        f'  <rect id="avalon-crossbar" x="{bx}" y="{by}" width="{bw}" height="{bh}" fill="{fill}"/>\n'
        f'  <path id="avalon-legs" d="{legs}" fill="none" stroke="{fill}" stroke-width="{stroke}" '
        f'stroke-linejoin="miter" stroke-linecap="butt"/>\n'
        f'</g>'
    )
    return (
        '<?xml version="1.0" encoding="UTF-8"?>\n'
        f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {size} {size}" width="{size}" height="{size}" '
        f'role="img" aria-label="{NAME} pixel {size}">\n<title>{NAME} pixel {size}</title>\n'
        f'<g shape-rendering="crispEdges">{body}</g>\n</svg>\n'
    )


def centered_symbol_svg(size: int, side: int, bg: str | None, fg: str) -> str:
    scale = side / SYM_H
    tx = (size - side) / 2 - WATER_X * scale
    ty = (size - side) / 2 - 140 * scale
    bg_rect = f'<rect width="{size}" height="{size}" fill="{bg}"/>\n' if bg else ""
    body = f'{bg_rect}<g transform="translate({num(tx)},{num(ty)}) scale({num(scale)})">{symbol_body(fg)}</g>'
    return svg_doc(size, size, body, f"{NAME} icon {size}")


def render_png(svg: str, path: Path, width: int, height: int | None = None) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    cairosvg.svg2png(bytestring=svg.encode(), write_to=str(path), output_width=width, output_height=height)


def write(path: Path, text: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text, encoding="utf-8")


def main() -> None:
    for sub in ("master", "svg", "png", "favicon", "print", "scripts"):
        (BRAND / sub).mkdir(parents=True, exist_ok=True)

    # Masters (primary-color is the canonical master)
    write(BRAND / "master" / f"{PRODUCT}-symbol-master.svg", symbol_svg(PRIMARY))
    write(BRAND / "master" / f"{PRODUCT}-horizontal-master.svg", horizontal_svg(PRIMARY, INK))
    write(BRAND / "master" / f"{PRODUCT}-stacked-master.svg", stacked_svg(PRIMARY, INK))

    # SVG variants
    for variant, (sym_fill, word_fill) in VARIANTS.items():
        write(BRAND / "svg" / f"{PRODUCT}-symbol-{variant}.svg", symbol_svg(sym_fill))
        write(BRAND / "svg" / f"{PRODUCT}-horizontal-{variant}.svg", horizontal_svg(sym_fill, word_fill))
        write(BRAND / "svg" / f"{PRODUCT}-stacked-{variant}.svg", stacked_svg(sym_fill, word_fill))

    # PNGs
    for variant, (sym_fill, word_fill) in VARIANTS.items():
        # symbol
        for size in SYMBOL_SIZES:
            p = BRAND / "png" / f"{PRODUCT}-symbol-{variant}-{size}.png"
            if size in (16, 24, 32):
                svg = pixel_symbol_svg(size, sym_fill)
            else:
                svg = symbol_svg(sym_fill)
            render_png(svg, p, size, size)
        # horizontal
        for size in HORIZONTAL_SIZES:
            p = BRAND / "png" / f"{PRODUCT}-horizontal-{variant}-{size}.png"
            render_png(horizontal_svg(sym_fill, word_fill), p, size, round(H_H / H_W * size))
        # stacked
        for size in STACKED_SIZES:
            p = BRAND / "png" / f"{PRODUCT}-stacked-{variant}-{size}.png"
            render_png(stacked_svg(sym_fill, word_fill), p, size, round(S_H / S_W * size))

    # Favicon + platform icons
    fav = BRAND / "favicon"
    p16 = fav / "avalon-favicon-16.tmp.png"
    p32 = fav / "avalon-favicon-32.tmp.png"
    p48 = fav / "avalon-favicon-48.tmp.png"
    render_png(pixel_symbol_svg(16, PRIMARY), p16, 16, 16)
    render_png(pixel_symbol_svg(32, PRIMARY), p32, 32, 32)
    render_png(symbol_svg(PRIMARY), p48, 48, 48)
    # ICO with PNG-compressed frames: 16/32 dedicated pixel redraws, 48 vector master.
    frames = [(16, 16, p16.read_bytes()), (32, 32, p32.read_bytes()), (48, 48, p48.read_bytes())]
    header = struct.pack("<HHH", 0, 1, len(frames))
    offset = 6 + 16 * len(frames)
    entries = b""
    payload = b""
    for w, h, data in frames:
        entries += struct.pack("<BBBBHHII", w % 256, h % 256, 0, 0, 1, 32, len(data), offset)
        offset += len(data)
        payload += data
    (fav / "favicon.ico").write_bytes(header + entries + payload)
    for p in (p16, p32, p48):
        p.unlink()

    render_png(centered_symbol_svg(180, 126, PAPER, PRIMARY), fav / f"{PRODUCT}-appicon-180.png", 180, 180)
    render_png(centered_symbol_svg(192, 108, PRIMARY, PAPER), fav / f"{PRODUCT}-maskable-192.png", 192, 192)
    render_png(centered_symbol_svg(512, 289, PRIMARY, PAPER), fav / f"{PRODUCT}-maskable-512.png", 512, 512)

    # Print
    print_h = svg_doc(H_W, H_H, horizontal_svg_body(PRIMARY, INK))
    print_h = print_h.replace(f'width="{num(H_W)}" height="{num(H_H)}"',
                              f'width="160mm" height="{num(160 * H_H / H_W)}mm"')
    cairosvg.svg2pdf(bytestring=print_h.encode(), write_to=str(BRAND / "print" / f"{PRODUCT}-horizontal-primary-color.pdf"))
    print_s = svg_doc(CANVAS, CANVAS, symbol_body(PRIMARY))
    print_s = print_s.replace(f'width="{num(CANVAS)}" height="{num(CANVAS)}"', 'width="60mm" height="60mm"')
    cairosvg.svg2eps(bytestring=print_s.encode(), write_to=str(BRAND / "print" / f"{PRODUCT}-symbol-primary-color.eps"))

    # Manifest
    files = []
    def add(path: Path, typ: str, lockup: str, variant: str, size: int | None = None) -> None:
        rel = path.relative_to(BRAND).as_posix()
        item = {
            "path": rel,
            "type": typ,
            "lockup": lockup,
            "variant": variant,
            "sha256": hashlib.sha256(path.read_bytes()).hexdigest(),
        }
        if size is not None:
            item["size"] = size
        files.append(item)

    for name, lockup in ((f"{PRODUCT}-symbol-master.svg", "symbol"),
                         (f"{PRODUCT}-horizontal-master.svg", "horizontal"),
                         (f"{PRODUCT}-stacked-master.svg", "stacked")):
        add(BRAND / "master" / name, "svg", lockup, "primary-color")
    for variant in VARIANTS:
        for lockup in ("symbol", "horizontal", "stacked"):
            add(BRAND / "svg" / f"{PRODUCT}-{lockup}-{variant}.svg", "svg", lockup, variant)
    for variant in VARIANTS:
        for size in SYMBOL_SIZES:
            add(BRAND / "png" / f"{PRODUCT}-symbol-{variant}-{size}.png", "png", "symbol", variant, size)
        for size in HORIZONTAL_SIZES:
            add(BRAND / "png" / f"{PRODUCT}-horizontal-{variant}-{size}.png", "png", "horizontal", variant, size)
        for size in STACKED_SIZES:
            add(BRAND / "png" / f"{PRODUCT}-stacked-{variant}-{size}.png", "png", "stacked", variant, size)
    add(fav / "favicon.ico", "ico", "symbol", "primary-color", 48)
    add(fav / f"{PRODUCT}-appicon-180.png", "png", "symbol", "primary-color", 180)
    add(fav / f"{PRODUCT}-maskable-192.png", "png", "symbol", "reverse-white", 192)
    add(fav / f"{PRODUCT}-maskable-512.png", "png", "symbol", "reverse-white", 512)
    add(BRAND / "print" / f"{PRODUCT}-horizontal-primary-color.pdf", "pdf", "horizontal", "primary-color")
    add(BRAND / "print" / f"{PRODUCT}-symbol-primary-color.eps", "eps", "symbol", "primary-color")

    manifest = {
        "id": PRODUCT,
        "name": NAME,
        "version": VERSION,
        "updated": UPDATED,
        "canonicalPath": str(BRAND) + "/",
        "canvas": CANVAS,
        "grid": GRID,
        "liveArea": LIVE,
        "keyline": "square",
        "stroke": S,
        "cornerRadius": 0,
        "symbol": {"height": SYM_H, "width": SYM_H},
        "wordmark": {
            "capHeight": CAP,
            "tracking": TRACKING * 100,
            "outlined": True,
            "font": FONT_NAME,
            "fontLicense": FONT_LICENSE,
        },
        "ratio": {"symbolToCap": SYM_H / CAP, "gap": GAP / CAP},
        "stackedGap": STACK_GAP / CAP,
        "clearSpace": {"unit": "capHeight", "value": 1.0, "minPx": 4},
        "minSize": {
            "horizontal": 160,
            "horizontalSmall": 96,
            "stacked": 64,
            "symbol": 24,
            "favicon": 16,
        },
        "colors": {"primary": PRIMARY, "ink": INK, "paper": PAPER, "accent": None},
        "variants": list(VARIANTS),
        "backgroundRestrictions": {
            "primary-color-symbol": ["#FFFFFF", "#F5F5F5", "#000000", "#111111", "#0A0C10"],
            "primary-color-lockup": ["#FFFFFF", "#F5F5F5"],
            "mono-black": ["#FFFFFF", "#F5F5F5", "#808080"],
            "reverse-white-lockup": ["#000000", "#111111", "#0A0C10"],
            "reverse-white-symbol": ["#000000", "#111111", "#808080", "#0A0C10"],
            "midGray": "primary-color fails 3:1 on #808080; do not use it on 50% gray",
        },
        "files": files,
        "deprecated": False,
        "owners": {"product": "待指定", "design": "待指定", "brand": "待指定", "legal": "待指定"},
        "approvals": [
            {"date": UPDATED, "role": "design", "result": "proposed"},
            {"date": UPDATED, "role": "brand", "result": "pending"},
            {"date": UPDATED, "role": "product", "result": "pending"},
            {"date": UPDATED, "role": "legal", "result": "pending"},
        ],
    }
    write(BRAND / f"{PRODUCT}-manifest.json", json.dumps(manifest, ensure_ascii=False, indent=2) + "\n")

    print(f"generated {len(files)} asset files")
    print(f"wordmark width={WORD_W:.2f} top={WORD_TOP:.2f} bottom={WORD_BOTTOM:.2f}")
    print(f"horizontal={H_W}x{H_H} stacked={S_W}x{S_H} H/C={SYM_H/CAP:.2f}")


def horizontal_svg_body(sym_fill: str, word_fill: str) -> str:
    W = SYM_H + GAP + WORD_W
    H = SYM_H + max(0.0, WORD_BOTTOM)
    px = (H_W - W) / 2
    py = (H_H - H) / 2
    return (
        f'<g transform="translate({num(px - WATER_X)},{num(py - 140)})">{symbol_body(sym_fill)}</g>\n'
        + wordmark_body(word_fill, px + SYM_H + GAP, py + SYM_H)
    )


if __name__ == "__main__":
    main()
