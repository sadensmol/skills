---
name: sadensmol-github
description: "GitHub with the gh CLI: repositories, reading files and docs, pull requests, issues, releases and release notes, stacked PRs (--base chain, rebase --update-refs, bottom-up merge). Use also BEFORE gh repo create or gh repo rename, to pick the repo name and its public or private visibility."
---

# GitHub Integration

This skill provides guidance for interacting with GitHub repositories using the `gh` CLI tool.

## Public release notes (MUST FOLLOW)

A release description that people outside the team read (a GitHub release, a public API
changelog for partners) is a short public summary. It is not an engineering diff.

- **Range:** compare the new tag with the last *published* release (`gh release list`, the
  `Latest` row), not with the previous tag. Unpublished tags in between belong to the new
  description.
- **Source:** when the repository keeps a public changelog, take its entries for that range
  and shorten them. Otherwise read the diff of the public contract (specs, docs), not the code.
- **Write** one short line per change that the reader sees: a new or changed field, value,
  endpoint, behaviour or error code. Group the lines by public API or area.
- **Leave out:** ticket and issue ids, PR numbers, commit SHAs, branch names, internal service
  and repository names, generated-client and version-string bumps, CI, tooling, build and
  doc-site changes, "documentation only" notes, and any internal reasoning.
- **Deliver** only the description text, ready to paste. No analysis, range notes or
  follow-up remarks around it.

## Repository names and visibility (MUST FOLLOW)

These rules apply to every repository you create or rename under the user's own GitHub
account. A workspace organisation names its project repos by its own rules
(`sadensmol-project`).

**Shape:** `<category>_<name>`. An underscore separates the category from the name. Inside
the name, join words with hyphens, in lower case: `learning_system-design`, `test_git-backup`.
Never `article-go-gems` (hyphen after the category) or `test_url_shortener` (underscores
inside the name).

| Category | Holds | Visibility |
|---|---|---|
| `work_` | the private repo of one workspace: `work_<workspace>` | always private |
| `test_` | a take-home or interview task, named after the company (`test_acme`); a sandbox to try a tool (`test_git`) | always public |
| `learning_` | notes and code from study of one subject (`learning_go`) | always public |
| `practice_` | exercises (`practice_algorithms`) | always public |
| `article_` | the code of one article (`article_go-gems-1`) | always public |
| `plan_` | a study or work plan (`plan_deep-learning`) | always public |
| `game_` | a game | ask the user |
| no prefix | a standalone product, tool or site (`blogger`, `example.com`) | ask the user |

A fork keeps the upstream name.

**Before you create a repository, ask the user when any of these is true:**

- The category is not clear, or the repo fits two categories.
- The name has no clear short form.
- The visibility is not fixed by the table above.
- The user asked for a visibility that is different from the table.

Ask one short question that shows the proposed name and visibility. When the table fixes both
and the name is clear, create the repo and do not ask.

## PR assignee (MUST FOLLOW)

The PR assignee is the person who works on the PR: the operator (`@me`), always. Whoever
should look at it goes in `--reviewer`. A user's "assign the PR / the task to X" is
`--reviewer X` (plus the tracker assignee), never `--assignee X` and never removing `@me`.
No instruction overrides this.

## Reading files

`gh api repos/{owner}/{repo}/contents/{path} --jq .content | base64 -d`. URL-encode spaces
and special characters in the path (`01. general.md` → `01.%20general.md`).

## Stacked Pull Requests

A stack is a chain of small PRs. Each PR uses the previous branch as its base, not `main`.

### REGISTER THE STACK WITH GITHUB — ALWAYS (MUST FOLLOW)

**Whenever you open two or more PRs in a base chain, register the stack.** The base
chain alone does NOT create one. Use `--input -` with real JSON, never `-f`.

Rules (full text, commands and fallbacks in `references/stacked-prs.md`):
- Always pass `--base` explicitly.
- Use `--force-with-lease`, never plain `--force`.
- Never rebase a parent branch without restacking its children.
- Merge bottom-up. Always rebase `--onto origin/main` after a squash-merge.

Read `references/stacked-prs.md` before you create, view, update, register or merge a
stack (sections *Create a Stack*, *View a Stack*, *Update a Stack After Review*,
*Merge a Stack*, *When Not to Stack*).

## Delete the remote branch after a merge

`gh pr merge --delete-branch` can leave the **remote** branch behind. In a worktree, gh
tries to check out the default branch to drop the local copy, fails with `fatal: 'main'
is already used by worktree at …`, and aborts silently after the merge. GitHub's
auto-delete is per-repo and can be off. A surviving branch makes the next push to it
fail as non-fast-forward.

After a merge, confirm it happened, then delete and verify:

```bash
gh pr view <pr> --json state,mergedAt --jq '"\(.state) \(.mergedAt // "NOT MERGED")"'
# proceed only on MERGED:
git push origin --delete <branch> 2>/dev/null           # no-op if gh managed it
git ls-remote --exit-code origin <branch> && echo "STILL ON GITHUB — delete it"
```

Never run the delete unconditionally after `gh pr merge`. A failed merge (unmet
requirements, missing review) can still exit in a way a chained command ignores, and
deleting the branch then **closes the open PR**. Recovery: re-push the branch and
`gh pr reopen <pr>`.
