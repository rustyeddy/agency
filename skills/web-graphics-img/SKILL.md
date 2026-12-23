---
name: web-graphics-img
description: Use when generating or sizing raster website art.
version: 1.0.0
---

# Website raster artwork

Use GPT-6.2 Sol (`gpt-6.2-sol`) through Codex (the ChatGPT plan) to spec, art-direct, and review. Use Google Gemini **Nano Banana 3** (`gemini-nano-banana-3`) via the Gemini API to generate artwork; this is separate from the model running this skill. Do not substitute providers automatically. If credentials or model access are unavailable, report it and offer a manual Gemini handoff or optimize an existing asset offline.

1. Use `web-graphics-worker`'s size plan, or derive one from the slot. Specify composition, style references, and focal point. Keep the important subject away from crop edges; avoid text baked into hero artwork. Send only a cleared prompt. Do not send private files, credentials, or unapproved content to a provider.
2. Set `GEMINI_API_KEY` securely in the helper process environment. Do not paste it into the conversation, source files, prompts, or command arguments. Use Python with Pillow and WebP support. Start with a **1K** generation; choose **2K** only when crop and target pixel dimensions need it. Generator aspect presets are independent from final dimensions.
3. From the `web-graphics-img` skill directory, for example (set the real numbers/paths from the brief):

   ```sh
   python scripts/web_image.py generate --prompt-file /path/to/cleared-brief.txt \
     --aspect 16:9 --resolution 2K --variant 1200x675=/path/to/hero.webp \
     --variant 640x360=/path/to/hero-small.webp
   python scripts/web_image.py resize /path/to/approved-art.png \
     --variant 800x450=/path/to/inline.webp
   ```

   The helper crops without stretching, refuses to upscale, uses WebP quality 82 by default, and outputs only requested WebP variants. `--center-x` and `--center-y` set crop positioning from 0 to 1 (default 0.5); inspect each variant. Use separate optimization passes if desktop and mobile need different positioning. Select a low enough `--quality` to meet the site's byte budget without visible degradation on the actual page. Start with a working budget of 200 KB for a main hero and 100 KB for inline artwork unless the site specifies otherwise; report exceptions instead of reducing quality blindly. Never copy the raw generation into the published asset directory by default.
4. Run visual and page checks from `web-graphics-worker`. Record actual width, height, bytes, alt text, and origin. When changing the sizing helper, exercise `resize` on a local fixture first and inspect the decoded WebP dimensions and byte sizes; this separates the local export check from API credentials and billing. Do not claim a Gemini image was generated unless both the request and file checks succeeded.