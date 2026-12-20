---
name: sadensmol-programming-typescript
description: "TypeScript guidance for idiomatic, type-safe code with strict typing. Use when writing, reviewing, refactoring or debugging TypeScript; setting up a project (tsconfig, build, lint); type patterns (generics, discriminated unions, utility types); type errors; type-safe APIs or data structures; tests with Vitest or Jest."
---

# TypeScript Programming

**REQUIRED:** load `sadensmol-programming` with this skill, and `sadensmol-tests` for test
work. They hold the language-agnostic rules; this skill holds the TypeScript mechanics and
wins where they conflict.

## Core Principles

### Strict Typing

- Enable `strict: true` in tsconfig.json - never disable strict checks
- Avoid `any` - use `unknown` for truly unknown types, then narrow
- Prefer explicit return types on exported functions
- Use `as const` for literal types, avoid type assertions (`as`)

### Functional Patterns

- Immutability via `readonly` arrays/objects, `Readonly<T>`, `ReadonlyArray<T>`
- Avoid classes unless modeling stateful entities with clear lifecycles

### Modern Idioms

- Discriminated unions for state modeling
- Template literal types for string manipulation
- Satisfies operator for type checking without widening
- Optional chaining (`?.`) and nullish coalescing (`??`)

## Code Review Checklist

When reviewing TypeScript code, verify:

- [ ] No `any` types (use `unknown` and narrow)
- [ ] Explicit return types on exported functions
- [ ] Discriminated unions for complex state
- [ ] Immutable by default (`readonly`, `Readonly<T>`)
- [ ] Proper error handling (Result types or explicit throws)
- [ ] No type assertions (`as`) unless unavoidable

## Read on demand

**When a trigger below matches what you are about to do, read that file first** — before
you write, review or answer. The summary in this skill is not the full rule.

| When | Read |
|---|---|
| You model state, IDs or input types (discriminated unions, branded types, utility types), or write generics, conditional or mapped types, type guards, Result types or async patterns | `references/patterns.md` |
| You write or change tests: Vitest/Jest setup, mocks, timers, async tests, table tests, inline snapshots | `references/testing.md` |
| You create a project, or change `tsconfig.json`, the build tool (tsup, esbuild, tsc), ESLint or path aliases | `references/project-setup.md` |
