# Full multi-agent review — the inputs

Read this only for an explicit full multi-agent review (`SKILL.md` → step 2). The default is
the compact review (`references/compact.md`).

Fan the reviewers out as your harness's dispatch reference describes, passing these
inputs:

```json
{
  "filesCmd": "git diff --name-only <BASE>...HEAD",
  "diffCmd":  "git diff <BASE>...HEAD",
  "branch":   "<current branch>",
  "commits":  "<git log <BASE>..HEAD --oneline output>",
  "skills":   ["sadensmol-router", "<workspace>-router", "sadensmol-programming-go"],
  "testReads": ["sadensmol-programming-go → references/integration-tests.md"],
  "goal":     "<the stated goal of the change, if you know it — issue title, plan step, or user's words>",
  "security": "review"
}
```

Pass `args` as a real JSON object, never as a JSON-encoded string. Then wait for the
completion notification and collect the returned reports.
