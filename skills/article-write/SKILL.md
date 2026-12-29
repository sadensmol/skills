---
name: sadensmol-article-write
description: "Write a new blog article for sadensmol.com (Hugo): rewrite a source link in the author's voice, or write an original post on a topic. Use when the user says 'write an article', 'new post', 'blog post', 'article about', or gives a URL to turn into a post."
---

# Article Writer for sadensmol.com

## Project workflow

Read the project's article, review, and deployment rules before writing. Keep project-specific settings in its registry and project memory.
Keep new articles and their review revisions local until the owner finishes reviewing and approves the current draft.
Local commits are allowed in the owning workflow. Do not push, create a pull request, or upload article text or images to GitHub before approval.
When Autopilot owns the request, load `sadensmol-autopilot` and use its run, commit, review, and deployment lifecycle.
Reuse the supplied brief and answered questions. Ask only for information that is still missing.
Follow the requested audience and supplied illustrations. A personal story does not need technical code samples, diagrams, or an unrelated stock hero.
Content-only articles need source, reading, and visual checks plus the existing site tests and build. Do not invent failing keyword or file-existence tests.
If a tooling fault blocks the run, report it once and continue local editorial drafting while the control room repairs it.

## Workflow

### Step 0: Locate the blog directory

Resolve the Hugo blog directory before anything else — **never hardcode a local path**:

1. **Check the current directory** (and walk up parent dirs): treat it as the blog if it contains a Hugo config (`hugo.toml` / `hugo.yaml` / `config.toml` / `config.yaml`) **and** a `content/posts/` directory.
2. **If found**, use it as the blog directory.
3. **If not found**, ask the user which directory to use — present it as a selectable dropdown question (e.g. via AskUserQuestion) listing any detected candidates plus an "enter a path" option. Do **not** guess or fall back to a hardcoded location.

Use the resolved path as the blog directory for all file operations below (`content/posts/`, `static/images/posts/`).

### Step 1: Determine article source

When the request does not already specify the source, ask the user:

> Would you like to write an article from a link, or from scratch?
>
> - **From a link** — provide a URL and I'll read it, then rewrite the content in your voice
> - **From scratch** — describe the topic and I'll write an original article

### Step 2: If from a link — detect link type and fetch content

Read [references/from-link.md](references/from-link.md) now, and follow it for the link type (git repository, `learning_*` series repo, or regular URL).

### Step 3: Gather article details

Resolve these from the supplied brief and existing project conventions. Ask only when a choice remains unclear:
- **Title** (suggest 2-3 options based on the topic — or auto-generate if it's a learning series)
- **Tags** (suggest relevant ones from existing tags, see [blog-setup.md](references/blog-setup.md))
- **Draft or publish?** (draft = true/false)

### Step 4: Read writing style reference

Read [references/writing-style.md](references/writing-style.md) for voice, tone, structure, and formatting rules. Match the style of existing articles on sadensmol.com.

Key style points:
- First person, conversational, opinionated
- Short paragraphs, code examples for every technical claim
- Problem → Solution structure
- No AI-sounding phrases
- End with Summary/Conclusion, optionally PS for reader engagement

### Step 5: Read blog setup reference

Read [references/blog-setup.md](references/blog-setup.md) for frontmatter format, file naming, and image handling.

### Step 6: Create the article file

1. Create the file at `content/posts/YYYY-MM-DD-slug.md` in the blog directory (resolved in Step 0)
2. Use TOML frontmatter with `+++` delimiters
3. Include: title, slug, date (today), draft status, description (80-150 chars), tags

### Step 7: Write the article

Write the full article following the style guide. Key rules:
- Write as sadensmol — first person, from personal experience
- Keep it practical and easy to understand
- Include code examples where relevant (with language tags)
- Use `##` for sections, `###` for subsections
- Keep articles 150-400 lines (target ~5 min read / 1000-1500 words)
- End with a short Summary/Conclusion

**Hero image:** Prefer a relevant supplied photograph or screenshot. Preserve its useful content and natural aspect ratio; do not crop away the subject or interface. When no suitable supplied image exists, use the browser selected by the router to find a real photograph. Save it in the normal image directory and place it after the opening paragraph. Do not use plain web fetches for image search or download.

**Diagrams:** Use them when they explain the subject. Supplied screenshots can provide the needed illustrations for a personal story. Read [references/diagrams.md](references/diagrams.md) before making a diagram.

**Source links:** If the article is based on a source URL, follow *Including source links* in [references/from-link.md](references/from-link.md).

### Step 8: Review, improve, and review again

Use the project's configured local review workflow before any GitHub upload. Review the actual article draft, not its plan or a code diff.
When the project uses Slack-linked Plannotator review, use the service-owned review operation and post its verified test link in the article's Slack thread.
Start from the local checkout and draft revision. Review must not depend on a pushed branch, a pull request, or PR registration.
Start this review headlessly. Never open, reopen, or reload a browser tab or companion page for Slack delivery.
Post one ready link and let the owner open it later. Reuse an unchanged review instead of repeatedly announcing or restarting it.
Keep article content and images local while the owner comments or adds material. Apply the feedback locally and post the next ready review link.
Repeat until the owner approves the current version. Preserve comments and bind approval to that version; an older approval cannot approve changed text.
A dismissed review or closed tab is not approval. Do not publish, merge, or deploy before the required approval.
After current-draft approval, the owning workflow may push, create its pull request, and complete the normal release checks.
The control room fixes a missing review operation; never ask the owner to run a command or replace the requested review with a passive page.

### Step 9: Prepare social drafts after deployment

After the approved article deploys, verify its public page and deployed version. Then generate LinkedIn, X.com, and Threads text drafts.
For a generic post-deploy handoff, inspect the merged content first. A page-only or code-only change does not authorize inventing a new article or social campaign.
Read [references/social-posts.md](references/social-posts.md) before writing them. Use the final deployed article, including accepted review changes.
Deliver the drafts through the project's configured channel. Generating text does not authorize posting it to a social account.
Run closure must not lose this delivery. Use the service's completed-thread delivery operation instead of reopening work or filing a bug.
If this session ends before deployment, leave this follow-up in the owning run's checkpoint; do not mark it complete.

**Terminology — do NOT say "published".** Creating the `.md` file (even with
`draft = false`) only means it will appear on the *next build*. Writing it does not establish deployment.
Say *created* or *written* until deployment is verified. In a direct session, never run `git add` or `git commit`; the user owns commits.
In an Autopilot run, its parent owns commits under that workflow. The article-writing subagent never stages or commits.

## Read on demand

**When a trigger below matches what you are about to do, read that file first** — before
you write, review or answer. The summary in this skill is not the full rule.

| When | Read |
|------|------|
| Step 2, the source is a URL or git repo; Step 7, placing source links | [references/from-link.md](references/from-link.md) |
| Step 4, before writing | [references/writing-style.md](references/writing-style.md) |
| Step 3 (tags) and Step 5, frontmatter, file naming, images | [references/blog-setup.md](references/blog-setup.md) |
| Step 7, before making a diagram or a data chart | [references/diagrams.md](references/diagrams.md) |
| Step 4, a data or comparison article with charts | [references/writing-style.md](references/writing-style.md) → *Data/comparison articles* |
| Step 9, after deployment and before writing social drafts | [references/social-posts.md](references/social-posts.md) |

## Important Rules

- NEVER copy source content verbatim — always rewrite from scratch in sadensmol's voice
- Read at least 2 existing articles before writing to calibrate the voice
- Use existing tags when possible, only create new tags if truly needed
- Target ~5 minute read time (1000-1500 words, 150-400 lines) — cover the topic thoroughly, not just a surface skim
- File naming must follow `YYYY-MM-DD-slug.md` pattern
- Description should be a single concise sentence capturing the article's value
- Every article must include at least 1-2 diagrams/images to illustrate key concepts
- Generate diagrams using `mmdc` (globally installed) with `-b transparent -t neutral` — blog CSS auto-inverts on dark theme. Data charts are opaque white JPGs instead (diagrams.md → *Data charts*)
- Never disclose specifics of the owner's machines or setup (hardware model, memory, disk sizes, free space, hostnames, versions, security measures). Use general terms, in text and images
- **NEVER use ASCII-art tables or box diagrams** (`┌──┐`, `│ │`, `└──┘`) — they render badly. Use Mermaid diagrams for any table/box/layout schematic instead
- Generate LinkedIn, X.com, and Threads text drafts after confirmed article deployment, using the final approved article; every draft carries the verified live article URL
- Always include source/reference links when article is based on external content
- For `learning_*` repos (e.g. `learning_system-design`), always use the series title format: `Learning System Design #<N>: <Topic>` — auto-detect the part number from existing posts
- Series intro opener uses the `#N` numeral (e.g. `Part #12 of the ... series!`), never a spelled-out ordinal
- Creating the file is NOT publishing — `draft = false` just queues it for the next build; the file stays uncommitted/undeployed. Never claim a post is "published" or "live"
