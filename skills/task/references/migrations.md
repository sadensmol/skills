<!-- moved from SKILL.md; read on demand -->

## DB and data migrations — the user approves each one explicitly (MUST FOLLOW)

The user's rule (2026-12-04): every DB or data migration is named at the gate, its diff is
shown, and the user approves it explicitly. Agents add migrations that the task does not need.

- A migration is any schema migration file, data migration, backfill, or one-off data-change
  script, new or changed.
- **Unrequested = a deviation.** The task (title, description, criteria, comments) and the
  user's words do not ask for a migration → the migration diverges from the task. Say so in
  every question about it: "The task does not ask for a migration." Offer the option without
  the migration too.
- **Plan gate** (`references/plan.md`, step 6): `PLAN.md` lists each migration. The gate
  message in chat names each one. An unrequested migration is a critical open question
  that the user answers before the gate opens.
- **Diff gate** (`references/finish.md` → §4a, §4b): the chat message lists each migration
  file and shows its full diff inline. Ask one `ask-user` per migration: approve or drop.
- A plan approval or a diff approval never approves a migration. Only the user's explicit
  answer about that migration does. Log it (*User decisions log*).
- Dropped → remove the migration and its dependent code. It is new code: targeted gate,
  `review`, then the gate again. A new migration, or a change to an approved one, needs a
  new approval.
