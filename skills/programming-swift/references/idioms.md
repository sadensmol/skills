# Swift Idioms

Read this when you design a public API or name a type, protocol or method; write
protocols, generics or closures; break a retain cycle; or write a collection pipeline.

## Naming & API Design (Swift API Design Guidelines)

**Clarity at the point of use is the goal.** Read call sites aloud — they should form grammatical English phrases.

- Types, protocols: `UpperCamelCase`. Everything else (functions, methods, properties, cases, vars): `lowerCamelCase`. No `snake_case`, no Hungarian/`m_` prefixes.
- Include all words needed to avoid ambiguity; omit needless words that repeat type information.
  ```swift
  // ✗ redundant — the parameter type already says it's a String
  func remove(element: String)
  // ✓ reads at the call site: employees.remove(at: index)
  func remove(at index: Int) -> Element
  ```
- Name by role, not type (`greeting`, not `string`). Booleans read as assertions: `isEmpty`, `hasChanges`, `canEdit`.
- Methods with side effects read as imperative verbs (`list.sort()`, `queue.append(x)`); their non-mutating counterparts use the `-ed`/`-ing` rule (`sorted()`, `appending(x)`).
- Protocols describing *what something is* are nouns (`Collection`); protocols describing a *capability* end in `-able`/`-ible`/`-ing` (`Equatable`, `ProgressReporting`).
- First argument label reads into the method name; use `_` only when the first arg is truly the subject.
  ```swift
  func move(from start: Point, to end: Point)   // move(from: a, to: b)
  func contains(_ member: Element) -> Bool       // set.contains(x)
  ```
- Don't abbreviate (`viewController`, not `vc`) except for universally-known acronyms, which are all-caps or all-lower: `urlString`, `parseHTML`, `id`.

## Protocols & Generics (Protocol-Oriented)

- Program to protocols; put shared default behaviour in protocol extensions rather than base classes.
- Constrain generics with `where` clauses; prefer generics (`some`/`<T>`) over type-erased existentials for performance.
- **`some` vs `any`:** use `some P` (opaque type — one concrete type, static dispatch, no boxing) for parameters and returns whenever the concrete type is fixed at the call site. Use `any P` (existential — dynamic, boxed) only when you genuinely need heterogeneous storage (`[any Shape]`). Swift now requires the explicit `any` keyword — that syntactic weight is a hint to reconsider.
  ```swift
  func total(of shapes: some Sequence<Shape>) -> Double   // generic, fast
  var layers: [any Renderable]                            // heterogeneous, needs existential
  ```
- Keep protocols small and focused (one capability). Compose with `&` (`Codable & Sendable`).
- Prefer conditional conformances (`extension Array: Drawable where Element: Drawable`) over wrapper types.

## Closures

- Use trailing-closure syntax; for multiple trailing closures use labeled syntax.
- Always specify capture semantics for closures that outlive the current scope — `[weak self]` (then `guard let self`) to break retain cycles, `[unowned self]` only when self is guaranteed alive.
- Mark long-lived stored closures `@escaping`; non-escaping is the default and cheaper.
- Prefer `map`/`filter`/`reduce`/`compactMap`/`flatMap` over manual loops for transformations; use a `for` loop when side effects or early exit dominate.

## Memory Management (ARC)

- ARC is automatic; retain cycles are the failure mode. Break them with `weak` (optional, becomes `nil`) or `unowned` (non-optional, must outlive) references.
- Classic cycles: parent↔child (child holds parent `weak`), delegates (`weak var delegate`), and closures capturing `self` (`[weak self]`).
- Value types don't participate in ARC — another reason to prefer them.
- `deinit` is for resource cleanup only; don't rely on ordering across objects.

## Collections & Functional Style

- Reach for standard-library algorithms: `map`, `compactMap`, `filter`, `reduce`, `first(where:)`, `contains(where:)`, `sorted(by:)`, `prefix`, `zip`, `enumerated`.
- Use `lazy` when chaining transforms over large sequences to avoid intermediate allocations.
- Prefer `for element in collection` over index-based loops; use `enumerated()` only when you truly need the index.
- Use `Set`/`Dictionary` for membership/lookup instead of linear `contains` over arrays.
- Prefer `isEmpty` over `count == 0`.
