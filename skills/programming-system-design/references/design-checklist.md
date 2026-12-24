# System Design Checklist

Read this when you check a design against review criteria.

## Core Principles

**Modularity**: single responsibility, high cohesion, low coupling, clear interfaces

**Scalability**: horizontal scaling capability, stateless design, efficient queries, caching strategies

**Maintainability**: clear organization, consistent patterns, easy to test and understand

**Security**: defense in depth, least privilege, input validation at boundaries

**Performance**: efficient algorithms, minimal network requests, optimized queries, appropriate caching

## Anti-Patterns to Avoid

- **Big Ball of Mud**: no clear structure
- **Golden Hammer**: same solution for everything
- **Premature Optimization**: optimizing before measuring
- **Tight Coupling**: components too dependent
- **God Object**: one component does everything
- **Magic**: unclear undocumented behavior

Code-level anti-patterns and their refactorings: `sadensmol-programming-patterns` →
`references/anti-patterns.md`.

## Functional Requirements
- [ ] User stories documented
- [ ] API contracts defined
- [ ] Data models specified
- [ ] UI/UX flows mapped

## Non-Functional Requirements
- [ ] Performance targets defined (latency, throughput)
- [ ] Scalability requirements specified
- [ ] Security requirements identified
- [ ] Availability targets set (uptime %)

## Technical Design
- [ ] Architecture diagram created
- [ ] Component responsibilities defined
- [ ] Data flow documented
- [ ] Integration points identified
- [ ] Error handling strategy defined
- [ ] Testing strategy planned

## Operations
- [ ] Deployment strategy defined
- [ ] Monitoring and alerting planned
- [ ] Backup and recovery strategy
- [ ] Rollback plan documented

## Scalability Planning

| Scale | Considerations |
|-------|---------------|
| 10K users | Current architecture likely sufficient |
| 100K users | Add caching layer, CDN for static assets |
| 1M users | Consider microservices, read/write separation |
| 10M+ users | Event-driven architecture, multi-region, distributed caching |
