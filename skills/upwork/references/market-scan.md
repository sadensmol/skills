# Market scan: what clients post now

Measure demand from real job posts, not from guesses. The scan only reads search pages,
so it costs no Connects. Never open "Apply".

## Queries

Use 10–15 queries: the user's core skills, their areas (for example *golang*, *AI agent*,
*RAG*, *MCP server*, *igaming*), and nearby areas the user could serve. A query matches
loosely: *claude skills* also returns video-editor jobs. Read the titles before you
count a query as demand.

## Collect

Search URL, newest first, 50 per page:

```
https://www.upwork.com/nx/search/jobs/?q=<query>&sort=recency&per_page=50&page=<n>
```

Load each page in one browser script. Read the tiles and stop paging when the last tile is
older than the window (for example 14 days). Keep the pace slow: one page at a time, with
a short wait, and stop if Upwork shows a login or captcha challenge.

```js
async (page) => {
  const queries = ['golang', 'AI agent', 'RAG'];           // the user's queries
  const out = [];
  for (const q of queries) {
    for (const pg of [1, 2]) {
      await page.goto(`https://www.upwork.com/nx/search/jobs/?q=${encodeURIComponent(q)}&sort=recency&per_page=50&page=${pg}`);
      await page.waitForSelector('article.job-tile', { timeout: 15000 }).catch(() => {});
      await page.waitForTimeout(1500);
      const jobs = await page.$$eval('article.job-tile', els => els.map(e => {
        const t = e.innerText, g = re => (t.match(re) || [])[1] || '';
        return {
          id: e.getAttribute('data-ev-job-uid'),             // dedupe key across queries
          title: (e.querySelector('h2 a, a[href*="/jobs/"]')?.innerText || '').trim(),
          posted: g(/Posted\s+([^\n·]+)/).trim(),            // "3 days ago", "2 weeks ago"
          proposals: g(/Proposals:\s*([^\n]+)/),             // competition band
          rate: g(/((?:Hourly|Fixed price)[^\n]*)/),
          level: g(/\n(Entry level|Intermediate|Expert)\n/),
          skills: [...e.querySelectorAll('[data-test="token"], .air3-token')].map(s => s.innerText.trim()),
          desc: (e.querySelector('p')?.innerText || '').slice(0, 600),
        };
      }));
      out.push(...jobs.map(j => ({ ...j, q })));
      const last = jobs[jobs.length - 1];
      if (!last || /([3-9]|\d\d) weeks|month/.test(last.posted)) break;   // past a 14-day window
    }
  }
  return JSON.stringify(out);
}
```

The result is large. Save it to a file in the session's scratch folder, and analyse it
there. Do not read it inline.

## Measure

Dedupe by `id`, and keep only posts inside the window. For a 14-day window, keep a post
whose `posted` text says *minutes ago*, *hours ago*, *yesterday*, *N days ago*, *last
week* or *2 weeks ago*. Drop *3 weeks ago* and older, and *month*. Then report:

| Measure | How | Read it as |
|---|---|---|
| Volume per query | posts in the window; a full page means "50+" | where the demand is |
| Skill tags | frequency of `skills` tokens (drop `+3` style overflow tokens) | the words for the profile skills list |
| Keyword hits | count terms in title + description + skills (*claude*, *rag*, *mcp*, *n8n*, *golang*, …) | the words for the title and overview |
| Rate spread | hourly upper bound: median and 75th percentile; share at or above the user's rate | whether the user's rate fits |
| Competition | proposals band; share with "50+" | apply early, or pick niche posts |
| Level | Expert / Intermediate share | how to pitch |

Then read 10–15 titles per relevant query, and list the posts that fit the user exactly.
They show the shape of a good catalog offer: for example, "build a small MCP server",
"review my RAG and fix wrong answers".

Report areas with almost no real jobs too. A query can return many posts that are
off-topic: marketing, writers or artists for an industry query. Count only the
development posts.
