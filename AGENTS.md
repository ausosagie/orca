# Working on Orca

Instructions for AI coding agents. People should start with the [README](README.md).

Orca is a local gateway for AI models, written in Go. Apps connect to it as they would to Anthropic, OpenAI or Google, and it picks a model for each request, on this device (Ollama or LM Studio) or in the cloud. It holds people's API keys and decides which prompts leave their device, so mistakes can leak private text or spend money.

## Read first

- `docs/design.md`, especially **Rules that must hold**, before changing routing, keys, credentials, spending or translation.
- `.claude/skills/go-style/SKILL.md` before writing Go. It is plain Markdown and applies whichever tool you are.
- `.claude/skills/e2e/SKILL.md` before running or changing the end-to-end tests.
- `docs/apps.md` for how each app connects, and `docs/findings.md` for measurements. Look there before measuring something again.

## Commands

```sh
go build -o /tmp/orca ./cmd/orca                        # /orca and /bin/ are ignored by git too
gofmt -l . && go vet ./...                              # gofmt should list nothing
GOOS=windows go vet ./cmd/... ./internal/... ./e2e      # finds code that doesn't compile on Windows
go test -race ./cmd/... ./internal/...                  # unit tests
go test -count=1 ./e2e                                  # runs the real program with fake providers
go test ./internal/api -run 'TestGeminiRefusals/local_model'   # one test, or one case of it
go test -count=1 ./e2e -apps -v                         # also the real apps on this device, about 35 s
```

- `gofmt` and `go vet`, the Windows `go vet`, the unit tests and `./e2e` don't depend on each other, so run them at the same time.
- `-apps` needs `claude`, `openclaw` and `agy` on `PATH` (`agy` installs to `~/.local/bin` on a Mac), a running Ollama and `llama3.1`. Tests for a missing app are skipped, which isn't a pass. Cloud providers are still fake.
- GitHub runs the tests on macOS and Windows after every push to `main`. It also runs PowerShell commands from `docs/install-windows.md`, `docs/install-with-ai.md` and `docs/apps.md`, through `.github/try-windows-guide.ps1`, so change that script together with them.

## How a request flows

1. `cmd/orca/serve.go` reads flags and `orca.yaml` (`internal/config`), and builds the server in `internal/api`.
2. `api.go` refuses requests from web pages, takes the Orca key out of the headers or address, and looks up the app (`internal/keys`).
3. One handler for each API format reads the model name: `serveMessages` (Anthropic), `serveChatCompletions` (OpenAI) and `serveGemini` (Gemini). In Anthropic's format, a request for Claude goes straight to `sendToAnthropic` if the app has its own credential or Orca has an Anthropic key.
4. For any other, `readNeed` (`need.go`) turns the name, the app's settings and `isPlanning` (`plan.go`) into a `router.Need`: the lowest tier, whether it must stay local, and the strategy.
5. `servePool` (`pool.go`) checks each model's access and price, `router.Rank` filters and orders them, `conversations.go` keeps a conversation with its model, and `attempt.go` tries them in order until one starts to reply. Each choice is recorded for `orca explain`.
6. The request goes to one of these:
   - `sendToAnthropic`: byte for byte apart from the exceptions in `docs/design.md`, with the app's own credential, or paid for with Orca's key
   - `sendToLocal`: only if the whole prompt fits, because Ollama cuts long prompts without saying so. It refuses local-only apps if the local server is LM Studio
   - `sendToGemini`: paid for by Orca, and only for requests that are already in Gemini's format
   - `sendToOpenRouter`: paid for by Orca, and only for models that the user allowed
7. `meter.go` reads the reply as it passes, to record tokens (`internal/usage`) and the real cost.

**Paid requests** go through `sendPaid` in `paid.go`. It first reserves the highest possible cost in `internal/spending`, then corrects it from the reply. `paidcheck.go` and `geminicheck.go` list the request fields that are known not to add cost, and refuse all others. When an app starts sending a new field, add it there only if it can't raise the price.

**Translation** (`internal/translate`) happens only if a model doesn't accept the app's format. Anthropic's Messages is the internal format, so a new format is translated to and from that one, never directly to another. A translated request then takes the same path as any other, and a wrapper around the `ResponseWriter` translates the reply.

## Decisions to keep

- One dependency, the YAML library. That includes tests: don't add `go-cmp`, even if a style review asks for it.
- One request goes to one model. Orca doesn't run agent loops.
- Orca listens only on 127.0.0.1.
- A setting that is missing, damaged or unclear means less access, never more.
- Never log text from requests, including in error messages that quote them.
- `keys.json` and `spending.json` are read and replaced through `internal/atomicfile`, because Windows can't replace a file that another program has open.
- Prices for Claude and Gemini models are lists in `internal/prices`, updated by hand. A model that isn't listed can't be paid for.

## Safety on this device

- **Don't stop or restart an Orca that you didn't start.** One may be running on port 4141, and your own session may go through it. For tests, use a temporary folder and a port that nothing else uses, for example `orca serve -port=4199 -config_dir="$(mktemp -d)"`.
- **Never read or change the user's real settings** in tests: Orca's own folder, `~/.claude`, `~/.openclaw` or `~/.gemini`. Give each app a temporary home folder.
- **Ask first** before anything that costs money, uses a real provider account, or downloads a model.
- **Never print a key.** Pass it from its file, as in `$(cat file)`.

## Before you commit

1. Run the commands above, except the single test. Include `-apps` after changing routing, keys, settings, streaming or translation.
2. Have the change reviewed. Each file in `.claude/agents/` describes one reviewer with one job. If your tool can't start them as separate agents, follow the ones that apply yourself, one at a time. Don't change the code until all of them have reported, so that they review the same version.

   | Change | Reviewer |
   |---|---|
   | Any Go code | `go-style-reviewer` |
   | New or changed behaviour | `logic-reviewer` and `qa-reviewer` |
   | Keys, credentials, routing, providers, spending, settings or network access | `security-reviewer` |

3. Update the docs that describe what you changed. Say what was tested for real, and what only with fakes.
4. The owner commits finished work straight to `main`, without feature branches. Never rewrite history that is pushed.

In docs, comments and commit messages, describe what the code does. Leave out companies' terms and policies, and raise those with the user instead.

## When several agents work at once

- Run `git status` before you start. Changes that you didn't make belong to someone else: don't edit, stage, stash or revert them.
- Stage your own files by name. `git add -A` would pick up another agent's work.
- For work that overlaps in time, use your own copy: `git worktree add --detach ../orca-<task>`. When it is done, rebase on `origin/main`, run the tests again, and push with `git push origin HEAD:main`.
- Pick an unused port, and stop only the programs that you started.
- Local models share this device's memory. Don't load one while another agent is measuring.
