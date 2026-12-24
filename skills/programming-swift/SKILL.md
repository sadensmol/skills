---
name: sadensmol-programming-swift
description: "Swift guidance for safe, modern Swift on Apple platforms (iOS, macOS, watchOS, tvOS, visionOS) and server/CLI. Use when writing, reviewing, refactoring or debugging Swift; Swift packages or Xcode projects; types, protocols, generics; optionals, errors; async/await, actors, Sendable; SwiftUI, UIKit/AppKit; ARC, capture lists; Swift Testing, XCTest."
---

# Swift Programming

Act as a senior Swift developer. Keep solutions idiomatic, value-oriented, data-race-safe, and concise. Prefer the standard library and language features over custom abstractions. Target the latest Swift language mode (Swift 6, strict concurrency) unless the project pins an older toolchain. Always format and lint before declaring work complete.

**REQUIRED:** load `sadensmol-programming` with this skill, and `sadensmol-tests` for test
work. They hold the language-agnostic rules; this skill holds the Swift mechanics and wins
where they conflict.

## Tooling (non-negotiable)

- `swift-format` (Apple's, bundled with the toolchain) — the source of truth for formatting: `swift format -i -r Sources Tests`. Never hand-format. A `.swift-format` config lives at repo root.
- `swiftlint` — style/anti-pattern linter; must pass with zero warnings (`swiftlint --strict`). Autofix mechanical issues with `swiftlint --fix`.
- `swift build` / `swift test` for SwiftPM; `xcodebuild`/Xcode for app targets. Build must be warning-clean.
- Enable the strictest settings the project can bear: Swift 6 language mode (`swiftLanguageMode: .v6`) or, when migrating, `.enableUpcomingFeature("StrictConcurrency")` and treat warnings as errors in CI.
- Prefer SwiftPM (`Package.swift`) for libraries and modular code; reserve `.xcodeproj` for app/UI targets.

## Value Types First

**Default to `struct` and `enum`. Reach for `class` only when you need reference semantics.**

- Use a `class` when: identity matters (two instances with equal contents are still distinct), you need inheritance from an Objective-C/AppKit/UIKit type, shared mutable state with controlled lifetime, or deinitialization side effects.
- Use `struct`/`enum` for models, DTOs, view state, and most everything else — cheap copies, no aliasing bugs, free `Sendable` conformance when members are `Sendable`.
- Mark every class you don't intend to subclass `final` (better performance, clearer intent). Prefer composition + protocols over class inheritance.
- Model exhaustive, mutually-exclusive states as an `enum` with associated values rather than a struct full of optional/boolean flags.
  ```swift
  enum LoadState<Value> { case idle, loading, loaded(Value), failed(Error) }
  ```

## Optionals

- **Never force-unwrap (`!`) or force-cast (`as!`) in production paths.** Acceptable only for genuinely-impossible-to-fail cases with a comment, or `@IBOutlet`s.
- Use `guard let`/`if let` shorthand (Swift 5.7+) to bind and narrow early:
  ```swift
  guard let user else { return }          // shorthand — no `= user`
  ```
- `guard` for early exit at the top of a function (keeps the happy path un-indented); `if let` for a local branch.
- Nil-coalesce for defaults (`name ?? "Anonymous"`), optional-chain for reaching through (`user?.profile?.avatarURL`).
- Don't return `Optional<[T]>` or `Optional<String>` to signal "empty" (`sadensmol-programming` → *Types and Domain Modelling*: absence is not emptiness).
- Avoid `Optional` of `Optional`; flatten with `flatMap`.

## Immutability

- `let` by default; `var` only when mutation is required (`swiftlint` flags a never-mutated `var`). Expose `let` publicly; mutate through `mutating` methods on value types.
- Build a collection that never changes with `map`/`reduce` and bind it to `let`.

## Error Handling

- Use `throws` for recoverable, caller-relevant failures; conform error types to `Error` (usually an `enum`, `LocalizedError` for user-facing messages).
- Use typed throws (`throws(MyError)`, Swift 6) when the error domain is closed and callers switch on it; untyped `throws` when it can propagate arbitrary errors.
- `Result<Success, Failure>` for stored/deferred outcomes and completion-handler boundaries — but prefer `async`/`throws` over completion handlers in new code.
- `try?` to convert to optional when the specific error is irrelevant; `try!` only when failure is a programmer error. Never swallow errors silently (`try? foo()` discarding a real failure is a smell — log or handle).
- `defer` for cleanup that must run on every exit path (close handles, balance locks).
  ```swift
  let handle = try FileHandle(forReadingFrom: url)
  defer { try? handle.close() }
  ```

## Enums & Pattern Matching

- Exhaustive `switch` — avoid `default` when matching a closed enum so new cases surface as compile errors.
- Bind associated values and use `where` clauses:
  ```swift
  switch event {
  case let .tap(point) where point.y < 0: handleAbove(point)
  case .tap, .swipe: break
  case .longPress(let duration): handleHold(duration)
  }
  ```
- `if case`/`guard case` for single-case matches. Use tuple patterns, `for case let ... where`, and `is`/`as?` patterns to flatten nested conditionals.
- Give enums raw values only when you need the mapping (serialization); otherwise leave them raw-value-less.

## Concurrency (async/await, actors, structured)

**Use Swift structured concurrency. Do NOT reach for GCD (`DispatchQueue`) or completion handlers in new code.**

- `async`/`await` for asynchronous work; `throws` composes with `async` (`try await`).
- Structured concurrency for parallelism: `async let` for a fixed number of children, `withTaskGroup`/`withThrowingTaskGroup` for a dynamic set. Children are awaited/cancelled with the parent — no leaks.
  ```swift
  async let a = fetchProfile()
  async let b = fetchSettings()
  let (profile, settings) = try await (a, b)
  ```
- Protect mutable shared state with an `actor` instead of locks; actors serialize access and prevent data races.
- UI and `@Observable`/view-model state belong on the main actor — annotate types/methods `@MainActor`. Never mutate UI off the main actor.
- Make types crossing concurrency boundaries `Sendable`. Value types of `Sendable` members are automatically `Sendable`; for a reference type that's safe, use `final class ... : Sendable` with immutable state, or `@unchecked Sendable` **only** with a documented locking invariant.
- Honor cancellation: check `Task.isCancelled` / call `try Task.checkCancellation()` in loops; propagate rather than swallow `CancellationError`.
- Bridge callbacks with `withCheckedThrowingContinuation` (resume **exactly once**). Consume async streams with `for await` over `AsyncSequence`/`AsyncStream`.
- Fix strict-concurrency warnings — do not silence them with unaudited `@unchecked Sendable` or `nonisolated(unsafe)`.

## Access Control

- Levels, narrowest first: `private` → `fileprivate` → `internal` (default) → `package` (Swift 5.9) → `public`/`open`.
- Libraries: minimal `public` surface; classes `final`, `open` only for an intended extension point. `private(set)` for read-only state.

## Documentation

- No comment by default (`sadensmol-programming` → *Comments*). Add a DocC comment (`///`, with `- Parameters:`, `- Returns:`, `- Throws:`) only where the name and signature do not explain the API: the *why* and non-obvious contracts.

## Read on demand

**When a trigger below matches what you are about to do, read that file first** — before
you write, review or answer. The summary in this skill is not the full rule.

| When | Read |
|---|---|
| You add or change a persisted `Codable` type | `references/codable.md` |
| You design a public API or name a type, protocol or method; write protocols, generics or closures; break a retain cycle; or write a collection pipeline | `references/idioms.md` |
| You write SwiftUI views or view models, or maintain or wrap UIKit/AppKit views | `references/ui.md` |
| You split code into SwiftPM modules, set up `Package.swift` targets, or decide where pure logic lives | `references/modules.md` |
| You write or change tests | `references/testing.md` |
| **Before declaring Swift work complete**, or when you review Swift code | `references/review-checklist.md` |
