# Frontend tests

Read this when you write or review a UI, browser, component, server-rendered page or
visual test. A language skill adds the framework mechanics.

## Query like a user

- Find elements by accessible role, label and visible text (`getByRole`,
  `getByLabelText`, `getByText`, or the browser tool's role locators).
- Never by CSS class, internal id, DOM path or a `data-testid` added only for the test.
- An element that cannot be found by role or label is an accessibility defect. Fix the
  markup; do not weaken the query.

## Server-rendered HTML

A page rendered on the server is UI too.

- Parse the response and assert on what the user sees: the visible text, the form
  fields, the links and their targets, the state of a control.
- Never assert that the raw body contains a script name, a CSS class, an element id or
  an HTML fragment (`"app.js" in body`, `"<h1>Title</h1>" in body`). A rename breaks such
  a test, and a wrong behaviour often does not.
- A "not in body" check proves only that one string is missing. Assert on the state that
  must be absent instead (no form, no button, a 403).

## What deserves a frontend test

- Conditional rendering tied to a business rule: permission-gated UI, empty, error and
  loading states.
- Stateful interactions: form validation, debounced search, multi-step flows, undo.
- Keyboard navigation and focus management on interactive widgets.

## What does not

- Presentational components with no logic: buttons, wrappers, layouts, icons.
- Styles checked through computed CSS values.
- Broad snapshots of a component or a page. They produce large diffs that are updated
  without reading, and they catch almost no user-facing defect. A small inline snapshot
  of one critical rendered value is acceptable.

## Visual regression

For layout and CSS defects, keep visual snapshots of a few core pages or stories. Never
replace them with dozens of style assertions.

## Projects tested by hand

When the owner tests every change by hand before release (the project says so), write no
e2e, browser, UI, layout or visual test. Turn such a check into a manual step for the owner.
Unit and integration tests of the rules stay.
