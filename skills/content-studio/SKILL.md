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

When asked to compare model outlines, give each model the same bounded brief in a fresh, tool-free session without showing the other candidates. Verify the actual model IDs from the run and keep the outlines separately attributed so the comparison is meaningful. If the user asks for a new GitHub issue and a lesson tracker already exists, make the new issue specific to the comparison and link the existing tracker rather than duplicating the drafting work.

For a course or article series, give each lesson one reader outcome and a short topic list in the master outline. Expand only the lesson being developed, in its own brief, so examples and tools stay current. Add optional articles or engineering notes for implementation details as needed; keep the core lesson useful on its own. Before proposing another article, name the decision or capability it adds beyond the published material. Changing examples alone doesn't warrant another overview. For feedback-only requests, leave files unchanged.

### Software Engineering with AI Agents

1. Teach the SDLC from first principles through a forward deployed engineer's perspective. Start with a real user's job, existing systems and constraints. Follow the work through production and feedback. Use verified work from Trader, Strategies, OttO or another real project, never a fictional substitute. Say when the author is the user; don't turn an agent's inference into customer evidence.
2. Build the reader's engineering team across lessons. Identify what the team can already do, what repeatable capability it needs next, who owns the decision and how someone else checks the result. Projects can change; the team carries forward. A role is a responsibility, not a requirement for a separate agent. Introduce skills, agents, MCP servers and orchestration when a concrete problem calls for them, not as a fixed tool syllabus.
3. When a capability warrants a download, develop reusable agent definitions, skills and workflows in `agency`. Test them on another real request before recommending them. For requirements gathering, check whether the analyst asks about gaps, distinguishes evidence from assumptions and returns scope decisions to a person. Link a tested version with setup, permissions and expected results; don't promise an untested download.

### General drafting workflow

1. Resolve the brief. Start with the user's topic, audience, goal, primary call to action, and any source material or brand examples. Use [the brief template](templates/brief.md) if useful; it is not a form the user has to fill in. Read supplied sources and examples. Ask only when a missing decision changes the message or makes an artifact unusable. Label reversible assumptions. Do not invent a website, brand identity, final destination URL, offers, testimonials, metrics, or mailing list details.
2. Write the core message once. Keep website copy and email consistent on the facts, outcome, and call to action, while adapting the writing to each channel. Lead with the reader's reason to care. Load `humanizer` for the editorial pass and `grounded-citations` if factual claims need source verification. Put source notes and missing information in the brief, not inside reader-facing copy unless attribution is needed.
3. Make the requested deliverables. For campaigns, keep research and status in the private campaign directory; keep editable site and email drafts at the local paths specified in the campaign workflow. For standalone deliverables use a user-specified draft directory or a fresh directory under Hermes scratch. Do not put subscriber information in any repo. Read existing files and preserve the user's edits before making changes.
   - `website.md`: ready-to-review page copy or article with headings and one clear CTA. Include a title tag and meta description for public pages when useful.
   - `graphic.svg` or an appropriate raster file: deliver the asset, not just a prompt. Use the current GPT chat to build editable SVG for diagrams, charts, icons, and graphics with exact labels or data. Verify labels and values against their sources; use `baoyu-infographic` for layout guidance when useful, without outsourcing factual text or chart values to a raster generator. For original hero art or editorial illustration, consider Recraft V4 Pro via FAL.ai; for photorealism, consider FLUX 2 Pro. Check the current Hermes image-generation catalog and `hermes -p <profile> config get image_gen.provider` / `image_gen.model` before recommending setup; configure the image backend separately from the chat model via `hermes -p <profile> tools` only when asked. Direct FAL requires `FAL_KEY`; the chat provider's sign-in does not authorize it. Keep headlines in page HTML, verify the actual desktop and mobile crops, and export photographic artwork in WebP when suitable for the site. Include `graphic-notes.md` with dimensions, placement, and alt text (empty for decorative graphics). Render and check clipping, legibility, and contrast at the intended sizes; state any checks you couldn't run. Use supplied or appropriately licensed assets and record credits when needed.
   - `email.md`: subject, preview text, body, primary CTA, and a second subject option. Draft for the specified audience without importing subscriber addresses. For a list campaign, flag the opt-out/footer area and provider-specific merge tags as items to confirm; don't invent a working unsubscribe link or sender details. Use plain-text-friendly copy, with HTML only when requested.
4. Review the drafts. Run the [fact-check and verification gate](references/campaign-workflow.md#fact-check-and-verification-gate) separately from the writing pass. Check voice and channel consistency, including whether the email works without images. Mark unresolved links or merge tags visibly and don't call the material publish-ready while they remain.
5. Hand off. Give the user the absolute paths, what was verified, and any decisions needed before publication. For campaigns, use the campaign workflow's approval and read-back rules for all external writes.