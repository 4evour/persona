#!/usr/bin/env python3
"""The Loom Mac app's icon: Persona's Mac app icon (the same picture as the desktop app's, on macOS's icon grid)
with a small badge in the bottom-right corner, so the Loom build is told apart from the Electron app in the Dock
and the Finder.

Loom has no logo of its own (none in TelegramMessenger/Loom's sources, docs or README), so the badge is a
placeholder: a woven "loom" glyph (warp and weft threads) on a white rounded square with a thin grey edge.

  python3 apple/Mac/scripts/make-icon.py            # writes apple/Mac/Resources/PersonaLoom.icns
  python3 apple/Mac/scripts/make-icon.py --png DIR  # also writes each size as DIR/icon-<size>.png

Each size is drawn from the matching Persona Mac icon (apple/Persona/Resources/Assets.xcassets/AppIcon.appiconset/
mac-*.png) where there is one, else scaled from the 1024 one, with the badge drawn at that size so it stays crisp.
The .icns is written here (PNG-backed entries), so the script runs the same on macOS and elsewhere. Needs Pillow.
"""
import io
import os
import struct
import sys

from PIL import Image, ImageDraw, ImageFilter

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(os.path.dirname(os.path.dirname(HERE)))
SOURCE = os.path.join(ROOT, "apple/Persona/Resources/Assets.xcassets/AppIcon.appiconset")
OUT = os.path.join(HERE, "..", "Resources", "PersonaLoom.icns")

# icns entry type -> pixel size
ENTRIES = [
    (b"icp4", 16), (b"icp5", 32), (b"icp6", 64), (b"ic07", 128), (b"ic08", 256), (b"ic09", 512), (b"ic10", 1024),
    (b"ic11", 32), (b"ic12", 64), (b"ic13", 256), (b"ic14", 512),
]
SOURCES = {16: "mac-16.png", 32: "mac-32.png", 64: "mac-32@2x.png", 128: "mac-128.png", 256: "mac-256.png",
           512: "mac-512.png", 1024: "mac-512@2x.png"}

# macOS's icon grid: the rounded square is 824 of 1024, centered.
GRID_INSET = 100 / 1024
BADGE = 0.38  # of the rounded square's side


def persona(size):
    image = Image.open(os.path.join(SOURCE, SOURCES[size])).convert("RGBA")
    if image.size != (size, size):
        image = image.resize((size, size), Image.LANCZOS)
    return image


def badge(side, scale=8):
    """The badge, side pixels square, drawn scale times larger and reduced."""
    s = side * scale
    img = Image.new("RGBA", (s, s), (0, 0, 0, 0))
    draw = ImageDraw.Draw(img)
    edge = max(scale, int(s * 0.035))
    draw.rounded_rectangle((0, 0, s - 1, s - 1), radius=s * 0.24, fill=(255, 255, 255, 255),
                           outline=(0, 0, 0, 46), width=edge)
    ink = (38, 34, 30, 255)
    accent = (232, 137, 12, 255)
    margin = s * 0.24
    span = s - 2 * margin
    width = span * 0.13
    step = span / 2
    for i in range(3):
        x = margin + i * step
        draw.rounded_rectangle((x - width / 2, margin, x + width / 2, s - margin), radius=width / 2,
                               fill=accent if i == 1 else ink)
    gap = width * 0.55
    for j in range(3):
        y = margin + j * step
        draw.rounded_rectangle((margin, y - width / 2, s - margin, y + width / 2), radius=width / 2,
                               fill=accent if j == 1 else ink)
        for i in range(3):
            if (i + j) % 2 == 0:
                x = margin + i * step
                draw.rounded_rectangle((x - width / 2, y - width / 2 - gap, x + width / 2, y + width / 2 + gap),
                                       radius=width / 2, fill=accent if i == 1 else ink)
    return img.resize((side, side), Image.LANCZOS)


def compose(size):
    base = persona(size)
    square = size * (1 - 2 * GRID_INSET)
    side = max(6, round(square * BADGE))
    inset = size * GRID_INSET
    x = round(size - inset + size * 0.012) - side
    y = round(size - inset + size * 0.012) - side
    shadow = Image.new("RGBA", base.size, (0, 0, 0, 0))
    pad = max(1, round(side * 0.06))
    ImageDraw.Draw(shadow).rounded_rectangle((x - pad // 2, y + pad // 2, x + side + pad // 2, y + side + pad * 1.5),
                                             radius=side * 0.24, fill=(0, 0, 0, 70))
    shadow = shadow.filter(ImageFilter.GaussianBlur(max(0.6, side * 0.05)))
    base.alpha_composite(shadow)
    base.alpha_composite(badge(side), (x, y))
    return base


def png(image):
    buf = io.BytesIO()
    image.save(buf, format="PNG", optimize=True)
    return buf.getvalue()


def main():
    png_dir = sys.argv[2] if sys.argv[1:2] == ["--png"] and len(sys.argv) > 2 else None
    cache = {}
    body = b""
    for kind, size in ENTRIES:
        if size not in cache:
            cache[size] = compose(size)
        data = png(cache[size])
        body += kind + struct.pack(">I", len(data) + 8) + data
    os.makedirs(os.path.dirname(OUT), exist_ok=True)
    with open(OUT, "wb") as f:
        f.write(b"icns" + struct.pack(">I", len(body) + 8) + body)
    if png_dir:
        os.makedirs(png_dir, exist_ok=True)
        for size, image in cache.items():
            image.save(os.path.join(png_dir, "icon-%d.png" % size))
    print(os.path.normpath(OUT))


if __name__ == "__main__":
    main()
