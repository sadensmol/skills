# Backend tests

Read this when you choose the layer of a backend test, or write an integration or e2e
test. A language skill adds the framework mechanics (for Go integration suites:
`sadensmol-programming-go` → `references/integration-tests.md`).

## Unit tests

- Only for branch-heavy domain logic: pricing, limits, state machines, permission rules,
  parsers, retry and idempotency math, date and money arithmetic.
- No unit test for a pass-through: a handler that calls a service that calls a
  repository, with no rule of its own. The integration test covers it better.
- Mock only what the unit calls out to. A unit test whose assertions are all "the mock
  was called with X" tests the wiring, not a rule: delete it, or assert the result.

## Integration tests

Run against real ephemeral dependencies (a container or a local instance of the database,
cache and queue). Mock only third-party services, at their real contract.

Cover:

- Authentication and authorization: no credentials → 401, wrong tenant or role → 403.
- Transactions: a failure in the middle rolls back the whole change.
- Uniqueness and constraints: a duplicate is refused with the right error.
- Duplicate and concurrent requests: idempotency keys, double submits, races on one row.
- Schema contracts: the request and response (de)serialize as the published contract says.
- Query behaviour that only the database shows (a plan, a lock, a partition), once per
  shared query, not once per caller.

Each test creates its own data and cleans it up. Tests do not depend on values that
another test or a shared seed file left behind.

## E2E tests

- About 5–15 critical journeys per product: sign-up and sign-in, the core transaction,
  permission denial, each critical external integration.
- No permutation matrix. One journey per path, the variations live in lower layers.
- An e2e test of a behaviour that an integration test owns covers the happy path and one
  representative failure.
- Run only the journeys that the change affects while you work. Rerun only the failed
  ones.
- A red e2e suite is fixed or the broken test is deleted with its reason. A suite that is
  merged red by habit is noise.

## Shared code with many implementations

When several modules implement one contract (adapters, providers, drivers), write the
contract test once in the shared code, as one table over all implementations. A copy of
the same test in each module is a duplicate.
