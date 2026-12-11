---
name: sadensmol-metabase
description: "Use when working with Metabase in any way: creating, changing, naming or reading a question, card, model, dashboard, dashboard filter, collection or alert, sending a Metabase alert to Slack or email, answering from a Metabase link (`/dashboard/<id>`, `/question/<id>`, `/collection/<id>`), or before any call to a Metabase MCP tool. Also when a Metabase filter shows no default, a dashboard filter has no effect, or a saved question fails with `missing FROM-clause entry`."
---

# Metabase

**Workspace names win.** When a `<workspace>-metabase` skill exists, load it after this one. It
holds the workspace's names, collections, databases and channels. Use the Metabase MCP server
of the workspace; server missing or not signed in → say so and stop.

## Name and place before you create (MUST FOLLOW)

Fill these in before the first write call:

| Field | How to get it |
|---|---|
| Existing object | Search first. Extend an object that already does the job; do not add a twin. |
| Collection | The collection of the closest similar object. A new one only when none fits. |
| Name | The pattern of the workspace skill. No skill: list the target collection and its siblings, and copy the pattern of the newest live objects. |
| Filter names | On an existing dashboard: the style of its own filters. On a new one: the workspace skill, else the sibling dashboards. |
| Description | Required on questions and dashboards: what one row is, the data source and exclusions, currency, time zone. An alert has no description field: put its trigger, thresholds and schedule on its question. |

- Copy separators and case exactly. Ignore archive collections: their names are not a pattern.
- Siblings disagree → follow the newest group that agrees.
- These rules are for new objects. Rename, move or archive an existing object only when the
  user asks.

## Write

- Read the server's own guide (`learn`) for the subject before the first complex write:
  template tags, dashboard filters, layout, chart settings.
- Pass every key of a write schema; unused keys are `null`.
- A card can sit on several dashboards. Before you change its query or columns, read the
  dashboards of its collection and the collections beside it.
- **A field filter on an alias** (`generate_series(…) AS cal(d)`, a subquery): the
  `native` + `template_tags` form drops the tag's `alias`, and the query fails with `missing
  FROM-clause entry for table …`. Save through `query`, as the full stored shape
  (`get_content` with `include: ["definition"]`), with `alias` on the tag. Every later SQL
  edit of that card uses the same form.
- **A filter default** goes on the dashboard parameter and on the question's template tag.
  Set the parameter `required` when no value makes no sense.
- **Changing a default on an existing filter:** Metabase remembers each
  user's last value per parameter id, and it beats the new default. Remove the parameter and
  add it again under a new id, then wire and place it, in one call.

## Alerts

- Create one only when the user asks: it posts to other people.
- The MCP tool schedules hourly at most. A faster alert is set in the Metabase UI by the user.
- Make the question edge-triggered: each run checks one closed time window, as long as the
  schedule interval, so an event posts once. Send on results, every time.
- An empty result proves nothing. Run the same logic on past data that must fire.

## Verify before you say it works

1. Run the saved question with the dashboard's default values and with a second set.
2. Read the dashboard or alert back. The read does not show filter defaults; step 3 does.
3. Open the dashboard at its clean URL and look: every filter shows its default. A "Reset
   filter to default" icon means a remembered value, or one from the URL, beats the default.
