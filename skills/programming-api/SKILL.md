---
name: sadensmol-programming-api
description: "API design: REST, OpenAPI/Swagger, gRPC/protobuf. Use when designing, changing or reviewing an endpoint, contract or spec (`api.yaml`, `openapi.yaml`, `swagger.yaml`, `*.openapi.yaml`, `*.swagger.json`, `*.proto`): paths, methods, status codes, errors, pagination, filtering, idempotency, versioning, compatibility, schemas, `summary`/`description`, oapi-codegen, `buf`, streaming, deadlines."
---

# API Design

**Precedence.** A project's own API guide wins over this skill. Read it first when the
project has one. This skill fills the gaps.

## Read on demand

**When a trigger below matches what you are about to do, read that file first** — before
you write, review or answer. The summary in this skill is not the full rule.

| When you… | Read |
|---|---|
| design or change a REST endpoint: path, method, status codes, errors, pagination, filters, idempotency, concurrency, versioning | `references/rest.md` |
| write, change or review an OpenAPI / Swagger spec: descriptions (one fact, one place), version, `operationId`, components, schemas, polymorphism, security, linting, breaking-change checks | `references/openapi.md` |
| design, change or review a gRPC service or a `.proto` file: naming, field numbers, enums, status codes, deadlines, retries, pagination, streaming, `buf` | `references/grpc.md` |

## Core rules

- HTTP success is always `200`, never `201`, `202` or `204` (`references/rest.md` →
  *Core rules*).
- Design the contract in the spec (OpenAPI or `.proto`) first. Generate the server and
  client code from it. Never hand-edit generated code.
- No field that is derivable from sibling fields of the same object (`available` when it
  equals `progress == maxProgress`). The client computes it.
- No request parameter that only echoes server-owned state back for a sync check. The
  server owns the state and decides alone.
- A released contract changes only in backward-compatible ways. A breaking change needs a
  new version (`references/rest.md` → *Compatibility and versioning* /
  `references/grpc.md` → *Compatibility*).
- Lint every spec change and diff it against the released spec for breaking changes
  (`references/openapi.md` → *Tooling*, `references/grpc.md` → *Tooling*).
