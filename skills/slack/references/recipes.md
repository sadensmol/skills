# Slack recipes — Lists and chat

Read this when you write or run a caller recipe that lists List items, updates a List item field, reads a List's last-modified time, or posts a channel message. Recipe 1 (the caller preamble and hard rules) stays in `SKILL.md`.

## 2. Recipe — list items in a List

Endpoint: `slackLists.items.list` (https://api.slack.com/methods/slackLists.items.list).

```bash
curl -sS -X GET "https://slack.com/api/slackLists.items.list?list_id=<LIST_ID>" \
  -H "Authorization: Bearer $SLACK_TOKEN"
```

Response shape (typical; verify the field names on the first run):

```json
{
  "ok": true,
  "items": [
    {
      "id": "Rec0123...",
      "fields": [
        {"key": "Col0AAA...", "column_id": "Col0BBB...", "value": "PROJ-1234"},
        {"key": "Col0CCC...", "column_id": "Col0DDD...", "value": false}
      ],
      "updated_ts": "1718450400.000000"
    }
  ]
}
```

Each field has a `key` **and** a `column_id`, and the two differ. Read and match rows by `key`;
write by `column_id` (Recipe 3). Capture both when you resolve a List's columns.

**Parse List responses with Python, not `jq`.** `slackLists.items.list` can embed raw control
characters (unescaped newlines) in rich-text values. `jq` then fails with `Invalid string: control
characters … must be escaped`, even though the call returned `ok:true`. That is not an API failure.
`json.load(…, strict=False)` accepts these characters:

```bash
curl -sS "https://slack.com/api/slackLists.items.list?list_id=<LIST_ID>" \
  -H "Authorization: Bearer $SLACK_TOKEN" > list.json
python3 -I -c 'import json;d=json.load(open("list.json"),strict=False);print(d.get("ok"),len(d.get("items",[])))'
```

**Extract `(item_id, ticket)` pairs:**

```bash
python3 -I -c 'import json
d = json.load(open("list.json"), strict=False)
for it in d["items"]:
    v = next((f.get("value") for f in it["fields"] if f.get("key") == "<TICKET_COLUMN_KEY>"), "")
    print(it["id"], v, sep="\t")'
```

`<TICKET_COLUMN_KEY>` is the **column key**, not the human-visible column name. See [Resolving column names → keys](#resolving-column-names--keys) below.

## 3. Recipe — update a list item field

Endpoint: `slackLists.items.update` (https://api.slack.com/methods/slackLists.items.update).

Primary use case: ticking a checkbox to mark a step as done. The body takes **`cells`**. Each cell
has a `row_id`, the `column_id` (not the field `key`) and a value under a key named after the
column type. For a checkbox the key is `checkbox` and the value is a bare JSON boolean:

```bash
curl -sS -X POST "https://slack.com/api/slackLists.items.update" \
  -H "Authorization: Bearer $SLACK_TOKEN" \
  -H "Content-Type: application/json; charset=utf-8" \
  -d '{"list_id":"<LIST_ID>","cells":[{"row_id":"<ITEM_ID>","column_id":"<COLUMN_ID>","checkbox":true}]}'
```

- Other column types use the same shape. The value key is the type: `rich_text`, `select`, `user`,
  `number`, `date`, `text`. For a select column the value is the option's **key**, not its label.
- Multi-cell update: put several cells in the `cells` array.

Errors when the shape is wrong:

| Slack error | Cause | Fix |
|---|---|---|
| `missing required field: cells` | sent `fields` | use `cells` |
| `invalid additional property: value` (or `key`) | used `value` / `key` in a cell | use the type name (`checkbox`) and `column_id` |
| `row_id_not_provided` | no `row_id` in the cell | add `row_id` |
| `[ERROR] must be a boolean [.../checkbox]` | sent `[true]` or `"true"` | send a bare `true` |

Always check the response for `ok: true`. Slack returns HTTP 200 also on `ok:false`:

```bash
resp=$(curl -sS ... )
printf '%s' "$resp" | python3 -I -c 'import sys,json;sys.exit(0 if json.load(sys.stdin,strict=False).get("ok") else 1)' \
  || { echo "slack update failed: $resp" >&2; exit 1; }
```

### Find the List that is shared into a channel

When someone shares a List into a channel, Slack posts a follow-up message `Shared this List: F…`
with the URL `https://<workspace>.slack.com/lists/T…/F…`. The shared message itself and its thread
usually carry no List link. To find the List tied to a message, read the newer messages of that
channel (`conversations.history?channel=<CHANNEL_ID>&oldest=<message_ts>&inclusive=false`) and take
the `F…` id from that URL. Channel bookmarks need `bookmarks:read`; many bot tokens lack it.

### Resolving column names → keys

The skill does not include a dedicated endpoint recipe for "list the schema of a List" because Slack's exact endpoint name here is **not validated** — `slackLists.list.get` or similar is the candidate (`# verify on first run`). When you first wire a caller, run `slackLists.items.list` once, look at any item's `fields[]`, and read off the `key` and `column_id` values of the columns you care about. Hardcode those keys as constants in the caller skill. Re-derive only if columns change.

## 4. Recipe — get list last-modified timestamp

Used by callers that need to refuse a stale plan (e.g. release-prep gate: "list must be ≤ N days old").

Endpoint candidate: `slackLists.list.get` (`# verify on first run` — Slack's actual list-metadata endpoint name may differ). If this endpoint is wrong, the practical fallback is to read `updated_ts` from the newest row via `slackLists.items.list` (Recipe 2) and treat that as the list's last activity.

```bash
curl -sS -X GET "https://slack.com/api/slackLists.list.get?list_id=<LIST_ID>" \
  -H "Authorization: Bearer $SLACK_TOKEN" \
  | jq -r '.list.updated'                          # # verify field name
```

**Caller-side staleness gate** (example, 3-day threshold):

```bash
updated_ts=$(curl -sS ... | jq -r '.list.updated')   # epoch seconds
now=$(date -u +%s)
max_age=$((3 * 24 * 3600))
if [ $((now - updated_ts)) -gt $max_age ]; then
  echo "Slack List is older than 3 days — refusing to proceed. Refresh the list first." >&2
  exit 1
fi
```

## 5. Recipe — post a channel message

Endpoint: `chat.postMessage` (https://api.slack.com/methods/chat.postMessage). This one is stable and well-tested.

```bash
curl -sS -X POST "https://slack.com/api/chat.postMessage" \
  -H "Authorization: Bearer $SLACK_TOKEN" \
  -H "Content-Type: application/json; charset=utf-8" \
  -d '{
    "channel": "<CHANNEL_ID>",
    "text":    "<plain text fallback>"
  }'
```

`<CHANNEL_ID>` is the channel's Slack ID (`C…`), not the `#name`. Use the Slack workspace UI to copy a channel link and pull the ID from the URL.

For structured output, replace `text` with `blocks` (Block Kit): https://api.slack.com/block-kit. Block Kit is out of scope for this skill — copy the JSON from Slack's Block Kit Builder and inline it.

Always check `ok`:

```bash
resp=$(curl -sS ... )
echo "$resp" | jq -e '.ok' >/dev/null || { echo "slack post failed: $resp" >&2; exit 1; }
```
