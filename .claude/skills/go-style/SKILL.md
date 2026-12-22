---
name: go-style
description: Google Go Style Guide rules for this repository. Use before writing, editing or refactoring any Go code (.go files), including tests, and when answering questions about Go style here. Before committing Go changes, also run the go-style-reviewer agent.
---

# Go style

Orca follows the [Google Go Style Guide](https://google.github.io/styleguide/go/guide). This is a summary. When a case isn't covered or seems ambiguous, read the source instead of guessing:

- [Guide](https://google.github.io/styleguide/go/guide): core principles (canonical)
- [Decisions](https://google.github.io/styleguide/go/decisions): specific rulings
- [Best practices](https://google.github.io/styleguide/go/best-practices): patterns and reasoning

Raw Markdown is at `https://raw.githubusercontent.com/google/styleguide/gh-pages/go/{guide,decisions,best-practices}.md`.

## Priorities, in order

1. **Clarity:** the reader can tell what the code does and why.
2. **Simplicity:** the simplest way that works. Prefer a language feature, then the standard library, then a dependency.
3. **Concision:** little noise or repetition.
4. **Maintainability:** easy to change correctly.
5. **Consistency:** matches nearby code. This breaks ties but never overrides the points above.

## Naming

- Use `MixedCaps` or `mixedCaps`, never underscores or `ALL_CAPS`. Test function names may contain underscores.
- Keep initialisms in one case: `ID`, `URL`, `userID`, `HTTPClient`; `gRPC` unexported and `GRPC` exported.
- Package names are short, lowercase and specific. Avoid `util`, `common`, `helper` and `model`.
- Don't repeat context: `router.New`, not `router.NewRouter`; `users`, not `userSlice`.
- No `Get` prefix. Use a noun (`Counts`), or `Fetch`/`Compute` when the call is slow or can fail.
- Functions that return something get noun-like names. Functions that do something get verb-like names.
- Receivers are one or two letters, and the same for every method of a type.
- Name length follows scope: short names in a few lines, descriptive names in long functions.
- Name constants for their role, not their value.

## Comments

- Every exported name has a doc comment: full sentences, starting with the name. Do the same for unexported code whose behaviour isn't obvious.
- One package comment per package, directly above `package`.
- Explain *why*. Don't restate the code.
- Document what callers can't see: cleanup they must do, errors they can check for, concurrency safety, unusual context behaviour.

## Errors

- Return `error` as the last result, using the `error` type. Never signal failure with values like `-1` or `""`.
- Handle every error: act on it, return it, or (in `main`) exit. If discarding one is safe, say why in a comment.
- Error strings start lowercase, have no final punctuation, and skip "failed to". Name the action: `open config: ...`.
- Add only information the underlying error lacks.
- Use `%w` when callers should be able to inspect the cause, normally at the end (`"...: %w"`). Use `%v` otherwise, including at system boundaries.
- Check errors with `errors.Is` or `errors.As`, never by matching text.
- Either log an error or return it, not both.
- Handle the error first and return early. No `else` after a branch that returns.
- Don't `panic` for ordinary failures. Only `main` ends the program. `log.Fatal` skips deferred cleanup, so do the work in a `run() error` function when there is any.

## Functions and types

- `context.Context` is the first parameter. Never store it in a struct. Create `context.Background()` only in entry points such as `main`.
- Prefer synchronous functions, and let the caller add concurrency.
- Never start a goroutine without making clear how and when it ends.
- Define an interface only when there is a real need, in the package that *uses* it, with only the methods needed. Accept interfaces and return concrete types.
- Use a pointer receiver if the method changes the receiver, the type holds a lock, or you're unsure. Don't mix receiver kinds on one type.
- Don't copy values containing a `sync.Mutex` or similar.
- Replace long argument lists with an options struct.
- Avoid package-level mutable state. Pass dependencies explicitly.
- Use generics only when more than one type really needs them.

## Language details

- Run `gofmt`. There is no line length limit: refactor long lines instead of splitting them, and keep function signatures and `if` conditions on one line.
- Group imports: standard library, other packages, protocol buffers (named with a `pb` suffix), side-effect imports. No dot imports.
- Name the fields in struct literals of types from other packages.
- Use `:=` for non-zero values and `var x T` for zero values.
- Prefer nil slices, and check emptiness with `len(s) == 0`.
- Use `any`, not `interface{}`. Use `%q` for quoted strings in messages.
- Use `crypto/rand` for keys and tokens, never `math/rand`.
- Flag names use `snake_case`, their variables use `mixedCaps`, and flags are defined only in `package main`.

## Tests

- Use only the standard `testing` package plus `github.com/google/go-cmp/cmp`. No assertion libraries.
- Write failures as `Func(input) = got, want want`, with got before want. For large values use `cmp.Diff(want, got)` and label it `(-want +got)`.
- Use table-driven tests when cases share the same logic, with named fields and descriptive case names. Write separate tests when the logic differs.
- Prefer `t.Error` so the test continues. Use `t.Fatal` only when continuing is pointless, and never from another goroutine.
- Setup helpers call `t.Helper()`. Keep pass/fail decisions in the `Test` function.
- Test HTTP and gRPC code with a real client against a test server.
- Compare parsed values, not serialized JSON text, unless the exact bytes are the requirement (as when Orca forwards a request unchanged).

## After writing Go

1. Run `gofmt -l .`, `go vet ./...` and the affected tests.
2. Before a commit, run the reviewers that apply, in parallel. Fix what they report as **Must fix**, and raise anything you disagree with rather than skipping it silently.

   | Change | Reviewer |
   |---|---|
   | Any Go code | `go-style-reviewer` |
   | New or changed behaviour | `logic-reviewer` for the code, `qa-reviewer` for its tests |
   | Keys, credentials, routing, providers, spending, settings or network access | `security-reviewer` |

   Give each reviewer only its own job. Check anything listed under **Outside this review** yourself, or pass it to the right reviewer.

3. Before merging a branch, run the `e2e` skill.
