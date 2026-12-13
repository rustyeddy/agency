---
name: web-graphics-worker
description: Use when planning and validating a web graphic.
version: 1.0.0
---

# Website graphics worker

Coordinate one draft graphic for the website. Preferred reasoning route: `openai-codex` / `gpt-6.2-sol`. If launched from another model, the caller should start a separate `hermes -p website chat --oneshot --provider openai-codex --model gpt-6.2-sol --skills web-graphics-worker` run with the brief; loading this skill does not switch models. Do not launch another copy from inside the worker.

1. Identify the asset's purpose, destination, subject, and actual layout slot. Prefer the page/template's desktop and mobile CSS sizes and crop behavior over guesses. Record width **and** height in CSS pixels, the intended aspect ratio, and any alternate mobile crop. Ask for placement or focal point only when ambiguous enough to change the asset; otherwise state the assumption.
2. Load `web-graphics-archi` for an editable architecture diagram, data graphic, or labels that must be exact. Load `web-graphics-img` for artwork, including hero images and editorial illustrations. Use both only when the brief independently calls for both. Keep page headlines and buttons in HTML, not generated pixels.
3. For raster, derive delivery sizes from the actual slot. Start at 1× for the largest placement and produce up to 2× only if useful to the layout; offer a smaller variant when the site uses `srcset`. Deduplicate sizes and avoid retaining or deploying the raw generation. If no layout is available, start with a 1200 × 675 hero or 800 × 450 inline asset; make a smaller variant only when it serves a real slot. These are draft defaults, not global site rules. Use pixel dimensions and file bytes, not DPI, for the web budget.
4. Render the *delivered* files in the intended page or a local fixture at desktop and mobile widths. Check crop, readability, and contrast at both sizes. Verify exact file dimensions, format, and bytes; for responsive images ensure each width descriptor and HTML dimensions are accurate. Do not present an untested placement as verified.
5. Return the asset and `graphic-notes.md` with slot, actual output dimensions and bytes, background and crop behavior, alt text (empty if decorative), origin/credits as needed, the model route actually used, and any checks still pending. Keep drafts local. Never publish, deploy, merge, or silently substitute image providers.