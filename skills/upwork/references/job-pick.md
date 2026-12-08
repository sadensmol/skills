# Pick jobs to apply to: skip scams and empty clients

Read this before you list jobs for the user to apply to. A search tile hides most client
facts, so open each candidate post and read its *About the client* and *Activity on this
job* boxes. Never open *Apply*.

## The client must prove it pays (MUST FOLLOW)

A post's rate is only a claim. Judge it by the client's own history, never by the post text.
Skip the post when any of these is true:

| Signal | Where to read it | Why |
|---|---|---|
| Account newer than 90 days **and** no money spent | *Member since*, *total spent* | no proof the client ever pays |
| Payment method not verified | *About the client* | Upwork has no card on file |
| Offered rate far above the client's own *avg hourly rate paid*, or a high rate with no spend history | client box vs the post rate | a high rate from an empty account is bait |
| The post demands talent in one country, and the client is in another | post text, *Location*, client country | a recruiting or identity-harvest funnel |
| Many invites, most unanswered (for example 60 sent, 54 unanswered) | *Invites sent*, *Unanswered invites* | mass outreach, not a real hire |
| A new account that hires many people at once, or has many open jobs with a low hire rate | *Needs to hire N*, *open jobs*, *hire rate* | a funnel, not a project |
| Many freelancers already in interviews on a new account (10 or more) | *Interviewing* | a funnel |
| A vague post: no product, no stack detail, no deliverable ("Golang developers needed") | the description | a template post |
| The same template text in posts from several accounts | compare titles and text across the scan | a template farm |
| The client's other open jobs have no link to this one (a photographer next to a backend job) | *Other open jobs by this client* | an account that posts anything |
| The post asks for contact outside Upwork, an unpaid test, a software install, or a payment from you | the description | a scam |

## Keep a post only when the client looks real

Prefer posts with all of these: payment verified, at least $1K spent, a hire rate of 50% or
more, reviews of 4.5 or more, an *avg hourly rate paid* near the offered rate, and a
description that names the product, the stack and the deliverable.

## The user's own filters

The user may keep extra filters in the workspace registry under `settings.json` → `upwork`.
Read that key, and apply it before you open any post. Ask the user before you add a value.
Never write a country list into this skill.

| Key | Meaning |
|---|---|
| `job_types` | `["hourly"]` skips fixed-price posts; in the search URL add `t=0` |
| `min_hourly_rate` | skip a post whose top hourly rate is lower |
| `skip_client_countries` | skip a client from one of these countries |

## Report

For each kept post give the link (`https://www.upwork.com/jobs/~<id>`), what the work is,
the rate, the proposals and interviews, the Connects cost against the user's balance, and the
client facts you checked: country, member since, total spent, hire rate, avg rate paid.
List only the kept posts: never list the skipped ones or why they were skipped. When nothing
is left, say so in one line. Never pad the list with weak posts.
