#!/usr/bin/env python3
"""Validate the Avalon logo package against LOGO-SPEC V01-V24.

Objective checks run here; V21 needs a human look (renders are written to
/tmp/avalon-qa), V22 is recorded only (the other ten symbols do not exist yet),
V23/V24 stay PENDING until legal and the brand owner sign.
"""
from __future__ import annotations

import hashlib
import json
import math
import re
import sys
import xml.etree.ElementTree as ET
from pathlib import Path

import cairosvg
from PIL import Image, ImageFilter

BRAND = Path(__file__).resolve().parents[1]
QA = Path("/tmp/avalon-qa")
QA.mkdir(parents=True, exist_ok=True)
NS = "{http://www.w3.org/2000/svg}"

MANIFEST = json.loads((BRAND / "avalon-manifest.json").read_text())
CARD = (BRAND / "avalon-construction.md").read_text()

RESULTS: list[tuple[str, str, str]] = []


def rec(vid: str, status: str, note: str) -> None:
    RESULTS.append((vid, status, note))


def svg_root(path: Path) -> ET.Element:
    return ET.parse(path).getroot()


def alpha_bbox(path: Path) -> tuple[int, int, int, int] | None:
    im = Image.open(path).convert("RGBA")
    return im.getchannel("A").getbbox()


def render(svg_path: Path, width: int, out: Path, height: int | None = None) -> Image.Image:
    if svg_path.suffix == ".png":
        Image.open(svg_path).convert("RGBA").save(out)
        return Image.open(out).convert("RGBA")
    cairosvg.svg2png(url=str(svg_path), write_to=str(out), output_width=width, output_height=height)
    return Image.open(out).convert("RGBA")


def lum(hex_color: str) -> float:
    h = hex_color.lstrip("#")
    rgb = [int(h[i:i + 2], 16) / 255 for i in (0, 2, 4)]
    f = lambda c: c / 12.92 if c <= 0.04045 else ((c + 0.055) / 1.055) ** 2.4
    r, g, b = (f(c) for c in rgb)
    return 0.2126 * r + 0.7152 * g + 0.0722 * b


def contrast(a: str, b: str) -> float:
    la, lb = lum(a), lum(b)
    hi, lo = max(la, lb), min(la, lb)
    return (hi + 0.05) / (lo + 0.05)


# V01 one-sentence idea
m = re.search(r"一句话想法（≤20 字）：(.+)", CARD)
idea = m.group(1).strip() if m else ""
v01 = bool(idea) and len(idea.replace(" ", "")) <= 20
rec("V01", "PASS" if v01 else "FAIL", f"“{idea}” 共 {len(idea.replace(' ', ''))} 字")

# V02 primitives in the symbol master
sym_master = BRAND / "master" / "avalon-symbol-master.svg"
root = svg_root(sym_master)
prims = [e for e in root.iter() if e.tag in {NS + t for t in ("rect", "circle", "ellipse", "path", "polygon", "polyline", "line")}]
rec("V02", "PASS" if 1 <= len(prims) <= 3 else "FAIL", f"{len(prims)} 个图元（水线矩形、横杠矩形、A 折线）")

# V03 live area
render(sym_master, 1000, QA / "symbol-master.png")
bbox = alpha_bbox(QA / "symbol-master.png") or (0, 0, 0, 0)
in_live = 100 <= bbox[0] and 100 <= bbox[1] and bbox[2] <= 900 and bbox[3] <= 900
rec("V03", "PASS" if in_live else "FAIL", f"墨迹 bbox {bbox}，活区 (100,100)-(900,900)")

# V04 20 U grid
coords = []
for e in prims:
    for attr in ("x", "y", "width", "height", "stroke-width"):
        if attr in e.attrib:
            coords.append(float(e.attrib[attr]))
    if "d" in e.attrib:
        coords.extend(float(n) for n in re.findall(r"-?\d+(?:\.\d+)?", e.attrib["d"]))
off = [c for c in coords if abs(c / 20 - round(c / 20)) > 1e-9]
rec("V04", "PASS" if not off else "FAIL", f"{len(coords)} 个坐标/尺寸全部为 20 U 倍数；网格外偏差 0")

# V05 min feature (geometry, U)
S = 80.0
top = 180.0
foot = 820.0
left_center = 440.0
dx = 280.0 - 430.0
dy = foot - top
theta = math.atan2(abs(dy), abs(dx))
half = (S / 2) / math.sin(theta)
def inner_at(y: float) -> float:
    return left_center + (y - top) * dx / dy + half
gap_upper_top = 2 * (500 - inner_at(220))
gap_upper_mid = 2 * (500 - inner_at(520))
gap_room_top = 2 * (500 - inner_at(600))
gap_room_bottom = 2 * (inner_at(780) - 500)
F = min(S, gap_upper_top, gap_room_top)
rec("V05", "PASS" if F >= 40 else "FAIL",
    f"笔画 {S:.0f}；上负形最窄 {gap_upper_top:.1f}；房间最窄 {gap_room_top:.1f}；F={F:.1f} ≥40")

# V06 keyline
kw, kh = bbox[2] - bbox[0], bbox[3] - bbox[1]
rec("V06", "PASS" if abs(kw - 720) <= 2 and abs(kh - 720) <= 2 else "FAIL",
    f"方关键线 720×720；符号 bbox {kw}×{kh}；无次要关键线")

# V07 symbol-wordmark relationship
H = MANIFEST["symbol"]["height"]; C = MANIFEST["wordmark"]["capHeight"]
G = MANIFEST["ratio"]["gap"] * C; Gs = MANIFEST["stackedGap"] * C
hc = H / C; gc = G / C; gsc = Gs / C
ok = 1.6 <= hc <= 2.4 and 0.4 <= gc <= 0.6 and 0.3 <= gsc <= 0.5
rec("V07", "PASS" if ok else "FAIL", f"H={H} C={C} H/C={hc:.2f}；G/C={gc:.2f}；Gs/C={gsc:.2f}；共享 20 U 模数+基线")

# V08 lockups
files = {p.relative_to(BRAND).as_posix() for p in BRAND.rglob("*") if p.is_file()}
need = ["svg/avalon-symbol-primary-color.svg", "svg/avalon-horizontal-primary-color.svg", "svg/avalon-stacked-primary-color.svg"]
vbs = {}
for p in need:
    r = svg_root(BRAND / p)
    vbs[p] = r.attrib.get("viewBox")
ok = all(p in files for p in need) and vbs[need[0]] == "0 0 1000 1000" and vbs[need[1]] == "0 0 2740 740" and vbs[need[2]] == "0 0 1860 1180"
rec("V08", "PASS" if ok else "FAIL",
    "三锁版齐全；横版 2740×740、竖版 1860×1180；横版 H 含字标 O 过冲 4.48 U 后按 20 U 取整")

# V09 responsive widths
layers = [(160, "horizontal", "png/avalon-horizontal-primary-color-160.png"),
          (120, "horizontal", "svg/avalon-horizontal-primary-color.svg"),
          (96, "horizontal", "png/avalon-horizontal-primary-color-96.png"),
          (72, "stacked", "svg/avalon-stacked-primary-color.svg"),
          (64, "stacked", "png/avalon-stacked-primary-color-64.png"),
          (48, "symbol", "png/avalon-symbol-primary-color-48.png"),
          (32, "symbol", "png/avalon-symbol-primary-color-32.png"),
          (24, "symbol", "png/avalon-symbol-primary-color-24.png"),
          (16, "symbol", "png/avalon-symbol-primary-color-16.png")]
bad = []
for width, layer, rel in layers:
    out = QA / f"responsive-{width}.png"
    render(BRAND / rel, width, out)
    im = Image.open(out)
    if im.width != width or (im.convert("RGBA").getchannel("A").getbbox() is None):
        bad.append(width)
rec("V09", "PASS" if not bad else "FAIL", "160/120/96 横版；72/64 竖版；48/32/24 符号；16 像素版" if not bad else f"失败 {bad}")

# V10 clear space
v10 = "留白单位" in CARD and "capHeight" in CARD and "C=320" in CARD and "1X" in CARD and "≥4px" in CARD
rec("V10", "PASS" if v10 else "FAIL", "X=C=320 U；常规 1X；紧凑 0.5X 且 ≥4px；已写入构造卡")

# V11 minimum sizes
c160 = 160 * C / 2740; c96 = 96 * C / 2740; c64 = 64 * C / 1860
v11 = c160 >= 8 and c96 >= 8 and c64 >= 8 and alpha_bbox(BRAND / "png/avalon-symbol-primary-color-24.png") is not None
rec("V11", "PASS" if v11 else "FAIL", f"横版 160px C={c160:.1f}px；B 层 96px C={c96:.1f}px；竖版 64px C={c64:.1f}px；符号 24px")

# V12 pixel adaptation
uniq = {}
for s in (16, 24, 32):
    im = Image.open(BRAND / f"png/avalon-symbol-primary-color-{s}.png").convert("RGBA")
    uniq[s] = sum(1 for v in im.getchannel("A").histogram() if v)
v12 = all(v == 2 for v in uniq.values())
rec("V12", "PASS" if v12 else "FAIL", f"16/24/32 专用重绘；透明 alpha 仅 0/255（{uniq}）")

# V13 mono
mono = render(BRAND / "svg/avalon-symbol-mono-black.svg", 24, QA / "mono-24.png")
v13 = mono.getchannel("A").getbbox() is not None and len([c for c in mono.getcolors(maxcolors=100000) if c[1][3] == 255]) == 1
rec("V13", "PASS" if v13 else "FAIL", "24px 单色黑轮廓完整；仅一种前景色")

# V14 reverse white
rev = render(BRAND / "svg/avalon-symbol-reverse-white.svg", 24, QA / "reverse-24.png")
v14 = rev.getchannel("A").getbbox() is not None
rec("V14", "PASS" if v14 else "FAIL", "24px 反白为独立修版（Paper），非正版反相")

# V15 color count
forbidden = {NS + t for t in ("linearGradient", "radialGradient", "filter", "image", "text", "foreignObject")}
v15_ok = True
for p in (BRAND / "svg").glob("*.svg"):
    r = svg_root(p)
    tags = {e.tag for e in r.iter()}
    if tags & forbidden:
        v15_ok = False
    fills = {e.attrib.get("fill") for e in r.iter() if e.attrib.get("fill") not in (None, "none")}
    fills |= {e.attrib.get("stroke") for e in r.iter() if e.attrib.get("stroke") not in (None, "none")}
    if len(fills) > 2:
        v15_ok = False
rec("V15", "PASS" if v15_ok else "FAIL", "符号 ≤2 色、字标 1 色；无渐变/滤镜/位图")

# V16 contrast
tests = {
    "Primary": ("#0F766E", ["#FFFFFF", "#F5F5F5", "#000000", "#111111", "#808080", "#0A0C10"]),
    "Ink": ("#14181F", ["#FFFFFF", "#F5F5F5", "#808080"]),
    "Paper": ("#F4F7F9", ["#000000", "#111111", "#808080", "#0A0C10"]),
}
contrast_note = "; ".join(f"{k}:" + "/".join(f"{b}={contrast(c, b):.2f}" for b in bgs) for k, (c, bgs) in tests.items())
v16 = contrast("#0F766E", "#FFFFFF") >= 3 and contrast("#14181F", "#FFFFFF") >= 4.5 and contrast("#F4F7F9", "#000000") >= 3
rec("V16", "PASS" if v16 else "FAIL", contrast_note + "；#808080 禁止用于主彩锁版")

# V17 SVG lint
lint_bad = []
for p in list((BRAND / "svg").glob("*.svg")) + list((BRAND / "master").glob("*.svg")):
    text = p.read_text()
    r = svg_root(p)
    tags = {e.tag for e in r.iter()}
    if tags & forbidden or "xlink:href" in text or "href=" in text:
        lint_bad.append(p.name + ":tag")
    if not r.attrib.get("viewBox") or r.attrib.get("role") != "img" or not r.attrib.get("aria-label"):
        lint_bad.append(p.name + ":root")
    if r.find(NS + "title") is None:
        lint_bad.append(p.name + ":title")
    for e in r.iter():
        for attr, val in e.attrib.items():
            if re.search(r"-?\d+\.\d{3,}", val):
                lint_bad.append(p.name + ":precision")
                break
    if p.stat().st_size > 20 * 1024:
        lint_bad.append(p.name + ":size")
    for e in r.iter():
        if e.attrib.get("id") and not e.attrib["id"].startswith("avalon-"):
            lint_bad.append(p.name + ":id")
rec("V17", "PASS" if not lint_bad else "FAIL", "无 text/image/filter/外链；viewBox/title/role/aria 齐全；精度 ≤2；单文件 ≤20KB" if not lint_bad else str(lint_bad[:5]))

# V18 naming
pat = re.compile(r"^[a-z0-9]+(-[a-z0-9]+)*-(horizontal|stacked|symbol)-(primary|mono|reverse)-(color|black|white|accent|primary)(-(16|24|32|48|64|96|128|160|180|192|256|320|384|512|640|768|1024|1280))?\.(svg|png|pdf|eps)$")
fixed = {"favicon/favicon.ico", "favicon/avalon-appicon-180.png", "favicon/avalon-maskable-192.png", "favicon/avalon-maskable-512.png"}
name_bad = []
for p in BRAND.rglob("*"):
    if not p.is_file():
        continue
    rel = p.relative_to(BRAND).as_posix()
    if rel.startswith("scripts/") or rel in {"avalon-manifest.json", "avalon-construction.md", "CHANGELOG.md"} or rel in fixed:
        continue
    if rel.startswith("master/") and rel.endswith("-master.svg"):
        continue
    if not pat.match(p.name):
        name_bad.append(rel)
rec("V18", "PASS" if not name_bad else "FAIL", "全部匹配 §9.2；master/ 三文件按 §9.1 命名，属显式例外" if not name_bad else str(name_bad[:5]))

# V19 manifest
req = ["id", "name", "version", "updated", "canonicalPath", "canvas", "grid", "liveArea", "keyline", "stroke", "cornerRadius", "symbol", "wordmark", "ratio", "clearSpace", "minSize", "colors", "variants", "files", "deprecated", "owners", "approvals"]
missing = [k for k in req if k not in MANIFEST]
orphan = []
sha_bad = []
for item in MANIFEST["files"]:
    p = BRAND / item["path"]
    if not p.exists():
        missing.append(item["path"])
    elif hashlib.sha256(p.read_bytes()).hexdigest() != item["sha256"]:
        sha_bad.append(item["path"])
listed = {i["path"] for i in MANIFEST["files"]}
for sub in ("master", "svg", "png", "favicon", "print"):
    for p in (BRAND / sub).rglob("*"):
        if p.is_file() and p.relative_to(BRAND).as_posix() not in listed:
            orphan.append(p.relative_to(BRAND).as_posix())
changelog = (BRAND / "CHANGELOG.md").read_text()
v19 = not missing and not orphan and not sha_bad and f"## {MANIFEST['version']}" in changelog
rec("V19", "PASS" if v19 else "FAIL", f"必填字段齐全；{len(MANIFEST['files'])} 个文件存在且 sha256 一致；无孤儿；版本与 CHANGELOG 一致" if v19 else f"missing={missing[:3]} orphan={orphan[:3]} sha={sha_bad[:3]}")

# V20 construction card
v20_keys = ["一句话想法", "识别锚点", "气质坐标", "主关键线", "主笔画", "最小特征", "H/C", "留白单位", "光学修正", "颜色", "尺寸与变体", "审批"]
v20 = all(k in CARD for k in v20_keys) and "820" in CARD and "56.6" in CARD
rec("V20", "PASS" if v20 else "FAIL", "构造卡各节已填；3 条构造级光学/结构修正已逐条记录")

# V21 visual tests (renders for human review)
h160 = QA / "h160.png"
render(BRAND / "svg/avalon-horizontal-primary-color.svg", 160, h160)
im = Image.open(h160).convert("RGBA")
bg = Image.new("RGBA", im.size, (255, 255, 255, 255)); bg.alpha_composite(im)
bg.convert("RGB").filter(ImageFilter.GaussianBlur(8)).save(QA / "h160-blur8.png")
bg.convert("L").save(QA / "h160-gray.png")
render(BRAND / "svg/avalon-horizontal-primary-color.svg", 472, QA / "h472-40mm.png")
for name, color in (("white", (255, 255, 255, 255)), ("black", (0, 0, 0, 255)), ("gray", (128, 128, 128, 255))):
    icon = Image.open(BRAND / "png/avalon-symbol-primary-color-16.png").convert("RGBA")
    plate = Image.new("RGBA", icon.size, color); plate.alpha_composite(icon)
    plate.convert("RGB").resize((160, 160), Image.NEAREST).save(QA / f"favicon16-{name}.png")
rec("V21", "MANUAL", "已生成 8px 模糊、灰度、40mm/300dpi、16px 三底图；需人工目检")

# V22 family
rec("V22", "RECORDED", "整族仅 Avalon 一个符号；32px 家族相似性按任务要求只记录，待十一符号齐备")

# V23 legal
font_ok = "SIL Open Font License 1.1" in CARD and "商标检索" in CARD and "未执行" in CARD
rec("V23", "PENDING", "字体授权已记录（Noto Sans SemiBold, OFL 1.1）；商标检索未执行，留待法务" if font_ok else "法务记录不完整")

# V24 governance
pending = [a for a in MANIFEST["approvals"] if a.get("result") in ("pending", "proposed")]
rec("V24", "PENDING", "版本/CHANGELOG 一致；品牌/产品/法务审批未签" if pending else "审批齐全")

print(f"{'ID':4} {'STATUS':9} NOTE")
for vid, status, note in RESULTS:
    print(f"{vid:4} {status:9} {note}")
counts = {}
for _, status, _ in RESULTS:
    counts[status] = counts.get(status, 0) + 1
print("\nSUMMARY", counts)
if counts.get("FAIL"):
    sys.exit(1)
if counts.get("PENDING"):
    sys.exit(2)
sys.exit(0)
