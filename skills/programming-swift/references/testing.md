# Swift Testing

Read this when you write or change tests.

## Testing

- Prefer **Swift Testing** (`import Testing`, `@Test`, `#expect`, `#require`) for new tests; it's the modern framework with parameterized tests and native async support. XCTest remains fine for existing suites and UI tests.
  ```swift
  @Test("formats an amount in the main currency unit")
  func formatting() {
      #expect(AmountFormatter.string(Decimal(string: "1.5")!, .usd) == "1.50")
  }

  @Test(arguments: [("1.5", "1.50"), ("0.01", "0.01")])
  func parametrized(input: String, expected: String) {
      #expect(AmountFormatter.string(Decimal(string: input)!, .usd) == expected)
  }
  ```
- Test async code directly with `async` test functions and `await`; use `#expect(throws:)` / `#require` for error paths.
- Inject dependencies (clock, network, storage) via protocols. Test principles: `sadensmol-tests`.
