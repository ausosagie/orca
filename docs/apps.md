# Connecting apps to Orca

Orca accepts connections only from the device it runs on, at `http://127.0.0.1:4141`.

**On Windows,** use PowerShell. Where a command differs, there is a version for each system, and the others work on both. `~` is your user folder on both.

- **Use a new PowerShell window for each app, and another for Orca.** `$env:` settings last until you close the window, and some apps use the same names for different keys.
- **Install the apps on Windows itself, not in WSL.** By default, an app in WSL can't reach Orca at this address.
- **The apps haven't been tried with Orca on Windows yet.** Only the PowerShell commands for keys and settings are tested there, automatically. The versions named below were tested on a Mac.

## App keys

Give each app its own key. These commands save one in a file and don't show it. Put the app's name in the first line.

On a Mac:

```sh
app=antigravity
[ -s ~/.orca-$app-key ] && echo "You already have a key for $app" ||
  (umask 077; orca keys create $app | sed -n 's/^Key for .*: //p' > ~/.orca-$app-key)
```

On Windows:

```powershell
$app = "antigravity"
$keyFile = "$HOME\.orca-$app-key"
if (cat $keyFile -ErrorAction Ignore) { "You already have a key for $app" } else {
  @(orca keys create $app) -match '^Key for' -replace '^Key for .*: ' | Set-Content -Encoding ascii $keyFile
}
```

**For an app that must stay local,** write `-local_only $app` in place of `$app` after `create`. This doesn't change a key that the app already has. To replace a key, run `orca keys delete` with the app's name, delete the key's file, and create it again. The list shows which apps may use cloud models:

```sh
orca keys list
orca keys delete antigravity
```

- Orca shows a key once and stores only its hash.
- With `-local_only`, Orca refuses that app's requests for cloud models. With [LM Studio](#lm-studio), it refuses all of them.
- Until you create the first key, any app on this device can use Orca. After that, every app needs a key.

An app can send its key as its normal API key, or in an `X-Orca-Key` header if it also has its own credential for Anthropic. Orca removes the key before passing a request on.

If an app can only change the address, put the key in it: `http://127.0.0.1:4141/key/orca_...` in place of `http://127.0.0.1:4141`. Orca doesn't log the key, but the app may save or show its address, so use a local-only key where you can.

When an app has an Orca key and sends no Anthropic credential, Orca can pay with its own Anthropic key. That needs a [spending limit](#paid-models-and-spending-limits).

## Settings

Settings are in `orca.yaml`. On a Mac the file is `~/Library/Application Support/orca/orca.yaml`, and on Windows it is `%LOCALAPPDATA%\orca\orca.yaml`. Changes apply after a restart. Any `orca serve` flag can go in the file too, and flags on the command line win.

```yaml
models:
  - {name: "gemma4:26b-a4b-it-qat", provider: ollama, tier: low}
batch_thinking: false
```

- **`models`** lists the models that Orca may use, and [how capable each one is](#letting-orca-choose). Without it, Orca uses only `llama3.1` from Ollama, with the tier `low`. See [how two local models compare](findings.md#gemma-4-26b-compared-with-llama31).
- **`batch_thinking: false`** makes a model that thinks first answer sooner. It applies only to requests that don't use tools, because Gemma 4 can add stray text to its replies when it uses tools without thinking. Some models always think.
- **`fast_model`** lets a local model answer Claude Code's small side requests within `max_wait` (15 s by default). [The `economy` strategy](#letting-orca-choose) uses the same limit. Set it only if there is enough memory for both models.

If your file still has `batch_model`, `openrouter_models` or `plan_model`, Orca doesn't start. It shows the lines for `models` that replace them, so that you can check the tiers.

## Letting Orca choose

Apps ask for the model `orca`, and Orca picks one from your `models` for each request. You give every model a tier, which says how capable you think it is: `low`, `medium`, `high` or `max`.

```yaml
strategy: economy
models:
  - {name: "gemma4:26b-a4b-it-qat", provider: ollama, tier: low}
  - {name: deepseek/deepseek-v4.1-flash-1214, provider: openrouter, tier: medium}
  - {name: gemini-4-hydrogen, provider: gemini, tier: high}
apps:
  openclaw: {tier: low}
```

Models from OpenRouter and Google need [a key and a spending limit](#paid-models-and-spending-limits). A Gemini model with the provider `gemini` works only for apps that use Gemini's API format. For other apps, add the model through OpenRouter.

**The name that an app asks for sets the lowest tier that may answer:**

| Name | Meaning |
|---|---|
| `orca`, or `orca/auto` | The app's tier in `apps`, or else `medium` |
| `orca/low`, `orca/medium`, `orca/high`, `orca/max` | At least that tier |
| `orca/batch` | Any local model, never the cloud, however long it takes |
| A cloud model in `models` | At least that model's tier. Another model can answer |
| A local model in `models` | At least that model's tier, and only a local model |
| `claude-...`, without a credential for Anthropic | Haiku is `low`, Sonnet `medium`, Opus `high`, Fable `max` |
| `claude-...`, with the app's own credential | That Claude model. Orca passes the request on unchanged |

**Among the models that are good enough, `strategy` decides:**

| Strategy | Orca prefers |
|---|---|
| `economy` (default) | The cheapest one that can start within `max_wait`. Local models cost nothing |
| `local` | A local model, even a slow one, then the cheapest in the cloud |
| `quality` | The highest tier, then the cheapest |

`apps` changes the tier or strategy for one app, by the name of its [key](#app-keys).

- **A weaker model never steps in.** If a model fails before it starts to answer, Orca tries the others that are good enough. If none is left, the app gets an error. With only a `low` model in `models`, requests for `orca` are refused, so ask for `orca/low` or set the app's tier.
- **A conversation stays with its model** until it no longer fits, because another model would have to read all of it again. If that model fails and another one takes over in time, the conversation stays with the new one. Orca forgets this after an hour without requests, or when it restarts.
- **With `economy`, the cloud answers the first requests after a start**, and with `quality` too if the local model has the highest tier as well, while Orca measures the local model. That loads the model, which can take a lot of memory.
- **You can't tell beforehand where a request goes.** For private work, use `orca/batch` or a local-only key, with Ollama. Apps without an Orca key also get only local models. [LM Studio](#lm-studio) may run a model on another device.
- **Claude isn't one of the choices yet.** Don't add a Claude model through OpenRouter either: it might reject a conversation that a local model started, because of the local model's thinking.

[`orca explain`](#why-orca-chose-a-model) shows what Orca chose and why.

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
- **To clear a month, delete its two files** in the `usage` directory next to `orca.yaml`, such as `2026-12.jsonl` and `2026-12.choices.jsonl`. That doesn't change what counts towards the spending limits.

### Why Orca chose a model

```sh
orca explain
orca explain -n 20 -app openclaw
```

This shows the last requests for which Orca chose the model, 5 unless you say otherwise. For each it lists what the app asked for, the tier and strategy, and every model in the pool with what happened to it, such as `answered`, `below the tier` or `the prompt is too long`. Add `-month 2026-11` for another month.

Requests that an app sends to Claude with its own credential aren't in it, because Orca chooses nothing there.

## Paid models and spending limits

Orca can pay for Claude models with an Anthropic key, for Gemini models with a Google key, and for other cloud models with an [OpenRouter](https://openrouter.ai) key. All are off until you set a monthly limit.

**1. Save each provider's key in a file.** This asks for the key and doesn't show it. For another provider, change `openrouter` in the first line to `gemini` or `anthropic`. To replace a saved key, delete its file first.

On a Mac:

```sh
provider=openrouter
[ -s ~/.orca-$provider-key ] && echo "You already have a key for $provider" ||
  (umask 077; read -rs "key?Paste the $provider key and press Return: "; print -r -- "$key" > ~/.orca-$provider-key)
```

On Windows:

```powershell
$provider = "openrouter"
$keyFile = "$HOME\.orca-$provider-key"
if (cat $keyFile -ErrorAction Ignore) { "You already have a key for $provider" } else {
  $key = Read-Host -AsSecureString "Paste the $provider key and press Enter"
  [Net.NetworkCredential]::new('', $key).Password | Set-Content -Encoding ascii $keyFile
}
```

**2. Add the limits to `orca.yaml`,** and the OpenRouter and Gemini models that Orca may use, with the [tiers](#letting-orca-choose) that you give them:

```yaml
monthly_limit: 5           # US dollars, for all apps together
monthly_limit_per_app: 2   # US dollars, for each app
models:
  - {name: "gemma4:26b-a4b-it-qat", provider: ollama, tier: low}
  - {name: qwen/qwen3-coder-next, provider: openrouter, tier: medium}
  - {name: gemini-4-hydrogen, provider: gemini, tier: high}
```

Claude can't be in the list yet. With an Anthropic key, Orca pays for the Claude model that an app names, if the app uses Anthropic's format.

**3. Start Orca with the keys.** Leave out the ones that you don't have. The Gemini key is for apps that use Gemini's API format.

On a Mac:

```sh
OPENROUTER_API_KEY=$(cat ~/.orca-openrouter-key) \
GEMINI_API_KEY=$(cat ~/.orca-gemini-key) \
ANTHROPIC_API_KEY=$(cat ~/.orca-anthropic-key) orca serve
```

On Windows:

```powershell
$env:OPENROUTER_API_KEY = cat ~/.orca-openrouter-key
$env:GEMINI_API_KEY = cat ~/.orca-gemini-key
$env:ANTHROPIC_API_KEY = cat ~/.orca-anthropic-key
orca serve
```

### OpenRouter models

Use a model's full OpenRouter name, such as `qwen/qwen3-coder-next`. An app needs its own Orca key to use these models, and a local-only key can't.

**Free models** have names that end in `:free`. They still need an OpenRouter key and a `monthly_limit`. Without credits, OpenRouter allows 20 requests a minute and 50 a day, and apps such as Claude Code send several for each task. Check your OpenRouter privacy settings first, because some free providers may keep your prompts.

### How the limits work

- **Before sending a request, Orca sets aside the most it could cost**, and corrects that when the reply ends. If it doesn't fit, Orca tries the next model that is good enough. If there is none, the app gets an error (402).
- **A lower `max_tokens` sets less aside.** Without one, Orca allows for the longest reply the model can write. Requests for Gemini models must set `maxOutputTokens`.
- **If a reply is cut off, the full amount set aside counts as spent**, because the real cost is unknown. This includes replies that you cancel.
- **Requests are limited to text, images and tools that run in the app.** Orca refuses options that could add to the cost, such as web search, documents, backup models and faster processing.
- **Limits don't cover an app's own credential**, such as your Claude sign-in.
- **Months follow UTC.** Spending is kept in `spending.json`, next to `orca.yaml`. Only one Orca at a time can use it. If the file goes missing, Orca won't start. To start again from zero, stop Orca and delete `spending.lock` as well.
- **A few providers don't count reasoning towards `max_tokens`.** Orca allows for a reasoning budget if the request sets one. Otherwise a reply from them can cost more than Orca set aside, and the real cost then counts.
- **OpenRouter's own settings still apply.** Plugins that you turn on in your OpenRouter account can add costs that Orca can't foresee. A credit limit on the OpenRouter key is a good second safeguard.

Anthropic and Google have no API for their prices, so Orca has built-in lists. It refuses to pay for a Claude or Gemini model that isn't on them. For some Gemini models it counts slightly more than Google charges, because Google doesn't report everything that affects the price.

## Claude Code

[Create a key](#app-keys) named `claude-code`. If Claude Code signs in with a Claude account, also add `forward_claude_login: true` to `orca.yaml` and restart Orca. Orca passes the sign-in on to Anthropic, and never stores or logs it.

On a Mac:

```sh
ANTHROPIC_BASE_URL=http://127.0.0.1:4141 \
ANTHROPIC_CUSTOM_HEADERS="X-Orca-Key: $(cat ~/.orca-claude-code-key)" \
CLAUDE_CODE_GATEWAY_HINT_HEADERS=1 claude
```

On Windows:

```powershell
$env:ANTHROPIC_BASE_URL = "http://127.0.0.1:4141"
$env:ANTHROPIC_CUSTOM_HEADERS = "X-Orca-Key: $(cat ~/.orca-claude-code-key)"
$env:CLAUDE_CODE_GATEWAY_HINT_HEADERS = "1"
claude
```

The last setting labels each request, which lets `fast_model` answer the small ones.

For the **VS Code extension**, press Cmd+Shift+P (Ctrl+Shift+P on Windows) and choose **Preferences: Open User Settings (JSON)**. Add the same three settings, then open a new Claude session:

```json
"claudeCode.environmentVariables": [
  { "name": "ANTHROPIC_BASE_URL", "value": "http://127.0.0.1:4141" },
  { "name": "ANTHROPIC_CUSTOM_HEADERS", "value": "X-Orca-Key: orca_..." },
  { "name": "CLAUDE_CODE_GATEWAY_HINT_HEADERS", "value": "1" }
]
```

To copy the key without showing it, run `tr -d '\n' < ~/.orca-claude-code-key | pbcopy` on a Mac, or `cat ~/.orca-claude-code-key | Set-Clipboard` on Windows.

### Claude Code with other models

To use a model from [your list](#paid-models-and-spending-limits) instead of Claude, send only the Orca key. Claude Code then asks for Claude models, and Orca reads their names as tiers: Haiku is `low`, Sonnet `medium`, Opus `high` and Fable `max`. If Orca has an Anthropic key, it pays for those Claude models instead.

You can also name a model or tier yourself, as here. Orca then uses that model or another one that is at least as capable.

On a Mac:

```sh
ANTHROPIC_BASE_URL=http://127.0.0.1:4141 \
ANTHROPIC_AUTH_TOKEN=$(cat ~/.orca-claude-code-key) \
ANTHROPIC_MODEL=orca/medium \
ANTHROPIC_DEFAULT_HAIKU_MODEL=orca/medium \
CLAUDE_CODE_GATEWAY_HINT_HEADERS=1 claude
```

On Windows, in a new window:

```powershell
$env:ANTHROPIC_BASE_URL = "http://127.0.0.1:4141"
$env:ANTHROPIC_AUTH_TOKEN = cat ~/.orca-claude-code-key
$env:ANTHROPIC_MODEL = "orca/medium"
$env:ANTHROPIC_DEFAULT_HAIKU_MODEL = "orca/medium"
$env:CLAUDE_CODE_GATEWAY_HINT_HEADERS = "1"
claude
```

Models differ in how well they use Claude Code's tools. See [what was tested](findings.md#openrouter).

## Antigravity CLI

The Antigravity CLI (`agy`) can use Gemini models through Orca. The desktop app has no setting for another address. Tested with `agy` 1.6.2. Only Gemini 4 Hydrogen was tested with Google itself, the others with a fake server.

1. Start Orca with Google's key in `GEMINI_API_KEY`. Set a [spending limit](#paid-models-and-spending-limits), and add the Gemini models that you want to `models`.
2. [Create a key](#app-keys) named `antigravity`.
3. Add this to `~/.gemini/antigravity-cli/settings.json`, or create the file:

   ```json
   { "modelProvider": "gemini" }
   ```

4. Start `agy` with the Orca key in place of Google's, in a different window from Orca.

   On a Mac:

   ```sh
   GEMINI_API_KEY=$(cat ~/.orca-antigravity-key) \
   GOOGLE_GEMINI_BASE_URL=http://127.0.0.1:4141 agy --model gemini-4-hydrogen-low
   ```

   On Windows:

   ```powershell
   $env:GEMINI_API_KEY = cat ~/.orca-antigravity-key
   $env:GOOGLE_GEMINI_BASE_URL = "http://127.0.0.1:4141"
   agy --model gemini-4-hydrogen-low
   ```

- **Allow for about $0.60 for each running request** with Gemini 4 Hydrogen, or $1.20 with Neon. `agy` asks for up to 65,536 output tokens, so Orca sets that much aside until the reply ends. A long conversation adds up to $0.19 for each 100 KB with Hydrogen, or $0.38 with Neon. Real costs are usually far lower, but a reply that you cancel counts in full.
- **These models work:** Gemini 4 Carbon, Neon and Hydrogen, Gemini Helium, and Gemini 3.8 and 3.6 Flash.
- **Web search and documents such as PDFs don't work.** Orca refuses them because they could add to the cost.

### Other models in the Antigravity CLI

`agy` can also ask for `orca`, a tier such as `orca/high`, `orca/batch` or an OpenRouter model in your list. Orca translates between their API format and Gemini's. This needs no Gemini key from Google, only steps 2 and 4 above.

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
- **Claude models aren't available in `agy`.** Orca reads their names as tiers.

### A stronger model for plans

While you plan in `agy`, a request for `orca` or `orca/auto` needs a model of tier `high` or better. So give your best model for plans the tier `high`, and the one for the work `medium`, as in [the example](#letting-orca-choose). The plan model can be from Google or OpenRouter, including a free one. Then choose `orca-auto` in `agy`:

| What you do in `agy` | Lowest tier |
|---|---|
| Type in plan mode (Shift+Tab), or start a message with `/plan` | `high` |
| Comment on the plan in `/artifact`, or reject it | `high` |
| Approve the plan, or type outside plan mode | The app's own tier, or else `medium` |

- **Every plan uses such a model**, also a simple one. For small changes, don't use plan mode.
- **A small plan cost about $0.08** with Hydrogen, in 3 requests. Orca sets aside about $0.60 while each one runs.
- **If no `high` model can answer, there is no plan.** That happens if it fails, would pass a spending limit, or the app has a local-only key and no model in Ollama has that tier. `agy` then shows an error. To plan with a weaker model, ask for the plan outside plan mode.
- **`"thinkingLevel"` in `agy`'s settings applies to Gemini models.** Other models decide for themselves how much to think.
- **Comment on a plan before you type anything outside plan mode.** Orca takes such a message as the end of planning, so later comments use the app's own tier.
- **Only you can ask for a plan.** Agents that `agy` starts by itself use the app's own tier.
- **It only works in `agy`.** Claude Code has its own setting for this, `opusplan`.
- **An update of `agy` could stop it from working**, because Orca recognizes plans by how `agy` writes them down. Plans would then use the app's own tier.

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
- **`orca`, tiers and OpenRouter models work the same way**, with a key that isn't local-only.
- **For Gemini models**, use `LocalAgentConfig` with the two environment variables from the [Antigravity CLI](#antigravity-cli). Tested only with a fake Gemini server. Orca removes the SDK's `sessionId` field, because Google doesn't say whether it affects the cost.

## OpenClaw

**If OpenClaw's chats already work without an API key, leave them as they are.** Chats sent through Orca need a paid one. Add only the `orcalocal` provider below, for background jobs, and leave out `agents` and `orca`.

Tested with OpenClaw 2026.12.17.

**1. Create the keys.** This adds them to `~/.openclaw/.env`, which OpenClaw reads when it starts. Leave out the line with `ORCA_KEY` if you only want background jobs.

On a Mac:

```sh
(umask 077; {
  echo
  orca keys create openclaw | sed -n 's/^Key for .*: /ORCA_KEY=/p'
  orca keys create -local_only openclaw-private | sed -n 's/^Key for .*: /ORCA_PRIVATE_KEY=/p'
} >> ~/.openclaw/.env) && chmod 600 ~/.openclaw/.env
```

On Windows:

```powershell
if (-not (Test-Path "$HOME\.openclaw")) { "Set up OpenClaw first" } else {
  $lines = @('')
  $lines += @(orca keys create openclaw) -match '^Key for' -replace '^Key for .*: ', 'ORCA_KEY='
  $lines += @(orca keys create -local_only openclaw-private) -match '^Key for' -replace '^Key for .*: ', 'ORCA_PRIVATE_KEY='
  Add-Content -Encoding ascii "$HOME\.openclaw\.env" $lines
}
```

**2. Add Orca to `~/.openclaw/openclaw.json`** as two providers, one for each API format:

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
      // Background jobs, answered on this device by Ollama.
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

**3. Restart OpenClaw** with `openclaw gateway restart`.

**4. Choose the local model** for jobs that can wait and don't need tools. This is one line, for both systems:

```sh
openclaw automations create "0 7 * * *" "Write a one-line reminder to review today's plan." --name "Morning reminder" --session isolated --model orcalocal/orca/batch --fallbacks= --light-context --tools=
```

- **Turn off tools and use the light context.** They make up most of OpenClaw's prompt, and small local models use tools badly. See the timings in [findings.md](findings.md#openclaw).
- **Keep `--fallbacks=` on private jobs,** with nothing after the `=`. Windows PowerShell would drop an empty `""`. Orca keeps a local-only key's requests on this device, but it can't stop OpenClaw from retrying with another provider.
- **On Windows, choose OpenClaw's native gateway.** One that runs in WSL can't reach Orca by default.

## LM Studio

Orca can use [LM Studio](https://lmstudio.ai) instead of Ollama for local models. Start LM Studio's local server, then set `lmstudio_url` and your models in `orca.yaml`, with `provider: lmstudio` and the names that LM Studio calls model keys. Restart Orca afterwards.

```yaml
lmstudio_url: http://127.0.0.1:1234
models:
  - {name: meta/muse-glimmer-1.5, provider: lmstudio, tier: low}
fast_model: liquid/lfm2.5-1.2b
```

- **Set either `ollama_url` or `lmstudio_url`,** not both. `lmstudio_url` must point to this device, without `/v1` at the end.
- **`models` is required.** There is no default model for LM Studio. Models from Ollama can't be in it at the same time, but cloud models can. Each name can only be there once, even if LM Studio and OpenRouter use the same one.
- **Turn off "Require Authentication"** in LM Studio's server settings, because Orca can't send its token.
- **Prompts may leave this device.** With LM Link, LM Studio can run a model on a linked device, and Orca can't tell. So Orca refuses local-only keys, and `orca status` counts these requests separately. Other apps' prompts can leave this device whenever Orca chooses a local model, also for `orca/batch`, and through `fast_model`. Use Ollama for private work.
- **Orca uses a model as you loaded it,** and doesn't unload it. If several copies are loaded, it uses the one with the largest context. If none is, it loads one with LM Studio's settings for that model, which then stays loaded.
- **`fast_model` works best if Orca loads it.** If it was already loaded when Orca started and is unloaded later, Claude answers the side requests until it is loaded again. The same happens if it takes longer than `max_wait` to load.
- **Wait for a model that you load yourself.** Until it is ready, LM Studio reports a context size that isn't the real one, and Orca may refuse a long prompt that would fit.

This was tested with the server in LM Studio Bionic 1.2.8 on a Mac, with a small model. LM Link, and choosing between LM Studio and a real OpenRouter model, were not. Since then, `models` replaced the setting for one local model, and that was tested only with a fake LM Studio.
