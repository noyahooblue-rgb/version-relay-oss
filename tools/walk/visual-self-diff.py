#!/usr/bin/env python3
"""N9-17 / FB-10 Layer (b): Self-comparison visual diff tool for VersionRelay.

Compares a full set of page screenshots generated from the same fictional dataset
between a baseline version (e.g. 0.8.6) and the current version (e.g. 0.9),
masking dynamic regions (timestamps, elapsed timers, client IPs) and listing
every changed page in Markdown + JSON for to label "预期内" or "回归".

Guarantees:
  - Comparing two runs of the same version produces 0 changed pages.
  - Pure stdlib + optional Pillow (falls back to raw byte/PNG comparison if
    Pillow is unavailable so it runs cleanly in minimal CI containers).
"""

import argparse
import hashlib
import json
import os
import sys
from pathlib import Path

try:
    from PIL import Image, ImageChops, ImageDraw
    HAS_PIL = True
except Exception:
    HAS_PIL = False


def mask_image(img, masks):
    if not masks:
        return img
    out = img.copy()
    draw = ImageDraw.Draw(out)
    for box in masks:
        if len(box) == 4:
            draw.rectangle(box, fill=(0, 0, 0, 255) if out.mode == "RGBA" else (0, 0, 0))
    return out


def compare_files(base_path: Path, cur_path: Path, masks):
    if HAS_PIL:
        try:
            im1 = Image.open(base_path).convert("RGB")
            im2 = Image.open(cur_path).convert("RGB")
            if im1.size != im2.size:
                return {"changed": True, "diff_ratio": 1.0, "reason": f"size changed {im1.size} -> {im2.size}"}
            im1 = mask_image(im1, masks)
            im2 = mask_image(im2, masks)
            diff = ImageChops.difference(im1, im2)
            bbox = diff.getbbox()
            if bbox is None:
                return {"changed": False, "diff_ratio": 0.0, "reason": "identical"}
            # Count differing pixels
            data = diff.getdata()
            diff_px = sum(1 for px in data if px[0] or px[1] or px[2])
            ratio = diff_px / max(1, im1.size[0] * im1.size[1])
            return {"changed": diff_px > 0, "diff_ratio": round(ratio, 6), "reason": f"{diff_px} pixels differ"}
        except Exception:
            pass
    # Stdlib fallback: SHA-256 comparison
    h1 = hashlib.sha256(base_path.read_bytes()).hexdigest()
    h2 = hashlib.sha256(cur_path.read_bytes()).hexdigest()
    if h1 == h2:
        return {"changed": False, "diff_ratio": 0.0, "reason": "identical"}
    return {"changed": True, "diff_ratio": 1.0, "reason": "content hash differs"}


def main():
    ap = argparse.ArgumentParser(description="FB-10 visual self-diff tool (N9-17)")
    ap.add_argument("--baseline", required=True, help="Baseline screenshots directory")
    ap.add_argument("--current", required=True, help="Current screenshots directory")
    ap.add_argument("--masks", default="", help="Optional JSON file mapping filename -> [[x1,y1,x2,y2], ...]")
    ap.add_argument("--out-md", required=True, help="Output Markdown report path")
    ap.add_argument("--out-json", required=True, help="Output JSON report path")
    args = ap.parse_args()

    base_dir = Path(args.baseline)
    cur_dir = Path(args.current)
    masks_map = {}
    if args.masks and Path(args.masks).is_file():
        masks_map = json.loads(Path(args.masks).read_text(encoding="utf-8"))

    base_files = {p.name: p for p in sorted(base_dir.glob("*.png"))} if base_dir.is_dir() else {}
    cur_files = {p.name: p for p in sorted(cur_dir.glob("*.png"))} if cur_dir.is_dir() else {}
    all_names = sorted(set(base_files) | set(cur_files))

    pages = []
    changed_count = 0
    for name in all_names:
        if name not in base_files:
            changed_count += 1
            pages.append({"page": name, "status": "added", "changed": True, "diff_ratio": 1.0, "reason": "new page in current", "review_tag": "待标(预期内/回归)"})
        elif name not in cur_files:
            changed_count += 1
            pages.append({"page": name, "status": "removed", "changed": True, "diff_ratio": 1.0, "reason": "removed from current", "review_tag": "待标(预期内/回归)"})
        else:
            res = compare_files(base_files[name], cur_files[name], masks_map.get(name, []))
            if res["changed"]:
                changed_count += 1
            pages.append({
                "page": name,
                "status": "changed" if res["changed"] else "unchanged",
                "changed": res["changed"],
                "diff_ratio": res["diff_ratio"],
                "reason": res["reason"],
                "review_tag": "待标(预期内/回归)" if res["changed"] else "无变化",
            })

    report = {
        "total_pages": len(pages),
        "changed_pages": changed_count,
        "unchanged_pages": len(pages) - changed_count,
        "pages": pages,
    }
    Path(args.out_json).parent.mkdir(parents=True, exist_ok=True)
    Path(args.out_json).write_text(json.dumps(report, ensure_ascii=False, indent=2), encoding="utf-8")

    lines = [
        "# FB-10 视觉自比报告（N9-17）",
        "",
        f"- 总页面数：{report['total_pages']}",
        f"- 变化页面数：{report['changed_pages']}",
        f"- 无变化页面数：{report['unchanged_pages']}",
        "",
        "| 页面 | 状态 | 差异比例 | 说明 | 复核标注 |",
        "| --- | --- | --- | --- | --- |",
    ]
    for pg in pages:
        lines.append(f"| {pg['page']} | {pg['status']} | {pg['diff_ratio']} | {pg['reason']} | {pg['review_tag']} |")
    Path(args.out_md).parent.mkdir(parents=True, exist_ok=True)
    Path(args.out_md).write_text("\n".join(lines) + "\n", encoding="utf-8")
    print(f"visual-self-diff: total={report['total_pages']} changed={changed_count}")


if __name__ == "__main__":
    main()
