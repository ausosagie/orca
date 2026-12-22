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

If an app can only change the address, put the key in it: `http://127.0.0.1:4141/key/orca_...` in place of `http://127.0.0.1:4141`. Orca doesn't log the key, but the app may save or show its address, so use a local-only key where you can.

When an app has an Orca key and sends no Anthropic credential, Orca can pay with its own Anthropic key. That needs a [spending limit](#paid-models-and-spending-limits).

## Settings

Any `orca serve` flag can go in `orca.yaml` instead. On a Mac the file is `~/Library/Application Support/orca/orca.yaml`, and on Windows it is `%LOCALAPPDATA%\orca\orca.yaml`. Flags on the command line win.

```yaml
batch_model: gemma4:26b-a4b-it-qat
batch_thinking: false
```

- **`batch_model`** answers `orca/batch` requests. See [how two local models compare](findings.md#gemma-4-26b-compared-with-llama31).
- **`batch_thinking: false`** makes a model that thinks first answer sooner. It applies only to requests that don't use tools, because Gemma 4 can add stray text to its replies when it uses tools without thinking. Some models always think.
- **`fast_model`** lets a local model answer Claude Code's small side requests within `max_wait` (15 s by default). [`orca/auto`](#letting-orca-choose) uses the same limit. Set it only if there is enough memory for both models.

## Letting Orca choose

An app that asks for `orca/auto`, in either API format, leaves the choice to Orca. It picks between `batch_model` and **the first model in `openrouter_models`**:

| Situation | Orca uses |
|---|---|
| The app has a local-only key or no Orca key | The local model, always |
| The Antigravity CLI is making a plan, and you set a [`plan_model`](#a-stronger-model-for-plans) | That model |
| OpenRouter isn't set up | The local model |
| The local model can start answering within `max_wait` | The local model |
| The prompt is too long for it, it would take too long, or it is busy | OpenRouter |
| The chosen model fails before it starts to answer | The other one, if the prompt fits |

- **A conversation stays with its model** until it no longer fits, because another model would have to read all of it again. Orca forgets this after an hour without requests, or when it restarts.
- **OpenRouter answers the first requests after a start**, while Orca measures the local model. That loads the model, which can take a lot of memory.
- **You can't tell beforehand where a request goes.** For private work, use `orca/batch` or a local-only key.
- **Claude isn't one of the choices yet.** Don't put a Claude model first in `openrouter_models` either: it might reject a conversation that a local model started, because of the local model's thinking.

`orca status` shows which models answered.

## What Orca did

```sh
orca status
orca status -month 2026-11
```

This shows whether Orca is running, what its own API keys spent, and where each app's requests went. **Failed** requests got an error or no reply at all. **Cached** tokens are the part of the prompt that the model had read before.

- **Records have no text from prompts or replies.** Each has the time, app, models, token counts, cost, duration and result.
- **Only requests that Orca sent to a model count**, not ones that it refused.
- **Token counts come from the model's provider.** Some apps don't ask for them when a reply is streamed in OpenAI's format, and they are unknown if a reply is cut off.
- **Costs cover only what Orca paid**, not requests on an app's own credential.
- **Limits are the ones that Orca last started with.** A limit of $0.00 means that it has none now, so it can't spend anything.
- **To clear a month, delete its file** in the `usage` directory next to `orca.yaml`, such as `2026-12.jsonl`. That doesn't change what counts towards the spending limits.

## Paid models and spending limits

Orca can pay for Claude models with an Anthropic key, for Gemini models with a Google key, and for other cloud models with an [OpenRouter](https://openrouter.ai) key. All are off until you set a monthly limit. Put the keys in Orca's environment:

```sh
export OPENROUTER_API_KEY=...
export ANTHROPIC_API_KEY=...
export GEMINI_API_KEY=...
orca serve
```

Leave out the ones you don't need. The Gemini key is for apps that use Gemini's API format.

Then add the limits, and the OpenRouter models that apps may use, to `orca.yaml`:

```yaml
monthly_limit: 5           # US dollars, for all apps together
monthly_limit_per_app: 2   # US dollars, for each app
openrouter_models: openai/gpt-5-mini, qwen/qwen3-coder-next
```

An app asks for a model by its OpenRouter name, in either API format. It needs its own Orca key, and a local-only key can't use these models.

- **Before sending a request, Orca sets aside the most it could cost**, and corrects that when the reply ends. A request that doesn't fit gets an error (402). Orca never switches to another model instead, unless the app asked for [`orca/auto`](#letting-orca-choose).
- **A lower `max_tokens` sets less aside.** Without one, Orca allows for the longest reply the model can write. Requests for Gemini models must set `maxOutputTokens`.
- **If a reply is cut off, the full amount set aside counts as spent**, because the real cost is unknown. This includes replies that you cancel.
- **Requests are limited to text, images and tools that run in the app.** Orca refuses options that could add to the cost, such as web search, documents, backup models and faster processing.
- **Limits don't cover an app's own credential**, such as your Claude sign-in.
- **Months follow UTC.** Spending is kept in `spending.json`, next to `orca.yaml`. Only one Orca at a time can use it. If the file goes missing, Orca won't start. To start again from zero, stop Orca and delete `spending.lock` as well.
- **A few providers don't count reasoning towards `max_tokens`.** Orca allows for a reasoning budget if the request sets one. Otherwise a reply from them can cost more than Orca set aside, and the real cost then counts.
- **OpenRouter's own settings still apply.** Plugins that you turn on in your OpenRouter account can add costs that Orca can't foresee. A credit limit on the OpenRouter key is a good second safeguard.

Anthropic and Google have no API for their prices, so Orca has built-in lists. It refuses to pay for a Claude or Gemini model that isn't on them. For some Gemini models it counts slightly more than Google charges, because Google doesn't report everything that affects the price.

## Claude Code

```sh
export ANTHROPIC_BASE_URL=http://127.0.0.1:4141
export ANTHROPIC_CUSTOM_HEADERS="X-Orca-Key: orca_..."
export CLAUDE_CODE_GATEWAY_HINT_HEADERS=1
claude
```

The last setting labels each request, which lets `fast_model` answer the small ones.

For the **VS Code extension**, add the same three settings to VS Code's user `settings.json`, then open a new Claude session:

```json
"claudeCode.environmentVariables": [
  { "name": "ANTHROPIC_BASE_URL", "value": "http://127.0.0.1:4141" },
  { "name": "ANTHROPIC_CUSTOM_HEADERS", "value": "X-Orca-Key: orca_..." },
  { "name": "CLAUDE_CODE_GATEWAY_HINT_HEADERS", "value": "1" }
]
```

If Claude Code signs in with a Claude account, start Orca with `forward_claude_login: true` in `orca.yaml`. Orca passes the sign-in on to Anthropic, and never stores or logs it.

To use an OpenRouter model instead of Claude, send only the Orca key and name the model:

```sh
export ANTHROPIC_BASE_URL=http://127.0.0.1:4141
export ANTHROPIC_AUTH_TOKEN=orca_...
export ANTHROPIC_MODEL=qwen/qwen3-coder-next
export ANTHROPIC_DEFAULT_HAIKU_MODEL=qwen/qwen3-coder-next
claude
```

Models differ in how well they use Claude Code's tools. See [what was tested](findings.md#openrouter).

**Free models** have names that end in `:free`. They still need an OpenRouter key and a `monthly_limit`. Without credits, OpenRouter allows 20 requests a minute and 50 a day, and Claude Code sends several for each task. Check your OpenRouter privacy settings first, because some free providers may keep your prompts.

## Antigravity CLI

The Antigravity CLI (`agy`) can use Gemini models through Orca. The desktop app has no setting for another address. Tested with `agy` 1.6.2. Only Gemini 4 Hydrogen was tested with Google itself, the others with a fake server.

1. Start Orca with Google's key in `GEMINI_API_KEY`, and set a [spending limit](#paid-models-and-spending-limits).
2. Create a key with `orca keys create antigravity`.
3. Add this to `~/.gemini/antigravity-cli/settings.json`:

   ```json
   { "modelProvider": "gemini" }
   ```

4. Start `agy` with the Orca key in place of Google's. Setting it for this command only keeps the two keys apart:

   ```sh
   GEMINI_API_KEY=orca_... GOOGLE_GEMINI_BASE_URL=http://127.0.0.1:4141 agy --model gemini-4-hydrogen-low
   ```

- **Allow for about $0.60 for each running request** with Gemini 4 Hydrogen, or $1.20 with Neon. `agy` asks for up to 65,536 output tokens, so Orca sets that much aside until the reply ends. A long conversation adds up to $0.19 for each 100 KB with Hydrogen, or $0.38 with Neon. Real costs are usually far lower, but a reply that you cancel counts in full.
- **These models work:** Gemini 4 Carbon, Neon and Hydrogen, Gemini Helium, and Gemini 3.8 and 3.6 Flash.
- **Web search and documents such as PDFs don't work.** Orca refuses them because they could add to the cost.

### Other models in the Antigravity CLI

`agy` can also use `orca/batch`, `orca/auto` and the OpenRouter models that you allowed. Orca translates between their API format and Gemini's. This needs no Gemini key from Google, only steps 2 and 4 above.

`agy` must know each model's name. Add the ones that you want to `~/.gemini/antigravity-cli/settings.json`:

```json
{
  "modelProvider": "gemini",
  "customModelsConfig": {
    "customModels": {
      "orca-auto": {
        "modelId": "orca-auto",
        "modelName": "gemini-api://orca/auto",
        "label": "Orca auto",
        "apiProvider": "API_PROVIDER_GOOGLE_GEMINI",
        "maxTokens": 100000,
        "thinkingLevel": "high",
        "toolFormatterType": "TOOL_FORMATTER_TYPE_NONE",
        "modelFeatures": { "supportsToolCalls": true, "supportsThinking": true }
      }
    }
  }
}
```

For another model, copy the `orca-auto` part, change its three names, and put the model after `gemini-api://`, such as `gemini-api://nvidia/nemotron-3.5-super-vl:free`. Then start `agy` as in step 4, with `--model orca-auto`.

- **`maxTokens` is the model's context size.** `agy` uses it to decide when to shorten a conversation, so set it to what the smallest model you use can hold.
- **`agy` starts with a prompt of about 10,000 tokens and 15 tools.** That is slow on most local models. See the [measurements](findings.md#antigravity-cli-with-other-models).
- **One task takes several requests**, which matters for free models with a daily limit.
- **You can change models in the middle of a conversation**, also between a Gemini model and another one. Change between messages, not while `agy` is working.
- **Orca refuses what it can't translate**, such as PDFs and web search, instead of leaving it out.
- **Ollama ignores two settings:** a required reply format, and a rule that the model must or must not use a tool. A local model can still follow the prompt.
- **Claude models aren't available in `agy`.**

### A stronger model for plans

With `orca/auto`, `agy` can plan with one model and do the work with another. Name the first one in `orca.yaml`, and restart Orca:

```yaml
plan_model: gemini-4-hydrogen
```

It can be a Gemini model, or one of your `openrouter_models`, including a free one. A Gemini model needs `GEMINI_API_KEY`, and both kinds need a [spending limit](#paid-models-and-spending-limits). Then choose `orca-auto` in `agy`:

| What you do in `agy` | Model |
|---|---|
| Type in plan mode (Shift+Tab), or start a message with `/plan` | `plan_model` |
| Comment on the plan in `/artifact`, or reject it | `plan_model` |
| Approve the plan, or type outside plan mode | The usual choice of `orca/auto` |

- **Every plan uses it**, also a simple one. For small changes, don't use plan mode.
- **A small plan cost about $0.08** with Hydrogen, in 3 requests. Orca sets aside about $0.60 while each one runs.
- **If the plan model fails or would pass a spending limit, `orca/auto` makes its usual choice.** The plan can then come from a weaker model. `orca status` and Orca's log show which one answered.
- **Plans go to the cloud, even if the local model could make them.** An app with a local-only key still uses only the local model.
- **`"thinkingLevel"` in `agy`'s settings applies to Gemini plan models.** Other models decide for themselves how much to think.
- **Comment on a plan before you type anything outside plan mode.** Orca takes such a message as the end of planning, so later comments go to the usual choice.
- **Only you can ask for a plan.** Agents that `agy` starts by itself use the usual choice.
- **It only works in `agy`.** Claude Code has its own setting for this, `opusplan`.
- **An update of `agy` could stop it from working**, because Orca recognizes plans by how `agy` writes them down. Plans would then use the usual choice.

## Antigravity SDK

Python agents made with the [Antigravity SDK](https://antigravity.google/docs/sdk/overview) can use Orca too. Tested with version 0.1.24. Its settings for local models have no key, so put the key in the address:

```python
from google.antigravity import LocalOpenAIAgentConfig

config = LocalOpenAIAgentConfig(
    model="orca/batch",
    base_url="http://127.0.0.1:4141/key/orca_.../v1",
).lightweight()
```

- **Use `.lightweight()` with local models.** It shortens the SDK's instructions to about 5,000 tokens.
- **`orca/auto` and OpenRouter models work the same way**, with a key that isn't local-only.
- **For Gemini models**, use `LocalAgentConfig` with the two environment variables from the [Antigravity CLI](#antigravity-cli). Tested only with a fake Gemini server. Orca removes the SDK's `sessionId` field, because Google doesn't say whether it affects the cost.

## OpenClaw

**If OpenClaw's chats already work without an API key, leave them as they are.** Chats sent through Orca need a paid one. Add only the `orcalocal` provider below, for background jobs, and leave out `agents` and `orca`.

Tested with OpenClaw 2026.12.16. To send both through Orca, add it as two providers in `openclaw.json`, one for each API format. Put the keys in OpenClaw's environment as `ORCA_KEY` and `ORCA_PRIVATE_KEY`.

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
