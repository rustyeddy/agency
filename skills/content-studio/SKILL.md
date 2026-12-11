---
name: content-studio
description: Use when drafting site copy, graphics, or list emails.
version: 1.5.0
---

# Content Studio

Turn one brief into website content, a usable website graphic, and an email for subscribers. Standalone deliverables are draft-only. Campaigns follow the [editorial and publication workflow](references/campaign-workflow.md), with explicit checkpoints before drafting, publishing, and sending. Starting or resuming a campaign is not permission to publish or send.

## Start

- `/content-studio campaign [topic or brief]` — start at topic selection, research, and outline; pause for approval. Default mode.
- `/content-studio resume <campaign directory>` — continue from the recorded checkpoint; never infer an approval.
- `/content-studio report <campaign directory>` — read-only traffic and email report for a published campaign.
- `/content-studio copy <topic or brief>` — website page, article, or announcement.
- `/content-studio graphic <topic or brief>` — standalone website graphic and alt text.
- `/content-studio email <topic or brief>` — email for a list or segment.

Use the current GPT chat for topic selection, SEO synthesis, outlines, editorial flow, and the independent fact-check. Prefer Claude Opus through the user's Claude Code subscription for substantial first drafts and sourced revisions; use Sonnet for routine copy when appropriate. Hand the writer the approved outline, verified source material, a small set of the user's writing samples if available, and the desired deliverable. Review the result against the brief and give the writer specific revision notes rather than rewriting it wholesale. Do not change the active chat model, require a new account, or silently route work elsewhere. If the chosen writer is unavailable, disclose that before substituting. If a graphic needs an external generator, confirm the tool is available and the inputs may be sent there; otherwise use a local design where appropriate and label the actual format.

For Rusty's website and software sequence, read [the project sources](references/rusty-website.md) before choosing reference material. Use other sources when the brief names another site or project.

## Deliverable guidelines

For a course or article series, keep the master outline a map, not an article plan. Give each lesson one reader outcome and a short topic list; move worked examples, tutorials, and detailed checklists into linked articles or per-lesson briefs and add them when they earn their place. Keep the core lesson useful without clicking those links. If the series promises a loop, retain the production and feedback steps when trimming it. In feedback-only requests, do not edit either outline unless asked.

1. Resolve the brief. Start with the user's topic, audience, goal, primary call to action, and any source material or brand examples. Use [the brief template](templates/brief.md) if useful; it is not a form the user has to fill in. Read supplied sources and examples. Ask only when a missing decision changes the message or makes an artifact unusable. Label reversible assumptions. Do not invent a website, brand identity, final destination URL, offers, testimonials, metrics, or mailing list details.
2. Write the core message once. Keep website copy and email consistent on the facts, outcome, and call to action, while adapting the writing to each channel. Lead with the reader's reason to care. Load `humanizer` for the editorial pass and `grounded-citations` if factual claims need source verification. Put source notes and missing information in the brief, not inside reader-facing copy unless attribution is needed.
3. Make the requested deliverables. For campaigns, keep research and status in the private campaign directory; keep editable site and email drafts at the local paths specified in the campaign workflow. For standalone deliverables use a user-specified draft directory or a fresh directory under Hermes scratch. Do not put subscriber information in any repo. Read existing files and preserve the user's edits before making changes.
   - `website.md`: ready-to-review page copy or article with headings and one clear CTA. Include a title tag and meta description for public pages when useful.
   - `graphic.svg` or an appropriate raster file: deliver an actual graphic, not just a prompt. Use SVG for simple scalable diagrams, illustrations, and icons; choose raster for photo-like work. Use `baoyu-infographic` for information graphics when relevant. Include `graphic-notes.md` with dimensions, placement, and alt text (empty alt for decorative graphics). Try a real render and inspect it at intended display sizes for clipping, legibility, contrast, and legible mobile layout. If a check can't be run, say which. Use supplied or appropriately licensed assets and record credits when needed.
   - `email.md`: subject, preview text, body, primary CTA, and a second subject option. Draft for the specified audience without importing subscriber addresses. For a list campaign, flag the opt-out/footer area and provider-specific merge tags as items to confirm; don't invent a working unsubscribe link or sender details. Use plain-text-friendly copy, with HTML only when requested.
4. Review the drafts. Run the [fact-check and verification gate](references/campaign-workflow.md#fact-check-and-verification-gate) separately from the writing pass. Check voice and channel consistency, including whether the email works without images. Mark unresolved links or merge tags visibly and don't call the material publish-ready while they remain.
5. Hand off. Give the user the absolute paths, what was verified, and any decisions needed before publication. For campaigns, use the campaign workflow's approval and read-back rules for all external writes.