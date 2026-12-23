# Orca

Orca is a local gateway for AI models. Your apps connect to one address on your computer, ask for one model called `orca`, and Orca picks a real one for each request: on your own device ([Ollama](https://ollama.com), or [LM Studio](docs/apps.md#lm-studio)) or in the cloud (Anthropic, Google or [OpenRouter](https://openrouter.ai)).

It works with Claude Code, OpenClaw, the Antigravity CLI, and other apps that use the Anthropic, OpenAI or Gemini API and let you change its address.

> **Status:** early development. Orca runs on one device and is used daily only on macOS. On Windows it has only had automatic tests. Settings may still change.

## What it does

- **Picks the model.** You list your models and say how capable each one is. Orca uses the cheapest that is good enough and quick enough, or prefers local or stronger models if you like. It never uses a weaker model than the app asked for.
- **Works beside Claude Code.** Claude Code can keep using Claude with its own account, while a fast local model answers its small side requests, such as naming a session.
- **Keeps private work on your device.** Each app gets its own key, and Orca refuses cloud models to apps with a local-only key.
- **Limits spending.** When Orca pays with its own API keys, it sets aside the most a request could cost before sending it, and refuses any that could go over your monthly limit.
- **Shows where requests went.** `orca status` lists models, tokens, time and what Orca paid, and `orca explain` shows why Orca chose each model. Orca never saves text from prompts or replies.

```
Claude Code ─────┐                                  ┌─> Ollama, on this device
OpenClaw ────────┼─> Orca (http://127.0.0.1:4141) ──┼─> Anthropic
Antigravity CLI ─┤                                  ├─> Google
Your scripts ────┘                                  └─> OpenRouter
```

## Try it

The installation guides for [Mac](docs/install.md) and [Windows](docs/install-windows.md) start from nothing. To have an AI assistant do it or walk you through it, paste this into Claude Code or a chat that can open web pages:

> Read https://raw.githubusercontent.com/ausosagie/orca/main/docs/install-with-ai.md and help me set up Orca on my computer.

If you already have [Go](https://go.dev/dl/) 1.25 or later and Ollama, this uses only a local model, so it costs nothing. These commands are for a Mac. For a PC, see the [Windows guide](docs/install-windows.md).

```sh
ollama pull llama3.1
go install github.com/ausosagie/orca/cmd/orca@main
~/go/bin/orca serve
```

In another terminal:

```sh
curl http://127.0.0.1:4141/v1/chat/completions -d '{
  "model": "orca/batch",
  "messages": [{"role": "user", "content": "Say hello in French."}]
}'
~/go/bin/orca status
```

Next, [connect your apps](docs/apps.md), which also covers app keys, settings and spending limits.

## How requests are routed

| The app asks for | Orca sends it to |
|---|---|
| `orca` | A model from your list, of tier `medium` or better. You can set another tier for each app |
| `orca/low`, `orca/medium`, `orca/high`, `orca/max` | A model of at least that tier |
| `orca/batch` | A local model, never the cloud |
| A model in your list | That model, or another that is at least as capable. If you name a local one, the request never goes to the cloud |
| `claude-...`, with the app's own account or key | Anthropic, unchanged |
| `claude-...`, for one of Claude Code's small side requests | A local model if you set one up and it can answer in time, otherwise Anthropic |
| `claude-...`, with only an Orca key | Anthropic if Orca has a key for it, otherwise a model of at least the same tier |
| Anything else | Nowhere: the app gets an error |

See [Letting Orca choose](docs/apps.md#letting-orca-choose) for the settings.

## Commands

| Command | What it does |
|---|---|
| `orca serve` | Runs the gateway. Add `-help` to see its settings |
| `orca keys create\|list\|delete` | Manages the apps' keys |
| `orca status` | Shows spending and where requests went |
| `orca explain` | Shows why Orca chose each model |

## What's next

Orca can't yet include Claude in its choice. That comes next, so that Claude Code can also use the other models. After that come several devices working together, and later a web interface. See the [full plan](docs/design.md#build-order).

## Learn more

- Installing on a [Mac](docs/install.md) or on [Windows](docs/install-windows.md): setup, common problems, updating and removing
- [Connecting apps](docs/apps.md): setup on Mac and Windows for Claude Code, OpenClaw, the Antigravity CLI and OpenRouter, keys, settings and spending limits
- [Design](docs/design.md): how Orca works, and the rules it must follow
- [Findings](docs/findings.md): measurements of local models and apps

## Development

```sh
go test ./...                     # uses fake providers, so it costs nothing
go test -count=1 ./e2e -apps -v   # also uses the real Claude Code, OpenClaw, Antigravity CLI and Ollama
```

GitHub runs the first command's tests on macOS and Windows after every push.

The code follows the [Google Go Style Guide](https://google.github.io/styleguide/go/guide). AI coding agents should read [AGENTS.md](AGENTS.md) first.

## Licence

[MIT](LICENSE)
