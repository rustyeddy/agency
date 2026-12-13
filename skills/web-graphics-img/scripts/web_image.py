#!/usr/bin/env python3
"""Generate approved artwork or optimize an existing image into exact web variants."""
import argparse
import base64
import io
import json
import os
import re
import sys
from pathlib import Path
from urllib.error import HTTPError, URLError
from urllib.request import Request, urlopen

from PIL import Image, ImageOps

MODEL = "gemini-nano-banana-3"
ENDPOINT = "https://generativelanguage.googleapis.com/v1beta/interactions"


def generate(prompt, aspect, resolution):
    key = os.environ.get("GEMINI_API_KEY", "").strip()
    if not key:
        raise ValueError("GEMINI_API_KEY is not set in the current process environment")
    if not prompt.strip():
        raise ValueError("prompt file is empty")
    payload = {
        "model": MODEL,
        "input": [{"type": "text", "text": prompt}],
        "store": False,
        "response_format": {
            "type": "image", "mime_type": "image/png",
            "aspect_ratio": aspect, "image_size": resolution,
        },
    }
    request = Request(ENDPOINT, data=json.dumps(payload).encode(), headers={
        "x-goog-api-key": key, "Content-Type": "application/json",
        "Api-Revision": "2026-05-20",
    })
    try:
        with urlopen(request, timeout=120) as response:
            result = json.load(response)
    except HTTPError as exc:
        raise ValueError(f"Gemini HTTP {exc.code}; check API/model access and quota") from None
    except (URLError, TimeoutError):
        raise ValueError("Gemini request failed or timed out; no automatic retry") from None
    for step in result.get("steps", []):
        if step.get("type") == "model_output":
            for part in step.get("content", []):
                if part.get("type") == "image" and part.get("data"):
                    return io.BytesIO(base64.b64decode(part["data"], validate=True))
    raise ValueError("Gemini returned no image")


def variant(value):
    dimensions, separator, filename = value.partition("=")
    match = re.fullmatch(r"([1-9][0-9]{0,3})x([1-9][0-9]{0,3})", dimensions)
    path = Path(filename) if filename else None
    if not separator or not match or not path or path.suffix.lower() != ".webp":
        raise argparse.ArgumentTypeError("expected WIDTHxHEIGHT=path.webp")
    return tuple(map(int, match.groups())), path


def encode(image, variants, quality, centering):
    image = ImageOps.exif_transpose(image)
    if getattr(image, "is_animated", False):
        raise ValueError("animated inputs are not supported")
    image = image.convert("RGBA" if "A" in image.getbands() or "transparency" in image.info else "RGB")
    for (width, height), _ in variants:
        if width > image.width or height > image.height:
            raise ValueError(f"refusing to upscale {image.width}x{image.height} to {width}x{height}")
    results = []
    for size, path in variants:
        fitted = ImageOps.fit(image, size, Image.Resampling.LANCZOS, centering=centering)
        data = io.BytesIO()
        fitted.save(data, format="WEBP", quality=quality, method=6)
        raw = data.getvalue()
        with Image.open(io.BytesIO(raw)) as check:
            check.load()
            if check.format != "WEBP" or check.size != size:
                raise ValueError("encoded file did not match requested dimensions or format")
        results.append((size, path, raw))
    created = []
    try:
        for _, path, raw in results:
            with path.open("xb") as output:
                created.append(path)
                output.write(raw)
    except OSError:
        for path in created:
            path.unlink(missing_ok=True)
        raise
    return [{"path": str(path), "width": size[0], "height": size[1], "bytes": len(raw)}
            for size, path, raw in results]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    subcommands = parser.add_subparsers(dest="action", required=True)
    raster = subcommands.add_parser("resize")
    raster.add_argument("input", type=Path)
    api = subcommands.add_parser("generate")
    api.add_argument("--prompt-file", type=Path, required=True)
    api.add_argument("--aspect", choices=("1:1", "2:3", "3:2", "3:4", "4:3", "4:5", "5:4", "9:16", "16:9", "21:9"), default="16:9")
    api.add_argument("--resolution", choices=("1K", "2K"), default="1K")
    for command in (raster, api):
        command.add_argument("--variant", action="append", type=variant, required=True)
        command.add_argument("--quality", type=int, default=82)
        command.add_argument("--center-x", type=float, default=0.5)
        command.add_argument("--center-y", type=float, default=0.5)
    args = parser.parse_args()
    try:
        center = (args.center_x, args.center_y)
        if not 1 <= args.quality <= 100 or not all(0 <= value <= 1 for value in center):
            raise ValueError("quality must be 1–100 and centering values must be 0–1")
        paths = [path.resolve() for _, path in args.variant]
        if len(paths) != len(set(paths)) or any(path.exists() or path.is_symlink() for _, path in args.variant):
            raise ValueError("outputs must be distinct new paths; existing files are not overwritten")
        if not all(path.parent.is_dir() for path in paths):
            raise ValueError("output directories must already exist")
        source = args.input if args.action == "resize" else generate(
            args.prompt_file.read_text(encoding="utf-8"), args.aspect, args.resolution)
        with Image.open(source) as image:
            if getattr(image, "is_animated", False):
                raise ValueError("animated inputs are not supported")
            artifacts = encode(image, args.variant, args.quality, center)
        print(json.dumps({"image_model": MODEL if args.action == "generate" else None, "outputs": artifacts}, indent=2))
    except (OSError, ValueError, Image.DecompressionBombError) as exc:
        print(f"web_image: {exc}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
