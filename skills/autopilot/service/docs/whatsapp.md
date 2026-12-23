# WhatsApp channel

A project can have one WhatsApp group next to its Slack channel. Slack stays the main channel: runs, cards, buttons and
test threads live there. The group is a second place to talk to Autopilot and to hear about the project's runs.

The service uses only the official WhatsApp Business Cloud API. It never automates a normal WhatsApp account.

## What works in the group

| The owner sends | What happens |
|---|---|
| A text | The control room gets it as `autopilot request <n> in #<channel> (WhatsApp)`. Its answer comes back in the group only. |
| A voice note | The service downloads it from Meta, turns it into text with `voice.transcribe`, and hands the text over. The answer comes as text, then as a voice note. |
| `status` | A text board of the project's Slack channel: the running test, the PRs ready to merge with `merge <KEY>`, the work in progress, and the Slack thread links. |
| `start <KEY>` | The run starts in a new line of the project's Slack channel: `▶️ <KEY> <title>: started from WhatsApp.` |
| `test` or `test <repo>` | The test starts in a new line of the Slack channel: `🧪 Test of <repo> asked from WhatsApp.` Bug reports go to that Slack thread. |
| Work that the control room decides | The issue gets the WhatsApp message id as its source. The run starts in a new Slack line. The group gets the control room's answer. |
| Any other message type | One line: `Only text and voice messages work here.` |

The group also gets each general run event of the project as plain text: a run start, a question that needs the owner,
a ready PR, a rework, a live merge, a stuck run, a cancel, a closed PR, a done run and a test that is up. An answer to a
Slack question goes only to Slack; an answer to a WhatsApp question goes only to the group.

Only the owner joins the group: the service approves no one else (see *Create the group of a project*).

Limits of WhatsApp groups: no buttons, no edits of sent messages, at most 8 participants. Use the text commands, or
Slack for the buttons.

## Before you start

1. The business needs an eligible Official Business Account and a Cloud API phone number with the Groups API.
2. Make a Meta app with the WhatsApp product. Give the system user the permissions `whatsapp_business_messaging`
   and `whatsapp_business_management`, and make a permanent access token.
3. Subscribe the app's webhook to the fields `messages`, `group_lifecycle_update` and `group_participants_update`.
4. The webhook needs a public HTTPS address that forwards to `whatsapp.listen` on the device, for example a Cloudflare
   tunnel. The callback path is `/webhooks/whatsapp`. Meta checks it with your verify token.

## Settings

Add to `.workspace/autopilot/secrets.env` (check the key names only, never print the values):

```
WHATSAPP_ACCESS_TOKEN=...
WHATSAPP_APP_SECRET=...
WHATSAPP_VERIFY_TOKEN=...
```

Add to `config.yaml`:

```yaml
owner:
  whatsapp_user_id: "<the owner's business-scoped user id, the from_user_id of the owner's messages>"
whatsapp:
  phone_number_id: "<the Cloud API phone number id>"
  business_account_id: "<the WhatsApp Business Account id>"
  listen: "127.0.0.1:8091"
  # optional: graph_url (default https://graph.facebook.com/v23.0)
  convert_audio: ["ffmpeg", "-y", "-i", "{in}", "-c:a", "libopus", "{out}"]
  event_template:
    name: "autopilot_event"
    language: "en"
```

- Without a `whatsapp` block the service is Slack only, as before.
- With the block, the service needs `phone_number_id`, `business_account_id`, `listen`, `owner.whatsapp_user_id` and
  the three secrets. `check-config` names a missing key and its file, never a value.
- `convert_audio` turns the spoken WAV answer (`{in}`) into Ogg/Opus (`{out}`). The service runs it without a shell.
  It is required when `voice.speak` is set; its program must be on `PATH`.
- `event_template` is optional. It needs `name` and `language`. The template has one body parameter: the event text.

## Create the group of a project

1. Run `autopilot whatsapp-group <project>`. The service creates the group with the project's Slack channel name and
   `join_approval_mode` `approval_required`, waits until Meta lists it (up to two minutes) and prints its id and
   invite link.
2. Add the id to the project file `.workspace/projects/<project>.json`:

   ```json
   "whatsapp": {"group_id": "<id>"}
   ```

3. Run `registry.py check`, then restart the service. Ask to join the group with the invite link from the phone of
   `owner.whatsapp_user_id`.

Each join by the invite link needs an approval, because every member reads the project's run events. The webhook
approves a join request (`group_participants_update`, type `group_join_request_created`) only when its `user_id` is
`owner.whatsapp_user_id` and the group is a served one. Every other request stays pending; nobody else joins.

Two groups with the project name are an error that names both ids: put the right one in the project file.
One group id in two project files is an error that names both files.

## The service window and templates

WhatsApp takes free-form messages in a group for 24 hours after the owner's last message there. Outside that window
the service sends each event as `event_template`. Without a template it skips the event for that group, and Slack
still has it. When Meta refuses a message because the window closed (error 131047), the service sends the template
once. A failed send is logged and never retried; the Slack post and the run go on. Template messages can cost money:
see Meta's pricing for your country.

## Voice

The group's voice notes use the same `voice.transcribe` and `voice.speak` commands as Slack (`setup.md` → *Voice
messages*). The service fetches media only from Meta hosts with the access token. The answer is converted with
`convert_audio` and sent as a voice note. Voice off, no speech, a failed download and a failed conversion each give
one line in the group.

## Harnesses

The channel layer is in the service. Claude Code, OpenCode and Antigravity use it through the same `autopilot`
verbs: `request-answer`, `request-issue`, `start` and `whatsapp-group`.
