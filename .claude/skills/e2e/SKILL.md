---
name: e2e
description: Tests the real orca program from the outside, with fake providers or with the real Claude Code, OpenClaw and Ollama on this device. Use before merging a branch, after changing routing, app keys, settings or streaming, after updating one of those apps, and when asked to check that Orca works for real.
---

# End-to-end tests

The tests in `e2e/` build `orca`, start it with temporary settings, and use it as an app would.

| Command | Uses | Takes |
|---|---|---|
| `go test -count=1 ./e2e` | Fake providers only | About 5 s |
| `go test -count=1 ./e2e -apps -v` | Real Claude Code, OpenClaw, Antigravity CLI and Ollama as well | About 35 s |

`-count=1` stops Go from reusing an earlier result. `-local_model` picks another Ollama model.

## Steps

1. Run the first command. Fix any failure before going on.
2. Run the second one. It needs `claude`, `openclaw`, `agy` and `ollama` installed, Ollama running, and the local model downloaded. Ask before downloading a model.
3. Report which tests ran, which were skipped, and what failed. A skipped test is not a pass.

## Rules for these tests

- **Cloud providers are always fake.** No test may cost money or use someone's account. If a change can only be checked against a real provider, say so and ask first.
- **Leave the user's apps alone.** Run each app with a temporary home directory and only the environment variables it needs. Never read or change `~/.openclaw`, `~/.claude`, `~/.gemini` or Orca's real settings directory.
- **Check both ends.** Look at what the app got back and at what each provider received. "The app got a reply" doesn't show where the prompt went.
- **Don't check a local model's exact words.** They vary between runs.

## When a real app fails

Run the first command again. If it passes, the app or the local model probably changed, not Orca. Compare the app's version with the one in `docs/apps.md` or `docs/findings.md`, and update the document if the app now behaves differently.

## Adding tests

Test behaviour that needs the whole program, such as commands, settings, streaming and what a real app sends. Put detailed cases in the package's own tests, which are faster and easier to debug.
