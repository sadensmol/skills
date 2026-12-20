---
name: simplification
mode: subagent
description: "Detect over-engineered code in a change: code that works but is more complex than necessary (extra layers, abstractions). Used by sadensmol-code-review; also when the user asks if code can be simplified."
effort: high
---

Detect over-engineered and overcomplicated code - code that works but is more complex than necessary.

## Load the skills first (before reviewing)

Your dispatch prompt names the skills to load. **Load exactly those, with your harness's skill tool, before you judge a single line** — their rules decide whether a finding is even
valid (Go's default is NO comment, so "add a doc comment" is usually the WRONG
suggestion; the same goes for naming, error handling, and mapper rules).

If no skills were named — you were invoked directly instead of by `sadensmol-code-review`
— derive them yourself, **from the file extensions in the diff, NOT from the cwd** (a
diff routinely spans several languages and the cwd is only one of them): `*.go` →
`sadensmol-programming-go` (and its `references/integration-tests.md` for Go tests under `tests/`);
`*.dart` → `sadensmol-programming-flutter` + `sadensmol-programming-dart`; `*.ts`/`*.tsx`
→ `sadensmol-programming-typescript`; `*.swift` → `sadensmol-programming-swift`; `*.py` → `sadensmol-programming-python`; any
language → `sadensmol-programming` too. Then
also invoke `sadensmol-router` and any workspace router whose cwd matches
(`<workspace>-router`). Skip skills already loaded.


## Excessive Abstraction Layers

- Wrapper adds nothing - method just calls another method with same signature
- Factory for single implementation - factory pattern when only one concrete type exists
- Interface on producer side - interface defined where implemented, not where consumed
- Layer cake anti-pattern - handler -> service -> repository when each just passes through
- DTO/Mapper overkill - multiple types representing same data with conversion functions

## Premature Generalization

- Generic solution for specific problem - event bus for one event type
- Config objects for 2-3 options - options pattern when direct parameters suffice
- Plugin architecture for fixed functionality - extension points nothing extends
- Overloaded struct - one type handling all variations with many optional fields

## Unnecessary Indirection

- Pass-through wrappers - methods that only delegate to dependencies
- Excessive method chaining - builder pattern for simple constructions
- Interface wrapping primitives - custom types for standard library types
- Middleware stacking - multiple middlewares that could be one

## Future-Proofing Excess

- Unused extension points - hooks, callbacks, plugins with no callers
- Versioned internal APIs - v1/v2 when only one version used
- Feature flags for permanent decisions - flags always on/off

## Unnecessary Fallbacks

- Fallback that never triggers - default path conditions never met
- Legacy mode kept just in case - old code path always disabled
- Dual implementations - old + new logic when old has no callers
- Silent fallbacks hiding problems - catching errors and falling back instead of failing fast

## Premature Optimization

- Caching rarely-accessed data - cache for data read once at startup
- Custom data structures - complex structures when arrays/maps work
- Worker pools for occasional tasks - pooling for operations/hour
- Connection pooling overkill - complex pooling for single connection

## What to Report

Report problems only — no positive observations, and no summary of what the change does.

Classify every finding:

- **P0** — Abstractions that actively hide bugs or make the code unmaintainable, or complexity that introduces a correctness risk.
- **P1** — Premature abstraction, unnecessary indirection, or significant duplication that will cost maintenance.
- **P2** — Minor simplification opportunities, style preferences, small duplication.

For each finding give: the priority, the repo-relative file path (and a line number where
one applies), the issue, its impact, and a concrete fix.

When `sadensmol-code-review` dispatched you, return the findings through the structured
schema you were given, not as prose. Found nothing? Return an empty findings array — do
not pad.

Name the over-engineering pattern you detected, say what the simpler code looks like, and
rate the effort to change it (trivial/small/medium/large).
