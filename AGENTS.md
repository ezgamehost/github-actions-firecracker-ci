# Go style and review

Follow the [Go code review guidelines](https://go.dev/wiki/CodeReviewComments)
and the conventions below. Read the call site as well as the implementation.

## Package layout

- Keep each executable in `cmd/<name>/`. Limit `main` to process setup,
  wiring dependencies, and returning the exit status.
- Put implementation code in `internal/` packages named for their purpose.
  Introduce packages as their responsibilities become clear.
- Keep `*_test.go` files next to the code they cover. Put file fixtures in
  the same package's `testdata/` directory.

## Names and scope

- Name values for their role. A reader can tell `jobID`, `imagePath`, and
  `retryDelay` apart without tracing `id1`, `data`, or `tmp` back to their sources.
- Let the package and receiver provide context. In `pool.Acquire(ctx, job)`,
  the receiver already tells the reader which pool handles the request.
- Use Go mixed caps and keep initialisms consistent, as in `vmID`, `StartVM`,
  `imageURL`, and `supportsKVM`. Name booleans as predicates such as `isReady`.
- Declare values close to their use and let Go infer obvious types. Reserve
  single letters for small scopes such as `i` in a loop. Lint flags most
  one-letter names used more than eight lines after declaration.
- Keep the same receiver name across methods. Conventional names such as
  `p` for a `*Pool` receiver and `t` for a `*testing.T` parameter are fine.

## Expressions and control flow

- Keep Go lines within 100 columns, counting a tab as four. Break long calls
  and literals at argument or field boundaries. Keep related work together.
- Name an intermediate result when it explains a decision, a unit, or a
  conversion. Inline obvious one-use aliases. Avoid chains of temporary values.
- Handle errors and invalid input early. Keep the successful path easy to
  follow and omit `else` after an unconditional return.
- Give each function one job. When a signature grows, group values that form
  a real concept into a typed struct. Use named fields when order is ambiguous.
  Extract helpers around operations a caller can describe in a few words.
- Explain constraints, invariants, and surprising tradeoffs in comments.
  Omit narration of the next statement.

## Before committing

Run `make fmt`, review the diff, then run `make check`. The
[lint configuration](.golangci.yml) caps functions at five parameters,
40 statements, and a cognitive complexity score of 15. If a check genuinely
doesn't apply, scope `//nolint:<name>` to the affected line and explain why.
