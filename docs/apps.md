# Connecting apps to Orca

Orca currently accepts connections only from the device it runs on, at `http://127.0.0.1:4141`.

## App keys

Give each app its own key:

```sh
orca keys create claude-code
orca keys create openclaw
orca keys create -local_only openclaw-private
orca keys list
orca keys delete openclaw
```

- Orca shows a key once and stores only its hash.
- `-local_only` goes before the app name. Orca refuses that app's requests for cloud models.
- Until you create the first key, any app on this device can use Orca. After that, every app needs a key.

An app can send its key as its normal API key, or in an `X-Orca-Key` header if it also has its own credential for Anthropic. Orca removes the key before passing a request on.

When an app has an Orca key and sends no Anthropic credential, Orca uses its own. Set it before starting Orca:

```sh
export ANTHROPIC_API_KEY=...
orca serve
```

## Settings

Any `orca serve` flag can go in `orca.yaml` instead. On a Mac the file is `~/Library/Application Support/orca/orca.yaml`. Flags on the command line win.

```yaml
batch_model: llama3.1:latest
fast_model: llama3.1:latest
max_wait: 15s
```

## Claude Code

```sh
export ANTHROPIC_BASE_URL=http://127.0.0.1:4141
export ANTHROPIC_CUSTOM_HEADERS="X-Orca-Key: orca_..."
export CLAUDE_CODE_GATEWAY_HINT_HEADERS=1
claude
```

The last setting labels each request, which lets `fast_model` answer the small ones.

## OpenClaw

Tested with OpenClaw 2026.12.16. Add Orca as two providers in `openclaw.json`, one for each API format. Put the keys in OpenClaw's environment as `ORCA_KEY` and `ORCA_PRIVATE_KEY`.

```json5
{
  agents: { defaults: { model: "orca/claude-opus-5-5" } },
  models: {
    providers: {
      // Conversations, answered by Claude.
      orca: {
        baseUrl: "http://127.0.0.1:4141",
        api: "anthropic-messages",
        apiKey: "${ORCA_KEY}",
        models: [
          { id: "claude-opus-5-5", name: "Claude through Orca", contextWindow: 200000, maxTokens: 8000, input: ["text", "image"] },
        ],
      },
      // Background jobs, answered on this device.
      orcalocal: {
        baseUrl: "http://127.0.0.1:4141/v1",
        api: "openai-completions",
        apiKey: "${ORCA_PRIVATE_KEY}",
        timeoutSeconds: 300,
        models: [
          { id: "orca/batch", name: "Local through Orca", contextWindow: 32768, contextTokens: 18000, maxTokens: 2000, input: ["text"] },
        ],
      },
    },
  },
}
```

Then choose the local model for jobs that can wait and don't need tools:

```sh
openclaw automations create "0 7 * * *" "Write a one-line reminder to review today's plan." \
  --name "Morning reminder" --session isolated \
  --model orcalocal/orca/batch --fallbacks "" --light-context --tools ""
```

- **Turn off tools and use the light context.** They make up most of OpenClaw's prompt, and small local models use tools badly. See the timings in [findings.md](findings.md#openclaw).
- **Keep `--fallbacks ""` on private jobs.** Orca keeps a local-only key's requests on this device, but it can't stop OpenClaw from retrying with another provider.
