---
name: sadensmol-upwork
description: "Freelancer Upwork account work in the browser: why invites, offers or views dropped, recent jobs and demand (job market scan), profile title, overview, skills, hours, portfolio items, Project Catalog projects, consultations, prices, free Connects, Upwork rules. Triggers: upwork, no invites, job proposals, connects, project catalog."
---

# Upwork freelancer account

Diagnose an Upwork freelancer account, measure what clients post, and tune the profile
to that demand. All work runs in the user's own logged-in browser. Use the browser server
that the browser gate of `sadensmol-router` selects.

## Read on demand

| When | Read |
|---|---|
| You collect or count job posts | `references/market-scan.md` |
| You list jobs for the user to apply to | `references/job-pick.md` |
| A click, field, upload or dropdown on Upwork does not react | `references/ui-automation.md` |

## Hard rules (MUST FOLLOW)

0. **Plan first, then act.** Before any change on the account, write a plan of every change
   (field, old value, new value, who sees it) and get the user's approval on a question page
   (`sadensmol-router` → `references/browser-gate.md` → *Profile sites: plan first*). Reading
   and measuring need no plan.
1. **Spend nothing.** Paid features stay off unless the user names that feature. Before you
   recommend a toggle, open its dialog and read the cost. It is often in Connects, not money.

   | Feature | Cost |
   |---|---|
   | Freelancer Plus, or any plan upgrade | money each month |
   | Buy Connects | money |
   | Boost your profile, Boost a proposal, Boost a message | Connects bid |
   | Open for work / availability badge | Connects every week |
   | Submit a proposal | Connects for each job |
   | Work Now | no fee, but you agree to start work the same day |

   Most "earn free Connects" tasks first spend Connects (proposals, boosts, the badge).
   Read the Earn Connects page. Report the tasks that are free, and do none that costs.
2. **No contact info, and no route to it.** Upwork's rule covers the profile, the portfolio,
   catalog projects, and every site they link to. That means no email, phone, messenger,
   social handle, or link to a page that shows one. Before you link a site, read the whole
   page, footer included. Check a public code-host profile too: it often shows an email
   or a social handle. A portfolio link is allowed only when that whole check finds no
   contact info. When in doubt, use images and text only, with no links. The profile
   overview rejects all external links.
3. **Gallery images for the catalog and consultations.** No watermarks, no personal data,
   no names of other platforms or companies, no text-heavy screenshots, and only images
   the user owns. A stock photo from the user's own blog is not proof of rights: leave it
   out. Make a simple diagram cover instead (`references/ui-automation.md` → *Images*).
4. **Ask before you agree in the user's name.** Ticking policy or Terms of Service boxes,
   and submitting a catalog project or consultation, need the user's OK. Consultation
   availability hours are the user's call: ask them.
5. **Facts come from the user's sources, and from the live version.** Take numbers and
   project claims from the user's own site, repositories or CV. Re-read the live page
   before you publish a number: a local copy may be out of date. Never claim a skill,
   game type or result that no source shows.
6. **Back up before you overwrite.** Save the current title and overview text to the
   session's scratch folder before you replace them.
7. **The user's session only.** Never type a password or a 2FA code. If Upwork shows a
   login, a captcha or a restriction notice, stop and ask the user. Use the normal UI:
   never call Upwork's internal APIs with the user's session.

## Workflow

### 1. Diagnose: why no work?

Read these pages before you change anything:

| Page | What to read |
|---|---|
| My stats (`/nx/my-stats/`) | profile views and invites over 7, 30 and 90 days; proposals sent and viewed; Job Success Score |
| Proposals (`/nx/proposals/`) | active and submitted proposals with dates; offers; invites |
| Proposals → Archived | when the user last applied; what the recent invites were about |
| Connects history and Earn Connects | balance, what was spent and earned, open free tasks |
| Profile page | title, overview, skills, hours per week, the paid toggles, portfolio, catalog |

Usual causes, strongest first:

- **Few proposals sent.** Upwork is mostly pull: invites alone rarely bring real work.
  Count the proposals of the last 30 days.
- **Invites are junk.** Surveys, data collection and AI-training gigs. Count only real
  development invites.
- **The title promises what the work history and portfolio do not show.** For example,
  an AI title with no AI item in the portfolio.
- Hours set to "As needed", or an empty project catalog.

### 2. Measure demand

Scan recent job posts for the user's areas and for nearby ones. Follow
`references/market-scan.md`. Report volume per query, top skill tags, keyword hits, rate
spread and competition. Report what fits the user, and what has almost no jobs.

### 3. Change the profile

Since May 2026 Upwork has one profile per freelancer: specialized profiles are gone.
Upwork picks which work it shows each client. So cover each area of the user's work with
its own portfolio items and catalog projects, and write a separate cover letter per area.

| Element | Limit | What to do |
|---|---|---|
| Title | 70 characters | the in-demand terms the user can prove; drop terms that few jobs use |
| Overview | 5,000 characters, no links | the first 2 lines show in search: role, proof (badges, hours, success score), outcome. Then one section per area, then a proof section |
| Skills | 20 | match the skill tags of the scanned jobs; drop generic ones |
| Hours per week | radio | "Less than 30 hrs/week" or more, never "As needed" when the user wants work |
| Portfolio item | title 70, description 600, 5 skills, image at least 400×300 | one item per proof project; newest goes first |
| Catalog project | title "You will get …" max 75 characters and at least 7 words; tier title 30; tier description 80 | one project per offer that matches posted jobs |
| Consultation | rate per 30 minutes; time zone and weekly hours are required | a short list of topics the user can advise on |

Price the catalog tiers from the user's hourly rate: price = estimated hours × rate.
Three tiers of about 8, 20 and 40 hours fit a small, a medium and a full delivery.
Set "maximum simultaneous projects" low for a part-time freelancer.

Changing text alone rarely fixes the result. Say so, and name the real lever: proposal
volume, proof items and catalog offers.

### 4. Verify every save

After each save, reload the page and read the value back: title, overview text, skill
chips, hours, prices, portfolio titles. A closed dialog does not prove a save. In the end,
check the catalog dashboard. Upwork lists each catalog project and consultation as
Approved, Under review or Drafts.

## Best practices to get more clients

- **Apply regularly**, and only with the user's OK (each proposal costs Connects). Pick
  posts under 24 hours old with fewer than 10–15 proposals, from a client that passes
  `references/job-pick.md`. Open the proposal with the
  client's problem and one matching proof item.
- **Answer invites fast.** Response time shows on the profile.
- **Give proof for every area of work:** a portfolio item, a catalog project, and a
  paragraph in the overview.
- **Sell fixed-scope offers.** Catalog projects and consultations let clients buy from
  you without a job post.
- **Write in the clients' words.** Use the terms that recent posts use, and only those
  the user can prove.
- **Keep facts current.** Update numbers, badges and links when the source changes.
- **Measure, then change.** Compare views, invites and proposal views 2–4 weeks after an
  edit.

## Common mistakes

| Mistake | Fix |
|---|---|
| Recommending the "Open for work" badge as free | read its dialog first: it costs Connects every week |
| Linking the user's own site from the portfolio | its footer had messenger and social links: no links at all |
| Publishing numbers from a local copy of a page | re-read the live page; the copy was out of date |
| Using the profile-page screenshots as catalog gallery | the rules reject text-heavy images: make a diagram cover |
| Reporting "saved" after the dialog closed | reload and read the value back |
| A one-search market view | run several queries and read the titles: a query also matches unrelated jobs |
| Recommending posts by their rate alone | a $90/hr post from a weeks-old account with $0 spent is bait: check the client box (`references/job-pick.md`) |
