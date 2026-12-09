#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""WCAG contrast gate for web/static/tokens.css.

Standard: body text and ALL text (including
the avatar initial) >= 4.5:1; large bold text >= 3:1; graphical
elements (step dots, rings, file-type icons) >= 3:1 (WCAG
1.4.11) — in BOTH the light and the dark theme.

The script parses the token values out of tokens.css (light
block, [data-theme="dark"] block, and the prefers-color-scheme
copy of the dark block, which must agree), computes the
effective foreground/background pairs the components actually
render (including color-mix blends: capsule tint backgrounds,
tile tint backgrounds, the log panel's translucent dark base),
and prints one line per pair with its measured ratio. Exit
code 1 when any pair misses its threshold.

Decorative-only renderings are excluded by design and listed
here so the exclusion is explicit, not silent: .tile-solid and
.brand-mark are aria-hidden decorative tiles (white glyph on a
tone gradient, no information carried); the step connector
track (c-idle at 30%) is a passive rail, its state is carried
by the dots themselves; capsule icons are currentColor, i.e.
they inherit the capsule ink, which is itself checked.

Usage: python3 tools/contrast/check_contrast.py [tokens.css]
"""
import re
import sys

PATH = sys.argv[1] if len(sys.argv) > 1 else "web/static/tokens.css"


def block(css, start_marker):
    i = css.index(start_marker)
    j = css.index("{", i)
    depth = 0
    for k in range(j, len(css)):
        if css[k] == "{":
            depth += 1
        elif css[k] == "}":
            depth -= 1
            if depth == 0:
                return css[j:k]
    raise ValueError("unbalanced block at " + start_marker)


def tokens(text):
    out = {}
    for m in re.finditer(r"(--[a-z0-9-]+)\s*:\s*(#[0-9A-Fa-f]{6})\s*;", text):
        out[m.group(1)] = m.group(2).upper()
    return out


def hx(h):
    return tuple(int(h[i:i + 2], 16) / 255.0 for i in (1, 3, 5))


def mix(h1, p, h2):
    """color-mix(in srgb, h1 p%, h2) — channel-wise sRGB blend."""
    a, b = hx(h1), hx(h2)
    return tuple(a[i] * p + b[i] * (1 - p) for i in range(3))


def as_rgb(v):
    return hx(v) if isinstance(v, str) else v


def lum(rgb):
    def f(c):
        return c / 12.92 if c <= 0.03928 else ((c + 0.055) / 1.055) ** 2.4
    r, g, b = (f(c) for c in rgb)
    return 0.2126 * r + 0.7152 * g + 0.0722 * b


def ratio(fg, bg):
    l1, l2 = lum(as_rgb(fg)), lum(as_rgb(bg))
    hi, lo = max(l1, l2), min(l1, l2)
    return (hi + 0.05) / (lo + 0.05)


css = open(PATH, encoding="utf-8").read()
light = tokens(block(css, ':root,\n[data-theme="light"]'))
dark = tokens(block(css, '[data-theme="dark"]'))
media = tokens(block(css, "@media (prefers-color-scheme: dark)"))

rows = []  # (theme, pair, ratio, threshold)


def add(theme, t, pair, fg, bg, thr):
    rows.append((theme, pair, ratio(fg, bg), thr))


TONES = ["primary", "sealed", "pending", "progress", "uploaded",
         "danger", "extra", "legacy", "idle", "kind-formal", "kind-feature"]

for theme, t in (("light", light), ("dark", dark)):
    card = t["--bg-card"]
    sub = t["--bg-card-sub"]
    page = t["--bg-page"]
    inp = t["--bg-input"]
    # Body text on every surface it renders on.
    for fg_name in ("--text-1", "--text-2", "--text-3"):
        for bg_name, bg in (("bg-page", page), ("bg-card", card),
                            ("bg-card-sub", sub), ("bg-input", inp)):
            add(theme, t, f"{fg_name} on {bg_name}", t[fg_name], bg, 4.5)
    # Capsule ink on its tinted capsule background (12% tone over
    # card / card-sub / page — worst of the three), and standalone
    # ink-coloured text on the card.
    for tone in TONES:
        c, ink = t["--c-" + tone], t["--ink-" + tone]
        worst = min(ratio(ink, mix(c, 0.12, s)) for s in (card, sub, page))
        rows.append((theme, f"ink-{tone} on capbg({tone}) worst-surface", worst, 4.5))
        add(theme, t, f"ink-{tone} on bg-card", ink, card, 4.5)
    # noip is the danger tone family under its own name.
    worst = min(ratio(t["--ink-danger"], mix(t["--c-danger"], 0.12, s)) for s in (card, sub, page))
    rows.append((theme, "ink-danger on capbg(noip) worst-surface", worst, 4.5))
    # Buttons: white label on the solid fills.
    for name in ("--btn-primary-bg", "--btn-primary-bg-hover",
                 "--btn-primary-bg-active", "--btn-danger-bg",
                 "--btn-danger-bg-hover"):
        add(theme, t, f"on-accent on {name}", t["--on-accent"], t[name], 4.5)
    # Avatar initial (text) on both gradient stops and the middle.
    a1, a2 = t["--avatar-1"], t["--avatar-2"]
    add(theme, t, "avatar initial on avatar-1", "#FFFFFF", a1, 4.5)
    add(theme, t, "avatar initial on avatar-2", "#FFFFFF", a2, 4.5)
    rows.append((theme, "avatar initial on avatar gradient mid",
                 ratio("#FFFFFF", mix(a1, 0.5, a2)), 4.5))
    # Stepper: numbers are text (4.5), fills and ring are
    # graphical (3.0 against the card they sit on).
    add(theme, t, "step done number", t["--step-done-fg"], t["--step-done-bg"], 4.5)
    add(theme, t, "step current number", "#FFFFFF", t["--step-cur-bg"], 4.5)
    add(theme, t, "step partial number", t["--step-part-fg"], t["--step-part-bg"], 4.5)
    for name in ("--step-done-bg", "--step-cur-bg", "--step-part-bg"):
        add(theme, t, f"{name} fill vs bg-card", t[name], card, 3.0)
    rows.append((theme, "step todo ring (80% mix) vs bg-card",
                 ratio(mix(t["--step-todo-ring"], 0.80, card), card), 3.0))
    # Log panel: translucent dark base over the card.
    logbg = mix("#101420", 0.88, card)
    add(theme, t, "log-text on log-bg", t["--log-text"], logbg, 4.5)
    add(theme, t, "log-dim on log-bg", t["--log-dim"], logbg, 4.5)
    for name, val in (("log .ok", "#7EE2A0"), ("log .warn", "#FFC56B"),
                      ("log .nm", "#A9C7FF")):
        add(theme, t, f"{name} on log-bg", val, logbg, 4.5)
    # File-type icons (graphical): the glyph colour against its
    # own 15% tint tile and against the bare card.
    for name in ("--file-zip", "--file-doc", "--file-xls", "--file-pdf",
                 "--file-other", "--file-folder"):
        c = t[name]
        rows.append((theme, f"{name} icon vs tile tint",
                     ratio(c, mix(c, 0.15, card)), 3.0))
        add(theme, t, f"{name} icon vs bg-card", c, card, 3.0)

# The media-query copy of the dark theme must carry the same
# values as the [data-theme="dark"] block.
mismatch = [k for k in set(dark) & set(media) if dark[k] != media[k]]
for k in sorted(mismatch):
    rows.append(("dark", f"MISMATCH media copy {k}: {dark[k]} vs {media[k]}", 0.0, 4.5))

fails = 0
for theme, pair, r, thr in rows:
    ok = r >= thr
    if not ok:
        fails += 1
    print(f"{'PASS' if ok else 'FAIL'} [{theme}] {pair}: {r:.2f} (needs {thr})")
print(f"TOTAL FAIL: {fails} of {len(rows)} pairs")
sys.exit(1 if fails else 0)
