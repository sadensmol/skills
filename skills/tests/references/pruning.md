# Pruning a test suite

Read this when you prune a suite, review tests for deletion, or set a coverage, mutation
or test-count gate.

## Who prunes

Pruning is a separate pass with one goal: find tests that catch no defect and propose
their deletion. The agent that wrote a test does not prune it in the same run.

## The pass

1. **Measure first.** Count test lines against source lines, test files, test functions,
   tables (parametrized tests) and the suite's wall time. Keep the numbers for the PR body.
2. **Find candidates.** Search for each kind below. Read every hit; a pattern match is a
   candidate, not a verdict.

   | Kind | Signal |
   |---|---|
   | Per-ticket file | test files or folders named after a ticket, a task, a QA round (`*_qa*`, `<ticket>_test`, `qa/<ticket>/`) next to the feature's own test file |
   | Markup check | raw body substring asserts (`in body`, `toContain('<`), class or id selectors |
   | Meta test | a test that reads source, config, CI or docs text, or parses code |
   | Mock tautology | every assertion is on mock calls with the values the test passed in |
   | Copy | the same test body in several modules or files |
   | Layer duplicate | an e2e or integration case that a lower layer already owns |
   | Copy-paste variations | several test functions with one body and different inputs |
   | Trivial | getters, setters, mappers, framework behaviour |

3. **Kill check each candidate.** Invert or delete the rule it claims to protect. A test
   that stays green is a tautology. A test that fails together with another test on every
   mutation is a duplicate.
4. **Decide per candidate:**
   - Delete: tautology, meta test, markup check with no behaviour behind it, trivial test.
   - Merge: copy-paste variations → one table; per-ticket files → the feature's test file;
     copies across modules → one table in the shared code.
   - Move down: a layer duplicate keeps its happy path and one failure; the rest of its
     cases move to the owner layer if that layer lacks them.
   - Rewrite: a markup check that guards a real behaviour becomes a user-visible
     assertion (`references/frontend.md`).
   - Keep: everything in SKILL.md → *Never prune these*.
5. **Prove nothing was lost.** Run the full suite before and after. The coverage of
   changed source lines must not drop below the project floor. When the project has a
   mutation tool, run it on the touched critical modules before and after: the score must
   not drop.
6. **Report.** The PR body lists the deleted, merged and moved tests by kind with the
   reason, the before and after numbers from step 1, and the commit that holds the old
   tests (the restore point).

## Gates

- A gate never fails because the test count dropped. It may fail on a new skip, only or
  todo marker.
- A diff coverage floor is at most 80% of the changed lines.
- Mutation testing is a periodic diagnostic on critical modules, not a merge floor.
- A gate that runs the full suite twice on every change is a cost: prefer one full run plus
  a repeat of the changed tests to detect flakes.
