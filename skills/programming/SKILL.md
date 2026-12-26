---
name: sadensmol-programming
description: "Base rules for every language skill: naming, repository finders, comments, code shape, domain types, value objects, layers, errors, logging, nil handling, backward-compatible data. Use when writing, reviewing or refactoring code in any language, with any sadensmol-programming-<lang> skill, or deciding where logic, validation or a conversion belongs."
---

# Programming Principles

The rules here hold in every language. A language skill adds syntax, tooling and idioms
on top; a workspace skill adds its own conventions. **On conflict: workspace skill >
language skill > this skill.** Examples are in Go; the rule is the same in any language.

## Before Changing Code

1. Check the code hierarchy first: base types, interfaces, composition.
2. Follow explicit project rules first. For a new feature, find the closest existing
   feature and replicate its shape: schema, API, layers, naming, tests. Use general
   guidance only where project rules and existing patterns give no answer.
3. Search before you write. Never add a function that already exists.
4. Keep the layer boundaries clean (see *Layers*).

## Rule of Three (MUST FOLLOW)

Below three, keep it plain and in place; at three, extract. It applies in every section:

- **Parameters:** up to 3 parameters (a context does not count) stay raw arguments. At 4+,
  pass one params struct (`…Data`, `…Params`) declared right above the method.
- **Reuse:** a value, condition, expression, query fragment or block used in fewer than 3
  places stays inline at each use — duplicate it for readability. At the 3rd use, extract
  it (variable, constant, helper).
- **Abstraction:** add a shared helper, generic type or shared package only at the 3rd
  concrete case or consumer. Two similar cases stay two plain copies.

Exceptions: type-to-type mapping always goes through a mapper (see *Layers*); an
interface follows its own rule (see *Code Shape*).

## Naming — Names Document the Logic

- A name says **what the code does**, in the entity's own vocabulary — not the
  caller's purpose and not invented jargon. A clear name replaces a comment.
- A finder that selects by entity state names the exact states: `XAndY` for AND,
  `XOrY` for OR. Never name by the consumer (`ForHistory`, `ForUI`), and never invent
  a state the entity does not have.
- **Never repurpose a well-named method.** Add a new, correctly named one and share the
  body.

## Comments

Hand-written code only: never touch a comment in a generated file — fix the generator.

**Default: write NO comment.** Keep one only if you can name the concrete misunderstanding
a competent reader would have without it.

- **The #1 repeated violation:** a comment above a query/filter predicate, a struct tag, a
  migration DDL, or a single added condition. Delete it.
- No doc comment that restates the declaration, name or signature; no narration of what
  the next line does or of an error-handling decision the code already shows.
- Keep a comment only for the why the code cannot carry — that single fact.
- Test code follows the same rules.
- Delete on sight: section banners, change-log comments, finished TODOs, commented-out code.
- **A stale comment is worse than none.** Fix or delete the comment above a line you touch.
- **Never ask for a comment in review** — rename, split, or let the type say it.

## Code Shape

- **NEVER create one-line wrapper functions** that only forward, rename, re-order, or pad
  defaults onto another function. Call the underlying function directly.
- **Do not name a value that is used once.** A condition, expression or query fragment
  used in one place stays inline at that place; never park it in a local variable or
  helper a few lines above (*Rule of three*).
- **An interface must earn its place:** multiple implementations, or a unit test mocks it.
  Otherwise inject the concrete type.
- **Composition over inheritance.** Prefer pure functions.
- **Build strings with formatting, interpolation or a builder — never `+` concatenation.**

### Service encapsulation

- **No duplicate service instantiation:** create a service once and pass it around.
- **Do not expose an internal service for one method call** — add a delegating method.

## Types and Domain Modelling

- **Domain types for identifiers and values** (`UserID`, `Email`), not raw `string` /
  `uuid`. Call the type's accessor, never a raw cast.
- **Rich domain models (MUST FOLLOW):** identity + intrinsic attributes form one value
  object, not an identifier plus a side table. Parse once at the boundary.
- **Domain logic on the domain type (MUST FOLLOW):** a predicate computed only from a
  type's own fields is a method on that type.
- **Mutually exclusive states are one sum type**; switch over it exhaustively, no `default`.
- **Immutable by default.**
- **Absence is not emptiness:** return an empty collection or string, never `null`/`nil`.
- **A value that is always present is non-optional.**
- **Check an optional before you dereference it (MUST FOLLOW)** — the function that
  dereferences owns the guard.
- **Validate at the boundary**; inner code trusts the types.
- **Narrowest visibility first.**

## Layers

- Calls go one way: transport → usecase (optional) → service → repository. Never skip a
  layer, never call upward.
- **API, domain and persistence models never cross into another layer.** The controller
  converts API → domain on read; services and repositories take only domain objects.
- **Every type-to-type conversion goes through a named mapper** (`toDomain()`, `toAPI()`,
  `asModel()`), even a one-line one.
- **Repository access respects domain boundaries (MUST FOLLOW):** another domain's data
  goes through that domain's service, never its repository.
- **A service knows nothing about its caller (MUST FOLLOW):** it exposes plain actions on
  its own domain (`Get`, `Inc`, `Reset`). The usecase that owns the flow picks the action.
  Never pass a caller-specific enum or flag into a service to pick its behaviour.
- **Keep pure logic free of the host framework**; the app layer is a thin adapter.

## Errors

- **Every error is returned XOR logged — never both, never neither (MUST FOLLOW).**
- **Never log and return.** The boundary logs once.
- **Best-effort work you deliberately do not return** is logged at the call site.
- **Every propagated error carries context** ("cannot X: cause") and keeps the cause
  inspectable.
- **Layer roles:** repository names the root cause; service/usecase adds context;
  controller returns it as-is.
- **Two errors must never meet in one return (MUST FOLLOW).** Exit early on the failing
  path; never weld one error's text into another.
- **Catch only what you handle.** No errors for non-exceptional control flow.
- **A guard fails closed (MUST FOLLOW).** A check, gate, validator or permission test refuses
  unknown or malformed input. A change that loosens a guard keeps, or adds, a test that proves
  each case it must still refuse. Never delete that test to make the change pass.

## Logging

- Product and money operations log at `Info` with every relevant ID.
- Flow tracing logs at `Debug` (omitted in production).
- Never log a secret or an API key.

## Backward-Compatible Data

Persisted models and released contracts change only in backward-compatible ways: a new
field is optional and emitted only when not at its default, decoding is lenient, and an
explicit version bump is only for a break a default cannot cover. What only the current
unreleased task added has no old data, so it needs no compatibility path. API contract
rules live in `sadensmol-programming-api`.

## Testing

**Load `sadensmol-tests` before you write, review, run or delete a test (MUST FOLLOW).**
It holds every test rule for all languages: what deserves a test, the owner layer, where a
test lives, oracles, determinism, pruning and gates. A language skill adds only its
framework mechanics and wins where the two conflict.

## Read on demand

**When a trigger below matches what you are about to do, read that file first** — before
you write, review or answer. The summary in this skill is not the full rule.
Each section above states its rules briefly; the reference holds the full text and examples.

- `references/comments.md` — read before you write or keep a comment, or review one.
- `references/code-shape.md` — read when you decide to wrap, extract, inline or add an
  interface.
- `references/naming.md` — read when you name a repository finder or a method that
  selects by entity state.
- `references/domain-model.md` — read when you add a value object, domain predicate or
  domain type, or decide where a conversion or repository call belongs.
- `references/backward-compatible-data.md` — read when you change a persisted model or a
  released contract.
- `references/errors.md` — read when you handle, wrap, swallow or catch an error.
