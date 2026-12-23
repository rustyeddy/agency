---
name: web-graphics-archi
description: Use when making an editable SVG diagram or chart.
version: 1.0.0
---

# Website architecture graphics

Use GPT-6.2 Sol (`gpt-6.2-sol`) through Codex (the ChatGPT plan) to author the vector. No image API required. If invoked directly on another model and the route matters, have the caller start a separate session with this skill and that explicit provider and model. Do not send technical diagrams to an image generator for exact labels or data.

1. Resolve placement, audience, source of truth, and which relationships to show. Verify names, arrow directions, boundaries, labels, and data against the approved sources. Mark unknowns rather than inventing components, metrics, or flows. Aim for one diagram per question.
2. Create a self-contained `.svg` with a `viewBox`, explicit intrinsic `width` and `height` at the viewBox aspect ratio, and legible editable `<text>`. Use local or system fonts, no remote links, script, `foreignObject`, or embedded bitmap assets. Let the page scale it responsively (`max-width: 100%; height: auto`). Reflow or split the diagram if it becomes illegible on mobile rather than just shrinking the labels.
3. Include useful alternative text in the page, or empty alt text if decorative. Supply adjacent text for complex relationships or meaningful data. Use labels, shapes, or line styles as well as color. Preview against the intended site background/theme.
4. Parse the saved SVG and render at actual desktop and mobile widths; inspect line routing, label fit, contrast, clipping, and unused padding. Report the viewBox, intended display dimensions, exact byte size, sources, and any blocked checks. Hand back the SVG and notes without publishing anything.