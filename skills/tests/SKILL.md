---
name: sadensmol-tests
description: "Test rules for every language and layer: what deserves a test, owner layer, where it lives, when to delete it. Use when writing, planning or reviewing tests (unit, integration, e2e, UI); 'cover with tests', 'full coverage'; a slow, flaky or red suite; pruning or merging tests; coverage, mutation or count gates; any language skill or QA agent writing tests."
---

# Tests

A test exists to catch one named defect. A test that catches no defect costs run time,
review time and refactor time, and it hides the tests that matter.

**Precedence: project or workspace skill > language skill > this skill.** A language skill
adds its framework mechanics in its *Testing* section and the testing files it points to. A
project's `AGENTS.md` or workspace skill can change any rule here on its own subject.

## The failure this skill prevents

Agents that write tests with no limit optimize for count and line coverage, not for
defects found. The result: tests that assert what a mock was told to return, markup and
selector checks, tests that read source or CI files, one parallel test file per ticket, the
same test copied into every module, and the same behaviour tested again on every layer.
The suite then grows past the code it tests, runs for hours, turns red, and gets skipped.

## Before you write a test (MUST FOLLOW)

1. **Name the defect.** Write one sentence: "fails when <the rule> breaks". No sentence →
   no test.
2. **Kill check.** Invert or delete the rule in the code under test (in your head or for
   real). The test must fail. A test that stays green is deleted, not kept "for coverage".
3. **Pick the owner layer** (*One layer owns a behaviour*). Do not add the same case on
   another layer.
4. **Find the feature's existing test file** and its pattern. Add the test there.
5. **Extend a table** when the test is one more input of an existing behaviour.

## What to write

- **Behaviour through public entry points:** an endpoint, an exported domain function, a
  user flow. Never a private helper, internal state or call order.
- **One layer owns a behaviour.**
  - Unit: branch-heavy pure logic — pricing, state machines, permissions, parsers,
    retry and idempotency math.
  - Integration: real boundaries with real ephemeral dependencies — the database,
    authn/authz, transactions and rollback, uniqueness, duplicate and concurrent requests,
    schema (de)serialization.
  - E2E: a small fixed set of critical journeys (about 5–15 per product). No permutation
    matrix.
  - A higher layer tests the happy path and one representative failure of a behaviour
    that a lower layer owns. Nothing more.
- **A request for "full coverage" or "integration and e2e tests"** means: every rule
  fully covered on its owner layer, plus one smoke path on the layer above. It never
  means every case on every layer.
- **Input variations are one table:** a table test, `parametrize`, `it.each`. Never ten
  copies of one test body.
- **Each test makes its own data.** No shared magic values that several tests depend on.
- **Diff scope.** Add tests only for the behaviour the change adds or fixes. Never add
  tests to untouched code unless a shared contract changed.
- **A bug-fix test carries one line** that names the failure it prevents.
- **A test lives with its feature.** One test file per feature or module, never one per
  ticket, task, run or QA round (`*_qa`, `<ticket>_test`, `qa/<ticket>/`).
- **A behaviour shared by N modules is tested once:** one table over all implementations,
  in the shared code. Never N copies.

## What never to write

- A test that only asserts a mock received the values the test gave it.
- A test of framework or library behaviour: the ORM saves a field, a component renders a
  prop, a router routes.
- Getters, setters, trivial mappers, pass-through CRUD with no rule of its own.
- A test that reads source, config, CI, docs or lock files as text, or parses code to
  check imports or structure. Make it a linter or a build rule, or drop it.
- Markup checks: CSS classes, element ids, script names, raw HTML substrings, broad
  snapshots. Server-rendered HTML included. Read `references/frontend.md`.
- A test written only to raise coverage or to kill a mutant.

## Never prune these

Keep them even when they look redundant. Merge duplicates, never delete the last one:

1. Authentication and authorization boundaries: cross-tenant access, privilege
   escalation, expired or tampered tokens.
2. Input validation at API boundaries: wrong types, oversized payloads, missing fields.
3. Money and state integrity: idempotency, double submission, races, partial-failure
   rollback.
4. Regressions of bugs that reached staging or production.

## Count is no goal (MUST FOLLOW)

- **Never gate on test count.** "The count is not below the base branch" blocks every
  cleanup. A gate may block a new skip marker; it never blocks a named deletion.
- **A coverage floor is at most 80% of the changed lines.** Lines above the floor get a
  test only when a named defect needs it.
- **Mutation score is a diagnostic**, run on critical modules to find dead tests. It is
  no floor that tests are written to reach.
- **Deleting a test is allowed** when you name the reason: duplicate, tautology, markup
  check, meta test, or a layer that another test owns. List the deleted tests in the PR
  body. The deleting commit is the restore point.
- A plan, a QA step or a review never asks for "more tests" without the defect each one
  catches.

## Running tests

- **Local tests run in parallel, like CI (MUST FOLLOW).** Use the project's own package
  and subtest parallelism (its CI values, at least 4 workers). Never force one worker.
- While you work, run only the affected tests. CI runs the full suite.
- Rerun only the failed tests, never the whole suite.
- A red or flaky suite is fixed, or the broken test is deleted with its reason. A suite
  that is skipped by habit protects nothing.
- **A red run of a test the task delivers blocks "done" (MUST FOLLOW).** Also when the cause
  looks like the environment (capacity, timeouts, a shared dev). Report `not done:` with the
  pass and fail counts and the grouped causes, keep the ticket's state, and ask the user. Only
  the user accepts a red delivered test.
- When a test fails, read the logs first. Never guess. A green rerun is no diagnosis.

## Test discipline (MUST FOLLOW)

- **Test-first applies to bug fixes only.** Does the behaviour already exist and
  misbehave? Yes → test first, watch it fail. No → code first, then the test. Never invoke
  `superpowers:test-driven-development` for new functionality.
- Never change production code while you write tests. If it must change, ask first.
- Use constants for test data.
- **The expected-value oracle is an independent implementation.** Never call the
  production function the test checks.
- **Black-box:** fake only dependencies, within their real contract. Never stub the
  code's own internals to force a path.
- **Assert on meaning**, not on library message text.
- **Reproduce a bug with the fewest entities**, with fakes as strict as the real
  dependency.
- One behaviour per test, named by the behaviour; Arrange-Act-Assert.
- Deterministic: inject the clock, network and storage. Poll instead of sleep, except to
  prove that something did NOT happen. Poll for every value you then assert.
- **Never weaken a test's oracle to reach green without the user's yes.**
- Write no comments in test code, except the one-line defect note of a bug-fix test.

## Red flags — stop and re-check

| Thought | Reality |
|---|---|
| "More tests are safer" | Each test costs run time and refactor time. Only a named defect pays for it. |
| "The user asked for full coverage" | Full coverage on the owner layer, one smoke path above. |
| "Integration already covers it, but e2e should too" | Happy path and one failure on e2e. No matrix. |
| "I'll add a new `_qa` file for this task" | Add to the feature's test file. |
| "Copy the test into each adapter" | One table over all implementations. |
| "Check that the page contains the script name" | Test what the user sees or does. |
| "The gate wants coverage/mutants" | Floors stop at 80% coverage; mutation is a diagnostic. |
| "Never delete a test" | Delete with a named reason; keep the *Never prune* list. |
| "Rerun the whole suite to be sure" | Rerun the failed tests. |

## Read on demand

- `references/oracles.md` — read when you compute an expected value, assert on an
  error, or need the full text of *Test discipline* and *Running tests*.
- `references/frontend.md` — read when you write or review a UI, browser, component,
  server-rendered page or visual test.
- `references/backend.md` — read when you choose the layer of a backend test, or write
  an integration or e2e test.
- `references/pruning.md` — read when you prune a suite, review tests for deletion, or
  set a coverage, mutation or test-count gate.
